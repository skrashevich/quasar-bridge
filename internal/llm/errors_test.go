package llm

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func attrsMap(attrs []any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(attrs); i += 2 {
		m[attrs[i].(string)] = attrs[i+1]
	}
	return m
}

func TestErrorLogAttrsCarriesHTTPDetails(t *testing.T) {
	err := &HTTPError{StatusCode: 429, Parameter: "max_tokens", Body: `{"error":{"message":"rate limited"}}`}
	attrs := attrsMap(ErrorLogAttrs(err, true))
	if attrs["http_status"] != 429 || attrs["http_parameter"] != "max_tokens" || attrs["http_body"] != `{"error":{"message":"rate limited"}}` || attrs["http_body_truncated"] != false {
		t.Fatalf("attributes=%v", attrs)
	}
	without := attrsMap(ErrorLogAttrs(err, false))
	if _, ok := without["http_body"]; ok {
		t.Fatalf("body included without opt-in: %v", without)
	}
	wrapped := fmt.Errorf("stage: %w", err)
	if attrsMap(ErrorLogAttrs(wrapped, true))["http_status"] != 429 {
		t.Fatal("wrapped HTTP error not detected")
	}
	if got := ErrorLogAttrs(errors.New("LLM returned no answer"), true); got != nil {
		t.Fatalf("non-HTTP error produced attributes: %v", got)
	}
	if got := attrsMap(ErrorLogAttrs(&HTTPError{StatusCode: 500}, true)); len(got) != 1 || got["http_status"] != 500 {
		t.Fatalf("empty body produced attributes: %v", got)
	}
}

func TestClipErrorBodyBoundsAndKeepsRunes(t *testing.T) {
	short := "provider message"
	if got, truncated := ClipErrorBody(short); got != short || truncated {
		t.Fatalf("short body modified: %q %v", got, truncated)
	}
	long := strings.Repeat("я", maxErrorBodyChars+500)
	got, truncated := ClipErrorBody(long)
	if !truncated || !utf8.ValidString(got) || utf8.RuneCountInString(strings.SplitN(got, "\n", 2)[0]) != maxErrorBodyChars {
		t.Fatalf("long body clipped incorrectly: truncated=%v valid=%v", truncated, utf8.ValidString(got))
	}
	if !strings.Contains(got, "truncated at 2000 characters") {
		t.Fatalf("truncation marker missing: %q", got[len(got)-80:])
	}
}

func TestTransportFailureStaysRedacted(t *testing.T) {
	endpoint := "https://llm.example.invalid/private-endpoint"
	c := Client{BaseURL: endpoint, HTTP: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("dial tcp 203.0.113.5:8080: connect: connection refused") })}}
	_, err := c.Complete(t.Context(), nil, false)
	if err == nil || err.Error() != "LLM transport failed" {
		t.Fatalf("error=%v", err)
	}
	if strings.Contains(err.Error(), endpoint) || strings.Contains(err.Error(), "203.0.113.5") {
		t.Fatalf("endpoint leaked in error: %v", err)
	}
	failure, ok := err.(*transportFailure)
	if !ok || !strings.Contains(failure.cause.Error(), "connection refused") {
		t.Fatalf("raw cause not preserved for explicit diagnostics: %v", err)
	}
}

func TestClientLogsDetailedFailuresOnlyWhenEnabled(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"model is overloaded"}}`)
	}))
	defer s.Close()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	c := Client{BaseURL: s.URL + "/v1", Model: "fixture-model"}
	if _, err := c.Complete(t.Context(), nil, false); err == nil || err.Error() != "LLM returned HTTP 500" {
		t.Fatalf("error=%v", err)
	}
	if strings.Contains(buf.String(), "llm_request_failed") {
		t.Fatalf("failure logged without opt-in: %s", buf.String())
	}
	buf.Reset()
	c.ErrorLog = true
	if _, err := c.Complete(t.Context(), nil, false); err == nil {
		t.Fatal("error expected")
	}
	var record map[string]any
	if json.Unmarshal(buf.Bytes(), &record) != nil || record["msg"] != "llm_request_failed" {
		t.Fatalf("detailed record missing: %s", buf.String())
	}
	if record["http_status"] != float64(500) || record["model"] != "fixture-model" || record["endpoint"] != "/chat/completions" {
		t.Fatalf("record fields wrong: %v", record)
	}
	if body, _ := record["http_body"].(string); !strings.Contains(body, "model is overloaded") {
		t.Fatalf("provider body missing from record: %v", record)
	}
}

func TestClientLogsTransportCauseOnlyWhenEnabled(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	c := Client{BaseURL: "https://llm.example.invalid/v1", Model: "fixture-model", ErrorLog: true,
		HTTP: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connect: connection refused") })}}
	if _, err := c.Complete(t.Context(), nil, false); err == nil || err.Error() != "LLM transport failed" {
		t.Fatalf("error=%v", err)
	}
	var record map[string]any
	if json.Unmarshal(buf.Bytes(), &record) != nil || record["msg"] != "llm_request_failed" {
		t.Fatalf("transport record missing: %s", buf.String())
	}
	if cause, _ := record["transport_error"].(string); !strings.Contains(cause, "connect: connection refused") {
		t.Fatalf("transport cause missing from record: %v", record)
	}
	if strings.Contains(record["error"].(string), "llm.example.invalid") {
		t.Fatalf("endpoint leaked into safe error string: %v", record)
	}
}
