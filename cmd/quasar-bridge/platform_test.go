package main

import (
	"os"
	"path/filepath"
	"testing"

	bundled "github.com/skrashevich/quasar-bridge-plugins/plugins"
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

func TestPlatformConfig(t *testing.T) {
	cfg, err := readConfig("../../config.platform.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.aliceEnabled() || cfg.Upstream != "" || cfg.Mode != "hybrid" || !cfg.AirPlay.Disabled || cfg.Routing.ClassifierEnabled() {
		t.Fatal("standalone profile uses Alice defaults")
	}
	policy, err := bridge.CompileRouting(cfg.Routing)
	if err != nil {
		t.Fatal(err)
	}
	if policy.Preview("поставь таймер", "").Route != "native" || policy.Preview("привет", "").Route != "llm" {
		t.Fatal("unexpected default platform routing")
	}
	original, err := parseConfig([]byte("{}"), false)
	if err != nil || !original.aliceEnabled() || original.Upstream == "" || original.Mode != "observe" {
		t.Fatal("legacy config changed", err)
	}
	if _, err := parseConfig([]byte(`{"platforms":{"alice":{"enabled":false}},"mode":"observe"}`), false); err == nil {
		t.Fatal("inert profile accepted")
	}
}

func TestLocalPluginUsedByBothPlatforms(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"plugin.json", "hello.sh"} {
		data, err := bundled.Scripts.ReadFile("template/sh/" + name)
		if err != nil {
			t.Fatal(err)
		}
		write(name, data)
	}
	cfg, err := readConfig("../../config.platform.example.json")
	if err != nil {
		t.Fatal(err)
	}
	write("install.json", []byte(`{"operation":"install","id":"bridge-hello","bindings":[{"action":"hello","prefixes":["поздоровайся со мной"]}]}`))
	if err = applyPluginFile(t.Context(), path, cfg, filepath.Join(dir, "install.json")); err != nil {
		t.Fatal(err)
	}
	store := plugins.OpenForEcosystem(path,cfg.ecosystem())
	defer store.CloseServices()
	engine := &bridge.Engine{Extensions: store}
	if err := engine.SetRouting(store.Compose(cfg.Routing)); err != nil {
		t.Fatal(err)
	}
	text := "поздоровайся со мной"
	a, err := engine.Resolve(t.Context(), text)
	if err != nil || a.Route != "command" || a.Answer == "" {
		t.Fatal(a, err)
	}
	ctx := engine.PlatformTurn(t.Context(), "example", "req", "", "pcm")
	b, err := engine.ResolvePlatform(ctx, text, false)
	if err != nil || a.Answer != b.Answer || b.Route != "command" {
		t.Fatal(b, err)
	}
}

func TestPluginEcosystemProfile(t *testing.T) {
	original, err := parseConfig([]byte("{}"), false)
	if err != nil || original.ecosystem() != "yandex" || !original.aliceEnabled() {
		t.Fatal("default Station profile", err)
	}
	cfg, err := parseConfig([]byte(`{"platforms":{"ecosystem":"demo"},"llm_model":"test","llm_base_url":"http://localhost:8080"}`), false)
	if err != nil || cfg.aliceEnabled() || cfg.ecosystem() != "demo" || cfg.Mode != "hybrid" {
		t.Fatal("external profile", err)
	}
	if _, err := parseConfig([]byte(`{"platforms":{"ecosystem":"../demo"},"llm_model":"test","llm_base_url":"http://localhost:8080"}`), false); err == nil {
		t.Fatal("invalid ecosystem accepted")
	}
}
