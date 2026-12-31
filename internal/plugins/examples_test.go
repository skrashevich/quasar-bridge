package plugins

import (
	bundled "github.com/skrashevich/quasar-bridge-plugins/plugins"

	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

func examplePlan(t *testing.T, s *Store, pkg Package) *Plan {
	t.Helper()
	edit := Edit{Operation: "install", ID: pkg.Manifest.ID, Generation: s.State().Generation}
	edit.Bindings = pkg.Manifest.DefaultBindings()
	plan, err := s.Plan(bridge.DefaultRoutingConfig(), edit, pkg)
	if err != nil {
		t.Fatal(err)
	}
	e := bridge.Engine{}
	e.PublishRouting(plan.Policy)
	for name, a := range pkg.Manifest.Actions {
		if len(a.Prefixes) == 0 {
			continue
		}
		literal, names, _ := musicNames(plan.Item.Snapshot).expand(Binding{Action: name, Prefixes: a.Prefixes, Arguments: a.VoiceArguments})
		for _, text := range append(append([]string{a.Example}, literal...), names...) {
			if d := e.Decide(t.Context(), text); d.Command != commandID(pkg.Manifest.ID, name) {
				t.Errorf("example %q routed to %+v", text, d)
			}
		}
	}
	return plan
}

// First-party plugins and examples should work with the default routing rules.
func TestGoPluginRoutes(t *testing.T) {
	for _, path := range []string{"template/go", "examples/shopping-list", "yt-music", "soundcloud", "subsonic"} {
		m := bundledGoManifest(t, path)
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

// The package builds in CI supply an absolute directory for each export.
func TestBuiltPlugin(t *testing.T) {
	dir := os.Getenv("QUASAR_TEST_PLUGIN_DIR")
	if dir == "" {
		t.Skip("no external build to check")
	}
	if err := checkBuiltPlugin(dir); err != nil {
		t.Fatal(err)
	}
}

func checkBuiltPlugin(dir string) error {
	raw, _, err := localfile.Read(filepath.Join(dir, "plugin.json"), localfile.NoFollow, maxManifestBytes)
	if err != nil {
		return err
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return err
	}
	for target, a := range m.Artifacts {
		f, _, err := localfile.Open(filepath.Join(dir, a.File), localfile.NoFollow)
		if err != nil {
			return err
		}
		err = a.Verify(target, f)
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", target, err)
		}
	}
	return nil
}

func TestCheckOffline(t *testing.T) {
	path := t.TempDir()
	for _, file := range []string{"hello.sh", "plugin.json"} {
		data, err := bundled.Scripts.ReadFile("template/sh/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(path, file), data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkBuiltPlugin(path); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(path, "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.sh"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if checkBuiltPlugin(dir) == nil {
		t.Fatal("accepted changed file")
	}
}

func bundledGoManifest(t *testing.T, path string) Manifest {
	t.Helper()
	data, err := bundled.Fixtures.ReadFile(path + "/plugin.base.json")
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the same parsing and setting defaults as an installed build.
	var base map[string]any
	if err := json.Unmarshal(data, &base); err != nil {
		t.Fatal(err)
	}
	base["artifacts"] = map[string]Artifact{"linux-arm64": {File: "example", Size: 1, SHA256: strings.Repeat("0", 64)}}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatal(path, err)
	}
	return m
}
