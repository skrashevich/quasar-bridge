package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"uuid"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func TestVoiceOGGUpload(t *testing.T) {
	audio, err := os.ReadFile("../../internal/bridge/testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	var startedSource string
	registerVoiceOGG(mux, new(bridge.VoiceOGGQueue), func(_ context.Context, source string, _ <-chan struct{}) error {
		startedSource = source
		return nil
	})
	for _, tc := range []struct {
		name, remote, origin, contentType string
		body                              []byte
		status                            int
	}{
		{"remote", "192.0.2.1:41234", "", "audio/ogg", audio, http.StatusForbidden},
		{"foreign origin", "127.0.0.1:41234", "https://other.example", "audio/ogg", audio, http.StatusForbidden},
		{"wrong media type", "127.0.0.1:41234", "", "audio/ogg; codecs=vorbis", audio, http.StatusUnsupportedMediaType},
		{"oversize", "127.0.0.1:41234", "", "audio/ogg", make([]byte, bridge.VoiceOGGMaxBytes+1), http.StatusRequestEntityTooLarge},
		{"malformed", "127.0.0.1:41234", "", "audio/ogg", audio[:len(audio)-1], http.StatusBadRequest},
		{"accept", "127.0.0.1:41234", "", "audio/ogg; codecs=opus", audio, http.StatusAccepted},
		{"occupied", "127.0.0.1:41234", "", "audio/ogg", audio, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/diagnostics/api/voice-input", bytes.NewReader(tc.body))
			req.RemoteAddr = tc.remote
			req.Header.Set("Content-Type", tc.contentType)
			req.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d, body %s", w.Code, tc.status, w.Body)
			}
			if w.Code == http.StatusAccepted {
				var result struct {
					SourceID string `json:"event_source_id"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if _, err := uuid.Parse(result.SourceID); err != nil || result.SourceID != startedSource {
					t.Fatalf("bad accepted response: %+v", result)
				}
			}
		})
	}
}

func TestVoiceOGGFailedStartReleasesUpload(t *testing.T) {
	audio, err := os.ReadFile("../../internal/bridge/testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	queue := new(bridge.VoiceOGGQueue)
	mux := http.NewServeMux()
	registerVoiceOGG(mux, queue, func(_ context.Context, _ string, _ <-chan struct{}) error {
		return errors.New("test aliced connection failed")
	})
	for range 2 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/diagnostics/api/voice-input", bytes.NewReader(audio))
		req.RemoteAddr = "127.0.0.1:41234"
		req.Header.Set("Content-Type", "audio/ogg")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadGateway {
			t.Fatalf("status %d, want %d", w.Code, http.StatusBadGateway)
		}
	}
}
