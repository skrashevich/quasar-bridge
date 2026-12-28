package plugins

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/sound"
)

const playerScript = `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"stop"'*) echo '{"status":{"state":"stopped"}}'; exit 0;;
    *'"method":"media"'*) echo '{"status":{"state":"running","connected":true,"playback_state":"paused"},"playback":{"command":"pause"}}';;
    *'"method":"playback.event"'*) echo '{"status":{"state":"running","connected":true,"playing":true},"playback":{"url":"https://example.org/next.m3u8","duration_ms":40000}}';;
    *'"method":"play"'*|*'"method":"what"'*) echo '{"status":{"state":"running","connected":true,"playing":true},"playback":{"url":"https://example.org/one.m3u8","duration_ms":30000,"title":"Demo"}}';;
    *) echo '{"status":{"state":"running","connected":true,"playing":true}}';;
  esac
done
`

func TestManagedPlayback(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	pkg := serviceFixture(t, "examples/soundcloud/plugin.base.json", playerScript, nil)
	id := pkg.Manifest.ID
	item := serviceEdit(t, s, Edit{Operation: "install", ID: id}, pkg, playerScript).Item
	var got []sound.Request
	newPlayer := func() context.Context {
		ctx := sound.WithOutput(t.Context(), &sound.Output{Done: t.Context().Done()})
		return sound.WithPlayer(ctx, func(_ context.Context, r sound.Request) error { got = append(got, r); return nil })
	}
	ctx := newPlayer()
	if _, err := s.CallService(ctx, id, Request{Method: "what"}); err == nil || len(got) > 0 {
		t.Fatal("playback on read")
	}
	if _, err := s.CallService(t.Context(), id, Request{Method: "play", Args: map[string]any{"query": "demo"}}); err == nil {
		t.Fatal("accepted absent speaker")
	}
	res, err := s.PanelCall(ctx, id, item.ServiceKey(), new(0), map[string]any{"query": "demo"})
	raw, _ := json.Marshal(res)
	if err != nil || len(got) != 1 || got[0].Track == nil || strings.Contains(string(raw), "example.org") {
		t.Fatal(err, len(got), string(raw))
	}
	if _, ok := s.Media(newPlayer(), "pause"); ok {
		t.Fatal("claimed a different speaker")
	}
	first := got[0].Track
	s.PlaybackEvent(newPlayer(), first, "finished")
	if len(got) != 1 {
		t.Fatal("crossed speaker connections")
	}
	s.PlaybackEvent(ctx, first, "finished")
	s.PlaybackEvent(ctx, first, "finished")
	if len(got) != 2 || got[1].URL != "https://example.org/next.m3u8" {
		t.Fatal("missed or repeated continuation", got)
	}
	call, ok := s.Media(ctx, "pause")
	if !ok {
		t.Fatal("player not found")
	}
	if _, err = call(ctx); err != nil || len(got) != 3 || got[2].Command != "pause" {
		t.Fatal(got, err)
	}
	s.PlaybackEvent(ctx, got[1].Track, "finished")
	if len(got) != 3 {
		t.Fatal("advanced after pause")
	}
	if _, err = s.Call(ctx, "p_soundcloud_play", `{"query":"demo"}`); err != nil || len(got) != 4 {
		t.Fatal("tool", err)
	}
	other := sound.WithPlaybackState(ctx, sound.PlaybackState{Present: true, StreamID: "another-player"})
	if _, err = s.CallService(other, id, Request{Method: "media", Args: map[string]any{"action": "pause"}}); err == nil || len(got) != 4 {
		t.Fatal("stopped other player")
	}
	s.PlaybackEvent(ctx, got[3].Track, "finished")
	if len(got) != 4 {
		t.Fatal("advanced after replacement")
	}
}
