package plugins

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func examplePlan(t *testing.T, s *Store, pkg Package) *Plan {
	t.Helper()
	edit := Edit{Operation: "install", ID: pkg.Manifest.ID, Generation: s.State().Generation}
	for name, a := range pkg.Manifest.Actions {
		edit.Bindings = append(edit.Bindings, Binding{Action: name, Prefixes: a.Prefixes})
	}
	plan, err := s.Plan(bridge.DefaultRoutingConfig(), edit, pkg)
	if err != nil {
		t.Fatal(err)
	}
	e := bridge.Engine{}
	e.PublishRouting(plan.Policy)
	for name, a := range pkg.Manifest.Actions {
		for _, text := range append([]string{a.Example}, a.Prefixes...) {
			if d := e.Decide(t.Context(), text); d.Command != commandID(pkg.Manifest.ID, name) {
				t.Errorf("example %q routed to %+v", text, d)
			}
		}
	}
	return plan
}

// All examples should work without editing the default routing rules.
func TestGoExampleRoutes(t *testing.T) {
	for _, path := range []string{"template/go", "examples/shopping-list", "examples/yt-music"} {
		data, err := os.ReadFile(filepath.Join("../../plugins", path, "plugin.base.json"))
		if err != nil {
			t.Fatal(err)
		}
		var m Manifest
		if err := json.Unmarshal(data, &m, json.RejectUnknownMembers(true)); err != nil {
			t.Fatal(err)
		}
		// Planning previews routing without needing cross-compiled binaries.
		examplePlan(t, testStore(t), Package{Source: Source{Manifest: m}})
	}
}

func TestOfflineExamples(t *testing.T) {
	s := testStore(t)
	for _, card := range s.Catalog.List() {
		src, err := s.Catalog.Resolve(t.Context(), card.ID)
		if err != nil {
			t.Fatal(err)
		}
		pkg := Package{Source: src, Catalog: true}
		plan := examplePlan(t, s, pkg)
		stage, err := s.Stage(t.Context(), pkg)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Commit(plan, stage); err != nil {
			t.Fatal(err)
		}
	}

	// Reload the registry in between commands, as for separate -query calls.
	for _, tc := range []struct{ text, answer string }{
		{"Плюс один на счетчике", "На счётчике 1."},
		{"Плюс один на счётчике", "На счётчике 2."},
		{"Сколько на счётчике", "На счётчике 2."},
		{"Минус один на счётчике", "На счётчике 1."},
		{"Минус один на счётчике", "На счётчике 0."},
		{"Минус один на счётчике", "На счётчике 0."},
		{"Сколько места на колонке", "В разделе данных свободно"},
		{"Сколько памяти у колонки", "памяти"},
		{"Сколько работает колонка", ""},
	} {
		reloaded := Open(filepath.Join(filepath.Dir(s.root), "config.json"))
		policy, err := bridge.CompileRouting(reloaded.Compose(bridge.DefaultRoutingConfig()))
		if err != nil {
			t.Fatal(err)
		}
		e := bridge.Engine{}
		e.PublishRouting(policy)
		r, err := e.Resolve(t.Context(), tc.text)
		if err != nil || r.Route != "command" || r.Answer == "" || !strings.Contains(r.Answer, tc.answer) {
			t.Errorf("%s: %+v, %v", tc.text, r, err)
		}
	}
}
