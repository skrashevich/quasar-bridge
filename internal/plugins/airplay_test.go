package plugins

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAirPlayMigrationPinsProjectRelease(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("Linux amd64 test ELF")
	}
	s := testStore(t)
	exe := make([]byte, 64)
	copy(exe, "\x7fELF\x02\x01\x01")
	exe[16], exe[18] = 2, 62
	raw := receiverManifest(t, exe)
	const base = "/repos/" + pluginsRepository
	owner, repo := pluginsOwnerID, pluginsRepositoryID
	downloads := 0
	s.GitHub.client.Transport = pluginTransport(func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case base:
			return ghResult(200, fmt.Sprintf(`{"id":%d,"owner":{"id":%d},"full_name":"skrashevich/quasar-bridge-plugins"}`, repo, owner))
		case base + "/releases/tags/airplay-v1.1.0":
			return ghResult(200, fmt.Sprintf(`{"id":12,"tag_name":"airplay-v1.1.0","assets":[
    {"id":13,"name":"plugin.json","state":"uploaded","size":%d},
    {"id":14,"name":"receiver","state":"uploaded","size":64}]}`, len(raw)))
		case base + "/releases/assets/13":
			return ghResult(200, string(raw))
		case base + "/releases/assets/14":
			downloads++
			return ghResult(200, string(exe))
		default:
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
			return nil
		}
	})
	if _, _, err := s.AirPlayPackage(t.Context(), "9.0.0", "release"); err == nil {
		t.Fatal("accepted a different manifest")
	}
	pkg, err := s.receiverRelease(t.Context(), digestOf(raw))
	if err != nil || pkg.File || pkg.Catalog || pkg.Pin.Tag != "airplay-v1.1.0" {
		t.Fatal(err)
	}
	if _, err := s.Stage(t.Context(), pkg); err != nil {
		t.Fatal(err)
	}
	owner++
	if _, err := s.receiverRelease(t.Context(), digestOf(raw)); err == nil {
		t.Fatal("transferred repository accepted")
	}
	owner--
	repo++
	if _, err := s.receiverRelease(t.Context(), digestOf(raw)); err == nil {
		t.Fatal("replacement repository accepted")
	}
	if downloads != 1 {
		t.Fatal("unexpected downloads", downloads)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "receiver"), exe, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AirPlayPackage(t.Context(), "2.0.0", dir); err == nil {
		t.Fatal("wrong offline version accepted")
	}
	offline, f, err := s.AirPlayPackage(t.Context(), "dev", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := s.StageWithReader(t.Context(), offline, f); err != nil {
		t.Fatal(err)
	}
}
