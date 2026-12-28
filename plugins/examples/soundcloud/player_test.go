package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func fixturePlayer(t *testing.T) *player {
	t.Helper()
	hc := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tracks":
			if r.Header.Get("Authorization") != "OAuth private-test-token" {
				t.Error("missing authorization")
			}
			if r.URL.Query().Get("q") == "missing" {
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprint(w, `[{"id":1,"title":"First","duration":60000,"user":{"username":"Demo"}},
			  {"id":2,"title":"Blocked","duration":65000},
			  {"id":3,"title":"Last","duration":120000}]`)
		case "/tracks/soundcloud:tracks:2/streams":
			http.NotFound(w, r)
		case "/tracks/soundcloud:tracks:1/streams", "/tracks/soundcloud:tracks:3/streams":
			fmt.Fprint(w, `{"hls_aac_160_url":"https://demo.sndcdn.com/song.m3u8?lease=private-url"}`)
		case "/song.m3u8":
			if r.Header.Get("Authorization") != "" || r.URL.Query().Get("lease") != "private-url" {
				t.Error("bad relay headers")
			}
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:5,\npart.aac\n#EXT-X-ENDLIST\n")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	// Preserve the original response origin when resolving relative HLS links.
	hc.Transport = relayFixtureTransport{hc.Transport.(fixtureTransport).base}
	p, closeServer, err := start(Config{AccessToken: "private-test-token"}, hc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeServer)
	return p
}
func act(t *testing.T, p *player, method, value string) response {
	t.Helper()
	r := request{Method: method}
	r.Player.Available = true
	switch method {
	case "media":
		r.Args.Action = value
	case "playback.event":
		r.Event = value
	default:
		r.Text = value
	}
	return p.handle(t.Context(), r)
}

func TestSearchSelectRelayAndMedia(t *testing.T) {
	p := fixturePlayer(t)
	find := act(t, p, "find", "Саундклауд найди demo")
	if !strings.Contains(find.Message, "1. Demo — First") || find.Playback != nil || find.Status["connected"] != false {
		t.Fatal(find)
	}
	res := act(t, p, "select", "Саундклауд номер 1")
	if res.Playback == nil || res.Playback.Title != "First" || res.Status["connected"] != true {
		t.Fatal(res)
	}
	raw, _ := json.Marshal(res)
	if bytes.Contains(raw, []byte("private-")) || bytes.Contains(raw, []byte("sndcdn")) {
		t.Fatal("credential in plugin response")
	}
	out, err := http.Get(res.Playback.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Body.Close()
	data, err := io.ReadAll(out.Body)
	if err != nil || out.StatusCode != 200 || !bytes.Contains(data, []byte("http://127.0.0.1:")) || bytes.Contains(data, []byte("sndcdn")) {
		t.Fatal(out.StatusCode, string(data), err)
	}
	if r := act(t, p, "play", "Саундклауд включи missing"); r.Playback != nil || p.queue[p.index].Title != "First" {
		t.Fatal("lost queue", r)
	}
	pause := request{Method: "media"}
	pause.Player.Available = true
	pause.Player.Offset = new(int64(17000))
	pause.Args.Action = "pause"
	if r := p.handle(t.Context(), pause); r.Playback == nil || r.Playback.Command != "pause" || r.Status["playback_state"] != "paused" {
		t.Fatal(r)
	}
	if r := act(t, p, "playback.event", "finished"); r.Playback != nil {
		t.Fatal("continued a paused track")
	}
	if r := act(t, p, "media", "resume"); r.Playback == nil || r.Playback.Offset != 17000 {
		t.Fatal(r)
	}
	if r := act(t, p, "media", "next"); r.Playback == nil || r.Playback.Title != "Last" {
		t.Fatal(r)
	}
	if r := act(t, p, "media", "previous"); r.Playback == nil || r.Playback.Title != "First" {
		t.Fatal(r)
	}
	if r := act(t, p, "control", "Саундклауд перемотай на 23 секунды"); r.Playback == nil || r.Playback.Offset != 23000 {
		t.Fatal(r)
	}
	if r := act(t, p, "media", "stop"); r.Playback == nil || r.Playback.Command != "stop" || r.Status["connected"] != false {
		t.Fatal(r)
	}
}
func TestTrackLifecycle(t *testing.T) {
	p := fixturePlayer(t)
	req := request{Method: "play", Text: "Мой плеер demo"}
	req.Context.Prefix = "мой плеер"
	req.Player.Available = true
	if r := p.handle(t.Context(), req); r.Playback == nil || r.Playback.Title != "First" {
		t.Fatal(r)
	}
	act(t, p, "media", "repeat_one")
	if r := act(t, p, "playback.event", "finished"); r.Playback == nil || r.Playback.Title != "First" {
		t.Fatal(r)
	}
	act(t, p, "media", "repeat_off")
	event := request{Method: "playback.event", Event: "stopped"}
	event.Player.Available = true
	event.Player.Offset = new(int64(59990))
	if r := p.handle(t.Context(), event); r.Playback == nil || r.Playback.Title != "Last" {
		t.Fatal(r)
	}
	event.Player.Offset = new(int64(1000))
	if r := p.handle(t.Context(), event); r.Playback != nil || r.Status["connected"] != false {
		t.Fatal("advanced after interruption", r)
	}
	act(t, p, "play", "Саундклауд включи demo")
	if r := act(t, p, "playback.event", "failed"); r.Playback == nil || r.Playback.Title != "Last" {
		t.Fatal(r)
	}
	event.Player.Replaced = true
	event.Event = "finished"
	if r := p.handle(t.Context(), event); r.Playback != nil || r.Status["connected"] != false {
		t.Fatal("advanced over another player", r)
	}
}

func TestServiceWithoutAccountOrSpeaker(t *testing.T) {
	hc := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected network request")
		http.NotFound(w, r)
	})
	var out bytes.Buffer
	in := `{"method":"start","config":{"api":"auto","queue_limit":10}}
{"method":"status"}
{"method":"play","args":{"query":"demo"}}
{"method":"library"}
{"method":"stop"}
`
	if err := serve(strings.NewReader(in), &out, hc); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 || !strings.Contains(lines[1], `"api":"web"`) || !strings.Contains(lines[2], "подключённая колонка") || !strings.Contains(lines[3], "токен") || !strings.Contains(lines[4], `"state":"stopped"`) {
		t.Fatal(lines)
	}
	for _, bad := range []string{"http://user:demo@example.invalid:1234", "socks5://user:demo@example.invalid"} {
		if _, _, err := start(Config{ProxyURL: bad}, nil); err == nil || strings.Contains(err.Error(), "demo") {
			t.Fatal(err)
		}
	}
}
