package bridge

import (
	"context"
	"crypto/tls"
	"github.com/skrashevich/quasar-bridge/internal/journal"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type Proxy struct {
	Journal       *journal.Writer
	Subscriptions *SubscriptionMonitor
	Upstream      string
	Observer      func(direction string, kind websocket.MessageType, data []byte)
	FrameObserver func(direction string, kind websocket.MessageType, data []byte, frame wire.Frame)
	NewSession    func(context.Context, Sender, Sender) Session

	httpOnce   sync.Once
	httpClient *http.Client
}

func (p *Proxy) upstreamHTTPClient() *http.Client {
	p.httpOnce.Do(func() {
		dialer := &net.Dialer{
			Timeout:       6 * time.Second,
			KeepAlive:     15 * time.Second,
			FallbackDelay: -1, // Skip Happy Eyeballs IPv6 probe stall on IPv4-first speakers.
		}
		p.httpClient = &http.Client{
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           dialer.DialContext,
				ForceAttemptHTTP2:     false, // WebSocket Upgrade requires HTTP/1.1.
				MaxIdleConns:          8,
				MaxIdleConnsPerHost:   4,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   6 * time.Second,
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
type Session interface {
	Client(context.Context, websocket.MessageType, []byte) error
	Server(context.Context, websocket.MessageType, []byte) error
	Close()
}
type frameSession interface {
	ClientFrame(context.Context, websocket.MessageType, []byte, wire.Frame) error
	ServerFrame(context.Context, websocket.MessageType, []byte, wire.Frame) error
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
	var nativeSession *Native
	var private privatePrompts
	var trace *conversation
	downSend := Sender(down.Write)
	if p.Journal != nil {
		p.Journal.EnableAsync()
		trace = newConversation(p.Journal)
		if p.NewSession != nil {
			trace.initialRoute = ""
		}
		downSend = func(ctx context.Context, k websocket.MessageType, data []byte) error {
			if err := down.Write(ctx, k, data); err != nil {
				return err
			}
			if !isRawOggAudioFrame(k, data) && !private.hidden(data, wire.ServerToClient) {
				trace.server(data, true)
			}
			return nil
		}
	}
	if p.NewSession != nil {
		session = p.NewSession(ctx, up.Write, downSend)
		if n, ok := session.(*Native); ok {
			nativeSession = n
			if trace != nil {
				n.OnRoute = trace.route
			}
		}
	}
	if p.Subscriptions != nil {
		session = p.Subscriptions.NewSession(up.Write, downSend, session)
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
			rawAudio := isRawOggAudioFrame(kind, data)
			if rawAudio {
				if session != nil {
					if direction == "client" {
						if nativeSession != nil {
							err = nativeSession.Client(ctx, kind, data)
						} else {
							err = session.Client(ctx, kind, data)
						}
					} else {
						if nativeSession != nil {
							err = nativeSession.Server(ctx, kind, data)
						} else {
							err = session.Server(ctx, kind, data)
						}
					}
					if err != nil {
						return
					}
					continue
				}
				send := Sender(dst.Write)
				if direction == "server" {
					send = downSend
				}
				if err := send(ctx, kind, data); err != nil {
					return
				}
				continue
			}

			// Decode non-audio protobuf frames ONCE and share across journal, observer,
			// subscription monitor, and native session (cuts ARM64 decode CPU ~3.5x).
			decoded := wire.Decode(data, dir)
			if !private.hidden(data, dir) {
				if trace != nil {
					if direction == "client" {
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
						err = fastSession.ClientFrame(ctx, kind, data, decoded)
					} else {
						err = fastSession.ServerFrame(ctx, kind, data, decoded)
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
			send := Sender(dst.Write)
			if direction == "server" {
				send = downSend
			}
			if err := send(ctx, kind, data); err != nil {
				return
			}
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { copyMessages(up, down, "client") })
	wg.Go(func() { copyMessages(down, up, "server") })
	wg.Wait()
}

// isRawOggAudioFrame identifies UniProxy binary audio stream frames ([4-byte streamID]["OggS"...])
// so hot-path handlers skip failing protobuf unmarshals on mic/TTS audio packets.
func isRawOggAudioFrame(k websocket.MessageType, data []byte) bool {
	return k == websocket.MessageBinary && len(data) >= 8 &&
		data[4] == 'O' && data[5] == 'g' && data[6] == 'g' && data[7] == 'S'
}
