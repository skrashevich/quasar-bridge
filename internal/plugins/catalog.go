package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	bundled "github.com/skrashevich/quasar-bridge-plugins/plugins"
	"github.com/skrashevich/quasar-bridge/internal/localfile"
)

const (
	catalogBase         = "https://raw.githubusercontent.com/" + pluginsRepository + "/plugin-catalog/"
	DefaultCatalogURL   = catalogBase + "catalog-platforms.json"
	legacyCatalogURL    = catalogBase + "catalog.json"
	pluginsRepository   = "skrashevich/quasar-bridge-plugins"
	pluginsRepositoryID = 1514731663
	pluginsOwnerID      = 15078499
)

var bundledDirs = []string{"template/sh", "examples/counter", "examples/station-status"}

type catalogSource interface {
	ResolveRelease(context.Context, string, string, string) (Source, error)
	download(context.Context, Source, io.Writer, string) error
}

// Catalog serves immutable snapshots. Network calls never hold mu.
type Catalog struct {
	ecosystem string
	bundled   map[string]string // plugin ID to embedded directory, immutable after init
	github    catalogSource
	client    *http.Client
	url, path string
	initErr   error
	mu        sync.RWMutex
	index     CatalogIndex
	offline   []Card
	checked   time.Time
	revoked   map[string]string
}

func bundledSource(dir string) (Source, error) {
	data, err := bundled.Scripts.ReadFile(dir + "/plugin.json")
	if err != nil {
		return Source{}, err
	}
	m, err := ParseManifest(data)
	if err != nil {
		return Source{}, err
	}
	target, a, err := m.SelectArtifact()
	if err != nil {
		return Source{}, err
	}
	if err := copyBundled(dir, a, io.Discard); err != nil {
		return Source{}, err
	}
	return Source{
		Manifest: m, Raw: data, Target: target, Artifact: a,
		Pin: Pin{Repository: "builtin/" + m.ID, Tag: "v" + m.Version, ManifestSHA256: digestOf(data)},
	}, nil
}

// IsBundled checks the actual package, including installed snapshots that
// no longer carry Raw. A GitHub owner can also be named "builtin".
func (c *Catalog) IsBundled(pkg Package) bool {
	dir, ok := c.bundled[pkg.Manifest.ID]
	if !pkg.Catalog || !ok {
		return false
	}
	want, err := bundledSource(dir)
	return err == nil && pkg.Pin == want.Pin && pkg.Target == want.Target &&
		pkg.Artifact == want.Artifact && reflect.DeepEqual(pkg.Manifest, want.Manifest) &&
		(pkg.Raw == nil || bytes.Equal(pkg.Raw, want.Raw))
}

func copyBundled(dir string, a Artifact, w io.Writer) error {
	file, err := bundled.Scripts.Open(dir + "/" + a.File)
	if err != nil {
		return err
	}
	defer file.Close()
	return a.verifyTo("linux-sh", file, w)
}

func NewCatalog(root string, gh *GitHub) *Catalog {
	return newCatalog(root, gh, Yandex)
}
func newCatalog(root string, gh *GitHub, ecosystem string) *Catalog {
	address, configured := os.LookupEnv("QUASAR_PLUGIN_CATALOG_URL")
	if !configured || address == legacyCatalogURL || address == "https://raw.githubusercontent.com/skrashevich/quasar-bridge/plugin-catalog/catalog.json" {
		address = DefaultCatalogURL
	}
	c := &Catalog{github: gh, url: address, ecosystem: ecosystem}
	c.initErr = c.init(root)
	return c
}

func (c *Catalog) init(root string) error {
	if c.url == "" || c.url == DefaultCatalogURL {
		c.bundled = make(map[string]string)
		for _, dir := range bundledDirs {
			demo, err := bundledSource(dir)
			if err != nil {
				return err
			}
			id := demo.Manifest.ID
			if _, exists := c.bundled[id]; exists {
				return fmt.Errorf("duplicate bundled plugin %s", id)
			}
			c.bundled[id] = dir
			c.offline = append(c.offline, CardFor(demo))
		}
	}
	if c.url == "" {
		return nil
	}
	u, err := url.Parse(c.url)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return errors.New("QUASAR_PLUGIN_CATALOG_URL must be an HTTPS URL without credentials or query")
	}
	c.client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c.path = filepath.Join(root, "catalog-url-"+digestOf([]byte(c.url))+".json")
	raw, _, err := localfile.Read(c.path, localfile.NoFollow, MaxCatalogBytes)
	// Carry forward sequence and revocations when first upgrading. Never put
	// extended cards into the cache read by older, strict JSON parsers.
	if errors.Is(err, os.ErrNotExist) && c.IsDefault() {
		previous := filepath.Join(root, "catalog-url-"+digestOf([]byte(legacyCatalogURL))+".json")
		raw, _, err = localfile.Read(previous, localfile.NoFollow, MaxCatalogBytes)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	index, err := openCatalog(raw)
	if err != nil {
		return fmt.Errorf("invalid catalog cache: %w", err)
	}
	// Even after expiry, keep previously verified revocations active.
	c.publish(index)
	return nil
}

func (c *Catalog) publish(idx CatalogIndex) {
	c.index = idx
	c.revoked = make(map[string]string, len(idx.Revocations))
	for _, r := range idx.Revocations {
		c.revoked[r.SHA256] = r.Reason
	}
}

// Keep bundled scripts available offline. An official newer release replaces
// the card, never the installed package or the bundled approval policy.
func (c *Catalog) cards() []Card {
	cards := slices.DeleteFunc(slices.Clone(c.offline), func(card Card) bool { return !c.supports(card.Ecosystems) })
	for _, entry := range c.index.Entries {
		if !c.supports(entry.Ecosystems) {
			continue
		}
		if _, exists := c.bundled[entry.ID]; !exists {
			cards = append(cards, entry)
			continue
		}
		if !officialSource(entry.Repository, entry.RepositoryID, entry.OwnerID) || !time.Now().Before(c.index.Expires) {
			continue
		}
		for i, local := range cards {
			if entry.ID == local.ID && newer(entry.Version, local.Version) {
				cards[i] = entry
			}
		}
	}
	return cards
}

func officialSource(repo string, repositoryID, ownerID int64) bool {
	return repo == pluginsRepository && repositoryID == pluginsRepositoryID && ownerID == pluginsOwnerID
}

func (c *Catalog) IsDefault() bool { return c.url == DefaultCatalogURL }

// RefreshDue is a hint to the web panel. Opening the catalog shows the cache
// first. CLI invocations and Bridge startup never initiate a catalog fetch.
func (c *Catalog) RefreshDue() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.url != "" && c.initErr == nil && (time.Since(c.checked) >= 15*time.Minute ||
		!time.Now().Before(c.index.Expires))
}

func (c *Catalog) List() []Card {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entries := c.cards()
	for i := range entries {
		entries[i].Targets = slices.Clone(entries[i].Targets)
		entries[i].Ecosystems = slices.Clone(entries[i].Ecosystems)
	}
	return entries
}

func (c *Catalog) Status() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	switch {
	case c.initErr != nil:
		return c.initErr.Error()
	case c.url == "":
		return "Встроенные расширения · без сети"
	case c.index.Sequence == 0:
		return "Каталог ещё не загружен"
	}
	date := c.index.Expires.UTC().Format(time.RFC3339)
	if !time.Now().Before(c.index.Expires) {
		return "Срок действия каталога истёк " + date
	}
	return fmt.Sprintf("Каталог №%d · действует до %s", c.index.Sequence, date)
}

func (c *Catalog) Revoked(digest string) bool {
	return c.RevocationReason(digest) != ""
}

func (c *Catalog) RevocationReason(digest string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// The path is set only after URL validation. An unreadable or
	// untrusted cache may have held revocations, so never silently forget it.
	if c.initErr != nil && c.path != "" {
		return "Не удалось проверить локальный список отзывов каталога."
	}
	return c.revoked[digest]
}

func (c *Catalog) Refresh(ctx context.Context) error {
	if c.initErr != nil || c.url == "" {
		return c.initErr
	}
	return c.refresh(ctx, c.url)
}

func (c *Catalog) refresh(ctx context.Context, address string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(request)
	if err != nil {
		return errors.New("catalog download failed")
	}
	defer resp.Body.Close()
	// During rollout the official publisher may still serve only the old
	// index. Custom registries and other HTTP failures never change origin.
	if resp.StatusCode == http.StatusNotFound && address == DefaultCatalogURL {
		return c.refresh(ctx, legacyCatalogURL)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("catalog HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxCatalogBytes+1))
	if err != nil {
		return err
	}
	next, err := openCatalog(raw)
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if !time.Now().Before(next.Expires) {
		return errors.New("catalog expired")
	}
	if next.Sequence < c.index.Sequence {
		return errors.New("catalog rollback rejected")
	}
	if next.Sequence == c.index.Sequence {
		if !reflect.DeepEqual(next, c.index) {
			return errors.New("catalog changed without incrementing sequence")
		}
		c.checked = time.Now()
		return nil
	}
	seen := make(map[string]bool, len(next.Revocations))
	for _, r := range next.Revocations {
		seen[r.SHA256] = true
	}
	for digest := range c.revoked {
		if !seen[digest] {
			return errors.New("missing prior revocation")
		}
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0700); err != nil {
		return err
	}
	if err := atomicFile(c.path, raw, 0600); err != nil {
		return err
	}
	c.publish(next)
	c.checked = time.Now()
	return nil
}

func (c *Catalog) find(id string) (Card, error) {
	if c.initErr != nil {
		return Card{}, c.initErr
	}
	for _, entry := range c.cards() {
		if entry.ID == id {
			if entry.RepositoryID != 0 && !time.Now().Before(c.index.Expires) {
				return Card{}, errors.New("catalog missing or expired")
			}
			return entry, nil
		}
	}
	return Card{}, errors.New("release not listed in catalog")
}

func (c *Catalog) Resolve(ctx context.Context, id string) (Source, error) {
	c.mu.RLock()
	card, err := c.find(id)
	c.mu.RUnlock()
	if err != nil {
		return Source{}, err
	}
	var s Source
	if dir, ok := c.bundled[id]; ok && card.RepositoryID == 0 {
		s, err = bundledSource(dir)
	} else {
		s, err = c.github.ResolveRelease(ctx, card.Repository, card.Tag, card.ManifestSHA256)
	}
	if err != nil {
		return Source{}, err
	}
	if !card.Matches(s) {
		return Source{}, errors.New("release differs from catalog")
	}
	if err := c.Check(s); err != nil {
		return Source{}, err
	}
	return s, nil
}

func (c *Catalog) Check(s Source) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	card, err := c.find(s.Manifest.ID)
	if err != nil {
		return err
	}
	if !card.Matches(s) || digestOf(s.Raw) != card.ManifestSHA256 {
		return errors.New("catalog release changed")
	}
	m, err := ParseManifest(s.Raw)
	if err != nil || !reflect.DeepEqual(m, s.Manifest) {
		return errors.New("manifest differs from catalog release")
	}
	if reason := c.revoked[s.Artifact.SHA256]; reason != "" {
		return errors.New("revoked: " + reason)
	}
	return nil
}

func (c *Catalog) Download(ctx context.Context, s Source, w io.Writer) error {
	return c.download(ctx, s, w, "")
}

func (c *Catalog) download(ctx context.Context, s Source, w io.Writer, dest string) error {
	if err := c.Check(s); err != nil {
		return err
	}
	dir, ok := c.bundled[s.Manifest.ID]
	if !ok || s.Pin.RepositoryID != 0 {
		return c.github.download(ctx, s, w, dest)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return copyBundled(dir, s.Artifact, w)
}
