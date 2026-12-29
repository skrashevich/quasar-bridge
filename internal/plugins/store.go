package plugins

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"syscall"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

const registryLimit = 4 << 20

type Package struct {
	Source
	Catalog bool `json:"catalog"`
	File    bool `json:"file,omitzero"`
}

// FilePackage pins the manifest before the browser sends any executable.
// The client cannot supply an artifact name, target or trust level.
func FilePackage(raw []byte) (Package, error) {
	m, err := ParseManifest(raw)
	if err != nil {
		return Package{}, err
	}
	target, artifact, err := m.SelectArtifact()
	if err != nil {
		return Package{}, err
	}
	pin := Pin{Repository: "file/" + m.ID, Tag: "v" + m.Version, ManifestSHA256: digestOf(raw)}
	return Package{File: true, Source: Source{Manifest: m, Raw: raw, Pin: pin, Target: target, Artifact: artifact}}, nil
}

type Binding struct {
	WakeWords      []string       `json:"wake_words,omitempty"`
	Arguments      map[string]any `json:"arguments,omitempty"`
	Action         string         `json:"action"`
	Prefixes       []string       `json:"prefixes"`
	ClassifierHint string         `json:"classifier_hint"`
}
type Grants struct {
	Platform          *PlatformGrant                 `json:"platform,omitzero"`
	DialogueOverrides map[string]dialogue.ActionMode `json:"dialogue_overrides,omitempty"`
	AppendActions     []string                       `json:"append_actions,omitempty"`
	Autostart         bool                           `json:"autostart,omitzero"`
	Context           bool                           `json:"context,omitzero"`
	Events            []string                       `json:"events,omitempty"`
	Providers         []string                       `json:"providers,omitempty"`
}
type Snapshot struct {
	Grants
	SecretSet     map[string]bool `json:"secret_set,omitempty"`
	SettingsRef   string          `json:"settings_ref,omitempty"`
	secrets       map[string]any
	DisabledTools []string       `json:"disabled_tools,omitempty"`
	Package       Package        `json:"source"`
	Settings      map[string]any `json:"settings"`
	Bindings      []Binding      `json:"bindings"`
	Enabled       bool           `json:"enabled"`
}
type Installation struct {
	Snapshot
	Instance string    `json:"instance"`
	Previous *Snapshot `json:"previous,omitempty"`
}
type Registry struct {
	// Persist the choice even after removal. AirPlay identity outlives the plugin.
	AirPlayManaged bool           `json:"airplay_managed,omitzero"`
	Schema         int            `json:"schema"`
	Generation     uint64         `json:"generation"`
	Installed      []Installation `json:"installed"`
}

// The control plane serializes state changes with configuration edits. Runners
// only take gate, never the configuration lock or a network lock.
type Store struct {
	voicePrefs voicePreferences
	services   servicePool
	root       string
	Catalog    *Catalog
	GitHub     *GitHub
	state      Registry
	disk       [32]byte
	Problem    string
	broken     map[string]string
	gate       sync.Mutex
	allowed    map[string]string
	running    map[string]invocation
}
type invocation struct {
	cancel context.CancelFunc
	digest string
}

func Open(configPath string) *Store { return OpenForEcosystem(configPath, Yandex) }

func OpenForEcosystem(configPath, ecosystem string) *Store {
	dir, err := filepath.Abs(filepath.Dir(configPath))
	s := &Store{root: filepath.Join(dir, "plugins"), GitHub: NewGitHub(), state: Registry{Schema: 1}, broken: map[string]string{}, running: map[string]invocation{}}
	s.Catalog = newCatalog(s.root, s.GitHub, ecosystem)
	if err != nil {
		s.Problem = "Не удалось определить каталог состояния."
	} else if err := s.load(); err != nil {
		s.Problem = err.Error()
	}
	s.loadVoice()
	s.activate()
	return s
}

func (s *Store) path(name string) string { return filepath.Join(s.root, name) }
func (s *Store) State() Registry         { return s.state }
func (s *Store) FreeBytes() int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(filepath.Dir(s.root), &st) != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
func (s *Store) readRegistry() ([]byte, error) {
	data, _, err := localfile.Read(s.path("installed.json"), localfile.NoFollow, registryLimit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

var instanceID = regexp.MustCompile("^[A-Z2-7]{26,64}$")

// Installed manifests predate some action defaults. Reconstruct the same
// representation as ParseManifest so bundled identity checks remain exact.
func (s *Snapshot) restoreDefaults() {
	restoreServiceDefaults(s)
	for id, a := range s.Package.Manifest.Actions {
		if a.Dialogue == "" {
			a.Dialogue = dialogue.Preserve
			s.Package.Manifest.Actions[id] = a
		}
	}
}

func (s *Store) load() error {
	data, err := s.readRegistry()
	if err != nil {
		return err
	}
	s.disk = sha256.Sum256(data)
	if data == nil {
		return nil
	}
	var reg Registry
	invalid := errors.New("Реестр расширений повреждён. Проверьте plugins/installed.json.")
	if json.Unmarshal(data, &reg, json.RejectUnknownMembers(true)) != nil || reg.Schema != 1 || len(reg.Installed) > 64 {
		return invalid
	}
	seen := map[string]bool{}
	instances := map[string]bool{}
	for n := range reg.Installed {
		item := &reg.Installed[n]
		item.Snapshot.restoreDefaults()
		if item.Previous != nil {
			item.Previous.restoreDefaults()
		}
		id := item.Package.Manifest.ID
		if !instanceID.MatchString(item.Instance) || seen[id] || instances[item.Instance] || !pluginIDRE.MatchString(id) {
			return invalid
		}
		seen[id], instances[item.Instance] = true, true
		if err := s.loadSecrets(&item.Snapshot, item.Instance); err != nil {
			s.broken[id] = err.Error()
		} else if err := s.verify(item.Snapshot, item.Instance); err != nil {
			s.broken[id] = err.Error()
		}
	}
	s.state = reg
	return nil
}

func digestOf(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }
func settingsBytes(cfg map[string]any) []byte {
	b, _ := json.Marshal(cfg, json.Deterministic(true))
	return b
}
func (s *Store) configPath(item Installation) string {
	return filepath.Join(s.root, "settings", item.Instance, item.settingsID()+".json")
}
func (s *Store) release(p Package) string {
	return filepath.Join(s.root, "releases", p.Manifest.ID, p.Pin.ManifestSHA256, p.Target)
}
func (s *Store) verify(snap Snapshot, instance string) error {
	p := snap.Package
	invalid := errors.New("Манифест или файл расширения повреждён либо отсутствует.")
	raw, err := json.Marshal(p.Manifest)
	if err != nil || !ValidSHA256(p.Pin.ManifestSHA256) {
		return invalid
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return invalid
	}
	target, artifact, err := m.SelectArtifact()
	if err != nil || target != p.Target || artifact != p.Artifact {
		return invalid
	}
	dir := s.release(p)
	b, _, err := localfile.Read(filepath.Join(dir, "plugin.json"), localfile.NoFollow, 64<<10)
	if err != nil || digestOf(b) != p.Pin.ManifestSHA256 {
		return invalid
	}
	actual, err := ParseManifest(b)
	if err != nil {
		return invalid
	}
	a, _ := json.Marshal(actual, json.Deterministic(true))
	expected, _ := json.Marshal(m, json.Deterministic(true))
	if !bytes.Equal(a, expected) {
		return invalid
	}
	if err := validateSnapshot(snap); err != nil {
		return err
	}
	cfg, _, err := localfile.Read(s.configPath(Installation{Instance: instance, Snapshot: snap}), localfile.NoFollow, 128<<10)
	if err != nil || !bytes.Equal(cfg, settingsBytes(snap.runtimeSettings())) {
		return invalid
	}
	if artifact.Storage == "unpacked" {
		sum, err := treeDigest(filepath.Join(dir, "package"))
		if err != nil || sum != artifact.TreeSHA256 {
			return invalidBundle
		}
		return nil
	}
	return checkFile(filepath.Join(dir, "run"), target, artifact)
}

func checkFile(path, target string, artifact Artifact) error {
	f, info, err := localfile.Open(path, localfile.NoFollow)
	if err != nil {
		return err
	}
	defer f.Close()
	if info.Size() != artifact.Size {
		return errors.New("Неверный размер программы.")
	}
	return artifact.Verify(target, f)
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func atomicFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	// Rename is the commit point. The file is already visible to readers even
	// if the filesystem cannot flush its directory metadata.
	if err := syncDir(dir); err != nil {
		slog.Warn("plugin_directory_sync_failed", "error", err)
	}
	return nil
}

// Stage runs without the configuration lock. No code is executed here.
func (s *Store) Stage(ctx context.Context, p Package) (string, error) {
	return s.StageWithReader(ctx, p, nil)
}

func (s *Store) StageWithReader(ctx context.Context, p Package, upload io.Reader) (string, error) {
	if err := s.CheckCompatibility(p.Manifest); err != nil {
		return "", err
	}
	if p.File != (upload != nil) || p.File && p.Catalog {
		return "", errors.New("Неверный источник файла расширения.")
	}
	if s.Catalog.Revoked(p.Artifact.SHA256) {
		return "", errRevoked
	}
	if digestOf(p.Raw) != p.Pin.ManifestSHA256 {
		return "", errors.New("Хеш манифеста изменился.")
	}
	if err := p.Artifact.checkResources(s.FreeBytes()); err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.path("staging"), 0700); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(s.path("staging"), "install-")
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(stage)
		}
	}()
	// Extract directly into a private staging directory. Nothing becomes
	// executable by the supervisor until both digests have been verified.
	receive := func(w io.Writer, dest string) error {
		switch {
		case p.File:
			return p.Artifact.unpackTo(p.Target, upload, w, dest)
		case p.Catalog:
			return s.Catalog.download(ctx, p.Source, w, dest)
		default:
			return s.GitHub.download(ctx, p.Source, w, dest)
		}
	}
	if p.Artifact.Storage == "unpacked" {
		dest := filepath.Join(stage, "package")
		if err = os.Mkdir(dest, 0700); err != nil {
			return "", err
		}
		if err = receive(io.Discard, dest); err != nil {
			return "", err
		}
		if sum, err := treeDigest(dest); err != nil || sum != p.Artifact.TreeSHA256 {
			return "", invalidBundle
		}
	} else {
		mode := os.FileMode(0700)
		if p.Artifact.Format != "" {
			mode = 0600
		}
		f, err := os.OpenFile(filepath.Join(stage, "run"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return "", err
		}
		if err = receive(f, ""); err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return "", err
		}
	}
	if err = atomicFile(filepath.Join(stage, "plugin.json"), p.Raw, 0600); err != nil {
		return "", err
	}
	keep = true
	return stage, nil
}

func (s *Store) prepare(item Installation, stage string) error {
	if stage != "" {
		dir := s.release(item.Package)
		if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
			return err
		}
		if err := os.Rename(stage, dir); err != nil {
			// A previous attempt may already have published these immutable bytes.
			if _, statErr := os.Stat(dir); statErr != nil {
				return err
			}
		} else if err = syncDir(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(s.root, "data", item.Instance), 0700); err != nil {
		return err
	}
	cfg := s.configPath(item)
	if err := os.MkdirAll(filepath.Dir(cfg), 0700); err != nil {
		return err
	}
	if err := atomicFile(cfg, settingsBytes(item.runtimeSettings()), 0600); err != nil {
		return err
	}
	return s.verify(item.Snapshot, item.Instance)
}

func (s *Store) persist(next Registry) error {
	raw, err := json.Marshal(next, json.Deterministic(true))
	if err != nil || len(raw) > registryLimit {
		return errors.New("Реестр расширений слишком велик.")
	}
	prev, err := s.readRegistry()
	if err != nil || sha256.Sum256(prev) != s.disk {
		return errors.New("plugin registry changed externally")
	}
	if prev != nil {
		if err = atomicFile(s.path("installed.previous.json"), prev, 0600); err != nil {
			return err
		}
	}
	if err = atomicFile(s.path("installed.json"), raw, 0600); err != nil {
		return err
	}
	s.state = next
	s.disk = sha256.Sum256(raw)
	return nil
}

func (s *Store) activate() {
	s.gate.Lock()
	defer s.gate.Unlock()
	s.allowed = map[string]string{}
	for _, i := range s.state.Installed {
		if i.Enabled && s.CheckCompatibility(i.Package.Manifest) == nil && s.broken[i.Package.Manifest.ID] == "" && !s.Catalog.Revoked(i.Package.Artifact.SHA256) {
			s.allowed[i.Instance] = snapshotKey(i)
		}
	}
	for _, r := range s.running {
		if s.Catalog.Revoked(r.digest) {
			r.cancel()
		}
	}
}

func snapshotKey(i Installation) string {
	data, _ := json.Marshal(i.Snapshot, json.Deterministic(true))
	return digestOf(data)
}

func (s *Store) acquire(ctx context.Context, instance, key, digest string) (context.Context, context.CancelFunc, error) {
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.allowed[instance] != key || s.Catalog.Revoked(digest) {
		return ctx, nil, errors.New("расширение выключено или изменилось")
	}
	if _, ok := s.running[instance]; ok {
		return ctx, nil, errors.New("расширение занято")
	}
	ctx, cancel := context.WithCancel(ctx)
	s.running[instance] = invocation{cancel: cancel, digest: digest}
	return ctx, func() { cancel(); s.gate.Lock(); delete(s.running, instance); s.gate.Unlock() }, nil
}

func (s *Store) RefreshPermissions() { s.activate() }
func (r Registry) index(id string) int {
	return slices.IndexFunc(r.Installed, func(i Installation) bool { return i.Package.Manifest.ID == id })
}
func newInstance() string                { return rand.Text() }
func commandID(id, action string) string { return fmt.Sprintf("p.%s.%s", id, action) }
