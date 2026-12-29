package llm

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEffortCatalogAndScope(t *testing.T) {
	client := Client{API: "chatgpt", Model: "one", Efforts: LoadEffortCache(""), AccessToken: func(context.Context) (string, error) { return "fixture", nil }}
	client.HTTP = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"one","visibility":"list","supported_reasoning_levels":[{"effort":"medium"},{"effort":"low"}]},{"slug":"two","visibility":"list","supported_reasoning_levels":[{"effort":"minimal"}]}]}`))}, nil
	})}
	if _, err := client.Models(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := func(c Client, model, want, source string) {
		t.Helper()
		if got, from := c.chooseEffort(model, "", true); got != want || from != source {
			t.Fatalf("got %q/%s want %q/%s", got, from, want, source)
		}
	}
	check(client, "one", "low", "catalog")
	check(client, "two", "minimal", "catalog")
	check(client, "missing", "", "fallback")
	class := client
	class.Classifier = true
	class.recordEffort("one", "none", 22)
	class.recordEffort("one", "low", 100)
	check(class, "one", "none", "measured")
	check(client, "one", "low", "catalog")
	class.recordEffort("one", "none", -1)
	check(class, "one", "low", "measured")
	class.recordEffort("one", "default", 10)
	check(class, "one", "", "measured")
	path := filepath.Join(t.TempDir(), "cache.json")
	if err := client.Efforts.Save(path); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), "fixture") {
		t.Fatal("unsafe cache")
	}
	class.Efforts = LoadEffortCache(path)
	check(class, "one", "", "measured")
	class.API = "responses"
	class.BaseURL = "https://another.invalid"
	check(class, "one", "none", "unverified")
	class.recordEffort("one", "low", 20)
	key := class.effortKey("one")
	p := class.Efforts.profiles[key]
	p.Until = time.Now().Unix() - 1
	class.Efforts.profiles[key] = p
	check(class, "one", "none", "unverified")
}

func TestEffortRejectionRemembered(t *testing.T) {
	for _, classifier := range []bool{true, false} {
		calls := 0
		c := testResponses(t, func(r map[string]any) (int, string) {
			calls++
			if r["reasoning"] != nil {
				return 400, `{"error":{"param":"reasoning.effort","code":"unsupported_value"}}`
			}
			return 200, responseOK
		})
		c.Efforts = LoadEffortCache("")
		c.Classifier = classifier
		ctx := t.Context()
		if classifier {
			c.ReasoningEffort = "none"
		} else {
			ctx = WithSimpleRequest(ctx)
		}
		for range 2 {
			if _, err := c.Complete(ctx, nil, classifier); err != nil {
				t.Fatal(err)
			}
		}
		if calls != 3 {
			t.Fatalf("repeated failed attempt %d", calls)
		}
	}
}

func TestEffortProbeRequiresCorrectRoutes(t *testing.T) {
	c := testResponses(t, func(req map[string]any) (int, string) {
		if v, ok := req["reasoning"].(map[string]any); ok {
			switch v["effort"] {
			case "none":
				return 422, `{"error":{"param":"reasoning.effort","code":"unsupported_value"}}`
			case "minimal":
				return 200, strings.Replace(responseOK, `"ok"`, `"{\"route\":\"llm\"}"`, 1)
			}
		}
		return 200, strings.Replace(responseOK, `"ok"`, `"{\"route\":\"home\"}"`, 1)
	})
	c.Classifier = true
	c.Efforts = LoadEffortCache("")
	c.recordEffort(c.Model, "minimal", 1)
	result, err := c.CompareEfforts(t.Context(), "route", []EffortTrial{{"test", "home"}})
	if err != nil || len(result.Rejected) != 1 || result.Rejected[0] != "none" || result.Selected == "minimal" || len(result.Samples["low"]) != 1 {
		t.Fatalf("report=%+v err=%v", result, err)
	}
}

func TestChatClassifierEffortFallback(t *testing.T) {
	calls := 0
	c := Client{Classifier: true, Efforts: LoadEffortCache(""), API: "chat_completions", BaseURL: "https://example.invalid", Model: "x", ReasoningEffort: "auto"}
	c.HTTP = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		var params map[string]any
		if err := json.UnmarshalRead(req.Body, &params); err != nil {
			t.Fatal(err)
		}
		if params["reasoning_effort"] == "auto" {
			t.Fatal("auto leaked")
		}
		if params["reasoning_effort"] != nil {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":{"param":"reasoning_effort","message":"unsupported parameter"}}`))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"}}]}`))}, nil
	})}
	for range 2 {
		if _, err := c.Complete(t.Context(), nil, true); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 {
		t.Fatal(calls)
	}
}

func TestConcurrentEffortCache(t *testing.T) {
	c := Client{Efforts: LoadEffortCache("")}
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			c.recordEffort("test", "low", 12)
			c.chooseEffort("test", "", true)
			c.rememberCatalog("test", []string{"low"})
		})
	}
	wg.Wait()
}

func TestChatGPTClassifierSeparatesHistory(t *testing.T) {
	const query = "Как звучит тишина"
	msgs := []Message{{Role: "system", Content: "route"}, {Role: "user", Content: "Сочини стих"}, {Role: "assistant", Content: "Стих"}, {Role: "user", Content: query}}
	c := Client{Classifier: true, API: "chatgpt", Model: "test", AccessToken: func(context.Context) (string, error) { return "fixture", nil }}
	c.HTTP = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		var data struct {
			Input []Message `json:"input"`
		}
		if err := json.UnmarshalRead(r.Body, &data); err != nil {
			t.Fatal(err)
		}
		if len(data.Input) != 2 || data.Input[0].Role != "developer" || data.Input[1].Role != "user" {
			t.Fatalf("unexpected roles: %+v", data.Input)
		}
		var payload struct {
			History []Message `json:"history"`
			Query   string    `json:"query"`
		}
		if err := json.Unmarshal([]byte(data.Input[1].Content), &payload); err != nil || len(payload.History) != 2 || payload.History[1].Content != "Стих" || payload.Query != query {
			t.Fatalf("lost context: %+v %v", payload, err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":" + responseOK + "}\n\n"))}, nil
	})}
	if _, err := c.Complete(t.Context(), msgs, true); err != nil {
		t.Fatal(err)
	}
	if msgs[0].Content != "route" || msgs[1].Content != "Сочини стих" {
		t.Fatal("modified history")
	}
}
