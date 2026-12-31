package platform

import (
	"context"
	"crypto/rand"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/pkg/platform/audio"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

const (
	inputWindow  = 6400 // 200 ms, mono s16le
	outputWindow = 12800
)

type turn struct {
	ctx    context.Context
	cancel context.CancelFunc
	device *device
	id     string
	// Fields below are owned by the session loop.
	phase, stage, outputID     string
	deadline                   time.Time
	final, follow              bool
	audio                      chan []byte
	commit                     chan struct{}
	input, outputStream        uint64
	seq, outSeq                uint32
	inCredit, outCredit, total int
	pcm                        []byte
}

func (t *turn) params() v1.Params {
	return v1.Params{DeviceID: t.device.id, TurnID: t.id, OutputID: t.outputID, StreamID: t.outputStream}
}

type completion struct {
	t          *turn
	kind, text string
	credit     int
	pcm        []byte
}

func (s *session) post(r completion) {
	select {
	case s.results <- r:
	case <-r.t.ctx.Done():
	}
}

func (s *session) begin(d *device, p v1.Params, recognizer bridge.Recognizer) *turn {
	ctx, cancel := context.WithTimeout(s.ctx, 90*time.Second)
	t := &turn{device: d, id: rand.Text(), input: p.StreamID, cancel: cancel, deadline: time.Now().Add(60 * time.Second)}
	wake := ""
	if p.WakeID != "" {
		wake = s.Plugin + "/" + p.WakeID
	}
	if d.player != nil {
		ctx = d.player.WithContext(ctx)
	}
	t.ctx = s.Engine.PlatformTurn(ctx, d.id, t.id, wake, p.Source)
	d.current = t
	if t.input != 0 {
		s.lastInput = t.input
		t.audio = make(chan []byte, 32)
		t.inCredit = inputWindow
		go s.recognize(t, t.audio, recognizer)
	}
	return t
}

func (s *session) state(t *turn, phase string) {
	if ext := s.Engine.Extensions; ext != nil {
		if t.phase == "listening" {
			ext.Notify(t.ctx, "listening.finished")
		}
		if phase == "listening" {
			ext.Notify(t.ctx, "listening.started")
		}
		if phase == "speaking" {
			ext.Notify(t.ctx, "speech.started")
		}
		if phase == "idle" && (t.phase == "streaming" || t.phase == "playing" || t.phase == "followup") {
			ext.Notify(t.ctx, "speech.finished")
		}
	}
	t.phase = phase
	if t.device.has("device.state") {
		p := t.params()
		p.State = phase
		s.send(v1.Event("device.state", p))
	}
}

func (s *session) audio(f v1.Frame) {
	for _, d := range s.devices {
		t := d.current
		if t == nil || f.StreamID != t.input || t.final || t.ctx.Err() != nil {
			continue
		}
		if f.Seq != t.seq || len(f.PCM) > t.inCredit || t.total+len(f.PCM) > 30*32000 {
			s.stop(t, "invalid_audio")
			return
		}
		t.seq++
		t.inCredit -= len(f.PCM)
		t.total += len(f.PCM)
		select {
		case t.audio <- f.PCM:
		default:
			s.stop(t, "audio_overrun")
		}
		return
	}
}

// Backpressure follows consumption by the provider. An early endpoint stops
// the producer even if the adapter has not sent input.end yet.
func (s *session) recognize(t *turn, in <-chan []byte, recognize bridge.Recognizer) {
	ctx, cancel := context.WithCancel(t.ctx)
	defer cancel()
	audio := make(chan []byte)
	go func() {
		defer close(audio)
		for {
			select {
			case <-ctx.Done():
				return
			case b, ok := <-in:
				if !ok {
					return
				}
				select {
				case <-ctx.Done():
					return
				case audio <- b:
					s.post(completion{t: t, kind: "credit", credit: len(b)})
				}
			}
		}
	}()
	text, err := recognize(ctx, t.device.language, audio, nil)
	if err != nil {
		s.post(completion{t: t, kind: "stt_failed"})
		return
	}
	s.post(completion{t: t, kind: "recognized", text: text})
}

func (s *session) resolve(t *turn, text string) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 16000 || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		s.stop(t, "invalid_text")
		return
	}
	t.deadline = time.Now().Add(90 * time.Second)
	s.state(t, "thinking")
	var confirm func() error
	if ready := t.commit; ready != nil {
		confirm = func() error {
			s.post(completion{t: t, kind: "local", text: text})
			select {
			case <-ready:
				return t.ctx.Err()
			case <-t.ctx.Done():
				return t.ctx.Err()
			}
		}
	}
	go func() {
		r, err := s.Engine.ResolvePlatformWithCommit(t.ctx, text, t.device.has("native.forward"), confirm)
		if err != nil || t.ctx.Err() != nil {
			s.post(completion{t: t, kind: "resolve_failed"})
			return
		}
		if r.Route == "native" {
			s.post(completion{t: t, kind: "native", text: text})
			return
		}
		if r.Answer == "" {
			s.post(completion{t: t, kind: "silent"})
			return
		}
		if len(r.Answer) > 32000 {
			s.post(completion{t: t, kind: "answer_too_large"})
			return
		}
		if t.device.has("output.text") {
			s.post(completion{t: t, kind: "speak", text: r.Answer})
			return
		}
		if ext := s.Engine.Extensions; ext != nil {
			ogg, err := ext.Synthesize(t.ctx, r.Answer)
			if err == nil {
				if pcm, err := audio.Decode(ogg); err == nil {
					s.post(completion{t: t, kind: "speak", pcm: pcm})
					return
				}
			}
		}
		s.post(completion{t: t, kind: "tts_failed"})
	}()
}

func (s *session) completed(r completion) {
	t := r.t
	switch r.kind {
	case "credit":
		if t.final {
			return
		}
		t.inCredit += r.credit
		p := t.params()
		p.StreamID = t.input
		p.Bytes = r.credit
		s.send(v1.Event("stream.credit", p))
	case "recognized":
		if !t.final {
			p := t.params()
			p.StreamID = t.input
			p.Reason = "endpoint"
			s.send(v1.Event("input.stop", p))
		}
		t.final = true
		s.resolve(t, r.text)
	case "local":
		t.phase = "committing"
		p := t.params()
		p.Text = r.text
		s.rpc(t, "route.local", p)
	case "native":
		t.phase = "forwarding"
		p := t.params()
		p.Text = r.text
		s.rpc(t, "native.forward", p)
	case "silent":
		s.finish(t, "silent")
	case "speak":
		t.follow = reply.ListeningAllowed(t.ctx)
		t.outputID = rand.Text()
		t.phase = "accepting"
		p := t.params()
		p.Mode = "text"
		p.Text = r.text
		if r.pcm != nil {
			s.nextOutput++
			t.outputStream = s.nextOutput
			t.pcm = r.pcm
			p.StreamID = t.outputStream
			p.Mode = "pcm"
			p.Format = v1.Mono16K()
		}
		s.rpc(t, "output.speak", p)
	default:
		s.stop(t, r.kind)
	}
}

func (s *session) response(m v1.Message) {
	q, ok := s.pending[m.ID]
	if !ok {
		return
	}
	delete(s.pending, m.ID)
	if q.command != nil {
		s.completeCommand(q.command, m.Result != nil && m.Result.Accepted)
		return
	}
	t := q.turn
	if t == nil || t.device.current != t || t.ctx.Err() != nil {
		return
	}
	if m.Result == nil || !m.Result.Accepted {
		s.stop(t, "rejected")
		return
	}
	switch q.method {
	case "route.local":
		if t.phase == "committing" && t.commit != nil {
			t.phase = "thinking"
			close(t.commit)
			t.commit = nil
		}
	case "native.forward":
		t.phase = "native"
	case "dialogue.listen":
		s.finish(t, "played")
	case "output.speak":
		s.state(t, "speaking")
		if t.outputStream == 0 {
			t.phase = "playing"
			t.deadline = time.Now().Add(30 * time.Second)
			return
		}
		t.phase = "streaming"
		t.outCredit = m.Result.Credits
		if t.outCredit < 0 || t.outCredit > outputWindow || t.outCredit%2 != 0 {
			s.stop(t, "invalid_credit")
			return
		}
		s.flush(t)
	}
}

func (s *session) flush(t *turn) {
	for len(t.pcm) > 0 && t.outCredit > 0 {
		n := min(len(t.pcm), t.outCredit, 1280)
		s.enqueue(t.ctx, v1.Frame{StreamID: t.outputStream, Seq: t.outSeq, PCM: t.pcm[:n]})
		t.outSeq++
		t.pcm = t.pcm[n:]
		t.outCredit -= n
	}
	if len(t.pcm) == 0 {
		t.pcm = nil
		p := t.params()
		p.LastSeq = new(t.outSeq - 1)
		s.enqueue(t.ctx, v1.Frame{Message: v1.Event("output.end", p)})
		t.phase = "playing"
		t.deadline = time.Now().Add(30 * time.Second)
	}
}

func (s *session) stop(t *turn, reason string) {
	if t == nil {
		return
	}
	p := t.params()
	p.Reason = reason
	if t.outputID != "" && t.device.has("output.stop") {
		s.rpc(nil, "output.stop", p)
	}
	s.finish(t, reason)
}

func (s *session) finish(t *turn, reason string) {
	t.device.current = nil
	for id, r := range s.pending {
		if r.turn == t {
			delete(s.pending, id)
		}
	}
	reply.Delivered(t.ctx)
	t.cancel()
	p := t.params()
	p.Reason = reason
	s.send(v1.Event("turn.finished", p))
	s.state(t, "idle")
	slog.Info("platform_turn_finished", "plugin", s.Plugin, "device", t.device.id[:12], "stage", t.stage, "reason", reason)
}
