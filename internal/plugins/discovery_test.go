package plugins

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestCollectionReleases(t *testing.T) {
	s := testStore(t)
	gh := s.GitHub
	ctx := t.Context()
	// Both plugins can ship the same filenames and version. Only their tags
	// and manifests identify the streams. The newest release belongs to a sibling.
	metadata := map[string]string{}
	asset := func(id int, tag, plugin, version string) {
		raw := strings.NewReplacer(`"id":"notes"`, `"id":"`+plugin+`"`, "1.2.0", version).Replace(exampleManifest())
		metadata["/releases/tags/"+tag] = fmt.Sprintf(`{"id":%d,"tag_name":%q,"assets":[
            {"id":%d,"state":"uploaded","name":"plugin.json","size":%d},
            {"id":%d,"state":"uploaded","name":"notes.sh","size":%d}]}`, id, tag, id+1, len(raw), id+2, len(exampleScript))
		metadata[fmt.Sprintf("/releases/assets/%d", id+1)] = raw
		metadata[fmt.Sprintf("/releases/assets/%d", id+2)] = exampleScript
	}
	asset(10, "notes-v1.2.0", "notes", "1.2.0")
	asset(20, "my-tasks-v1.2.0", "my-tasks", "1.2.0")
	asset(30, "notes-v1.10.0", "notes", "1.10.0")
	asset(40, "other-v1.2.0", "notes", "1.2.0")
	row := func(tag string) string { return fmt.Sprintf(`{"tag_name":%q,"assets":[{"name":"plugin.json"}]}`, tag) }
	first := "[" + row("my-tasks-v1.2.0") + "," + row("notes-v1.2.0") + "," +
		`{"tag_name":"notes-v9.0.0","draft":true,"assets":[{"name":"plugin.json"}]},` +
		`{"tag_name":"notes-v8.0.0","prerelease":true,"assets":[{"name":"plugin.json"}]},` +
		strings.Repeat(`{"tag_name":"v1.0.0"},`, 25) + row("notes-v1.2.0") + "]"
	metadata[""] = testRepoInfo
	metadata["/releases?per_page=30&page=1"] = first
	metadata["/releases?per_page=30&page=2"] = "[]"
	gh.client.Transport = pluginTransport(func(r *http.Request) *http.Response {
		path := strings.TrimPrefix(r.URL.RequestURI(), testRepoPath)
		body, ok := metadata[path]
		if !ok {
			t.Fatalf("unexpected request %s", r.URL)
		}
		return ghResult(200, body)
	})
	choices, err := gh.Choices(ctx, "acme/notes", false)
	if err != nil || len(choices) != 2 || choices[0].Label != "my-tasks-v1.2.0" || choices[1].Label != "notes-v1.2.0" {
		t.Fatal(choices, err)
	}
	apply := func(op, id string, p Package) {
		t.Helper()
		edit := Edit{Operation: op, ID: id, Generation: s.State().Generation, Bindings: []Binding{{Action: "add", Prefixes: []string{"тест " + id}}}}
		plan, err := s.Plan(bridge.DefaultRoutingConfig(), edit, p)
		if err != nil {
			t.Fatal(err)
		}
		var stage string
		if plan.Downloads() {
			stage, err = s.Stage(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err = s.Commit(plan, stage); err != nil {
			t.Fatal(err)
		}
		if err = s.Cleanup(plan); err != nil {
			t.Fatal(err)
		}
	}
	var cards []Card
	for _, choice := range choices {
		src, err := gh.Resolve(ctx, choice.URL, false)
		if err != nil {
			t.Fatal(err)
		}
		cards = append(cards, CardFor(src))
		apply("install", src.Manifest.ID, Package{Source: src})
	}
	sibling := s.State().Installed[0]
	file := filepath.Join(s.root, "data", sibling.Instance, "test")
	if err := os.WriteFile(file, []byte("sibling"), 0600); err != nil {
		t.Fatal(err)
	}
	current := s.State().Installed[1].Package.Source
	metadata["/releases?per_page=30&page=2"] = "[" + row("notes-v1.10.0") + "]"
	next, err := gh.Update(ctx, current)
	if err != nil || next.Pin.Tag != "notes-v1.10.0" {
		t.Fatal(next.Pin, err)
	}
	apply("update", "notes", Package{Source: next})
	if s.State().Installed[1].Package.Manifest.Version != "1.10.0" {
		t.Fatal("wrong version")
	}
	apply("rollback", "notes", Package{})
	if s.State().Installed[1].Package.Pin.Tag != "notes-v1.2.0" {
		t.Fatal("wrong rollback")
	}
	apply("purge", "notes", Package{})
	if len(s.State().Installed) != 1 || !reflect.DeepEqual(s.State().Installed[0], sibling) {
		t.Fatal("sibling changed")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "sibling" {
		t.Fatal("lost sibling data")
	}
	if _, err := gh.Resolve(ctx, "https://github.com/acme/notes/releases/tag/other-v1.2.0", false); err == nil {
		t.Fatal("tag substituted another ID")
	}
	if _, err := gh.ResolveTargets(ctx, "acme/notes", "notes-v1.10.0"); err != nil {
		t.Fatal(err)
	}

	idx := CatalogIndex{Schema: 1, Sequence: 1, Expires: time.Now().UTC().Add(time.Hour), Entries: cards, Revocations: []Revocation{}}
	raw, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := openCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	catalog := &Catalog{github: gh, index: verified}
	for _, card := range cards {
		src, err := catalog.Resolve(ctx, card.ID)
		if err != nil || src.Pin.Tag != card.Tag {
			t.Fatal(card.ID, err)
		}
	}
	for _, mutate := range []func(*Card){
		func(c *Card) { c.OwnerID++ },
		func(c *Card) { c.ReleaseID = cards[0].ReleaseID },
		func(c *Card) { c.Tag = cards[0].Tag },
		func(c *Card) { c.Repository = "another/repo" },
		func(c *Card) { c.ID = cards[0].ID },
	} {
		invalid := idx
		invalid.Entries = []Card{cards[0], cards[1]}
		mutate(&invalid.Entries[1])
		if invalid.Validate() == nil {
			t.Fatal("accepted inconsistent collection", invalid)
		}
	}
}

func TestCollectionDirectories(t *testing.T) {
	ctx := t.Context()
	gh := NewGitHub()
	old := strings.Repeat("a", 40)
	head := old
	child := strings.Repeat("b", 40)
	leaf := strings.Repeat("c", 40)
	mode := "040000"
	manifest := exampleManifest()
	gh.client.Transport = pluginTransport(func(r *http.Request) *http.Response {
		path := strings.TrimPrefix(r.URL.RequestURI(), testRepoPath)
		switch path {
		case "":
			return ghResult(200, testRepoInfo)
		case "/commits/HEAD":
			return ghResult(200, head)
		case "/commits/" + old:
			return ghResult(200, old)
		case "/git/trees/" + old + "?recursive=1":
			return ghResult(200, `{"tree":[
                {"path":"plugin.json","mode":"100644","type":"blob","size":10},
                {"path":"plugins/notes/plugin.json","mode":"100644","type":"blob","size":10},
                {"path":"link/plugin.json","mode":"120000","type":"blob","size":10},
                {"path":"plugins/../plugin.json","mode":"100644","type":"blob","size":10}
            ]}`)
		case "/git/trees/" + head, "/git/trees/" + old:
			return ghResult(200, fmt.Sprintf(`{"tree":[{"path":"plugins","type":"tree","mode":%q,"sha":%q}]}`, mode, child))
		case "/git/trees/" + child:
			return ghResult(200, fmt.Sprintf(`{"tree":[{"path":"notes","type":"tree","mode":"040000","sha":%q}]}`, leaf))
		case "/git/trees/" + leaf:
			return ghResult(200, fmt.Sprintf(`{"tree":[{"path":"plugin.json","mode":"100644","type":"blob","size":%d},{"path":"notes.sh","mode":"100755","type":"blob","size":%d}]}`, len(manifest), len(exampleScript)))
		case "/contents/plugins/notes/plugin.json?ref=" + head, "/contents/plugins/notes/plugin.json?ref=" + old:
			return ghResult(200, manifest)
		case "/contents/plugins/notes/notes.sh?ref=" + old:
			return ghResult(200, exampleScript)
		default:
			t.Fatalf("unexpected path %s", path)
			return nil
		}
	})
	choices, err := gh.Choices(ctx, "acme/notes", true)
	if err != nil || len(choices) != 2 || choices[1].Label != "plugins/notes" {
		t.Fatal(choices, err)
	}
	head = strings.Repeat("d", 40)
	src, err := gh.Resolve(ctx, choices[1].URL, false)
	if err != nil || src.Pin.Path != "plugins/notes" || src.Pin.Commit != old {
		t.Fatal(src.Pin, err)
	}
	if err := gh.Download(ctx, src, io.Discard); err != nil {
		t.Fatal(err)
	}
	manifest = strings.Replace(manifest, "1.2.0", "1.3.0", 1)
	next, err := gh.Update(ctx, src)
	if err != nil || next.Pin.Path != src.Pin.Path || next.Pin.Commit != head || next.Manifest.Version != "1.3.0" {
		t.Fatal(next.Pin, err)
	}
	next.Pin.Path = "plugins/other"
	if sameSource(src.Pin, next.Pin) {
		t.Fatal("update can switch folders")
	}
	manifest = strings.Replace(manifest, `"id":"notes"`, `"id":"different"`, 1)
	if _, err := gh.Update(ctx, src); err == nil {
		t.Fatal("update accepted another ID")
	}
	mode = "120000"
	if _, err := gh.Resolve(ctx, choices[1].URL, false); err == nil {
		t.Fatal("followed symlink directory")
	}
	for _, dir := range []string{"..", "a/../b", "a//b", "a%2fb", "./plugins", "a?ref=other", "a#b", "/root", "a\\b"} {
		if _, err := coordinates("https://github.com/acme/notes/tree/"+old+"/"+dir, false); err == nil {
			t.Fatal("accepted directory", dir)
		}
	}
}

func TestCollectionLegacyCompatibility(t *testing.T) {
	g := NewGitHub()
	releases := `[{"tag_name":"v1.2.0","assets":[{"name":"plugin.json"}]}]`
	g.client.Transport = pluginTransport(func(r *http.Request) *http.Response {
		switch r.URL.RequestURI() {
		case testRepoPath:
			return ghResult(200, testRepoInfo)
		case testRepoPath + "/releases?per_page=30&page=1":
			return ghResult(200, releases)
		default:
			t.Fatal(r.URL)
			return nil
		}
	})
	choices, err := g.Choices(t.Context(), "acme/notes", false)
	if err != nil || len(choices) != 1 || choices[0].URL != "https://github.com/acme/notes" {
		t.Fatal(choices, err)
	}
	releases = `[{"tag_name":"v1.2.0","assets":[{"name":"plugin.json"}]},{"tag_name":"yt-music-v2.1.0","assets":[{"name":"plugin.json"}]}]`
	choices, err = g.Choices(t.Context(), "acme/notes", false)
	if err != nil || len(choices) != 2 || choices[0].Label != "v1.2.0" || choices[1].Label != "yt-music-v2.1.0" {
		t.Fatal(choices, err)
	}
	if !sameSource(Pin{Tag: "v1.2.0"}, Pin{Tag: "v1.3.0"}) || sameSource(Pin{Tag: "v1.2.0"}, Pin{Tag: "notes-v1.3.0"}) ||
		sameSource(Pin{Tag: "notes-v1.0.0"}, Pin{Tag: "yt-music-v2.1.0"}) {
		t.Fatal("unexpected change of release stream")
	}
	for _, tag := range []string{"notes-v01.2.0", "-v1.2.0", "Notes-v1.2.0", "notes-v1.2.0/other", "notes-v1.2.0-beta", "notes-v1.2.0?ref=bad"} {
		if githubTag(tag) {
			t.Error("accepted malformed tag", tag)
		}
	}
}

func TestMovedReleasesMatchOnlySpecifiedTagsAndOwner(t *testing.T) {
	old := Pin{Repository: "skrashevich/quasar-bridge", RepositoryID: 1433549623, OwnerID: pluginsOwnerID, Tag: "yt-music-v1.0.0", ReleaseID: 500377572}
	next := Pin{Repository: pluginsRepository, RepositoryID: pluginsRepositoryID, OwnerID: pluginsOwnerID, Tag: "yt-music-v1.1.0"}
	if !sameSource(old, next) || sameSource(next, old) {
		t.Fatal("wrong direction")
	}
	for _, change := range []func(*Pin){
		func(p *Pin) { p.Tag = "yt-music-v1.0.1" },
		func(p *Pin) { p.Path = "plugins/fork" },
		func(p *Pin) { p.OwnerID++ },
		func(p *Pin) { p.ReleaseID++ },
		func(p *Pin) { p.RepositoryID++ },
	} {
		p := old
		change(&p)
		if sameSource(p, next) || p.updateOrigin() != p {
			t.Fatal("accepted unrelated package", p)
		}
	}
	next.Tag = "counter-v1.1.0"
	if sameSource(old, next) {
		t.Fatal("crossed streams")
	}
}
