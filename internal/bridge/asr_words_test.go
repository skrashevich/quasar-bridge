package bridge

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"

	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

// Synthetic protocol input proves Bridge behavior, not the cloud's ASR behavior.
func TestASRWordsEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name, normalized, words, alternative, aggregate, text, want string
		useWords, normalizedRoutingOnly                             bool
	}{
		{name: "unmasked_normalized", normalized: "объясни слово жопа", want: "объясни слово жопа"},
		{name: "masked_normalized_wins_over_words", normalized: "объясни слово ж****", words: "объясни слово жопа", want: "объясни слово ж****"},
		{name: "words_when_normalized_empty", words: "жопа", want: "жопа"},
		{name: "other_hypothesis_ignored", normalized: "ж****", alternative: "жопа", want: "ж****"},
		{name: "aggregate_ignored", normalized: "ж****", aggregate: "жопа", want: "ж****"},
		{name: "text_input", text: "объясни слово жопа", want: "объясни слово жопа"},
		{name: "original_words_to_llm", normalized: "объясни слово ж****", words: "объясни слово жопа", useWords: true, want: "объясни слово жопа"},
		{name: "normalized_routes_words_answer", normalized: "число 10", words: "число десять", useWords: true, normalizedRoutingOnly: true, want: "число десять"},
		{name: "blank_words_use_normalized", normalized: "число 10", words: "   ", useWords: true, want: "число 10"},
		{name: "other_words_hypothesis_ignored", normalized: "ж****", alternative: "жопа", useWords: true, want: "ж****"},
		{name: "missing_words_do_not_guess", normalized: "ж****", useWords: true, want: "ж****"},
		{name: "masked_words_do_not_guess", normalized: "ж****", words: "ж****", alternative: "жопа", useWords: true, want: "ж****"},
		{name: "text_input_with_words_setting", text: "объясни слово жопа", useWords: true, want: "объясни слово жопа"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received := make(chan string, 1)
			synthesized := make(chan string, 1)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					t.Errorf("unexpected LLM path: %s", r.URL.Path)
				}
				var body struct {
					Messages []llm.Message `json:"messages"`
				}
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Error(err)
				}
				for _, m := range body.Messages {
					if m.Role == "user" {
						received <- m.Content
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"жопа"},"finish_reason":"stop"}]}`))
			}))
			defer api.Close()
			e := &Engine{LLM: &llm.Client{BaseURL: api.URL + "/v1", Model: "synthetic"}}
			policy := DefaultRoutingConfig()
			policy.Rules, policy.DefaultRoute, policy.Classifier.Enabled = nil, "llm", new(false)
			if tc.normalizedRoutingOnly {
				policy.DefaultRoute = "yandex"
				policy.Rules = []RoutingRule{{Name: "normalized_only", Route: "llm", Match: RoutingMatch{Regex: "^число 10$"}}}
			}
			if err := e.SetRouting(policy); err != nil {
				t.Fatal(err)
			}
			send := func(context.Context, websocket.MessageType, []byte) error { return nil }
			up := func(_ context.Context, _ websocket.MessageType, data []byte) error {
				if tts := wire.Decode(data, wire.ClientToServer).Client.GetEvent().GetTtsGenerate(); tts != nil {
					synthesized <- tts.GetText()
				}
				return nil
			}
			n := NewNative(t.Context(), up, send, e)
			n.LLMUseASRWords = tc.useWords
			defer n.Close()
			req := &request.TAliceRequestProto{Header: &request.TAliceRequestProto_THeader{RequestId: new("audit")}, Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}}}
			ev := &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "audit"}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: req}}
			if tc.text != "" {
				req.Request.Event.Text = new(tc.text)
				ev.Event = &client.TClientMessage_TEvent_TextInput{TextInput: req}
			}
			if err := n.Client(t.Context(), websocket.MessageBinary, aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: ev}})); err != nil {
				t.Fatal(err)
			}
			if tc.text == "" {
				r := &recognition.TAsrRecognition{Normalized: new(tc.normalized)}
				if tc.words != "" {
					for _, word := range strings.Split(tc.words, " ") {
						r.Words = append(r.Words, &recognition.TAsrRecognition_TWord{Value: new(word)})
					}
				}
				result := &asr.TAsrResult{EndOfUtt: new(true), Recognition: []*recognition.TAsrRecognition{r}}
				if tc.alternative != "" {
					result.Recognition = append(result.Recognition, &recognition.TAsrRecognition{Normalized: new(tc.alternative), Words: []*recognition.TAsrRecognition_TWord{{Value: new(tc.alternative)}}})
				}
				if tc.aggregate != "" {
					result.AggregatedRecognition = &recognition.TAggregatedRecognition{RecognizedText: new(tc.aggregate), IsFinal: new(true)}
				}
				frame := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{RefMessageId: "audit"}, Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: result}}}}
				if err := n.Server(t.Context(), websocket.MessageBinary, aa(frame)); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case got := <-received:
				if got != tc.want {
					t.Fatalf("HTTP LLM user content = %q, want %q", got, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("LLM did not receive the request")
			}
			select {
			case got := <-synthesized:
				if got != "жопа" {
					t.Fatalf("outbound native TTS text = %q", got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("native TTS request was not generated")
			}
		})
	}
}
