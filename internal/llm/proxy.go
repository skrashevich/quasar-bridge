package llm

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// ValidateProxy checks the destination allowlist and HTTP proxy URL without I/O.
func ValidateProxy(raw string, hosts []string) error {
	_, err := proxyForHosts(raw, hosts)
	return err
}

// NewHTTPClient owns a reusable transport for LLM requests. A nil result keeps
// the caller's original default-client behavior when the proxy is disabled.
func NewHTTPClient(raw string, hosts []string) (*http.Client, error) {
	proxy, err := proxyForHosts(raw, hosts)
	if err != nil || proxy == nil {
		return nil, err
	}
	client := *http.DefaultClient
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return nil, errors.New("LLM proxy requires a standard HTTP transport")
	}
	clone := transport.Clone()
	clone.Proxy = proxy
	client.Transport = clone
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client, nil
}

func proxyForHosts(raw string, hosts []string) (func(*http.Request) (*url.URL, error), error) {
	allowed := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		name := strings.ToLower(strings.TrimSuffix(host, "."))
		if name == "" || strings.ContainsAny(name, "/\\@?#*[] \t\r\n") {
			return nil, errors.New("llm_proxy_hosts must contain exact hostnames or IP addresses without ports")
		}
		if strings.Contains(name, ":") {
			if _, err := netip.ParseAddr(name); err != nil {
				return nil, errors.New("llm_proxy_hosts must contain exact hostnames or IP addresses without ports")
			}
		} else if parsed, err := url.Parse("https://" + name); err != nil || parsed.Hostname() != name || parsed.Host != name {
			return nil, errors.New("llm_proxy_hosts must contain exact hostnames or IP addresses without ports")
		}
		allowed[name] = true
	}
	if raw == "" {
		return nil, nil
	}
	proxy, err := url.Parse(raw)
	if err != nil || (proxy.Scheme != "http" && proxy.Scheme != "https") || proxy.Hostname() == "" || proxy.Opaque != "" || (proxy.Path != "" && proxy.Path != "/") || proxy.RawQuery != "" || proxy.ForceQuery || proxy.Fragment != "" {
		return nil, errors.New("llm_proxy must be an HTTP(S) proxy URL without a path, query or fragment")
	}
	if proxy.Port() != "" {
		port, err := strconv.Atoi(proxy.Port())
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("llm_proxy has an invalid port")
		}
	}
	if len(allowed) == 0 {
		return nil, errors.New("llm_proxy_hosts is required when llm_proxy is set")
	}
	return func(r *http.Request) (*url.URL, error) {
		if allowed[strings.ToLower(strings.TrimSuffix(r.URL.Hostname(), "."))] {
			return proxy, nil
		}
		return nil, nil
	}, nil
}

func (c *Client) transportError(req *http.Request, operation string) error {
	if c.usesProxy(req) {
		return errors.New("LLM proxy transport failed; check llm_proxy and proxy connectivity")
	}
	return errors.New(operation + " transport failed")
}

func (c *Client) proxyResponseError(req *http.Request, resp *http.Response) error {
	if resp.StatusCode == http.StatusProxyAuthRequired && req.URL.Scheme == "http" && c.usesProxy(req) {
		return errors.New("LLM proxy authentication required; check llm_proxy credentials")
	}
	return nil
}

func (c *Client) usesProxy(req *http.Request) bool {
	if c.HTTP != nil {
		if transport, ok := c.HTTP.Transport.(*http.Transport); ok && transport.Proxy != nil {
			if proxy, err := transport.Proxy(req); err == nil && proxy != nil {
				return true
			}
		}
	}
	return false
}
