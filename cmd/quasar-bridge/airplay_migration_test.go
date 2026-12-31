package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

func TestLegacyAirPlaySelection(t *testing.T) {
	dir := t.TempDir()
	cfg := airPlayConfig{Name: "Office", DataDir: dir}
	check := func(reg plugins.Registry, want bool) {
		t.Helper()
		got, err := legacyAirPlay(cfg, reg)
		if err != nil || got != want {
			t.Fatalf("legacyAirPlay: got %v, %v; want %v", got, err, want)
		}
	}
	check(plugins.Registry{}, false)
	if err := os.Mkdir(filepath.Join(dir, "pcm"), 0700); err != nil {
		t.Fatal(err)
	}
	check(plugins.Registry{}, false)
	id := filepath.Join(dir, "identity.json")
	if err := os.WriteFile(id, []byte(`{"uuid":"test","device_id":"fixture-device"}`), 0600); err != nil {
		t.Fatal(err)
	}
	check(plugins.Registry{}, true)
	cfg.Disabled = true
	check(plugins.Registry{}, false)
	cfg.Disabled = false
	check(plugins.Registry{AirPlayManaged: true}, false)
	var existing plugins.Installation
	existing.Package.Manifest.ID = "airplay"
	check(plugins.Registry{Installed: []plugins.Installation{existing}}, false)
	if err := os.WriteFile(id, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if needed, err := legacyAirPlay(cfg, plugins.Registry{}); err == nil || needed {
		t.Fatal("invalid identity accepted")
	}
}
