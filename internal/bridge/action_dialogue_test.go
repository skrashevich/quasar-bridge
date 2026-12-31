package bridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func actionEngine(t *testing.T, mode dialogue.ActionMode, run func(context.Context, string) (string, error)) *Engine {
	t.Helper()
	e := &Engine{}
	cfg := DefaultRoutingConfig()
	cfg.Commands = map[string]RoutingCommand{"demo": {Path: "/unused", Plugin: &PluginRun{
		Offline: true, Dialogue: mode, Service: run,
		Acquire: func(ctx context.Context) (context.Context, context.CancelFunc, error) { return ctx, func() {}, nil },
	}}}
	cfg.Rules = []RoutingRule{{Name: "demo", Route: "command", Command: "demo", Match: RoutingMatch{StartsWithAny: []string{"плеер"}}}}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestActionDialogueFollowup(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode dialogue.ActionMode
		err  error
		want int
	}{
		{"existing plugin", "", nil, 2},
		{"preserve", dialogue.Preserve, nil, 2},
		{"append", dialogue.Append, nil, 4},
		{"reset", dialogue.Reset, nil, 0},
		{"failed reset", dialogue.Reset, errors.New("failed"), 2},
		{"failed append", dialogue.Append, errors.New("failed"), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := dialogue.WithSpeaker(t.Context(), "room")
			e := actionEngine(t, tc.mode, func(context.Context, string) (string, error) { return "Название записи", tc.err })
			_, ticket := e.dialogue().Begin(ctx)
			e.dialogue().Commit(ctx, ticket, "первый вопрос", "первый ответ", false)
			const text = "плеер что играет"
			got, err := e.Resolve(ctx, text)
			if got.Route != "command" || !errors.Is(err, tc.err) {
				t.Fatal(got, err)
			}
			history := e.dialogue().View(ctx).Messages
			if len(history) != tc.want || len(history) > 0 && history[0].Content != "первый вопрос" {
				t.Fatal(history)
			}
			if len(e.dialogue().View(dialogue.WithSpeaker(ctx, "kitchen")).Messages) > 0 {
				t.Fatal("crossed speaker sessions")
			}
			if tc.want == 0 {
				return
			}
			called := false
			e.LLM = completionFunc(func(_ context.Context, messages []llm.Message, structured bool) (string, error) {
				called = true
				if structured || len(messages) != tc.want+2 || messages[2].Content != "первый ответ" {
					t.Fatalf("bad context: %+v", messages)
				}
				if tc.want == 4 && (messages[3].Role != "user" || messages[3].Content != text || messages[4].Role != "assistant" || messages[4].Content != "Название записи") {
					t.Fatal("missing plugin turn", messages)
				}
				return "продолжение", nil
			})
			if _, err := e.Resolve(ctx, "а подробнее"); err != nil || !called {
				t.Fatal(err)
			}
		})
	}
}

func TestDialogueOfflineAndInterruptedActions(t *testing.T) {
	ctx := t.Context()
	e := actionEngine(t, dialogue.Append, func(context.Context, string) (string, error) { return "локально", nil })
	_, ticket := e.dialogue().Begin(ctx)
	e.dialogue().Commit(ctx, ticket, "тема", "ответ", false)
	if got, err := e.resolveOffline(ctx, "плеер пример"); err != nil || got.Answer != "локально" || len(e.dialogue().View(ctx).Messages) != 2 {
		t.Fatal(got, err)
	}
	e.Playback = &playbackFixture{active: true}
	if got, err := e.Resolve(ctx, "пауза"); err != nil || got.Route != "playback" || len(e.dialogue().View(ctx).Messages) != 2 {
		t.Fatal(got, err)
	}
	reset := actionEngine(t, dialogue.Reset, func(context.Context, string) (string, error) { return "пока", nil })
	reset.Dialogue = e.dialogue()
	if _, err := reset.resolveOffline(ctx, "плеер пока"); err != nil || len(reset.Dialogue.View(ctx).Messages) != 0 {
		t.Fatal("offline reset", err)
	}
	for _, mode := range []dialogue.ActionMode{dialogue.Append, dialogue.Reset} {
		var engine *Engine
		engine = actionEngine(t, mode, func(ctx context.Context, _ string) (string, error) {
			_, latest := engine.dialogue().Begin(ctx)
			engine.dialogue().Commit(ctx, latest, "новый вопрос", "ответ", false)
			return "поздний ответ", nil
		})
		if _, err := engine.Resolve(ctx, "плеер пример"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if got := engine.dialogue().View(ctx).Messages; len(got) != 2 || got[0].Content != "новый вопрос" {
			t.Fatal(got)
		}
	}
}

func TestCommandKeepsHomeClarificationAndAppendDoesNotExportIt(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []dialogue.ActionMode{dialogue.Preserve, dialogue.Append} {
		e := actionEngine(t, mode, func(context.Context, string) (string, error) { return "готово", nil })
		e.Home = homeFunc(func(context.Context, string) (string, error) { return "", nil })
		_, ticket := e.dialogue().Begin(ctx)
		e.dialogue().CommitRoute(ctx, ticket, "home", "включи свет", "в какой комнате?", false)
		if _, err := e.Resolve(ctx, "плеер пример"); err != nil {
			t.Fatal(err)
		}
		if mode == dialogue.Preserve {
			if d := e.Decide(ctx, "в спальне"); d.Route != "home" || d.Source != "dialogue" {
				t.Fatal(d)
			}
		} else if got := e.dialogue().View(ctx); got.Route != "llm" || len(got.Messages) != 2 || got.Messages[0].Content != "плеер пример" {
			t.Fatal(got)
		}
	}
}

func TestManualCommandPreservesDialogue(t *testing.T) {
	ctx := t.Context()
	e := &Engine{}
	cfg := DefaultRoutingConfig()
	cfg.Commands = map[string]RoutingCommand{"example": {Path: commandScript(t, "echo ok")}}
	cfg.Rules = []RoutingRule{{Name: "test", Route: "command", Command: "example", Match: RoutingMatch{StartsWithAny: []string{"тест"}}}}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	_, ticket := e.dialogue().Begin(ctx)
	e.dialogue().Commit(ctx, ticket, "тема", "ответ", false)
	if got, err := e.Resolve(ctx, "тест"); err != nil || strings.TrimSpace(got.Answer) != "ok" || len(e.dialogue().View(ctx).Messages) != 2 {
		t.Fatal(got, err)
	}
}
