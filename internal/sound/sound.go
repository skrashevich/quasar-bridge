// Package sound scopes playback to the speaker handling the current request.
package sound

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync/atomic"
	"unicode"

	"uuid"
)

// Output is local to one native connection. Only the current track can
// receive lifecycle events. No plugin receives the native stream identity.
type Output struct {
	CanResume bool
	Done      <-chan struct{}
	Current   atomic.Pointer[Track]
}
type Track struct {
	Plugin, ID, Token string
}
type outputKey struct{}

func WithOutput(ctx context.Context, o *Output) context.Context {
	return context.WithValue(ctx, outputKey{}, o)
}
func CurrentOutput(ctx context.Context) *Output {
	o, _ := ctx.Value(outputKey{}).(*Output)
	return o
}

type Request struct {
	Track       *Track `json:"-"`
	DurationMS  int64  `json:"duration_ms,omitzero"`
	Subtitle    string `json:"subtitle,omitempty"`
	ArtworkURL  string `json:"artwork_url,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Live        bool   `json:"live,omitzero"`
	AfterSpeech bool   `json:"after_speech,omitzero"`
	Sound       string `json:"sound,omitempty"`
	URL         string `json:"url,omitempty"`
	Command     string `json:"command,omitempty"`
	StreamID    string `json:"stream_id,omitempty"`
	Title       string `json:"title,omitempty"`
	OffsetMS    int64  `json:"offset_ms,omitzero"`
}

type PlaybackState struct {
	Present     bool
	OffsetKnown bool
	StreamID    string
	OffsetMS    int64
	PlayerState string
}
type playbackKey struct{}

func WithPlaybackState(ctx context.Context, state PlaybackState) context.Context {
	return context.WithValue(ctx, playbackKey{}, state)
}
func CurrentPlayback(ctx context.Context) PlaybackState {
	s, _ := ctx.Value(playbackKey{}).(PlaybackState)
	return s
}

// Quasar stream identifiers use Yandex TGUID spelling (8-8-8-8).
func NewStreamID() string {
	h := strings.ReplaceAll(uuid.NewV4().String(), "-", "")
	return h[:8] + "-" + h[8:16] + "-" + h[16:24] + "-" + h[24:]
}

type playerKey struct{}

func HasPlayer(ctx context.Context) bool {
	player, ok := ctx.Value(playerKey{}).(func(context.Context, Request) error)
	return ok && player != nil
}

func WithPlayer(ctx context.Context, player func(context.Context, Request) error) context.Context {
	return context.WithValue(ctx, playerKey{}, player)
}

func Play(ctx context.Context, request Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	player, ok := ctx.Value(playerKey{}).(func(context.Context, Request) error)
	if !ok || player == nil {
		return errors.New("play_sound requires a current speaker request")
	}
	return player(ctx, request)
}

func ValidURL(raw string) bool {
	if raw == "" || len(raw) > 2048 || strings.Contains(raw, "#") || strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Opaque == "" && !strings.ContainsFunc(u.Path, unicode.IsControl)
}
