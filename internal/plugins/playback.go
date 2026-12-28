package plugins

import (
	"context"
	"crypto/rand"
	"errors"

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
	default:
		p.Replaced = r.output.Current.Load() != r.track
	}
	state := sound.CurrentPlayback(ctx)
	if out == r.output && state.Present && state.StreamID != "" {
		if state.StreamID != r.track.ID {
			p.Replaced = true
		} else if state.OffsetKnown && !r.paused {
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
		if !m.Media || (p.Command != "pause" && p.Command != "stop") || p != (Playback{Command: p.Command}) ||
			r.track == nil || req.Player == nil || !req.Player.Available || req.callback != nil || r.output.Current.Load() != r.track {
			return errAction
		}
		if err := sound.Play(ctx, sound.Request{Command: p.Command}); err != nil {
			return err
		}
		if p.Command == "stop" {
			r.clearTrack()
		} else {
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
	return nil
}
