package lightmusic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

type wledSession struct {
	preset         int
	segments       []int
	controls       *HAControls
	base, file     string
	client         *http.Client
	active, loaded bool
	snapshot       json.RawMessage
	retry          time.Time
	applied        *musicProfile
	profileRetry   time.Time
}

func (s *wledSession) post(b []byte) error {
	r, e := s.client.Post(s.base+"/json/state", "application/json", bytes.NewReader(b))
	if e != nil {
		return fmt.Errorf("WLED unavailable")
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("WLED HTTP %d", r.StatusCode)
	}
	return nil
}
func (s *wledSession) update(enabled bool) bool {
	if !s.loaded {
		s.loaded = true
		if b, e := os.ReadFile(s.file); e == nil {
			var saved struct {
				Active bool
				State  json.RawMessage
			}
			if json.Unmarshal(b, &saved) == nil {
				s.active = saved.Active
				s.snapshot = saved.State
			}
		}
	}
	if enabled == s.active {
		return enabled
	}
	if time.Now().Before(s.retry) {
		return false
	}
	s.retry = time.Now().Add(5 * time.Second)
	if enabled {
		r, e := s.client.Get(s.base + "/json/state")
		if e != nil {
			return false
		}
		b, e := io.ReadAll(io.LimitReader(r.Body, 128*1024))
		r.Body.Close()
		if e != nil || r.StatusCode != 200 {
			return false
		}
		var state map[string]any
		if json.Unmarshal(b, &state) != nil {
			return false
		}
		delete(state, "ps")
		delete(state, "pl")
		delete(state, "nl")
		delete(state, "udpn")
		// Migration from the existing music setup: its fallback must be static,
		// not an audio effect left responding to stale data after release.
		if _, e := os.Stat(s.file); os.IsNotExist(e) {
			if segs, ok := state["seg"].([]any); ok {
				for _, v := range segs {
					if seg, ok := v.(map[string]any); ok {
						if fx, ok := seg["fx"].(float64); ok && (fx == 132 || fx == 137) {
							seg["fx"] = 0.0
						}
					}
				}
			}
		}
		s.snapshot, _ = json.Marshal(state)
		// Save before acquiring the strip so a process restart can release it.
		saved, _ := json.Marshal(struct {
			Active bool
			State  json.RawMessage
		}{true, s.snapshot})
		if os.WriteFile(s.file, saved, 0600) != nil {
			return false
		}
		preset := s.preset
		if preset == 0 {
			preset = 202
		}
		body, _ := json.Marshal(map[string]int{"ps": preset})
		if e = s.post(body); e != nil {
			log.Printf("music acquire: %v", e)
			return false
		}
		s.active = true
		log.Print("WLED acquired for music")
	} else {
		if len(s.snapshot) > 0 {
			if e := s.post(restoreSegments(s.snapshot)); e != nil {
				log.Printf("music release: %v", e)
				return false
			}
		}
		s.active = false
		s.applied = nil
		s.profileRetry = time.Time{}
		saved, _ := json.Marshal(struct {
			Active bool
			State  json.RawMessage
		}{false, s.snapshot})
		os.WriteFile(s.file, saved, 0600)
		log.Print("WLED released for manual control")
	}
	return s.active
}

// Restoring a one-segment manual layout must also remove the extra music segments.
func restoreSegments(raw json.RawMessage) []byte {
	var state map[string]any
	if json.Unmarshal(raw, &state) != nil {
		return raw
	}
	segs, ok := state["seg"].([]any)
	if !ok {
		return raw
	}
	present := map[int]bool{}
	for _, v := range segs {
		if seg, ok := v.(map[string]any); ok {
			if id, ok := seg["id"].(float64); ok {
				present[int(id)] = true
			}
		}
	}
	for id := 0; id < 16; id++ {
		if !present[id] {
			segs = append(segs, map[string]any{"id": id, "stop": 0})
		}
	}
	state["seg"] = segs
	b, _ := json.Marshal(state)
	return b
}
