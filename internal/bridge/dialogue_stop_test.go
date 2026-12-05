package bridge

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/sound"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

func TestDialogueStopRouting(t *testing.T) {
	for _, text := range []string{"стоп", "Алиса, стоп!", "Яндекс, хватит."} {
		e := &Engine{LocalDialogueStop: true}
		idle := sound.WithPlaybackState(t.Context(), sound.PlaybackState{Present: true, PlayerState: "Idle"})
		result, err := e.Resolve(idle, text)
		if err != nil || result.Route != "dialogue_stop" || result.Answer != "" {
			t.Fatalf("%q: result %+v, error %v", text, result, err)
		}
		ctx := sound.WithPlaybackState(t.Context(), sound.PlaybackState{Present: true, PlayerState: "Playing"})
		if d := e.Decide(ctx, text); d.Route != "yandex" || d.Rule != "speaker_playback" {
			t.Fatalf("music %q: decision %+v", text, d)
		}
	}
	for _, text := range []string{"не стоп", "стоп музыка", "что означает слово стоп"} {
		if isDialogueStop(text) {
			t.Fatalf("unexpected stop for %q", text)
		}
	}
}

func TestDialogueStopCancelsOnlyEarlierPendingLocalRequests(t *testing.T) {
	var ids []string
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, raw []byte) error {
		ids = append(ids, wire.Decode(raw, wire.ClientToServer).Client.GetEvent().GetCancelRequest().GetRequestMessageId())
		return nil
	}, nil, nil)
	defer n.Close()
	add := func(id string) *nativeRequest {
		ctx, cancel := context.WithCancel(n.ctx)
		request := &nativeRequest{id: id, ctx: reply.WithPolicy(ctx), cancel: cancel, expires: time.AfterFunc(time.Hour, func() {})}
		n.requests[id] = request
		return request
	}
	old := add("old")
	old.ttsID = "old-tts"
	cloud := add("cloud")
	cloud.cloud = true
	finished := add("finished")
	reply.Delivered(finished.ctx)
	stop := add("stop")
	n.listenTurn = stop
	n.cancelEarlierLocalRequests(stop)
	if !slices.Equal(ids, []string{"old", "old-tts"}) || !old.canceled || cloud.canceled || finished.canceled || stop.canceled {
		t.Fatalf("unexpected cancellations %v", ids)
	}
}
