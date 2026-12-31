package plugins

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

type playingService struct{}

func (playingService) Media(context.Context, string) (bridge.MediaAction, bool) {
	return bridge.MediaAction{Run: func(context.Context) (string, error) { return "", nil }}, true
}

func TestPluginWakeRouting(t *testing.T) {
	s := testStore(t)
	const script = "#!/bin/sh\necho hello\n"
	pkg := testPackage(t, "1.0.0", script)
	base := bridge.DefaultRoutingConfig()
	base.Rules = []bridge.RoutingRule{{Name: "ordinary", Route: "yandex", Match: bridge.RoutingMatch{StartsWithAny: []string{"включи"}}}}
	edit := Edit{ID: pkg.Manifest.ID, Operation: "install", Bindings: []Binding{
		{Action: "hello", WakeWords: []string{"джарвис", "второй"}},
		{Action: "bye", Prefixes: []string{"пока"}},
	}}
	plan, err := s.Plan(base, edit, pkg)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Warnings) == 0 {
		t.Fatal("no catch-all warning")
	}
	if err = s.Commit(plan, testStage(t, s, pkg, script)); err != nil {
		t.Fatal(err)
	}
	if err = s.Cleanup(plan); err != nil {
		t.Fatal(err)
	}
	reopened := Open(s.path("../config.json"))
	policy, err := bridge.CompileRouting(reopened.Compose(base))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []*bridge.RoutingPolicy{plan.Policy, policy} {
		var engine bridge.Engine
		engine.PublishRouting(p)
		engine.Services = playingService{}
		if d := engine.DecideWithWakeWord(t.Context(), "пауза", "джарвис"); d.Command != "p.bridge-hello.hello" {
			t.Errorf("tagged media: %+v", d)
		}
		if d := engine.Decide(t.Context(), "пауза"); d.Route != "service_media" {
			t.Errorf("ordinary media: %+v", d)
		}
		if d := engine.DecideWithWakeWord(t.Context(), "аварийный откат quasar bridge", "джарвис"); d.Route != "recovery" {
			t.Errorf("recovery: %+v", d)
		}
		if got := engine.RoutingStatus().ActiveRules; got != 3 {
			t.Fatalf("got %d rules", got)
		}
		for _, tc := range []struct{ text, word, want string }{
			{"включи трек", "джарвис", "p.bridge-hello.hello"},
			{"включи трек", "Джарвис", "ordinary"},
			{"включи трек", "", "ordinary"},
			{"пока", "второй", "p.bridge-hello.hello"},
			{"пока", "другой", "p.bridge-hello.bye"},
			{"пока", "", "p.bridge-hello.bye"},
		} {
			if d := p.Preview(tc.text, tc.word); d.Rule != tc.want {
				t.Errorf("preview %+v: %+v", tc, d)
			}
			if d := engine.DecideWithWakeWord(t.Context(), tc.text, tc.word); d.Rule != tc.want {
				t.Errorf("live %+v: %+v", tc, d)
			}
		}
	}
	other := serviceFixture(t, "examples/stopwatch/plugin.json", receiverScript, nil)
	install := Edit{ID: other.Manifest.ID, Operation: "install", Generation: s.State().Generation, Bindings: []Binding{{Action: "status", WakeWords: []string{"джарвис"}}}}
	if _, err = s.Plan(base, install, other); err == nil || !strings.Contains(err.Error(), "p.bridge-hello.hello") {
		t.Errorf("cross-plugin conflict: %v", err)
	}
	edit.Operation = "configure"
	edit.Generation = s.State().Generation
	edit.Bindings[0].Prefixes = []string{"включи трек"}
	edit.Bindings[1].WakeWords = []string{"джарвис"}
	p, err := s.Plan(base, edit, Package{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ text, word, want string }{
		{"Включи трек сейчас", "второй", "p.bridge-hello.hello"},
		{"включи радио", "джарвис", "ordinary"},
		{"включи трек", "", "ordinary"},
		{"пока", "джарвис", "p.bridge-hello.bye"},
		{"пока", "", ""},
	} {
		if d := p.Policy.Preview(tc.text, tc.word); d.Rule != tc.want {
			t.Errorf("%+v: %+v", tc, d)
		}
	}
	for _, bad := range []Binding{
		{Action: "bye", WakeWords: []string{"джарвис"}},
		{Action: "bye", WakeWords: []string{"джарвис"}, Prefixes: []string{"ВКЛЮЧИ"}},
		{Action: "bye", WakeWords: []string{"второй"}, Prefixes: []string{"включи трек номер"}},
		{Action: "bye", WakeWords: []string{"другой"}, ClassifierHint: "пока"},
		{Action: "bye", WakeWords: []string{"один", "один"}},
		{Action: "bye", WakeWords: []string{"два слова"}},
		{Action: "bye", WakeWords: []string{}, Prefixes: []string{"пока"}},
	} {
		edit.Bindings[1] = bad
		if _, err = s.Plan(base, edit, Package{}); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	edit.Bindings = edit.Bindings[:1]
	base.Rules[0].Match.WakeWords = []string{"второй"}
	if _, err = s.Plan(base, edit, Package{}); err == nil || !strings.Contains(err.Error(), "ordinary") {
		t.Errorf("manual conflict: %v", err)
	}
	base.Rules[0].Disabled = true
	if _, err = s.Plan(base, edit, Package{}); err != nil {
		t.Fatal(err)
	}
}

func TestServiceWakeDefaults(t *testing.T) {
	pkg := serviceFixture(t, "examples/stopwatch/plugin.json", receiverScript, func(m *Manifest) {
		for _, id := range []string{"status", "start", "stop"} {
			a := m.Actions[id]
			a.WakeWords = []string{"часы"}
			a.Prefixes = []string{"замер"}
			if id == "stop" {
				a.Prefixes = []string{"замер закончен"}
			}
			if id == "status" {
				a.Prefixes = nil
				a.WakeWords = []string{"секунды"}
			}
			m.Actions[id] = a
		}
	})
	s := testStore(t)
	e := Edit{Operation: "install", ID: pkg.Manifest.ID}
	plan, err := s.Plan(bridge.DefaultRoutingConfig(), e, pkg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ text, word, want string }{
		{"любая фраза", "секунды", "status"},
		{"Алиса, замер!", "часы", "start"},
		{"замер закончен", "часы", "stop"},
		{"замер еще", "часы", ""},
		{"замер", "", ""},
	} {
		want := tc.want
		if want != "" {
			want = commandID(pkg.Manifest.ID, want)
		}
		if d := plan.Policy.Preview(tc.text, tc.word); d.Command != want {
			t.Errorf("%+v: %+v", tc, d)
		}
	}
	e.Bindings = []Binding{{Action: "start", WakeWords: []string{"часы"}, Prefixes: []string{"замер"}}, {Action: "stop", WakeWords: []string{"часы"}, Prefixes: []string{"Алиса, замер!"}}}
	if _, err = s.Plan(bridge.DefaultRoutingConfig(), e, pkg); err == nil {
		t.Error("normalized collision")
	}
	m := pkg.Manifest
	a := m.Actions["status"]
	for _, ids := range [][]string{{"пусто", "пусто"}, {" "}, {strings.Repeat("а", 81)}} {
		a.WakeWords = ids
		m.Actions["status"] = a
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = ParseManifest(raw); err == nil {
			t.Errorf("bad manifest accepted: %v", ids)
		}
	}
}
