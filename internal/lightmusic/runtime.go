// Package lightmusic drives WLED from the speaker's
// digital playback mixer. It never records PCM or opens the microphone.
package lightmusic

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

type Config struct {
	Enabled        bool       `json:"enabled"`
	Destination    string     `json:"destination"`
	MusicEntity    string     `json:"music_entity"`
	CaptureBackend string     `json:"capture_backend"`
	Preset         int        `json:"preset"`
	Segments       []int      `json:"segments"`
	Controls       HAControls `json:"controls"`
	StateFile      string     `json:"-"`
}

func (c Config) Validate() error {
	if c.Enabled || c.Destination != "" {
		host, port, err := net.SplitHostPort(c.Destination)
		ip, e := netip.ParseAddr(host)
		n, p := strconv.Atoi(port)
		if err != nil || e != nil || p != nil || n < 1 || n > 65535 || !ip.Is4() || !ip.IsPrivate() {
			return errors.New("lightmusic.destination must be a private IP:port")
		}
	}
	if c.Enabled && !regexp.MustCompile(`^media_player\.[a-z0-9_]+$`).MatchString(c.MusicEntity) {
		return errors.New("lightmusic.music_entity must be a media_player entity")
	}
	if c.Enabled && c.CaptureBackend != "midi_dmix" {
		return errors.New("lightmusic.capture_backend must explicitly select midi_dmix (verified Midi layout only)")
	}
	if c.Enabled && (c.Preset < 1 || c.Preset > 250) {
		return errors.New("lightmusic.preset must be in 1..250")
	}
	seen := map[int]bool{}
	for _, id := range c.Segments {
		if id < 0 || id > 63 || seen[id] {
			return errors.New("lightmusic.segments requires unique IDs in 0..63")
		}
		seen[id] = true
	}
	if c.Controls.hasProfile() && len(c.Segments) == 0 {
		return errors.New("lightmusic.segments is required for HA profile controls")
	}
	if err := c.Controls.Validate(); err != nil {
		return err
	}
	return nil
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// Run owns playback capture, gating and WLED output.
// A missing mixer is retried and cannot stop voice service.
func Run(ctx context.Context, cfg Config) {
	if !cfg.Enabled {
		return
	}
	if err := cfg.Validate(); err != nil {
		log.Printf("lightmusic: %v", err)
		return
	}
	if cfg.StateFile == "" {
		dir := os.Getenv("QUASAR_DATA_DIR")
		if dir == "" {
			dir = "/data/opt/quasar-bridge"
		}
		cfg.StateFile = filepath.Join(dir, "lightmusic", "manual-state.json")
	}
	if err := os.MkdirAll(filepath.Dir(cfg.StateFile), 0700); err != nil {
		log.Printf("lightmusic state unavailable")
		return
	}
	gate := watchMusic(ctx, cfg)
	for ctx.Err() == nil {
		capture(ctx, cfg, gate)
		if !pause(ctx, 5*time.Second) {
			return
		}
	}
}
