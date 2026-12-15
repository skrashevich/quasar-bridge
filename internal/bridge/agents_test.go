package bridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

const agentWord = "джарвис"

type musicFunc func(string) bool

func (f musicFunc) CanStartMusic(text string) bool { return f(text) }
func (musicFunc) StartMusic(context.Context, string) (string, error) {
	return "Включаю", nil
}

// agentRouting sends the wake word to the "jarvis" agent and everything else to
// the main LLM, without a classifier, so every request is decided by the rules.
func agentRouting() RoutingConfig {
	cfg := DefaultRoutingConfig()
	off := false
	cfg.Rules = []RoutingRule{{Name: "jarvis", Route: "llm", Agent: "jarvis", Match: RoutingMatch{WakeWords: []string{agentWord}}}}
	cfg.DefaultRoute = "llm"
	cfg.Classifier.Enabled = &off
	return cfg
}

type recorded struct {
	calls    int
	messages []llm.Message
}

func recording(answer string, into *recorded) completionFunc {
	return func(_ context.Context, messages []llm.Message, _ bool) (string, error) {
		into.calls++
		into.messages = messages
		return answer, nil
	}
}

func newAgentEngine(t *testing.T, main, jarvis *recorded) *Engine {
	t.Helper()
	e := &Engine{
		LLM:          recording("основной ответ", main),
		SystemPrompt: "основной промпт",
		Agents:       map[string]*Agent{"jarvis": {LLM: recording("ответ агента", jarvis), SystemPrompt: "промпт агента"}},
	}
	if err := e.SetRouting(agentRouting()); err != nil {
		t.Fatal(err)
	}
	return e
}

func ask(t *testing.T, e *Engine, ctx context.Context, text, wakeWord string) (RouteDecision, Resolution) {
	t.Helper()
	decision := e.DecideWithWakeWord(ctx, text, wakeWord)
	result, err := e.ResolveDecision(ctx, text, decision)
	if err != nil {
		t.Fatalf("%q: %v", text, err)
	}
	return decision, result
}

func TestRoutingRuleAgentValidation(t *testing.T) {
	rule := func(route, agent string) RoutingConfig {
		cfg := agentRouting()
		cfg.Rules[0].Route, cfg.Rules[0].Agent = route, agent
		return cfg
	}
	for _, tc := range []struct {
		name, route, agent string
		ok                 bool
	}{
		{"agent on llm rule", "llm", "jarvis", true},
		{"no agent", "llm", "", true},
		{"agent on home rule", "home", "jarvis", false},
		{"agent on yandex rule", "yandex", "jarvis", false},
		{"upper case name", "llm", "Jarvis", false},
		{"space in name", "llm", "my agent", false},
		{"name starts with dash", "llm", "-jarvis", false},
		{"too long name", "llm", strings.Repeat("a", 33), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileRouting(rule(tc.route, tc.agent))
			if (err == nil) != tc.ok {
				t.Fatalf("CompileRouting error = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

// The revision hashes the serialized rules; existing configurations must keep it.
func TestRulesWithoutAgentKeepTheirSerializedForm(t *testing.T) {
	data, err := json.Marshal(DefaultRoutingConfig())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"agent"`) {
		t.Fatalf("rules without an agent serialize the field: %s", data)
	}
}

func TestAgentChangesRoutingRevision(t *testing.T) {
	plain := agentRouting()
	plain.Rules[0].Agent = ""
	a, err := CompileRouting(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := CompileRouting(agentRouting())
	if err != nil {
		t.Fatal(err)
	}
	if a.Revision() == b.Revision() {
		t.Fatal("changing the agent must change the routing revision")
	}
}

func TestPreviewReportsAgent(t *testing.T) {
	policy, err := CompileRouting(agentRouting())
	if err != nil {
		t.Fatal(err)
	}
	if d := policy.Preview("привет", agentWord); d.Route != "llm" || d.Agent != "jarvis" || d.Rule != "jarvis" {
		t.Fatalf("wake word decision: %+v", d)
	}
	if d := policy.Preview("привет", ""); d.Route != "llm" || d.Agent != "" {
		t.Fatalf("decision without the word: %+v", d)
	}
	if d := policy.Preview("привет", "другое"); d.Agent != "" {
		t.Fatalf("another word chose an agent: %+v", d)
	}
}

func TestAgentAnswersInsteadOfMainLLM(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	d, got := ask(t, e, t.Context(), "Расскажи про Рим", agentWord)
	if d.Route != "llm" || d.Agent != "jarvis" || got.Answer != "ответ агента" {
		t.Fatalf("decision=%+v result=%+v", d, got)
	}
	if main.calls != 0 || jarvis.calls != 1 {
		t.Fatalf("backends: main=%d agent=%d", main.calls, jarvis.calls)
	}
	if !strings.HasPrefix(jarvis.messages[0].Content, "промпт агента") || jarvis.messages[len(jarvis.messages)-1].Content != "Расскажи про Рим" {
		t.Fatalf("agent request: %+v", jarvis.messages)
	}
	_, got = ask(t, e, t.Context(), "Расскажи про Рим", "")
	if got.Answer != "основной ответ" || main.calls != 1 || jarvis.calls != 1 {
		t.Fatalf("request without the word: %+v main=%d agent=%d", got, main.calls, jarvis.calls)
	}
	if !strings.HasPrefix(main.messages[0].Content, "основной промпт") {
		t.Fatalf("main prompt: %+v", main.messages)
	}
}

func TestAgentInheritsMainSystemPrompt(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	e.Agents["jarvis"].SystemPrompt = ""
	ask(t, e, t.Context(), "Расскажи про Рим", agentWord)
	if !strings.HasPrefix(jarvis.messages[0].Content, "основной промпт") {
		t.Fatalf("agent without its own prompt: %q", jarvis.messages[0].Content)
	}
}

func TestFollowupStaysWithAgentAndHistoryNeverCrossesAgents(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	ctx := dialogue.WithSpeaker(t.Context(), "kitchen")

	ask(t, e, ctx, "Расскажи про Рим", agentWord)
	d, _ := ask(t, e, ctx, "А почему?", "")
	if d.Route != "llm" || d.Agent != "jarvis" || d.Source != "dialogue" {
		t.Fatalf("followup was not kept by the agent: %+v", d)
	}
	if jarvis.calls != 2 || main.calls != 0 || len(jarvis.messages) != 4 || jarvis.messages[1].Content != "Расскажи про Рим" {
		t.Fatalf("followup lost the agent conversation: main=%d agent=%d %+v", main.calls, jarvis.calls, jarvis.messages)
	}

	// An unrelated request without the word goes to the main LLM and must not see the agent's history.
	d, _ = ask(t, e, ctx, "Расскажи про Париж", "")
	if d.Agent != "" || main.calls != 1 || len(main.messages) != 2 {
		t.Fatalf("main LLM saw the agent history: %+v calls=%d %+v", d, main.calls, main.messages)
	}
	// Returning to the agent starts a fresh conversation as well.
	ask(t, e, ctx, "Расскажи про Лондон", agentWord)
	if jarvis.calls != 3 || len(jarvis.messages) != 2 {
		t.Fatalf("agent saw the main history: calls=%d %+v", jarvis.calls, jarvis.messages)
	}
}

// An Alice refusal falls back to the main LLM without a routing decision.
func TestRefusalFallbackDoesNotSeeAgentHistory(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	ctx := dialogue.WithSpeaker(t.Context(), "kitchen")
	ask(t, e, ctx, "Расскажи про Рим", agentWord)
	if _, err := e.Fallback(ctx, "Расскажи про Париж"); err != nil {
		t.Fatal(err)
	}
	if main.calls != 1 || len(main.messages) != 2 {
		t.Fatalf("main LLM saw the agent history: calls=%d %+v", main.calls, main.messages)
	}
	if d := e.Decide(ctx, "А почему?"); d.Agent != "" {
		t.Fatalf("history still belongs to the agent: %+v", d)
	}
}

func TestAgentConversationBelongsToItsSpeaker(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	ask(t, e, dialogue.WithSpeaker(t.Context(), "kitchen"), "Расскажи про Рим", agentWord)
	other := dialogue.WithSpeaker(t.Context(), "bedroom")
	if d := e.Decide(other, "А почему?"); d.Agent != "" {
		t.Fatalf("another speaker inherited the agent: %+v", d)
	}
}

func TestResetClearsAgentConversation(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	ctx := dialogue.WithSpeaker(t.Context(), "kitchen")
	ask(t, e, ctx, "Расскажи про Рим", agentWord)
	if _, got := ask(t, e, ctx, "начни новый разговор", ""); got.Answer != "Начинаем новый разговор." {
		t.Fatalf("reset: %+v", got)
	}
	if d := e.Decide(ctx, "А почему?"); d.Agent != "" {
		t.Fatalf("reset kept the agent: %+v", d)
	}
}

func TestUnknownAgentFailsWithoutFallingBackToMainLLM(t *testing.T) {
	var main recorded
	e := &Engine{LLM: recording("основной ответ", &main)}
	if err := e.SetRouting(agentRouting()); err != nil {
		t.Fatal(err)
	}
	decision := e.DecideWithWakeWord(t.Context(), "Расскажи про Рим", agentWord)
	if _, err := e.ResolveDecision(t.Context(), "Расскажи про Рим", decision); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v", err)
	}
	if main.calls != 0 {
		t.Fatal("a question for an agent reached the main LLM")
	}
}

func TestAgentTTSMarkupIsIndependentOfMainLLM(t *testing.T) {
	const markup = `<speaker is_whisper="true">`
	for _, tc := range []struct{ main, agent bool }{{true, false}, {false, true}} {
		var main, jarvis recorded
		e := newAgentEngine(t, &main, &jarvis)
		e.TTSMarkup, e.Agents["jarvis"].TTSMarkup = tc.main, tc.agent
		ask(t, e, t.Context(), "Расскажи про Рим", "")
		ask(t, e, t.Context(), "Расскажи про Рим", agentWord)
		if got := strings.Contains(main.messages[0].Content, markup); got != tc.main {
			t.Errorf("main markup = %v, want %v", got, tc.main)
		}
		if got := strings.Contains(jarvis.messages[0].Content, markup); got != tc.agent {
			t.Errorf("agent markup = %v, want %v", got, tc.agent)
		}
	}
}

func TestAgentRuleIsNotTakenOverByMusic(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	e.Music = musicFunc(func(string) bool { return true })
	cfg := agentRouting()
	cfg.Rules = append(cfg.Rules, RoutingRule{Name: "talk", Route: "llm", Match: RoutingMatch{ContainsAny: []string{"музык"}}})
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	if d := e.DecideWithWakeWord(t.Context(), "включи музыку", agentWord); d.Route != "llm" || d.Agent != "jarvis" {
		t.Fatalf("agent request was hijacked: %+v", d)
	}
	if d := e.DecideWithWakeWord(t.Context(), "включи музыку", ""); d.Route != "music" {
		t.Fatalf("music route lost for the main LLM: %+v", d)
	}
}

// The classifier is the main LLM, so it must not receive an agent's conversation.
func TestClassifierDoesNotSeeAgentHistory(t *testing.T) {
	classify := func(t *testing.T, agent bool) []llm.Message {
		t.Helper()
		var classifier []llm.Message
		var agentCalls recorded
		e := &Engine{
			SystemPrompt: "основной промпт",
			LLM: completionFunc(func(_ context.Context, messages []llm.Message, structured bool) (string, error) {
				if structured {
					classifier = messages
					return `{"route":"llm"}`, nil
				}
				return "основной ответ", nil
			}),
			Agents: map[string]*Agent{"jarvis": {LLM: recording("ответ агента", &agentCalls)}},
		}
		cfg := agentRouting()
		on := true
		cfg.Classifier.Enabled = &on
		cfg.DefaultRoute = "classify"
		if err := e.SetRouting(cfg); err != nil {
			t.Fatal(err)
		}
		ctx := dialogue.WithSpeaker(t.Context(), "kitchen")
		wakeWord := ""
		if agent {
			wakeWord = agentWord
		}
		ask(t, e, ctx, "Расскажи про Рим", wakeWord)
		e.Decide(ctx, "Расскажи про Москву")
		return classifier
	}
	for _, m := range classify(t, true) {
		if strings.Contains(m.Content, "Расскажи про Рим") || strings.Contains(m.Content, "ответ агента") {
			t.Fatalf("the classifier received the agent conversation: %+v", m)
		}
	}
	// Control: the main LLM's own history still reaches its classifier, as before.
	var saw bool
	for _, m := range classify(t, false) {
		saw = saw || m.Content == "Расскажи про Рим"
	}
	if !saw {
		t.Fatal("the classifier lost the main conversation history")
	}
}

// A failed answer is still spoken and delivered, so it must not become a retry
// candidate either. Prepare mirrors how Native reserves the request first.
func TestFailedAgentQuestionIsNeverReplayedToMainLLM(t *testing.T) {
	for _, configured := range []bool{true, false} {
		t.Run(map[bool]string{true: "agent fails", false: "agent not configured"}[configured], func(t *testing.T) {
			var main recorded
			e := &Engine{LLM: recording("основной ответ", &main)}
			if configured {
				e.Agents = map[string]*Agent{"jarvis": {LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
					return "", errors.New("agent offline")
				})}}
			}
			if err := e.SetRouting(agentRouting()); err != nil {
				t.Fatal(err)
			}
			const question = "приватный вопрос агенту"
			ctx := e.Prepare(t.Context())
			decision := e.DecideWithWakeWord(ctx, question, agentWord)
			if _, err := e.ResolveDecision(ctx, question, decision); err == nil {
				t.Fatal("the agent failure was not reported")
			}
			e.RecordDelivered(ctx, question, "Сейчас не получилось получить ответ.", true, false)
			got, err := e.Resolve(t.Context(), "используй нейросеть")
			if err != nil || !strings.Contains(got.Answer, "Нет завершённого вопроса") {
				t.Fatalf("retry after a failed agent answer: %+v %v", got, err)
			}
			if main.calls != 0 {
				t.Fatalf("the agent's question reached the main LLM: %+v", main.messages)
			}
		})
	}
}

func TestAgentQuestionIsNeverReplayedToMainLLM(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	ask(t, e, t.Context(), "первый вопрос", agentWord)
	ask(t, e, t.Context(), "следующий вопрос", agentWord)
	e.RecordDelivered(t.Context(), "следующий вопрос", "ответ агента", true, false)
	got, err := e.Resolve(t.Context(), "используй нейросеть")
	if err != nil || !strings.Contains(got.Answer, "Нет завершённого вопроса") {
		t.Fatalf("retry after an agent answer: %+v %v", got, err)
	}
	if main.calls != 0 {
		t.Fatal("the agent's question was sent to the main LLM")
	}
}

func TestMainQuestionCanStillBeReplayed(t *testing.T) {
	var main, jarvis recorded
	e := newAgentEngine(t, &main, &jarvis)
	ask(t, e, t.Context(), "первый вопрос", "")
	ask(t, e, t.Context(), "следующий вопрос", "")
	e.RecordDelivered(t.Context(), "следующий вопрос", "основной ответ", true, false)
	got, err := e.Resolve(t.Context(), "используй нейросеть")
	if err != nil || got.Answer != "основной ответ" || main.calls != 3 {
		t.Fatalf("retry of a main answer: %+v %v calls=%d", got, err, main.calls)
	}
}
