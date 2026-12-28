package plugins

import (
	"encoding/json/v2"
	"errors"
	"maps"
	"path/filepath"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

// Public snapshots (including rollback and pending plans) contain presence
// flags only. The full values live in the installation's 0600 settings file.
func (s *Snapshot) setSettings(input map[string]any) error {
	values := make(map[string]any)
	maps.Copy(values, input)
	for name, v := range s.secrets {
		if _, changed := values[name]; !changed && s.Package.Manifest.Settings[name].Type == "secret" {
			values[name] = v
		}
	}
	cfg, err := s.Package.Manifest.ValidateSettings(values)
	if err != nil {
		return err
	}
	// Leave enough room for start's envelope in a single JSON line.
	if s.Package.Manifest.Service != "" && len(settingsBytes(cfg)) > (64<<10)-1024 {
		return errors.New("Настройки службы слишком велики. Сократите значения полей.")
	}
	s.SettingsRef = ""
	s.secrets = nil
	s.SecretSet = nil
	for name, spec := range s.Package.Manifest.Settings {
		if spec.Type != "secret" {
			continue
		}
		if s.secrets == nil {
			s.SettingsRef = digestOf(settingsBytes(cfg))
			s.secrets = make(map[string]any)
			s.SecretSet = make(map[string]bool)
		}
		s.secrets[name] = cfg[name]
		s.SecretSet[name] = cfg[name] != ""
	}
	for name := range s.secrets {
		delete(cfg, name)
	}
	s.Settings = cfg
	return nil
}

// Public omits private file identifiers and values from the panel API.
func (i Installation) Public() Installation {
	clean := func(s Snapshot) Snapshot {
		s.SettingsRef, s.secrets = "", nil
		s.Settings = maps.Clone(s.Settings)
		for k, spec := range s.Package.Manifest.Settings {
			if spec.Type == "secret" {
				delete(s.Settings, k)
			}
		}
		return s
	}
	i.Snapshot = clean(i.Snapshot)
	if i.Previous != nil {
		prev := clean(*i.Previous)
		i.Previous = &prev
	}
	return i
}

func (s Snapshot) runtimeSettings() map[string]any {
	if s.secrets == nil {
		return s.Settings
	}
	out := make(map[string]any)
	maps.Copy(out, s.Settings)
	maps.Copy(out, s.secrets)
	return out
}

func (s Snapshot) secretValues() []string {
	var values []string
	for _, v := range s.secrets {
		if token, ok := v.(string); ok && token != "" {
			values = append(values, token)
		}
	}
	return values
}

func (s Snapshot) settingsID() string {
	if ValidSHA256(s.SettingsRef) {
		return s.SettingsRef
	}
	return digestOf(settingsBytes(s.Settings))
}

func (s *Store) loadSecrets(snap *Snapshot, instance string) error {
	invalid := errors.New("Не удалось прочитать секретные настройки расширения.")
	needsFile := false
	for k, spec := range snap.Package.Manifest.Settings {
		if spec.Type == "secret" {
			needsFile = true
			if _, leaked := snap.Settings[k]; leaked {
				return invalid
			}
		}
	}
	if !needsFile && snap.SettingsRef == "" && len(snap.SecretSet) == 0 {
		return nil
	}
	if !needsFile || !ValidSHA256(snap.SettingsRef) {
		return invalid
	}
	raw, _, err := localfile.Read(filepath.Join(s.root, "settings", instance, snap.SettingsRef+".json"), localfile.NoFollow, 128<<10)
	var values map[string]any
	if err != nil || digestOf(raw) != snap.SettingsRef || json.Unmarshal(raw, &values) != nil {
		return invalid
	}
	tmp := Snapshot{Package: snap.Package}
	if tmp.setSettings(values) != nil || tmp.SettingsRef != snap.SettingsRef || !maps.Equal(tmp.SecretSet, snap.SecretSet) {
		return invalid
	}
	snap.secrets = tmp.secrets
	return nil
}
