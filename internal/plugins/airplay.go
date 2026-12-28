package plugins

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"path/filepath"

	bundled "github.com/skrashevich/quasar-bridge-plugins/plugins"
	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

// Migration uses one reviewed package independent of Bridge's own version.
// Never use a custom catalog, the latest tag or a name-only repository match.
const receiverTag = "airplay-v1.1.0"
const receiverManifestSHA = "9d8fc6ca3ba0975f00173897a4eb2e979583bb6da89df9e6b2fdc6a55a7d2f65"

func (s *Store) receiverRelease(ctx context.Context, digest string) (Package, error) {
	src, err := s.GitHub.ResolveRelease(ctx, pluginsRepository, receiverTag, digest)
	if err != nil {
		return Package{}, err
	}
	if !officialSource(src.Pin.Repository, src.Pin.RepositoryID, src.Pin.OwnerID) || !isReceiver(src.Manifest) || src.Pin.Tag != receiverTag {
		return Package{}, errors.New("неверный источник или версия службы AirPlay")
	}
	return Package{Source: src}, nil
}

func (s *Store) AirPlayPackage(ctx context.Context, version, source string) (Package, io.ReadCloser, error) {
	invalid := errors.New("неверный источник или версия службы AirPlay")
	if source == "release" {
		pkg, err := s.receiverRelease(ctx, receiverManifestSHA)
		return pkg, nil, err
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
	if !isReceiver(pkg.Manifest) || version != "dev" && pkg.Manifest.Version != version && digestOf(raw) != receiverManifestSHA {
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
