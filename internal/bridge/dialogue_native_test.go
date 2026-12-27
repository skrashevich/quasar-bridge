package bridge

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	app "github.com/skrashevich/quasar-go-genproto/proto/alice/library/client/protos"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	cancellation "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/cancel_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	eventsource "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/data/event_source"
)

func TestNativeDialogueSurvivesReconnectAndSeparatesDevices(t *testing.T) {
	calls := 0
	e := &Engine{LLM: completionFunc(func(_ context.Context, m []llm.Message, structured bool) (string, error) {
		if structured {
			return `{"route":"yandex"}`, nil
		}
		calls++
		if calls == 2 && (len(m) != 4 || m[1].Content != "о чём мы сегодня общались?") {
			t.Error("reconnected speaker lost context")
		}
		return "Сегодня говорили о музыке", nil
	})}
	turn := func(device, text string) string {
		t.Helper()
		done := make(chan string, 1)
		n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
			kind := wire.Decode(b, wire.ClientToServer).Kind()
			if kind == "TtsGenerate" || kind == "TextInput" {
				done <- kind
			}
			return nil
		}, func(context.Context, websocket.MessageType, []byte) error { return nil }, e)
		defer n.Close()
		input := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: newID()}, Event: &client.TClientMessage_TEvent_TextInput{TextInput: &request.TAliceRequestProto{Application: &app.TClientInfoProto{DeviceId: new(device)}, Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Text: new(text)}}}}}}}
		if err := n.Client(t.Context(), websocket.MessageBinary, aa(input)); err != nil {
			t.Fatal(err)
		}
		select {
		case k := <-done:
			return k
		case <-time.After(time.Second):
			t.Fatal("request never resolved")
			return ""
		}
	}
	if turn("speaker-a", "о чём мы сегодня общались?") != "TtsGenerate" {
		t.Fatal("first topic not local")
	}
	if turn("speaker-a", "а вчера?") != "TtsGenerate" {
		t.Fatal("followup lost local context")
	}
	if turn("speaker-b", "а вчера?") != "TextInput" || calls != 2 {
		t.Fatal("another device inherited context")
	}
	if turn("", "а вчера?") != "TextInput" {
		t.Fatal("anonymous connection inherited another device")
	}
}

func TestNativeIntonationInterruptionContinuesLLMDialogue(t *testing.T) {
	const openingQuestion = "расскажи про марс"
	const openingAnswer = "Марс — четвёртая планета от Солнца."
	const followup = "а какая там температура"
	const modelAnswer = "На Марсе в среднем около минус шестидесяти градусов."
	const homeAnswer = "В комнате двадцать градусов."
	const station = "test-station"
	const intonation = "intonation-interruption"
	const streamID = 73
	for _, tc := range []struct {
		name, source, followupDevice, wantAnswer   string
		cancel, closeStream, firstAtHome, cloudTTS bool
		wantHomeCalls, wantModelCalls              int
	}{
		{name: "paired", source: intonation, followupDevice: station, cancel: true, wantAnswer: modelAnswer, wantModelCalls: 2},
		{name: "after_stream_close", source: intonation, followupDevice: station, cancel: true, closeStream: true, wantAnswer: modelAnswer, wantModelCalls: 2},
		{name: "ordinary_voice_input", followupDevice: station, cancel: true, wantAnswer: homeAnswer, wantHomeCalls: 1, wantModelCalls: 1},
		{name: "without_cancellation", source: intonation, followupDevice: station, wantAnswer: homeAnswer, wantHomeCalls: 1, wantModelCalls: 1},
		{name: "different_device", source: intonation, followupDevice: "another-station", cancel: true, wantAnswer: homeAnswer, wantHomeCalls: 1, wantModelCalls: 1},
		{name: "suppressed_cloud_tts", source: intonation, followupDevice: station, cancel: true, cloudTTS: true, wantAnswer: homeAnswer, wantHomeCalls: 1, wantModelCalls: 1},
		{name: "interrupted_home_reply", source: intonation, followupDevice: station, cancel: true, firstAtHome: true, wantAnswer: homeAnswer, wantHomeCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var classifierCalls, homeCalls int
			var modelPrompts [][]llm.Message
			engine := &Engine{
				LLM: completionFunc(func(_ context.Context, messages []llm.Message, structured bool) (string, error) {
					if structured {
						classifierCalls++
						return `{"route":"home"}`, nil
					}
					modelPrompts = append(modelPrompts, slices.Clone(messages))
					if messages[len(messages)-1].Content == openingQuestion {
						return openingAnswer, nil
					}
					return modelAnswer, nil
				}),
				Home: homeFunc(func(context.Context, string) (string, error) {
					homeCalls++
					return homeAnswer, nil
				}),
			}
			routing := DefaultRoutingConfig()
			routing.Rules = []RoutingRule{
				{Name: "planet", Route: "llm", Match: RoutingMatch{ContainsAny: []string{"марс"}}},
				{Name: "home", Route: "home", Match: RoutingMatch{ContainsAny: []string{"температура", "включи свет"}}},
			}
			if err := engine.SetRouting(routing); err != nil {
				t.Fatal(err)
			}
			n, up, down := soundSession(t, engine)
			sendVoice := func(id, source, device, text string) {
				t.Helper()
				input := &request.TAliceRequestProto{
					Application: &app.TClientInfoProto{DeviceId: new(device)},
					Request:     &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}},
					EventSource: &eventsource.TEventSource{SourceName: new(source)},
				}
				message := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
					Header: &header.TEventHeader{MessageId: id},
					Event:  &client.TClientMessage_TEvent_VoiceInput{VoiceInput: input},
				}}}
				if err := n.Client(t.Context(), websocket.MessageBinary, aa(message)); err != nil {
					t.Fatal(err)
				}
				final := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
					Header: &header.TEventHeader{RefMessageId: id},
					Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
						EndOfUtt:    new(true),
						Recognition: []*recognition.TAsrRecognition{{Normalized: new(text)}},
					}},
				}}}
				sendCloudGate(t, n, aa(final))
			}

			firstQuestion, firstAnswer := openingQuestion, openingAnswer
			if tc.firstAtHome {
				firstQuestion, firstAnswer = "включи свет", homeAnswer
			}
			sendVoice("opening", "", station, firstQuestion)
			if got := airPlayListeningResponse(t, down).GetVoiceResponse().GetOutputSpeech().GetText(); got != firstAnswer {
				t.Fatalf("first response = %q, want %q", got, firstAnswer)
			}
			var speakID string
			for speakID == "" {
				if frame := nextSoundFrame(t, up); frame.Kind() == "TtsGenerate" {
					speakID = frame.Client.GetEvent().GetHeader().GetMessageId()
				}
			}
			if tc.cloudTTS {
				// The original cloud request can produce late TTS after local routing.
				sendCloudGate(t, n, cloudGateSpeak("opening", streamID))
				select {
				case frame := <-down:
					t.Fatalf("original cloud reply reached the speaker: %s", frame.Kind())
				default:
				}
			} else {
				sendCloudGate(t, n, cloudGateSpeak(speakID, streamID))
				if got := nextSoundFrame(t, down).Kind(); got != "TtsSpeak" {
					t.Fatalf("first response did not start speaking: %s", got)
				}
			}
			if tc.closeStream {
				// The device may still be playing buffered audio after the stream closes.
				sendCloudGate(t, n, cloudGateClose(speakID, streamID))
				if got := nextSoundFrame(t, down).Kind(); got != "StreamControl" {
					t.Fatalf("first response stream did not close: %s", got)
				}
			}
			if tc.cancel {
				// The Station 2 capture had no typed Interruption reason. Omit Reason here.
				cancel := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
					Header: &header.TEventHeader{MessageId: "cancel-opening"},
					Event:  &client.TClientMessage_TEvent_CancelRequest{CancelRequest: &cancellation.TCancelRequest{RequestMessageId: "opening"}},
				}}}
				if err := n.Client(t.Context(), websocket.MessageBinary, aa(cancel)); err != nil {
					t.Fatal(err)
				}
			}
			sendVoice("follow-up", tc.source, tc.followupDevice, followup)
			if got := airPlayListeningResponse(t, down).GetVoiceResponse().GetOutputSpeech().GetText(); got != tc.wantAnswer {
				t.Fatalf("follow-up response = %q, want %q", got, tc.wantAnswer)
			}
			if classifierCalls != 0 || homeCalls != tc.wantHomeCalls || len(modelPrompts) != tc.wantModelCalls {
				t.Fatalf("classifier calls = %d, home calls = %d, model calls = %d", classifierCalls, homeCalls, len(modelPrompts))
			}
			if tc.wantModelCalls == 2 {
				want := []llm.Message{
					{Role: "user", Content: openingQuestion},
					{Role: "assistant", Content: openingAnswer},
					{Role: "user", Content: followup},
				}
				if got := modelPrompts[1]; len(got) != 4 || !slices.EqualFunc(got[1:], want, func(got, want llm.Message) bool {
					return got.Role == want.Role && got.Content == want.Content
				}) {
					t.Fatalf("model prompt lost the interrupted exchange: %+v", got)
				}
			}
		})
	}
}
