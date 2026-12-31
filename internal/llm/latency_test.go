package llm

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"testing"
)

const responseOK = `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`

func testResponses(t *testing.T, respond func(map[string]any) (int, string)) *Client {
	t.Helper()
	return &Client{API: "responses", BaseURL: "https://example.invalid", Model: "test", HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		var data map[string]any
		if err := json.UnmarshalRead(req.Body, &data); err != nil {
			t.Fatal(err)
		}
		code, body := respond(data)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
}
func TestPromptPrefixAndEffort(t *testing.T) {
	var requests []map[string]any
	c := testResponses(t, func(data map[string]any) (int, string) {
		requests = append(requests, data)
		return 200, responseOK
	})
	c.PromptCache = true
	tools := []Tool{{Type: "function", Function: Function{Name: "z"}}, {Type: "function", Function: Function{Name: "a"}}}
	call := func(ctx context.Context, system, user string) {
		_, err := c.Chat(ctx, []Message{{Role: "system", Content: system}, {Role: "user", Content: user}}, tools)
		if err != nil {
			t.Fatal(err)
		}
	}
	call(WithSimpleRequest(t.Context()), "guide", "private text")
	if tools[0].Function.Name != "z" {
		t.Fatal("mutated caller tools")
	}
	tools[0], tools[1] = tools[1], tools[0]
	call(t.Context(), "guide", "another user")
	call(t.Context(), "new guide", "another user")
	tools[0].Function.Description = "new tool"
	call(t.Context(), "guide", "another user")
	c.Model = "another"
	call(t.Context(), "guide", "another user")
	c.PromptCache = false
	c.ReasoningEffort = "high"
	call(WithSimpleRequest(t.Context()), "guide", "another user")
	key := requests[0]["prompt_cache_key"].(string)
	if !strings.HasPrefix(key, "qb-v1-") || strings.Contains(key, "private") || requests[1]["prompt_cache_key"] != key || requests[5]["prompt_cache_key"] != nil {
		t.Fatal("unexpected cache key scope")
	}
	for _, r := range requests[2:5] {
		if r["prompt_cache_key"] == key {
			t.Fatal("cache key ignored prefix change")
		}
	}
	if requests[0]["reasoning"].(map[string]any)["effort"] != "none" || requests[0]["include"] != nil || requests[1]["reasoning"] != nil || requests[1]["include"] == nil || requests[5]["reasoning"].(map[string]any)["effort"] != "high" {
		t.Fatal("automatic effort leaked")
	}
}

func TestUnsupportedOptionalParameters(t *testing.T) {
	calls := 0
	c := testResponses(t, func(data map[string]any) (int, string) {
		calls++
		if data["prompt_cache_key"] != nil {
			return 400, `{"error":{"param":"prompt_cache_key","code":"unsupported_parameter"}}`
		}
		if data["reasoning"] != nil {
			return 422, `{"error":{"param":"reasoning.effort","message":"not supported"}}`
		}
		return 200, responseOK
	})
	c.PromptCache = true
	if got, err := c.Complete(WithSimpleRequest(t.Context()), nil, false); err != nil || got != "ok" || calls != 3 {
		t.Fatalf("%q %v, calls=%d", got, err, calls)
	}
	calls = 0
	c = testResponses(t, func(map[string]any) (int, string) {
		calls++
		return 400, `{"error":{"param":"input","message":"bad input"}}`
	})
	c.PromptCache = true
	if _, err := c.Complete(WithSimpleRequest(t.Context()), nil, false); err == nil || calls != 1 {
		t.Fatalf("retried unrelated error: %v %d", err, calls)
	}
}
func TestSuppressAllSpeechHooks(t *testing.T) {
	ctx := WithTextDelta(t.Context(), func(string) { t.Fatal("private delta") })
	ctx = WithoutSpeech(WithTextDone(ctx, func() { t.Fatal("private done") }))
	if textDeltaFromContext(ctx) != nil || textDoneFromContext(ctx) != nil {
		t.Fatal("speech hook retained")
	}
}
