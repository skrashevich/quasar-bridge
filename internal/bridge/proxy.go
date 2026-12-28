package bridge

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/journal"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

type Proxy struct {
	Journal       *journal.Writer
	Subscriptions *SubscriptionMonitor
	Upstream      string
	Observer      func(direction string, kind websocket.MessageType, data []byte)
	// FrameObserver borrows the decoded message until the callback returns.
	// The session may rewrite it afterwards.
	FrameObserver func(direction string, kind websocket.MessageType, data []byte, frame wire.Frame)
	NewSession    func(context.Context, Sender, Sender) Session

	httpOnce   sync.Once
	httpClient *http.Client
}

func (p *Proxy) upstreamHTTPClient() *http.Client {
	p.httpOnce.Do(func() {
		dialer := &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 15 * time.Second,
		}
		p.httpClient = &http.Client{
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           dialer.DialContext,
				ForceAttemptHTTP2:     false, // WebSocket Upgrade requires HTTP/1.1.
				MaxIdleConns:          8,
				MaxIdleConnsPerHost:   4,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 0,
				TLSClientConfig: &tls.Config{
					MinVersion:         tls.VersionTLS12,
					ClientSessionCache: tls.NewLRUClientSessionCache(32),
				},
			},
		}
	})
	return p.httpClient
}

type Sender func(context.Context, websocket.MessageType, []byte) error
type frameSender func(context.Context, websocket.MessageType, wire.Frame) error

type Session interface {
	Client(context.Context, websocket.MessageType, []byte) error
	Server(context.Context, websocket.MessageType, []byte) error
	Close()
}
type frameSession interface {
	ClientFrame(context.Context, websocket.MessageType, wire.Frame) error
	ServerFrame(context.Context, websocket.MessageType, wire.Frame) error
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(p.Upstream)
	if err != nil || u.Host == "" {
		http.Error(w, "invalid upstream", http.StatusBadGateway)
		return
	}
	if r.URL.RawQuery != "" {
		if u.RawQuery != "" {
			u.RawQuery += "&"
		}
		u.RawQuery += r.URL.RawQuery
	}
	headers := r.Header.Clone()
	for _, key := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol"} {
		headers.Del(key)
	}
	var protocols []string
	for value := range strings.SplitSeq(r.Header.Get("Sec-WebSocket-Protocol"), ",") {
		if value = strings.TrimSpace(value); value != "" {
			protocols = append(protocols, value)
		}
	}
	dialCtx, dialCancel := context.WithTimeout(r.Context(), 15*time.Second)
	up, _, err := websocket.Dial(dialCtx, u.String(), &websocket.DialOptions{
		HTTPClient:   p.upstreamHTTPClient(),
		HTTPHeader:   headers,
		Subprotocols: protocols,
	})
	dialCancel()
	if err != nil {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer up.CloseNow()
	var selected []string
	if proto := up.Subprotocol(); proto != "" {
		selected = []string{proto}
	}
	down, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: selected, OriginPatterns: []string{u.Hostname()}})
	if err != nil {
		return
	}
	defer down.CloseNow()
	down.SetReadLimit(8 << 20)
	up.SetReadLimit(8 << 20)
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	var session Session
	var private privatePrompts
	var trace *conversation
	downSend := Sender(down.Write)
	// Reuse the parsed message only when delivering the original bytes. Native
	// also sends rewritten and locally generated responses through downSend.
	sendFrame := func(ctx context.Context, k websocket.MessageType, f wire.Frame) error {
		if err := down.Write(ctx, k, f.Raw); err != nil {
			return err
		}
		if trace != nil && trace.writer.Enabled() && !private.hidden(f, wire.ServerToClient) {
			trace.serverFrame(f, true)
		}
		return nil
	}
	if p.Journal != nil {
		trace = newConversation(p.Journal)
		if p.NewSession != nil {
			trace.initialRoute = ""
		}
		downSend = func(ctx context.Context, k websocket.MessageType, data []byte) error {
			if !trace.writer.Enabled() {
				return down.Write(ctx, k, data)
			}
			return sendFrame(ctx, k, decodeFrame(k, data, wire.ServerToClient))
		}
	}
	if p.NewSession != nil {
		session = p.NewSession(ctx, up.Write, downSend)
		if n, ok := session.(*Native); ok && trace != nil {
			n.OnRoute = trace.route
			n.downFrame = sendFrame
		}
	}
	if p.Subscriptions != nil {
		session = p.Subscriptions.newSession(up.Write, downSend, session, sendFrame)
	}
	if session != nil {
		defer session.Close()
	}
	fastSession, _ := session.(frameSession)
	copyMessages := func(dst, src *websocket.Conn, direction string) {
		defer cancel()
		dir := wire.ServerToClient
		if direction == "client" {
			dir = wire.ClientToServer
		}
		for {
			kind, data, err := src.Read(ctx)
			if err != nil {
				return
			}
			decoded := decodeFrame(kind, data, dir)
			if !private.hidden(decoded, dir) {
				if trace != nil {
					if dir == wire.ClientToServer {
						trace.clientFrame(decoded)
					} else {
						trace.serverFrame(decoded, false)
					}
				}
				if p.FrameObserver != nil {
					p.FrameObserver(direction, kind, data, decoded)
				} else if p.Observer != nil {
					p.Observer(direction, kind, data)
				}
			}
			if session != nil {
				if fastSession != nil {
					if direction == "client" {
						err = fastSession.ClientFrame(ctx, kind, decoded)
					} else {
						err = fastSession.ServerFrame(ctx, kind, decoded)
					}
				} else if direction == "client" {
					err = session.Client(ctx, kind, data)
				} else {
					err = session.Server(ctx, kind, data)
				}
				if err != nil {
					return
				}
				continue
			}
			if dir == wire.ServerToClient {
				err = sendFrame(ctx, kind, decoded)
			} else {
				err = dst.Write(ctx, kind, data)
			}
			if err != nil {
				return
			}
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { copyMessages(up, down, "client") })
	wg.Go(func() { copyMessages(down, up, "server") })
	wg.Wait()
}

// IsStreamFrame recognizes binary audio without parsing protobuf.
// Stream IDs usually start with a zero byte, which cannot start a protobuf
// field. This also covers continuation chunks with no Ogg page header.
func IsStreamFrame(k websocket.MessageType, data []byte) bool {
	return k == websocket.MessageBinary && (len(data) >= 4 && data[0] == 0 || len(data) >= 8 && string(data[4:8]) == "OggS")
}

func decodeFrame(k websocket.MessageType, data []byte, d wire.Direction) wire.Frame {
	if IsStreamFrame(k, data) {
		return wire.Frame{Raw: data}
	}
	return wire.Decode(data, d)
}
