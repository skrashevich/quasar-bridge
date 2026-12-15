package journal

import "context"

type scopeKey struct{}

type scope struct {
	agent string
	all   bool
}

// WithAgent marks ctx as working for an llm_agents entry; the empty name is the
// main LLM. History reads under ctx then see only that handler's turns.
func WithAgent(ctx context.Context, agent string) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope{agent: agent})
}

// WithAllAgents lets the operator's own tools, such as the web panel, read the
// turns of every handler. Never pass it to a model.
func WithAllAgents(ctx context.Context) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope{all: true})
}

// Visible reports whether a recorded turn of agent may be read under ctx. A model
// reads only its own turns, so one agent's questions and answers never reach
// another backend through the history.
func Visible(ctx context.Context, agent string) bool {
	s, _ := ctx.Value(scopeKey{}).(scope)
	return s.all || s.agent == agent
}
