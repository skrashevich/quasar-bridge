package lightmusic

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReleaseRestoresAndStopsWriting(t *testing.T) {
	var posts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, `{"on":true,"bri":50,"seg":[{"id":0,"fx":0,"col":[[1,2,3]]}]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		posts = append(posts, string(b))
		io.WriteString(w, `{"success":true}`)
	}))
	defer server.Close()
	s := &wledSession{preset: 37, base: server.URL, file: filepath.Join(t.TempDir(), "state.json"), client: server.Client()}
	if s.update(false) {
		t.Fatal("disabled")
	}
	if !s.update(true) || len(posts) != 1 || posts[0] != `{"ps":37}` {
		t.Fatalf("acquire: %v", posts)
	}
	s.retry = time.Time{}
	if s.update(false) || len(posts) != 2 || !strings.Contains(posts[1], `"bri":50`) {
		t.Fatalf("release: %v", posts)
	}
	for i := 0; i < 10; i++ {
		if s.update(false) {
			t.Fatal("released output enabled")
		}
	}
	if len(posts) != 2 {
		t.Fatal("manual mode being overwritten")
	}
}
func TestRestoreRemovesMusicSegments(t *testing.T) {
	body := string(restoreSegments([]byte(`{"on":false,"seg":[{"id":0,"start":0,"stop":349,"fx":42}]}`)))
	if !strings.Contains(body, `"fx":42`) || !strings.Contains(body, `"id":1,"stop":0`) || !strings.Contains(body, `"id":15,"stop":0`) {
		t.Fatal(body)
	}
}
