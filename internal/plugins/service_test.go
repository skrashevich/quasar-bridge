package plugins

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func receiverManifest(t *testing.T, binary []byte) []byte {
	t.Helper()
	raw, err := os.ReadFile("../../plugins/airplay/plugin.base.json")
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err = json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.Artifacts = map[string]Artifact{"linux-amd64": {File: "receiver", SHA256: digestOf(binary), Size: int64(len(binary))}}
	raw, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestReceiverManifest(t *testing.T) {
	raw := receiverManifest(t, []byte("test"))
	m, err := ParseManifest(raw)
	if err != nil || m.Service != "airplay" {
		t.Fatal(m, err)
	}
	for _, change := range [][2]string{
		{`"service":"airplay"`, `"service":"unknown"`},
		{`"id":"airplay"`, `"id":"other"`},
		{`"service":"airplay",`, ""},
		{`"actions":{}`, `"actions":{"test":{"title":"Test","effect":"read","example":"Test"}}`},
		{`"actions":{}`, `"actions":{},"settings":{"test":{"label":"Test","type":"string","default":"a"}}`},
		{"linux-amd64", "linux-sh"},
	} {
		if _, err := ParseManifest(bytes.Replace(raw, []byte(change[0]), []byte(change[1]), 1)); err == nil {
			t.Errorf("accepted %v", change)
		}
	}
}

func TestUploadedFileRequiresExactArtifact(t *testing.T) {
	s := testStore(t)
	pkg, err := FilePackage([]byte(exampleManifest()))
	if err != nil {
		t.Fatal(err)
	}
	if s.Catalog.IsBundled(pkg) {
		t.Fatal("file treated as bundled")
	}
	for _, bad := range []string{exampleScript + "x", exampleScript[1:], strings.Replace(exampleScript, "hi", "no", 1)} {
		if _, err := s.StageWithReader(t.Context(), pkg, strings.NewReader(bad)); err == nil {
			t.Fatal("accepted incorrect upload")
		}
	}
	if _, err := s.Stage(t.Context(), pkg); err == nil {
		t.Fatal("missing file accepted")
	}
	if files, err := os.ReadDir(s.path("staging")); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}

func TestInstalledReceiver(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("Linux amd64 test ELF")
	}
	binary := make([]byte, 64)
	copy(binary, "\x7fELF\x02\x01\x01")
	binary[16], binary[18] = 2, 62
	pkg, err := FilePackage(receiverManifest(t, binary))
	if err != nil {
		t.Fatal(err)
	}
	s := testStore(t)
	base := bridge.DefaultRoutingConfig()
	edit := func(op string) {
		t.Helper()
		plan, err := s.Plan(base, Edit{Operation: op, ID: "airplay", Generation: s.State().Generation}, pkg)
		if err != nil {
			t.Fatal(err)
		}
		stage := ""
		if plan.Downloads() {
			stage, err = s.StageWithReader(t.Context(), pkg, bytes.NewReader(binary))
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Commit(plan, stage); err != nil {
			t.Fatal(err)
		}
		if err := s.Cleanup(plan); err != nil {
			t.Fatal(err)
		}
	}
	edit("install")
	path := s.ServicePath("airplay")
	if path == "" || len(s.Compose(base).Rules) != len(base.Rules) {
		t.Fatal("service unavailable or injected voice rules")
	}
	config := filepath.Join(filepath.Dir(s.root), "config.json")
	s = Open(config)
	if s.ServicePath("airplay") != path {
		t.Fatal("restart lost receiver")
	}
	edit("disable")
	if s.ServicePath("airplay") != "" {
		t.Fatal("disabled receiver available")
	}
	edit("enable")
	if s.ServicePath("airplay") != path {
		t.Fatal("enabled receiver unavailable")
	}
	if err := os.WriteFile(path, []byte("bad"), 0700); err != nil {
		t.Fatal(err)
	}
	s = Open(config)
	if s.ServicePath("airplay") != "" {
		t.Fatal("broken receiver available")
	}
	edit("remove")
	if !Open(config).State().AirPlayManaged {
		t.Fatal("removal would reinstall AirPlay on restart")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("receiver binary not removed")
	}
}
