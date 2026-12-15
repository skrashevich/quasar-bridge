package journal

import "testing"

func TestVisibleScopes(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name  string
		scope func() bool
		want  bool
	}{
		{"main sees main", func() bool { return Visible(ctx, "") }, true},
		{"main does not see an agent", func() bool { return Visible(ctx, "jarvis") }, false},
		{"explicit main", func() bool { return Visible(WithAgent(ctx, ""), "") }, true},
		{"explicit main does not see an agent", func() bool { return Visible(WithAgent(ctx, ""), "jarvis") }, false},
		{"agent sees itself", func() bool { return Visible(WithAgent(ctx, "jarvis"), "jarvis") }, true},
		{"agent does not see main", func() bool { return Visible(WithAgent(ctx, "jarvis"), "") }, false},
		{"agent does not see another agent", func() bool { return Visible(WithAgent(ctx, "jarvis"), "friday") }, false},
		{"operator sees main", func() bool { return Visible(WithAllAgents(ctx), "") }, true},
		{"operator sees an agent", func() bool { return Visible(WithAllAgents(ctx), "jarvis") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.scope(); got != tc.want {
				t.Fatalf("Visible = %v, want %v", got, tc.want)
			}
		})
	}
}
