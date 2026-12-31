package bridge

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestEarlySpeech(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%v", cancel), func(t *testing.T) {
			const first = "Жил на свете маленький робот."
			const middle = "Однажды он решил полететь на далёкую планету."
			const last = "И у него получилось."
			const all = first + " " + middle + " " + last
			complete := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"commentary\"}}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Это служебный текст. Пропустить.\"}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"final_answer\"}}\n\n")
				fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", first+" Однажды ")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", "он решил полететь на далёкую планету. И ")
				w.(http.Flusher).Flush()
				select {
				case <-complete:
				case <-r.Context().Done():
					return
				}
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"у него получилось.\"}\n\n")
				fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%q}]}]}}\n\n", all)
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
			if err := n.Client(t.Context(), websocket.MessageBinary, soundInput("story")); err != nil {
				t.Fatal(err)
			}
			synth := func(want string) string {
				t.Helper()
				f := nextSoundFrame(t, up)
				if got := f.Client.GetEvent().GetTtsGenerate().GetText(); got != want {
					t.Fatalf("%s got %q want %q", f.Kind(), got, want)
				}
				return f.Client.GetEvent().GetHeader().GetMessageId()
			}
			id := synth(first)
			n.mu.Lock()
			ctx := n.listenTurn.ctx
			n.mu.Unlock()
			if cancel {
				n.Close()
				close(release)
				if len(up) > 0 || len(e.dialogue().View(ctx).Messages) > 0 {
					t.Fatal("continued cancelled request")
				}
				return
			}
			packet := []byte{0xf8, 0x12, 0x34, 0x56}
			feedSpeech(t, n, id, 76, false, packet)
			audio, starts, final, closed := 0, 0, 0, 0
			drain := func() {
				for len(down) > 0 {
					f := <-down
					switch f.Kind() {
					case "TtsSpeak":
						starts++
					case "opaque":
						if bytes.Contains(f.Raw, packet) {
							audio++
						}
					case "StreamControl":
						closed++
					}
					if r := f.Server.GetEvent().GetDeferredAliceResponse(); r.GetIsLast() {
						final++
						if r.GetBaseResponse().GetText() != all {
							t.Fatalf("final text %q", r.GetBaseResponse().GetText())
						}
					}
				}
			}
			drain()
			if starts != 1 || audio != 1 || final != 0 || closed != 0 {
				t.Fatalf("early audio %d starts %d final %d closes %d", audio, starts, final, closed)
			}
			close(release)
			feedSpeech(t, n, synth(middle), 90, true, packet)
			drain()
			if starts != 1 || audio != 2 || final != 0 || closed != 0 {
				t.Fatalf("second audio %d starts %d final %d closes %d", audio, starts, final, closed)
			}
			close(complete)
			feedSpeech(t, n, synth(last), 91, true, packet)
			drain()
			if starts != 1 || audio != 3 || final != 1 || closed != 1 {
				t.Fatalf("audio %d starts %d final %d closes %d", audio, starts, final, closed)
			}
			if h := e.dialogue().View(ctx).Messages; len(h) != 2 || h[1].Content != all {
				t.Fatalf("history=%+v", h)
			}
		})
	}
}
