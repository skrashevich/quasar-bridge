// Package platform hosts an adapter's IPC session. Only the session loop owns
// device/turn state. Calls into STT, TTS and the routing engine run off-loop.
package platform

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

type Config struct {
	Players                    *Players
	Plugin, Instance           string
	Spec                       v1.Spec
	Endpoints                  []string
	Microphone, Native, Listen bool
	Engine                     *bridge.Engine
	Ready                      *atomic.Int32 // number of registered devices on this process
}

type packet struct {
	frame v1.Frame
	ctx   context.Context
}
type pending struct {
	command *playerCommand
	method  string
	turn    *turn
	until   time.Time
}
type session struct {
	commands chan *playerCommand
	Config
	ctx                                        context.Context
	cancel                                     context.CancelFunc
	out                                        chan packet
	results                                    chan completion
	devices                                    map[string]*device
	pending                                    map[string]pending
	caps                                       []string
	nextID, lastInput, nextOutput, lastRequest uint64
	generation                                 string
	nextPing                                   time.Time
}

type device struct {
	player       *Player
	id, language string
	muted        bool
	caps         []string
	current      *turn
}

func (d *device) has(cap string) bool { return slices.Contains(d.caps, cap) }

func Serve(ctx context.Context, c net.Conn, cfg Config) {
	ctx, cancel := context.WithCancel(ctx)
	s := &session{Config: cfg, commands: make(chan *playerCommand), ctx: ctx, cancel: cancel, out: make(chan packet, 32), results: make(chan completion, 16),
		devices: map[string]*device{}, pending: map[string]pending{}, generation: rand.Text(), nextPing: time.Now().Add(10 * time.Second)}
	defer func() {
		cancel()
		for _, d := range s.devices {
			s.removePlayer(d)
		}
		c.Close()
		cfg.Ready.Store(0)
	}()
	frames := make(chan v1.Frame)
	go func() {
		defer cancel()
		for {
			f, err := v1.Read(c)
			if err != nil {
				return
			}
			select {
			case frames <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case p := <-s.out:
				if p.ctx.Err() != nil {
					continue
				}
				if c.SetWriteDeadline(time.Now().Add(3*time.Second)) != nil || p.frame.Write(c) != nil {
					return
				}
			}
		}
	}()
	timer := time.NewTicker(250 * time.Millisecond)
	defer timer.Stop()
	helloDeadline := time.Now().Add(5 * time.Second)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case f := <-frames:
			if ctx.Err() != nil {
				return
			}
			switch {
			case f.PCM != nil:
				if s.caps == nil {
					return
				}
				s.audio(f)
			case f.Kind == "request":
				if !strings.HasPrefix(f.ID, "a:") || len(f.ID) < 3 {
					return
				}
				id, err := strconv.ParseUint(f.ID[2:], 10, 64)
				if err != nil || id <= s.lastRequest {
					return
				}
				s.lastRequest = id
				reply := s.request(f.Message)
				s.send(reply)
				if f.Method == "input.begin" && reply.Result != nil {
					s.state(s.devices[f.Params.DeviceID].current, "listening")
				}
			case f.Kind == "response":
				if !strings.HasPrefix(f.ID, "h:") {
					return
				}
				s.response(f.Message)
			case f.Kind == "event":
				if s.caps == nil {
					return
				}
				s.event(f.Message)
			}
		case cmd := <-s.commands:
			s.startCommand(cmd)
		case r := <-s.results:
			if r.t.device.current == r.t && r.t.ctx.Err() == nil {
				s.completed(r)
			}
		case now := <-timer.C:
			if s.caps == nil && now.After(helloDeadline) {
				return
			}
			for id, p := range s.pending {
				if now.Before(p.until) {
					continue
				}
				delete(s.pending, id)
				if p.command != nil {
					s.completeCommand(p.command, false)
					s.cancel()
					return
				}
				if p.method == "ping" {
					return
				}
				if p.turn != nil && p.turn.device.current == p.turn {
					s.stop(p.turn, "rpc_timeout")
				}
			}
			for _, d := range s.devices {
				if t := d.current; t != nil && (t.ctx.Err() != nil || now.After(t.deadline)) {
					s.stop(t, "timeout")
				}
			}
			if now.After(s.nextPing) {
				s.rpc(nil, "ping", v1.Params{})
				s.nextPing = now.Add(10 * time.Second)
			}
		}
	}
}

// A blocked adapter cannot grow the queue or hold the service registry lock.
func (s *session) enqueue(ctx context.Context, f v1.Frame) {
	select {
	case s.out <- packet{f, ctx}:
	default:
		s.cancel()
	}
}
func (s *session) send(m v1.Message)                       { s.enqueue(s.ctx, v1.Frame{Message: m}) }
func (s *session) rpc(t *turn, method string, p v1.Params) { s.sendRPC(t, method, p, nil) }
func (s *session) sendRPC(t *turn, method string, p v1.Params, cmd *playerCommand) {
	if len(s.pending) >= 32 {
		s.cancel()
		return
	}
	s.nextID++
	id := "h:" + strconv.FormatUint(s.nextID, 10)
	timeout := 3 * time.Second
	if method == "ping" {
		timeout = 20 * time.Second
	}
	s.pending[id] = pending{method: method, turn: t, until: time.Now().Add(timeout), command: cmd}
	ctx := s.ctx
	if t != nil {
		ctx = t.ctx
	}
	s.enqueue(ctx, v1.Frame{Message: v1.Request(id, method, p)})
}

var language = regexp.MustCompile(`^[a-z]{2,3}(-[a-zA-Z0-9]{2,8}){0,3}$`)
var wakeID = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,32}$`)

func (s *session) negotiate(offered, allowed []string) []string {
	var caps []string
	for _, c := range offered {
		if slices.Contains(allowed, c) && !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	has := func(c string) bool { return slices.Contains(caps, c) }
	// Pre-player v1 hosts reject new manifest capabilities. A pull-capable
	// PCM sink may offer playback on the wire. A device may only narrow
	// the session, so recheck its negotiated outputs at registration.
	if has("player") && !slices.Contains(s.Spec.Capabilities, "player") &&
		(!has("output.pcm") || !has("output.pull") || !has("output.stop")) {
		caps = slices.DeleteFunc(caps, func(c string) bool { return c == "player" })
	}
	// route.commit is a wire extension, not an additional grant.
	if has("route.commit") && (!has("input.text") || !has("native.forward")) {
		caps = slices.DeleteFunc(caps, func(c string) bool { return c == "route.commit" })
	}
	if !has("input.text") && !has("input.pcm") || !has("output.text") && !has("output.pcm") ||
		(has("input.barge_in") || has("output.pcm")) && !has("output.stop") {
		return nil
	}
	return caps
}

func (s *session) request(m v1.Message) v1.Message {
	p := m.Params
	fail := func(code string) v1.Message { return v1.Failure(m.ID, code) }
	if s.caps == nil && m.Method != "hello" {
		return fail("hello_required")
	}
	switch m.Method {
	case "hello":
		if s.caps != nil || p.Adapter != s.Plugin || !slices.Contains(p.Versions, v1.Version) {
			return fail("incompatible")
		}
		allowed := slices.DeleteFunc(slices.Clone(s.Spec.Capabilities), func(c string) bool {
			return c == "input.pcm" && !s.Microphone || c == "native.forward" && !s.Native || c == "dialogue.listen" && !s.Listen
		})
		if s.Spec.Mode == "native-proxy" && s.Native {
			allowed = append(allowed, "route.commit")
		}
		if s.Players != nil && !slices.Contains(allowed, "player") {
			allowed = append(allowed, "player")
		}
		s.caps = s.negotiate(p.Capabilities, allowed)
		if s.caps == nil {
			return fail("unsupported")
		}
		return v1.Response(m.ID, v1.Result{Version: v1.Version, Generation: s.generation, MaxJSON: v1.MaxJSON, MaxPCM: v1.MaxPCM, Capabilities: s.caps})
	case "ping":
		return v1.Response(m.ID, v1.Result{Accepted: true})
	case "device.register":
		if !slices.Contains(s.Endpoints, p.Endpoint) || !slices.Contains(s.Spec.Models, p.Model) {
			return fail("unbound")
		}
		if !language.MatchString(p.Language) || (p.Muted == nil) != p.MuteUnknown || p.MuteUnknown && s.Spec.Mode != "backend-emulator" {
			return fail("invalid_params")
		}
		caps := s.caps
		if p.Capabilities != nil {
			caps = s.negotiate(p.Capabilities, s.caps)
		}
		if p.MuteUnknown {
			caps = slices.DeleteFunc(slices.Clone(caps), func(c string) bool { return c == "dialogue.listen" })
		}
		if caps == nil {
			return fail("unsupported")
		}
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(s.Instance+"\x00"+p.Endpoint)))
		if s.devices[id] != nil || len(s.devices) >= s.Spec.MaxDevices {
			return fail("busy")
		}
		s.devices[id] = &device{id: id, language: p.Language, muted: p.Muted != nil && *p.Muted, caps: caps}
		s.addPlayer(s.devices[id])
		s.Ready.Store(int32(len(s.devices)))
		return v1.Response(m.ID, v1.Result{DeviceID: id, Capabilities: caps})
	case "input.begin":
		d := s.devices[p.DeviceID]
		if d == nil {
			return fail("unbound")
		}
		if d.muted {
			return fail("muted")
		}
		if p.Language != "" && p.Language != d.language || p.WakeID != "" && !wakeID.MatchString(p.WakeID) {
			return fail("invalid_params")
		}
		if !d.has("input."+p.Source) || p.Source != "pcm" && p.Source != "text" {
			return fail("unsupported")
		}
		if p.Source == "pcm" {
			if p.Format != v1.Mono16K() || p.StreamID < v1.AdapterStream || p.StreamID <= s.lastInput {
				return fail("invalid_stream")
			}
		} else if p.StreamID != 0 {
			return fail("invalid_stream")
		}
		var recognizer bridge.Recognizer
		if p.Source == "pcm" {
			if s.Engine.Extensions != nil {
				recognizer = s.Engine.Extensions.SpeechRecognizer()
			}
			if recognizer == nil {
				return fail("stt_unavailable")
			}
		}
		if !d.has("output.text") {
			tts, ok := s.Engine.Extensions.(interface{ HasTTS() bool })
			if s.Engine.Extensions == nil || ok && !tts.HasTTS() {
				return fail("tts_unavailable")
			}
		}
		if d.current != nil {
			if !d.has("input.barge_in") {
				return fail("busy")
			}
			s.stop(d.current, "interrupted")
		}
		t := s.begin(d, *p, recognizer)
		return v1.Response(m.ID, v1.Result{TurnID: t.id, Credits: t.inCredit})
	default:
		return fail("unsupported")
	}
}

func (s *session) event(m v1.Message) {
	p := m.Params
	d := s.devices[p.DeviceID]
	if d == nil {
		return
	}
	switch m.Method {
	case "player.event":
		s.playerEvent(d, p)
		return
	case "device.unregister":
		s.removePlayer(d)
		s.stop(d.current, "disconnected")
		delete(s.devices, d.id)
		s.Ready.Store(int32(len(s.devices)))
		return
	case "device.mute":
		if p.Muted != nil {
			d.muted = *p.Muted
			if d.muted {
				s.stop(d.current, "muted")
			}
		}
		return
	}
	t := d.current
	if t == nil || p.TurnID != t.id || t.ctx.Err() != nil {
		return
	}
	switch m.Method {
	case "input.cancel":
		s.stop(t, "cancelled")
	case "input.propose", "input.final":
		if t.input != 0 || t.final {
			return
		}
		if m.Method == "input.propose" {
			if !d.has("route.commit") {
				s.stop(t, "unsupported")
				return
			}
			t.commit = make(chan struct{})
		}
		t.final = true
		s.resolve(t, p.Text)
	case "input.end":
		if t.input == 0 || t.final {
			return
		}
		if p.StreamID != t.input || t.seq == 0 || p.LastSeq == nil || *p.LastSeq != t.seq-1 {
			s.stop(t, "sequence")
			return
		}
		t.final = true
		close(t.audio)
	case "native.result":
		if t.phase == "native" && slices.Contains([]string{"handled", "refused", "unavailable", "unknown"}, p.Status) {
			// A late or uncertain native outcome must never trigger a second executor.
			s.finish(t, p.Status)
		}
	case "stream.credit":
		if t.phase == "streaming" && p.StreamID == t.outputStream {
			if p.Bytes <= 0 || p.Bytes%2 != 0 || p.Bytes > outputWindow-t.outCredit {
				s.stop(t, "invalid_credit")
				return
			}
			t.outCredit += p.Bytes
			s.flush(t)
		}
	case "output.delivery":
		if d.has("output.pull") && p.OutputID == t.outputID && t.phase == "playing" {
			switch p.Stage {
			case "queued", "commands_sent", "audio_served":
				t.stage = p.Stage
			}
		}
	case "output.finished":
		if p.OutputID != t.outputID || t.phase != "playing" || p.StreamID != t.outputStream {
			return
		}
		if p.Status == "played" && t.follow && d.has("dialogue.listen") && !d.muted {
			t.phase = "followup"
			s.rpc(t, "dialogue.listen", t.params())
		} else if slices.Contains([]string{"played", "aborted", "error"}, p.Status) || p.Status == "unconfirmed" && d.has("output.pull") {
			s.finish(t, p.Status)
		}
	}
}
