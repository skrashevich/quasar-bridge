// Adapted from Artem-Babich/quasar-bridge, internal/ytmusic/client.go
// (Apache-2.0, see NOTICE). Only the local panel is used. Each invocation
// has one deadline. Redirects and oversized replies are rejected.
package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
)

type command struct {
	Action string `json:"action"`
	Query  string `json:"query,omitempty"`
}

type track struct {
	Title   string `json:"title"`
	Artists string `json:"artists"`
}

type state struct {
	LoggedIn bool    `json:"logged_in"`
	Announce bool    `json:"announce"`
	Status   string  `json:"status"`
	Queue    []track `json:"queue"`
	Index    int     `json:"index"`
}

func (s state) current() (track, bool) {
	if s.Index < 0 || s.Index >= len(s.Queue) {
		return track{}, false
	}
	return s.Queue[s.Index], true
}

func (s state) active() bool {
	return s.Status == "playing" || s.Status == "paused" || s.Status == "buffering"
}

type panelError struct {
	status  int
	message string
}

func (e *panelError) Error() string {
	return fmt.Sprintf("ytm-alice refused (%d)", e.status)
}

type login struct {
	Status  string `json:"status"`
	Code    string `json:"user_code"`
	URL     string `json:"verification_url"`
	Expires int64  `json:"expires_at"`
}
type panel struct {
	owned  *managedPlayer
	login  login
	last   state
	origin string
	client http.Client
}

func localPanel(port int) *panel {
	return &panel{
		origin: fmt.Sprintf("http://127.0.0.1:%d", port),
		client: http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (p *panel) current(ctx context.Context) (state, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.origin+"/api/state", nil)
	if err != nil {
		return state{}, err
	}
	return p.do(req)
}

func (p *panel) send(ctx context.Context, cmd command) (state, error) {
	body, err := json.Marshal(cmd)
	if err != nil {
		return state{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.origin+"/api/command", bytes.NewReader(body))
	if err != nil {
		return state{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", p.origin)
	req.Header.Set("X-Ytm-Client", "web")
	return p.doCommand(req, cmd.Action)
}

func (p *panel) do(req *http.Request) (state, error) { return p.doCommand(req, "") }
func (p *panel) doCommand(req *http.Request, action string) (state, error) {
	resp, err := p.client.Do(req)
	if err != nil {
		return state{}, err
	}
	defer resp.Body.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return state{}, errors.New("invalid ytm-alice reply size")
	}
	var r struct {
		State *state    `json:"state"`
		Login *login    `json:"tv_login"`
		Auth  *struct{} `json:"auth"`
		Error string    `json:"error"`
	}
	err = json.Unmarshal(data, &r)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || r.Error != "" {
		return state{}, &panelError{resp.StatusCode, r.Error}
	}
	if err == nil && action == "auth-logout" && r.Auth != nil {
		p.last.LoggedIn = false
		return p.last, nil
	}
	if err == nil && r.Login != nil && (action == "auth-tv-start" || action == "auth-tv-status" || action == "auth-tv-cancel") {
		p.login = *r.Login
		if r.State == nil {
			return p.last, nil
		}
	}
	if err != nil || r.State == nil {
		return state{}, errors.New("invalid ytm-alice reply")
	}
	p.last = *r.State
	return *r.State, nil
}
