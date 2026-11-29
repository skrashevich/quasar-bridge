package bridge

import (
	"context"
	"testing"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/configvoice"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

func TestASRWordsRetryProviderSelectionUsesNormalizedReplay(t *testing.T) {
	for _, tc := range []struct {
		name, normalized, words string
		configuration           bool
	}{
		{"words_only_looks_like_configuration", "расскажи про настройки 10 мостов", "расскажи про настройки десяти мостов", false},
		{"normalized_only_looks_like_configuration", "расскажи про настройки десяти мостов", "расскажи про настройки 10 мостов", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if configvoice.IsRequest(tc.normalized) != tc.configuration || configvoice.IsRequest(tc.words) == tc.configuration {
				t.Fatal("fixture must distinguish normalized and model configuration detection")
			}
			provider := ""
			checkQuestion := func(messages []llm.Message) {
				t.Helper()
				if got := messages[len(messages)-1].Content; got != tc.words {
					t.Errorf("retry answer lost Words: got %q, want %q", got, tc.words)
				}
			}
			e := &Engine{
				Configuration: true,
				LLM: completionFunc(func(_ context.Context, messages []llm.Message, _ bool) (string, error) {
					provider = "plain"
					checkQuestion(messages)
					return "Обычный ответ.", nil
				}),
				Assistant: prefixConfigurationCompleter{completionFunc(func(_ context.Context, messages []llm.Message, _ bool) (string, error) {
					provider = "configuration"
					checkQuestion(messages)
					return "Ответ по конфигурации.", nil
				})},
			}
			scope := dialogue.WithSpeaker(t.Context(), tc.name)
			first := dialogue.WithRoutingText(e.Prepare(scope), tc.normalized)
			e.RecordDelivered(first, tc.words, "Ответ до повтора.", true, false)
			if _, err := e.Resolve(scope, "спроси нейросеть"); err != nil {
				t.Fatal(err)
			}
			want := "plain"
			if tc.configuration {
				want = "configuration"
			}
			if provider != want {
				t.Errorf("retry provider = %q, want %q from Normalized", provider, want)
			}
		})
	}
}

func TestASRWordsWebsiteReplayPreservesUpstreamCanonicalText(t *testing.T) {
	const normalized = "расскажи о сайте abc.su"
	const words = "расскажи о сайте abc точка су"
	called := make(chan string, 2)
	s := dialogue.New(dialogue.DefaultConfig())
	e := &asrWordsRecordingEngine{
		Engine: &Engine{Dialogue: s, LLM: completionFunc(func(_ context.Context, messages []llm.Message, _ bool) (string, error) {
			called <- messages[len(messages)-1].Content
			return "Ответ модели.", nil
		})},
		delivered: make(chan string, 4),
	}
	asrWordsPolicy(t, e.Engine, "yandex")
	continued := make(chan struct{}, 1)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		if wire.Decode(data, wire.ClientToServer).Kind() == "ContinueRequest" {
			continued <- struct{}{}
		}
		return nil
	}, func(context.Context, websocket.MessageType, []byte) error { return nil }, e)
	n.LLMUseASRWords = true
	defer n.Close()
	asrWordsSend(t, n, true, asrWordsInput("VoiceInput", "website-first", ""))
	asrWordsSend(t, n, false, asrWordsResult("website-first", normalized, true, "расскажи", "о", "сайте", "abc", "точка", "су"))
	asrWordsReceive(t, continued)
	asrWordsSend(t, n, false, asrWordsCloudAnswer("website-first", "Ответ Яндекса."))
	asrWordsReceive(t, e.delivered)
	asrWordsSend(t, n, true, asrWordsInput("TextInput", "website-retry", "спроси нейросеть"))
	if got := asrWordsReceive(t, called); got != words {
		t.Errorf("retry model question = %q, want %q", got, words)
	}
	asrWordsReceive(t, e.delivered)
	n.mu.Lock()
	ctx := n.requests["website-retry"].ctx
	n.mu.Unlock()
	view := s.View(ctx)
	if len(view.Messages) != 2 || view.Messages[0].Content != normalized {
		t.Errorf("replayed canonical history = %+v, want original Normalized %q", view.Messages, normalized)
	}
}
