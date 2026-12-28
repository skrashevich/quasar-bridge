package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rpc "github.com/skrashevich/quasar-bridge/internal/airplayrpc"
	"github.com/skrashevich/quasar-bridge/internal/assistant"
	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestReceiverPluginLifecycle(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	exe := filepath.Join(dir, "run")
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >>"$0.log"
  case "$line" in
    *'"method":"stop"'*) echo '{"status":{"state":"stopped"}}'; exit 0;;
    *) echo '{"status":{"state":"running","name":"Room","connected":true}}';;
  esac
done
echo EOF >>"$0.log"
`
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	p := &airPlayProcess{config: rpc.Config{Name: "Room", DataDir: dir}}
	defer p.setPath("")
	c := &airPlayControl{app: ctx, receiver: p}
	tools := &assistant.Tools{AirPlay: c}
	engine := &bridge.Engine{AirPlay: c}
	check := func(enabled bool) {
		t.Helper()
		if c.Available() != enabled || airPlayHealth(c)["enabled"] != enabled {
			t.Fatal("wrong health")
		}
		if _, err := tools.Call(ctx, "get_airplay_status", "{}"); (err == nil) != enabled {
			t.Fatalf("tools enabled=%v: %v", enabled, err)
		}
		if got := engine.Decide(ctx, "включи эйрплей"); (got.Route == "airplay") != enabled {
			t.Fatalf("voice enabled=%v: %+v", enabled, got)
		}
	}
	check(false)
	if err := p.Start(ctx); err == nil {
		t.Fatal("started with no plugin")
	}
	p.setPath(exe)
	check(true)
	if p.child != nil {
		t.Fatal("status started the service")
	}
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	proc := p.child
	p.setPath(exe)
	if p.child != proc || !c.Active(ctx) {
		t.Fatal("unrelated change interrupted playback")
	}
	if err := p.Control(ctx, "next"); err != nil {
		t.Fatal(err)
	}
	if err := p.SetVolume(ctx, -12); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(ctx); err != nil || p.child != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	p.setPath("")
	check(false)
	data, err := os.ReadFile(exe + ".log")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"name":"Room"`, `"action":"next"`, `"volume_db":-12`, `"method":"stop"`, "EOF"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %s in %s", want, data)
		}
	}
}

func TestReceiverPluginBadReply(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "run")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nread line\necho '{}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p := &airPlayProcess{path: exe}
	defer p.setPath("")
	if err := p.Start(t.Context()); err == nil || p.child != nil || p.Status().Error == "" {
		t.Fatalf("unexpected state after bad reply: %v", err)
	}
}

func TestCleanAirPlayCacheLeavesPairingsAndUnknownFiles(t *testing.T) {
	dir := t.TempDir()
	file := func(name, data string) string {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cache := fmt.Sprintf("pcm/%x/", sha256.Sum256([]byte("player")))
	helper := file(cache+"station-pcm", "player")
	keep := []string{file("pairing.key", "key"), file(cache+"user", "ok"), file("pcm/"+strings.Repeat("b", 64)+"/station-pcm", "wrong hash")}
	if err := cleanAirPlayCache(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(helper); !os.IsNotExist(err) {
		t.Fatal("retained cache")
	}
	for _, path := range keep {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
