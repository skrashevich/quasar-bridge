package plugins

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	bundled "github.com/skrashevich/quasar-bridge-plugins/plugins"
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

// Migration uses one reviewed package independent of Bridge's own version.
// Never use a custom catalog, the latest tag or a name-only repository match.
const receiverTag = "airplay-v1.2.0"
const receiverManifestSHA = "27165df3f95763436df89acbea205930ba93a162b2ee0eeff3bc12f1390a16d2"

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
	// The old wire format has no editable voice settings. Freeze the
	// bundled receiver's voice name and aliases for those installations.
	if name, ok := defaults.Settings["service_name"].Default.(string); ok && name != "" {
		aliases, _ := defaults.Settings["service_aliases"].Default.(string)
		defaults.Aliases = map[string][]string{name: strings.Split(aliases, ", ")}
		for _, action := range defaults.Actions {
			for n, phrase := range action.Prefixes {
				action.Prefixes[n] = strings.ReplaceAll(phrase, "{service_name}", name)
			}
		}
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

// ImportReceiverSettings runs only after the upgrade or the approved install
// has staged the reviewed receiver. An arbitrary plugin with the same ID must
// never get an old config section or be executed as a migration.
func (s *Store) ImportReceiverSettings(ctx context.Context, plan *Plan, stage string, legacy any, base bridge.RoutingConfig) error {
	item := plan.Item
	pkg := item.Package
	if !plan.Downloads() || !isReceiver(pkg.Manifest) || pkg.Pin.ManifestSHA256 != receiverManifestSHA ||
		item.Previous != nil && len(item.Previous.Package.Manifest.Settings) > 0 {
		return nil
	}
	if s.state.Generation+1 != plan.next.Generation {
		return ErrChanged
	}
	if s.Catalog.Revoked(pkg.Artifact.SHA256) {
		return errRevoked
	}
	if stage == "" || digestOf(pkg.Raw) != receiverManifestSHA {
		return errors.New("Не удалось проверить пакет для переноса настроек.")
	}
	return s.importSettings(ctx, plan, stage, legacy, base)
}

// Invoke the installed program in its own data directory, with the same
// restricted environment and bounded JSON transport as a service call.
func (s *Store) importSettings(ctx context.Context, plan *Plan, stage string, legacy any, base bridge.RoutingConfig) error {
	item := plan.Item
	dir := filepath.Join(s.root, "data", item.Instance)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	proc, err := launch(filepath.Join(stage, "run"), dir, "", item.Package.Target == "linux-sh")
	if err != nil {
		return err
	}
	resp, err := proc.exchange(ctx, Request{Method: "migrate", Config: legacy})
	proc.close(err != nil)
	if err != nil {
		return err
	}
	settings, ok := resp.Status["settings"].(map[string]any)
	if !ok || resp.Error != "" || resp.Status["state"] != "stopped" {
		return errors.New("Плагин не смог перенести настройки.")
	}
	// Preserve changes the user entered on the installation form.
	for key, value := range item.Settings {
		if value != item.Package.Manifest.Settings[key].Default {
			settings[key] = value
		}
	}
	if err := item.setSettings(settings); err != nil {
		return err
	}
	if err := validateSnapshot(item.Snapshot); err != nil {
		return err
	}
	plan.Item = item
	plan.next.Installed[plan.next.index(item.Package.Manifest.ID)] = item
	// Commands capture the settings path and snapshot key when compiled.
	// Rebuild before commit, so the very first voice call matches the service.
	policy, err := bridge.CompileRouting(s.compose(base, plan.next, item.Package.Manifest.ID))
	if err != nil {
		return err
	}
	plan.Policy = policy
	return nil
}
