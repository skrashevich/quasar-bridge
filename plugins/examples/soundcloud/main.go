// SoundCloud is a standalone stdio service for Quasar Bridge.
// The catalog, account and relay clients are adapted from cdx/soundcloud-provider.
package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

type request struct {
	Method string `json:"method"`
	Text   string `json:"text"`
	Event  string `json:"event"`
	Config Config `json:"config"`
	Player struct {
		Available bool   `json:"available"`
		Replaced  bool   `json:"replaced"`
		Offset    *int64 `json:"offset_ms"`
	} `json:"player"`
	Context struct {
		Prefix string `json:"prefix"`
	} `json:"context"`
	Args struct {
		Query  string `json:"query"`
		Action string `json:"action"`
		Number int    `json:"number"`
	} `json:"args"`
}
type response struct {
	Status   map[string]any `json:"status"`
	Message  string         `json:"message,omitempty"`
	Result   any            `json:"result,omitempty"`
	Playback *playback      `json:"playback,omitempty"`
	Error    string         `json:"error,omitempty"`
}
type playback struct {
	URL      string `json:"url,omitempty"`
	Title    string `json:"title,omitempty"`
	Subtitle string `json:"subtitle,omitempty"`
	Artwork  string `json:"artwork_url,omitempty"`
	Duration int64  `json:"duration_ms,omitzero"`
	Offset   int64  `json:"offset_ms,omitzero"`
	Command  string `json:"command,omitempty"`
}

func main() {
	if serve(os.Stdin, os.Stdout, nil) != nil {
		os.Exit(1)
	}
}

// Listen only on the speaker itself. Signed upstream URLs and authorization
// headers are never sent over stdio or stored in the working directory.
func start(cfg Config, hc *http.Client) (*player, func(), error) {
	cfg.Defaults()
	if cfg.QueueLimit < 1 || cfg.QueueLimit > 100 {
		return nil, nil, errors.New("Укажите размер очереди от 1 до 100.")
	}
	if hc == nil {
		var err error
		hc, err = NewHTTPClient(cfg.ProxyURL)
		if err != nil {
			return nil, nil, errors.New("Проверьте адрес SOCKS5 в настройках SoundCloud.")
		}
	}
	c, err := NewClient(cfg, hc)
	if err != nil {
		return nil, nil, errors.New("Проверьте режим API и настройки доступа SoundCloud.")
	}
	if c.mode == "official" && !c.authorizedUser() && (cfg.ClientID == "" || cfg.ClientSecret == "") {
		return nil, nil, errors.New("Для официального API укажите OAuth-токен или данные приложения.")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, errors.New("Не удалось открыть локальный порт SoundCloud.")
	}
	relay, err := NewRelay("http://"+l.Addr().String(), hc)
	if err != nil {
		l.Close()
		return nil, nil, err
	}
	srv := &http.Server{Handler: relay, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go srv.Serve(l)
	closeServer := func() { srv.Close(); hc.CloseIdleConnections() }
	return &player{client: c, relay: relay, state: "stopped", repeat: "off"}, closeServer, nil
}

func serve(in io.Reader, out io.Writer, hc *http.Client) error {
	var p *player
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		var req request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			return err
		}
		res := response{Status: map[string]any{"state": "stopped"}}
		switch req.Method {
		case "stop":
			res.Message = "Служба SoundCloud остановлена."
		case "start":
			if p == nil {
				next, closeServer, err := start(req.Config, hc)
				if err != nil {
					res.Error = err.Error()
					break
				}
				defer closeServer()
				p = next
			}
			res.Status = p.status()
			res.Message = "Служба SoundCloud запущена."
		default:
			if p == nil {
				return errors.New("start required")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			res = p.handle(ctx, req)
			cancel()
		}
		data, err := json.Marshal(res)
		if err != nil {
			return err
		}
		if _, err := out.Write(append(data, '\n')); err != nil {
			return err
		}
		if res.Status["state"] == "stopped" {
			return nil
		}
	}
	return sc.Err()
}

func (req request) query() string {
	if q := strings.TrimSpace(req.Args.Query); q != "" {
		return q
	}
	words := strings.Fields(req.Text)
	if n := len(strings.Fields(req.Context.Prefix)); n > 0 && n <= len(words) {
		return strings.Trim(strings.Join(words[n:], " "), " «»?!")
	}
	return ""
}

// Bindings decide which operation is allowed. A query passed to a read-only
// search must never turn into an account mutation or start audio.
func (req request) command() providerCommand {
	c := parseProviderCommand(req.Text)
	switch req.Method {
	case "play", "find", "personal":
		query := req.query()
		if query != "" {
			if req.Method == "personal" {
				return providerCommand{action: "personal_playlist", query: query}
			}
			c = parseProviderCommand("SoundCloud включи " + query)
		}
		if req.Method == "personal" && c.action != "personal_playlist" {
			return providerCommand{}
		}
		if req.Method == "find" && c.action != "search" && c.action != "resolve" {
			return providerCommand{}
		}
		switch c.action {
		case "resolve", "search", "personal_playlist", "likes", "uploads", "related", "select":
			c.find = req.Method == "find"
			return c
		}
	case "select":
		if req.Text == "" && req.Args.Number > 0 {
			return providerCommand{action: "select", number: req.Args.Number}
		}
		if query := req.query(); query != "" {
			c = parseProviderCommand(query)
		}
		if c.action == "select" {
			return c
		}
	case "media", "control":
		if req.Args.Action != "" {
			c = providerCommand{action: req.Args.Action}
		}
		switch c.action {
		case "pause", "resume", "stop", "previous", "next", "restart", "repeat_one", "repeat_all", "repeat_off", "shuffle_on", "shuffle_off", "seek":
			return c
		}
	case "favorite":
		if req.Text == "" && req.Args.Action != "" {
			c.action = req.Args.Action
		}
		if c.action == "like" || c.action == "unlike" {
			return c
		}
	case "what", "queue", "likes", "uploads", "library", "related":
		return providerCommand{action: req.Method}
	}
	return providerCommand{}
}
