package plugins

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBundledPlugin(t *testing.T) {
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "")
	t.Setenv("QUASAR_PLUGIN_CATALOG_KEY", "")
	c := NewCatalog(t.TempDir(), nil)
	cards := c.List()
	if len(cards) != 3 || cards[0].ID != "bridge-hello" || cards[1].ID != "counter" || cards[2].ID != "station-status" {
		t.Fatal(cards, c.Status())
	}
	cards[0].Targets[0] = "linux-arm64"
	s, err := c.Resolve(t.Context(), "bridge-hello")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := c.Download(t.Context(), s, &buf); err != nil {
		t.Fatal(err)
	}
	if err := s.Artifact.Verify(s.Target, &buf); err != nil {
		t.Fatal(err)
	}
	s.Raw = []byte("other manifest")
	if c.Download(t.Context(), s, io.Discard) == nil {
		t.Fatal("downloaded changed manifest")
	}
}

func TestBundledIdentity(t *testing.T) {
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "")
	t.Setenv("QUASAR_PLUGIN_CATALOG_KEY", "")
	c := NewCatalog(t.TempDir(), nil)
	for _, card := range c.List() {
		src, err := c.Resolve(t.Context(), card.ID)
		if err != nil {
			t.Fatal(err)
		}
		pkg := Package{Catalog: true, Source: src}
		if !c.IsBundled(pkg) {
			t.Fatal("embedded source", card.ID)
		}
		raw, err := json.Marshal(pkg)
		var installed Package
		if err != nil || json.Unmarshal(raw, &installed) != nil || !c.IsBundled(installed) {
			t.Fatal("reloaded package", card.ID)
		}
		for _, change := range []func(*Package){
			func(p *Package) { p.Catalog = false },
			func(p *Package) { p.Pin.RepositoryID = 42 },
			func(p *Package) { p.Pin.ManifestSHA256 = strings.Repeat("0", 64) },
			func(p *Package) { p.Manifest.Version = "9.0.0" },
			func(p *Package) { p.Artifact.SHA256 = strings.Repeat("0", 64) },
			func(p *Package) { p.Target = "linux-arm64" },
			func(p *Package) { p.Raw = []byte("other") },
		} {
			other := pkg
			change(&other)
			if c.IsBundled(other) {
				t.Fatalf("accepted changed package %s", card.ID)
			}
		}
	}
}

type catalogFixture struct{ source Source }

func (f *catalogFixture) ResolveRelease(_ context.Context, repo, tag, digest string) (Source, error) {
	if repo != f.source.Pin.Repository || tag != f.source.Pin.Tag || digest != f.source.Pin.ManifestSHA256 {
		return Source{}, errors.New("missing release pin")
	}
	return f.source, nil
}
func (f *catalogFixture) Download(_ context.Context, s Source, w io.Writer) error {
	return errors.New("unexpected download")
}

func TestSignedCatalog(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var body atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer server.Close()
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", server.URL)
	t.Setenv("QUASAR_PLUGIN_CATALOG_KEY", base64.StdEncoding.EncodeToString(pub))
	root := t.TempDir()
	source, err := bundledSource("template/sh")
	if err != nil {
		t.Fatal(err)
	}
	source.Pin.Repository = "sample/repo"
	source.Pin.RepositoryID, source.Pin.OwnerID, source.Pin.ReleaseID = 1, 2, 3
	gh := &catalogFixture{source}
	load := func() *Catalog {
		c := NewCatalog(root, nil)
		if c.initErr != nil {
			t.Fatal(c.initErr)
		}
		c.client.Transport = server.Client().Transport
		c.github = gh
		return c
	}
	c := load()
	if c.Revoked(source.Artifact.SHA256) {
		t.Fatal("missing cache disabled a direct plugin")
	}
	if c.Check(source) == nil {
		t.Fatal("missing catalog accepted")
	}
	idx := CatalogIndex{Schema: 1, Sequence: 4, Expires: time.Now().UTC().Add(time.Hour), Entries: []Card{CardFor(source)}, Revocations: []Revocation{}}
	sign := func() []byte {
		data, err := idx.Sign(key)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	first := sign()
	body.Store(first)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := c.Refresh(t.Context()); err != nil {
				t.Error(err)
			}
			if len(c.List()) != 1 {
				t.Error(c.Status())
			}
		})
	}
	wg.Wait()
	c = load()
	s, err := c.Resolve(t.Context(), source.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	gh.source.Pin.OwnerID++
	if _, err := c.Resolve(t.Context(), s.Manifest.ID); err == nil {
		t.Fatal("changed owner accepted")
	}
	gh.source = source
	for _, change := range []func(*Source){
		func(s *Source) { s.Pin.ReleaseID++ },
		func(s *Source) { s.Pin.RepositoryID++ },
		func(s *Source) { s.Pin.Commit = strings.Repeat("a", 40) },
		func(s *Source) { s.Pin.Tag = "v9.9.9" },
		func(s *Source) { s.Pin.ManifestSHA256 = strings.Repeat("f", 64) },
		func(s *Source) { s.Artifact.Size++ },
		func(s *Source) { s.Manifest.Version = "1.2.3" },
	} {
		changed := s
		change(&changed)
		if c.Check(changed) == nil {
			t.Fatal("accepted changed source")
		}
	}
	idx.Sequence = 5
	idx.Revocations = []Revocation{{SHA256: s.Artifact.SHA256, Reason: "removed"}}
	revoked := sign()
	bad := bytes.Clone(revoked)
	bad[45] ^= 1
	body.Store(bad)
	if c.Refresh(t.Context()) == nil || c.Check(s) != nil {
		t.Fatal("bad signature replaced good catalog")
	}
	body.Store(revoked)
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c = load()
	if !c.Revoked(s.Artifact.SHA256) || c.Check(s) == nil {
		t.Fatal("revocation not restored")
	}
	idx.Entries[0].PR = 3
	for _, raw := range [][]byte{first, sign(), make([]byte, maxCatalogBytes+1)} {
		body.Store(raw)
		if c.Refresh(t.Context()) == nil {
			t.Fatal("rollback, conflict or oversized catalog accepted")
		}
	}
	idx.Sequence++
	prior := idx.Revocations
	idx.Revocations = []Revocation{}
	body.Store(sign())
	if c.Refresh(t.Context()) == nil {
		t.Fatal("revocation removed")
	}
	idx.Revocations = prior
	idx.Expires = time.Now().Add(-time.Hour)
	payload, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := json.Marshal(catalogEnvelope{Payload: payload, Signature: ed25519.Sign(key, payload)})
	if err != nil {
		t.Fatal(err)
	}
	body.Store(expired)
	if c.Refresh(t.Context()) == nil {
		t.Fatal("expired refresh accepted")
	}
	if err := os.WriteFile(c.path, expired, 0600); err != nil {
		t.Fatal(err)
	}
	c = load()
	if _, err := c.Resolve(t.Context(), s.Manifest.ID); err == nil || len(c.List()) != 1 || !c.Revoked(s.Artifact.SHA256) || !strings.Contains(c.Status(), "истёк") {
		t.Fatalf("expired catalog: %v, %v", err, c.Status())
	}
	if err := os.WriteFile(c.path, bad, 0600); err != nil {
		t.Fatal(err)
	}
	c = NewCatalog(root, nil)
	if c.initErr == nil || c.RevocationReason(s.Artifact.SHA256) == "" || !c.Revoked(strings.Repeat("d", 64)) {
		t.Fatal("corrupted local catalog lost the revocation state")
	}
}

func TestCatalogRejectsUntrustedInput(t *testing.T) {
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "http://example.org/catalog.json")
	t.Setenv("QUASAR_PLUGIN_CATALOG_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if c := NewCatalog(t.TempDir(), nil); c.initErr == nil || len(c.List()) != 0 || c.Revoked("direct") {
		t.Fatal("insecure URL accepted")
	}
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "https://example.org/catalog.json")
	t.Setenv("QUASAR_PLUGIN_CATALOG_KEY", "broken")
	if c := NewCatalog(t.TempDir(), nil); c.initErr == nil || len(c.List()) != 0 || c.Revoked("direct") {
		t.Fatal("invalid public key accepted")
	}
}
