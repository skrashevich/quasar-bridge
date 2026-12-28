package plugins

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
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

	"github.com/skrashevich/quasar-bridge/internal/localfile"
	bundled "github.com/skrashevich/quasar-bridge/plugins"
)

var bundledDirs = []string{"template/sh", "examples/counter", "examples/station-status"}

type catalogSource interface {
	ResolveRelease(context.Context, string, string, string) (Source, error)
	Download(context.Context, Source, io.Writer) error
}

// Catalog serves immutable snapshots. Network calls never hold mu.
type Catalog struct {
	bundled   map[string]string // plugin ID to embedded directory, immutable after init
	github    catalogSource
	client    *http.Client
	url, path string
	key       ed25519.PublicKey
	initErr   error
	mu        sync.RWMutex
	index     CatalogIndex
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
	c := &Catalog{github: gh, url: os.Getenv("QUASAR_PLUGIN_CATALOG_URL")}
	c.initErr = c.init(root, os.Getenv("QUASAR_PLUGIN_CATALOG_KEY"))
	return c
}

func (c *Catalog) init(root, encoded string) error {
	if c.url == "" && encoded == "" {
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
			c.index.Entries = append(c.index.Entries, CardFor(demo))
		}
		return nil
	}
	u, err := url.Parse(c.url)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return errors.New("QUASAR_PLUGIN_CATALOG_URL must be an HTTPS URL without credentials or query")
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return errors.New("invalid QUASAR_PLUGIN_CATALOG_KEY")
	}
	c.key = key
	c.client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c.path = filepath.Join(root, fmt.Sprintf("catalog-%x.json", key))
	raw, _, err := localfile.Read(c.path, localfile.NoFollow, maxCatalogBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	index, err := openCatalog(raw, c.key)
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

func (c *Catalog) List() []Card {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entries := slices.Clone(c.index.Entries)
	for i := range entries {
		entries[i].Targets = slices.Clone(entries[i].Targets)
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
		return "Обновите каталог для первой загрузки"
	}
	date := c.index.Expires.UTC().Format(time.RFC3339)
	if !time.Now().Before(c.index.Expires) {
		return "Срок действия каталога истёк " + date
	}
	return fmt.Sprintf("Подпись проверена · каталог №%d до %s", c.index.Sequence, date)
}

func (c *Catalog) Revoked(digest string) bool {
	return c.RevocationReason(digest) != ""
}

func (c *Catalog) RevocationReason(digest string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// The path is set only after URL/key validation. An unreadable or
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
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(request)
	if err != nil {
		return errors.New("catalog download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("catalog HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return err
	}
	next, err := openCatalog(raw, c.key)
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
	return nil
}

func (c *Catalog) find(id string) (Card, error) {
	if c.initErr != nil {
		return Card{}, c.initErr
	}
	if c.url != "" && !time.Now().Before(c.index.Expires) {
		return Card{}, errors.New("catalog missing or expired")
	}
	for _, entry := range c.index.Entries {
		if entry.ID == id {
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
	if dir, ok := c.bundled[id]; ok {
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
		return errors.New("manifest differs from signed release")
	}
	if reason := c.revoked[s.Artifact.SHA256]; reason != "" {
		return errors.New("revoked: " + reason)
	}
	return nil
}

func (c *Catalog) Download(ctx context.Context, s Source, w io.Writer) error {
	if err := c.Check(s); err != nil {
		return err
	}
	dir, ok := c.bundled[s.Manifest.ID]
	if !ok {
		return c.github.Download(ctx, s, w)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return copyBundled(dir, s.Artifact, w)
}
