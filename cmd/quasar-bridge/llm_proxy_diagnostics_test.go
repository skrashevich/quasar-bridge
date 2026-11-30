package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestLLMProxySecretSurfaces(t *testing.T) {
	const user, password, token = "review-config-user", "review-config-password", "review-config-api-key"
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	proxyURL := &url.URL{Scheme: "http", Host: address, User: url.UserPassword(user, password)}
	for _, source := range []string{"json", "environment"} {
		t.Run(source, func(t *testing.T) {
			doc := map[string]any{"llm_model": "fixture", "llm_base_url": "https://provider.review.test/v1", "mode": "hybrid", "routing": map[string]any{"default_route": "llm", "rules": []any{}, "classifier": map[string]any{"enabled": false}}}
			if source == "json" {
				doc["llm_proxy"] = proxyURL.String()
				doc["llm_proxy_hosts"] = []string{"provider.review.test"}
			} else {
				t.Setenv("QUASAR_LLM_PROXY", proxyURL.String())
				t.Setenv("QUASAR_LLM_PROXY_HOSTS", `["provider.review.test"]`)
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			control := configurationFixture(t, string(raw))
			client, err := newLLMClient(control.active, token)
			if err != nil {
				t.Fatal(err)
			}
			defer client.HTTP.CloseIdleConnections()
			control.engine = &bridge.Engine{LLM: client}
			if err := control.engine.SetRouting(control.active.Routing); err != nil {
				t.Fatal(err)
			}
			log := newDiagnosticLog(65536)
			var stderr bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(io.MultiWriter(&stderr, log), nil)))
			defer slog.SetDefault(previous)
			mux := http.NewServeMux()
			status := func() map[string]any {
				return map[string]any{"status": "ok", "llm_model": control.active.LLMModel, "llm_api": control.active.LLMAPI}
			}
			registerDiagnostics(mux, log, status)
			registerDiagnosticsAPI(mux, diagnosticControl{Configuration: control, Engine: control.engine, Status: status})
			outputs := []string{}
			for _, section := range []string{"", "llm_proxy", "llm_proxy_hosts", "llm"} {
				value, err := control.Get(t.Context(), section)
				if err != nil {
					outputs = append(outputs, err.Error())
				} else {
					raw, _ := json.Marshal(value)
					outputs = append(outputs, string(raw))
				}
			}
			_, err = control.Set(t.Context(), map[string]jsontext.Value{"llm_proxy": jsontext.Value(`"http://denied.review.test"`)})
			if err == nil {
				t.Fatal("voice configuration accepted proxy endpoint")
			}
			outputs = append(outputs, err.Error())
			requests := []struct{ method, path, body string }{
				{"GET", "/diagnostics/api/status", ""},
				{"GET", "/diagnostics/api/config", ""},
				{"GET", "/diagnostics/api/config?section=llm_proxy", ""},
				{"POST", "/diagnostics/api/config", `{"changes":{"llm_proxy":"http://denied.review.test"}}`},
				{"POST", "/diagnostics/api/query", `{"text":"explain a fixture"}`},
				{"GET", "/diagnostics/logs", ""},
				{"GET", "/diagnostics/download", ""},
				{"GET", "/diagnostics/", ""},
			}
			for _, item := range requests {
				r := httptest.NewRequest(item.method, "http://localhost:18443"+item.path, strings.NewReader(item.body))
				r.RemoteAddr = "127.0.0.1:12345"
				if item.body != "" {
					r.Header.Set("Content-Type", "application/json")
				}
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if item.path == "/diagnostics/api/query" && w.Code != http.StatusBadGateway {
					t.Fatalf("failed-proxy query not exercised: HTTP %d", w.Code)
				}
				outputs = append(outputs, w.Body.String())
			}
			_, err = client.Complete(t.Context(), nil, false)
			if err == nil {
				t.Fatal("dead proxy unexpectedly succeeded")
			}
			outputs = append(outputs, err.Error())
			_, err = client.Models(t.Context())
			if err == nil {
				t.Fatal("dead proxy model catalog unexpectedly succeeded")
			}
			outputs = append(outputs, err.Error())
			var providerDiagnostics bytes.Buffer
			writeLLMProviderError(&providerDiagnostics, err)
			outputs = append(outputs, providerDiagnostics.String(), stderr.String())
			joined := strings.Join(outputs, "\n")
			for _, secret := range []string{user, password, token, proxyURL.String(), base64.StdEncoding.EncodeToString([]byte(user + ":" + password))} {
				if strings.Contains(joined, secret) {
					t.Fatal("synthetic proxy credential appeared in a diagnostic surface")
				}
			}
			for _, bad := range []string{"http://" + user + ":" + password + "@proxy.review.test/path", "https://" + user + ":" + password + "@proxy.review.test:99999", "http://" + user + ":" + password + "@%invalid"} {
				encoded, _ := json.Marshal(map[string]any{"llm_proxy": bad, "llm_proxy_hosts": []string{"provider.review.test"}})
				if source == "environment" {
					t.Setenv("QUASAR_LLM_PROXY", bad)
				}
				_, err := parseConfig(encoded, false)
				if err == nil || strings.Contains(err.Error(), user) || strings.Contains(err.Error(), password) {
					t.Fatal("validation accepted invalid URL or exposed credentials")
				}
			}
		})
	}
}
