package llm

import "context"

// ChatProvider is pinned to one installation for all tool rounds of a turn.
// Routing, safety checks and structured Home Assistant plans keep their client.
type ChatProvider func(context.Context, []Message, []Tool) (Message, error)

type providerKey struct{}

func WithProvider(ctx context.Context, provider ChatProvider) context.Context {
	return context.WithValue(ctx, providerKey{}, provider)
}
func Provider(ctx context.Context) ChatProvider {
	f, _ := ctx.Value(providerKey{}).(ChatProvider)
	return f
}
