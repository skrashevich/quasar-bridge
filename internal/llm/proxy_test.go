package llm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func proxyOrigin(t *testing.T, handler http.Handler) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"api.openai.com", "api.provider.test", "api.yandex.test", "other.provider.test", "child.api.provider.test", "child.api.yandex.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if handler == nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"data":[{"id":"fixture"}]}`)
		})
	}
	origin := httptest.NewUnstartedServer(handler)
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	origin.StartTLS()
	t.Cleanup(origin.Close)
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return origin, roots
}

func connectProxy(t *testing.T, origin *httptest.Server) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	count := new(atomic.Int64)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("expected CONNECT, got %s", r.Method)
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("provider credential leaked into CONNECT")
		}
		count.Add(1)
		target, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			http.Error(w, "origin unavailable", http.StatusBadGateway)
			return
		}
		defer target.Close()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := rw.Flush(); err != nil {
			return
		}
		done := make(chan struct{})
		go func() { _, _ = io.Copy(target, rw); _ = target.Close(); close(done) }()
		_, _ = io.Copy(conn, target)
		_ = conn.Close()
		<-done
	}))
	t.Cleanup(proxy.Close)
	return proxy, count
}

func proxyTestClient(t *testing.T, proxy string, hosts []string, origin *httptest.Server, roots *x509.CertPool) *http.Client {
	t.Helper()
	hc, err := NewHTTPClient(proxy, hosts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hc.CloseIdleConnections)
	transport := hc.Transport.(*http.Transport)
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	dialer := new(net.Dialer)
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(address)
		if host == "api.openai.com" || strings.HasSuffix(host, ".test") {
			address = origin.Listener.Addr().String()
		}
		return dialer.DialContext(ctx, network, address)
	}
	return hc
}

func TestProxyRoutesOnlyConfiguredHosts(t *testing.T) {
	origin, roots := proxyOrigin(t, nil)
	proxy, connections := connectProxy(t, origin)
	defaultClient, defaultTransport := http.DefaultClient, http.DefaultTransport
	hc := proxyTestClient(t, proxy.URL, []string{"API.OPENAI.COM", "api.provider.test"}, origin, roots)
	for _, host := range []string{"api.openai.com", "api.provider.test", "api.yandex.test"} {
		c := &Client{BaseURL: "https://" + host + "/v1", Model: "fixture", APIKey: "fixture-key", HTTP: hc}
		before := connections.Load()
		for _, api := range []string{"chat_completions", "responses"} {
			c.API = api
			for _, structured := range []bool{true, false} {
				answer, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "test"}}, structured)
				if err != nil || answer != "ok" {
					t.Fatalf("request failed: %v", err)
				}
			}
		}
		if _, err := c.Models(t.Context()); err != nil {
			t.Fatal(err)
		}
		want := int64(1)
		if host == "api.yandex.test" {
			want = 0
		}
		if got := connections.Load() - before; got != want {
			t.Fatalf("%s: CONNECT count = %d, want %d (including connection reuse)", host, got, want)
		}
	}
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "direct") }))
	defer local.Close()
	before := connections.Load()
	for _, client := range []*http.Client{hc, http.DefaultClient} {
		response, err := client.Get(local.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	if connections.Load() != before || http.DefaultClient != defaultClient || http.DefaultTransport != defaultTransport {
		t.Fatal("local/default client was affected by LLM proxy")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			response, err := hc.Get("https://api.openai.com/v1/models")
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		})
	}
	wg.Wait()
}

func TestProxyDisabledPreservesDefaultClient(t *testing.T) {
	hc, err := NewHTTPClient("", nil)
	if err != nil || hc != nil {
		t.Fatal("disabled proxy changed the default client")
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer origin.Close()
	c := &Client{BaseURL: origin.URL, Model: "fixture", HTTP: hc}
	if answer, err := c.Complete(t.Context(), nil, false); err != nil || answer != "ok" {
		t.Fatalf("default request failed: %v", err)
	}
}

func TestProxyFailureDoesNotConnectDirectly(t *testing.T) {
	origin, roots := proxyOrigin(t, nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	hc := proxyTestClient(t, "http://fixture-user:fixture-password@"+address, []string{"api.openai.com"}, origin, roots)
	c := &Client{BaseURL: "https://api.openai.com/v1", Model: "fixture", APIKey: "fixture-secret", HTTP: hc}
	_, err = c.Complete(t.Context(), nil, false)
	if err == nil || !strings.Contains(err.Error(), "proxy") {
		t.Fatalf("proxy failure was hidden: %v", err)
	}
	for _, secret := range []string{"fixture-secret", "fixture-password", address} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("proxy error exposed credentials or endpoint")
		}
	}
}

func TestProxyPreservesTLSVerificationAndCancellation(t *testing.T) {
	origin, _ := proxyOrigin(t, nil)
	proxy, _ := connectProxy(t, origin)
	hc := proxyTestClient(t, proxy.URL, []string{"api.openai.com"}, origin, x509.NewCertPool())
	if response, err := hc.Get("https://api.openai.com/v1/models"); err == nil {
		_ = response.Body.Close()
		t.Fatal("untrusted TLS certificate accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.openai.com/v1/models", nil)
	if _, err := hc.Do(request); !errors.Is(err, context.Canceled) {
		t.Fatalf("request cancellation lost: %v", err)
	}
}

func TestProxyCancelsInFlightConnect(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer proxy.Close()
	defer close(release)
	hc, err := NewHTTPClient(proxy.URL, []string{"api.openai.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer hc.CloseIdleConnections()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.openai.com/v1/models", nil)
	done := make(chan error, 1)
	go func() { _, err := hc.Do(request); done <- err }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy did not receive CONNECT")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight cancellation lost: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("proxy connection ignored cancellation")
	}
}

func TestProxyClonesTransportAndPreservesTimeouts(t *testing.T) {
	origin, roots := proxyOrigin(t, nil)
	proxy, connections := connectProxy(t, origin)
	original := http.DefaultClient
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	base.ResponseHeaderTimeout = 2 * time.Second
	dialer := new(net.Dialer)
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if strings.HasPrefix(address, "api.openai.com:") {
			address = origin.Listener.Addr().String()
		}
		return dialer.DialContext(ctx, network, address)
	}
	http.DefaultClient = &http.Client{Transport: base, Timeout: 5 * time.Second}
	defer func() { http.DefaultClient = original; base.CloseIdleConnections() }()
	hc, err := NewHTTPClient(proxy.URL, []string{"api.openai.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer hc.CloseIdleConnections()
	clone := hc.Transport.(*http.Transport)
	if clone == base || clone.TLSClientConfig == base.TLSClientConfig || clone.ResponseHeaderTimeout != base.ResponseHeaderTimeout || hc.Timeout != http.DefaultClient.Timeout || base.Proxy != nil {
		t.Fatal("default transport mutated or TLS/timeouts lost")
	}
	for i, client := range []*http.Client{hc, http.DefaultClient} {
		response, err := client.Get("https://api.openai.com/v1/models")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if connections.Load() != 1 {
			t.Fatalf("request %d: proxy affected another client", i)
		}
	}
}
