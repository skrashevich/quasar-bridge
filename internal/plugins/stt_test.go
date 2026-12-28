package plugins

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

const speechTestScript = `#!/bin/sh
set -e
while IFS= read -r msg; do
  printf '%s\n' "$msg" >>requests
  case "$msg" in
    *'"method":"stt.start"'*)
      test "$QUASAR_PLUGIN_STT_FD" = 3
      : >pcm
      echo '{"status":{"state":"running"}}';;
    *'"method":"stt.push"'*)
      size=$(printf '%s' "$msg" | sed -n 's/.*"bytes":\([0-9]*\).*/\1/p')
      dd bs=1 count="$size" <&3 >>pcm 2>/dev/null
      echo '{"status":{"state":"running"},"recognition":{"text":"включи","final":false}}';;
    *'"method":"stt.finish"'*)
      echo '{"status":{"state":"running"},"recognition":{"text":"Включи свет.","final":true}}';;
    *'"method":"stop"'*) echo '{"status":{"state":"stopped"}}'; exit 0;;
    *) echo '{"status":{"state":"running"}}';;
  esac
done
`

func speechSpec(m *Manifest) {
	m.Providers = []string{"stt"}
	m.STT = &STTSpec{Languages: []string{"ru", "en"}, SampleRate: 16000, Channels: 1, Format: "s16le", Streaming: true, PartialResults: true, EndpointDetection: true}
}

func installSpeech(t *testing.T, script string, grant bool) (*Store, Installation) {
	t.Helper()
	s := testStore(t)
	t.Cleanup(s.CloseServices)
	pkg := serviceFixture(t, stopwatchManifest, script, speechSpec)
	e := Edit{Operation: "install", ID: pkg.Manifest.ID}
	if grant {
		e.Providers = []string{"stt"}
	}
	return s, serviceEdit(t, s, e, pkg, script).Item
}

func TestSTTManifest(t *testing.T) {
	p := serviceFixture(t, stopwatchManifest, speechTestScript, speechSpec)
	for name, change := range map[string]func(*Manifest){
		"no provider":   func(m *Manifest) { m.Providers = nil },
		"no spec":       func(m *Manifest) { m.STT = nil },
		"no service":    func(m *Manifest) { m.Service = "" },
		"format":        func(m *Manifest) { m.STT.Format = "wav" },
		"rate":          func(m *Manifest) { m.STT.SampleRate = 48000 },
		"channels":      func(m *Manifest) { m.STT.Channels = 2 },
		"duplicate":     func(m *Manifest) { m.STT.Languages = []string{"ru", "ru"} },
		"language":      func(m *Manifest) { m.STT.Languages = []string{"ru,en"} },
		"empty":         func(m *Manifest) { m.STT.Languages = nil },
		"partial batch": func(m *Manifest) { m.STT.Streaming = false },
	} {
		t.Run(name, func(t *testing.T) {
			m := p.Manifest
			speechSpec(&m)
			change(&m)
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = ParseManifest(raw); err == nil {
				t.Fatal("invalid STT manifest accepted")
			}
		})
	}
}

func TestSTTGrantAndBinaryProtocol(t *testing.T) {
	s, item := installSpeech(t, speechTestScript, false)
	id := item.Package.Manifest.ID
	if s.SpeechRecognizer() != nil {
		t.Fatal("implicit microphone access")
	}
	if _, err := s.RecognizeSample(t.Context(), id, item.ServiceKey(), "ru", []byte{0, 0}); err == nil {
		t.Fatal("ungranted STT call")
	}
	e := Edit{Operation: "configure", ID: id, Grants: Grants{Providers: []string{"stt"}}}
	item = serviceEdit(t, s, e, item.Package, speechTestScript).Item
	pkg := serviceFixture(t, stopwatchManifest, speechTestScript, func(m *Manifest) { speechSpec(m); m.ID = "other" })
	if _, err := s.Plan(bridge.DefaultRoutingConfig(), Edit{Operation: "install", ID: "other", Grants: e.Grants, Generation: s.State().Generation}, pkg); err == nil {
		t.Fatal("duplicate provider")
	}
	if _, err := s.CallService(t.Context(), id, Request{Method: "stt.start"}); err == nil {
		t.Fatal("public action accessed internal method")
	}
	if _, err := s.RecognizeSample(t.Context(), id, "wrong", "ru", []byte{1, 0}); err == nil {
		t.Fatal("stale form used")
	}
	for _, b := range [][]byte{nil, {0}, make([]byte, MaxSTTBytes+2)} {
		if _, err := s.RecognizeSample(t.Context(), id, item.ServiceKey(), "ru", b); err == nil {
			t.Fatal("invalid length")
		}
	}
	input := make(chan []byte, 1)
	pcm := bytes.Repeat([]byte{10, 0, 255, 13}, 801)
	input <- pcm
	close(input)
	part := make(chan string, 1)
	rec := s.SpeechRecognizer()
	if _, err := rec(t.Context(), "de", input, nil); err == nil {
		t.Fatal("unsupported language")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := rec(ctx, "ru", input, part)
	if err != nil || got != "Включи свет." || len(part) != 1 || <-part != "включи" {
		t.Fatalf("got %q, %v", got, err)
	}
	dir := filepath.Join(s.root, "data", item.Instance)
	if b, err := os.ReadFile(filepath.Join(dir, "pcm")); err != nil || !bytes.Equal(b, pcm) {
		t.Fatalf("pipe length %d, %v", len(b), err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "requests"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	if len(lines) != 5 || strings.Contains(string(log), "context") {
		t.Fatal(lines)
	}
	var session string
	for i, method := range []string{"stt.start", "stt.push", "stt.push", "stt.finish"} {
		var req Request
		if err = json.Unmarshal([]byte(lines[i+1]), &req); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			session = req.SessionID
			if req.Format != "s16le" || req.SampleRate != 16000 || req.Channels != 1 || req.Language != "ru" {
				t.Fatal(req)
			}
		}
		if req.Method != method || session == "" || req.SessionID != session {
			t.Fatal(req)
		}
	}
	e.Grants = Grants{}
	serviceEdit(t, s, e, item.Package, speechTestScript)
	if _, err := rec(t.Context(), "ru", input, nil); err == nil {
		t.Fatal("stale recognizer after revocation")
	}
}

func TestSTTEndpointAndInvalidFinal(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		{"early", strings.Replace(speechTestScript, `"final":false`, `"final":true`, 1), "включи"},
		{"missing final", strings.Replace(speechTestScript, `"final":true`, `"final":false`, 1), ""},
		{"invalid text", strings.Replace(speechTestScript, "Включи свет.", `line\nbreak`, 1), ""},
		{"crash", strings.Replace(speechTestScript, "dd bs=1", "exit 1; dd bs=1", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, item := installSpeech(t, tc.script, true)
			got, err := s.RecognizeSample(t.Context(), item.Package.Manifest.ID, item.ServiceKey(), "ru", make([]byte, 6400))
			if (err == nil) != (tc.want != "") || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
			log, _ := os.ReadFile(filepath.Join(s.root, "data", item.Instance, "requests"))
			if tc.name == "early" && (bytes.Contains(log, []byte("stt.finish")) || bytes.Count(log, []byte("stt.push")) != 1) {
				t.Fatal(string(log))
			}
		})
	}
}

func TestSTTCancelWhileWaiting(t *testing.T) {
	s, item := installSpeech(t, speechTestScript, true)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	in := make(chan []byte, 1)
	in <- []byte{1, 0}
	part := make(chan string, 1)
	done := make(chan error, 1)
	go func() { _, err := s.SpeechRecognizer()(ctx, "ru", in, part); done <- err }()
	select {
	case <-part:
		if _, err := s.RecognizeSample(t.Context(), item.Package.Manifest.ID, item.ServiceKey(), "ru", []byte{0, 0}); err == nil {
			t.Fatal("concurrent request mixed into audio stream")
		}
		cancel()
	case <-ctx.Done():
		t.Fatal("no partial result")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(filepath.Join(s.root, "data", item.Instance, "requests"))
	if !bytes.Contains(log, []byte("stt.cancel")) {
		t.Fatal(string(log))
	}
	if _, err := s.RecognizeSample(t.Context(), item.Package.Manifest.ID, item.ServiceKey(), "en", []byte{1, 0}); err != nil {
		t.Fatal(err)
	}
}

// If the first session fails before reading audio, the following session
// must not see the bytes left in the first process's pipe.
func TestSTTUnreadAudioAfterProviderError(t *testing.T) {
	script := strings.Replace(speechTestScript, "      size=", `      if [ ! -f failed ]; then
        touch failed
        echo '{"status":{"state":"running"},"error":"unavailable"}'
        continue
      fi
      size=`, 1)
	s, item := installSpeech(t, script, true)
	run := func(b []byte) error {
		_, err := s.RecognizeSample(t.Context(), item.Package.Manifest.ID, item.ServiceKey(), "ru", b)
		return err
	}
	if err := run([]byte{1, 2}); err == nil {
		t.Fatal("provider error ignored")
	}
	if err := run([]byte{3, 4}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.root, "data", item.Instance, "pcm"))
	if err != nil || !bytes.Equal(b, []byte{3, 4}) {
		t.Fatal("stale PCM in next utterance", b, err)
	}
}

func TestShortCommand(t *testing.T) {
	const frame = 320
	word := bytes.Repeat([]byte{0, 4, 0, 252}, 20*frame/4)
	quiet := append(append(make([]byte, 50*frame), word...), make([]byte, 70*frame)...)
	original := bytes.Clone(quiet)
	out := shortCommand(quiet)
	if !bytes.Equal(quiet, original) || len(out) != (24+3+20+9+20)*frame ||
		!bytes.Equal(out[27*frame:47*frame], bytes.Repeat([]byte{0, 16, 0, 240}, 20*frame/4)) {
		t.Fatalf("wrong alignment or gain, length=%d", len(out))
	}
	for _, pair := range [][]byte{{0, 45, 0, 211}, {0, 127, 0, 128}} {
		normal := bytes.Clone(quiet)
		copy(normal[50*frame:], bytes.Repeat(pair, 20*frame/4))
		got := shortCommand(normal)
		if len(got) != len(out) || got[27*frame+1] > 64 || got[27*frame+3] != 192 {
			t.Fatal("ordinary or full-scale speech was lost or clipped")
		}
	}
	for _, in := range [][]byte{nil, make([]byte, len(quiet)), word,
		bytes.Repeat([]byte{0, 1}, len(quiet)/2),
		append(make([]byte, 20*frame), word[:2*frame]...),
		append(make([]byte, 20*frame), bytes.Repeat(word, 8)...),
		append(make([]byte, 601*frame), word...)} {
		if shortCommand(in) != nil {
			t.Fatal("unexpected retry")
		}
	}
}

func TestShortEndpointRetriedOnceOnMicrophoneOnly(t *testing.T) {
	script := strings.Replace(speechTestScript,
		`echo '{"status":{"state":"running"},"recognition":{"text":"включи","final":false}}'`,
		`if [ "$(wc -c <pcm)" -ge 9600 ]; then
        echo '{"status":{"state":"running"},"recognition":{"text":"","final":true}}'
      else
        echo '{"status":{"state":"running"}}'
      fi`, 1)
	for _, live := range []bool{true, false} {
		s, item := installSpeech(t, script, true)
		pcm := append(make([]byte, 3200), bytes.Repeat([]byte{0, 4}, 1600)...)
		pcm = append(pcm, make([]byte, 3200)...)
		var text string
		var err error
		want := 1
		if live {
			input := make(chan []byte, 1)
			input <- pcm
			close(input)
			text, err = s.SpeechRecognizer()(t.Context(), "ru", input, nil)
			want = 2
		} else {
			text, err = s.RecognizeSample(t.Context(), item.Package.Manifest.ID, item.ServiceKey(), "ru", pcm)
		}
		if text != "" || err != nil {
			t.Fatalf("text=%q err=%v", text, err)
		}
		log, err := os.ReadFile(filepath.Join(s.root, "data", item.Instance, "requests"))
		if err != nil || bytes.Count(log, []byte("stt.start")) != want || bytes.Count(log, []byte("stt.push")) != 3*want {
			t.Fatalf("live=%v log=%s err=%v", live, log, err)
		}
	}
}

func TestEmptySTTFinish(t *testing.T) {
	// 5.38 s of audio, including a quiet word just over a second in.
	pcm := make([]byte, 86080*2)
	copy(pcm[32000:], bytes.Repeat([]byte{0, 4, 0, 252}, 1600))
	for _, tc := range []struct {
		name                      string
		panel, silent, emptyAgain bool
		want                      string
		sessions                  int
	}{
		{"microphone", false, false, false, "Привет!", 2},
		{"empty twice", false, false, true, "", 2},
		{"silence", false, true, false, "", 1},
		{"panel", true, false, false, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := strings.Replace(speechTestScript,
				`echo '{"status":{"state":"running"},"recognition":{"text":"Включи свет.","final":true}}'`,
				`if [ -f tried ]; then
        echo '{"status":{"state":"running"},"recognition":{"text":"Привет!","final":true}}'
      else
        : >tried
        echo '{"status":{"state":"running"},"recognition":{"text":"   ","final":true}}'
      fi`, 1)
			// Read each block in full without a separate syscall per sample.
			script = strings.Replace(script, `dd bs=1 count="$size"`, `head -c "$size"`, 1)
			if tc.emptyAgain {
				script = strings.Replace(script, "Привет!", "", 1)
			}
			s, item := installSpeech(t, script, true)
			audio := pcm
			if tc.silent {
				audio = make([]byte, len(pcm))
			}
			var got string
			var err error
			if tc.panel {
				got, err = s.RecognizeSample(t.Context(), item.Package.Manifest.ID, item.ServiceKey(), "ru", audio)
			} else {
				in := make(chan []byte, 2)
				in <- audio[:34000]
				in <- audio[34000:]
				close(in)
				got, err = s.SpeechRecognizer()(t.Context(), "ru", in, nil)
			}
			if err != nil || got != tc.want {
				t.Fatalf("text=%q err=%v", got, err)
			}
			log, err := os.ReadFile(filepath.Join(s.root, "data", item.Instance, "requests"))
			if err != nil {
				t.Fatal(err)
			}
			if starts, ends := bytes.Count(log, []byte("stt.start")), bytes.Count(log, []byte("stt.finish")); starts != tc.sessions || ends != tc.sessions {
				t.Fatalf("starts=%d finishes=%d want=%d", starts, ends, tc.sessions)
			}
		})
	}
}
