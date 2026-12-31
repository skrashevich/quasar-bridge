package platform

import (
	"context"
	"net"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

type model func(context.Context, []llm.Message) (string, error)

func (fn model) Complete(ctx context.Context, m []llm.Message, _ bool) (string, error) {
	return fn(ctx, m)
}

type peer struct {
	*testing.T
	net.Conn
	id    int
	ready atomic.Int32
	done  chan struct{}
}

func (p *peer) write(m v1.Message) {
	p.Helper()
	if err := m.Write(p); err != nil {
		p.Fatal(err)
	}
}
func (p *peer) read(method string) v1.Message {
	p.Helper()
	f, err := v1.Read(p)
	if err != nil || f.Method != method {
		p.Fatalf("want %s, got %+v: %v", method, f, err)
	}
	return f.Message
}
func (p *peer) ask(method string, args v1.Params) v1.Message {
	p.Helper()
	p.id++
	id := "a:" + strconv.Itoa(p.id)
	p.write(v1.Request(id, method, args))
	m := p.read("")
	if m.ID != id {
		p.Fatal("wrong response ID")
	}
	return m
}
func (p *peer) register(alias string) string {
	p.Helper()
	m := p.ask("device.register", v1.Params{Model: "demo", Endpoint: alias, Language: "ru", Muted: new(false)})
	if m.Result == nil || m.Result.DeviceID == "" {
		p.Fatalf("register: %+v", m.Error)
	}
	return m.Result.DeviceID
}
func (p *peer) begin(device, text string) v1.Params {
	p.Helper()
	m := p.ask("input.begin", v1.Params{Source: "text", DeviceID: device})
	if m.Result == nil {
		p.Fatalf("begin: %+v", m.Error)
	}
	args := v1.Params{DeviceID: device, TurnID: m.Result.TurnID, Text: text}
	p.write(v1.Event("input.final", args))
	return args
}
func openPeer(t *testing.T, e *bridge.Engine, native bool) *peer {
	return openGrantedPeer(t, e, native, false)
}
func openGrantedPeer(t *testing.T, e *bridge.Engine, native, microphone bool) *peer {
	host, conn := net.Pipe()
	p := &peer{T: t, Conn: conn, done: make(chan struct{})}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	ctx, cancel := context.WithCancel(t.Context())
	caps := []string{"input.text", "input.pcm", "input.barge_in", "output.stop", "output.text", "dialogue.listen", "native.forward"}
	cfg := Config{Plugin: "test", Instance: "instance", Spec: v1.Spec{Models: []string{"demo"}, Capabilities: caps, Mode: "native-proxy", MaxDevices: 2}, Endpoints: []string{"one", "two"}, Native: native, Microphone: microphone, Listen: true, Engine: e, Ready: &p.ready}
	go func() { Serve(ctx, host, cfg); close(p.done) }()
	t.Cleanup(func() {
		cancel()
		conn.Close()
		select {
		case <-p.done:
		case <-time.After(time.Second):
			t.Error("shutdown blocked")
		}
	})
	m := p.ask("hello", v1.Params{Adapter: "test", Versions: []int{1}, Capabilities: append(slices.Clone(caps), "route.commit")})
	if m.Result == nil || slices.Contains(m.Result.Capabilities, "input.pcm") != microphone || slices.Contains(m.Result.Capabilities, "native.forward") != native || slices.Contains(m.Result.Capabilities, "route.commit") != native {
		t.Fatal("grants not respected")
	}
	return p
}
func textEngine(t *testing.T, fn model) *bridge.Engine {
	e := &bridge.Engine{LLM: fn}
	c := bridge.DefaultRoutingConfig()
	c.DefaultRoute = "llm"
	if err := e.SetRouting(c); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTextTurnsAndDialogueScope(t *testing.T) {
	var calls atomic.Int32
	e := textEngine(t, func(ctx context.Context, m []llm.Message) (string, error) {
		calls.Add(1)
		return strconv.Itoa(len(m)), nil
	})
	p := openPeer(t, e, false)
	if m := p.ask("device.register", v1.Params{Endpoint: "other", Model: "demo"}); m.Error == nil || m.Error.Code != "unbound" {
		t.Fatal(m)
	}
	one, two := p.register("one"), p.register("two")
	if one == two || p.ready.Load() != 2 {
		t.Fatal("device identity")
	}
	for i, device := range []string{one, two, one} {
		turn := p.begin(device, "привет")
		p.write(v1.Event("input.final", turn))
		m := p.read("output.speak")
		if m.Params.DeviceID != device || m.Params.TurnID != turn.TurnID || m.Params.Text != []string{"2", "2", "4"}[i] {
			t.Fatalf("bad dialogue: %+v", m.Params)
		}
		p.write(v1.Response(m.ID, v1.Result{Accepted: true}))
		turn.OutputID = m.Params.OutputID
		turn.Status = "played"
		p.write(v1.Event("output.finished", turn))
		listen := p.read("dialogue.listen")
		p.write(v1.Response(listen.ID, v1.Result{Accepted: true}))
		if p.read("turn.finished").Params.Reason != "played" {
			t.Fatal("wrong delivery")
		}
	}
	if calls.Load() != 3 {
		t.Fatal("replayed command")
	}
	p.write(v1.Event("device.mute", v1.Params{DeviceID: one, Muted: new(true)}))
	if m := p.ask("input.begin", v1.Params{DeviceID: one, Source: "text"}); m.Error == nil || m.Error.Code != "muted" {
		t.Fatal(m)
	}
	p.write(v1.Event("device.unregister", v1.Params{DeviceID: one}))
	p.ask("ping", v1.Params{})
	if p.ready.Load() != 1 {
		t.Fatal("not unregistered")
	}
}

func TestInterruptionAndStaleFrames(t *testing.T) {
	started, cancelled := make(chan struct{}), make(chan struct{})
	e := textEngine(t, func(ctx context.Context, m []llm.Message) (string, error) {
		if m[len(m)-1].Content == "первая" {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return "stale", nil
		}
		return "новая", nil
	})
	p := openPeer(t, e, false)
	device := p.register("one")
	old := p.begin(device, "первая")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("model did not start")
	}
	p.write(v1.Request("a:4", "input.begin", v1.Params{DeviceID: device, Source: "text"}))
	if p.read("turn.finished").Params.Reason != "interrupted" {
		t.Fatal("old turn survived")
	}
	r := p.read("")
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("worker still active")
	}
	p.write(v1.Event("input.cancel", old))
	next := v1.Params{DeviceID: device, TurnID: r.Result.TurnID, Text: "вторая"}
	p.write(v1.Event("input.final", next))
	m := p.read("output.speak")
	if m.Params.Text != "новая" {
		t.Fatal(m.Params)
	}
	p.write(v1.Response(m.ID, v1.Result{Accepted: true}))
	p.write(v1.Event("input.cancel", next))
	stop := p.read("output.stop")
	if stop.Params.OutputID != m.Params.OutputID {
		t.Fatal("stop wrong output")
	}
	p.write(v1.Response(stop.ID, v1.Result{Accepted: true}))
	if p.read("turn.finished").Params.Reason != "cancelled" {
		t.Fatal("cancellation lost")
	}
}

func TestNativeOwnership(t *testing.T) {
	e := textEngine(t, func(ctx context.Context, m []llm.Message) (string, error) { t.Error("second executor"); return "", nil })
	c := bridge.DefaultRoutingConfig()
	c.DefaultRoute = "native"
	if err := e.SetRouting(c); err != nil {
		t.Fatal(err)
	}
	if d := e.Decide(t.Context(), "привет"); d.Route != "yandex" {
		t.Fatal("Alice native route broken")
	}
	p := openPeer(t, e, true)
	device := p.register("one")
	args := p.begin(device, "привет")
	m := p.read("native.forward")
	p.write(v1.Response(m.ID, v1.Result{Accepted: true}))
	args.Status = "unknown"
	p.write(v1.Event("native.result", args))
	p.write(v1.Event("native.result", args))
	if p.read("turn.finished").Params.Reason != "unknown" {
		t.Fatal("unknown outcome replayed")
	}
	p.begin(device, "поставь таймер")
	if p.read("output.speak").Params.Mode != "text" {
		t.Fatal("Alice-only rule forwarded")
	}
}

func TestReplayedRequestDisconnects(t *testing.T) {
	p := openPeer(t, &bridge.Engine{}, false)
	p.write(v1.Request("a:1", "ping", v1.Params{}))
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("duplicate id accepted")
	}
}

type inputOnly struct {
	bridge.ExtensionHost
	fn bridge.Recognizer
}

func (i inputOnly) SpeechRecognizer() bridge.Recognizer { return i.fn }
func (i inputOnly) Notify(context.Context, string)      {}

func TestInvalidPCMNeverRouted(t *testing.T) {
	for _, tc := range []struct {
		name string
		seq  uint32
		size int
	}{
		{"gap", 1, 640}, {"overspent", 0, inputWindow + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopped := make(chan struct{})
			e := &bridge.Engine{Extensions: inputOnly{fn: func(ctx context.Context, _ string, _ <-chan []byte, _ chan<- string) (string, error) {
				<-ctx.Done()
				close(stopped)
				return "", ctx.Err()
			}}}
			p := openGrantedPeer(t, e, false, true)
			d := p.register("one")
			args := v1.Params{DeviceID: d, Source: "pcm", Format: v1.Mono16K(), StreamID: v1.AdapterStream}
			if m := p.ask("input.begin", args); m.Result == nil || m.Result.Credits != inputWindow {
				t.Fatal("missing initial credit")
			}
			if err := (v1.Frame{StreamID: args.StreamID, Seq: tc.seq, PCM: make([]byte, tc.size)}).Write(p); err != nil {
				t.Fatal(err)
			}
			if p.read("turn.finished").Params.Reason != "invalid_audio" {
				t.Fatal("bad input accepted")
			}
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("recognizer not cancelled")
			}
			if m := p.ask("input.begin", args); m.Error == nil || m.Error.Code != "invalid_stream" {
				t.Fatal("stream reused")
			}
		})
	}
}

func TestStalledWriterCannotBlockShutdown(t *testing.T) {
	p := openPeer(t, &bridge.Engine{}, false)
	for i := 2; i < 44; i++ {
		if err := v1.Request("a:"+strconv.Itoa(i), "ping", v1.Params{}).Write(p); err != nil {
			break
		}
	}
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("writer blocked session")
	}
}

func TestProposedInput(t *testing.T) {
	for _, scenario := range []string{"commit", "refuse", "cancel", "mute", "timeout", "native", "ungranted"} {
		t.Run(scenario, func(t *testing.T) {
			var calls atomic.Int32
			e := textEngine(t, func(context.Context, []llm.Message) (string, error) { calls.Add(1); return "done", nil })
			if scenario == "native" {
				cfg := bridge.DefaultRoutingConfig()
				cfg.DefaultRoute = "native"
				if err := e.SetRouting(cfg); err != nil {
					t.Fatal(err)
				}
			}
			p := openPeer(t, e, scenario != "ungranted")
			id := p.register("one")
			begin := p.ask("input.begin", v1.Params{DeviceID: id, Source: "text"})
			in := v1.Params{DeviceID: id, TurnID: begin.Result.TurnID, Text: "поздоровайся со мной"}
			p.write(v1.Event("input.propose", in))
			if scenario == "ungranted" {
				if p.read("turn.finished").Params.Reason != "unsupported" || calls.Load() != 0 {
					t.Fatal("proposal without capability")
				}
				return
			}
			method := "route.local"
			if scenario == "native" {
				method = "native.forward"
			}
			request := p.read(method)
			if request.Params.TurnID != in.TurnID || request.Params.DeviceID != id || request.Params.Text != in.Text || calls.Load() != 0 {
				t.Fatal("invalid routing or premature action")
			}
			// A second event, stale RPC response or ping cannot commit a turn.
			p.write(v1.Event("input.final", in))
			p.write(v1.Event("input.propose", in))
			p.write(v1.Response("h:stale", v1.Result{Accepted: true}))
			if !p.ask("ping", v1.Params{}).Result.Accepted || calls.Load() != 0 {
				t.Fatal("dispatch before consent")
			}
			ack := v1.Response(request.ID, v1.Result{Accepted: true})
			var reason string
			switch scenario {
			case "commit":
				p.write(ack)
				p.write(ack)
				if p.read("output.speak").Params.Text != "done" || calls.Load() != 1 {
					t.Fatal("did not commit once")
				}
				return
			case "native":
				p.write(ack)
				in.Status = "handled"
				p.write(v1.Event("native.result", in))
				reason = "handled"
			case "refuse":
				p.write(v1.Response(request.ID, v1.Result{}))
				reason = "rejected"
			case "cancel":
				p.write(v1.Event("input.cancel", in))
				reason = "cancelled"
			case "mute":
				in.Muted = new(true)
				p.write(v1.Event("device.mute", in))
				reason = "muted"
			case "timeout":
				reason = "rpc_timeout"
			}
			if got := p.read("turn.finished").Params.Reason; got != reason {
				t.Fatalf("finish %s, want %s", got, reason)
			}
			p.write(ack)
			p.ask("ping", v1.Params{})
			if calls.Load() != 0 {
				t.Fatal("local action after refusal or native")
			}
		})
	}
}
