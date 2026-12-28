package plugins

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"path/filepath"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
	bundled "github.com/skrashevich/quasar-bridge/plugins"
)

// Automatic migration can only use the project's own release, never a
// configurable catalog or an arbitrary repository claiming the airplay ID.
const (
	bridgeRepository   = "skrashevich/quasar-bridge"
	bridgeRepositoryID = 1433549623
	bridgeOwnerID      = 15078499
)

func (s *Store) AirPlayPackage(ctx context.Context, version, source string) (Package, io.ReadCloser, error) {
	invalid := errors.New("неверный источник или версия службы AirPlay")
	if source == "release" {
		tag := "v" + version
		if version == "dev" {
			tag = ""
		}
		src, err := s.GitHub.ResolveRelease(ctx, bridgeRepository, tag, "")
		if err != nil {
			return Package{}, nil, err
		}
		if src.Pin.RepositoryID != bridgeRepositoryID || src.Pin.OwnerID != bridgeOwnerID || !isReceiver(src.Manifest) || src.Pin.Tag != "v"+src.Manifest.Version {
			return Package{}, nil, invalid
		}
		return Package{Source: src}, nil, nil
	}
	// Offline packages supply a manifest and native binary from the same
	// verified installer archive. Never search user-writable data directories.
	raw, _, err := localfile.Read(filepath.Join(source, "plugin.json"), localfile.NoFollow, maxManifestBytes)
	if err != nil {
		return Package{}, nil, err
	}
	pkg, err := FilePackage(raw)
	if err != nil {
		return Package{}, nil, err
	}
	if !isReceiver(pkg.Manifest) || version != "dev" && pkg.Manifest.Version != version {
		return Package{}, nil, invalid
	}
	f, _, err := localfile.Open(filepath.Join(source, pkg.Artifact.File), localfile.NoFollow)
	if err != nil {
		return Package{}, nil, err
	}
	return pkg, f, nil
}

func isReceiver(m Manifest) bool { return m.ID == "airplay" && m.Service != "" }

// Only the original receiver used this wire format. Keep its pinned files
// intact. Expose the new default UI, phrases and tools for old installations.
func legacyManifest(m *Manifest) error {
	if m.Service != "airplay" {
		return errors.New("unknown service protocol")
	}
	if m.ID != "airplay" || m.Actions == nil || len(m.Settings) > 0 {
		return errors.New("invalid legacy service")
	}
	if len(m.Actions) > 0 {
		return nil
	}
	var defaults Manifest
	if err := json.Unmarshal(bundled.ReceiverDefaults, &defaults); err != nil {
		return err
	}
	m.Actions, m.Panel, m.Aliases, m.Media = defaults.Actions, defaults.Panel, defaults.Aliases, defaults.Media
	return nil
}
func restoreServiceDefaults(s *Snapshot) {
	m := &s.Package.Manifest
	if m.Service == "airplay" && len(m.Actions) == 0 && legacyManifest(m) == nil {
		for id, a := range m.Actions {
			if a.TimeoutMS == 0 {
				a.TimeoutMS = 10000
				m.Actions[id] = a
			}
		}
		s.Bindings = m.DefaultBindings()
	}
}
func (m Manifest) serviceRequest(r Request) any {
	if m.Service != "airplay" {
		return r
	}
	msg := map[string]any{"method": r.Method}
	if r.Method == "start" {
		msg["config"] = r.Config
	}
	if r.Method == "media" {
		msg["action"] = r.Args["action"]
	}
	if r.Method == "volume" {
		v, _ := r.Args["volume"].(float64)
		db := -144.0
		if v > 0 {
			db = 0.3*v - 30
		}
		msg["volume_db"] = db
	}
	return msg
}
