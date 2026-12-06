package lightmusic

import (
	"encoding/json"
	"testing"
)

func TestHAOnlyMusic(t *testing.T) {
	for _, tc := range []struct {
		state, kind, alice string
		want               bool
	}{{"playing", "music", "IDLE", true}, {"paused", "music", "IDLE", false}, {"playing", "music", "SPEAKING", false}, {"playing", "music", "LISTENING", false}, {"playing", "video", "IDLE", false}, {"unavailable", "music", "IDLE", false}, {"playing", "music", "", false}} {
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"state": tc.state, "attributes": map[string]string{"media_content_type": tc.kind, "alice_state": tc.alice}}})
		var s haState
		json.Unmarshal(b, &s)
		if haMusicActive(s) != tc.want {
			t.Fatalf("%+v", tc)
		}
	}
}
