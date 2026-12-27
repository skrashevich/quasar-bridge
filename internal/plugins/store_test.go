package plugins

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "")
	t.Setenv("QUASAR_PLUGIN_CATALOG_KEY", "")
	return Open(filepath.Join(t.TempDir(), "config.json"))
}

func testPackage(t *testing.T, version, script string) Package {
	t.Helper()
	src, err := bundledSource("template/sh")
	if err != nil {
		t.Fatal(err)
	}
	src.Manifest.Version = version
	src.Manifest.Settings = map[string]Setting{"language": {Label: "Язык", Type: "string", Default: "ru"}}
	src.Artifact.Size = int64(len(script))
	src.Artifact.SHA256 = digestOf([]byte(script))
	src.Manifest.Artifacts[src.Target] = src.Artifact
	src.Raw, err = json.Marshal(src.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	src.Pin = Pin{Tag: "v" + version, Repository: "demo/bridge-hello", OwnerID: 1, RepositoryID: 8, ManifestSHA256: digestOf(src.Raw)}
	return Package{Source: src}
}

func testStage(t *testing.T, s *Store, p Package, script string) string {
	t.Helper()
	dir := filepath.Join(s.root, "test-stage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), p.Raw, 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

type classifier struct{}

func (classifier) Complete(context.Context, []llm.Message, bool) (string, error) {
	return `{"route":"command","command":"p.bridge-hello.hello"}`, nil
}

func TestPluginLifecycle(t *testing.T) {
	s := testStore(t)
	const original = `#!/bin/sh
set -eu
IFS= read -r input
printf '%s' "$input" > input
printf '%s ' "$1"
cat "$QUASAR_PLUGIN_CONFIG"
`
	const updated = "#!/bin/sh\necho updated\n"
	base := bridge.DefaultRoutingConfig()
	base.Classifier.Enabled = new(true)
	base.Rules = []bridge.RoutingRule{{Name: "reserved", Route: "yandex", Match: bridge.RoutingMatch{StartsWithAny: []string{"привет алиса"}}}}
	e := bridge.Engine{LLM: classifier{}}
	first := testPackage(t, "1.2.0", original)
	second := testPackage(t, "1.10.0", updated)
	edit := Edit{ID: first.Manifest.ID, Operation: "install", Bindings: []Binding{{Action: "hello", Prefixes: []string{"привет"}, ClassifierHint: "Просьба поздороваться"}}}
	apply := func(op string, pkg Package, script string) *Plan {
		t.Helper()
		edit.Generation = s.state.Generation
		edit.Operation = op
		p, err := s.Plan(base, edit, pkg)
		if err != nil {
			t.Fatal(err)
		}
		path := ""
		if script != "" {
			path = testStage(t, s, pkg, script)
		}
		if err = s.Commit(p, path); err != nil {
			t.Fatal(err)
		}
		e.PublishRouting(p.Policy)
		if err = s.Cleanup(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	initial := apply("install", first, original)
	if len(base.Commands) != 0 || len(base.Rules) != 1 || len(base.Classifier.Commands) != 0 {
		t.Fatal("base mutated")
	}
	if _, err := s.Plan(base, edit, first); !errors.Is(err, ErrChanged) {
		t.Fatalf("stale request: %v", err)
	}
	if e.Decide(t.Context(), "Привет Алиса").Rule != "reserved" {
		t.Fatal("plugin overrode user rule")
	}
	dir := filepath.Join(s.root, "data", initial.Item.Instance)
	input := filepath.Join(dir, "input")
	if got := initial.Policy.Preview("привет", ""); got.Command != "p.bridge-hello.hello" {
		t.Fatal(got)
	}
	if _, err := os.Stat(input); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview ran a program")
	}
	check := func(text, answer string) {
		t.Helper()
		got, err := e.Resolve(t.Context(), text)
		if err != nil || got.Answer != answer {
			t.Fatalf("expected %s, got %+v, %v", answer, got, err)
		}
	}
	check("Привет", `hello {"language":"ru"}`)
	check("Поздоровайся", `hello {"language":"ru"}`)
	data, err := os.ReadFile(input)
	if err != nil || !strings.Contains(string(data), `"source":"classifier"`) || strings.Contains(string(data), "speaker_key") {
		t.Fatalf("bad input %s %v", data, err)
	}
	edit.Settings = map[string]any{"language": "en"}
	apply("configure", Package{}, "")
	check("Привет", `hello {"language":"en"}`)
	old := e.Decide(t.Context(), "Привет")
	apply("update", second, updated)
	if _, err = e.ResolveDecision(t.Context(), "Привет", old); err == nil {
		t.Fatal("stale decision was executed")
	}
	check("Привет", "updated")
	s = Open(s.path("../config.json"))
	if s.Problem != "" || len(s.broken) != 0 {
		t.Fatal(s.Problem, s.broken)
	}
	apply("rollback", Package{}, "")
	check("Привет", `hello {"language":"en"}`)
	apply("disable", Package{}, "")
	if len(s.Compose(base).Commands) != 0 {
		t.Fatal("disabled still routable")
	}
	apply("enable", Package{}, "")
	check("Привет", `hello {"language":"en"}`)
	apply("remove", Package{}, "")
	if _, err := os.Stat(input); err != nil {
		t.Fatal("data lost", err)
	}
	next := apply("install", first, original)
	if next.Item.Instance == initial.Item.Instance {
		t.Fatal("reused private data directory")
	}
	apply("purge", Package{}, "")
	if _, err := os.Stat(filepath.Join(s.root, "data", next.Item.Instance)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("purge kept data")
	}
}

func TestPluginIntegrityAndRevocation(t *testing.T) {
	s := testStore(t)
	src, err := s.Catalog.Resolve(t.Context(), "bridge-hello")
	if err != nil {
		t.Fatal(err)
	}
	pkg := Package{Source: src, Catalog: true}
	edit := Edit{Operation: "install", ID: src.Manifest.ID, Bindings: []Binding{{Action: "hello", Prefixes: []string{"hello"}}}}
	base := bridge.DefaultRoutingConfig()
	base.Commands = map[string]bridge.RoutingCommand{"p.bridge-hello.hello": {Path: "/bin/echo"}}
	if _, err = s.Plan(base, edit, pkg); err == nil {
		t.Fatal("manual command collision allowed")
	}
	base.Commands = nil
	p, err := s.Plan(base, edit, pkg)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := s.Stage(t.Context(), pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Commit(p, stage); err != nil {
		t.Fatal(err)
	}
	cmd := s.Compose(base).Commands["p.bridge-hello.hello"]
	ctx, done, err := cmd.Plugin.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if _, _, err = cmd.Plugin.Acquire(t.Context()); err == nil {
		t.Fatal("concurrent invocation")
	}
	s.Catalog.revoked = map[string]string{pkg.Artifact.SHA256: "withdrawn"}
	s.RefreshPermissions()
	if ctx.Err() == nil || len(s.Compose(base).Commands) != 0 {
		t.Fatal("revocation did not cancel and block")
	}
	if err = os.WriteFile(filepath.Join(s.release(pkg), "run"), []byte("wrong"), 0700); err != nil {
		t.Fatal(err)
	}
	reopened := Open(s.path("../config.json"))
	if len(reopened.broken) != 1 || len(reopened.Compose(base).Commands) != 0 {
		t.Fatal("corrupt file active")
	}
	if err = os.WriteFile(s.path("installed.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	reopened = Open(s.path("../config.json"))
	if reopened.Problem == "" || len(reopened.Compose(base).Commands) != 0 {
		t.Fatal("corrupt registry active")
	}
}

func TestPluginExternalChangeAndTampering(t *testing.T) {
	s := testStore(t)
	src, err := s.Catalog.Resolve(t.Context(), "bridge-hello")
	if err != nil {
		t.Fatal(err)
	}
	pkg := Package{Source: src, Catalog: true}
	plan, err := s.Plan(bridge.DefaultRoutingConfig(), Edit{Operation: "install", ID: src.Manifest.ID}, pkg)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := s.Stage(t.Context(), pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(s.path("installed.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.Commit(plan, stage); err == nil || s.state.Generation != 0 {
		t.Fatal("overwrote external changes")
	}
	if got, _ := os.ReadFile(s.path("installed.json")); string(got) != "{}" {
		t.Fatal("changed registry")
	}
	pkg.Raw = append(pkg.Raw, ' ')
	if _, err = s.Stage(t.Context(), pkg); err == nil {
		t.Fatal("accepted tampered manifest")
	}
}
