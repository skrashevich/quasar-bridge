package main

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestStreamMissingAndTransientStatus(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			hc := fixture(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
			c, _ := NewClient(Config{AccessToken: "user"}, hc)
			_, err := c.Stream(t.Context(), Track{URN: "soundcloud:tracks:2"})
			if status == http.StatusServiceUnavailable {
				if err == nil || errors.Is(err, ErrUnavailable) {
					t.Fatalf("transient error %v", err)
				}
			} else if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("missing error %v", err)
			}
		})
	}
}
func TestWebStreamMissingAlternativesPreserveTransientFailure(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second int
		unavailable   bool
	}{{"both missing", 404, 410, true}, {"transient then missing", 503, 404, false}, {"missing then transient", 410, 503, false}} {
		t.Run(tc.name, func(t *testing.T) {
			hc := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/160" {
					w.WriteHeader(tc.first)
				} else {
					w.WriteHeader(tc.second)
				}
			})
			c, _ := NewClient(Config{API: "web", ClientID: "public-id"}, hc)
			a := transcoding{URL: "https://api-v2.soundcloud.com/160", Preset: "aac_160k"}
			a.Format.Protocol = "hls"
			b := transcoding{URL: "https://api-v2.soundcloud.com/96", Preset: "aac_96k"}
			b.Format.Protocol = "hls"
			_, err := c.Stream(t.Context(), Track{URN: "soundcloud:tracks:2", transcodings: []transcoding{a, b}})
			if tc.unavailable {
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("missing error %v", err)
				}
			} else {
				status, ok := errors.AsType[*httpStatusError](err)
				if !ok || status.Code != 503 {
					t.Fatalf("transient hidden by missing candidate: %v", err)
				}
			}
		})
	}
}
