package bridge

import (
	"context"
	"errors"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"sync"
	"testing"
	"time"
)

func TestRouteCacheLifetimeAndEviction(t *testing.T) {
	c := newRouteCache(&ClassifierCacheConfig{true, 2, 10})
	now := time.Now()
	a, b, d := classifierKey("one", "Привет!"), classifierKey("one", "пока"), classifierKey("two", "Привет!")
	c.put(a, "llm", 0, now)
	c.put(b, "yandex", 0, now)
	if c.get(classifierKey("one", "  ПРИВЕТ... "), now.Add(9*time.Second)).route != "llm" {
		t.Fatal("miss")
	}
	c.put(d, "yandex", 0, now)
	if c.get(b, now).route != "" || c.get(a, now.Add(10*time.Second)).route != "" || c.get(d, now).route != "yandex" {
		t.Fatal("expected absolute TTL and LRU eviction")
	}
	for _, route := range []string{"command", "home", "classifier_error"} {
		c.put(a, route, 0, now)
		if c.get(a, now).route != "" {
			t.Fatal(route)
		}
	}
}

func TestClassifierCacheOnlyStandaloneSuccessfulRoutes(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.Classifier.Cache = &ClassifierCacheConfig{true, 8, 600}
	cfg.Classifier.ContextMessages = new(1)
	ctx := t.Context()
	calls := 0
	var history int
	client := completionFunc(func(_ context.Context, messages []llm.Message, structured bool) (string, error) {
		calls++
		history = len(messages) - 2
		if !structured {
			t.Fatal("expected routing request")
		}
		if calls == 1 {
			return "", errors.New("timeout")
		}
		return `{"route":"llm"}`, nil
	})
	model := "m1"
	e := &Engine{Classifier: func(ClassifierSettings) (Completer, string) { return client, model }}
	set := func() {
		t.Helper()
		if err := e.SetRouting(cfg); err != nil {
			t.Fatal(err)
		}
	}
	set()
	want := func(text, source string) {
		t.Helper()
		d := e.Decide(ctx, text)
		if d.Source != source {
			t.Fatalf("%s got %s, want %s", text, d.Source, source)
		}
	}
	want("Привет", "classifier_error")
	want("Привет!", "classifier")
	want("  привет  ", "classifier_cache")
	model = "m2"
	want("Привет", "classifier")
	set()
	want("Привет", "classifier")
	if calls != 4 {
		t.Fatal(calls)
	}
	_, ticket := e.dialogue().Begin(ctx)
	if !e.dialogue().Commit(ctx, ticket, "прошлая фраза", "ответ", false) {
		t.Fatal("no history")
	}
	want("Привет", "classifier")
	if history != 1 {
		t.Fatal(history)
	}
	cfg.Classifier.ContextMessages = new(0)
	set()
	want("Привет", "classifier")
	want("Привет", "classifier")
	if history != 0 {
		t.Fatal(history)
	}
	cfg.Rules = []RoutingRule{{Name: "hello", Route: "yandex", Match: RoutingMatch{ContainsAny: []string{"привет"}}}}
	set()
	want("Привет", "rule")
}
func TestClassifierCacheConcurrentReload(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Classifier.Cache = &ClassifierCacheConfig{true, 3, 10}
	e := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) { return `{"route":"llm"}`, nil })}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				if d := e.Decide(t.Context(), "привет"); d.Route != "llm" {
					t.Error(d.Source)
				}
			}
		})
	}
	for range 5 {
		if err := e.SetRouting(cfg); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}

func TestRouteCacheGreetingBeforeAndAfterStory(t *testing.T) {
	const greeting = "Привет!"
	const story = "Сочини короткую сказку о роботе."
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.Classifier.Cache = &ClassifierCacheConfig{Enabled: true, MaxEntries: 16, TTLSeconds: 60}
	answers := 0
	e := &Engine{LLM: completionFunc(func(_ context.Context, m []llm.Message, structured bool) (string, error) {
		if !structured {
			answers++
			return "Жил-был робот.", nil
		}
		if m[len(m)-1].Content == story {
			return `{"route":"llm"}`, nil
		}
		return `{"route":"yandex"}`, nil
	})}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ text, source string }{
		{greeting, "classifier"}, {story, "classifier"},
		// The greeting after the story must first be checked with history.
		{greeting, "classifier"}, {greeting, "classifier_cache"},
		{story, "classifier_cache"},
	} {
		d := e.Decide(t.Context(), step.text)
		if d.Source != step.source {
			t.Fatalf("%q: got %s, want %s", step.text, d.Source, step.source)
		}
		if _, err := e.ResolveDecision(t.Context(), step.text, d); err != nil {
			t.Fatal(err)
		}
	}
	if answers != 2 {
		t.Fatalf("want two independently generated stories, got %d", answers)
	}
}
