package bridge

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"time"

	"github.com/coder/websocket"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	push "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/push"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	"google.golang.org/protobuf/proto"

	"github.com/skrashevich/quasar-bridge/internal/sound"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

const trackMarker = "quasar-bridge/player/v1/"
const trackEventPrefix = "music_thin_client_on_"

// The speaker echoes a per-playback opaque value. Never put plugin settings,
// signed media URLs or a user's account identity into the callback payload.
func trackCallbacks(r sound.Request) map[string]any {
	callbacks := make(map[string]any, 4)
	for _, action := range []string{"started", "stopped", "finished", "failed"} {
		play := map[string]any{"context": trackMarker + r.Track.Token, "contextItem": r.StreamID, "playId": r.StreamID, "trackId": r.StreamID, "aliceRequestId": r.StreamID}
		if action == "stopped" {
			play["trackLengthSeconds"] = float64(r.DurationMS) / 1000
		}
		callbacks["on_"+action] = map[string]any{
			"name": trackEventPrefix + action, "type": "server_action", "is_led_silent": true, "ignore_answer": true,
			"payload": map[string]any{"@scenario_name": "HollywoodMusic", "@request_id": r.StreamID, "callback_flow_type": "Old", "events": []any{map[string]any{"playAudioEvent": play}}},
		}
	}
	return callbacks
}

type trackEvent struct{ action, id, token string }

// Consume malformed or stale callbacks bearing our marker locally. Pass
// unrelated cloud players' lifecycle messages through untouched.
func decodeTrackEvent(e *common.TEvent) (trackEvent, bool) {
	action, ok := strings.CutPrefix(e.GetName(), trackEventPrefix)
	if !ok {
		return trackEvent{}, false
	}
	var payload map[string]any
	owned := false
	if p := e.GetPayload(); p != nil {
		for _, item := range p.GetFields()["events"].GetListValue().GetValues() {
			value := item.GetStructValue().GetFields()["playAudioEvent"].GetStructValue().GetFields()["context"].GetStringValue()
			if strings.HasPrefix(value, trackMarker) {
				owned = true
				break
			}
		}
		if !owned || proto.Size(p) > 64<<10 {
			return trackEvent{}, owned
		}
		payload = p.AsMap()
	} else {
		raw := e.GetPayloadRaw()
		owned = bytes.Contains(raw, []byte(trackMarker))
		if !owned && bytes.Contains(raw, []byte{'\\'}) {
			d := jsontext.NewDecoder(bytes.NewReader(raw))
			for {
				v, err := d.ReadToken()
				if err != nil {
					break
				}
				if v.Kind() == '"' && strings.HasPrefix(v.String(), trackMarker) {
					owned = true
					break
				}
			}
		}
		if !owned || len(raw) > 64<<10 || json.Unmarshal(raw, &payload) != nil {
			return trackEvent{}, owned
		}
	}
	items, _ := payload["events"].([]any)
	if len(items) != 1 {
		return trackEvent{}, true
	}
	item, _ := items[0].(map[string]any)
	play, _ := item["playAudioEvent"].(map[string]any)
	marker, _ := play["context"].(string)
	id, _ := play["playId"].(string)
	token, ok := strings.CutPrefix(marker, trackMarker)
	if !ok {
		return trackEvent{}, true
	}
	switch action {
	case "started", "finished", "stopped", "failed":
		return trackEvent{action, id, token}, true
	}
	return trackEvent{}, true
}

// Lifecycle replies are silent. The device may ignore their directives, so
// the next track is sent as a separate Push over this same connection.
func (n *Native) trackEvent(req *request.TAliceRequestProto, id string, event trackEvent) error {
	if id == "" {
		return nil
	}
	if err := n.ack(&nativeRequest{ctx: n.ctx, id: id}); err != nil {
		return err
	}
	requestID := req.GetHeader().GetRequestId()
	if requestID == "" {
		requestID = id
	}
	answer := &response.TAliceResponseProto{
		Header:        &response.TAliceResponseProto_THeader{RequestId: new(requestID), ResponseId: new(newID()), DialogId: new(req.GetHeader().GetDialogId()), SequenceNumber: new(req.GetHeader().GetSequenceNumber())},
		VoiceResponse: &response.TAliceResponseProto_TVoiceResponse{},
		Response:      &response.TAliceResponseProto_TResponse{},
	}
	msg := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: id}, Event: &server.TServerMessage_TEvent_AliceResponse{AliceResponse: answer}}}}
	b, err := (wire.Frame{Server: msg, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err = n.down(n.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	handler, ok := n.extensions.(interface {
		PlaybackEvent(context.Context, *sound.Track, string)
	})
	t := sound.CurrentOutput(n.ctx).Current.Load()
	if !ok || t == nil || event.token != t.Token || event.id != t.ID {
		return nil
	}
	state := nativePlaybackState(req)
	n.wg.Go(func() {
		ctx, cancel := context.WithTimeout(n.ctx, 45*time.Second)
		defer cancel()
		ctx = sound.WithPlaybackState(ctx, state)
		handler.PlaybackEvent(sound.WithPlayer(ctx, n.pushSound), t, event.action)
	})
	return nil
}

// WithPlayer enables explicit service controls from the dashboard only when
// there is a single unambiguous native output.
func (m *SubscriptionMonitor) WithPlayer(ctx context.Context) context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sessions) == 1 {
		for _, session := range m.sessions {
			if n, ok := session.delegate.(*Native); ok && n.ctx.Err() == nil {
				return sound.WithPlayer(sound.WithOutput(ctx, sound.CurrentOutput(n.ctx)), n.pushSound)
			}
		}
	}
	return ctx
}

func (n *Native) pushSound(ctx context.Context, r sound.Request) error {
	if n.ctx.Err() != nil || r.AfterSpeech {
		return errors.New("speaker unavailable for direct playback")
	}
	d, err := makeSoundDirective(r)
	if err != nil {
		return err
	}
	msg := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID()}, Event: &server.TServerMessage_TEvent_Push{Push: &push.TPush{PushIds: []string{newID()}, Directives: []*soundDirective{d}}}}}}
	b, err := (wire.Frame{Server: msg, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.down(ctx, websocket.MessageBinary, b)
}
