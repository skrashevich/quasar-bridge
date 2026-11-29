package bridge

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	cancellation "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/cancel_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
)

func TestASRWordsAndMatchedUserStayBoundToRequest(t *testing.T) {
	type call struct{ question, system string }
	called := make(chan call, 2)
	cfg := dialogue.DefaultConfig()
	cfg.Enabled = false
	e := &Engine{Dialogue: dialogue.New(cfg), SpeakerContext: speakerConfig(true), LLM: completionFunc(func(_ context.Context, m []llm.Message, _ bool) (string, error) {
		called <- call{m[len(m)-1].Content, m[0].Content}
		return "ответ", nil
	})}
	asrWordsPolicy(t, e, "llm")
	forwarded := make(chan []byte, 2)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
		if wire.Decode(b, wire.ClientToServer).Kind() == "MatchedUser" {
			forwarded <- b
		}
		return nil
	}, func(context.Context, websocket.MessageType, []byte) error { return nil }, e)
	n.LLMUseASRWords, n.SpeakerContext = true, true
	defer n.Close()
	for _, tc := range []struct{ id, age, gender string }{{"a", "adult", "male"}, {"b", "child", "female"}} {
		matched := wire.Decode(speakerFrame(t), wire.ClientToServer).Client
		request := matched.GetEvent().GetMatchedUser()
		request.Header.RequestId = new("application-" + tc.id)
		request.GetRequest().GetEvent().BiometryClassification = &common.TBiometryClassification{Scores: []*common.TBiometryClassification_TClassificationResult{{ClassName: new(tc.age), Tag: new("children"), Confidence: new(0.99)}, {ClassName: new(tc.gender), Tag: new("gender"), Confidence: new(0.99)}}}
		frame := aa(matched)
		asrWordsSend(t, n, true, frame)
		if !bytes.Equal(asrWordsReceive(t, forwarded), frame) {
			t.Fatal("MatchedUser frame changed")
		}
		input := wire.Decode(asrWordsInput("VoiceInput", "wire-"+tc.id, ""), wire.ClientToServer).Client
		input.GetEvent().GetVoiceInput().Header.RequestId = new("application-" + tc.id)
		asrWordsSend(t, n, true, aa(input))
	}
	// Both classifications are present before either question resolves. Request A
	// must not inherit B just because B was recorded most recently.
	asrWordsSend(t, n, false, asrWordsResult("wire-a", "нормализованный a", true, "оригинал", "a"))
	result := wire.Decode(asrWordsResult("wire-b", "нормализованный b", true, "оригинал", "b"), wire.ServerToClient).Server
	result.GetEvent().Header = &header.TEventHeader{SubRequestRef: &header.TEventHeader_TSubRequestRef{RequestId: "application-b"}}
	asrWordsSend(t, n, false, aa(result))
	for range 2 {
		got := asrWordsReceive(t, called)
		if got.question == "оригинал a" {
			if !strings.Contains(got.system, "взрослый, мужчина") || strings.Contains(got.system, "ребёнок") {
				t.Error("A inherited another speaker")
			}
		} else if got.question == "оригинал b" {
			if !strings.Contains(got.system, "ребёнок, женщина") || strings.Contains(got.system, "взрослый") {
				t.Error("B inherited another speaker")
			}
		} else {
			t.Errorf("wrong Words: %q", got.question)
		}
		for _, id := range []string{"application-a", "application-b", fixtureRequestID} {
			if strings.Contains(got.system, id) {
				t.Error("request/profile identifier entered prompt")
			}
		}
	}
}

func TestASRWordsTextInputLateASRPreservesSpeakerContext(t *testing.T) {
	type call struct{ question, system string }
	called := make(chan call, 1)
	e := &Engine{SpeakerContext: speakerConfig(true), LLM: completionFunc(func(_ context.Context, m []llm.Message, _ bool) (string, error) {
		called <- call{m[len(m)-1].Content, m[0].Content}
		return "ответ", nil
	})}
	asrWordsPolicy(t, e, "yandex")
	forwarded := make(chan struct{}, 1)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
		if wire.Decode(b, wire.ClientToServer).Kind() == "TextInput" {
			forwarded <- struct{}{}
		}
		return nil
	}, func(context.Context, websocket.MessageType, []byte) error { return nil }, e)
	n.LLMUseASRWords, n.SpeakerContext = true, true
	defer n.Close()
	matched := wire.Decode(speakerFrame(t), wire.ClientToServer).Client
	request := matched.GetEvent().GetMatchedUser()
	request.Header.RequestId = new("application-text")
	request.GetRequest().GetEvent().BiometryClassification = &common.TBiometryClassification{Scores: []*common.TBiometryClassification_TClassificationResult{{ClassName: new("adult"), Tag: new("children"), Confidence: new(0.99)}, {ClassName: new("male"), Tag: new("gender"), Confidence: new(0.99)}}}
	asrWordsSend(t, n, true, aa(matched))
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
	if !strings.Contains(got.system, "взрослый, мужчина") {
		t.Error("TextInput fallback lost speaker context")
	}
	for _, id := range []string{"application-text", "wire-text", fixtureRequestID} {
		if strings.Contains(got.system, id) {
			t.Error("request/profile identifier entered prompt")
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
