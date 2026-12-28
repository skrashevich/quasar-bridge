package plugins

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

type Source struct {
	Manifest Manifest `json:"manifest"`
	Pin      Pin      `json:"pin"`
	Target   string   `json:"target"`
	Artifact Artifact `json:"artifact"`
	Raw      []byte   `json:"-"`
}

type Pin struct {
	Repository      string `json:"repository"`
	RepositoryID    int64  `json:"repository_id"`
	OwnerID         int64  `json:"owner_id"`
	ReleaseID       int64  `json:"release_id,omitzero"`
	AssetID         int64  `json:"asset_id,omitzero"`
	ManifestAssetID int64  `json:"manifest_asset_id,omitzero"`
	Commit          string `json:"commit,omitempty"`
	Path            string `json:"path,omitempty"` // directory at Commit, empty for the repository root
	Tag             string `json:"tag,omitempty"`
	ManifestSHA256  string `json:"manifest_sha256"`
}

var (
	githubRepoRE   = regexp.MustCompile("^[a-zA-Z0-9]([a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?/[a-zA-Z0-9_.-]{1,100}$")
	githubCommitRE = regexp.MustCompile("^[0-9a-f]{40}$")
)

func ValidRepository(repo string) bool {
	return githubRepoRE.MatchString(repo) && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

// A legacy release has no ID in its tag. A monorepo release has exactly
// one plugin, with a tag such as shopping-list-v1.2.0.
var releaseTagRE = regexp.MustCompile(`^(?:([a-z][a-z0-9-]{0,37})-)?v([0-9.]{1,32})$`)

func splitTag(tag string) (id, version string, ok bool) {
	parts := releaseTagRE.FindStringSubmatch(tag)
	if parts == nil || !versionRE.MatchString(parts[2]) {
		return "", "", false
	}
	return parts[1], parts[2], true
}

func githubTag(tag string) bool {
	_, _, ok := splitTag(tag)
	return ok
}

func matchesTag(tag, id, version string) bool {
	name, v, ok := splitTag(tag)
	return ok && (name == "" || name == id) && v == version
}

func validPluginDir(dir string) bool {
	if dir == "" {
		return true
	}
	if len(dir) > 192 || strings.Count(dir, "/") >= 8 {
		return false
	}
	for part := range strings.SplitSeq(dir, "/") {
		if !artifactFileRE.MatchString(part) {
			return false
		}
	}
	return true
}

func coordinates(input string, tree bool) (Pin, error) {
	invalid := errors.New("expected owner/repo or a GitHub HTTPS repository, release tag or full commit URL")
	p := Pin{Repository: input}
	if len(input) > 512 {
		return Pin{}, invalid
	}
	if path, ok := strings.CutPrefix(input, "https://github.com/"); ok {
		parts := strings.Split(strings.TrimSuffix(path, "/"), "/")
		if len(parts) < 2 {
			return Pin{}, invalid
		}
		p.Repository = strings.Join(parts[:2], "/")
		switch {
		case len(parts) == 2:
		case len(parts) >= 4 && parts[2] == "tree" && githubCommitRE.MatchString(strings.ToLower(parts[3])):
			p.Commit = strings.ToLower(parts[3])
			p.Path = strings.Join(parts[4:], "/")
			if !validPluginDir(p.Path) || len(parts) > 4 && p.Path == "" {
				return Pin{}, invalid
			}
		case len(parts) == 5 && !tree && parts[2] == "releases" && parts[3] == "tag" && githubTag(parts[4]):
			p.Tag = parts[4]
		default:
			return Pin{}, invalid
		}
	}
	if !ValidRepository(p.Repository) {
		return Pin{}, invalid
	}
	return p, nil
}

func (g *GitHub) repository(ctx context.Context, p Pin) (Pin, error) {
	var info struct {
		ID      int64  `json:"id"`
		Name    string `json:"full_name"`
		Private bool   `json:"private"`
		Owner   struct {
			ID int64 `json:"id"`
		} `json:"owner"`
	}
	if !ValidRepository(p.Repository) {
		return Pin{}, errors.New("invalid GitHub repository")
	}
	if err := g.json(ctx, p.Repository, &info); err != nil {
		return Pin{}, err
	}
	if info.Private || info.ID <= 0 || info.Owner.ID <= 0 || !ValidRepository(info.Name) || !strings.EqualFold(info.Name, p.Repository) ||
		p.RepositoryID != 0 && p.RepositoryID != info.ID || p.OwnerID != 0 && p.OwnerID != info.Owner.ID {
		return Pin{}, errors.New("private, renamed or transferred GitHub repository")
	}
	p.Repository, p.RepositoryID, p.OwnerID = info.Name, info.ID, info.Owner.ID
	return p, nil
}

func (g *GitHub) Resolve(ctx context.Context, repo string, tree bool) (Source, error) {
	p, err := coordinates(repo, tree)
	if err != nil {
		return Source{}, err
	}
	if !tree && p.Commit == "" {
		return g.ResolveRelease(ctx, p.Repository, p.Tag, "")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	p, err = g.repository(ctx, p)
	if err != nil {
		return Source{}, err
	}
	return g.resolveTree(ctx, p)
}

func (g *GitHub) ResolveRelease(ctx context.Context, repository, tag, manifestSHA256 string) (Source, error) {
	if manifestSHA256 != "" && !ValidSHA256(manifestSHA256) {
		return Source{}, errors.New("invalid manifest digest")
	}
	targets, err := g.resolveRelease(ctx, repository, tag, manifestSHA256)
	if err != nil {
		return Source{}, err
	}
	for _, s := range targets {
		target, _, err := s.Manifest.SelectArtifact()
		return targets[target], err
	}
	return Source{}, errors.New("release contains no plugin artifacts")
}

// ResolveTargets also supports offline review tools running on another architecture.
func (g *GitHub) ResolveTargets(ctx context.Context, repository, tag string) (map[string]Source, error) {
	return g.resolveRelease(ctx, repository, tag, "")
}

type releaseAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
	State  string `json:"state"`
}

func assetPath(repository string, id int64) string {
	return fmt.Sprintf("%s/releases/assets/%d", repository, id)
}
func (a releaseAsset) matches(size int64, digest string) bool {
	return a.ID > 0 && a.State == "uploaded" && a.Size == size && (a.Digest == "" || a.Digest == "sha256:"+digest)
}
func (g *GitHub) resolveRelease(ctx context.Context, repository, tag, expected string) (map[string]Source, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	path := "/releases/latest"
	if tag != "" {
		if !githubTag(tag) {
			return nil, errors.New("expected release tag vX.Y.Z or <id>-vX.Y.Z")
		}
		path = "/releases/tags/" + tag
	}
	p, err := g.repository(ctx, Pin{Repository: repository})
	if err != nil {
		return nil, err
	}
	var release struct {
		ID         int64          `json:"id"`
		Tag        string         `json:"tag_name"`
		Draft      bool           `json:"draft"`
		Prerelease bool           `json:"prerelease"`
		Assets     []releaseAsset `json:"assets"`
	}
	if err := g.json(ctx, p.Repository+path, &release); err != nil {
		return nil, err
	}
	if release.ID <= 0 || release.Draft || release.Prerelease || !githubTag(release.Tag) || tag != "" && release.Tag != tag {
		return nil, errors.New("expected a stable GitHub release with matching tag")
	}
	assets := make(map[string]releaseAsset, len(release.Assets))
	for _, a := range release.Assets {
		if _, exists := assets[a.Name]; exists {
			return nil, errors.New("duplicate GitHub release asset")
		}
		assets[a.Name] = a
	}
	f := assets["plugin.json"]
	if f.ID <= 0 || f.Size < 1 || f.Size > maxManifestBytes {
		return nil, errors.New("release must include plugin.json up to 64 KiB")
	}
	raw, err := g.read(ctx, assetPath(p.Repository, f.ID), githubAsset, f.Size)
	if err != nil {
		return nil, err
	}
	p.ManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
	if !f.matches(int64(len(raw)), p.ManifestSHA256) || expected != "" && p.ManifestSHA256 != expected {
		return nil, errors.New("release manifest size or SHA-256 mismatch")
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return nil, err
	}
	if !matchesTag(release.Tag, m.ID, m.Version) {
		return nil, errors.New("release tag does not match plugin ID and version")
	}
	p.Tag, p.ReleaseID, p.ManifestAssetID = release.Tag, release.ID, f.ID
	out := make(map[string]Source, len(m.Artifacts))
	for target, a := range m.Artifacts {
		file := assets[a.File]
		if !file.matches(a.Size, a.SHA256) {
			return nil, fmt.Errorf("missing or inconsistent release file %s", a.File)
		}
		p.AssetID = file.ID
		out[target] = Source{Manifest: m, Pin: p, Target: target, Artifact: a, Raw: raw}
	}
	return out, nil
}

func contentsPath(p Pin, name string) string {
	if p.Path != "" {
		name = p.Path + "/" + name
	}
	return p.Repository + "/contents/" + name + "?ref=" + p.Commit
}

type gitTree struct {
	Truncated bool `json:"truncated"`
	Tree      []struct {
		Path string `json:"path"`
		Type string `json:"type"`
		Mode string `json:"mode"`
		SHA  string `json:"sha"`
		Size int64  `json:"size"`
	} `json:"tree"`
}

func (g *GitHub) commit(ctx context.Context, repository, ref string) (string, error) {
	raw, err := g.read(ctx, repository+"/commits/"+ref, githubCommit, 64)
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(raw))
	if !githubCommitRE.MatchString(commit) || ref != "HEAD" && commit != ref {
		return "", errors.New("invalid GitHub commit")
	}
	return commit, nil
}

func (g *GitHub) resolveTree(ctx context.Context, p Pin) (Source, error) {
	if !validPluginDir(p.Path) {
		return Source{}, errors.New("invalid plugin directory")
	}
	ref := p.Commit
	if ref == "" {
		ref = "HEAD"
	}
	commit, err := g.commit(ctx, p.Repository, ref)
	if err != nil {
		return Source{}, err
	}
	p.Commit = commit
	// Contents follows symlinks. Walk only real directories at this commit,
	// then check the modes of the manifest and the selected program.
	var root gitTree
	sha := commit
	rest := p.Path
	for {
		root = gitTree{}
		if err := g.json(ctx, p.Repository+"/git/trees/"+sha, &root); err != nil {
			return Source{}, err
		}
		if root.Truncated {
			return Source{}, errors.New("truncated GitHub tree")
		}
		if rest == "" {
			break
		}
		part, next, _ := strings.Cut(rest, "/")
		sha = ""
		for _, entry := range root.Tree {
			if entry.Path == part && entry.Type == "tree" && entry.Mode == "040000" {
				sha = entry.SHA
				break
			}
		}
		if !githubCommitRE.MatchString(sha) {
			return Source{}, errors.New("expected regular plugin directory")
		}
		rest = next
	}
	files := map[string]int64{}
	for _, entry := range root.Tree {
		if entry.Type == "blob" && (entry.Mode == "100644" || entry.Mode == "100755") {
			files[entry.Path] = entry.Size
		}
	}
	size := files["plugin.json"]
	if size < 1 || size > maxManifestBytes {
		return Source{}, errors.New("expected regular plugin.json in selected directory")
	}
	raw, err := g.read(ctx, contentsPath(p, "plugin.json"), githubRaw, size)
	if err != nil {
		return Source{}, err
	}
	if int64(len(raw)) != size {
		return Source{}, errors.New("manifest size mismatch")
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return Source{}, err
	}
	target, a, err := m.SelectArtifact()
	if err != nil {
		return Source{}, err
	}
	if files[a.File] != a.Size {
		return Source{}, errors.New("expected regular plugin file with declared size in selected directory")
	}
	p.ManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
	return Source{Manifest: m, Pin: p, Target: target, Artifact: a, Raw: raw}, nil
}

// Download writes to staging only. The caller must discard the file on error.
func (g *GitHub) Download(ctx context.Context, s Source, w io.Writer) error {
return g.download(ctx,s,w,"")
}

func (g *GitHub) download(ctx context.Context, s Source, w io.Writer, dest string) error {
	p, a := s.Pin, s.Artifact
	if p.RepositoryID <= 0 || p.OwnerID <= 0 || !ValidRepository(p.Repository) || !validPluginDir(p.Path) || !artifactFileRE.MatchString(a.File) ||
		s.Manifest.Artifacts[s.Target] != a || a.Size < 1 || a.Size > a.maxSize() {
		return errors.New("invalid pinned plugin artifact")
	}
	var path, accept string
	switch {
	case p.AssetID > 0 && p.ReleaseID > 0 && p.Commit == "" && p.Path == "" && matchesTag(p.Tag, s.Manifest.ID, s.Manifest.Version):
		path, accept = assetPath(p.Repository, p.AssetID), githubAsset
	case p.AssetID == 0 && p.ReleaseID == 0 && p.Tag == "" && githubCommitRE.MatchString(p.Commit):
		path, accept = contentsPath(p, a.File), githubRaw
	default:
		return errors.New("invalid GitHub source pin")
	}
	if _, err := g.repository(ctx, p); err != nil {
		return err
	}
	res, err := g.get(ctx, path, accept, "")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.ContentLength >= 0 && res.ContentLength != a.Size {
		return errors.New("unexpected plugin file size")
	}
	return a.unpackTo(s.Target, res.Body, w, dest)
}
