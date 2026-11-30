package dialogue

import (
	"context"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge/internal/llm"
)

type routingTextKey struct{}

// WithRoutingText preserves canonical routing history when an answer uses a
// different rendering of the same question, such as the original ASR words.
func WithRoutingText(ctx context.Context, text string) context.Context {
	return context.WithValue(ctx, routingTextKey{}, text)
}

// RoutingText returns the canonical question, or text when no alternate exists.
func RoutingText(ctx context.Context, text string) string {
	if routing, ok := ctx.Value(routingTextKey{}).(string); ok {
		return routing
	}
	return text
}

func (t *turn) keepRoutingText(ctx context.Context) {
	if text := RoutingText(ctx, t.user); text != t.user {
		t.llmUser, t.user = t.user, text
	}
}

func (t turn) modelQuestion() string {
	if t.llmUser != "" {
		return t.llmUser
	}
	return t.user
}

func (t turn) chars() int {
	return utf8.RuneCountInString(t.user) + utf8.RuneCountInString(t.llmUser) + utf8.RuneCountInString(t.answer)
}

// ModelMessages keeps the original question rendering for answer generation.
// Messages remains the canonical history used by routing and other handlers.
func (v Snapshot) ModelMessages() []llm.Message {
	if v.modelMessages != nil {
		return v.modelMessages
	}
	return v.Messages
}
