package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

type fixture struct {
	source    plugins.Source
	downloads int
	err       error
}

func (f *fixture) ResolveTargets(_ context.Context, repo, tag string) (map[string]plugins.Source, error) {
	if f.source.Pin.Repository != repo || f.source.Pin.Tag != tag {
		return nil, errors.New("wrong release")
	}
	return map[string]plugins.Source{f.source.Target: f.source}, nil
}

func (f *fixture) Download(_ context.Context, _ plugins.Source, _ io.Writer) error {
	f.downloads++
	return f.err
}

func TestBuild(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"entries", "revocations"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	digest := strings.Repeat("a", 64)
	file := plugins.Artifact{File: "demo.sh", Size: 100, SHA256: strings.Repeat("b", 64)}
	gh := &fixture{source: plugins.Source{
		Pin:      plugins.Pin{Repository: "owner/repo", Tag: "demo-v1.0.0", ManifestSHA256: digest, OwnerID: 10, RepositoryID: 20, ReleaseID: 30},
		Manifest: plugins.Manifest{ID: "demo", Version: "1.0.0", Name: "Demo", Summary: "Example", Artifacts: map[string]plugins.Artifact{"linux-sh": file}},
		Target:   "linux-sh", Artifact: file,
	}}
	const path = "entries/demo.json"
	request := `{"repository":"owner/repo","tag":"demo-v1.0.0","manifest_sha256":"` + digest + `"}`
	for _, invalid := range []string{
		`{"unsupported":1,` + request[1:],
		strings.Replace(request, digest, strings.Repeat("c", 64), 1),
		strings.Replace(request, digest, "", 1),
		strings.Replace(request, "demo-v1.0.0", "", 1),
	} {
		write(path, invalid)
		if _, err := build(dir, gh, now); err == nil || gh.downloads != 0 {
			t.Fatal("accepted invalid entry or downloaded an unpinned file", invalid)
		}
	}
	write(path, request)
	gh.err = errors.New("bad file digest")
	if _, err := build(dir, gh, now); !errors.Is(err, gh.err) {
		t.Fatal("ignored download error", err)
	}
	gh.err = nil
	revoked := strings.Repeat("d", 64)
	record := `{"sha256":"` + revoked + `","reason":"withdrawn"}`
	write("revocations/"+revoked+".json", record)
	data, err := build(dir, gh, now)
	if err != nil {
		t.Fatal(err)
	}
	var idx plugins.CatalogIndex
	if err := json.Unmarshal(data, &idx, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	if err := idx.Validate(); err != nil {
		t.Fatal(err)
	}
	if gh.downloads != 2 || len(idx.Entries) != 1 || !idx.Entries[0].Matches(gh.source) || !idx.Expires.Equal(now.Add(14*24*time.Hour)) ||
		len(idx.Revocations) != 1 || idx.Revocations[0].SHA256 != revoked {
		t.Fatal("unexpected catalog", idx)
	}
	write("revocations/"+file.SHA256+".json", record)
	if _, err := build(dir, gh, now); err == nil {
		t.Fatal("accepted mismatched filename")
	}
	write("revocations/"+file.SHA256+".json", strings.Replace(record, revoked, file.SHA256, 1))
	if _, err := build(dir, gh, now); err == nil {
		t.Fatal("accepted revoked artifact")
	}
}
