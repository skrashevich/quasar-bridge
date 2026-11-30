package bridge

import (
	"context"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	cancellation "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/cancel_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
)

func TestASRWordsStayBoundToRequest(t *testing.T) {
	called := make(chan string, 2)
	cfg := dialogue.DefaultConfig()
	cfg.Enabled = false
	e := &Engine{Dialogue: dialogue.New(cfg), LLM: completionFunc(func(_ context.Context, m []llm.Message, _ bool) (string, error) {
		called <- m[len(m)-1].Content
		return "ответ", nil
	})}
	asrWordsPolicy(t, e, "llm")
	send := func(context.Context, websocket.MessageType, []byte) error { return nil }
	n := NewNative(t.Context(), send, send, e)
	n.LLMUseASRWords = true
	defer n.Close()
	for _, tc := range []struct{ kind, id string }{{"VoiceInput", "a"}, {"SpeechInput", "b"}} {
		input := wire.Decode(asrWordsInput(tc.kind, "wire-"+tc.id, ""), wire.ClientToServer).Client
		req := input.GetEvent().GetVoiceInput()
		if tc.kind == "SpeechInput" {
			req = input.GetEvent().GetSpeechInput()
		}
		req.Header.RequestId = new("application-" + tc.id)
		asrWordsSend(t, n, true, aa(input))
	}
	// Reverse ASR delivery order and use both application and wire references.
	result := wire.Decode(asrWordsResult("unused", "нормализованный b", true, "оригинал", "b"), wire.ServerToClient).Server
	result.GetEvent().Header = &header.TEventHeader{SubRequestRef: &header.TEventHeader_TSubRequestRef{RequestId: "application-b"}}
	asrWordsSend(t, n, false, aa(result))
	asrWordsSend(t, n, false, asrWordsResult("wire-a", "нормализованный a", true, "оригинал", "a"))
	seen := map[string]int{}
	for range 2 {
		seen[asrWordsReceive(t, called)]++
	}
	if seen["оригинал a"] != 1 || seen["оригинал b"] != 1 {
		t.Fatalf("Words crossed request boundaries: %v", seen)
	}
	n.Close()
	if len(called) != 0 {
		t.Fatal("duplicate completion")
	}
}

func TestASRWordsTextInputLateASRPreservesRequestContext(t *testing.T) {
	type contextKey struct{}
	type call struct {
		question, system string
		marker           any
	}
	called := make(chan call, 1)
	e := &Engine{LLM: completionFunc(func(ctx context.Context, m []llm.Message, _ bool) (string, error) {
		called <- call{m[len(m)-1].Content, m[0].Content, ctx.Value(contextKey{})}
		return "ответ", nil
	})}
	asrWordsPolicy(t, e, "yandex")
	forwarded := make(chan struct{}, 1)
	ctx := context.WithValue(t.Context(), contextKey{}, "request-marker")
	n := NewNative(ctx, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		if wire.Decode(b, wire.ClientToServer).Kind() == "TextInput" {
			forwarded <- struct{}{}
		}
		return nil
	}, func(context.Context, websocket.MessageType, []byte) error { return nil }, e)
	n.LLMUseASRWords = true
	defer n.Close()
	input := wire.Decode(asrWordsInput("TextInput", "wire-text", "введённый текст"), wire.ClientToServer).Client
	input.GetEvent().GetTextInput().Header.RequestId = new("application-text")
	asrWordsSend(t, n, true, aa(input))
	asrWordsReceive(t, forwarded)
	asrWordsSend(t, n, false, asrWordsResult("wire-text", "поздний нормализованный текст", true, "поздние", "слова"))
	asrWordsSend(t, n, false, asrWordsCloudAnswer("wire-text", "Я не могу ответить на этот вопрос."))
	got := asrWordsReceive(t, called)
	if got.question != "введённый текст" {
		t.Errorf("late ASR replaced TextInput: %q", got.question)
	}
	if got.marker != "request-marker" {
		t.Error("TextInput fallback lost request context")
	}
	for _, id := range []string{"application-text", "wire-text"} {
		if strings.Contains(got.system, id) {
			t.Error("request identifier entered prompt")
		}
	}
}

func TestASRWordsCanceledAndReconnectedRequestsStayIsolated(t *testing.T) {
	called := make(chan string, 4)
	canceled := make(chan struct{}, 1)
	cfg := dialogue.DefaultConfig()
	cfg.Enabled = false
	e := &Engine{Dialogue: dialogue.New(cfg), LLM: completionFunc(func(ctx context.Context, m []llm.Message, _ bool) (string, error) {
		q := m[len(m)-1].Content
		called <- q
		if q == "отменяемый оригинал" {
			<-ctx.Done()
			canceled <- struct{}{}
			return "", ctx.Err()
		}
		return "ответ", nil
	})}
	asrWordsPolicy(t, e, "llm")
	send := func(context.Context, websocket.MessageType, []byte) error { return nil }
	n := NewNative(t.Context(), send, send, e)
	n.LLMUseASRWords = true
	asrWordsSend(t, n, true, asrWordsInput("VoiceInput", "reused", ""))
	asrWordsSend(t, n, false, asrWordsResult("reused", "маска", true, "отменяемый", "оригинал"))
	if asrWordsReceive(t, called) != "отменяемый оригинал" {
		t.Fatal("wrong first request")
	}
	frame := aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "cancel"}, Event: &client.TClientMessage_TEvent_CancelRequest{CancelRequest: &cancellation.TCancelRequest{RequestMessageId: "reused"}}}}})
	asrWordsSend(t, n, true, frame)
	asrWordsReceive(t, canceled)
	asrWordsSend(t, n, false, asrWordsResult("reused", "поздний", true, "чужой"))
	n.Close()
	n = NewNative(t.Context(), send, send, e)
	n.LLMUseASRWords = true
	defer n.Close()
	asrWordsSend(t, n, false, asrWordsResult("reused", "старый", true, "старый", "оригинал"))
	asrWordsSend(t, n, true, asrWordsInput("SpeechInput", "reused", ""))
	asrWordsSend(t, n, false, asrWordsResult("reused", "новая маска", true, "новый", "оригинал"))
	if got := asrWordsReceive(t, called); got != "новый оригинал" {
		t.Errorf("reconnected request inherited %q", got)
	}
	n.Close()
	if len(called) != 0 {
		t.Error("canceled or orphaned ASR started another LLM request")
	}
}
