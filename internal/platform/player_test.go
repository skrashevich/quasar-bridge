package platform

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/sound"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func playerPeer(t *testing.T, grant bool) (*peer, *Players) {
	t.Helper()
	host, conn := net.Pipe()
	p := &peer{T: t, Conn: conn}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { cancel(); conn.Close() })
	caps := []string{"input.text", "output.text"}
	offered := append(slices.Clone(caps), "player")
	if grant {
		caps = offered
	}
	registry := &Players{}
	go Serve(ctx, host, Config{Plugin: "test", Spec: v1.Spec{Models: []string{"demo"}, Capabilities: caps, MaxDevices: 2}, Endpoints: []string{"one", "two"}, Engine: &bridge.Engine{}, Ready: &p.ready, Players: registry})
	hello := p.ask("hello", v1.Params{Adapter: "test", Versions: []int{1}, Capabilities: offered})
	if hello.Result == nil || slices.Contains(hello.Result.Capabilities, "player") != grant {
		t.Fatal("invalid player negotiation")
	}
	return p, registry
}
func TestPlayerNegotiationAndIsolation(t *testing.T) {
	legacy, registry := playerPeer(t, false)
	legacy.register("one")
	if registry.Single() != nil {
		t.Fatal("player without manifest capability")
	}
	p, registry := playerPeer(t, true)
	id := p.register("one")
	first := registry.Single()
	if first == nil {
		t.Fatal("no player")
	}
	ctx := first.WithContext(t.Context())
	p.register("two")
	if registry.Single() != nil {
		t.Fatal("ambiguous target")
	}
	if !sound.HasPlayer(ctx) {
		t.Fatal("device-scoped player missing")
	}
	p.write(v1.Event("device.unregister", v1.Params{DeviceID: id}))
	select {
	case <-first.Done():
	case <-time.After(time.Second):
		t.Fatal("stale player")
	}
	if sound.Play(ctx, sound.Request{URL: "https://example.org/file"}) == nil {
		t.Fatal("old connection still active")
	}
}
func TestPlayerOutsideTurn(t *testing.T) {
	p, registry := playerPeer(t, true)
	device := p.register("one")
	player := registry.Single()
	events := make(chan Event, 5)
	done := make(chan error, 1)
	send := func(id, mode string, accept bool) {
		t.Helper()
		go func() {
			done <- player.Command(t.Context(), id, mode, &v1.Media{URL: "http://127.0.0.1:9999/example", OffsetMS: 100}, events)
		}()
		c := p.read("player.command")
		if c.Params.TurnID != "" || c.Params.DeviceID != device || c.Params.OutputID != id || c.Params.Mode != mode || c.Params.Media.OffsetMS != 100 {
			t.Fatalf("command %+v", c.Params)
		}
		p.write(v1.Response(c.ID, v1.Result{Accepted: accept}))
		if err := <-done; (err == nil) != accept {
			t.Fatalf("accepted=%v err=%v", accept, err)
		}
	}
	emit := func(id, status string) {
		p.write(v1.Event("player.event", v1.Params{DeviceID: device, OutputID: id, Status: status, Media: &v1.Media{OffsetMS: 207}}))
	}
	receive := func(want string) {
		t.Helper()
		select {
		case e := <-events:
			if e.Event != want {
				t.Fatalf("got %s want %s", e.Event, want)
			}
		case <-time.After(time.Second):
			t.Fatal("missing", want)
		}
	}
	send("a", "play", true)
	emit("a", "started")
	receive("started")
	emit("a", "started")
	send("b", "play", false)
	emit("b", "finished")
	send("a", "pause", true)
	emit("a", "paused")
	receive("paused")
	if state := sound.CurrentPlayback(player.WithContext(t.Context())); state.PlayerState != "Paused" || state.OffsetMS != 207 {
		t.Fatal(state)
	}
	send("a", "resume", true)
	send("b", "play", true)
	receive("stopped")
	emit("a", "finished")
	if player.Command(t.Context(), "a", "stop", nil, nil) == nil {
		t.Fatal("old owner stopped new stream")
	}
	emit("b", "started")
	receive("started")
	emit("b", "finished")
	receive("finished")
	emit("b", "finished")
	p.ask("ping", v1.Params{})
	if len(events) != 0 {
		t.Fatal("duplicate terminal event")
	}
	go func() {
		done <- player.Command(t.Context(), "c", "play", &v1.Media{URL: "https://example.org/file"}, events)
	}()
	p.read("player.command")
	p.Conn.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted after disconnect")
		}
	case <-time.After(time.Second):
		t.Fatal("hung RPC")
	}
}

func TestOptionalPlayerOnV1PullOutput(t *testing.T) {
	// A v1 manifest readable by pre-player hosts can offer player at hello.
	// Both the declared output capabilities and the individual device constrain it.
	output := []string{"input.text", "output.pcm", "output.pull", "output.stop"}
	extended := append(slices.Clone(output), "player")
	for _, tc := range []struct {
		name                        string
		manifest, hello, device     []string
		sessionPlayer, devicePlayer bool
	}{
		{"legacy adapter", output, output, nil, false, false},
		{"optional", output, extended, nil, true, true},
		{"not declared pull", []string{"input.text", "output.pcm", "output.stop"}, extended, nil, false, false},
		{"not offered pull", output, []string{"input.text", "output.pcm", "output.stop", "player"}, nil, false, false},
		{"not pcm", []string{"input.text", "output.text", "output.pull", "output.stop"}, []string{"input.text", "output.text", "output.pull", "output.stop", "player"}, nil, false, false},
		{"device opted out", output, extended, output, true, false},
		{"device without pull", output, extended, []string{"input.text", "output.pcm", "output.stop", "player"}, true, false},
		{"cannot add at registration", output, output, extended, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, conn := net.Pipe()
			p := &peer{T: t, Conn: conn}
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			t.Cleanup(func() { conn.Close() })
			players := &Players{}
			cfg := Config{
				Plugin: "test", Spec: v1.Spec{Models: []string{"demo"}, Capabilities: tc.manifest, MaxDevices: 1},
				Endpoints: []string{"one"}, Engine: &bridge.Engine{}, Ready: &p.ready, Players: players,
			}
			go Serve(t.Context(), host, cfg)
			hello := p.ask("hello", v1.Params{Adapter: "test", Versions: []int{1}, Capabilities: tc.hello})
			if hello.Result == nil || slices.Contains(hello.Result.Capabilities, "player") != tc.sessionPlayer {
				t.Fatalf("hello: %+v", hello)
			}
			reg := p.ask("device.register", v1.Params{Model: "demo", Endpoint: "one", Language: "ru", Muted: new(false), Capabilities: tc.device})
			if reg.Result == nil || slices.Contains(reg.Result.Capabilities, "player") != tc.devicePlayer || (players.Single() != nil) != tc.devicePlayer {
				t.Fatalf("registration: %+v", reg)
			}
		})
	}
}
