package plugins

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"github.com/skrashevich/quasar-bridge/internal/platform"
	"github.com/skrashevich/quasar-bridge/internal/sound"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Autonomous receivers own their queue and can start audio between voice
// turns. Give only their child a private socket for the life of that process.
// The stdio channel remains available for service control and status.
func (r *service) startOutput(cmd *exec.Cmd) (func(), error) {
	dir, err := os.MkdirTemp("", "qb-player-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "out")
	l, err := net.Listen("unix", path)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	cmd.Env = append(cmd.Env, "QUASAR_PLAYER_SOCKET="+path)
	ctx, cancel := context.WithCancel(r.lifetime)
	go func() {
		slots := make(chan struct{}, 2)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			p := r.store.services.outputs.Single()
			if p == nil {
				c.Close()
				continue
			}
			select {
			case slots <- struct{}{}:
				go func() { defer func() { <-slots }(); serveOutput(ctx, c, p) }()
			default:
				c.Close()
			}
		}
	}()
	return func() { cancel(); l.Close(); os.RemoveAll(dir) }, nil
}

type mediaRequest struct {
	Command string     `json:"command"`
	URL     string     `json:"url,omitempty"`
	Format  *v1.Format `json:"format,omitzero"`
}

func serveOutput(ctx context.Context, c net.Conn, p *platform.Player) {
	defer c.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	requests := make(chan mediaRequest)
	go func() {
		defer cancel()
		in := bufio.NewScanner(c)
		in.Buffer(make([]byte, 4096), 4096)
		for in.Scan() {
			var r mediaRequest
			if json.Unmarshal(in.Bytes(), &r, json.RejectUnknownMembers(true)) != nil {
				return
			}
			select {
			case requests <- r:
			case <-ctx.Done():
				return
			}
		}
	}()
	id := sound.NewStreamID()
	events := make(chan platform.Event, 16)
	active := false
	defer func() {
		if active {
			stop, done := context.WithTimeout(context.Background(), 4*time.Second)
			defer done()
			_ = p.Command(stop, id, "stop", nil, nil)
		}
	}()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case <-timeout:
			return
		case <-ctx.Done():
			return
		case <-p.Done():
			return
		case r := <-requests:
			var media *v1.Media
			if !active {
				if r.Command != "play" || !sound.ValidURL(r.URL) {
					return
				}
				media = &v1.Media{URL: r.URL, Format: r.Format, Live: r.Format != nil}
			} else if r.Command != "pause" && r.Command != "resume" && r.Command != "stop" {
				return
			}
			if p.Command(ctx, id, r.Command, media, events) != nil {
				return
			}
			timeout = nil
			active = r.Command != "stop"
			if !active {
				return
			}
		case event := <-events:
			data, err := json.Marshal(event)
			if err != nil {
				return
			}
			_ = c.SetWriteDeadline(time.Now().Add(time.Second))
			if _, err := c.Write(append(data, '\n')); err != nil {
				return
			}
			switch event.Event {
			case "failed", "finished", "stopped":
				active = false
				return
			}
		}
	}
}
