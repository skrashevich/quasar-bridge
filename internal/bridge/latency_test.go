package bridge

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestAutoReasoningDialogue(t *testing.T) {
	got := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			t.Error(err)
		}
		got <- req.Reasoning.Effort
		fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Хорошо."}]}]}`)
	}))
	defer server.Close()
	e := &Engine{LLM: &llm.Client{API: "responses", BaseURL: server.URL, Model: "test"}, AutoReasoning: true}
	for _, tc := range []struct{ text, want string }{
		{"Сочини стих про космос", "none"},
		{"А теперь сочини стих про море", ""},
		{"Сравни два способа решения уравнения", ""},
		{"Придумай сказку про ежа", "none"},
	} {
		if _, err := e.Fallback(t.Context(), tc.text); err != nil {
			t.Fatal(err)
		}
		if effort := <-got; effort != tc.want {
			t.Errorf("%s: got %q want %q", tc.text, effort, tc.want)
		}
	}
}

func TestAdaptiveSpeechBoundaries(t *testing.T) {
	for _, tt := range []struct {
		text, want string
		slow       bool
	}{
		{"Это короткая фраза, но целиком она ещё лучше", "", true},
		{"За окном зажглись фонари, а дальше", "", false},
		{"За окном зажглись фонари, а дальше", "За окном зажглись фонари,", true},
		{"Сейчас за окном 12:30 по местному времени", "", true},
		{"Длина этой окружности равна 3,14 метра", "", true},
		{"Вчера в г. Москве появился снег", "", true},
		{"Это было в 2025 г. на юге", "", true},
		{"Встреча с А. С. Пушкиным", "", true},
		{"Дождись (вот такого, например, уточнения)", "", true},
		{"Конечно!", "Конечно!", false},
		{"Хорошо.", "Хорошо.", true},
		{"Снег падает тихо и очень медленно на покрытую льдом реку около старого дома", "Снег падает тихо и очень медленно на покрытую льдом реку", true},
	} {
		cut := sentenceCut(tt.text, true, tt.slow)
		got := ""
		if cut > 0 {
			got = strings.TrimSpace(tt.text[:cut])
		}
		if got != tt.want {
			t.Errorf("%q cut to %q, want %q", tt.text, got, tt.want)
		}
	}
}

// Hold response.completed until real audio has gone through the bridge.
// The timer must make progress even when no new SSE event is forthcoming.
func TestAdaptiveSSEBeforeCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, text, want string
		done             bool
	}{
		{"pause", "За окном зажглись фонари, а дальше", "За окном зажглись фонари,", false},
		{"short", "Да", "Да", true},
		{"punctuation", "Конечно!", "Конечно!", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finish := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", tc.text)
				if tc.done {
					fmt.Fprint(w, "data: {\"type\":\"response.output_text.done\"}\n\n")
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-finish:
				}
				fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%q}]}]}}\n\n", tc.text)
			}))
			t.Cleanup(srv.Close)
			e := &Engine{LLM: &llm.Client{API: "responses", BaseURL: srv.URL, Model: "test"}}
			cfg := DefaultRoutingConfig()
			cfg.Rules = nil
			cfg.DefaultRoute = "llm"
			if err := e.SetRouting(cfg); err != nil {
				t.Fatal(err)
			}
			n, up, down := soundSession(t, e)
			n.StreamingTTS = true
			if err := n.Client(t.Context(), websocket.MessageBinary, soundInput(tc.name)); err != nil {
				t.Fatal(err)
			}
			first := nextSoundFrame(t, up).Client.GetEvent()
			if got := first.GetTtsGenerate().GetText(); got != tc.want {
				t.Fatalf("first %q", got)
			}
			packet := []byte{0xf8, 0x12, 0x34, 0x56}
			feedSpeech(t, n, first.GetHeader().GetMessageId(), 76, false, packet)
			close(finish)
			if tc.name == "pause" {
				last := nextSoundFrame(t, up).Client.GetEvent()
				if got := last.GetTtsGenerate().GetText(); got != "а дальше" {
					t.Fatalf("tail %q", got)
				}
				feedSpeech(t, n, last.GetHeader().GetMessageId(), 77, true, packet)
			}
			deadline := time.After(2 * time.Second)
			final := 0
			for {
				select {
				case f := <-down:
					if f.Server.GetEvent().GetDeferredAliceResponse().GetIsLast() {
						final++
					}
					if f.Kind() == "StreamControl" {
						if len(up) > 0 || final != 1 {
							t.Fatalf("extra synthesis or missing final: up=%d final=%d", len(up), final)
						}
						return
					}
				case <-deadline:
					t.Fatal("stream not closed")
				}
			}
		})
	}
}
