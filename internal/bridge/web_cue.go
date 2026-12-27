package bridge

import (
	"encoding/binary"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	"google.golang.org/protobuf/proto"
)

var webSearchCueTexts = []string{
	"Секунду.",
	"Сейчас гляну.",
	"Минутку.",
}

const maxWebCueBytes = 64 * 1024

var syntheticCueStreamSeq atomic.Uint32

func nextSyntheticCueStreamID() uint32 {
	// High positive even ID so it never collides with Yandex UniProxy stream IDs (2, 4, 6...).
	return 0x40000000 + 2*syntheticCueStreamSeq.Add(1)
}

type cachedAudioCue struct {
	text       string
	speak      *server.TServerMessage
	rawPages   [][]byte
	durationMS int64
}

type webCueCache struct {
	mu      sync.Mutex
	cues    map[string]*cachedAudioCue
	lastIdx int
}

func newWebCueCache() *webCueCache {
	return &webCueCache{
		cues:    make(map[string]*cachedAudioCue, len(webSearchCueTexts)),
		lastIdx: -1,
	}
}

var defaultWebCueCache = newWebCueCache()

func (c *webCueCache) pickNext() (string, *cachedAudioCue) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(webSearchCueTexts) == 0 {
		return "", nil
	}
	idx := (c.lastIdx + 1) % len(webSearchCueTexts)
	c.lastIdx = idx
	text := webSearchCueTexts[idx]
	return text, c.cues[text]
}

func (c *webCueCache) put(text string, speak *server.TServerMessage, pages [][]byte, durationMS int64) {
	if text == "" || speak == nil || len(pages) == 0 {
		return
	}
	clonedPages := make([][]byte, len(pages))
	for i, pg := range pages {
		cp := make([]byte, len(pg))
		copy(cp, pg)
		clonedPages[i] = cp
	}
	if durationMS < 150 {
		durationMS = 500
	}
	c.mu.Lock()
	c.cues[text] = &cachedAudioCue{
		text:       text,
		speak:      proto.Clone(speak).(*server.TServerMessage),
		rawPages:   clonedPages,
		durationMS: durationMS,
	}
	c.mu.Unlock()
}

func (n *Native) cueCache() *webCueCache {
	if n.webCues != nil {
		return n.webCues
	}
	return defaultWebCueCache
}

// triggerWebSearchCue emits an instant audible cue the moment OpenAI begins a
// live web_search, eliminating 1.5-3.5s of dead air while keeping the Ogg Opus
// stream open for 0ms splicing of the real answer.
func (n *Native) triggerWebSearchCue(p *nativeRequest) {
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || p.streaming || p.soundRequest != nil || p.inputWhisper || p.firstDeltaSeen.Load() {
		n.mu.Unlock()
		return
	}
	if p.stopProgress != nil {
		cancelProg := p.stopProgress
		p.stopProgress = nil
		defer cancelProg()
	}
	cueText, cached := n.cueCache().pickNext()
	if cueText == "" {
		n.mu.Unlock()
		return
	}

	p.local = true
	p.streaming = true
	p.earlyStream = true
	p.listenOnStreamStart = true
	p.responseID = newID()
	ready := make(chan struct{})
	p.streamReady = ready
	gated := p.gated

	if cached != nil {
		streamID := nextSyntheticCueStreamID()
		p.audioStream = streamID
		p.audioStarted = true
		p.ttsInFlight = false
		n.mu.Unlock()

		n.wg.Go(func() {
			if gated {
				n.wg.Go(func() {
					if err := n.sendCancel(p.ctx, p.id); err != nil {
						p.cancel()
					}
				})
			} else {
				if n.ack(p) != nil {
					close(ready)
					p.cancel()
					return
				}
			}
			if n.sendDeferredStart(p) != nil {
				close(ready)
				p.cancel()
				return
			}
			if n.deferredPart(p, "", "", false) != nil {
				close(ready)
				n.abortOpenStream(p)
				p.cancel()
				return
			}
			close(ready)
			n.keepaliveEarlyStream(p)

			n.serverMu.Lock()
			defer n.serverMu.Unlock()
			n.mu.Lock()
			if p.canceled || p.ctx.Err() != nil {
				n.mu.Unlock()
				return
			}
			speak := proto.Clone(cached.speak).(*server.TServerMessage)
			if ev := speak.GetEvent(); ev != nil && ev.Header != nil {
				ev.Header.RefMessageId = p.id
				ev.Header.StreamId = new(int64(streamID))
				if ref := ev.Header.SubRequestRef; ref != nil {
					ref.MessageId = p.id
					ref.RequestId = p.request.GetHeader().GetRequestId()
				}
			}
			speakBytes, err := (wire.Frame{Server: speak, Prefix: []byte("AAPI")}).Marshal()
			if err != nil {
				n.mu.Unlock()
				p.cancel()
				return
			}
			p.audio.next()
			p.audio.source.discardAudio = false
			var outAudio []byte
			for _, raw := range cached.rawPages {
				chunkOut, feedErr := p.audio.feed(raw)
				if feedErr != nil {
					n.mu.Unlock()
					p.cancel()
					return
				}
				outAudio = append(outAudio, chunkOut...)
			}
			if err := p.audio.endSource(); err != nil {
				n.mu.Unlock()
				p.cancel()
				return
			}
			outAudio = append(outAudio, p.audio.flushPending(0, 0)...)
			if p.firstTTSAt.IsZero() {
				p.firstTTSAt = time.Now()
			}
			if !p.ttsInFlight && !p.audioWaiting {
				p.audioWaiting = true
				delay := time.Duration(cached.durationMS) * time.Millisecond
				if delay < 200*time.Millisecond {
					delay = 200 * time.Millisecond
				}
				n.waitAudioAfter(p, delay)
			}
			n.mu.Unlock()

			slog.Info("native_web_search_cue_cached", "request", requestTag(p.id), "stream", streamID, "bytes", len(outAudio))
			if err := n.down(p.ctx, websocket.MessageBinary, speakBytes); err != nil {
				p.cancel()
				return
			}
			if len(outAudio) > 0 {
				if err := n.down(p.ctx, websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, streamID), outAudio...)); err != nil {
					p.cancel()
					return
				}
			}
		})
		return
	}

	// Cache cold: synthesize live via Yandex TTS and capture its TtsSpeak + Ogg pages
	// into the RAM cue cache for all subsequent web_search turns (<5ms, 0 WAN RTT).
	cueID := newID()
	p.ttsID = cueID
	p.ttsInFlight = true
	p.cueCaptureID = cueID
	p.cueCaptureText = cueText
	p.cueCapturePages = nil
	p.cueCaptureBytes = 0
	p.cueCaptureSpeak = nil
	n.tts[cueID] = p
	n.mu.Unlock()

	n.wg.Go(func() {
		if gated {
			if n.sendCancel(p.ctx, p.id) != nil {
				close(ready)
				p.cancel()
				return
			}
		} else {
			if n.ack(p) != nil {
				close(ready)
				p.cancel()
				return
			}
		}
		if n.sendDeferredStart(p) != nil {
			close(ready)
			p.cancel()
			return
		}
		if n.deferredPart(p, "", "", false) != nil {
			close(ready)
			n.abortOpenStream(p)
			p.cancel()
			return
		}
		close(ready)
		n.keepaliveEarlyStream(p)
		slog.Info("native_web_search_cue_live", "request", requestTag(p.id))
		if err := n.sendTtsGenerate(p.ctx, cueID, cueText, false); err != nil {
			n.abortOpenStream(p)
			p.cancel()
			return
		}
		n.armTTSWatchdog(p, cueID, cueText, false)
	})
}

func (n *Native) finishCueCaptureLocked(p *nativeRequest) {
	if p.cueCaptureID == "" || p.cueCaptureSpeak == nil || len(p.cueCapturePages) == 0 {
		p.cueCaptureID = ""
		p.cueCaptureText = ""
		p.cueCaptureSpeak = nil
		p.cueCapturePages = nil
		p.cueCaptureBytes = 0
		return
	}
	durationMS := int64(p.audio.granule / 48)
	n.cueCache().put(p.cueCaptureText, p.cueCaptureSpeak, p.cueCapturePages, durationMS)
	p.cueCaptureID = ""
	p.cueCaptureText = ""
	p.cueCaptureSpeak = nil
	p.cueCapturePages = nil
	p.cueCaptureBytes = 0
}
