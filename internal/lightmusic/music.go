package lightmusic

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type protoValue struct {
	number uint64
	data   []byte
}

func fields(b []byte) (map[int]protoValue, error) {
	m := make(map[int]protoValue)
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 {
			return nil, fmt.Errorf("invalid tag")
		}
		b = b[n:]
		id := int(tag >> 3)
		var v protoValue
		switch tag & 7 {
		case 0:
			x, n := binary.Uvarint(b)
			if n <= 0 {
				return nil, fmt.Errorf("invalid number")
			}
			v.number = x
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return nil, io.ErrUnexpectedEOF
			}
			b = b[8:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) {
				return nil, io.ErrUnexpectedEOF
			}
			v.data = b[n : n+int(l)]
			b = b[n+int(l):]
		case 5:
			if len(b) < 4 {
				return nil, io.ErrUnexpectedEOF
			}
			b = b[4:]
		default:
			return nil, fmt.Errorf("invalid wire type")
		}
		m[id] = v
	}
	return m, nil
}

type musicGate struct {
	mu      sync.Mutex
	allowed atomic.Bool
	enabled atomic.Bool
	profile atomic.Pointer[musicProfile]
	music   bool
	alice   uint64
	known   bool
}

func (g *musicGate) apply(kind uint64, payload []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, e := fields(payload)
	if e != nil {
		return
	}
	switch kind {
	case 84:
		// SimplePlayerState: pause is offered during playback, play when paused.
		previous, wasKnown := g.music, g.known
		typ := f[21].number
		g.music = f[1].number != 0 && f[2].number == 0 && (typ == 1 || typ == 2)
		g.known = true
		if !wasKnown || previous != g.music {
			log.Printf("player: music=%t type=%d pause_available=%d play_available=%d", g.music, typ, f[1].number, f[2].number)
		}
	case 3:
		g.alice = f[1].number
	default:
		return
	}
	next := g.known && g.music && (g.alice == 0 || g.alice == 6)
	old := g.allowed.Swap(next)
	if old != next {
		log.Printf("music gate: active=%t alice=%d", next, g.alice)
	}
}
func watchMusic(ctx context.Context, cfg Config) *musicGate {
	g := &musicGate{}
	go g.watchHA(ctx, cfg)
	go func() {
		for ctx.Err() == nil {
			c, e := net.DialTimeout("tcp4", "127.0.0.1:9875", 3*time.Second)
			if e != nil {
				g.allowed.Store(false)
				if !pause(ctx, 3*time.Second) {
					return
				}
				continue
			}
			closed := make(chan struct{})
			go func() {
				select {
				case <-ctx.Done():
					c.Close()
				case <-closed:
				}
			}()
			g.mu.Lock()
			g.alice = 0
			g.mu.Unlock()
			seen := map[uint64]bool{}
			for {
				var h [4]byte
				if _, e = io.ReadFull(c, h[:]); e != nil {
					break
				}
				size := binary.LittleEndian.Uint32(h[:])
				if size > 4*1024*1024 {
					break
				}
				b := make([]byte, size)
				if _, e = io.ReadFull(c, b); e != nil {
					break
				}
				f, e := fields(b)
				if e != nil {
					continue
				}
				kind := f[253].number
				if !seen[kind] {
					log.Printf("local state kind=%d", kind)
					seen[kind] = true
				}
				if kind == 3 {
					g.apply(kind, f[252].data)
				}
			}
			close(closed)
			c.Close()
			g.allowed.Store(false)
			if !pause(ctx, time.Second) {
				return
			}
		}
	}()
	return g
}
