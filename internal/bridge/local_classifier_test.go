package bridge

import (
	"context"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"math"
	"testing"
)

type testClassifier struct {
	fakeSpeech
	result Classification
	calls  int
	wait   bool
}

func (p *testClassifier) Classify(ctx context.Context, _ string, _ map[string]string) (Classification, error) {
	p.calls++
	if p.wait {
		<-ctx.Done()
		return Classification{}, ctx.Err()
	}
	return p.result, nil
}

func TestLocalRoutingPolicy(t *testing.T) {
	c := DefaultRoutingConfig()
	c.Rules = nil
	c.Classifier.Local = "builtin"
	c.Classifier.LocalFallback = "on_error"
	c.Classifier.OnError = "yandex"
	c.Commands = map[string]RoutingCommand{"echo": {Path: "/bin/cat"}, "restricted": {Path: "/bin/false"}}
	c.Classifier.Commands = map[string]string{"echo": "повтори"}
	cloud := 0
	p := &testClassifier{}
	engine := &Engine{Extensions: p, LLM: completionFunc(func(_ context.Context, _ []llm.Message, _ bool) (string, error) {
		cloud++
		return `{"route":"llm"}`, nil
	})}
	set := func() {
		t.Helper()
		if err := engine.SetRouting(c); err != nil {
			t.Fatal(err)
		}
	}
	check := func(text, route, source, issue string) {
		t.Helper()
		got := engine.Decide(t.Context(), text)
		if got.Route != route || got.Source != source || got.LocalIssue != issue {
			t.Fatalf("unexpected decision %+v", got)
		}
	}
	set()
	check("Сочини короткую сказку о роботе", "llm", "classifier_builtin", "")
	check("???", "yandex", "classifier_fallback", "uncertain")
	c.Classifier.Local = "plugin"
	set()
	p.result = Classification{"command", "echo", 0.91}
	check("повтори", "command", "classifier_plugin", "")
	for _, v := range []Classification{{"command", "restricted", 1}, {"command", "missing", 1}, {"llm", "echo", 1}, {"yandex", "", 1.1}, {"llm", "", math.NaN()}, {"service_media", "", 1}} {
		p.result = v
		check("запрос", "yandex", "classifier_fallback", "invalid")
	}
	p.result = Classification{"llm", "", 0.3}
	check("запрос", "yandex", "classifier_fallback", "uncertain")
	if cloud != 0 {
		t.Fatal("unexpected cloud call")
	}
	c.Classifier.LocalFallback = "llm"
	c.Classifier.LocalTimeoutMS = 1
	set()
	p.wait = true
	check("запрос", "llm", "classifier", "timeout")
	p.wait = false
	check("запрос", "llm", "classifier", "uncertain")
	if cloud != 2 {
		t.Fatal(cloud)
	}
	before := p.calls
	c.Rules = []RoutingRule{{Name: "priority", Route: "yandex", Match: RoutingMatch{ContainsAny: []string{"привет"}}}}
	set()
	check("привет", "yandex", "rule", "")
	if p.calls != before {
		t.Fatal("plugin overrode a rule")
	}
	if d := engine.localDecision(t.Context(), c.Classifier, "private", true); d.LocalIssue != "unavailable" || p.calls != before {
		t.Fatal(d)
	}
	c.Classifier.Local = "typo"
	if engine.SetRouting(c) == nil {
		t.Fatal("accepted invalid classifier")
	}
}
