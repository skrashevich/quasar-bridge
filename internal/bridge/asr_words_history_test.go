package bridge

import (
	"context"
	"testing"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/webaddress"
)

func TestASRWordsCloudReplayPreservesCanonicalWebsiteText(t *testing.T) {
	const normalized = "сайт example точка com"
	const words = "сайт example точка org"
	if webaddress.Normalize(normalized) == normalized {
		t.Fatal("fixture does not exercise website normalization")
	}
	s := dialogue.New(dialogue.DefaultConfig())
	e := &Engine{Dialogue: s}
	scope := dialogue.WithSpeaker(t.Context(), "website-replay")
	p := &nativeRequest{ctx: e.Prepare(scope), text: normalized, routingText: normalized, words: words, started: true}
	n := &Native{LLMUseASRWords: true}
	e.RecordDelivered(n.llmContext(p), n.llmQuestion(p), "ответ", true, false)
	ctx, _, ticket := s.Start(scope)
	if !s.CommitRetry(ctx, ticket, "другой ответ") {
		t.Fatal("retry failed")
	}
	if got := s.View(scope).Messages[0].Content; got != normalized {
		t.Errorf("cloud replay canonical text was preprocessed: %q, want %q", got, normalized)
	}
}

func TestASRWordsReplayControlsUseNormalizedText(t *testing.T) {
	for _, tc := range []struct {
		normalized, words string
		wantReplay        bool
	}{
		{"спроси нейросеть", "запроси модель", true},
		{"новый разговор", "другое высказывание", false},
	} {
		t.Run(tc.normalized, func(t *testing.T) {
			s := dialogue.New(dialogue.DefaultConfig())
			e := &Engine{Dialogue: s}
			scope := dialogue.WithSpeaker(t.Context(), "replay-controls")
			first := e.Prepare(scope)
			e.RecordDelivered(first, "предыдущий вопрос", "предыдущий ответ", true, false)
			current := dialogue.WithRoutingText(e.Prepare(scope), tc.normalized)
			e.RecordDelivered(current, tc.words, "ответ", true, false)
			ctx, _, ticket := s.Start(scope)
			replay, ok := s.Replay(ctx, ticket)
			if ok != tc.wantReplay || (ok && replay.Question != "предыдущий вопрос") {
				t.Errorf("Normalized control was overridden by Words: replay=%+v present=%v", replay, ok)
			}
		})
	}
}

// Exercise the real Native -> Engine -> dialogue path. Routing must see the
// normalized transcript on later turns, while answers retain the spoken words.
func TestNativeASRWordsRoutingHistoryIsNormalizedAndModelHistoryKeepsWords(t *testing.T) {
	const normalized = "объясни число 10"
	const words = "объясни число десять"
	const nextQuestion = "перечисли планеты солнечной системы"
	type completion struct {
		structured bool
		messages   []llm.Message
	}
	completed := make(chan completion, 8)
	e := &asrWordsRecordingEngine{
		Engine: &Engine{LLM: completionFunc(func(_ context.Context, messages []llm.Message, structured bool) (string, error) {
			completed <- completion{structured: structured, messages: append([]llm.Message(nil), messages...)}
			if structured {
				return `{"route":"llm"}`, nil
			}
			return "Тестовый ответ.", nil
		})},
		delivered: make(chan string, 8),
	}
	policy := DefaultRoutingConfig()
	policy.Rules = []RoutingRule{{Name: "first_turn", Route: "llm", Match: RoutingMatch{Regex: "^объясни число 10$"}}}
	policy.DefaultRoute = "yandex"
	policy.Classifier.Enabled = new(true)
	if err := e.SetRouting(policy); err != nil {
		t.Fatal(err)
	}
	send := func(context.Context, websocket.MessageType, []byte) error { return nil }
	n := NewNative(t.Context(), send, send, e)
	n.LLMUseASRWords = true
	defer n.Close()
	users := func(messages []llm.Message) []string {
		var out []string
		for _, message := range messages {
			if message.Role == "user" {
				out = append(out, message.Content)
			}
		}
		return out
	}

	asrWordsSend(t, n, true, asrWordsInput("VoiceInput", "history-first", ""))
	asrWordsSend(t, n, false, asrWordsResult("history-first", normalized, true, "объясни", "число", "десять"))
	first := asrWordsReceive(t, completed)
	if first.structured {
		t.Fatal("the first explicit rule unexpectedly invoked the classifier")
	}
	if got := users(first.messages); len(got) != 1 || got[0] != words {
		t.Errorf("first answer user content = %q, want [%q]", got, words)
	}
	// RecordDelivered runs after the response sender succeeds. Waiting for it
	// makes the next turn start after the first turn's history was committed.
	asrWordsReceive(t, e.delivered)

	asrWordsSend(t, n, true, asrWordsInput("TextInput", "history-second", nextQuestion))
	classified := asrWordsReceive(t, completed)
	if !classified.structured {
		t.Fatal("the unrelated second question did not invoke the classifier")
	}
	if got := users(classified.messages); len(got) != 2 || got[0] != normalized || got[1] != nextQuestion {
		t.Errorf("classifier user history = %q, want [%q %q]", got, normalized, nextQuestion)
	}
	second := asrWordsReceive(t, completed)
	if second.structured {
		t.Fatal("the classifier-selected LLM answer was another classifier request")
	}
	if got := users(second.messages); len(got) != 2 || got[0] != words || got[1] != nextQuestion {
		t.Errorf("second answer user history = %q, want [%q %q]", got, words, nextQuestion)
	}
	asrWordsReceive(t, e.delivered)
}
