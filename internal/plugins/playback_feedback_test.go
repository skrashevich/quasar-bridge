package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/sound"
)

func TestPlaybackProgressRequiresConfirmation(t *testing.T) {
	now := time.Now()
	track := &sound.Track{ID: "current"}
	out := &sound.Output{}
	out.Current.Store(track)
	r := &service{track: track, output: out, progress: playbackProgress{sent: now, offset: 5200, duration: 90000}}
	check := func(after time.Duration, event, state, timer string, warning bool) {
		t.Helper()
		res := Response{Status: map[string]any{"playback_state": "playing", "time": "1:20", "playing": true}}
		req := Request{Method: "status"}
		if event != "" {
			req = Request{Method: "playback.event", Event: event, callback: track, Player: &Player{Available: true}}
		}
		r.updatePlayback(req, &res, nil, now.Add(after))
		if res.Status["playback_state"] != state || res.Status["time"] != timer || res.Status["playing"] != (state == "playing") || (res.Status["playback_error"] != nil) != warning {
			t.Fatal(after, event, res.Status)
		}
	}
	check(0, "", "buffering", "0:05 / 1:30", false)
	check(20*time.Second, "", "buffering", "0:05 / 1:30", false)
	check(playbackStartTimeout, "", "buffering", "0:05 / 1:30", true)
	check(50*time.Second, "started", "playing", "0:05 / 1:30", false)
	check(55*time.Second, "started", "playing", "0:10 / 1:30", false)
	check(3*time.Minute, "", "playing", "1:30 / 1:30", false)
}

func TestPlaybackFailedAndRetried(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	// Behave like an older service that reports "playing" on dispatch.
	script := strings.Replace(playerScript, `*'"method":"playback.event"'*)`, `*'"event":"started"'*) echo '{"status":{"state":"running","connected":true}}';;
	*'"method":"playback.event"'*)`, 1)
	pkg := serviceFixture(t, "examples/soundcloud/plugin.base.json", script, nil)
	id := pkg.Manifest.ID
	serviceEdit(t, s, Edit{Operation: "install", ID: id}, pkg, script)
	done := make(chan struct{})
	out := &sound.Output{Done: done}
	ctx := sound.WithPlayer(sound.WithOutput(t.Context(), out), func(context.Context, sound.Request) error { return nil })
	get := func(state string, warning bool) {
		t.Helper()
		st, err := s.CallService(ctx, id, Request{Method: "status"})
		if err != nil || st.Status["state"] != "running" || st.Status["playback_state"] != state || (st.Status["playback_error"] != nil) != warning {
			t.Fatal(state, st.Status, err)
		}
	}
	play := Request{Method: "play", Args: map[string]any{"query": "demo"}}
	if _, err := s.CallService(ctx, id, play); err != nil {
		t.Fatal(err)
	}
	get("buffering", false)
	first := out.Current.Load()
	s.PlaybackEvent(ctx, first, "failed")
	next := out.Current.Load()
	if next == nil || next == first {
		t.Fatal("failed to retry")
	}
	s.PlaybackEvent(ctx, first, "started")
	get("buffering", true)
	s.PlaybackEvent(ctx, next, "started")
	get("playing", false)
	if _, err := s.CallService(ctx, id, Request{Method: "media", Args: map[string]any{"action": "pause"}}); err != nil {
		t.Fatal(err)
	}
	s.PlaybackEvent(ctx, next, "started")
	get("paused", false)
	close(done)
	get("stopped", true)
}

func TestMediaCancelledCallerDoesNotLoseServiceOrCrossReplies(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
  *'"method":"play"'*) echo yes >busy; while [ ! -f release ]; do sleep 0.01; done
     echo '{"status":{"state":"running"},"message":"late","playback":{"url":"https://example.org/late.m3u8","duration_ms":30000}}';;
  *'"method":"what"'*) echo '{"error":"test error","status":{"state":"running"}}';;
  *) echo "{\"message\":\"$$\",\"status\":{\"state\":\"running\"}}";;
  esac
done
`
	pkg := serviceFixture(t, "examples/soundcloud/plugin.base.json", script, nil)
	id := pkg.Manifest.ID
	serviceEdit(t, s, Edit{Operation: "install", ID: id}, pkg, script)
	r := s.service(id)
	st, err := r.call(t.Context(), Request{Method: "start"})
	if err != nil || st.Message == "" {
		t.Fatal(st, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pushed := make(chan struct{}, 1)
	ctx = sound.WithPlayer(sound.WithOutput(ctx, &sound.Output{}), func(context.Context, sound.Request) error { pushed <- struct{}{}; return nil })
	result := make(chan error, 1)
	go func() {
		_, err := r.call(ctx, Request{Method: "play", Args: map[string]any{"query": "test"}})
		result <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(r.dir, "busy")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("plugin did not receive request")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel blocked on plugin")
	}
	if err := os.WriteFile(filepath.Join(r.dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reply, err := r.call(t.Context(), Request{Method: "status"})
		if err != nil || reply.Message != st.Message || reply.Status["state"] != "running" || reply.Status["playback_state"] != "stopped" {
			t.Fatal("lost process or consumed the wrong reply", reply, err)
		}
		if _, err := r.call(t.Context(), Request{Method: "what"}); err == nil || err.Error() != "test error" {
			t.Fatal(err)
		}
	}
	if len(pushed) != 0 {
		t.Fatal("late audio was sent after cancellation")
	}
}

// The plugin's deadline still applies even when its caller has disappeared.
func TestMediaTransportDeadline(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	script := "#!/bin/sh\nread line\nexec sleep 10\n"
	pkg := serviceFixture(t, "examples/soundcloud/plugin.base.json", script, func(m *Manifest) {
		a := m.Actions["start"]
		a.TimeoutMS = 250
		m.Actions["start"] = a
	})
	id := pkg.Manifest.ID
	serviceEdit(t, s, Edit{Operation: "install", ID: id}, pkg, script)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := s.CallService(ctx, id, Request{Method: "start"}); err == nil {
		t.Fatal("accepted stalled service")
	}
	res, err := s.CallService(ctx, id, Request{Method: "status"})
	if err != nil || res.Status["state"] != "stopped" || res.Status["error"] == "" {
		t.Fatal(res, err)
	}
}
