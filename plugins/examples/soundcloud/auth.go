package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type tokenData struct {
	Access    string    `json:"access_token"`
	Refresh   string    `json:"refresh_token,omitempty"`
	ExpiresIn int64     `json:"expires_in,omitzero"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

func (c *Client) accessToken(ctx context.Context, force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.token != "" && (c.expires.IsZero() || time.Until(c.expires) > 30*time.Second) {
		return c.token, nil
	}
	values := url.Values{}
	if c.refresh != "" {
		values.Set("grant_type", "refresh_token")
		values.Set("refresh_token", c.refresh)
	} else if c.userAuth {
		// A user principal cannot be renewed with an application grant. In
		// particular, personal operations must never retry using app credentials.
		return "", ErrAuthorization
	} else if c.cfg.ClientID != "" && c.cfg.ClientSecret != "" {
		values.Set("grant_type", "client_credentials")
	} else {
		return "", errors.New("SoundCloud: нужны OAuth token или client_id и client_secret")
	}
	values.Set("client_id", c.cfg.ClientID)
	values.Set("client_secret", c.cfg.ClientSecret)
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, "https://secure.soundcloud.com/oauth/token", strings.NewReader(values.Encode()))
	if e != nil {
		return "", errors.New("soundcloud: invalid authorization request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c.cfg.ClientID != "" && c.cfg.ClientSecret != "" {
		req.SetBasicAuth(c.cfg.ClientID, c.cfg.ClientSecret)
	}
	tokenClient := *c.http
	tokenClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	resp, e := tokenClient.Do(req)
	if e != nil {
		return "", errors.New("soundcloud: authorization request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", errors.New("soundcloud: authorization rejected")
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var t tokenData
	if e != nil || json.Unmarshal(b, &t) != nil || t.Access == "" {
		return "", errors.New("soundcloud: invalid authorization response")
	}
	if t.Refresh == "" {
		t.Refresh = c.refresh
	}
	if t.ExpiresIn <= 0 {
		t.ExpiresIn = 3600
	}
	t.ExpiresAt = time.Now().Add(time.Duration(min(t.ExpiresIn, 86400)) * time.Second)
	c.token = t.Access
	c.refresh = t.Refresh
	c.expires = t.ExpiresAt
	return c.token, nil
}

// The principal is fixed at construction. Status must not wait for a token refresh.
func (c *Client) authorizedUser() bool {
	return c.mode == "official" && c.userAuth || c.mode == "web" && c.webToken != ""
}
func (c *Client) Likes(ctx context.Context, limit int) ([]Track, error) {
	if !c.authorizedUser() {
		return nil, ErrAuthorization
	}
	limit = c.limit(limit)
	if c.mode == "web" {
		account, err := c.Account(ctx)
		if err != nil {
			return nil, err
		}
		items, err := c.pages(ctx, c.base()+"/users/"+itoa64(account.ID)+"/track_likes", url.Values{"limit": {itoa(limit)}, "linked_partitioning": {"1"}}, inspectionLimit(limit), false)
		if err != nil {
			return nil, err
		}
		tracks, err := c.personalTracks(ctx, items, limit)
		if err == nil && len(items) != 0 && len(tracks) == 0 {
			err = ErrNoPlayableLikes
		}
		return tracks, err
	}
	var tracks []Track
	rawSeen := false
	err := c.visitPages(ctx, c.base()+"/me/likes/tracks", url.Values{"limit": {itoa(limit)}, "linked_partitioning": {"1"}}, func(item catalogItem) (bool, error) {
		rawSeen = true
		if track, ok := item.track(); ok {
			tracks = append(tracks, track)
		}
		return len(tracks) >= limit, nil
	})
	if err != nil {
		return nil, err
	}
	if rawSeen && len(tracks) == 0 {
		return nil, ErrNoPlayableLikes
	}
	return tracks, nil
}
func (c *Client) Like(ctx context.Context, t Track, like bool) error {
	if !c.authorizedUser() {
		return ErrAuthorization
	}
	id, e := c.resourcePath(t.URN, "tracks")
	if e != nil {
		return e
	}
	method := http.MethodPost
	path := c.base() + "/likes/tracks/" + id
	if c.mode == "web" {
		account, err := c.Account(ctx)
		if err != nil {
			return err
		}
		method = http.MethodPut
		path = c.base() + "/users/" + itoa64(account.ID) + "/track_likes/" + id
	}
	if !like {
		method = http.MethodDelete
	}
	_, e = c.api(ctx, method, path, nil)
	return e
}
