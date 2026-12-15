package bridge

import (
	"testing"

	eventsource "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/data/event_source"
)

func TestContinuesLocalConversation(t *testing.T) {
	cases := []struct {
		event     eventsource.TEventSource_EEvent
		lastRoute string
		want      bool
	}{
		{eventsource.TEventSource_AutoListen, "llm", true},
		{eventsource.TEventSource_Directive, "llm", true},
		{eventsource.TEventSource_AutoDirective, "llm", true},
		{eventsource.TEventSource_Spotter, "llm", false},
		{eventsource.TEventSource_Click, "llm", false},
		{eventsource.TEventSource_UnknownEvent, "llm", false},
		{eventsource.TEventSource_AutoListen, "yandex", false},
		{eventsource.TEventSource_AutoListen, "", false},
	}
	for _, c := range cases {
		if got := continuesLocalConversation(c.event, c.lastRoute); got != c.want {
			t.Errorf("continuesLocalConversation(%v, %q) = %v, want %v", c.event, c.lastRoute, got, c.want)
		}
	}
}

func TestDecideKeepsLocalConversation(t *testing.T) {
	e := &Engine{}
	cfg := DefaultRoutingConfig()
	cfg.Rules = []RoutingRule{{Name: "weather", Route: "yandex", Match: RoutingMatch{ContainsAny: []string{"погода"}}}}
	cfg.DefaultRoute = "yandex"
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	answer := "но поясница чувствуется постоянно, в ногу не отдаёт"
	if d := e.Decide(t.Context(), answer); d.Route != "yandex" {
		t.Fatalf("new turn: %+v", d)
	}
	if d := e.Decide(withLocalContinuation(t.Context()), answer); d.Route != "llm" || d.Source != "local_continuation" {
		t.Fatalf("continuation: %+v", d)
	}
	if d := e.Decide(withLocalContinuation(t.Context()), "какая погода завтра"); d.Route != "yandex" {
		t.Fatalf("explicit rule must win over continuation: %+v", d)
	}
}
