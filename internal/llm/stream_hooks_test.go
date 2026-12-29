package llm

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

func TestStreamWebSearchStartAndTelemetry(t *testing.T) {
	var wsStarts atomic.Int32
	var deltas strings.Builder
	var doneCalls int
	var gotTelemetry ResponseTelemetry
	var gotTelemetryCalls int

	c := chatGPTFixtureClient(t, func(r *http.Request) string {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("Accept-Encoding = %q, want identity", r.Header.Get("Accept-Encoding"))
		}
		return strings.Join([]string{
			`data: {"type":"response.created","response":{"id":"r1","status":"in_progress"}}`,
			``,
			`data: {"type":"response.web_search_call.in_progress","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.web_search_call.searching","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.web_search_call.completed","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.web_search_call.in_progress","item_id":"ws_2","output_index":1}`,
			``,
			`data: {"type":"response.web_search_call.completed","item_id":"ws_2","output_index":1}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"Курс "}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"90 рублей."}`,
			``,
			`data: {"type":"response.output_text.done","text":"Курс 90 рублей."}`,
			``,
			`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1420,"input_tokens_details":{"cached_tokens":1024,"cache_write_tokens":128}},"output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Курс 90 рублей."}]}]}}`,
			``,
		}, "\n")
	})

	ctx := WithTextDelta(t.Context(), func(d string) { deltas.WriteString(d) })
	ctx = WithTextDone(ctx, func() { doneCalls++ })
	ctx = WithWebSearchStart(ctx, func() { wsStarts.Add(1) })
	ctx = WithResponseTelemetry(ctx, func(tm ResponseTelemetry) {
		gotTelemetry = tm
		gotTelemetryCalls++
	})

	if webSearchStartFromContext(ctx) == nil || responseTelemetryFromContext(ctx) == nil {
		t.Fatal("test helper accessors returned nil")
	}

	ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "курс доллара"}}, false)
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if ans != "Курс 90 рублей." || deltas.String() != "Курс 90 рублей." || doneCalls != 1 {
		t.Fatalf("ans=%q deltas=%q doneCalls=%d", ans, deltas.String(), doneCalls)
	}
	if wsStarts.Load() != 1 {
		t.Fatalf("web search start fired %d times, want 1", wsStarts.Load())
	}
	if gotTelemetryCalls != 1 || gotTelemetry.InputTokens != 1420 || !gotTelemetry.CacheReported || !gotTelemetry.CacheWriteReported || gotTelemetry.CacheWriteTokens != 128 || gotTelemetry.CachedTokens != 1024 || gotTelemetry.WebSearchCalls != 2 || gotTelemetry.WebSearchMS < 0 {
		t.Fatalf("unexpected telemetry: calls=%d %+v", gotTelemetryCalls, gotTelemetry)
	}
}

func TestResponsesStreamingAndAcceptEncodingIdentity(t *testing.T) {
	var deltas strings.Builder
	var wsStartCount int
	var tm ResponseTelemetry

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", r.Header.Get("Accept"))
		}
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("Accept-Encoding = %q, want identity", r.Header.Get("Accept-Encoding"))
		}
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body["stream"] != true {
			t.Errorf("stream = %v, want true", body["stream"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"type":"response.web_search_call.searching","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.web_search_call.completed","item_id":"ws_1","output_index":0}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"Готово."}`,
			``,
			`data: {"type":"response.output_text.done","text":"Готово."}`,
			``,
			`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":500,"input_tokens_details":{"cached_tokens":256}},"output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Готово."}]}]}}`,
			``,
		}, "\n"))
	}))
	defer s.Close()

	c := Client{API: "responses", BaseURL: s.URL, Model: "fixture-model", APIKey: "fixture-key"}
	ctx := WithTextDelta(t.Context(), func(d string) { deltas.WriteString(d) })
	ctx = WithWebSearchStart(ctx, func() { wsStartCount++ })
	ctx = WithResponseTelemetry(ctx, func(got ResponseTelemetry) { tm = got })

	ans, err := c.Complete(ctx, []Message{{Role: "user", Content: "тест"}}, false)
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if ans != "Готово." || deltas.String() != "Готово." || wsStartCount != 1 || tm.WebSearchCalls != 1 || tm.CachedTokens != 256 {
		t.Fatalf("ans=%q deltas=%q ws=%d tm=%+v", ans, deltas.String(), wsStartCount, tm)
	}
}

func TestResponsesReasoningEncryptedContentOnlyWithTools(t *testing.T) {
	checkInclude := func(t *testing.T, effort string, tools []Tool, wantInclude bool) {
		t.Helper()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.UnmarshalRead(r.Body, &body); err != nil {
				t.Fatal(err)
			}
			_, hasInclude := body["include"]
			if hasInclude != wantInclude {
				t.Errorf("effort=%q tools=%d: hasInclude=%v want %v (body=%v)", effort, len(tools), hasInclude, wantInclude, body)
			}
			_, _ = w.Write([]byte(responseAnswer))
		}))
		defer s.Close()
		c := Client{API: "responses", BaseURL: s.URL, Model: "fixture", ReasoningEffort: effort}
		if _, err := c.Chat(t.Context(), []Message{{Role: "user", Content: "hi"}}, tools); err != nil {
			t.Fatal(err)
		}
	}
	tool := []Tool{{Type: "function", Function: Function{Name: "ping", Parameters: map[string]any{"type": "object"}}}}
	checkInclude(t, "low", nil, false)
	checkInclude(t, "", nil, false)
	checkInclude(t, "none", tool, false)
	checkInclude(t, "low", tool, true)
	checkInclude(t, "", tool, true)
}

func TestClientTransientHTTP2ErrorsRetryImmediately(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"goaway", http2.GoAwayError{ErrCode: http2.ErrCodeNo}},
		{"stream_error", http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal}},
		{"conn_closed", errors.New("http2: client conn is closed")},
		{"conn_not_usable", errors.New("http2: client conn not usable")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			c := Client{
				API: "chatgpt", Model: "fixture",
				AccessToken: func(context.Context) (string, error) { return "tok", nil },
				HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
					if attempts.Add(1) == 1 {
						return nil, tc.err
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(completedEvent(responseAnswer))),
					}, nil
				})},
			}
			start := time.Now()
			ans, err := c.Complete(t.Context(), []Message{{Role: "user", Content: "ping"}}, false)
			if err != nil || ans != "Ответ" {
				t.Fatalf("ans=%q err=%v", ans, err)
			}
			if attempts.Load() != 2 {
				t.Fatalf("attempts = %d, want 2", attempts.Load())
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("retry was not immediate: %v", time.Since(start))
			}
		})
	}
}

func TestCacheCountersAbsentVsZero(t *testing.T) {
	for _, tc := range []struct {
		details  string
		reported bool
	}{
		{"{}", false}, {`{"cached_tokens":null,"cache_write_tokens":null}`, false},
		{`{"cached_tokens":0,"cache_write_tokens":0}`, true},
	} {
		var got ResponseTelemetry
		body := `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":2048,"input_tokens_details":` + tc.details + `},"output":[]}}` + "\n\n"
		_, err := readResponseStreamWithHooks(strings.NewReader(body), streamHooks{onTelemetry: func(m ResponseTelemetry) { got = m }})
		if err != nil || got.InputTokens != 2048 || got.CacheReported != tc.reported || got.CacheWriteReported != tc.reported || got.CachedTokens != 0 || got.CacheWriteTokens != 0 {
			t.Fatalf("details %s: %+v %v", tc.details, got, err)
		}
	}
}
