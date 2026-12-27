package bridge

import (
	"context"
	"encoding/binary"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	directive "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/directives"
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	deferred "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/streaming"
	"google.golang.org/protobuf/encoding/protowire"
)

// progress starts only after the executor is known. Stop joins the pump so no
// partial can race with the final answer or continue after cancellation.
func (n *Native) progress(p *nativeRequest) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	n.wg.Go(func() {
		defer close(done)
		timer := time.NewTimer(n.ProgressAfter)
		defer timer.Stop()
		select {
		case <-stop:
			return
		case <-p.ctx.Done():
			return
		case <-timer.C:
		}
		n.mu.Lock()
		if p.canceled || p.streaming || p.ctx.Err() != nil {
			n.mu.Unlock()
			return
		}
		p.local = true
		p.streaming = true
		p.responseID = newID()
		p.ttsID = newID()
		p.progressTTS = p.ttsID
		p.progressAudioDone = make(chan struct{})
		n.tts[p.ttsID] = p
		n.mu.Unlock()
		if p.gated {
			if n.sendCancel(p.ctx, p.id) != nil {
				p.cancel()
				return
			}
		} else {
			if n.ack(p) != nil {
				p.cancel()
				return
			}
		}
		if n.beginDeferred(p) != nil {
			p.cancel()
			return
		}
		slog.Info("native_progress_started", "request", requestTag(p.id))
		interval := n.ProgressInterval
		if interval <= 0 {
			interval = 4 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				if err := n.deferredPart(p, "", "", false); err != nil {
					p.cancel()
					return
				}
			}
		}
	})
	var stopOnce sync.Once
	cancelSignal := func() { stopOnce.Do(func() { close(stop) }) }
	n.mu.Lock()
	p.stopProgress = cancelSignal
	n.mu.Unlock()
	return func() { cancelSignal(); <-done }
}
func (p *nativeRequest) applicationID() string {
	if id := p.request.GetHeader().GetRequestId(); id != "" {
		return id
	}
	return p.id
}
func (n *Native) beginDeferred(p *nativeRequest) error {
	if err := n.sendDeferredStart(p); err != nil {
		return err
	}
	if err := n.deferredPart(p, "", "", false); err != nil {
		return err
	}
	// Obtain the provider's actual Opus headers; its speech payload is discarded.
	return n.synthesize(p, "а")
}
func (n *Native) sendDeferredStart(p *nativeRequest) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.listenTurn != p || p.ctx.Err() != nil {
		return context.Canceled
	}
	r := &response.TAliceResponseProto{Header: &response.TAliceResponseProto_THeader{RequestId: new(p.applicationID()), ResponseId: new(p.responseID), DialogId: new(p.request.GetHeader().GetDialogId()), SequenceNumber: new(p.request.GetHeader().GetSequenceNumber())}, VoiceResponse: &response.TAliceResponseProto_TVoiceResponse{HasVoiceResponse: true, OutputSpeech: &response.TAliceResponseProto_TVoiceResponse_TOutputSpeech{Text: new("")}}, Response: &response.TAliceResponseProto_TResponse{IsStreaming: true, Directives: []*directive.TDirective{{Type: "client_action", Name: "tts_play_placeholder"}}}}
	// Station schedules post-speech listening from the initial stream envelope.
	r.VoiceResponse.ShouldListen = n.ShouldListen && p.listenOnStreamStart && !p.silentPlaybackLocked() && !(n.skipListenOnMusicEnabled() && p.musicPlaying) && reply.ListeningAllowed(p.ctx)
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_AliceResponse{AliceResponse: r}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err := n.down(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	if r.VoiceResponse.ShouldListen {
		n.stopListenAbort = context.AfterFunc(p.ctx, func() {
			n.mu.Lock()
			defer n.mu.Unlock()
			n.abortListenLocked(p)
		})
	}
	return nil
}
func (n *Native) deferredPart(p *nativeRequest, text, voice string, last bool) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	base := &deferred.TDeferedAliceResponseProto_TBaseResponse{}
	if last {
		silentPlayback := n.hasSilentPlayback(p)
		suppressMusicListen := n.skipListenOnMusicEnabled() && p.musicPlaying && !endsWithQuestion(text)
		base.ShouldListen = n.ShouldListen && !silentPlayback && !suppressMusicListen && reply.ListeningAllowed(p.ctx)
		if silentPlayback {
			voice = ""
		}
		base.Directives = n.takeSound(p)
	}
	if text != "" {
		base.Text = new(text)
	}
	if err := n.writeDeferredPart(p, base, voice, last); err != nil {
		return err
	}
	n.captureDelivered(p, text, last, len(base.Directives) > 0, true)
	return nil
}
func (n *Native) writeDeferredPart(p *nativeRequest, base *deferred.TDeferedAliceResponseProto_TBaseResponse, voice string, last bool) error {
	partNum := p.partial.Add(1)
	// Older Station SDKs still consume reserved field 2 (Voice), separately
	// from Text. Observed cloud responses send speech deltas here.
	unknown := protowire.AppendTag(nil, 2, protowire.BytesType)
	unknown = protowire.AppendString(unknown, voice)
	base.ProtoReflect().SetUnknown(unknown)
	r := &deferred.TDeferedAliceResponseProto{RequestId: p.applicationID(), ResponsePartialNum: partNum, IsLast: last, TDeferredResponse: &deferred.TDeferedAliceResponseProto_BaseResponse{BaseResponse: base}}
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_DeferredAliceResponse{DeferredAliceResponse: r}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.down(p.ctx, websocket.MessageBinary, b)
}
func (n *Native) finishDeferred(p *nativeRequest, text, voice, speech string) error {
	select {
	case <-p.ctx.Done():
		return p.ctx.Err()
	case <-p.progressAudioDone:
	}
	silentPlayback := n.hasSilentPlayback(p)
	if silentPlayback || !reply.ListeningAllowed(p.ctx) {
		if err := n.revokeMediaListen(p); err != nil {
			return err
		}
	}
	if silentPlayback {
		if err := n.finishSilentAudio(p); err != nil {
			return err
		}
		return n.deferredPart(p, text, voice, true)
	}
	n.mu.Lock()
	p.ttsID = newID()
	n.tts[p.ttsID] = p
	n.mu.Unlock()
	if err := n.deferredPart(p, text, voice, true); err != nil {
		return err
	}
	return n.synthesize(p, speech)
}

// Content audio must start after the silent Dialog player releases its focus.
func (n *Native) finishSilentAudio(p *nativeRequest) error {
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	n.mu.Lock()
	p.audioWaiting = false
	p.audioWaitGen++
	end := p.audio.finishSilence()
	streamID := p.audioStream
	n.mu.Unlock()
	if err := n.down(p.ctx, websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, streamID), end...)); err != nil {
		return err
	}
	m := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{MessageId: p.id, StreamId: int64(streamID), Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.down(p.ctx, websocket.MessageBinary, b)
}

// Called under n.mu after the first synthesized segment closes. Keep the audio
// alive through final TTS synthesis, until its TtsSpeak starts the next segment.
func (n *Native) waitAudio(p *nativeRequest) {
	n.waitAudioAfter(p, 0)
}

// waitAudioAfter must be called under n.mu. A monotonic generation token
// prevents stale initialDelay timers from stacking concurrent silence pumps.
func (n *Native) waitAudioAfter(p *nativeRequest, initialDelay time.Duration) {
	p.audioWaitGen++
	gen := p.audioWaitGen
	n.wg.Go(func() {
		if initialDelay > 0 {
			timer := time.NewTimer(initialDelay)
			defer timer.Stop()
			select {
			case <-p.ctx.Done():
				return
			case <-timer.C:
			}
		}
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				n.serverMu.Lock()
				n.mu.Lock()
				if p.canceled || !p.audioWaiting || p.audioWaitGen != gen {
					n.mu.Unlock()
					n.serverMu.Unlock()
					return
				}
				b := append(binary.BigEndian.AppendUint32(nil, p.audioStream), p.audio.silence()...)
				n.mu.Unlock()
				err := n.down(p.ctx, websocket.MessageBinary, b)
				n.serverMu.Unlock()
				if err != nil {
					p.cancel()
					return
				}
			}
		}
	})
}
