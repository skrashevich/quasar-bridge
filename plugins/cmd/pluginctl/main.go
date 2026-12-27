// Command pluginctl checks plugin files and prepares a catalog for static hosting.
// It never executes a plugin or publishes anything.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	switch {
	case len(args) == 2 && args[0] == "check":
		return check(args[1])
	case len(args) == 3 && args[0] == "entry":
		card, err := release(args[1], args[2], nil)
		if err != nil {
			return err
		}
		data, err := json.Marshal(card, jsontext.WithIndent("  "))
		if err != nil {
			return err
		}
		_, err = fmt.Println(string(data))
		return err
	case len(args) == 2 && args[0] == "verify":
		idx, err := index(args[1])
		if err != nil {
			return err
		}
		for _, card := range idx.Entries {
			if _, err := release(card.Repository, card.Tag, &card); err != nil {
				return fmt.Errorf("%s: %w", card.ID, err)
			}
		}
		return nil
	case len(args) == 2 && args[0] == "keygen":
		return generateKey(args[1])
	case len(args) == 5 && args[0] == "sign":
		idx, err := index(args[1])
		if err != nil {
			return err
		}
		idx.Sequence, err = strconv.ParseUint(args[2], 10, 64)
		if err != nil {
			return err
		}
		idx.Expires, err = time.Parse(time.RFC3339, args[3])
		if err != nil {
			return err
		}
		seed, info, err := localfile.Read(args[4], localfile.NoFollow, ed25519.SeedSize)
		if err != nil || len(seed) != ed25519.SeedSize || info.Mode().Perm()&0077 != 0 {
			return errors.New("expected a private 32-byte Ed25519 seed file (0600)")
		}
		data, err := idx.Sign(ed25519.NewKeyFromSeed(seed))
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	default:
		return errors.New("usage: pluginctl check DIR | entry OWNER/REPO vX.Y.Z | verify CATALOG_DIR | keygen KEY_FILE | sign CATALOG_DIR SEQUENCE RFC3339_EXPIRY KEY_FILE")
	}
}

func generateKey(path string) error {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(key.Seed())
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	_, err = fmt.Println(base64.StdEncoding.EncodeToString(pub))
	return err
}

func check(dir string) error {
	raw, _, err := localfile.Read(filepath.Join(dir, "plugin.json"), localfile.NoFollow, 64<<10)
	if err != nil {
		return err
	}
	m, err := plugins.ParseManifest(raw)
	if err != nil {
		return err
	}
	for target, a := range m.Artifacts {
		f, _, err := localfile.Open(filepath.Join(dir, a.File), localfile.NoFollow)
		if err != nil {
			return err
		}
		err = a.Verify(target, f)
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", target, err)
		}
	}
	return nil
}

func release(repository, tag string, expected *plugins.Card) (plugins.Card, error) {
	var card plugins.Card
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	gh := plugins.NewGitHub()
	targets, err := gh.ResolveTargets(ctx, repository, tag)
	if err != nil {
		return card, err
	}
	if len(targets) == 0 {
		return card, errors.New("no release artifacts")
	}
	for target, s := range targets {
		if expected == nil {
			card = plugins.CardFor(s)
			expected = &card
		}
		if !expected.Matches(s) || len(targets) != len(s.Manifest.Artifacts) {
			return card, errors.New("release differs from entry")
		}
		if err := gh.Download(ctx, s, io.Discard); err != nil {
			return card, fmt.Errorf("%s: %w", target, err)
		}
	}
	return *expected, nil
}

func index(dir string) (plugins.CatalogIndex, error) {
	// Placeholder values for format validation. Signing always overrides both.
	idx := plugins.CatalogIndex{Schema: 1, Sequence: 1, Expires: time.Now(), Entries: []plugins.Card{}, Revocations: []plugins.Revocation{}}
	for _, kind := range []string{"entries", "revocations"} {
		base := filepath.Join(dir, kind)
		files, err := os.ReadDir(base)
		if err != nil {
			return idx, err
		}
		for _, f := range files {
			if f.Name() == "README.md" {
				continue
			}
			if !strings.HasSuffix(f.Name(), ".json") {
				return idx, fmt.Errorf("unexpected catalog file %s", f.Name())
			}
			data, _, err := localfile.Read(filepath.Join(base, f.Name()), localfile.NoFollow, 64<<10)
			if err != nil {
				return idx, err
			}
			var name string
			if kind == "entries" {
				var card plugins.Card
				err = json.Unmarshal(data, &card, json.RejectUnknownMembers(true))
				name = card.ID
				idx.Entries = append(idx.Entries, card)
			} else {
				var r plugins.Revocation
				err = json.Unmarshal(data, &r, json.RejectUnknownMembers(true))
				name = r.SHA256
				idx.Revocations = append(idx.Revocations, r)
			}
			if err != nil || name+".json" != f.Name() {
				return idx, fmt.Errorf("invalid %s/%s", kind, f.Name())
			}
		}
	}
	return idx, idx.Validate()
}
