package bridge

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	directives "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/directives"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	control "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/continue_request"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

func asrWordsInput(kind, id, text string) []byte {
	req := &request.TAliceRequestProto{Header: &request.TAliceRequestProto_THeader{RequestId: new(id)}, Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input), Text: new(text)}}}
	event := &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: id}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: req}}
	switch kind {
	case "SpeechInput":
		event.Event = &client.TClientMessage_TEvent_SpeechInput{SpeechInput: req}
	case "TextInput":
		event.Event = &client.TClientMessage_TEvent_TextInput{TextInput: req}
	}
	return aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: event}})
}

func asrWordsResult(id, normalized string, final bool, words ...string) []byte {
	r := &recognition.TAsrRecognition{Normalized: new(normalized)}
	for _, word := range words {
		r.Words = append(r.Words, &recognition.TAsrRecognition_TWord{Value: new(word)})
	}
	return aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{RefMessageId: id}, Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{EndOfUtt: new(final), Recognition: []*recognition.TAsrRecognition{r}}}}}})
}

func asrWordsCloudAnswer(id, text string) []byte {
	return aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{RefMessageId: id}, Event: &server.TServerMessage_TEvent_AliceResponse{AliceResponse: &response.TAliceResponseProto{Response: &response.TAliceResponseProto_TResponse{Directives: []*directives.TDirective{{Type: "client_action", Name: "tts_play_placeholder"}}}, VoiceResponse: &response.TAliceResponseProto_TVoiceResponse{OutputSpeech: &response.TAliceResponseProto_TVoiceResponse_TOutputSpeech{Text: new(text)}}}}}}})
}

func asrWordsReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("native request did not complete")
		var zero T
		return zero
	}
}

func asrWordsPolicy(t *testing.T, e *Engine, route string) {
	t.Helper()
	policy := DefaultRoutingConfig()
	policy.Rules, policy.DefaultRoute, policy.Classifier.Enabled = nil, route, new(false)
	if err := e.SetRouting(policy); err != nil {
		t.Fatal(err)
	}
}

func asrWordsSend(t *testing.T, n *Native, fromClient bool, data []byte) {
	t.Helper()
	var err error
	if fromClient {
		err = n.Client(t.Context(), websocket.MessageBinary, data)
	} else {
		err = n.Server(t.Context(), websocket.MessageBinary, data)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestNativeASRWordsPreserveYandexFrames(t *testing.T) {
	for _, kind := range []string{"VoiceInput", "SpeechInput", "TextInput"} {
		t.Run(kind, func(t *testing.T) {
			var baseline [][]byte
			for _, enabled := range []bool{false, true} {
				e := new(Engine)
				asrWordsPolicy(t, e, "yandex")
				up, down := make(chan []byte, 8), make(chan []byte, 8)
				n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error { up <- b; return nil }, func(_ context.Context, _ websocket.MessageType, b []byte) error { down <- b; return nil }, e)
				defer n.Close()
				n.LLMUseASRWords = enabled
				input := asrWordsInput(kind, "asr-words", "")
				if kind == "TextInput" {
					input = asrWordsInput(kind, "asr-words", "число 10")
				}
				asrWordsSend(t, n, true, input)
				frames := [][]byte{asrWordsReceive(t, up)}
				if kind != "TextInput" {
					continuation := aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "continue"}, Event: &client.TClientMessage_TEvent_ContinueRequest{ContinueRequest: &control.TContinueRequest{RequestMessageId: "asr-words"}}}}})
					asrWordsSend(t, n, true, continuation)
					result := asrWordsResult("asr-words", "число 10", true, "число", "десять")
					asrWordsSend(t, n, false, result)
					frames = append(frames, asrWordsReceive(t, up))
					if !bytes.Equal(frames[1], continuation) || !bytes.Equal(asrWordsReceive(t, down), result) {
						t.Fatal("cloud continuation or incoming ASR frame changed")
					}
				} else if !bytes.Equal(frames[0], input) {
					t.Fatal("text input changed")
				}
				n.Close()
				if !enabled {
					baseline = frames
					continue
				}
				for i := range frames {
					if !bytes.Equal(frames[i], baseline[i]) {
						t.Fatalf("enabling Words changed outgoing frame %d", i)
					}
				}
			}
		})
	}
}

func TestNativeASRWordsKeepHomeInputNormalized(t *testing.T) {
	called := make(chan string, 1)
	e := &Engine{Home: homeFunc(func(_ context.Context, text string) (string, error) {
		called <- text
		return "Включено", nil
	})}
	asrWordsPolicy(t, e, "home")
	send := func(context.Context, websocket.MessageType, []byte) error { return nil }
	n := NewNative(t.Context(), send, send, e)
	n.LLMUseASRWords = true
	defer n.Close()
	asrWordsSend(t, n, true, asrWordsInput("VoiceInput", "home", ""))
	asrWordsSend(t, n, false, asrWordsResult("home", "включи свет номер 10", true, "включи", "свет", "номер", "десять"))
	if got := asrWordsReceive(t, called); got != "включи свет номер 10" {
		t.Fatalf("Home received %q", got)
	}
}

func TestNativeASRWordsUseFinalResultOnly(t *testing.T) {
	called := make(chan string, 1)
	e := &Engine{LLM: completionFunc(func(_ context.Context, messages []llm.Message, _ bool) (string, error) {
		called <- messages[len(messages)-1].Content
		return "ответ", nil
	})}
	asrWordsPolicy(t, e, "llm")
	send := func(context.Context, websocket.MessageType, []byte) error { return nil }
	n := NewNative(t.Context(), send, send, e)
	n.LLMUseASRWords = true
	defer n.Close()
	asrWordsSend(t, n, true, asrWordsInput("VoiceInput", "final", ""))
	asrWordsSend(t, n, false, asrWordsResult("final", "частичный", false, "частичный"))
	n.mu.Lock()
	started := n.requests["final"].started
	n.mu.Unlock()
	if started {
		t.Fatal("partial ASR started resolution")
	}
	asrWordsSend(t, n, false, asrWordsResult("final", "число 10", true, "число", "десять"))
	if got := asrWordsReceive(t, called); got != "число десять" {
		t.Fatalf("LLM received %q", got)
	}
}

type asrWordsRecordingEngine struct {
	*Engine
	delivered chan string
}

func (e *asrWordsRecordingEngine) RecordDelivered(ctx context.Context, question, answer string, final, action bool) {
	e.Engine.RecordDelivered(ctx, question, answer, final, action)
	e.delivered <- question
}

func TestNativeASRWordsFallbackAndRetry(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, retry := range []bool{false, true} {
			t.Run(map[bool]string{false: "normalized", true: "words"}[enabled]+"/"+map[bool]string{false: "fallback", true: "retry"}[retry], func(t *testing.T) {
				called := make(chan string, 2)
				e := &asrWordsRecordingEngine{Engine: &Engine{LLM: completionFunc(func(_ context.Context, messages []llm.Message, _ bool) (string, error) {
					called <- messages[len(messages)-1].Content
					return "ответ", nil
				})}, delivered: make(chan string, 8)}
				asrWordsPolicy(t, e.Engine, "yandex")
				continued := make(chan struct{}, 1)
				n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
					if wire.Decode(b, wire.ClientToServer).Kind() == "ContinueRequest" {
						continued <- struct{}{}
					}
					return nil
				}, func(context.Context, websocket.MessageType, []byte) error { return nil }, e)
				n.LLMUseASRWords = enabled
				defer n.Close()
				asrWordsSend(t, n, true, asrWordsInput("VoiceInput", "question", ""))
				asrWordsSend(t, n, false, asrWordsResult("question", "объясни слово ж****", true, "объясни", "слово", "жопа"))
				asrWordsReceive(t, continued)
				want := "объясни слово ж****"
				if enabled {
					want = "объясни слово жопа"
				}
				if retry {
					asrWordsSend(t, n, false, asrWordsCloudAnswer("question", "Ответ Яндекса"))
					if got := asrWordsReceive(t, e.delivered); got != want {
						t.Fatalf("saved retry question = %q, want %q", got, want)
					}
					asrWordsSend(t, n, true, asrWordsInput("TextInput", "retry", "спроси нейросеть"))
				} else {
					asrWordsSend(t, n, false, asrWordsCloudAnswer("question", "Я не могу ответить на этот вопрос."))
				}
				if got := asrWordsReceive(t, called); got != want {
					t.Fatalf("LLM received %q, want %q", got, want)
				}
			})
		}
	}
}
