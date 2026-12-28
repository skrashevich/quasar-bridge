package bridge

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

// A proxy that decodes and reserializes unknown frames would corrupt future
// protocol fields or opaque audio. Exercise the real WebSocket path instead.
func TestProxyPreservesUnknownPayloadAndAuthentication(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" || r.URL.RawQuery != "feature=protobuf" {
			http.Error(w, "lost request context", http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			kind, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), kind, data); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	p := &Proxy{Upstream: "ws" + strings.TrimPrefix(upstream.URL, "http") + "/uni.ws"}
	server := httptest.NewServer(p)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/uni.ws?feature=protobuf", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer fixture-token"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	for _, data := range [][]byte{{0, 255, 1, 2, 128, 254}, []byte(`{"header":{"future":true},"payload":{"token":"not-for-logs"}}`)} {
		if err := c.Write(ctx, websocket.MessageBinary, data); err != nil {
			t.Fatal(err)
		}
		kind, got, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if kind != websocket.MessageBinary || !bytes.Equal(got, data) {
			t.Fatalf("payload changed: kind=%v bytes=%x", kind, got)
		}
	}
}

func TestProxyRejectsUnavailableUpstreamBeforeUpgrade(t *testing.T) {
	p := &Proxy{Upstream: "ws://127.0.0.1:1/uni.ws"}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/uni.ws", nil))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502", w.Code)
	}
}

func TestProxyUpstreamClientUsesTLSResumptionAndHTTP11(t *testing.T) {
	p := &Proxy{Upstream: "wss://uniproxy.alice.yandex.net/uni.ws"}
	hc := p.upstreamHTTPClient()
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.ClientSessionCache == nil || tr.ForceAttemptHTTP2 {
		t.Fatalf("unexpected upstream transport config: %+v", tr)
	}
}

func TestProxyCollectsFragmentedWhisperAndObservesEveryFrame(t *testing.T) {
	t.Setenv("QUASAR_AUTO_WHISPER", "1")
	audio, err := os.ReadFile("testdata/whisper-aperiodic.ogg")
	if err != nil {
		t.Fatal(err)
	}
	in := wire.Decode(cloudGateInput("fragmented-whisper", ""), wire.ClientToServer)
	in.Client.GetEvent().Header.StreamId = new(int64(55))
	frames := [][]byte{aa(in.Client)}
	for i := 0; i < len(audio); i += 509 {
		frames = append(frames, append(binary.BigEndian.AppendUint32(nil, 55), audio[i:min(i+509, len(audio))]...))
	}
	done := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for i := range frames {
			_, b, e := c.Read(r.Context())
			if e != nil {
				t.Error(e)
				return
			}
			if i > 0 && !bytes.Equal(b, frames[i]) {
				t.Error("audio changed")
			}
		}
		close(done)
		c.Read(r.Context())
	}))
	defer up.Close()
	var seen atomic.Int32
	ns := make(chan *Native, 1)
	proxy := &Proxy{Upstream: "ws" + strings.TrimPrefix(up.URL, "http"), Subscriptions: new(SubscriptionMonitor),
		FrameObserver: func(d string, _ websocket.MessageType, data []byte, f wire.Frame) {
			if !bytes.Equal(f.Raw, data) {
				t.Error("observer frame has wrong payload")
			}
			if d == "client" {
				seen.Add(1)
			}
		},
		NewSession: func(ctx context.Context, u, d Sender) Session {
			n := NewNative(ctx, u, d, nil)
			ns <- n
			return n
		}}
	srv := httptest.NewServer(proxy)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	for _, frame := range frames {
		if err := conn.Write(ctx, websocket.MessageBinary, frame); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("forward timeout")
	}
	n := <-ns
	n.mu.Lock()
	request := n.requests["fragmented-whisper"]
	if request == nil {
		n.mu.Unlock()
		t.Fatal("missing active voice request")
	}
	input := bytes.Clone(request.audioInput)
	n.mu.Unlock()
	if got := int(seen.Load()); got != len(frames) {
		t.Errorf("observed %d of %d frames", got, len(frames))
	}
	if !bytes.Equal(audio, input) {
		t.Fatalf("collected %d bytes, want original %d bytes", len(input), len(audio))
	}
	pcm, err := decodeWhisperOpus(input)
	if err != nil {
		t.Fatal(err)
	}
	if !acousticWhisper(pcm).Whisper {
		t.Fatal("fragmentation changed the whisper classification")
	}
}

func TestProxyResumesWebSocketTLS(t *testing.T) {
	resumed := make(chan bool, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("unexpected protocol %s", r.Proto)
		}
		resumed <- r.TLS.DidResume
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		if err := c.Write(r.Context(), websocket.MessageText, []byte("ok")); err != nil {
			t.Error(err)
			return
		}
		_, _, _ = c.Read(r.Context())
	}))
	defer server.Close()
	p := new(Proxy)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	p.upstreamHTTPClient().Transport.(*http.Transport).TLSClientConfig.RootCAs = roots
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for i := range 2 {
		c, _, err := websocket.Dial(ctx, "wss"+strings.TrimPrefix(server.URL, "https"), &websocket.DialOptions{HTTPClient: p.upstreamHTTPClient()})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = c.Read(ctx)
		c.CloseNow()
		if err != nil {
			t.Fatal(err)
		}
		if got := <-resumed; got != (i == 1) {
			t.Fatalf("connection %d resumed=%v", i+1, got)
		}
	}
}

func BenchmarkProxyDecode(b *testing.B) {
	for _, tc := range []struct {
		name string
		dir  wire.Direction
		data []byte
	}{
		{"VoiceInput", wire.ClientToServer, cloudGateInput("bench", "какая погода")},
		{"AliceResponse", wire.ServerToClient, cloudGateResponse("bench")},
		{"Ogg", wire.ClientToServer, append(binary.BigEndian.AppendUint32(nil, 55), speechFixture(55)...)},
		{"Continuation", wire.ClientToServer, append(binary.BigEndian.AppendUint32(nil, 55), make([]byte, 509)...)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				f := decodeFrame(websocket.MessageBinary, tc.data, tc.dir)
				_ = f.Kind()
			}
		})
	}
}
