package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// A queued write or an HTML/challenge response does not confirm a like. Only
// inspect response structure: track titles and other free text are not markers.
func confirmedWebMutation(status int, body []byte) bool {
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusNoContent {
		return false
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return true
	}
	var reply map[string]any
	if json.Unmarshal(body, &reply) != nil || reply == nil {
		return false
	}
	for key, value := range reply {
		switch strings.ToLower(key) {
		case "error", "errors", "challenge", "captcha", "captcha_url", "captchaurl":
			switch value := value.(type) {
			case nil:
			case bool:
				if value {
					return false
				}
			case string:
				if value != "" {
					return false
				}
			case []any:
				if len(value) != 0 {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// Account contains public identity metadata, never account credentials.
type Account struct {
	ID       int64  `json:"id"`
	URN      string `json:"urn,omitempty"`
	Username string `json:"username"`
}

// NormalizeWebToken accepts a raw token or an OAuth Authorization header value.
func NormalizeWebToken(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if prefix, rest, ok := strings.Cut(token, " "); ok && strings.EqualFold(prefix, "OAuth") {
		token = strings.TrimSpace(rest)
	}
	if token == "" || strings.EqualFold(token, "OAuth") || len(token) > 16<<10 {
		return "", errors.New("SoundCloud: некорректный токен веб-сессии")
	}
	for _, r := range token {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~+/=", r)) {
			return "", errors.New("SoundCloud: некорректный токен веб-сессии")
		}
	}
	return token, nil
}

func (c *Client) Account(ctx context.Context) (Account, error) {
	if !c.authorizedUser() {
		return Account{}, ErrAuthorization
	}
	raw, err := c.api(ctx, http.MethodGet, c.base()+"/me", nil)
	if err != nil {
		return Account{}, err
	}
	var account Account
	if json.Unmarshal(raw, &account) != nil {
		return Account{}, errors.New("SoundCloud: некорректный ответ профиля пользователя")
	}
	if account.URN != "" {
		numeric, ok := strings.CutPrefix(account.URN, "soundcloud:users:")
		id, err := strconv.ParseInt(numeric, 10, 64)
		if !ok || err != nil || id <= 0 || strings.IndexFunc(numeric, func(r rune) bool { return r < '0' || r > '9' }) != -1 || account.ID != 0 && account.ID != id {
			return Account{}, errors.New("SoundCloud: некорректный ответ профиля пользователя")
		}
		account.ID = id
	}
	if account.ID <= 0 {
		return Account{}, errors.New("SoundCloud: некорректный ответ профиля пользователя")
	}
	return account, nil
}

func itoa64(id int64) string { return strconv.FormatInt(id, 10) }

// personalTrack hydrates a track only for an authenticated user. Public search
// and Resolve retain the stricter catalogItem.track filtering.
func (c *Client) personalTrack(ctx context.Context, urn string) (Track, error) {
	if !c.authorizedUser() {
		return Track{}, ErrAuthorization
	}
	id, err := c.resourcePath(urn, "tracks")
	if err != nil {
		return Track{}, err
	}
	raw, err := c.api(ctx, http.MethodGet, c.base()+"/tracks/"+id, nil)
	if err != nil {
		if status, ok := errors.AsType[*httpStatusError](err); ok && (status.Code == http.StatusNotFound || status.Code == http.StatusGone) {
			return Track{}, ErrUnavailable
		}
		return Track{}, err
	}
	var item catalogItem
	if json.Unmarshal(raw, &item) != nil {
		return Track{}, errors.New("SoundCloud: некорректный ответ личного трека")
	}
	track, ok := item.personalTrack()
	if !ok {
		return Track{}, ErrUnavailable
	}
	return track, nil
}
