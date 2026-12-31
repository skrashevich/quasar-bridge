package plugins

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

const (
	testRepoPath = "/repos/acme/notes"
	testRepoInfo = `{"id":7,"full_name":"acme/notes","private":false,"owner":{"id":8}}`
)

type pluginTransport func(*http.Request) *http.Response

func (rt pluginTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r), nil }
func ghResult(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), ContentLength: -1, Body: io.NopCloser(strings.NewReader(body))}
}

func TestGitHubRejectsUnsupportedCoordinates(t *testing.T) {
	for _, url := range []string{
		"owner/..", "org/./", "owner/repo?", "https://github.com:443/acme/repo", "https://user@github.com/acme/repo",
		"http://github.com/acme/repo", "https://github.com/acme/repo/../", "https://github.com/acme/repo/%2e",
		"https://github.com/acme/notes/tree/main", "https://github.com/acme/notes/releases/tag/v1.0.0#",
		"https://github.com/acme/notes/releases/tag/v1.0.0-beta", "https://github.com.evil/acme/notes",
	} {
		if _, err := coordinates(url, false); err == nil {
			t.Errorf("accepted %q", url)
		}
	}
	if _, err := coordinates("https://github.com/acme/notes/releases/tag/v1.2.0", true); err == nil {
		t.Error("mixed tree and release")
	}
}

func TestGitHubReleasePinAndVerification(t *testing.T) {
	g := NewCatalogGitHub("ci-only")
	manifest := exampleManifest()
	release := fmt.Sprintf(`{"id":9,"tag_name":"v1.2.0","assets":[
        {"id":10,"state":"uploaded","name":"plugin.json","size":%d,"digest":"sha256:%x"},
        {"id":11,"state":"uploaded","name":"notes.sh","size":%d,"digest":"sha256:%x"}
    ]}`, len(manifest), sha256.Sum256([]byte(manifest)), len(exampleScript), sha256.Sum256([]byte(exampleScript)))
	content := exampleScript
	location := "https://release-assets.githubusercontent.com/asset?temporary-secret"
	downloads := 0
	transfer := false
	g.client.Transport = pluginTransport(func(r *http.Request) *http.Response {
		if r.URL.String() == location {
			if r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
				t.Fatal("leaked headers")
			}
			downloads++
			return ghResult(200, content)
		}
		if r.Header.Get("Authorization") != "Bearer ci-only" {
			t.Fatal("missing catalog builder credentials")
		}
		if r.URL.Host != "api.github.com" || r.URL.Scheme != "https" {
			t.Fatal("unexpected host")
		}
		switch r.URL.Path {
		case testRepoPath:
			if transfer {
				return ghResult(200, strings.Replace(testRepoInfo, `"id":8`, `"id":18`, 1))
			}
			if r.Header.Get("If-None-Match") == `"repo"` {
				return ghResult(304, "")
			}
			response := ghResult(200, testRepoInfo)
			response.Header.Set("ETag", `"repo"`)
			return response
		case testRepoPath + "/releases/latest", testRepoPath + "/releases/tags/v1.2.0":
			return ghResult(200, release)
		case testRepoPath + "/releases/assets/10":
			if r.Header.Get("Accept") != githubAsset {
				t.Fatal("asset media type")
			}
			return ghResult(200, manifest)
		case testRepoPath + "/releases/assets/11":
			response := ghResult(302, "")
			response.Header.Set("Location", location)
			return response
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
			return nil
		}
	})
	ctx := t.Context()
	source, err := g.Resolve(ctx, "acme/notes", false)
	if err != nil {
		t.Fatal(err)
	}
	p := source.Pin
	if p.RepositoryID != 7 || p.OwnerID != 8 || p.ReleaseID != 9 || p.ManifestAssetID != 10 || p.AssetID != 11 || p.Tag != "v1.2.0" || downloads != 0 {
		t.Fatalf("bad pin or premature download %+v", p)
	}
	if _, err := g.ResolveRelease(ctx, p.Repository, p.Tag, strings.Repeat("a", 64)); err == nil {
		t.Fatal("accepted catalog digest mismatch")
	}
	if _, err := g.Resolve(ctx, "https://github.com/acme/notes/releases/tag/v1.2.0", false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := g.Download(ctx, source, &out); err != nil || out.String() != exampleScript {
		t.Fatalf("download %v %q", err, out.String())
	}
	content = strings.Repeat("x", maxManifestBytes)
	out.Reset()
	if err := g.Download(ctx, source, &out); err == nil || out.Len() > len(exampleScript) {
		t.Fatal("unbounded download")
	}
	content = strings.Replace(exampleScript, "hi", "no", 1)
	if g.Download(ctx, source, io.Discard) == nil {
		t.Fatal("accepted different file")
	}
	location = "https://release-assets.githubusercontent.com.example.org/asset?temporary-secret"
	if err := g.Download(ctx, source, io.Discard); err == nil || strings.Contains(err.Error(), "temporary-secret") {
		t.Fatalf("unsafe redirect error %v", err)
	}
	transfer = true
	if g.Download(ctx, source, io.Discard) == nil || downloads != 3 {
		t.Fatal("accepted owner change")
	}
}

func TestGitHubTreeUsesRegularFilesAtPinnedCommit(t *testing.T) {
	g := NewGitHub()
	sha := strings.Repeat("b", 40)
	mode := "100755"
	manifest := exampleManifest()
	g.client.Transport = pluginTransport(func(r *http.Request) *http.Response {
		switch r.URL.RequestURI() {
		case testRepoPath:
			return ghResult(200, testRepoInfo)
		case testRepoPath + "/releases/latest":
			return ghResult(404, "")
		case testRepoPath + "/commits/HEAD", testRepoPath + "/commits/" + sha:
			if r.Header.Get("Accept") != githubCommit {
				t.Fatal("expected commit SHA media type")
			}
			return ghResult(200, sha)
		case testRepoPath + "/git/trees/" + sha:
			return ghResult(200, fmt.Sprintf(`{"tree":[
                {"path":"plugin.json","mode":"100644","type":"blob","size":%d},
                {"path":"notes.sh","mode":%q,"type":"blob","size":%d}
            ]}`, len(manifest), mode, len(exampleScript)))
		case testRepoPath + "/contents/plugin.json?ref=" + sha:
			return ghResult(200, manifest)
		case testRepoPath + "/contents/notes.sh?ref=" + sha:
			return ghResult(200, exampleScript)
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil
		}
	})
	ctx := t.Context()
	if _, err := g.Resolve(ctx, "acme/notes", false); err == nil {
		t.Fatal("silent fallback")
	}
	s, err := g.Resolve(ctx, "https://github.com/acme/notes/", true)
	if err != nil || s.Pin.Commit != sha {
		t.Fatalf("tree %v %v", s.Pin, err)
	}
	if err := g.Download(ctx, s, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Resolve(ctx, "https://github.com/acme/notes/tree/"+sha, false); err != nil {
		t.Fatal(err)
	}
	mode = "120000"
	if _, err := g.Resolve(ctx, "acme/notes", true); err == nil {
		t.Fatal("accepted symlink")
	}
}

func TestGitHubDestinationFilter(t *testing.T) {
	for _, octets := range [][4]byte{{10, 0, 0, 1}, {172, 16, 0, 1}, {192, 168, 1, 1}} {
		if publicGitHubIP(netip.AddrFrom4(octets)) {
			t.Error("accepted private IPv4 destination")
		}
	}
	for _, ip := range []string{"0.0.0.0", "127.0.0.1", "100.64.0.1", "192.0.2.2", "169.254.169.254", "::1", "::ffff:127.0.0.1", "fc00::1", "2001:db8::1", "64:ff9b::a00:1"} {
		if publicGitHubIP(netip.MustParseAddr(ip)) {
			t.Errorf("accepted %s", ip)
		}
	}
	for _, ip := range []string{"140.82.121.6", "2606:4700:4700::1111"} {
		if !publicGitHubIP(netip.MustParseAddr(ip)) {
			t.Errorf("rejected %s", ip)
		}
	}
}
