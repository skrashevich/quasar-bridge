package bridge

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestCascadeValidation(t *testing.T) {
	for _, stages := range [][]ClassifierStage{
		{}, {{"missing", .5}}, {{"builtin", 0}}, {{"plugin", .009}}, {{"llm", -.5}},
		{{"llm", 1.01}}, {{"plugin", math.NaN()}}, {{"llm", 0}, {"llm", .8}},
	} {
		cfg := DefaultRoutingConfig()
		cfg.Classifier.Cascade = stages
		if _, err := CompileRouting(cfg); err == nil {
			t.Errorf("accepted %+v", stages)
		}
	}
}

func TestCascadePriorityAndThresholds(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.Classifier.Cascade = []ClassifierStage{{"builtin", .8}, {"plugin", .9}, {"llm", 0}}
	plug := &testClassifier{result: Classification{"llm", "", .9}}
	calls := 0
	e := &Engine{Extensions: plug, LLM: completionFunc(func(ctx context.Context, m []llm.Message, _ bool) (string, error) {
		calls++
		return `{"route":"yandex"}`, nil
	})}
	set := func() {
		t.Helper()
		if err := e.SetRouting(cfg); err != nil {
			t.Fatal(err)
		}
	}
	set()
	rev := e.RoutingStatus().Revision
	cfg.Classifier.Cascade[0].MinConfidence = 1
	if d := e.Decide(t.Context(), "Привет"); d.Source != "classifier_builtin" || len(d.Attempts) != 1 || plug.calls != 0 || calls != 0 {
		t.Fatal(d)
	}
	set()
	if rev == e.RoutingStatus().Revision {
		t.Fatal("unchanged revision")
	}
	d := e.Decide(t.Context(), "Привет")
	if d.Source != "classifier_plugin" || len(d.Attempts) != 2 || d.Attempts[0].Issue != "uncertain" || plug.calls != 1 || calls != 0 || d.LocalIssue != "" {
		t.Fatal(d)
	}
	plug.result.Confidence = .89
	if d = e.Decide(t.Context(), "Привет"); d.Source != "classifier" || len(d.Attempts) != 3 || d.Attempts[1].Issue != "uncertain" || calls != 1 {
		t.Fatal(d)
	}
	cfg.Classifier.Cascade = []ClassifierStage{{"plugin", .8}, {"builtin", .8}}
	set()
	if d = e.Decide(t.Context(), "Привет"); d.Source != "classifier_plugin" || len(d.Attempts) != 1 {
		t.Fatal(d)
	}
	prior := plug.calls
	d = e.classify(t.Context(), e.policy(), "Привет", dialogue.Snapshot{PrivateHistory: true})
	if d.Source != "classifier_builtin" || d.Attempts[0].Issue != "unavailable" || plug.calls != prior {
		t.Fatal(d)
	}
	plug.wait = true
	cfg.Classifier.LocalTimeoutMS = 1
	set()
	if d = e.Decide(t.Context(), "Привет"); d.Source != "classifier_builtin" || d.Attempts[0].Issue != "timeout" {
		t.Fatal(d)
	}
	if d = e.Decide(t.Context(), "???"); d.Source != "classifier_fallback" || d.Route != cfg.Classifier.OnError || calls != 1 {
		t.Fatal(d)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	prior = plug.calls
	if d = e.Decide(ctx, "Привет"); d.Source != "classifier_error" || plug.calls != prior {
		t.Fatal(d)
	}
}

func TestScoredLLMCascade(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.Classifier.Cache = &ClassifierCacheConfig{true, 8, 60}
	cfg.Classifier.Cascade = []ClassifierStage{{"llm", .7}, {"plugin", .8}}
	cfg.Commands = map[string]RoutingCommand{"ok": {Path: "/bin/cat"}}
	cfg.Classifier.Commands = map[string]string{"ok": "echo"}
	reply := ""
	calls := 0
	plug := &testClassifier{result: Classification{"yandex", "", .9}}
	e := &Engine{Extensions: plug, LLM: completionFunc(func(_ context.Context, m []llm.Message, _ bool) (string, error) {
		calls++
		if !strings.Contains(m[0].Content, "confidence") {
			t.Error("no score instruction")
		}
		return reply, nil
	})}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{`{"route":"llm"}`, `{"route":"llm","confidence":1.2}`, `{"route":"command","command":"other","confidence":1}`, `{"route":"llm","confidence":0.69}`} {
		reply = v
		d := e.Decide(t.Context(), "Привет")
		if d.Source != "classifier_plugin" || len(d.Attempts) != 2 || d.Attempts[0].Issue == "" {
			t.Fatal(d)
		}
	}
	reply = `{"route":"command","command":"ok","confidence":0.7}`
	if d := e.Decide(t.Context(), "Привет"); d.Command != "ok" || d.handler == nil {
		t.Fatal(d)
	}
	reply = `{"route":"llm","confidence":0.7}`
	if d := e.Decide(t.Context(), "Привет"); d.Source != "classifier" || d.Confidence == nil || *d.Confidence != .7 {
		t.Fatal(d)
	}
	if d := e.Decide(t.Context(), "Привет"); d.Source != "classifier_cache" || !d.Attempts[0].Cached || *d.Confidence != .7 || calls != 6 {
		t.Fatal(d, calls)
	}
}
