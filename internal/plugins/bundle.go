package plugins

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

const maxBundleBytes = 64 << 20
const maxBundleFiles = 512

var invalidBundle = errors.New("Некорректный или повреждённый пакет расширения.")

func bundleName(name string) bool {
	if name == "." || !fs.ValidPath(name) || len(name) > 220 || strings.Count(name, "/") > 10 {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if !artifactFileRE.MatchString(part) {
			return false
		}
	}
	return true
}

func (a Artifact) validFor(target, service string) bool {
	if a.Format == "" {
		plain := Artifact{File: a.File, Size: a.Size, SHA256: a.SHA256}
		return a == plain && !strings.Contains(target, "@")
	}
	if a.Format != "tar.gz" || service != "stdio" || !bundleName(a.Entrypoint) {
		return false
	}
	if a.UnpackedSize <= 0 || a.UnpackedSize > maxBundleBytes || a.MinMemory < 0 || a.MinMemory > 1<<32 {
		return false
	}
	if a.Audio != "" && a.Audio != "alsa" && a.Audio != "station" {
		return false
	}
	switch a.GStreamer {
	case "", "any", "elf32", "elf64":
	default:
		return false
	}
	switch a.Storage {
	case "compressed":
		return a.TreeSHA256 == ""
	case "unpacked":
		return ValidSHA256(a.TreeSHA256)
	default:
		return false
	}
}

// Only ordinary files in a fresh private directory. Bound metadata and padding
// independently from declared file sizes. Reject a second gzip member.
func (a Artifact) unpack(target string, r io.Reader, dest string) error {
	if !a.validFor(target, "stdio") {
		return invalidBundle
	}
	var root *os.Root
	if dest != "" {
		var err error
		root, err = os.OpenRoot(dest)
		if err != nil {
			return err
		}
		defer root.Close()
	}
	raw := bufio.NewReader(r)
	z, err := gzip.NewReader(raw)
	if err != nil {
		return invalidBundle
	}
	defer z.Close()
	z.Multistream(false)
	stream := &io.LimitedReader{R: z, N: a.UnpackedSize + (2 << 20)}
	tr := tar.NewReader(stream)
	seen := map[string]bool{}
	var total int64
	arch, _, _ := strings.Cut(target, "@")
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil || h.Typeflag != tar.TypeReg || h.Format != tar.FormatUSTAR || !bundleName(h.Name) || seen[h.Name] || len(seen) >= maxBundleFiles || h.Size < 0 || h.Size > a.UnpackedSize-total {
			return invalidBundle
		}
		for parent := filepath.Dir(h.Name); parent != "."; parent = filepath.Dir(parent) {
			if seen[parent] {
				return invalidBundle
			}
		}
		for path := range seen {
			if strings.HasPrefix(path, h.Name+"/") {
				return invalidBundle
			}
		}
		seen[h.Name] = true
		total += h.Size
		mode := os.FileMode(0600)
		if h.Mode&0111 != 0 {
			mode = 0700
		}
		if h.Name == a.Entrypoint && mode != 0700 {
			return invalidBundle
		}
		var f *os.File
		var w io.Writer = io.Discard
		if root != nil {
			if !filepath.IsLocal(h.Name) {
				return invalidBundle
			}
			if err = root.MkdirAll(filepath.Dir(h.Name), 0700); err != nil {
				return err
			}
			f, err = root.OpenFile(h.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			w = f
		}
		body := io.TeeReader(tr, w)
		if h.Name == a.Entrypoint {
			err = ValidateArtifact(arch, body)
		}
		if err == nil {
			_, err = io.Copy(io.Discard, body)
		}
		if f != nil {
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			return err
		}
	}
	if total != a.UnpackedSize || !seen[a.Entrypoint] {
		return invalidBundle
	}
	tail, err := io.ReadAll(stream)
	if err != nil || stream.N == 0 || len(tail) > 65536 {
		return invalidBundle
	}
	for _, b := range tail {
		if b != 0 {
			return invalidBundle
		}
	}
	if _, err = raw.ReadByte(); err != io.EOF {
		return invalidBundle
	}
	return nil
}

func extractPackage(path string, p Package, dir string) error {
	f, info, err := localfile.Open(path, localfile.NoFollow)
	if err != nil {
		return err
	}
	defer f.Close()
	if info.Size() != p.Artifact.Size {
		return invalidBundle
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	return p.Artifact.unpackTo(p.Target, f, io.Discard, dir)
}

// Unpacked installs discard the archive. Bind file names, modes and contents
// to the second digest pinned in the manifest.
func treeDigest(dir string) (string, error) {
	h := sha256.New()
	var total int64
	var count int
	err := filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || count >= maxBundleFiles {
			return invalidBundle
		}
		count++
		rel, err := filepath.Rel(dir, name)
		if err != nil || !bundleName(rel) {
			return invalidBundle
		}
		f, info, err := localfile.Open(name, localfile.NoFollow)
		if err != nil {
			return err
		}
		defer f.Close()
		total += info.Size()
		if total > maxBundleBytes {
			return invalidBundle
		}
		fmt.Fprintf(h, "%s %o %d\n", rel, info.Mode().Perm(), info.Size())
		_, err = io.CopyN(h, f, info.Size())
		return err
	})
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

func (r *service) launch() (*child, error) {
	p := r.item.Package
	var media *service
	if p.Manifest.Media && !p.Manifest.Playback && !r.store.UsesStationPlayer() {
		media = r
	}
	a := p.Artifact
	if a.Format == "" {
		return launchWithRoot(r.exe, r.dir, r.settings, p.Target == "linux-sh", "", nil, slices.Contains(r.item.Providers, "stt"), r.item.Platform != nil, media)
	}
	// Download and rollback space is no longer needed at launch.
	if err := a.checkRuntime(CurrentDevice()); err != nil {
		return nil, err
	}
	dir := filepath.Join(filepath.Dir(r.exe), "package")
	cleanup := func() {}
	if a.Storage == "compressed" {
		tmp, err := os.MkdirTemp("", "quasar-plugin-"+p.Manifest.ID+"-")
		if err != nil {
			return nil, err
		}
		cleanup = func() { os.RemoveAll(tmp) }
		dir = filepath.Join(tmp, "package")
		if err = extractPackage(r.exe, p, dir); err != nil {
			cleanup()
			return nil, err
		}
	} else if sum, err := treeDigest(dir); err != nil || sum != a.TreeSHA256 {
		return nil, invalidBundle
	}
	arch, _, _ := strings.Cut(p.Target, "@")
	c, err := launchWithRoot(filepath.Join(dir, a.Entrypoint), r.dir, r.settings, arch == "linux-sh", dir, cleanup, slices.Contains(r.item.Providers, "stt"), r.item.Platform != nil, media)
	if err != nil {
		cleanup()
		return nil, err
	}
	return c, nil
}
