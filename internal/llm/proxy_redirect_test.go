package llm

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestProxyRedirectPolicy(t *testing.T) {
	for _, mode := range []string{"disabled", "proxied", "direct"} {
		for _, api := range []string{"chat_completions", "responses"} {
			for _, code := range []int{301, 302, 303, 307, 308} {
				for _, destination := range []string{"same", "other", "subdomain"} {
					t.Run(fmt.Sprintf("%s/%s/%d/%s", mode, api, code, destination), func(t *testing.T) {
						host := "api.provider.test"
						if mode == "direct" {
							host = "api.yandex.test"
						}
						target := host
						if destination == "other" {
							target = "other.provider.test"
						}
						if destination == "subdomain" {
							target = "child." + host
						}
						var initial, repeated atomic.Int64
						origin, roots := proxyOrigin(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							if r.URL.Path == "/redirected" {
								repeated.Add(1)
								_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`)
								return
							}
							initial.Add(1)
							body, _ := io.ReadAll(r.Body)
							if r.Header.Get("Authorization") != "Bearer fixture-key" || !strings.Contains(string(body), "fixture-input") {
								t.Error("initial request lost credentials or body")
							}
							w.Header().Set("Location", "https://"+target+"/redirected")
							w.WriteHeader(code)
						}))
						proxy, connections := connectProxy(t, origin)
						hc := proxyTestClient(t, proxy.URL, []string{"api.provider.test"}, origin, roots)
						if mode == "disabled" {
							hc.Transport.(*http.Transport).Proxy = nil
							previous := http.DefaultClient
							original := *previous
							original.Transport = hc.Transport
							http.DefaultClient = &original
							t.Cleanup(func() { http.DefaultClient = previous })
							var err error
							hc, err = NewHTTPClient("", nil)
							if err != nil || hc != nil {
								t.Fatal("disabled proxy changed default client behavior")
							}
						}
						c := &Client{BaseURL: "https://" + host + "/v1", API: api, Model: "fixture", APIKey: "fixture-key", HTTP: hc}
						answer, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "fixture-input"}}, false)
						wantRepeated, wantConnections := int64(0), int64(0)
						if mode == "disabled" {
							wantRepeated = 1
							if err != nil || answer != "ok" {
								t.Fatalf("original redirect behavior changed: %v", err)
							}
						} else {
							failure, ok := errors.AsType[*HTTPError](err)
							if !ok || failure.StatusCode != code {
								t.Errorf("redirect must return its original HTTP status, got %v", err)
							}
						}
						if mode == "proxied" {
							wantConnections = 1
						}
						if initial.Load() != 1 || repeated.Load() != wantRepeated || connections.Load() != wantConnections {
							t.Fatalf("initial=%d redirected=%d CONNECT=%d", initial.Load(), repeated.Load(), connections.Load())
						}
					})
				}
			}
		}
	}
}
