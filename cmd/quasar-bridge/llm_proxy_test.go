package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestLLMProxyConfiguration(t *testing.T) {
	cfg, err := readConfig(configFile(t, `{}`))
	if err != nil || cfg.LLMProxy != "" || len(cfg.LLMProxyHosts) != 0 {
		t.Fatal("proxy enabled by default")
	}
	for _, raw := range []string{
		`{"llm_proxy":"http://proxy.example.test:8080","llm_proxy_hosts":["api.provider.test"]}`,
		`{"llm_proxy":"https://proxy.example.test","llm_proxy_hosts":["api.provider.test"]}`,
	} {
		if _, err := readConfig(configFile(t, raw)); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{
		`{"llm_proxy":"http://proxy.example.test"}`,
		`{"llm_proxy":"socks5://proxy.example.test","llm_proxy_hosts":["api.provider.test"]}`,
		`{"llm_proxy":"http://proxy.example.test/path","llm_proxy_hosts":["api.provider.test"]}`,
		`{"llm_proxy":"http://proxy.example.test?token=fixture-secret","llm_proxy_hosts":["api.provider.test"]}`,
		`{"llm_proxy":"http://proxy.example.test:99999","llm_proxy_hosts":["api.provider.test"]}`,
		`{"llm_proxy":"http://proxy.example.test","llm_proxy_hosts":["https://api.provider.test"]}`,
		`{"llm_proxy":"http://proxy.example.test","llm_proxy_hosts":["*.provider.test"]}`,
	} {
		if _, err := readConfig(configFile(t, raw)); err == nil || strings.Contains(err.Error(), "fixture-secret") {
			t.Fatalf("invalid proxy accepted or secret exposed: %v", err)
		}
	}
}

func TestLLMProxySharedByClassifierAndDialogue(t *testing.T) {
	var calls atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Hostname() != "llm.example.test" || r.URL.Path != "/v1/chat/completions" {
			t.Error("LLM request did not use configured HTTP proxy")
		}
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Error(err)
		}
		content := "ok"
		if body["response_format"] != nil {
			content = `{"route":"llm"}`
		}
		calls.Add(1)
		_ = json.MarshalWrite(w, map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}}}})
	}))
	defer proxy.Close()
	cfg, err := readConfig(configFile(t, `{"mode":"hybrid","llm_base_url":"http://llm.example.test/v1","llm_model":"fixture","llm_proxy":"`+proxy.URL+`","llm_proxy_hosts":["llm.example.test"]}`))
	if err != nil {
		t.Fatal(err)
	}
	client, err := newLLMClient(cfg, "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	defer client.HTTP.CloseIdleConnections()
	e := &bridge.Engine{LLM: client}
	policy := bridge.DefaultRoutingConfig()
	policy.Rules, policy.DefaultRoute, policy.Classifier.Enabled = nil, "yandex", new(true)
	if err := e.SetRouting(policy); err != nil {
		t.Fatal(err)
	}
	result, err := e.Resolve(t.Context(), "объясни механизм образования радуги")
	if err != nil || result.Route != "llm" || result.Answer != "ok" || calls.Load() != 2 {
		t.Fatalf("classifier/dialogue proxy requests: count=%d result=%+v err=%v", calls.Load(), result, err)
	}
}

func TestLLMProxyEnvironmentAndRestart(t *testing.T) {
	t.Setenv("QUASAR_LLM_PROXY", "http://proxy.example.test:8080")
	t.Setenv("QUASAR_LLM_PROXY_HOSTS", `["api.provider.test"]`)
	initial, err := readConfig(configFile(t, `{}`))
	if err != nil || initial.LLMProxy != "http://proxy.example.test:8080" || len(initial.LLMProxyHosts) != 1 {
		t.Fatalf("proxy environment not applied: %v", err)
	}
	t.Setenv("QUASAR_LLM_PROXY", "")
	next, err := readConfig(configFile(t, `{"llm_proxy":"http://other.example.test"}`))
	if err != nil || next.LLMProxy != "" {
		t.Fatal("empty environment did not disable JSON proxy")
	}
	if err := applyReload(next, initial, new(bridge.Engine)); err == nil || !strings.Contains(err.Error(), "restart required") {
		t.Fatal("proxy silently hot-reloaded")
	}
	t.Setenv("QUASAR_LLM_PROXY_HOSTS", `not-json`)
	if _, err := readConfig(configFile(t, `{}`)); err == nil {
		t.Fatal("invalid proxy host environment accepted")
	}
}
