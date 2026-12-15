package assistant

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/journal"
)

// agentJournal records three delivered turns: the main LLM, the "jarvis" agent
// and the "friday" agent. The question is journaled before the route is known,
// as in a real turn; the route event then names the agent.
func agentJournal(t *testing.T) journal.Config {
	t.Helper()
	cfg := journal.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "turns.jsonl")
	stamp := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	turn := func(request, question, answer, agent string, minute int) []journal.Event {
		at := stamp.Add(time.Duration(minute) * time.Minute)
		return []journal.Event{
			{Time: at, Session: "s", Request: request, Event: "request", Text: question},
			{Time: at, Session: "s", Request: request, Event: "route", Route: "llm", Agent: agent},
			{Time: at, Session: "s", Request: request, Event: "response", Text: answer, Route: "llm", Agent: agent, Delivered: true},
		}
	}
	var rows []string
	for _, events := range [][]journal.Event{
		turn("r1", "вопрос основной нейросети про Рим", "ответ основной про Рим", "", 0),
		turn("r2", "секретный вопрос агенту про Рим", "секретный ответ агента про Рим", "jarvis", 1),
		turn("r3", "вопрос второму агенту про Рим", "ответ второго агента про Рим", "friday", 2),
	} {
		for _, e := range events {
			raw, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			rows = append(rows, string(raw))
		}
	}
	if err := os.WriteFile(cfg.Path, []byte(strings.Join(rows, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestHistorySearchShowsAModelOnlyItsOwnHandlersTurns(t *testing.T) {
	cfg := agentJournal(t)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{"main LLM", t.Context(), []string{"|вопрос основной нейросети про Рим"}},
		{"explicit main LLM", journal.WithAgent(t.Context(), ""), []string{"|вопрос основной нейросети про Рим"}},
		{"agent", journal.WithAgent(t.Context(), "jarvis"), []string{"jarvis|секретный вопрос агенту про Рим"}},
		{"operator", journal.WithAllAgents(t.Context()), []string{"friday|вопрос второму агенту про Рим", "jarvis|секретный вопрос агенту про Рим", "|вопрос основной нейросети про Рим"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := SearchHistory(tc.ctx, cfg, HistoryQuery{Query: "рим", Limit: 10}, 1)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, item := range result.Items {
				got = append(got, item.Agent+"|"+item.Query)
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("history = %q, want %q", got, tc.want)
			}
		})
	}
}

// Journals written before agents existed have no agent field: they are the main LLM's.
func TestHistorySearchTreatsOldRecordsAsMainLLM(t *testing.T) {
	cfg := journal.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "turns.jsonl")
	stamp := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var rows []string
	for _, e := range []journal.Event{
		{Time: stamp, Session: "s", Request: "r", Event: "request", Text: "старый вопрос"},
		{Time: stamp, Session: "s", Request: "r", Event: "response", Text: "старый ответ", Route: "llm", Delivered: true},
	} {
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, string(raw))
	}
	if err := os.WriteFile(cfg.Path, []byte(strings.Join(rows, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := SearchHistory(t.Context(), cfg, HistoryQuery{}, 1)
	if err != nil || len(got.Items) != 1 || got.Items[0].Query != "старый вопрос" {
		t.Fatalf("old record lost: %+v %v", got, err)
	}
}
