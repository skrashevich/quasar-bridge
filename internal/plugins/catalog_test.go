package plugins

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestBundledPlugin(t *testing.T) {
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", "")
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
func (f *catalogFixture) download(_ context.Context, s Source, w io.Writer, _ string) error {
	return errors.New("unexpected download")
}

func TestHTTPSCatalog(t *testing.T) {
	var body atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer server.Close()
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", server.URL)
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
	encode := func() []byte {
		data, err := json.Marshal(idx)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	first := encode()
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
	if !strings.Contains(c.Status(), "Каталог №4") {
		t.Fatal(c.Status())
	}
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
	revoked := encode()
	bad := bytes.Replace(revoked, []byte(`"schema":1`), []byte(`"schema":2`), 1)
	body.Store(bad)
	if c.Refresh(t.Context()) == nil || c.Check(s) != nil {
		t.Fatal("invalid index replaced good catalog")
	}
	body.Store(revoked)
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c = load()
	if !c.Revoked(s.Artifact.SHA256) || c.Check(s) == nil {
		t.Fatal("revocation not restored")
	}
	// A different feed must start with its own sequence and revocations.
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", server.URL+"/other.json")
	other := load()
	if len(other.List()) != 0 || other.Revoked(s.Artifact.SHA256) || other.path == c.path {
		t.Fatal("catalog state leaked between URLs")
	}
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", server.URL)
	idx.Entries[0].PR = 3
	for _, raw := range [][]byte{first, encode(), make([]byte, MaxCatalogBytes+1)} {
		body.Store(raw)
		if c.Refresh(t.Context()) == nil {
			t.Fatal("rollback, conflict or oversized catalog accepted")
		}
	}
	idx.Sequence++
	prior := idx.Revocations
	idx.Revocations = []Revocation{}
	body.Store(encode())
	if c.Refresh(t.Context()) == nil {
		t.Fatal("revocation removed")
	}
	idx.Revocations = prior
	idx.Expires = time.Now().Add(-time.Hour)
	expired := encode()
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
	for _, address := range []string{
		"http://example.org/catalog.json", "https:///catalog.json",
		"https://user:pass@example.org/catalog.json", "https://example.org/catalog.json?token=1",
		"https://example.org/catalog.json#fragment",
	} {
		t.Setenv("QUASAR_PLUGIN_CATALOG_URL", address)
		if c := NewCatalog(t.TempDir(), nil); c.initErr == nil || len(c.List()) != 0 || c.Revoked("direct") {
			t.Fatalf("accepted %q", address)
		}
	}
}

func TestCatalogStrictJSON(t *testing.T) {
	const valid = `{"schema":1,"sequence":3,"expires":"2030-01-01T00:00:00Z","entries":[],"revocations":[]}`
	if _, err := openCatalog([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{
		`{"extra":true,` + valid[1:],
		`{"schema":1,` + valid[1:],
		strings.Replace(valid, `"entries":[]`, `"entries":null`, 1),
		valid + valid,
	} {
		if _, err := openCatalog([]byte(input)); err == nil {
			t.Fatalf("accepted %s", input)
		}
	}
}

func TestDefaultCatalogOfflineAndUpdates(t *testing.T) {
	const key = "QUASAR_PLUGIN_CATALOG_URL"
	const wantURL = "https://raw.githubusercontent.com/skrashevich/quasar-bridge-plugins/plugin-catalog/catalog-platforms.json"
	t.Setenv(key, "https://raw.githubusercontent.com/skrashevich/quasar-bridge/plugin-catalog/catalog.json")
	if old := NewCatalog(t.TempDir(), nil); old.url != wantURL || !old.IsDefault() {
		t.Fatalf("old catalog URL resolved to %q", old.url)
	}
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	c := NewCatalog(root, nil)
	if c.url != wantURL || !c.IsDefault() || !c.RefreshDue() || len(c.List()) != 3 {
		t.Fatal("missing default catalog or offline fallback", c.Status())
	}
	local, err := c.Resolve(t.Context(), "bridge-hello")
	if err != nil {
		t.Fatal(err)
	}
	card := CardFor(local)
	card.Repository, card.RepositoryID, card.OwnerID = pluginsRepository, pluginsRepositoryID, pluginsOwnerID
	card.ReleaseID, card.Tag = 1, "bridge-hello-v"+card.Version
	extra := card
	extra.ID, extra.Tag, extra.ReleaseID = "yt-music", "yt-music-v"+extra.Version, 2
	idx := CatalogIndex{Schema: 1, Sequence: 1, Expires: time.Now().Add(time.Hour),
		Entries: []Card{card, extra}, Revocations: []Revocation{}}
	c.client.Transport = pluginTransport(func(r *http.Request) *http.Response {
		if r.URL.String() != wantURL || r.Method != http.MethodGet {
			t.Fatal("unexpected request", r.URL)
		}
		data, err := json.Marshal(idx)
		if err != nil {
			t.Fatal(err)
		}
		return ghResult(200, string(data))
	})
	if err := c.Refresh(t.Context()); err != nil || c.RefreshDue() {
		t.Fatal(err, c.Status())
	}
	if cards := c.List(); len(cards) != 4 || cards[0].RepositoryID != 0 || cards[3].ID != extra.ID {
		t.Fatal("duplicate local card or missing remote entry", cards)
	}
	if err := c.Download(t.Context(), local, io.Discard); err != nil {
		t.Fatal(err)
	}
	cached := NewCatalog(root, nil)
	cached.client.Transport = pluginTransport(func(*http.Request) *http.Response { return ghResult(503, "") })
	if cached.Refresh(t.Context()) == nil || len(cached.List()) != 4 || cached.Check(local) != nil {
		t.Fatal("lost cache or local fallback on refresh failure")
	}
	store := testStore(t)
	store.Catalog = c
	current := Package{Source: local, Catalog: true}
	plan := examplePlan(t, store, current)
	stage, err := store.Stage(t.Context(), current)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(plan, stage); err != nil {
		t.Fatal(err)
	}
	remote := local
	remote.Raw = bytes.Replace(local.Raw, []byte(local.Manifest.Version), []byte("1.1.0"), 1)
	remote.Manifest, err = ParseManifest(remote.Raw)
	if err != nil {
		t.Fatal(err)
	}
	remote.Pin = Pin{Repository: pluginsRepository, RepositoryID: pluginsRepositoryID, OwnerID: pluginsOwnerID,
		Tag: "bridge-hello-v1.1.0", ReleaseID: 3, AssetID: 4, ManifestSHA256: digestOf(remote.Raw)}
	c.github = &catalogFixture{remote}
	idx.Entries[0] = CardFor(remote)
	idx.Entries[0].OwnerID++
	idx.Sequence++
	idx.Entries = idx.Entries[:1]
	if err := c.Refresh(t.Context()); err != nil || c.Check(local) != nil {
		t.Fatal("another owner shadowed a bundled ID", err)
	}
	idx.Entries[0].OwnerID--
	idx.Sequence++
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	next, err := c.Resolve(t.Context(), local.Manifest.ID)
	if err != nil || next.Pin != remote.Pin || c.Check(local) == nil {
		t.Fatal("incorrect remote selection or stale plan accepted", err)
	}
	pkg := Package{Source: next, Catalog: true}
	if c.IsBundled(pkg) {
		t.Fatal("remote upgrade bypassed confirmation")
	}
	edit := Edit{Operation: "update", ID: local.Manifest.ID, Generation: store.State().Generation, Bindings: plan.Item.Bindings}
	upgrade, err := store.Plan(bridge.DefaultRoutingConfig(), edit, pkg)
	if err != nil || upgrade.Item.Previous == nil || upgrade.Item.Instance != plan.Item.Instance {
		t.Fatal("could not update bundled plugin in place", err)
	}
	c.index.Expires = time.Now().Add(-time.Minute)
	if c.Check(local) != nil || c.Check(remote) == nil || !c.RefreshDue() {
		t.Fatal("expired catalog did not fall back to the bundled release")
	}
	t.Setenv(key, "")
	offline := NewCatalog(root, nil)
	if offline.RefreshDue() || offline.url != "" || len(offline.List()) != 3 {
		t.Fatal("explicit offline configuration ignored")
	}
}

func TestCatalogEcosystems(t *testing.T) {
	_, pkg := adapterFixture(t, "1.0.0")
	src := pkg.Source
	src.Pin = Pin{Repository: "org/plugin", RepositoryID: 1, OwnerID: 2, ReleaseID: 3, Tag: "v1.0.0", ManifestSHA256: digestOf(src.Raw)}
	card := CardFor(src)
	if !card.Matches(src) || len(card.Ecosystems) != 1 || card.Ecosystems[0] != "demo" {
		t.Fatal("missing ecosystem in card")
	}
	changed := card
	changed.Ecosystems = nil
	if changed.Matches(src) {
		t.Fatal("catalog may not suppress manifest restrictions")
	}
	changed.Ecosystems = []string{"demo", "demo"}
	index := CatalogIndex{Schema: 1, Sequence: 1, Expires: time.Now().Add(time.Hour), Entries: []Card{changed}, Revocations: []Revocation{}}
	if index.Validate() == nil {
		t.Fatal("accepted duplicate ecosystem")
	}
	shared := card
	shared.ID, shared.Tag, shared.ReleaseID, shared.Ecosystems = "generic", "generic-v1.0.0", 4, nil
	multi := card
	multi.ID, multi.Tag, multi.ReleaseID, multi.Ecosystems = "multi", "multi-v1.0.0", 5, []string{"demo", "yandex"}
	index.Entries = []Card{card, shared, multi}
	if err := index.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		count      int
		canResolve bool
	}{
		{Yandex, 2, false}, {"demo", 3, true}, {"other", 1, false}, {"", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Catalog{ecosystem: tc.name, index: index}
			cards := c.List()
			if len(cards) != tc.count {
				t.Fatal(cards)
			}
			if tc.canResolve {
				c.github = &catalogFixture{src}
				cards[0].Ecosystems[0] = "changed"
			}
			// No GitHub client on incompatible hosts. Resolve must stop before fetching.
			_, err := c.Resolve(t.Context(), card.ID)
			if (err == nil) != tc.canResolve {
				t.Fatalf("resolve %v", err)
			}
			if (c.Check(src) == nil) != tc.canResolve {
				t.Fatal("catalog check bypassed")
			}
		})
	}
}

func TestDefaultCatalogLegacyRollout(t *testing.T) {
	t.Setenv("QUASAR_PLUGIN_CATALOG_URL", legacyCatalogURL)
	root := t.TempDir()
	c := NewCatalog(root, nil)
	idx := CatalogIndex{Schema: 1, Sequence: 10, Expires: time.Now().Add(time.Hour), Entries: []Card{}, Revocations: []Revocation{{SHA256: strings.Repeat("a", 64), Reason: "old"}}}
	raw, _ := json.Marshal(idx)
	if err := os.WriteFile(filepath.Join(root, "catalog-url-"+digestOf([]byte(legacyCatalogURL))+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	c = NewCatalog(root, nil)
	if !c.Revoked(idx.Revocations[0].SHA256) {
		t.Fatal("lost old revocations")
	}
	idx.Sequence++
	c.client.Transport = pluginTransport(func(r *http.Request) *http.Response {
		switch r.URL.String() {
		case DefaultCatalogURL:
			return ghResult(404, "")
		case legacyCatalogURL:
			data, _ := json.Marshal(idx)
			return ghResult(200, string(data))
		}
		t.Fatal(r.URL)
		return nil
	})
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.index.Sequence != 11 {
		t.Fatal(c.index.Sequence)
	}
	idx.Sequence++
	idx.Revocations = []Revocation{}
	if c.Refresh(t.Context()) == nil {
		t.Fatal("fallback removed revocation")
	}
}
