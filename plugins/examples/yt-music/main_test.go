package main

import (
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func fakePanel(t *testing.T, handler http.HandlerFunc) *panel {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return localPanel(server.Listener.Addr().(*net.TCPAddr).Port)
}

const playing = `{"state":{"status":"playing","index":0,"queue":[{"title":"Тест","artists":"Группа"}]}}`

func TestActions(t *testing.T) {
	for _, tc := range []struct {
		action, text string
		read         bool
		post         command
		answer       string
	}{
		{"play", "Ютуб включи Вечерний джаз", false, command{"play", "Вечерний джаз"}, "Включаю Группа — Тест."},
		{"play", "YouTube поставь Тест & №2!", false, command{"play", "Тест & №2"}, "Включаю Группа — Тест."},
		{"likes", "", false, command{"play", "мои лайки"}, "Включаю Группа — Тест."},
		{"recommendations", "", false, command{Action: "recommendations"}, "Включаю Группа — Тест."},
		{"what", "", true, command{}, "Сейчас играет Группа — Тест."},
		{"pause", "", false, command{Action: "pause"}, "Хорошо."},
		{"stop", "", false, command{Action: "stop"}, "Хорошо."},
		{"resume", "", true, command{Action: "resume"}, "Хорошо."},
		{"restart", "", true, command{Action: "seek"}, "Хорошо."},
		{"next", "", true, command{Action: "next"}, "Хорошо."},
		{"previous", "", true, command{Action: "previous"}, "Хорошо."},
	} {
		t.Run(tc.action, func(t *testing.T) {
			var gets, posts atomic.Int32
			config := fakePanel(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.RequestURI() {
				case "GET /api/state":
					gets.Add(1)
				case "POST /api/command":
					posts.Add(1)
					if r.Header.Get("Origin") != "http://"+r.Host || r.Header.Get("X-Ytm-Client") != "web" || r.Header.Get("Content-Type") != "application/json" {
						t.Error("missing panel headers")
					}
					var cmd command
					if err := json.UnmarshalRead(r.Body, &cmd, json.RejectUnknownMembers(true)); err != nil || cmd != tc.post {
						t.Errorf("command = %+v, %v", cmd, err)
					}
				default:
					t.Error("unexpected request")
				}
				fmt.Fprint(w, playing)
			})
			got, err := config.execute(tc.action, tc.text, "")
			if err != nil || got != tc.answer || (gets.Load() > 0) != tc.read || gets.Load() > 1 || (posts.Load() > 0) != (tc.post.Action != "") || posts.Load() > 1 {
				t.Fatalf("reply %q, %v, GET %d POST %d", got, err, gets.Load(), posts.Load())
			}
		})
	}
}

func TestPlayerFailures(t *testing.T) {
	for _, tc := range []struct {
		action     string
		status     int
		body, want string
	}{
		{"what", 200, `{"state":{"status":"paused","queue":[{"title":"Демо"}]}}`, "На паузе — Демо."},
		{"what", 200, `{"state":{"status":"playing","index":-1}}`, "Название неизвестно"},
		{"resume", 200, `{"state":{}}`, "Нечего продолжать"},
		{"next", 200, `{"state":{}}`, "ничего не играет"},
		{"pause", 429, "", "ограничил"},
		{"likes", 400, `{"error":"Вход в YouTube"}`, "Войдите"},
		{"next", 503, `{"error":"внутреннее сообщение"}`, "не отвечает"},
		{"what", 200, `{}`, "не отвечает"},
		{"what", 200, playing + strings.Repeat(" ", 1<<20), "не отвечает"},
		{"what", 302, playing, "отклонил"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			var calls atomic.Int32
			config := fakePanel(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/redirect")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			answer, err := config.execute(tc.action, "", "")
			if err != nil || !strings.Contains(answer, tc.want) || calls.Load() != 1 {
				t.Errorf("got %q, %v, calls %d", answer, err, calls.Load())
			}
		})
	}
}

func TestInvalidInputNeverReachesPlayer(t *testing.T) {
	config := fakePanel(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") })
	for _, text := range []string{"Ютуб включи", "Нечто другое", "Ютуб включить что-то", "Ютуб включи " + strings.Repeat("я", 501)} {
		answer, err := config.execute("play", text, "")
		if err != nil || answer == "" {
			t.Fatal(answer, err)
		}
	}
	if _, err := config.execute("unsupported", "", ""); err == nil {
		t.Error("unknown action")
	}
}

func TestServiceSession(t *testing.T) {
	var posts atomic.Int32
	p := fakePanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/state":
		case "POST /api/command":
			expected := []command{{Action: "play", Query: "Новый трек"}, {Action: "pause"}, {Action: "stop"}}
			var cmd command
			n := int(posts.Add(1)) - 1
			if err := json.UnmarshalRead(r.Body, &cmd); err != nil || n >= len(expected) || cmd != expected[n] {
				t.Error(n, cmd, err)
			}
		default:
			t.Error(r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"state":{"status":"paused","index":0,"queue":[{"title":"Тест"},{"title":"Дальше"}]}}`)
	})
	input := fmt.Sprintf(`{"method":"start","config":{"port":%s}}
{"method":"play","text":"Сыграй мне Новый трек","context":{"prefix":"сыграй мне"}}
{"method":"status"}
{"method":"queue"}
{"method":"media","args":{"action":"pause"}}
{"method":"halt"}
{"method":"stop"}
`, strings.TrimPrefix(p.origin, "http://127.0.0.1:"))
	var out strings.Builder
	if err := serve(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 || posts.Load() != 3 {
		t.Fatal(lines, posts.Load())
	}
	for i, line := range lines {
		var res response
		if err := json.Unmarshal([]byte(line), &res); err != nil || res.Error != "" {
			t.Fatal(i, res, err)
		}
		if (res.Status["state"] == "stopped") != (i == 6) {
			t.Fatal(i, res)
		}
		if i == 2 && (res.Status["playback_state"] != "paused" || res.Status["connected"] != true || res.Status["position"] != "1 из 2") {
			t.Fatal(res)
		}
		if i == 3 && !strings.Contains(res.Message, "Дальше") {
			t.Fatal(res)
		}
	}
}
