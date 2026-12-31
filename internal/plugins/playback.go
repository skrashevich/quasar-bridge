package plugins

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/sound"
)

// PlaybackEvent only accepts a track previously issued by this process.
// r.call checks it again under the same lock used by voice and panel actions.
func (s *Store) PlaybackEvent(ctx context.Context, track *sound.Track, event string) {
	if r := s.service(track.Plugin); r != nil {
		_, _ = r.call(ctx, Request{Method: "playback.event", Event: event, callback: track})
	}
}

func (r *service) clearTrack() {
	if r.output != nil {
		r.output.Current.CompareAndSwap(r.track, nil)
	}
	r.track, r.output, r.paused = nil, nil, false
	r.progress = playbackProgress{}
}

// No foreign stream ID or playback position is sent across the plugin boundary.
func (r *service) player(ctx context.Context) *Player {
	out := sound.CurrentOutput(ctx)
	p := &Player{Available: out != nil && sound.HasPlayer(ctx)}
	if r.track == nil {
		return p
	}
	select {
	case <-r.output.Done:
		p.Replaced = true
		r.playbackError = "Соединение с колонкой прервано. Попробуйте включить трек снова."
	default:
		p.Replaced = r.output.Current.Load() != r.track
	}
	state := sound.CurrentPlayback(ctx)
	if out == r.output && state.Present && state.StreamID != "" {
		if state.StreamID != r.track.ID {
			p.Replaced = true
		} else if state.OffsetKnown && !r.paused {
			p.OffsetMS = new(state.OffsetMS)
			if state.PlayerState == "Playing" && r.progress.started.IsZero() {
				r.progress.confirm(time.Now(), p.OffsetMS)
				r.playbackError = ""
			}
		}
	}
	if !p.Replaced && !r.paused && p.Available && p.OffsetMS == nil && r.progress.started.IsZero() {
		// Do not let a plugin seek past audio the speaker has yet to start.
		p.OffsetMS = new(r.progress.offset)
	}
	if p.Available && !p.Replaced && r.output == out && r.paused && out.CanResume && state.StreamID == r.track.ID && state.PlayerState == "Paused" {
		p.CanResume = true
		if state.OffsetKnown {
			p.OffsetMS = new(state.OffsetMS)
		}
	}
	if p.Replaced {
		r.clearTrack()
		p.OffsetMS = nil
	}
	return p
}

func (r *service) play(ctx context.Context, req Request, p Playback) error {
	m := r.item.Package.Manifest
	if !m.Playback || r.child == nil || req.Method == "start" || req.Method == "stop" || req.Method == "status" ||
		m.Actions[req.Method].Effect != "write" && (req.callback == nil || req.Event == "started") {
		return errAction
	}
	if req.callback != nil && (req.callback != r.track || r.output.Current.Load() != r.track) {
		return errUnavailable
	}
	if p.Command != "" {
		resume := p.Command == "resume" && req.Player != nil && req.Player.CanResume
		if !m.Media || (!resume && p.Command != "pause" && p.Command != "stop") || p != (Playback{Command: p.Command}) ||
			r.track == nil || req.Player == nil || !req.Player.Available || req.callback != nil || r.output.Current.Load() != r.track {
			return errAction
		}
		if err := sound.Play(ctx, sound.Request{Command: p.Command, Track: r.track}); err != nil {
			return err
		}
		r.playbackError = ""
		if p.Command == "stop" {
			r.clearTrack()
		} else if resume {
			r.paused = false
			r.progress.confirm(time.Now(), req.Player.OffsetMS)
		} else {
			r.progress.offset = r.progress.position(time.Now())
			if req.Player.OffsetMS != nil {
				r.progress.offset = *req.Player.OffsetMS
			}
			r.progress.started = time.Time{}
			r.paused = true
		}
		return nil
	}
	if !sound.ValidURL(p.URL) || !validText(p.Title, 256) || !validText(p.Subtitle, 256) ||
		p.ArtworkURL != "" && !sound.ValidURL(p.ArtworkURL) || p.Start != "" && p.Start != "immediate" && p.Start != "after_speech" {
		return errAction
	}
	request := sound.Request{URL: p.URL, Title: p.Title, Live: p.Live, AfterSpeech: p.Start == "after_speech"}
	if p.DurationMS == 0 {
		if p.OffsetMS != 0 || p.Subtitle != "" || p.ArtworkURL != "" || req.callback != nil {
			return errAction
		}
		return sound.Play(ctx, request)
	}
	if !m.Media || p.Live || request.AfterSpeech || p.DurationMS < 1 || p.DurationMS > 24*60*60*1000 || p.OffsetMS < 0 || p.OffsetMS >= p.DurationMS {
		return errAction
	}
	if req.Player == nil || !req.Player.Available {
		return errors.New("Нужна подключённая колонка.")
	}
	out := sound.CurrentOutput(ctx)
	t := &sound.Track{ID: sound.NewStreamID(), Token: rand.Text(), Plugin: m.ID}
	request.Track, request.StreamID, request.DurationMS, request.OffsetMS = t, t.ID, p.DurationMS, p.OffsetMS
	request.Provider, request.Subtitle, request.ArtworkURL = m.Name, p.Subtitle, p.ArtworkURL
	// Publish before sending so even an immediate callback sees the new track.
	// A slow continuation must never overwrite a newer playback request.
	old := req.callback
	if old != nil {
		if !out.Current.CompareAndSwap(old, t) {
			return errUnavailable
		}
	} else {
		old = out.Current.Swap(t)
	}
	if err := sound.Play(ctx, request); err != nil {
		out.Current.CompareAndSwap(t, old)
		return err
	}
	r.track, r.output, r.paused = t, out, false
	r.progress = playbackProgress{sent: time.Now(), offset: p.OffsetMS, duration: p.DurationMS}
	r.playbackError = ""
	return nil
}

// A plugin can return "playing" before the speaker has even opened the
// stream. Track time belongs to this output and starts on acknowledgement.
const playbackStartTimeout = 45 * time.Second

type playbackProgress struct {
	sent, started    time.Time
	duration, offset int64
}

func (p *playbackProgress) confirm(now time.Time, offset *int64) {
	if !p.started.IsZero() {
		return
	}
	p.started = now
	if offset != nil && *offset >= p.offset && *offset < p.duration {
		p.offset = *offset
	}
}

func (p playbackProgress) position(now time.Time) int64 {
	pos := p.offset
	if !p.started.IsZero() {
		pos += max(0, now.Sub(p.started).Milliseconds())
	}
	return min(pos, p.duration)
}

func playbackTime(ms int64) string {
	return fmt.Sprintf("%d:%02d", ms/60000, ms/1000%60)
}

// Invoked under the service lock. The callback identity was checked before
// dispatch. A failed track may already have been replaced by the next one.
func (r *service) updatePlayback(req Request, res *Response, err error, now time.Time) {
	if req.Method == "start" || req.Method == "stop" {
		r.playbackError = ""
	}
	if req.callback != nil {
		if req.Event == "failed" {
			r.playbackError = "Колонка не смогла воспроизвести трек."
			if r.track != nil && req.callback != r.track {
				r.playbackError += " Загружается следующий трек."
			}
		}
		if req.callback == r.track {
			if req.Event == "started" {
				r.progress.confirm(now, req.Player.OffsetMS)
				r.playbackError = ""
			} else {
				if req.Event == "stopped" && r.progress.started.IsZero() {
					r.playbackError = "Загрузка прервалась до начала воспроизведения."
				}
				r.clearTrack()
			}
		}
	}
	if err != nil || res.Status == nil {
		return
	}
	st := res.Status
	if r.playbackError != "" {
		st["playback_error"] = r.playbackError
		if r.track == nil {
			// A plugin may still claim "playing" after the push itself failed.
			st["connected"], st["playing"], st["playback_state"] = false, false, "stopped"
			delete(st, "time")
		}
	}
	if r.track == nil {
		return
	}
	p := r.progress
	state := "playing"
	switch {
	case r.paused:
		state = "paused"
	case p.started.IsZero():
		state = "buffering"
		if now.Sub(p.sent) >= playbackStartTimeout {
			st["playback_error"] = "Колонка не подтвердила начало воспроизведения за 45 секунд. Остановите загрузку или выберите другой трек."
		}
	}
	st["playback_state"] = state
	st["playing"] = state == "playing"
	st["time"] = playbackTime(p.position(now)) + " / " + playbackTime(p.duration)
}
