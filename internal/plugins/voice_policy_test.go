package plugins

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestVoicePreferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	s := Open(path)
	policy, changed := s.VoicePolicy()
	if policy.Mode != bridge.VoiceCloud {
		t.Fatal("unexpected default")
	}
	policy.Mode = bridge.VoiceOffline
	if err := s.SaveVoicePolicy(policy); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("previous connection not invalidated")
	}
	loaded, _ := Open(path).VoicePolicy()
	if !loaded.Offline() {
		t.Fatal("lost privacy setting after restart")
	}
	r := bridge.VoiceRule{Word: "lab", Mode: bridge.VoiceText, Language: "ru"}
	policy.Rules = []bridge.VoiceRule{r, r}
	if s.SaveVoicePolicy(policy) == nil {
		t.Fatal("duplicate word accepted")
	}
	if err := os.WriteFile(s.path("voice.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, _ = Open(path).VoicePolicy()
	if !loaded.Offline() {
		t.Fatal("corrupt settings enabled cloud")
	}
}
