package plugins

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// GitHubChoice is a link to an exact release or directory at a commit.
// Discovery alone never authorizes a package or downloads executables.
type GitHubChoice struct {
	URL   string `json:"url"`
	Label string `json:"label"`
}

// Choices lists independent release streams or directories. A direct link
// already identifies a single package and is validated again at resolution.
func (g *GitHub) Choices(ctx context.Context, input string, tree bool) ([]GitHubChoice, error) {
	p, err := coordinates(input, tree)
	if err != nil {
		return nil, err
	}
	if p.Commit != "" || p.Tag != "" {
		return []GitHubChoice{{URL: input}}, nil
	}
	p, err = g.repository(ctx, p)
	if err != nil {
		return nil, err
	}
	base := "https://github.com/" + p.Repository
	if tree {
		return g.treeChoices(ctx, p.Repository)
	}
	tags, err := g.releaseTags(ctx, p.Repository)
	if err != nil {
		return nil, err
	}
	out := make([]GitHubChoice, 0, len(tags))
	for id, tag := range tags {
		if id == "" && len(tags) == 1 {
			// Preserve GitHub's latest-release selection for legacy repos.
			return []GitHubChoice{{URL: base}}, nil
		}
		out = append(out, GitHubChoice{URL: base + "/releases/tag/" + tag, Label: tag})
	}
	slices.SortFunc(out, func(a, b GitHubChoice) int { return strings.Compare(a.Label, b.Label) })
	return out, nil
}

// A repo-wide "latest" can be a release of any sibling. Compare versions
// within each stream, including across pages, without downloading manifests.
func (g *GitHub) releaseTags(ctx context.Context, repo string) (map[string]string, error) {
	tags := map[string]string{}
	const perPage = 30
	for page := 1; page <= 10; page++ {
		var releases []struct {
			Tag        string         `json:"tag_name"`
			Draft      bool           `json:"draft"`
			Prerelease bool           `json:"prerelease"`
			Assets     []releaseAsset `json:"assets"`
		}
		path := fmt.Sprintf("%s/releases?per_page=%d&page=%d", repo, perPage, page)
		if err := g.json(ctx, path, &releases); err != nil {
			return nil, err
		}
		for _, r := range releases {
			id, version, ok := splitTag(r.Tag)
			if !ok || r.Draft || r.Prerelease || !slices.ContainsFunc(r.Assets, func(a releaseAsset) bool { return a.Name == "plugin.json" }) {
				continue
			}
			_, old, found := splitTag(tags[id])
			if !found || newer(version, old) {
				tags[id] = r.Tag
			}
		}
		if len(releases) < perPage {
			if len(tags) == 0 {
				return nil, errors.New("Нет стабильных выпусков с plugin.json. Для установки из папки выберите текущий коммит основной ветки.")
			}
			return tags, nil
		}
	}
	return nil, errors.New("Слишком много выпусков для автоматического поиска. Укажите ссылку на релиз.")
}

func (g *GitHub) treeChoices(ctx context.Context, repo string) ([]GitHubChoice, error) {
	sha, err := g.commit(ctx, repo, "HEAD")
	if err != nil {
		return nil, err
	}
	var tree gitTree
	if err := g.json(ctx, repo+"/git/trees/"+sha+"?recursive=1", &tree); err != nil {
		return nil, err
	}
	if tree.Truncated {
		return nil, errors.New("Дерево GitHub неполное. Укажите ссылку на папку в конкретном коммите.")
	}
	base := "https://github.com/" + repo + "/tree/" + sha
	var out []GitHubChoice
	for _, entry := range tree.Tree {
		if entry.Type != "blob" || (entry.Mode != "100644" && entry.Mode != "100755") || entry.Size < 1 || entry.Size > maxManifestBytes {
			continue
		}
		dir, ok := strings.CutSuffix(entry.Path, "/plugin.json")
		switch {
		case entry.Path == "plugin.json":
			out = append(out, GitHubChoice{URL: base, Label: "Корень репозитория"})
		case ok && dir != "" && validPluginDir(dir):
			out = append(out, GitHubChoice{URL: base + "/" + dir, Label: dir})
		}
		if len(out) > 128 {
			return nil, errors.New("Слишком много расширений. Укажите ссылку на папку в конкретном коммите.")
		}
	}
	if len(out) == 0 {
		return nil, errors.New("В дереве репозитория не найден plugin.json.")
	}
	return out, nil
}

// Update keeps the directory or release namespace from the installed pin.
// Only the eight releases actually moved by the maintainer may cross the
// repository boundary. A fork, tree install or later tag is never remapped.
func (p Pin) MigratedRelease() bool {
	if p.Repository != "skrashevich/quasar-bridge" || p.RepositoryID != 1433549623 || p.OwnerID != pluginsOwnerID || p.Commit != "" || p.Path != "" {
		return false
	}
	switch p.Tag {
	case "yt-music-v1.0.0":
		return p.ReleaseID == 500377572
	case "stopwatch-v1.0.0":
		return p.ReleaseID == 500377869
	case "station-status-v1.0.0":
		return p.ReleaseID == 500378128
	case "shopping-list-v1.0.0":
		return p.ReleaseID == 500377756
	case "counter-v1.0.0":
		return p.ReleaseID == 500378078
	case "count-question-v1.0.0":
		return p.ReleaseID == 500377919
	case "bridge-hello-v1.0.0":
		return p.ReleaseID == 500378020
	case "airplay-v1.1.0":
		return p.ReleaseID == 500377429
	}
	return false
}

func (p Pin) updateOrigin() Pin {
	if p.MigratedRelease() {
		p.Repository, p.RepositoryID = pluginsRepository, pluginsRepositoryID
	}
	return p
}

func (g *GitHub) Update(ctx context.Context, installed Source) (Source, error) {
	p := installed.Pin.updateOrigin()
	if _, err := g.repository(ctx, p); err != nil {
		return Source{}, err
	}
	var next Source
	var err error
	if p.Commit != "" {
		p.Commit = ""
		next, err = g.resolveTree(ctx, p)
	} else {
		id, _, ok := splitTag(p.Tag)
		if !ok || id != "" && id != installed.Manifest.ID {
			return Source{}, errors.New("invalid installed release tag")
		}
		var tags map[string]string
		tags, err = g.releaseTags(ctx, p.Repository)
		if err != nil {
			return Source{}, err
		}
		tag, ok := tags[id]
		if !ok {
			return Source{}, errors.New("Для установленного расширения нет стабильного выпуска.")
		}
		if id == "" && len(tags) == 1 {
			tag = ""
		}
		next, err = g.ResolveRelease(ctx, p.Repository, tag, "")
	}
	if err != nil {
		return Source{}, err
	}
	if next.Manifest.ID != installed.Manifest.ID || !sameSource(p, next.Pin) {
		return Source{}, errors.New("Изменился источник или ID расширения.")
	}
	return next, nil
}

func sameSource(old, next Pin) bool {
	if old.MigratedRelease() && officialSource(next.Repository, next.RepositoryID, next.OwnerID) {
		old = old.updateOrigin()
	}
	if old.OwnerID != next.OwnerID || old.RepositoryID != next.RepositoryID || !strings.EqualFold(old.Repository, next.Repository) || old.Path != next.Path {
		return false
	}
	if old.Tag == "" || next.Tag == "" {
		return old.Tag == next.Tag
	}
	left, _, ok1 := splitTag(old.Tag)
	right, _, ok2 := splitTag(next.Tag)
	return ok1 && ok2 && left == right
}
