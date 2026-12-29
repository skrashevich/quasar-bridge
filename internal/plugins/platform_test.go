package plugins

import (
	"encoding/json/v2"
	"os"
	"slices"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func adapterFixture(t *testing.T, version string) (Manifest, Package) {
	t.Helper()
	data, err := os.ReadFile("../../plugins/examples/as09a/plugin.base.json")
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err = json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	m.Version = version
	m.Artifacts = map[string]Artifact{"linux-sh": {File: "run.sh", Size: int64(len(receiverScript)), SHA256: digestOf([]byte(receiverScript))}}
	data, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := FilePackage(data)
	if err != nil {
		t.Fatal(err)
	}
	return m, pkg
}

func TestPlatformManifestRestrictions(t *testing.T) {
	for name, change := range map[string]func(*Manifest){
		"unsupported version":       func(m *Manifest) { m.Platform.Versions = []int{2} },
		"invalid mode":              func(m *Manifest) { m.Platform.Mode = "cloud" },
		"no stop":                   func(m *Manifest) { m.Platform.Capabilities = []string{"input.pcm", "output.pcm"} },
		"undeclared provider":       func(m *Manifest) { m.Providers = []string{"tts"} },
		"unknown capability":        func(m *Manifest) { m.Platform.Capabilities = append(m.Platform.Capabilities, "admin") },
		"no native proxy":           func(m *Manifest) { m.Platform.Capabilities = append(m.Platform.Capabilities, "native.forward") },
		"speaker triggered adapter": func(m *Manifest) { a := m.Actions["start"]; a.Prefixes = []string{"start"}; m.Actions["start"] = a },
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := adapterFixture(t, "1.0.0")
			change(&m)
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = ParseManifest(data); err == nil {
				t.Fatal("accepted incompatible platform")
			}
		})
	}
}

func TestPlatformRequiresNewGrantAfterUpgrade(t *testing.T) {
	m, pkg := adapterFixture(t, "1.0.0")
	s := testStore(t)
	defer s.CloseServices()
	cfg := bridge.DefaultRoutingConfig()
	g := &PlatformGrant{Endpoints: []string{"speaker"}, Microphone: true}
	edit := Edit{ID: m.ID, Operation: "install", Grants: Grants{Platform: g}}
	if _, err := s.Plan(cfg, edit, pkg); err == nil {
		t.Fatal("grant in install accepted")
	}
	serviceEdit(t, s, Edit{ID: m.ID, Operation: "install"}, pkg, receiverScript)
	edit.Operation = "configure"
	for _, bad := range []*PlatformGrant{{}, {Endpoints: []string{"speaker"}}, {Endpoints: []string{"speaker"}, Native: true, Microphone: true}, {Endpoints: []string{"../bad"}, Microphone: true}} {
		invalid := edit
		invalid.Generation = s.State().Generation
		invalid.Platform = bad
		if _, err := s.Plan(cfg, invalid, Package{}); err == nil {
			t.Fatal("invalid grant accepted", bad)
		}
	}
	serviceEdit(t, s, edit, Package{}, "")
	if s.ServiceAvailable(m.ID) {
		t.Fatal("CLI started service")
	}
	s.SetPlatformEngine(&bridge.Engine{}, false)
	s.SyncServices(cfg, nil)
	if !s.ServiceAvailable(m.ID) {
		t.Fatal("service missing after grant")
	}
	if !slices.EqualFunc(s.Compose(cfg).Rules, cfg.Rules, func(a, b bridge.RoutingRule) bool { return a.Name == b.Name }) {
		t.Fatal("management actions became voice rules")
	}
	_, newPkg := adapterFixture(t, "1.1.0")
	serviceEdit(t, s, Edit{ID: m.ID, Operation: "update"}, newPkg, receiverScript)
	if s.ServiceAvailable(m.ID) || s.State().Installed[0].Platform != nil {
		t.Fatal("grant persisted on upgrade")
	}
	serviceEdit(t, s, edit, Package{}, "")
	serviceEdit(t, s, Edit{ID: m.ID, Operation: "rollback"}, Package{}, "")
	if s.ServiceAvailable(m.ID) || s.State().Installed[0].Platform != nil {
		t.Fatal("grant persisted on rollback")
	}
}
