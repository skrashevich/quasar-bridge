package main

import (
	"encoding/base64"
	"encoding/json/v2"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLLMProxyAuthenticationDiagnosticsProcess(t *testing.T) {
	if path := os.Getenv("QUASAR_TEST_PROXY_CONFIG"); path != "" {
		flag.CommandLine = flag.NewFlagSet("quasar-bridge", flag.ExitOnError)
		os.Args = []string{"quasar-bridge", "-config", path, os.Getenv("QUASAR_TEST_PROXY_COMMAND")}
		main()
		os.Exit(0)
	}
	for _, command := range []string{"-list-models", "-probe-llm-compat"} {
		t.Run(command, func(t *testing.T) {
			var calls atomic.Int64
			const user, password = "fixture-proxy-user", "fixture-proxy-password"
			encoded := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusProxyAuthRequired)
				_, _ = fmt.Fprintf(w, "private-proxy-page %s %s Proxy-Authorization: %s", user, password, r.Header.Get("Proxy-Authorization"))
			}))
			defer proxy.Close()
			endpoint, _ := url.Parse(proxy.URL)
			endpoint.User = url.UserPassword(user, password)
			raw, err := json.Marshal(map[string]any{"mode": "hybrid", "llm_api": "chat_completions", "llm_base_url": "http://provider.example.test/v1", "llm_model": "fixture", "llm_proxy": endpoint.String(), "llm_proxy_hosts": []string{"provider.example.test"}})
			if err != nil {
				t.Fatal(err)
			}
			path := configFile(t, string(raw))
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLLMProxyAuthenticationDiagnosticsProcess$")
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "QUASAR_") {
					child.Env = append(child.Env, entry)
				}
			}
			child.Env = append(child.Env, "QUASAR_TEST_PROXY_CONFIG="+path, "QUASAR_TEST_PROXY_COMMAND="+command, "QUASAR_LLM_API_KEY=fixture-api-key")
			var stdout, stderr strings.Builder
			child.Stdout, child.Stderr = &stdout, &stderr
			_ = child.Run()
			if child.ProcessState.ExitCode() != 1 || stdout.Len() != 0 || calls.Load() != 1 {
				t.Errorf("diagnostic command exit/call count: %d/%d", child.ProcessState.ExitCode(), calls.Load())
			}
			output := stdout.String() + stderr.String()
			if !strings.Contains(output, "proxy authentication") {
				t.Error("proxy authentication diagnosis missing")
			}
			for _, secret := range []string{user, password, encoded, "Proxy-Authorization", "private-proxy-page", "fixture-api-key"} {
				if strings.Contains(output, secret) {
					t.Error("CLI diagnostics exposed proxy authentication data")
				}
			}
			before, err := os.ReadFile(path)
			if err != nil || string(before) != string(raw) {
				t.Error("diagnostic command changed configuration")
			}
		})
	}
}
