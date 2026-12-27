package plugins

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// A Card pins one reviewed release. ManifestSHA256 covers every artifact
// digest. Per-machine asset IDs are captured separately when resolving it.
type Card struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Summary        string   `json:"summary"`
	Version        string   `json:"version"`
	Repository     string   `json:"repository"`
	RepositoryID   int64    `json:"repository_id"`
	OwnerID        int64    `json:"owner_id"`
	ReleaseID      int64    `json:"release_id"`
	Tag            string   `json:"tag"`
	ManifestSHA256 string   `json:"manifest_sha256"`
	Targets        []string `json:"targets"`
	Review         string   `json:"review,omitempty"`
	PR             int64    `json:"pr,omitzero"`
}

func CardFor(s Source) Card {
	p, m := s.Pin, s.Manifest
	return Card{
		ID: m.ID, Name: m.Name, Summary: m.Summary, Version: m.Version,
		Repository: p.Repository, RepositoryID: p.RepositoryID, OwnerID: p.OwnerID,
		ReleaseID: p.ReleaseID, Tag: p.Tag, ManifestSHA256: p.ManifestSHA256,
		Targets: slices.Sorted(maps.Keys(m.Artifacts)),
	}
}

func (card Card) Matches(s Source) bool {
	expected := CardFor(s)
	return card.ID == expected.ID && card.Name == expected.Name && card.Summary == expected.Summary &&
		card.Version == expected.Version && card.Repository == expected.Repository && card.RepositoryID == expected.RepositoryID &&
		card.OwnerID == expected.OwnerID && card.ReleaseID == expected.ReleaseID && card.Tag == expected.Tag &&
		card.ManifestSHA256 == expected.ManifestSHA256 && slices.Equal(card.Targets, expected.Targets) &&
		s.Pin.Commit == "" && s.Pin.Path == "" && slices.Contains(card.Targets, s.Target) && s.Manifest.Artifacts[s.Target] == s.Artifact
}

type Revocation struct {
	SHA256 string `json:"sha256"`
	Reason string `json:"reason"`
}

type CatalogIndex struct {
	Schema      int          `json:"schema"`
	Sequence    uint64       `json:"sequence"`
	Expires     time.Time    `json:"expires"`
	Entries     []Card       `json:"entries"`
	Revocations []Revocation `json:"revocations"`
}

const maxCatalogBytes = 1 << 20

func (idx CatalogIndex) Validate() error {
	if idx.Schema != 1 || idx.Sequence == 0 || idx.Expires.IsZero() || idx.Entries == nil || idx.Revocations == nil {
		return errors.New("invalid catalog header or missing lists")
	}
	revoked := map[string]bool{}
	for _, r := range idx.Revocations {
		if !ValidSHA256(r.SHA256) || revoked[r.SHA256] || !label(r.Reason, 240) {
			return errors.New("invalid or duplicate revocation")
		}
		revoked[r.SHA256] = true
	}
	ids := map[string]bool{}
	repos := map[int64]Card{}
	names := map[string]int64{}
	releases := map[int64]bool{}
	type streamKey struct {
		repo int64
		id   string
	}
	streams := map[streamKey]bool{}
	for _, c := range idx.Entries {
		previous, seen := repos[c.RepositoryID]
		name := strings.ToLower(c.Repository)
		id, _, _ := splitTag(c.Tag)
		key := streamKey{c.RepositoryID, id}
		if seen && (previous.OwnerID != c.OwnerID || !strings.EqualFold(previous.Repository, c.Repository)) ||
			names[name] != 0 && names[name] != c.RepositoryID || releases[c.ReleaseID] || streams[key] {
			return fmt.Errorf("inconsistent repository or duplicate release for %q", c.ID)
		}
		if !pluginIDRE.MatchString(c.ID) || ids[c.ID] || len(c.Version) > 32 || !versionRE.MatchString(c.Version) ||
			!label(c.Name, 80) || !label(c.Summary, 240) || !ValidRepository(c.Repository) ||
			strings.HasPrefix(strings.ToLower(c.Repository), "builtin/") || c.RepositoryID <= 0 ||
			c.OwnerID <= 0 || c.ReleaseID <= 0 || !matchesTag(c.Tag, c.ID, c.Version) || !ValidSHA256(c.ManifestSHA256) || revoked[c.ManifestSHA256] ||
			len(c.Targets) == 0 || !slices.IsSorted(c.Targets) || c.PR < 0 || (c.Review != "" && !label(c.Review, 240)) {
			return fmt.Errorf("invalid or conflicting catalog card %q", c.ID)
		}
		for i, target := range c.Targets {
			switch target {
			case "linux-amd64", "linux-arm64", "linux-armv7", "linux-sh":
			default:
				return fmt.Errorf("invalid target for %s", c.ID)
			}
			if i > 0 && c.Targets[i-1] == target {
				return fmt.Errorf("duplicate target for %s", c.ID)
			}
		}
		ids[c.ID], repos[c.RepositoryID], names[name] = true, c, c.RepositoryID
		releases[c.ReleaseID], streams[key] = true, true
	}
	return nil
}

// Both fields are base64. Verify the exact bytes before decoding any metadata.
type catalogEnvelope struct {
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

func (idx CatalogIndex) Sign(key ed25519.PrivateKey) ([]byte, error) {
	if err := idx.Validate(); err != nil {
		return nil, err
	}
	if len(key) != ed25519.PrivateKeySize || !time.Now().Before(idx.Expires) {
		return nil, errors.New("invalid signing key or expired catalog")
	}
	data, err := json.Marshal(idx)
	if err != nil {
		return nil, err
	}
	signed, err := json.Marshal(catalogEnvelope{Payload: data, Signature: ed25519.Sign(key, data)})
	if len(signed) > maxCatalogBytes {
		return nil, errors.New("catalog exceeds 1 MiB")
	}
	return signed, err
}

func openCatalog(data []byte, key ed25519.PublicKey) (CatalogIndex, error) {
	var envelope catalogEnvelope
	var index CatalogIndex
	strict := json.RejectUnknownMembers(true)
	if len(data) > maxCatalogBytes || len(key) != ed25519.PublicKeySize || json.Unmarshal(data, &envelope, strict) != nil ||
		!ed25519.Verify(key, envelope.Payload, envelope.Signature) {
		return index, errors.New("invalid catalog signature or envelope")
	}
	if err := json.Unmarshal(envelope.Payload, &index, strict); err != nil {
		return index, err
	}
	return index, index.Validate()
}
