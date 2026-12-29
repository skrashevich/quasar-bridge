package llm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProxyAuthenticationResponse(t *testing.T) {
	for _, operation := range []string{"chat_completions", "responses", "models"} {
		for _, mode := range []string{"proxied", "direct", "disabled"} {
			t.Run(operation+"/"+mode, func(t *testing.T) {
				var originCalls, proxyCalls atomic.Int64
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					originCalls.Add(1)
					w.WriteHeader(407)
					_, _ = io.WriteString(w, "original-provider-error")
				}))
				defer origin.Close()
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					proxyCalls.Add(1)
					w.WriteHeader(407)
					_, _ = fmt.Fprintf(w, "fixture-user fixture-password Proxy-Authorization: %s", r.Header.Get("Proxy-Authorization"))
				}))
				defer proxy.Close()
				endpoint, _ := url.Parse(proxy.URL)
				endpoint.User = url.UserPassword("fixture-user", "fixture-password")
				hosts := []string{"127.0.0.1"}
				if mode == "direct" {
					hosts = []string{"provider.example.test"}
				}
				raw := endpoint.String()
				if mode == "disabled" {
					raw = ""
				}
				hc, err := NewHTTPClient(raw, hosts)
				if err != nil {
					t.Fatal(err)
				}
				if hc != nil {
					defer hc.CloseIdleConnections()
				}
				c := &Client{BaseURL: origin.URL + "/v1", API: operation, Model: "fixture", APIKey: "fixture-key", HTTP: hc}
				if operation == "models" {
					c.API = ""
					_, err = c.Models(t.Context())
				} else {
					_, err = c.Complete(t.Context(), nil, false)
				}
				if err == nil {
					t.Fatal("authentication error lost")
				}
				failure, providerError := errors.AsType[*HTTPError](err)
				if mode == "proxied" {
					if providerError || !strings.Contains(err.Error(), "proxy authentication") || proxyCalls.Load() != 1 || originCalls.Load() != 0 {
						t.Errorf("proxy authentication error or route incorrect: %v", err)
					}
				} else if !providerError || failure.Body != "original-provider-error" || originCalls.Load() != 1 || proxyCalls.Load() != 0 {
					t.Error("direct provider error changed")
				}
				for _, secret := range []string{"fixture-user", "fixture-password", "Proxy-Authorization", base64.StdEncoding.EncodeToString([]byte("fixture-user:fixture-password"))} {
					if strings.Contains(err.Error(), secret) {
						t.Error("proxy authentication error leaked credentials")
					}
				}
			})
		}
	}
}

func TestProxyAuthenticationClosesUnreadBody(t *testing.T) {
	closed := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1048576")
		w.WriteHeader(407)
		_, _ = io.WriteString(w, "private-proxy-page")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(closed)
	}))
	defer proxy.Close()
	hc, err := NewHTTPClient(proxy.URL, []string{"provider.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	defer hc.CloseIdleConnections()
	c := &Client{BaseURL: "http://provider.example.test/v1", HTTP: hc}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = c.Models(ctx)
	if err == nil || !strings.Contains(err.Error(), "proxy authentication") || ctx.Err() != nil {
		t.Errorf("proxy response body was read instead of rejecting 407: %v", err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Error("unread proxy response was not closed")
	}
}
