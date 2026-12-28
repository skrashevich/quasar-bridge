package plugins

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	githubJSON   = "application/vnd.github+json"
	githubRaw    = "application/vnd.github.raw+json"
	githubAsset  = "application/octet-stream"
	githubCommit = "application/vnd.github.sha"
)

type GitHub struct {
	// Set only by the publisher. Bridge always uses anonymous GitHub access.
	apiToken string
	client   *http.Client
	mu       sync.Mutex
	metadata map[string]githubMetadata
}
type githubMetadata struct {
	etag string
	body []byte
}

func NewGitHub() *GitHub {
	// No ambient proxy, credentials or cookies. ControlContext runs after DNS
	// resolution for each actual connection, including every CDN redirect.
	dialer := &net.Dialer{Timeout: 10 * time.Second, ControlContext: func(_ context.Context, _, addr string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(addr)
		if err != nil || ap.Port() != 443 || !publicGitHubIP(ap.Addr()) {
			return errors.New("non-public GitHub destination")
		}
		return nil
	}}
	tr := &http.Transport{
		DialContext:            dialer.DialContext,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  15 * time.Second,
		IdleConnTimeout:        30 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		MaxConnsPerHost:        4,
		DisableCompression:     true,
	}
	return &GitHub{
		client:   &http.Client{Transport: tr, Timeout: 90 * time.Second, CheckRedirect: githubRedirect},
		metadata: make(map[string]githubMetadata),
	}
}

// NewCatalogGitHub is used by the catalog builder to avoid anonymous API
// rate limits when it verifies every target in multiple releases.
func NewCatalogGitHub(token string) *GitHub {
	g := NewGitHub()
	g.apiToken = token
	return g
}

// Also reject shared, benchmarking, documentation and transition networks
// which netip classifies as globally unicast.
var reservedGitHubIP = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicGitHubIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || ip.Is6() && ip.As16()[0]&0xe0 != 0x20 {
		return false
	}
	for _, p := range reservedGitHubIP {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func githubRedirect(req *http.Request, via []*http.Request) error {
	u := req.URL
	// Do not accept repository redirects or silently follow a transfer.
	if len(via) <= 3 && u.Scheme == "https" && u.User == nil && u.Fragment == "" {
		switch u.Host {
		case "release-assets.githubusercontent.com", "objects.githubusercontent.com", "github-releases.githubusercontent.com":
			if via[0].Header.Get("Accept") == githubAsset {
				req.Header = make(http.Header)
				return nil
			}
		}
	}
	return errors.New("unexpected GitHub redirect")
}

func (g *GitHub) get(ctx context.Context, path, accept, etag string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+path, nil)
	if err != nil {
		return nil, errors.New("invalid GitHub path")
	}
	if g.apiToken != "" {
		// githubRedirect drops the entire header set on release CDN redirects.
		req.Header.Set("Authorization", "Bearer "+g.apiToken)
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "Quasar-Bridge-Plugins")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := g.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// A transport error may contain the entire temporary download URL.
		return nil, errors.New("GitHub connection or redirect failed")
	}
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNotModified && etag != "" {
		return res, nil
	}
	res.Body.Close()
	if res.StatusCode == 403 || res.StatusCode == 429 {
		if reset, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return nil, fmt.Errorf("GitHub rate limit, retry after %s", time.Unix(reset, 0).UTC().Format(time.RFC3339))
		}
	}
	if res.StatusCode == 404 && accept == githubJSON && strings.HasSuffix(path, "/releases/latest") {
		return nil, errors.New("no stable GitHub release, select the source tree explicitly to install from a commit")
	}
	return nil, fmt.Errorf("GitHub returned HTTP %d", res.StatusCode)
}

func (g *GitHub) read(ctx context.Context, path, accept string, limit int64) ([]byte, error) {
	var cached githubMetadata
	if accept == githubJSON {
		g.mu.Lock()
		cached = g.metadata[path]
		g.mu.Unlock()
	}
	res, err := g.get(ctx, path, accept, cached.etag)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotModified {
		return cached.body, nil
	}
	if res.ContentLength > limit {
		return nil, errors.New("GitHub response too large")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("invalid or oversized GitHub response")
	}
	if tag := res.Header.Get("ETag"); accept == githubJSON && tag != "" && len(data) <= 128<<10 {
		g.mu.Lock()
		if len(g.metadata) >= 8 {
			clear(g.metadata)
		}
		g.metadata[path] = githubMetadata{tag, data}
		g.mu.Unlock()
	}
	return data, nil
}

func (g *GitHub) json(ctx context.Context, path string, dst any) error {
	data, err := g.read(ctx, path, githubJSON, 1<<20)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, dst) != nil {
		return errors.New("invalid GitHub metadata")
	}
	return nil
}
