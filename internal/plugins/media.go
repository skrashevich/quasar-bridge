package plugins

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func playbackState(status map[string]any) string {
	if status["connected"] != true || status["state"] != "running" {
		return ""
	}
	if state, ok := status["playback_state"].(string); ok {
		switch state {
		case "playing", "buffering":
			return "playing"
		case "paused":
			return state
		default:
			return ""
		}
	}
	// Original AirPlay receivers expose playing as an optional boolean.
	if status["playing"] == true {
		return "playing"
	}
	return "paused"
}

func supportsMedia(status map[string]any, req Request) bool {
	if playbackState(status) == "" {
		return false
	}
	if _, ok := status["capabilities"]; !ok {
		return true
	}
	list, _ := status["capabilities"].([]any)
	action := req.Method
	if action == "media" {
		action, _ = req.Args["action"].(string)
	}
	return slices.Contains(list, any(action))
}

func (r *service) observe(ctx context.Context, req Request, status map[string]any) {
	state := playbackState(status)
	changed := r.mediaState != state
	r.mediaState = state
	// Polling must never steal focus from the player the user chose last.
	if state != "" && (changed || req.Method != "bridge.event" && r.item.Package.Manifest.Actions[req.Method].Effect == "write") {
		r.activity.Store(r.store.services.sequence.Add(1))
	}
	if changed && req.Method != "bridge.event" {
		r.store.Notify(ctx, "media.changed")
	}
}

func (s *Store) Media(ctx context.Context, action string) (bridge.MediaAction, bool) {
	req := Request{Method: "media", Args: map[string]any{"action": action}}
	if raw, ok := strings.CutPrefix(action, "volume:"); ok {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 100 {
			return bridge.MediaAction{}, false
		}
		req = Request{Method: "volume", Args: map[string]any{"volume": float64(n)}}
	}
	p := &s.services
	p.mu.RLock()
	players := slices.Clone(p.players)
	p.mu.RUnlock()
	if len(players) == 0 {
		return bridge.MediaAction{}, false
	}
	// One slow receiver should not add its full timeout to every other one.
	probe, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	states := make([]map[string]any, len(players))
	var wg sync.WaitGroup
	for index, r := range players {
		wg.Go(func() {
			if s.service(r.item.Package.Manifest.ID) != r {
				return
			}
			if st, err := r.call(probe, Request{Method: "status"}); err == nil {
				states[index] = st.Status
			}
		})
	}
	wg.Wait()
	var best *service
	var recent uint64
	var playing, supported bool
	for index, r := range players {
		state := playbackState(states[index])
		if state == "" {
			continue
		}
		active := state == "playing"
		last := r.activity.Load()
		if best == nil || active && !playing || active == playing && last > recent {
			best, playing, recent = r, active, last
			a, ok := r.item.Package.Manifest.Actions[req.Method]
			supported = ok && a.accepts(req.Args) && supportsMedia(states[index], req)
		}
	}
	if best == nil || !supported {
		return bridge.MediaAction{}, false
	}
	return bridge.MediaAction{Dialogue: best.item.dialogueMode(req.Method), Run: func(ctx context.Context) (string, error) {
		if s.service(best.item.Package.Manifest.ID) != best {
			return "", errUnavailable
		}
		res, err := best.call(ctx, req)
		return res.Message, err
	}}, true
}
