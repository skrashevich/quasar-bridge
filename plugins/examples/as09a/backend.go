package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/pkg/platform/audio"
)

const maxInput = 30 * 32000

type backend struct {
	token   string
	mu      sync.Mutex
	current *phrase
	jobs    chan *phrase
}

type chunk struct {
	sum  [32]byte
	last bool
}

type phrase struct {
	id, stream string
	expires    time.Time
	chunks     []chunk
	raw        []byte
	sent       bool
	ready      chan struct{}
	result     []byte // immutable after ready
	fetched    chan struct{}
	once       sync.Once
	stopped    atomic.Bool
}

func newBackend(token string) *backend { return &backend{token: token, jobs: make(chan *phrase, 1)} }

func respond(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]any{"result": result}, json.Deterministic(true))
}

func (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.token)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /connect":
		// The test profile supports WebSocket liveness only, no push commands.
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	case "POST /ready_check":
		respond(w, map[string]bool{"ready": true})
		return
	case "POST /phrase/create":
		b.mu.Lock()
		defer b.mu.Unlock()
		if p := b.current; p != nil && !p.stopped.Load() && time.Now().Before(p.expires) {
			select {
			case <-p.fetched:
			default:
				w.WriteHeader(409)
				return
			}
		}
		p := &phrase{id: rand.Text(), stream: rand.Text(), ready: make(chan struct{}), fetched: make(chan struct{}), expires: time.Now().Add(time.Minute)}
		b.current = p
		respond(w, map[string]string{"phrase_id": p.id})
		return
	}
	b.mu.Lock()
	p := b.current
	b.mu.Unlock()
	if p == nil || p.id != r.URL.Query().Get("phrase_id") || time.Now().After(p.expires) || p.stopped.Load() {
		w.WriteHeader(404)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /phrase/add":
		b.add(w, r, p)
	case "GET /phrase/result", "GET /stream":
		select {
		case <-p.ready:
		case <-r.Context().Done():
			return
		case <-time.After(22 * time.Second):
			w.WriteHeader(504)
			return
		}
		if len(p.result) == 0 || p.stopped.Load() {
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/phrase/result" {
			respond(w, map[string]any{"commands": []any{map[string]any{"type": "tts", "blocking": true, "stream_id": p.stream}}, "controls": []any{}})
			return
		}
		if r.URL.Query().Get("stream_id") != p.stream {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Length", strconv.Itoa(len(p.result)))
		if n, err := w.Write(p.result); err == nil && n == len(p.result) {
			p.once.Do(func() { close(p.fetched) })
		}
	default:
		w.WriteHeader(404)
	}
}

func (b *backend) add(w http.ResponseWriter, r *http.Request, p *phrase) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil {
		w.WriteHeader(413)
		return
	}
	q := r.URL.Query()
	n, err := strconv.Atoi(q.Get("chunk_num"))
	if err != nil || n < 0 || n >= 1024 {
		w.WriteHeader(400)
		return
	}
	c := chunk{sha256.Sum256(body), q.Get("last") == "1"}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.current != p || n > len(p.chunks):
		w.WriteHeader(409)
		return
	case n < len(p.chunks):
		if p.chunks[n] != c {
			w.WriteHeader(409)
			return
		}
	case p.sent || len(p.raw)+len(body) > maxInput+65536:
		w.WriteHeader(409)
		return
	default:
		p.raw = append(p.raw, body...)
		p.chunks = append(p.chunks, c)
		if c.last {
			p.sent = true
			select {
			case b.jobs <- p:
			default:
				p.stopped.Store(true)
				w.WriteHeader(503)
				return
			}
		}
	}
	status := 1
	if c.last {
		status = 4
	}
	respond(w, map[string]int{"status": status})
}

// Accept a split Ogg bitstream or one or more complete canonical mono WAVs.
// Never interpret a compressed or malformed payload as PCM.
func decode(raw []byte) ([]byte, error) {
	if bytes.HasPrefix(raw, []byte("OggS")) {
		return audio.Decode(raw)
	}
	var pcm []byte
	for len(raw) > 0 {
		if len(raw) < 44 || !bytes.Equal(raw[:4], []byte("RIFF")) || !bytes.Equal(raw[8:40], wavHeader(0)[8:40]) {
			return nil, errors.New("unsupported WAV")
		}
		n := int(binary.LittleEndian.Uint32(raw[40:]))
		if n <= 0 || n%2 != 0 || n > len(raw)-44 || binary.LittleEndian.Uint32(raw[4:]) != uint32(36+n) {
			return nil, errors.New("bad WAV length")
		}
		pcm = append(pcm, raw[44:44+n]...)
		raw = raw[44+n:]
	}
	return pcm, nil
}
func wavHeader(n int) []byte {
	b := []byte("RIFF....WAVEfmt ....................data....")
	le := binary.LittleEndian
	le.PutUint32(b[4:], uint32(n+36))
	le.PutUint32(b[16:], 16)
	le.PutUint16(b[20:], 1)
	le.PutUint16(b[22:], 1)
	le.PutUint32(b[24:], 16000)
	le.PutUint32(b[28:], 32000)
	le.PutUint16(b[32:], 2)
	le.PutUint16(b[34:], 16)
	le.PutUint32(b[40:], uint32(n))
	return b
}
