package plugins

import (
	bundled "github.com/skrashevich/quasar-bridge-plugins/plugins"

	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const bundleScript = `#!/bin/sh
set -eu
test -r "$QUASAR_PLUGIN_ROOT/share/value"
test . -ef "$QUASAR_PLUGIN_DATA"
sleep 60 </dev/null >/dev/null 2>&1 &
echo $! > child.pid
while read -r line; do
 case "$line" in
 *'"method":"stop"'*) echo '{"status":{"state":"stopped"}}';exit ;;
 *) echo '{"status":{"state":"running"}}';;
 esac
done
`

func makeBundle(t *testing.T, extra string, kind byte) (Artifact, []byte) {
	t.Helper()
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	tw := tar.NewWriter(z)
	add := func(name, body string, mode int64, typ byte) {
		h := &tar.Header{Name: name, Size: int64(len(body)), Mode: mode, Format: tar.FormatUSTAR, Typeflag: typ}
		if typ == tar.TypeSymlink || typ == tar.TypeLink {
			h.Linkname = "bin/run"
			h.Size = 0
			body = ""
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	add("bin/run", bundleScript, 0700, tar.TypeReg)
	add(extra, "1", 0600, kind)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return Artifact{File: "service.tar.gz", SHA256: digestOf(buf.Bytes()), Size: int64(buf.Len()), Format: "tar.gz", Entrypoint: "bin/run", Storage: "compressed", UnpackedSize: int64(len(bundleScript) + 1)}, buf.Bytes()
}

func TestModelBundleResources(t *testing.T) {
	a := Artifact{Format: "tar.gz", Storage: "unpacked", Size: 34 << 20, UnpackedSize: 42 << 20}
	if a.maxSize() < a.Size || (Artifact{}).maxSize() != 16<<20 {
		t.Fatal("incorrect artifact limits")
	}
	if err := a.checkDeviceResources(Device{}, 44<<20); err != nil {
		t.Fatal(err)
	}
	if a.checkDeviceResources(Device{}, 43<<20) == nil {
		t.Fatal("insufficient reserve accepted")
	}
	a.Size = 65 << 20
	if a.Verify("linux-arm64", bytes.NewReader(nil)) == nil {
		t.Fatal("oversized bundle accepted")
	}
}

func TestBundleValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind byte
	}{
		{"../run", tar.TypeReg}, {"/var/run", tar.TypeReg}, {"bin/run", tar.TypeReg}, {"bin", tar.TypeReg}, {"bin/run/child", tar.TypeReg}, {"share/./test", tar.TypeReg}, {"link", tar.TypeSymlink}, {"hard", tar.TypeLink},
	} {
		a, b := makeBundle(t, tc.name, tc.kind)
		if a.Verify("linux-sh", bytes.NewReader(b)) == nil {
			t.Errorf("accepted %s", tc.name)
		}
	}
	a, b := makeBundle(t, "share/value", tar.TypeReg)
	if err := a.Verify("linux-sh", bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	for _, f := range []func(*Artifact){
		func(a *Artifact) { a.UnpackedSize-- }, func(a *Artifact) { a.Entrypoint = "share/value" }, func(a *Artifact) { a.Entrypoint = "bin/missing" }, func(a *Artifact) { a.SHA256 = strings.Repeat("f", 64) },
	} {
		invalid := a
		f(&invalid)
		if invalid.Verify("linux-sh", bytes.NewReader(b)) == nil {
			t.Fatal("invalid metadata accepted")
		}
	}
	if a.Verify("linux-arm64", bytes.NewReader(b)) == nil {
		t.Fatal("wrong ABI accepted")
	}
	b = append(b, b...)
	a.Size = int64(len(b))
	a.SHA256 = digestOf(b)
	if a.Verify("linux-sh", bytes.NewReader(b)) == nil {
		t.Fatal("concatenated members accepted")
	}
}

func TestBundleProfile(t *testing.T) {
	a, _ := makeBundle(t, "share/value", tar.TypeReg)
	a.MinMemory = 8 << 20
	a.GStreamer = "elf32"
	a.Audio = "alsa"
	d := Device{Target: "linux-arm64", Model: "test", GStreamer: "elf32", Audio: true, Temporary: 4 << 20, Memory: 16 << 20}
	m := Manifest{Artifacts: map[string]Artifact{"linux-arm64@test": a, "linux-arm64": {File: "generic"}}}
	if target, _, _ := m.selectFor(d); target != "linux-arm64@test" {
		t.Fatal(target)
	}
	d.GStreamer = "elf64"
	if target, _, _ := m.selectFor(d); target != "linux-arm64" {
		t.Fatal(target)
	}
	if err := a.checkDeviceResources(d, 8<<20); err != nil {
		t.Fatal(err)
	}
	if a.checkDeviceResources(d, 1) == nil {
		t.Fatal("disk")
	}
	d.Memory = 9 << 20
	if a.checkDeviceResources(d, 8<<20) == nil {
		t.Fatal("memory")
	}
	d.Memory = 16 << 20
	d.Temporary = 1
	if a.checkDeviceResources(d, 8<<20) == nil {
		t.Fatal("temporary space")
	}
}

func TestBundleService(t *testing.T) {
	for _, storage := range []string{"compressed", "unpacked"} {
		t.Run(storage, func(t *testing.T) {
			s := testStore(t)
			defer s.CloseServices()
			a, b := makeBundle(t, "share/value", tar.TypeReg)
			if storage == "unpacked" {
				dir := t.TempDir()
				if err := a.unpack("linux-sh", bytes.NewReader(b), dir); err != nil {
					t.Fatal(err)
				}
				var err error
				a.Storage = storage
				a.TreeSHA256, err = treeDigest(dir)
				if err != nil {
					t.Fatal(err)
				}
			}
			data, err := bundled.Fixtures.ReadFile("yt-music/plugin.base.json")
			if err != nil {
				t.Fatal(err)
			}
			var m Manifest
			if err = json.Unmarshal(data, &m); err != nil {
				t.Fatal(err)
			}
			m.Artifacts = map[string]Artifact{"linux-sh": a}
			data, err = json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			p, err := FilePackage(data)
			if err != nil {
				t.Fatal(err)
			}
			serviceEdit(t, s, Edit{Operation: "install", ID: m.ID}, p, string(b))
			if _, err = s.CallService(t.Context(), m.ID, Request{Method: "start"}); err != nil {
				t.Fatal(err)
			}
			r := s.service(m.ID)
			root := filepath.Dir(filepath.Dir(r.child.cmd.Args[1]))
			if _, err = os.Stat(filepath.Join(root, "share/value")); err != nil {
				t.Fatal(err)
			}
			if _, err = s.CallService(t.Context(), m.ID, Request{Method: "stop"}); err != nil {
				t.Fatal(err)
			}
			if storage == "compressed" {
				for i := 0; i < 100; i++ {
					if _, err = os.Stat(root); os.IsNotExist(err) {
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
				t.Fatal("runtime leaked")
			}
			if err = os.WriteFile(filepath.Join(root, "share/value"), []byte("2"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err = s.CallService(t.Context(), m.ID, Request{Method: "start"}); err == nil {
				t.Fatal("tampered files accepted")
			}
		})
	}
}

func TestBundleExtractionBoundary(t *testing.T) {
	dest, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dest, "share")); err != nil {
		t.Fatal(err)
	}
	a, b := makeBundle(t, "share/value", tar.TypeReg)
	if err := a.unpack("linux-sh", bytes.NewReader(b), dest); err == nil {
		t.Fatal("accepted directory redirect")
	}
	if files, err := os.ReadDir(outside); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}
