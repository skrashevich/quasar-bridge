package main

import (
	"context"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestWarmupTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c := &http.Client{Transport: chatGPTTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.Method != "HEAD" || req.URL.String() != "https://api.openai.com/v1/models" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Body != nil {
				t.Error("unexpected request")
			}
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}
		warm := chatGPTWarmup(c)
		for range 10 {
			warm(t.Context())
		}
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("calls=%d", calls)
		}
		time.Sleep(time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		warm(ctx)
		synctest.Wait()
		if calls != 1 {
			t.Fatal("canceled warmup")
		}
		warm(t.Context())
		synctest.Wait()
		if calls != 2 {
			t.Fatal("warmup stuck")
		}
	})
}
func TestLatencySettings(t *testing.T) {
	panel := configurationFixture(t, `{"llm_api":"chatgpt","llm_model":"m"}`)
	if panel.active.LLMConnectionWarmup || panel.active.LLMPromptCache || panel.active.LLMReasoningEffort != "" {
		t.Fatal("existing setup changed")
	}
	changes := map[string]jsontext.Value{
		"llm_reasoning_effort":  jsontext.Value(`"auto"`),
		"llm_connection_warmup": jsontext.Value("true"),
		"llm_prompt_cache":      jsontext.Value("true"),
		"streaming_tts":         jsontext.Value("true"),
	}
	value, err := panel.Set(t.Context(), changes)
	if err != nil {
		t.Fatal(err)
	}
	result := value.(configurationResult)
	if !result.RestartRequired || len(result.Pending) != len(changes) {
		t.Fatalf("pending settings=%v", result.Pending)
	}
	cfg, err := readConfig(panel.path)
	if err != nil {
		t.Fatal(err)
	}
	client := newLLMClient(cfg, "")
	if !cfg.LLMConnectionWarmup || !client.PromptCache || cfg.LLMReasoningEffort != "auto" || client.ReasoningEffort != "" {
		t.Fatal("auto must never be sent as provider effort")
	}
}

func TestWarmupReusesTLSForGeneration(t *testing.T) {
	clients := make(chan string, 2)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clients <- r.RemoteAddr
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}

`)
	}))
	defer srv.Close()
	address, _ := url.Parse(srv.URL)
	transport := srv.Client().Transport
	ready := make(chan struct{})
	hc := &http.Client{Transport: chatGPTTransport(func(r *http.Request) (*http.Response, error) {
		local := r.Clone(r.Context())
		local.URL.Host = address.Host
		resp, err := transport.RoundTrip(local)
		if r.Method == http.MethodHead {
			close(ready)
		}
		return resp, err
	})}
	chatGPTWarmup(hc)(t.Context())
	select {
	case <-ready:
	case <-time.After(4 * time.Second):
		t.Fatal("warmup timeout")
	}
	client := &llm.Client{API: "chatgpt", HTTP: hc, Model: "test", AccessToken: func(context.Context) (string, error) { return "test", nil }}
	if got, err := client.Complete(llm.WithTraceTag(t.Context(), "test"), nil, false); err != nil || got != "ok" {
		t.Fatalf("response=%q err=%v", got, err)
	}
	if len(clients) != 2 || <-clients != <-clients {
		t.Fatal("generation did not reuse the TLS connection")
	}
}
