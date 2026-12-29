package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
	"github.com/skrashevich/quasar-bridge/pkg/platform/audio"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func TestAdapterProcess(t *testing.T) {
	if os.Getenv(v1.EnvFD) == "" {
		return
	}
	main()
	os.Exit(0)
}

type speech struct {
	t         *testing.T
	want, ogg []byte
	calls     atomic.Int32
}

func (s *speech) SpeechRecognizer() bridge.Recognizer {
	return func(ctx context.Context, lang string, in <-chan []byte, _ chan<- string) (string, error) {
		var got []byte
		for b := range in {
			got = append(got, b...)
		}
		if lang != "ru" || !bytes.Equal(got, s.want) {
			s.t.Errorf("unexpected input %s %d", lang, len(got))
		}
		return "расскажи про сов", nil
	}
}
func (s *speech) DialogueProviders() (llm.ChatProvider, bridge.MemoryProvider) { return nil, nil }
func (s *speech) Notify(context.Context, string)                               {}
func (s *speech) Synthesize(_ context.Context, text string) ([]byte, error) {
	if text != "Совы летают тихо." {
		s.t.Errorf("unexpected answer %q", text)
	}
	return s.ogg, nil
}
func (s *speech) Complete(ctx context.Context, m []llm.Message, _ bool) (string, error) {
	if m[len(m)-1].Content != "расскажи про сов" || bridge.ContextForPlugin(ctx).Source != "voice" {
		s.t.Error("recognition or origin lost")
	}
	s.calls.Add(1)
	return "Совы летают тихо.", nil
}

func TestOnDevice(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := []byte(fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestAdapterProcess$\n", exe))
	data, err := os.ReadFile("plugin.base.json")
	if err != nil {
		t.Fatal(err)
	}
	var m plugins.Manifest
	if err = json.Unmarshal(data, &m, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	m.Artifacts = map[string]plugins.Artifact{"linux-sh": {File: "as09a.sh", Size: int64(len(script)), SHA256: fmt.Sprintf("%x", sha256.Sum256(script))}}
	data, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := plugins.FilePackage(data)
	if err != nil {
		t.Fatal(err)
	}
	s := plugins.Open(filepath.Join(t.TempDir(), "config.json"))
	defer s.CloseServices()
	ogg, err := os.ReadFile("../../../internal/bridge/testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	pcm, err := audio.Decode(ogg)
	if err != nil || len(pcm) < 12800 {
		t.Fatalf("fixture %v (%d)", err, len(pcm))
	}
	ext := &speech{t: t, ogg: ogg, want: pcm}
	engine := &bridge.Engine{LLM: ext, Extensions: ext}
	cfg := bridge.DefaultRoutingConfig()
	cfg.DefaultRoute = "llm"
	s.SetPlatformEngine(engine, true)
	s.EnableBackground()
	apply := func(edit plugins.Edit) {
		t.Helper()
		edit.Generation = s.State().Generation
		edit.ID = m.ID
		plan, err := s.Plan(cfg, edit, pkg)
		if err != nil {
			t.Fatal(err)
		}
		stage := ""
		if plan.Downloads() {
			stage, err = s.StageWithReader(t.Context(), pkg, bytes.NewReader(script))
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(stage)
		}
		if err = s.Commit(plan, stage); err != nil {
			t.Fatal(err)
		}
		engine.PublishRouting(plan.Policy)
		s.SyncServices(cfg, nil)
		if err = s.Cleanup(plan); err != nil {
			t.Fatal(err)
		}
	}
	apply(plugins.Edit{Operation: "install", Grants: plugins.Grants{Autostart: true}})
	if s.ServiceAvailable(m.ID) {
		t.Fatal("adapter started before grant")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	base := "http://" + listener.Addr().String()
	listener.Close()
	const token = "standalone-bridge-test-token"
	apply(plugins.Edit{Operation: "configure", Grants: plugins.Grants{Autostart: true, Platform: &plugins.PlatformGrant{Endpoints: []string{"speaker"}, Microphone: true}}, Settings: map[string]any{"token": token, "port": port}})
	deadline := time.Now().Add(8 * time.Second)
	for s.PlatformDevices(m.ID) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("adapter did not register")
		}
		time.Sleep(10 * time.Millisecond)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	call := func(method, path string, body []byte, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if want != 401 {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s status %d, %v", path, res.StatusCode, err)
		}
		return b
	}
	call("POST", "/phrase/create", nil, 401)
	var created struct {
		Result struct {
			ID string `json:"phrase_id"`
		} `json:"result"`
	}
	if json.Unmarshal(call("POST", "/phrase/create", []byte("{}"), 200), &created) != nil || created.Result.ID == "" {
		t.Fatal("missing phrase ID")
	}
	suffix := "?phrase_id=" + created.Result.ID
	add := "/phrase/add" + suffix + "&chunk_num="
	call("POST", add+"1", ogg, 409)
	call("POST", add+"0", ogg[:19], 200)
	call("POST", add+"0", ogg[:18], 409)
	for range 2 {
		call("POST", add+"1&last=1", ogg[19:], 200)
	}
	result := call("GET", "/phrase/result"+suffix, nil, 200)
	if !bytes.Equal(call("GET", "/phrase/result"+suffix, nil, 200), result) {
		t.Fatal("result changed on retry")
	}
	var cmd struct {
		Result struct {
			Commands []struct {
				ID string `json:"stream_id"`
			} `json:"commands"`
		} `json:"result"`
	}
	if json.Unmarshal(result, &cmd) != nil || len(cmd.Result.Commands) != 1 {
		t.Fatalf("commands missing: %s", result)
	}
	for range 2 {
		wav := call("GET", "/stream"+suffix+"&stream_id="+cmd.Result.Commands[0].ID, nil, 200)
		decoded, err := decode(wav)
		if err != nil || !bytes.Equal(decoded, pcm) {
			t.Fatalf("bad WAV response %d: %v", len(wav), err)
		}
	}
	if ext.calls.Load() != 1 {
		t.Fatal("duplicate execution")
	}
	apply(plugins.Edit{Operation: "configure"})
	if s.ServiceAvailable(m.ID) {
		t.Fatal("grant not revoked")
	}
	if conn, err := net.DialTimeout("tcp", base[7:], time.Second); err == nil {
		conn.Close()
		t.Fatal("listener survived revocation")
	}
}
