package plugins

import (
	"encoding/json/v2"
	"errors"
	"log/slog"
	"os"
	"sync"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

type voicePreferences struct {
	mu      sync.Mutex
	policy  bridge.VoicePolicy
	changed chan struct{}
}

func (s *Store) loadVoice() {
	v := &s.voicePrefs
	v.changed = make(chan struct{})
	v.policy = bridge.VoicePolicy{Mode: bridge.VoiceCloud, Language: "ru"}
	raw, _, err := localfile.Read(s.path("voice.json"), localfile.NoFollow, 64<<10)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var policy bridge.VoicePolicy
	if err != nil || json.Unmarshal(raw, &policy, json.RejectUnknownMembers(true)) != nil || policy.Validate() != nil {
		slog.Error("voice_policy_invalid_using_offline")
		v.policy.Mode = bridge.VoiceOffline
		return
	}
	v.policy = policy
}

func (s *Store) VoicePolicy() (bridge.VoicePolicy, <-chan struct{}) {
	s.voicePrefs.mu.Lock()
	defer s.voicePrefs.mu.Unlock()
	return s.voicePrefs.policy, s.voicePrefs.changed
}
func (s *Store) SaveVoicePolicy(p bridge.VoicePolicy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	v := &s.voicePrefs
	v.mu.Lock()
	defer v.mu.Unlock()
	if os.MkdirAll(s.root, 0700) != nil || atomicFile(s.path("voice.json"), raw, 0600) != nil {
		return errors.New("Не удалось сохранить настройки распознавания.")
	}
	v.policy = p
	if v.changed != nil {
		close(v.changed)
	}
	v.changed = make(chan struct{})
	return nil
}
