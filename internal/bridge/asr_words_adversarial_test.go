package bridge

import (
	"context"
	"testing"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	asrcommon "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

func TestASRWordsFreezeCloudQuestion(t *testing.T) {
	for _, kind := range []string{"VoiceInput", "SpeechInput", "TextInput"} {
		for _, retry := range []bool{false, true} {
			for _, late := range []string{"different", "missing"} {
				t.Run(kind+"/"+map[bool]string{false: "fallback", true: "retry"}[retry]+"/"+late, func(t *testing.T) {
					called := make(chan string, 4)
					e := &asrWordsRecordingEngine{Engine: &Engine{LLM: completionFunc(func(_ context.Context, messages []llm.Message, _ bool) (string, error) {
						called <- messages[len(messages)-1].Content
						return "ответ", nil
					})}, delivered: make(chan string, 8)}
					asrWordsPolicy(t, e.Engine, "yandex")
					continued := make(chan struct{}, 2)
					n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
						k := wire.Decode(b, wire.ClientToServer).Kind()
						if k == "ContinueRequest" || k == "TextInput" {
							continued <- struct{}{}
						}
						return nil
					}, func(context.Context, websocket.MessageType, []byte) error { return nil }, e)
					n.LLMUseASRWords = true
					defer n.Close()
					inputText, want := "", "исходный оригинал"
					if kind == "TextInput" {
						inputText = "введённый текст"
						want = inputText
					}
					asrWordsSend(t, n, true, asrWordsInput(kind, "question", inputText))
					if kind != "TextInput" {
						asrWordsSend(t, n, false, asrWordsResult("question", "нормализованный текст", true, "исходный", "оригинал"))
					}
					asrWordsReceive(t, continued)
					normalized := "нормализованный текст"
					if kind == "TextInput" {
						normalized = "другой поздний нормализованный текст"
					}
					var words []string
					if late == "different" {
						words = []string{"чужой", "поздний", "текст"}
					}
					asrWordsSend(t, n, false, asrWordsResult("question", normalized, true, words...))
					if retry {
						asrWordsSend(t, n, false, asrWordsCloudAnswer("question", "Ответ Яндекса"))
						if got := asrWordsReceive(t, e.delivered); got != want {
							t.Errorf("retry captured %q, want %q", got, want)
						}
						asrWordsSend(t, n, true, asrWordsInput("TextInput", "retry", "спроси нейросеть"))
					} else {
						asrWordsSend(t, n, false, asrWordsCloudAnswer("question", "Я не могу ответить на этот вопрос."))
					}
					if got := asrWordsReceive(t, called); got != want {
						t.Errorf("LLM received %q, want %q", got, want)
					}
				})
			}
		}
	}
}

func TestASRWordsTextInputQuestionUsesFrozenTextOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		n := &Native{LLMUseASRWords: enabled}
		p := &nativeRequest{ctx: t.Context(), text: "поздний текст", routingText: "введённый текст", words: "слова ASR", isText: true, started: true}
		want := p.text
		if enabled {
			want = p.routingText
		}
		if got := n.llmQuestion(p); got != want {
			t.Errorf("enabled=%v: question=%q, want %q", enabled, got, want)
		}
		if n.llmContext(p) != p.ctx {
			t.Errorf("enabled=%v: TextInput context changed", enabled)
		}
	}
}

func TestASRWordsDisabledDoesNotRetainUnmaskedText(t *testing.T) {
	send := func(context.Context, websocket.MessageType, []byte) error { return nil }
	n := NewNative(t.Context(), send, send, nil)
	defer n.Close()
	asrWordsSend(t, n, true, asrWordsInput("VoiceInput", "disabled", ""))
	asrWordsSend(t, n, false, asrWordsResult("disabled", "маска ****", true, "оригинальный", "текст"))
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.requests["disabled"].words != "" {
		t.Error("disabled setting retained original Words")
	}
}

func TestASRWordsMalformedFinalHypothesis(t *testing.T) {
	for _, tc := range []struct {
		name        string
		recognition []*asrcommon.TAsrRecognition
		code        asrcommon.EAsrResponseCode
		want        string
	}{
		{"nil hypothesis", []*asrcommon.TAsrRecognition{nil, {Words: []*asrcommon.TAsrRecognition_TWord{{Value: new("alternative")}}}}, 0, ""},
		{"nil and blank words", []*asrcommon.TAsrRecognition{{Normalized: new("нормализованный"), Words: []*asrcommon.TAsrRecognition_TWord{nil, {}, {Value: new(" ")}, {Value: new("первое")}, {Value: new("второе")}}}}, 0, "первое второе"},
		{"failed recognition", []*asrcommon.TAsrRecognition{{Normalized: new("нормализованный"), Words: []*asrcommon.TAsrRecognition_TWord{{Value: new("невалидное")}}}}, asrcommon.EAsrResponseCode(1), "нормализованный"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			send := func(context.Context, websocket.MessageType, []byte) error { return nil }
			n := NewNative(t.Context(), send, send, nil)
			n.LLMUseASRWords = true
			defer n.Close()
			asrWordsSend(t, n, true, asrWordsInput("VoiceInput", "malformed", ""))
			frame := aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{RefMessageId: "malformed"}, Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{EndOfUtt: new(true), ResponseCode: new(tc.code), Recognition: tc.recognition}}}}})
			asrWordsSend(t, n, false, frame)
			n.mu.Lock()
			defer n.mu.Unlock()
			if got := n.llmQuestion(n.requests["malformed"]); got != tc.want {
				t.Errorf("question=%q, want %q", got, tc.want)
			}
		})
	}
}
