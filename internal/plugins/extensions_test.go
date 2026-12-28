package plugins

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/sound"
)

const stopwatchManifest = "examples/stopwatch/plugin.json"

func TestSecretLifecycle(t *testing.T) {
	s := testStore(t)
	pkg := serviceFixture(t, stopwatchManifest, receiverScript, func(m *Manifest) {
		m.Settings = map[string]Setting{"token": {Type: "secret", Label: "Ключ"}}
	})
	const secret = "example-private-value"
	set := func(op string, values map[string]any) Installation {
		t.Helper()
		plan := serviceEdit(t, s, Edit{ID: pkg.Manifest.ID, Operation: op, Settings: values}, pkg, receiverScript)
		raw, err := json.Marshal(plan)
		if err != nil || strings.Contains(string(raw), secret) {
			t.Fatal("secret in plan", err)
		}
		raw, err = json.Marshal(plan.Item.Public())
		if err != nil || strings.Contains(string(raw), "settings_ref") || strings.Contains(string(raw), secret) {
			t.Fatal("private details in API", err)
		}
		reg, err := s.readRegistry()
		if err != nil || strings.Contains(string(reg), secret) {
			t.Fatal("secret in registry", err)
		}
		return plan.Item
	}
	item := set("install", map[string]any{"token": secret})
	if !item.SecretSet["token"] || item.Settings["token"] != nil {
		t.Fatal("missing presence flag")
	}
	st, err := os.Stat(s.configPath(item))
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	s.CloseServices()
	s = Open(filepath.Join(filepath.Dir(s.root), "config.json"))
	defer s.CloseServices()
	if s.Problem != "" || len(s.State().Installed) != 1 {
		t.Fatal(s.Problem)
	}
	if got := set("configure", nil); got.runtimeSettings()["token"] != secret {
		t.Fatal("lost value on edit")
	}
	if got := set("configure", map[string]any{"token": secret + "2"}); got.runtimeSettings()["token"] != secret+"2" {
		t.Fatal("replacement failed")
	}
	pkg = serviceFixture(t, stopwatchManifest, receiverScript, func(m *Manifest) {
		m.Version = "1.1.0"
		m.Settings = pkg.Manifest.Settings
	})
	set("update", map[string]any{"token": secret + "3"})
	s.CloseServices()
	s = Open(filepath.Join(filepath.Dir(s.root), "config.json"))
	defer s.CloseServices()
	if got := set("rollback", nil); got.runtimeSettings()["token"] != secret+"2" {
		t.Fatal("rollback lost secret")
	}
	if got := set("configure", map[string]any{"token": ""}); got.SecretSet["token"] || got.runtimeSettings()["token"] != "" {
		t.Fatal("clear failed")
	}
	if !containsSecret(Response{Status: map[string]any{"leak": "prefix " + secret}}, []string{secret}) {
		t.Fatal("reflected value")
	}
}

func TestServiceEventsAndContext(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	pkg := serviceFixture(t, stopwatchManifest, receiverScript, func(m *Manifest) {
		m.Autostart = true
		m.Context = true
		m.Events = []string{"speech.started"}
	})
	e := Edit{ID: pkg.Manifest.ID, Operation: "install", Grants: Grants{Autostart: true, Context: true, Events: []string{"speech.finished"}}}
	if _, err := s.Plan(bridge.DefaultRoutingConfig(), e, pkg); err == nil {
		t.Fatal("undeclared event allowed")
	}
	e.Events = pkg.Manifest.Events
	item := serviceEdit(t, s, e, pkg, receiverScript).Item
	log := filepath.Join(s.root, "data", item.Instance, "requests")
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("CLI started service")
	}
	s.EnableBackground()
	s.EnableBackground()
	s.Notify(t.Context(), "speech.finished")
	s.Notify(t.Context(), "speech.started")
	deadline := time.Now().Add(2 * time.Second)
	for {
		b, _ := os.ReadFile(log)
		if strings.Contains(string(b), "bridge.event") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events: %s", b)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := s.voice(t.Context(), e.ID, item.ServiceKey(), Binding{Action: "lap", Prefixes: []string{"метка", "метка для"}}, "Метка для теста"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || strings.Contains(lines[0], "context") || !strings.Contains(lines[1], "speech.started") || strings.Contains(lines[1], `"text"`) || !strings.Contains(lines[2], `"prefix":"метка для"`) {
		t.Fatal(lines)
	}
	e.Operation = "configure"
	e.Grants = Grants{}
	item = serviceEdit(t, s, e, pkg, receiverScript).Item
	if _, err := s.voice(t.Context(), e.ID, item.ServiceKey(), Binding{Action: "lap"}, "метка"); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(log)
	if last := strings.LastIndex(string(b), `"start"`); last < 0 || strings.Contains(string(b[last:]), "context") {
		t.Fatal("context without permission")
	}
}

const providerScript = `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >>requests
  case "$line" in
    *'"method":"memory.recall"'*) echo '{"status":{"state":"running"},"result":"sample fact"}';;
    *'"method":"llm.chat"'*) echo '{"status":{"state":"running"},"completion":{"role":"assistant","content":"Ответ из службы."}}';;
    *'"method":"tts.synthesize"'*) echo '{"status":{"state":"running"},"audio":"YWJj"}';;
    *'"method":"lap"'*) echo '{"status":{"state":"running"},"playback":{"url":"https://example.org/stream.mp3","live":true,"start":"after_speech"}}';;
    *'"method":"stop"'*) echo '{"status":{"state":"stopped"}}'; exit 0;;
    *) echo '{"status":{"state":"running"}}';;
  esac
done
`

func TestServiceProvidersAndPlayback(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	modify := func(m *Manifest) {
		m.Providers = []string{"memory", "llm", "tts"}
		m.Playback = true
	}
	pkg := serviceFixture(t, stopwatchManifest, providerScript, modify)
	e := Edit{Operation: "install", ID: pkg.Manifest.ID, Grants: Grants{Providers: pkg.Manifest.Providers}}
	item := serviceEdit(t, s, e, pkg, providerScript).Item
	other := serviceFixture(t, stopwatchManifest, providerScript, func(m *Manifest) { modify(m); m.ID = "second" })
	if _, err := s.Plan(bridge.DefaultRoutingConfig(), Edit{Operation: "install", ID: "second", Generation: s.State().Generation, Grants: Grants{Providers: []string{"llm"}}}, other); err == nil {
		t.Fatal("conflicting provider allowed")
	}
	engine := &bridge.Engine{Extensions: s}
	r, err := engine.Fallback(t.Context(), "Привет")
	if err != nil || r.Answer != "Ответ из службы." {
		t.Fatal(r, err)
	}
	audio, err := s.Synthesize(t.Context(), "ответ")
	if err != nil || string(audio) != "abc" {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(s.root, "data", item.Instance, "requests"))
	for _, word := range []string{"sample fact", "memory.remember", "Ответ из службы.", "tts.synthesize"} {
		if !strings.Contains(string(b), word) {
			t.Fatalf("missing %s in %s", word, b)
		}
	}
	var got sound.Request
	ctx := sound.WithPlayer(t.Context(), func(ctx context.Context, req sound.Request) error { got = req; return nil })
	res, err := s.CallService(ctx, e.ID, Request{Method: "lap"})
	if err != nil || res.Playback != nil || !got.Live || !got.AfterSpeech || got.URL != "https://example.org/stream.mp3" {
		t.Fatal(got, res, err)
	}
	if _, err = s.CallService(t.Context(), e.ID, Request{Method: "lap"}); err == nil {
		t.Fatal("played without speaker")
	}
	e.Operation = "configure"
	e.Grants = Grants{}
	serviceEdit(t, s, e, pkg, providerScript)
	if llm, mem := s.DialogueProviders(); llm != nil || mem != nil {
		t.Fatal("providers retained")
	}
	if _, err := s.CallService(t.Context(), e.ID, Request{Method: "memory.recall"}); err == nil {
		t.Fatal("provider method allowed")
	}
}

func TestMediaFocusAndCapabilities(t *testing.T) {
	s := testStore(t)
	defer s.CloseServices()
	ctx := t.Context()
	install := func(id, state string, volume bool) {
		script := strings.Replace(receiverScript, `"playing":false`, `"playback_state":"`+state+`"`, 1)
		script = strings.Replace(script, `{"status":{"state":"running"`, `{"message":"`+id+`","status":{"state":"running"`, 1)
		pkg := serviceFixture(t, "examples/yt-music/plugin.base.json", script, func(m *Manifest) {
			m.ID = id
			if volume {
				m.Actions["volume"] = Action{Title: "Громкость", Example: "громкость", Effect: "write", Parameters: map[string]Parameter{"volume": {Label: "Уровень", Type: "integer"}}}
			}
		})
		serviceEdit(t, s, Edit{Operation: "install", ID: id, Bindings: []Binding{}}, pkg, script)
		if _, err := s.CallService(ctx, id, Request{Method: "start"}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		cb, ok := s.Media(ctx, "pause")
		if !ok {
			t.Fatal("no player")
		}
		if got, err := cb(ctx); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	install("one", "playing", false)
	install("two", "paused", true)
	check("one")
	if _, ok := s.Media(ctx, "volume:50"); ok {
		t.Fatal("volume must not reach inactive receiver")
	}
	install("three", "playing", false)
	check("three")
	if _, err := s.CallService(ctx, "one", Request{Method: "next"}); err != nil {
		t.Fatal(err)
	}
	check("one")
	if supportsMedia(map[string]any{"state": "running", "connected": true, "playback_state": "paused", "capabilities": []any{"resume"}}, Request{Method: "media", Args: map[string]any{"action": "pause"}}) {
		t.Fatal("unsupported action")
	}
}
