package dialogue

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRoutingAndModelHistorySurviveReplay(t *testing.T) {
	s := New(DefaultConfig())
	scope := WithSpeaker(t.Context(), "rendering")
	ctx := WithRoutingText(scope, "число 10")
	_, ticket := s.Begin(ctx)
	if !s.Commit(ctx, ticket, "число десять", "ответ", true) {
		t.Fatal("commit failed")
	}
	s.CaptureReplay(ctx, ticket, "число десять", "ответ", true, false, true, false)
	check := func() {
		t.Helper()
		view := s.View(scope)
		if len(view.Messages) != 2 || view.Messages[0].Content != "число 10" || view.ModelMessages()[0].Content != "число десять" || !view.PrivateHistory {
			t.Fatalf("incorrect dual history: %+v", view)
		}
		view.Messages[0].Content = "mutated routing"
		view.ModelMessages()[0].Content = "mutated model"
		fresh := s.View(scope)
		if fresh.Messages[0].Content != "число 10" || fresh.ModelMessages()[0].Content != "число десять" {
			t.Fatal("snapshot mutation leaked to store")
		}
	}
	check()
	retry, _, next := s.Start(scope)
	replay, ok := s.Replay(retry, next)
	if !ok || replay.Question != "число десять" {
		t.Fatal("retry lost original words")
	}
	if !s.CommitRetry(retry, next, "новый ответ") {
		t.Fatal("retry commit failed")
	}
	s.CaptureReplay(retry, next, "спроси нейросеть", "новый ответ", true, false, true, true)
	check()
	_, _, last := s.Start(scope)
	replay, ok = s.Replay(scope, last)
	if !ok || replay.Question != "число десять" {
		t.Fatal("repeated retry lost original words")
	}
}

func TestRoutingRenderingCountsBothTextsAndExpires(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxChars = 512
	s := New(cfg)
	ctx := WithRoutingText(t.Context(), strings.Repeat("н", 300))
	_, ticket := s.Begin(ctx)
	if !s.Commit(ctx, ticket, strings.Repeat("в", 300), "ответ", false) {
		t.Fatal("commit failed")
	}
	if len(s.View(ctx).Messages) != 0 {
		t.Fatal("dual question exceeded memory limit")
	}
	s.CaptureReplay(ctx, ticket, strings.Repeat("в", 300), "ответ", true, false, false, false)
	_, _, next := s.Start(t.Context())
	if _, ok := s.Replay(t.Context(), next); ok {
		t.Fatal("oversized dual replay retained")
	}
	for i := 0; i < 2; i++ {
		ctx = WithRoutingText(t.Context(), strings.Repeat("н", 200))
		_, ticket = s.Begin(ctx)
		s.Commit(ctx, ticket, strings.Repeat("в", 200), "ответ", false)
	}
	if len(s.View(ctx).Messages) != 2 {
		t.Fatal("dual history was not trimmed")
	}
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	if len(s.View(ctx).ModelMessages()) != 0 {
		t.Fatal("expired model history retained")
	}
}

func TestRoutingRenderingIsRequestScopedAndOptional(t *testing.T) {
	s := New(DefaultConfig())
	for _, tc := range []struct {
		name, route, question, routing string
		override                       bool
	}{
		{"default", "llm", "original", "", false},
		{"equal", "llm", "original", "original", true},
		{"home unchanged", "home", "original", "different", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithSpeaker(t.Context(), tc.name)
			if tc.override {
				ctx = WithRoutingText(ctx, tc.routing)
			}
			_, ticket := s.Begin(ctx)
			if !s.CommitRoute(ctx, ticket, tc.route, tc.question, "answer", false) {
				t.Fatal("commit failed")
			}
			view := s.View(ctx)
			if view.Messages[0].Content != tc.question || view.modelMessages != nil {
				t.Fatal("unneeded alternate history retained")
			}
		})
	}
	ctx, cancel := context.WithCancel(WithRoutingText(WithSpeaker(t.Context(), "canceled"), "normalized"))
	_, ticket := s.Begin(ctx)
	cancel()
	if s.Commit(ctx, ticket, "words", "late", false) {
		t.Fatal("canceled alternate text committed")
	}
}
