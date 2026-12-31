package plugins

import (
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassifierServiceRequiresGrant(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	script := strings.Replace(providerScript, "  case \"$line\" in", `  case "$line" in
    *'"method":"classifier.classify"'*) echo '{"status":{"state":"running"},"classification":{"route":"command","command":"echo","confidence":0.98}}';;`, 1)
	pkg := serviceFixture(t, stopwatchManifest, script, func(m *Manifest) { m.Providers = []string{"classifier"} })
	e := Edit{Operation: "install", ID: pkg.Manifest.ID}
	serviceEdit(t, s, e, pkg, script)
	ctx := t.Context()
	if _, err := s.Classify(ctx, "запрос", nil); err == nil {
		t.Fatal("unapproved classifier")
	}
	e.Operation = "configure"
	e.Providers = []string{"classifier"}
	item := serviceEdit(t, s, e, pkg, script).Item
	got, err := s.Classify(ctx, "повтори", map[string]string{"echo": "повторить"})
	if err != nil || got != (bridge.Classification{Route: "command", Command: "echo", Confidence: 0.98}) {
		t.Fatal(got, err)
	}
	b, err := os.ReadFile(filepath.Join(s.root, "data", item.Instance, "requests"))
	if err != nil || !strings.Contains(string(b), `"commands":{"echo":"повторить"}`) || strings.Contains(string(b), `"messages"`) || strings.Contains(string(b), `"context"`) {
		t.Fatal(err, string(b))
	}
	e.Providers = nil
	serviceEdit(t, s, e, pkg, script)
	if _, err := s.Classify(ctx, "запрос", nil); err == nil {
		t.Fatal("revoked classifier")
	}
}
