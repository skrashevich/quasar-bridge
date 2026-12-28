package main

import (
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClassifierSeparateCredentialsAndModel(t *testing.T) {
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("leaked primary or pinned Bearer token")
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Error(r.URL.Path)
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"route\":\"llm\"}"}}]}`))
	}))
	defer dst.Close()
	t.Setenv("QUASAR_CLASSIFIER_BASE_URL", "https://other.invalid/v1")
	t.Setenv("QUASAR_CLASSIFIER_API_KEY", "pinned")
	c := &llm.Client{API: "chatgpt", APIKey: "secret", Model: "original", SubscriptionModel: func() string { return "running" }}
	resolve := classifierClient(c)
	for override, expected := range map[string]string{"": "running", "mini": "mini"} {
		cl, name := resolve(bridge.ClassifierSettings{Model: override})
		if name != expected || cl.(*llm.Client).SubscriptionModel != nil || cl.(*llm.Client).Model != name {
			t.Fatal(name)
		}
	}
	e := bridge.Engine{Classifier: resolve}
	cfg := bridge.DefaultRoutingConfig()
	cfg.Classifier.ClassifierSettings = bridge.ClassifierSettings{Provider: "chat_completions", Model: "test", BaseURL: dst.URL + "/v1"}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	if got := e.Decide(t.Context(), "привет"); got.Source != "classifier" || got.Route != "llm" {
		t.Fatal(got.Source)
	}
	if c.Model != "original" || c.SubscriptionModel() != "running" || c.API != "chatgpt" {
		t.Fatal("modified main client")
	}
}

func TestClassifierPanelSettings(t *testing.T) {
	c := configurationFixture(t, `{"routing":{"rules":[],"default_route":"yandex"}}`)
	mux := http.NewServeMux()
	registerDiagnosticsAPI(mux, diagnosticControl{Configuration: c})
	post := func(fields string) *httptest.ResponseRecorder {
		return diagnosticAPIRequest(mux, "POST", "routing/options", `{"expected_revision":"`+c.engine.RoutingStatus().Revision+`","classifier_enabled":true,"classifier":{"timeout_ms":7000,`+fields+`}}`, "application/json")
	}
	for _, bad := range []string{`"cascade":[]`, `"cascade":[{"type":"llm"}],"local":"builtin"`, `"cascade":[{"type":"plugin","min_confidence":0.8},{"type":"plugin","min_confidence":0.7}]`, `"local":"bogus"`, `"min_confidence":1.1`, `"local_timeout_ms":10001`, `"local_fallback":"bad"`, `"provider":"bogus"`, `"provider":"inherit","base_url":"http://server"`, `"provider":"responses","model":"x","base_url":"https://user:pass@example.com"`, `"cache":{"enabled":true,"max_entries":99999,"ttl_seconds":20}`, `"context_messages":-1`} {
		if r := post(bad); r.Code == 200 {
			t.Fatal(bad)
		}
	}
	if r := post(`"provider":"inherit","model":"mini","cache":{"enabled":true,"max_entries":250,"ttl_seconds":60},"context_messages":0`); r.Code != 200 {
		t.Fatal(r.Code, r.Body)
	}
	cfg, err := readConfig(c.path)
	if err != nil {
		t.Fatal(err)
	}
	cl := cfg.Routing.Classifier
	if cl.Model != "mini" || cl.Cache == nil || !cl.Cache.Enabled || cl.TimeoutMS != 7000 || cl.ContextMessages == nil || *cl.ContextMessages != 0 || cl.Prompt == "" || !cfg.Routing.ClassifierEnabled() {
		t.Fatal("settings not persisted")
	}
	if r := post(`"local":"builtin","min_confidence":0.75,"local_fallback":"on_error","model":"mini"`); r.Code != 200 {
		t.Fatal(r.Code, r.Body)
	}
	if got := c.engine.Decide(t.Context(), "Сочини короткую сказку о роботе"); got.Source != "classifier_builtin" || got.Confidence == nil || got.Route != "llm" {
		t.Fatalf("%+v", got)
	}
	saved, err := readConfig(c.path)
	if err != nil || saved.Routing.Classifier.Local != "builtin" || saved.Routing.Classifier.LocalFallback != "on_error" || saved.Routing.Classifier.MinConfidence != .75 || saved.Routing.Classifier.Model != "mini" {
		t.Fatal("local settings not persisted", err)
	}
	if r := post(`"cascade":[{"type":"plugin","min_confidence":0.87},{"type":"builtin","min_confidence":0.78},{"type":"llm","min_confidence":0.5}],"model":"mini"`); r.Code != 200 {
		t.Fatal(r.Code, r.Body)
	}
	saved, err = readConfig(c.path)
	if err != nil || saved.Routing.Classifier.Local != "" || len(saved.Routing.Classifier.Cascade) != 3 || saved.Routing.Classifier.Cascade[1].MinConfidence != .78 {
		t.Fatal("cascade not persisted", err)
	}
	if got := c.engine.Decide(t.Context(), "Сочини короткую сказку о роботе"); got.Source != "classifier_builtin" || len(got.Attempts) != 2 || got.Attempts[0].Type != "plugin" {
		t.Fatal(got)
	}
	if r := post(`"provider":"inherit","model":""`); r.Code != 200 {
		t.Fatal(r.Code, r.Body)
	}
	if c.active.Routing.Classifier.Cascade != nil || c.active.Routing.Classifier.Local != "" || c.active.Routing.Classifier.Model != "" || c.active.Routing.Classifier.Cache != nil {
		t.Fatal("cannot reset classifier")
	}
}
