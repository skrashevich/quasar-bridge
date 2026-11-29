package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"github.com/coder/websocket"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"

	"github.com/skrashevich/quasar-bridge/internal/wire"
)

const (
	VoiceOGGMaxBytes   = 192 << 10
	voiceOGGPendingTTL = 30 * time.Second
)

var ErrVoiceOGGPending = errors.New("an Ogg Opus clip is already awaiting VoiceInput")

// VoiceOGGQueue holds one unclaimed clip for a VoiceInput with the issued EventSource.Id.
type VoiceOGGQueue struct {
	mu      sync.Mutex
	pending *voiceOGGClip
}

type voiceOGGClip struct {
	source    string
	audio     []byte
	expires   time.Time
	timer     *time.Timer
	forwarded chan struct{}
}

func (q *VoiceOGGQueue) Enqueue(audio []byte) (source string, forwarded <-chan struct{}, err error) {
	if err := validateVoiceOGG(audio); err != nil {
		return "", nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	if q.pending != nil {
		if now.Before(q.pending.expires) {
			return "", nil, ErrVoiceOGGPending
		}
		q.removePending()
	}
	clip := &voiceOGGClip{source: uuid.NewV4().String(), audio: bytes.Clone(audio), expires: now.Add(voiceOGGPendingTTL), forwarded: make(chan struct{})}
	q.pending = clip
	clip.timer = time.AfterFunc(time.Until(clip.expires), func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.pending == clip {
			q.pending = nil
		}
	})
	return clip.source, clip.forwarded, nil
}

// Discard removes an unclaimed clip when starting its VoiceInput fails.
func (q *VoiceOGGQueue) Discard(source string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending != nil && q.pending.source == source {
		q.removePending()
	}
}

func (q *VoiceOGGQueue) take(source string) *voiceOGGClip {
	if source == "" {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	clip := q.pending
	if clip == nil || clip.source != source {
		return nil
	}
	q.removePending()
	if !time.Now().Before(clip.expires) {
		return nil
	}
	return clip
}

func (q *VoiceOGGQueue) removePending() {
	q.pending.timer.Stop()
	q.pending = nil
}

func validateVoiceOGG(audio []byte) error {
	if len(audio) == 0 || len(audio) > VoiceOGGMaxBytes {
		return errors.New("Ogg Opus body must contain between 1 byte and 192 KiB")
	}
	var ogg oggSpeech
	if _, err := ogg.feed(audio); err != nil {
		return err
	}
	if err := ogg.endSource(); err != nil {
		return err
	}
	if ogg.head[9] != 1 || ogg.head[18] != 0 || !ogg.source.ended || ogg.granule+ogg.pendingSamples > 30*48000 {
		return errors.New("voice Ogg requires a complete mono Opus clip up to 30 seconds")
	}
	return nil
}

func (n *Native) suppressReplacedVoice(f wire.Frame) bool {
	if control := f.Client.GetStreamControl(); control != nil {
		streamID := control.GetStreamId()
		if streamID <= 0 || streamID > 1<<32-1 {
			return false
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		id := uint32(streamID)
		if owner := n.replacedVoice[id]; owner == "" || owner != control.GetMessageId() {
			return false
		}
		if control.GetClose() != nil {
			delete(n.replacedVoice, id)
		}
		return true
	}
	if f.Kind() != "opaque" || len(f.Raw) < 4 {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.replacedVoice[binary.BigEndian.Uint32(f.Raw)] != ""
}

func (n *Native) replaceVoiceOGG(ctx context.Context, f wire.Frame) error {
	e := f.Client.GetEvent()
	voice, h := e.GetVoiceInput(), e.GetHeader()
	streamID := h.GetStreamId()
	if streamID <= 0 || streamID > 1<<32-1 || (voice == nil && e.GetSpeechInput() == nil) {
		return nil
	}
	id := uint32(streamID)
	n.mu.Lock()
	delete(n.replacedVoice, id)
	n.mu.Unlock()
	if voice == nil || voice.GetFormat() != "audio/opus" {
		return nil
	}
	clip := n.VoiceOGG.take(voice.GetEventSource().GetId())
	if clip == nil {
		return nil
	}
	audio := clip.audio

	n.mu.Lock()
	if n.replacedVoice == nil {
		n.replacedVoice = make(map[uint32]string)
	}
	n.replacedVoice[id] = h.GetMessageId()
	n.mu.Unlock()
	for start := 0; start < len(audio); start += 4096 {
		end := min(start+4096, len(audio))
		data := append(binary.BigEndian.AppendUint32(nil, id), audio[start:end]...)
		if err := n.up(ctx, websocket.MessageBinary, data); err != nil {
			return err
		}
	}
	control := &stream.TStreamControl{StreamId: streamID, MessageId: h.GetMessageId(), Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}}
	message := &client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: control}}
	end, err := (wire.Frame{Client: message, Prefix: f.Prefix}).Marshal()
	if err != nil {
		return err
	}
	if err := n.up(ctx, websocket.MessageBinary, end); err != nil {
		return err
	}
	close(clip.forwarded)
	slog.Info("voice_ogg_replaced", "request", requestTag(h.GetMessageId()), "stream", streamID, "bytes", len(audio))
	return nil
}
