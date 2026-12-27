package main

import (
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func fakePanel(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	file := filepath.Join(t.TempDir(), "config.json")
	port := server.Listener.Addr().(*net.TCPAddr).Port
	if err := os.WriteFile(file, fmt.Appendf(nil, `{"port":%d}`, port), 0600); err != nil {
		t.Fatal(err)
	}
	return file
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
			input := fmt.Sprintf(`{"version":1,"text":%q,"source":"rule"}`, tc.text)
			got, err := run(tc.action, strings.NewReader(input), config)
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
			answer, err := run(tc.action, strings.NewReader(`{"version":1}`), config)
			if err != nil || !strings.Contains(answer, tc.want) || calls.Load() != 1 {
				t.Errorf("got %q, %v, calls %d", answer, err, calls.Load())
			}
		})
	}
}

func TestInvalidInputNeverReachesPlayer(t *testing.T) {
	config := fakePanel(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") })
	for _, text := range []string{"Ютуб включи", "Нечто другое", "Ютуб включить что-то", "Ютуб включи " + strings.Repeat("я", 501)} {
		answer, err := run("play", strings.NewReader(fmt.Sprintf(`{"version":1,"text":%q}`, text)), config)
		if err != nil || answer == "" {
			t.Fatal(answer, err)
		}
	}
	if _, err := run("unsupported", strings.NewReader(`{"version":1}`), config); err == nil {
		t.Error("unknown action")
	}
	if _, err := run("stop", strings.NewReader(`{"version":2}`), config); err == nil {
		t.Error("unknown protocol")
	}
	if err := os.WriteFile(config, []byte(`{"port":65536}`), 0600); err != nil {
		t.Fatal(err)
	}
	if answer, err := run("pause", strings.NewReader(`{"version":1}`), config); err != nil || !strings.Contains(answer, "порт") {
		t.Error(answer, err)
	}
}
