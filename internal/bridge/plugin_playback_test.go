package bridge

import (
	"context"
	"encoding/json/v2"
	"testing"

	"github.com/coder/websocket"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/skrashevich/quasar-bridge/internal/sound"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

type eventHost struct {
	ExtensionHost
	events chan string
}

func (h eventHost) PlaybackEvent(ctx context.Context, track *sound.Track, event string) {
	h.events <- event
	if event == "finished" {
		_ = sound.Play(ctx, sound.Request{URL: "https://example.org/next.mp3"})
	}
}
func callbackFrame(t *testing.T, name string, payload map[string]any, raw bool) []byte {
	t.Helper()
	f := wire.Decode(soundInput(newID()), wire.ClientToServer)
	event := f.Client.GetEvent().GetTextInput().GetRequest().GetEvent()
	event.Text = nil
	event.Name = new(name)
	if raw {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		event.PayloadType = &common.TEvent_PayloadRaw{PayloadRaw: b}
	} else {
		p, err := structpb.NewStruct(payload)
		if err != nil {
			t.Fatal(err)
		}
		event.PayloadType = &common.TEvent_Payload{Payload: p}
	}
	return aa(f.Client)
}

func TestTrackCallbacksAndPanelOutput(t *testing.T) {
	host := eventHost{events: make(chan string, 5)}
	n, up, down := soundSession(t, &Engine{Extensions: host})
	monitor := new(SubscriptionMonitor)
	if sound.HasPlayer(monitor.WithPlayer(t.Context())) {
		t.Fatal("missing speaker")
	}
	session := monitor.NewSession(nil, nil, n)
	defer session.Close()
	second := monitor.NewSession(nil, nil, nil)
	if sound.HasPlayer(monitor.WithPlayer(t.Context())) {
		t.Fatal("ambiguous speaker")
	}
	second.Close()
	ctx := monitor.WithPlayer(t.Context())
	track := &sound.Track{Plugin: "example", ID: sound.NewStreamID(), Token: "local-test-identity"}
	sound.CurrentOutput(ctx).Current.Store(track)
	if err := sound.Play(ctx, sound.Request{URL: "http://127.0.0.1:9000/example.m3u8", Track: track, StreamID: track.ID, DurationMS: 60000, OffsetMS: 2500, Provider: "Player", Subtitle: "Artist"}); err != nil {
		t.Fatal(err)
	}
	d := nextSoundFrame(t, down).Server.GetEvent().GetPush().GetDirectives()[0]
	data := d.GetPayload().AsMap()
	stream := data["stream"].(map[string]any)
	if d.Name != "audio_play" || stream["format"] != "HLS" || stream["type"] != "Track" || stream["duration_ms"] != 60000.0 || stream["offset_ms"] != 2500.0 || data["provider_name"] != "Player" {
		t.Fatal(data)
	}
	callbacks := data["callbacks"].(map[string]any)
	fire := func(action string, raw bool) {
		t.Helper()
		cb := callbacks["on_"+action].(map[string]any)
		if err := n.Client(ctx, websocket.MessageBinary, callbackFrame(t, cb["name"].(string), cb["payload"].(map[string]any), raw)); err != nil {
			t.Fatal(err)
		}
		n.wg.Wait()
		if len(up) != 0 || nextSoundFrame(t, down).Server.GetEvent().GetInputStartAck() == nil || len(finalSoundDirectives(t, down)) != 0 {
			t.Fatal("callback leaked or produced speech")
		}
	}
	fire("started", true)
	if len(host.events) != 1 || <-host.events != "started" {
		t.Fatal("missing start")
	}
	fire("finished", false)
	if len(host.events) != 1 || <-host.events != "finished" || nextSoundFrame(t, down).Server.GetEvent().GetPush().GetDirectives()[0].Name != "audio_play" {
		t.Fatal("no continuation")
	}
	sound.CurrentOutput(ctx).Current.Store(nil)
	fire("finished", true)
	if len(host.events) != 0 || len(down) != 0 {
		t.Fatal("stale event delivered")
	}
	input := callbackFrame(t, trackEventPrefix+"finished", map[string]any{"events": []any{map[string]any{"playAudioEvent": map[string]any{"context": "remote"}}}}, false)
	if err := n.Client(ctx, websocket.MessageBinary, input); err != nil || len(up) != 1 {
		t.Fatal("intercepted cloud callback", err)
	}
}
