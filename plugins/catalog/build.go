// Build the static community catalog in CI. Run from the repository root.
// Release assets are checked as data and never executed.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

type entry struct {
	Repository     string `json:"repository"`
	Tag            string `json:"tag"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Review         string `json:"review,omitempty"`
	PR             int64  `json:"pr,omitzero"`
}

type releases interface {
	ResolveTargets(context.Context, string, string) (map[string]plugins.Source, error)
	Download(context.Context, plugins.Source, io.Writer) error
}

func (e entry) resolve(gh releases, id string, revoked map[string]bool) (plugins.Card, error) {
	var card plugins.Card
	if !plugins.ValidRepository(e.Repository) || e.Tag == "" || !plugins.ValidSHA256(e.ManifestSHA256) {
		return card, errors.New("expected repository, tag and manifest_sha256")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	targets, err := gh.ResolveTargets(ctx, e.Repository, e.Tag)
	if err != nil {
		return card, err
	}
	if len(targets) == 0 {
		return card, errors.New("no release artifacts")
	}
	for target, s := range targets {
		if card.ID == "" {
			card = plugins.CardFor(s)
			if card.ID != id || !strings.EqualFold(card.Repository, e.Repository) || card.Tag != e.Tag ||
				card.ManifestSHA256 != e.ManifestSHA256 || len(targets) != len(card.Targets) {
				return card, errors.New("release differs from entry")
			}
			card.Review, card.PR = e.Review, e.PR
		}
		if target != s.Target || !card.Matches(s) || revoked[s.Artifact.SHA256] {
			return card, fmt.Errorf("%s: inconsistent or revoked artifact", target)
		}
		if err := gh.Download(ctx, s, io.Discard); err != nil {
			return card, fmt.Errorf("%s: %w", target, err)
		}
	}
	return card, nil
}

func build(dir string, gh releases, now time.Time) ([]byte, error) {
	idx := plugins.CatalogIndex{
		Schema: 1, Sequence: uint64(now.UnixMilli()), Expires: now.UTC().Add(14 * 24 * time.Hour),
		Entries: []plugins.Card{}, Revocations: []plugins.Revocation{},
	}
	revoked := make(map[string]bool)
	for _, kind := range []string{"revocations", "entries"} {
		base := filepath.Join(dir, kind)
		files, err := os.ReadDir(base)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if f.Name() == "README.md" {
				continue
			}
			name, ok := strings.CutSuffix(f.Name(), ".json")
			if !ok || !f.Type().IsRegular() {
				return nil, fmt.Errorf("unexpected catalog file %s", f.Name())
			}
			path := filepath.Join(base, f.Name())
			data, _, err := localfile.Read(path, localfile.NoFollow, 64<<10)
			if err != nil {
				return nil, err
			}
			if kind == "revocations" {
				var r plugins.Revocation
				if json.Unmarshal(data, &r, json.RejectUnknownMembers(true)) != nil || name != r.SHA256 {
					return nil, fmt.Errorf("invalid revocation %s", path)
				}
				idx.Revocations = append(idx.Revocations, r)
				revoked[r.SHA256] = true
				continue
			}
			var e entry
			if err := json.Unmarshal(data, &e, json.RejectUnknownMembers(true)); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			card, err := e.resolve(gh, name, revoked)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			idx.Entries = append(idx.Entries, card)
		}
	}
	if err := idx.Validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(idx)
	if len(data) > plugins.MaxCatalogBytes {
		return nil, errors.New("catalog exceeds 1 MiB")
	}
	return data, err
}

func main() {
	dir := "plugins/catalog"
	if len(os.Args) == 2 {
		dir = os.Args[1]
	}
	gh := plugins.NewCatalogGitHub(os.Getenv("GH_TOKEN"))
	data, err := build(dir, gh, time.Now())
	if err == nil {
		_, err = os.Stdout.Write(data)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
