package bridge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	asrcommon "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	cancellation "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/cancel_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	continuation "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/continue_request"
	ack "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/input_start_ack"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_generate"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	"google.golang.org/protobuf/proto"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/sound"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

type Resolution struct {
	private bool
	Route   string
	Answer  string
	speech  string // Optional TTS text with markup, separate from the displayed answer.
}
type Resolver interface {
	Resolve(context.Context, string) (Resolution, error)
}
type RoutedResolver interface {
	Decide(context.Context, string) RouteDecision
	ResolveDecision(context.Context, string, RouteDecision) (Resolution, error)
}
type FallbackResolver interface {
	Fallback(context.Context, string) (Resolution, error)
}

type nativeRequest struct {
	speech                          *localSpeech
	private, afterSpeech            bool
	listening                       bool
	audioInput                      []byte
	inputTiming                     speechTiming
	audioInputDone                  bool
	inputWhisper                    bool
	whisperDone                     chan struct{} // closed after publishing inputWhisper, nil when disabled
	streaming                       bool
	listenOnStreamStart             bool
	partial                         uint32
	responseID                      string
	final                           bool
	aggregateSeen                   bool
	aggregateFinalSeen              bool
	header                          *header.TEventHeader
	isText                          bool
	ttsStarted                      bool
	gated                           bool
	input                           []byte
	id                              string
	request                         *request.TAliceRequestProto
	text                            string
	route                           string
	ctx                             context.Context
	cancel                          context.CancelFunc
	started, canceled, local, cloud bool
	outputPending                   bool
	cloudFrames                     []cloudFrame
	cloudBytes                      int
	continuation                    []byte
	ttsID                           string
	progressTTS                     string
	markedTTS                       bool // <speaker> can produce chained Opus streams.
	audio                           oggSpeech
	audioIsProgress                 bool
	audioStarted                    bool
	audioStream                     uint32
	audioWaiting                    bool
	progressAudioDone               chan struct{}
	earlyAudio                      bool
	spokenPrefix                    string
	firstSpeechAt                   time.Time
	streamStart                     time.Time
	soundRequest                    *sound.Request
	soundDirective                  *soundDirective
	soundSealed                     bool
	expires                         *time.Timer
}
type Native struct {
	voice            VoicePolicy
	voiceStreams     map[uint32]*localSpeech
	extensions       ExtensionHost
	connectionScope  string
	ctx              context.Context
	cancel           context.CancelFunc
	up, down         Sender
	resolver         Resolver
	mu               sync.Mutex
	listenTurn       *nativeRequest // Most recently accepted input on this speaker connection.
	stopListenAbort  func() bool    // Non-nil only after this turn actually sent ShouldListen.
	serverMu         sync.Mutex     // Orders inbound output and pending response replay.
	requests         map[string]*nativeRequest
	tts              map[string]*nativeRequest
	streams          map[uint32]*nativeRequest
	blocked          map[uint32]*nativeRequest
	cloudStreams     map[uint32]*nativeRequest
	cloudBytes       int
	wg               sync.WaitGroup
	OnRoute          func(id, route string)
	onLocalText      func(id, text string)
	GateText         bool
	ShouldListen     bool
	DecisionDelay    time.Duration
	StreamingTTS     bool
	WarmToken        func(context.Context)
	WarmConnection   func(context.Context)
	ProgressAfter    time.Duration
	ProgressInterval time.Duration
}

func NewNative(ctx context.Context, up, down Sender, resolver Resolver) *Native {
	ctx, cancel := context.WithCancel(ctx)
	ctx = sound.WithOutput(ctx, &sound.Output{Done: ctx.Done()})
	var extensions ExtensionHost
	if engine, ok := resolver.(*Engine); ok {
		extensions = engine.Extensions
	}
	return &Native{extensions: extensions, connectionScope: newID(), ctx: ctx, cancel: cancel, up: up, down: down, resolver: resolver, ShouldListen: true, requests: map[string]*nativeRequest{}, tts: map[string]*nativeRequest{}, streams: map[uint32]*nativeRequest{}, blocked: map[uint32]*nativeRequest{}, cloudStreams: map[uint32]*nativeRequest{}}
}
func (n *Native) Close() {
	n.cancel()
	n.mu.Lock()
	n.disarmListenLocked()
	n.listenTurn = nil
	for _, p := range n.requests {
		n.finishListening(p)
		p.canceled = true
		p.cancel()
		p.expires.Stop()
		n.takeCloudLocked(p, false)
	}
	n.mu.Unlock()
	n.wg.Wait()
}
func (n *Native) Client(ctx context.Context, k websocket.MessageType, data []byte) error {
	if err := n.ctx.Err(); err != nil {
		return err
	}
	if n.voice.privateInput() && k == websocket.MessageBinary {
		if known, cloud := n.inputBytes(data); known {
			if cloud {
				return n.up(ctx, k, data)
			}
			return nil
		}
	}
	if k == websocket.MessageBinary {
		n.collectWhisperAudio(data)
	}
	f := wire.Decode(data, wire.ClientToServer)
	if n.voice.privateInput() {
		if handled, err := n.voiceControl(ctx, f); handled {
			return err
		}
	}
	if f.Client == nil || f.Client.GetEvent() == nil {
		return n.up(ctx, k, data)
	}
	e := f.Client.GetEvent()
	if stat := e.GetRequestStat(); stat != nil {
		kind := "none"
		raw := strings.ToLower(stat.GetError())
		if raw != "" {
			kind = "other"
			if strings.Contains(raw, "timeout") || strings.Contains(raw, "timed out") || strings.Contains(raw, "deadline") {
				kind = "timeout"
			} else if strings.Contains(raw, "cancel") {
				kind = "canceled"
			}
		}
		timestamps := stat.GetTimestamps()
		reported := func(value string) bool { return value != "" && value != "0" }
		slog.Info("native_playback_status", "request", requestTag(stat.GetRequestMessageId()), "error_class", kind, "playback_reported", reported(timestamps.GetOnSoundPlayerBeginTime()) || reported(timestamps.GetOnPlayerBegin()), "finished_reported", reported(timestamps.GetOnSoundPlayerEndTime()) || reported(timestamps.GetOnPlayerEnd()))
	}
	var req *request.TAliceRequestProto
	switch f.Kind() {
	case "TextInput":
		req = e.GetTextInput()
	case "VoiceInput":
		req = e.GetVoiceInput()
	case "SpeechInput":
		req = e.GetSpeechInput()
	}
	if req != nil {
		if event, owned := decodeTrackEvent(req.GetRequest().GetEvent()); owned {
			return n.trackEvent(req, e.GetHeader().GetMessageId(), event)
		}
	}
	if req != nil && f.Kind() == "TextInput" && strings.TrimSpace(req.GetRequest().GetEvent().GetText()) == "" {
		return n.up(ctx, k, data)
	}
	if req != nil {
		id := e.GetHeader().GetMessageId()
		if id == "" {
			if n.voice.privateInput() {
				return nil
			}
			return n.up(ctx, k, data)
		}
		scope := "connection:" + n.connectionScope
		if id := req.GetApplication().GetDeviceId(); id != "" {
			scope = "device:" + id
		} else if id := req.GetApplication().GetUuid(); id != "" {
			scope = "uuid:" + id
		}
		pctx, cancel := context.WithTimeout(dialogue.WithSpeaker(n.ctx, scope), 90*time.Second)
		pctx = context.WithValue(pctx, commandOriginKey{}, commandOrigin{RequestID: cmp.Or(req.GetHeader().GetRequestId(), id), InputType: f.Kind(), logTag: requestTag(id)})
		if tag := req.GetEventSource().GetId(); e.GetVoiceInput() != nil && tag != "" {
			pctx = context.WithValue(pctx, wakewordTagKey{}, tag)
		}
		pctx = reply.WithPolicy(pctx)
		playerState := nativePlaybackState(req)
		pctx = sound.WithPlaybackState(pctx, playerState)
		slog.Info("native_player_state", "request", requestTag(id), "present", playerState.Present, "player_state", playerState.PlayerState, "offset_known", playerState.OffsetKnown, "offset_ms", playerState.OffsetMS, "has_stream", playerState.StreamID != "", "stream_tag", requestTag(playerState.StreamID))
		p := &nativeRequest{id: id, request: proto.Clone(req).(*request.TAliceRequestProto), text: req.GetRequest().GetEvent().GetText(), ctx: pctx, cancel: cancel, outputPending: true}
		p.ctx = sound.WithPlayer(p.ctx, func(ctx context.Context, request sound.Request) error {
			return n.queueSound(ctx, p, request)
		})
		p.header = proto.Clone(e.GetHeader()).(*header.TEventHeader)
		p.isText = f.Kind() == "TextInput"
		p.input = append([]byte{}, data...)
		p.gated = !p.isText || n.GateText

		slog.Info("native_request_shape", "request", requestTag(id), "has_spotter", req.GetSpotterPhrase() != "", "text_bytes", len(p.text), "event_type", req.GetRequest().GetEvent().GetType().String(), "stream", e.GetHeader().GetStreamId(), "unknown_request_bytes", len(req.ProtoReflect().GetUnknown()), "payload_bytes", len(req.GetRequest().GetEvent().GetPayloadRaw()))
		n.mu.Lock()
		if n.requests[id] != nil {
			n.mu.Unlock()
			cancel()
			return nil
		}
		if len(n.requests) >= 128 {
			n.mu.Unlock()
			cancel()
			return errors.New("too many pending native requests")
		}
		if preparer, ok := n.resolver.(interface {
			Prepare(context.Context) context.Context
		}); ok {
			p.ctx = preparer.Prepare(p.ctx)
		}
		p.expires = time.AfterFunc(90*time.Second, func() {
			n.serverMu.Lock()
			defer n.serverMu.Unlock()
			n.mu.Lock()
			defer n.mu.Unlock()
			n.finishListening(p)
			p.canceled = true
			p.cancel()
			if n.listenTurn == p {
				n.abortListenLocked(p)
				n.listenTurn = nil
			}
			if len(p.cloudFrames) > 0 || n.hasCloudStreamLocked(p) {
				// Expiry cannot release an orphaned TTS stream to the speaker.
				// Fail this connection closed instead of keeping unbounded tombstones.
				n.cancel()
			}
			n.takeCloudLocked(p, false)
			delete(n.requests, p.id)
			delete(n.tts, p.ttsID)
			delete(n.tts, p.progressTTS)
			for stream, q := range n.blocked {
				if q == p {
					delete(n.blocked, stream)
				}
			}
			for stream, q := range n.streams {
				if q == p {
					delete(n.streams, stream)
				}
			}
		})
		var speechCtx context.Context
		if !p.isText && n.voice.privateInput() {
			rule := n.voice.selectInput(req.GetEventSource().GetId(), req.GetSpotterPhrase())
			key := uint32(p.header.GetStreamId())
			if n.voiceStreams == nil {
				n.voiceStreams = map[uint32]*localSpeech{}
			}
			if old := n.voiceStreams[key]; old != nil {
				old.cancel()
				old.end()
			}
			if len(n.voiceStreams) >= 128 {
				n.mu.Unlock()
				cancel()
				return errors.New("too many voice streams")
			}
			if rule.Mode != VoiceCloud {
				s := &localSpeech{rule: rule, waitUntil: time.Now().Add(750 * time.Millisecond), pcm: make(chan []byte, 96)}
				speechCtx, s.cancel = context.WithTimeout(p.ctx, 35*time.Second)
				p.gated, p.audioInputDone, p.speech, p.input, p.text = false, true, s, nil, ""
			}
			n.voiceStreams[key] = p.speech
		}
		n.requests[id] = p
		n.disarmListenLocked()
		n.listenTurn = p
		if n.WarmConnection != nil && !p.isText && !p.offline() && !n.voice.Offline() {
			n.WarmConnection(n.ctx)
		}
		if n.WarmToken != nil && !p.offline() && !n.voice.Offline() {
			n.WarmToken(n.ctx)
		}
		if !p.isText {
			p.listening = true
			n.notify(p, "listening.started")
		}
		n.mu.Unlock()
		if p.speech != nil {
			return n.startRecognition(p, speechCtx)
		}
		if p.gated {
			gated, err := wire.EnableApproval(f)
			if err != nil {
				return err
			}
			if err := n.up(ctx, k, gated); err != nil {
				return err
			}
		}
		// The original input stays local until routing has selected exactly one executor.
		n.maybeResolve(p)
		return nil
	}
	if c := e.GetContinueRequest(); c != nil {
		n.mu.Lock()
		p := n.requests[c.GetRequestMessageId()]
		if p != nil && (p.canceled || p.local || p.speech != nil) {
			n.mu.Unlock()
			return nil
		}
		if p != nil && !p.cloud {
			if p.continuation != nil {
				n.mu.Unlock()
				return nil
			}
			p.continuation = append([]byte{}, data...)
			n.mu.Unlock()
			n.maybeResolve(p)
			return nil
		}
		n.mu.Unlock()
	}
	if c := e.GetCancelRequest(); c != nil {
		n.mu.Lock()
		p := n.requests[c.GetRequestMessageId()]
		ttsID := ""
		if p != nil {
			n.finishListening(p)
			p.canceled = true
			p.cancel()
			n.abortListenLocked(p)
			n.takeCloudLocked(p, true)
			ttsID = p.ttsID
		}
		n.mu.Unlock()
		if ttsID != "" && (p.speech == nil || p.speech.rule.Mode != VoiceOffline) {
			_ = n.sendCancel(ctx, ttsID)
		}
		if p != nil && p.speech != nil {
			return nil
		}
	}
	return n.up(ctx, k, data)
}
func (n *Native) findLocked(h *header.TEventHeader) (*nativeRequest, bool) {
	if h == nil {
		return nil, false
	}
	for _, id := range []string{h.GetRefMessageId(), h.GetSubRequestRef().GetMessageId(), h.GetSubRequestRef().GetRequestId()} {
		if p := n.tts[id]; p != nil {
			return p, true
		}
		if p := n.requests[id]; p != nil {
			return p, false
		}
		if id != "" {
			for _, p := range n.requests {
				if p.request.GetHeader().GetRequestId() == id {
					return p, false
				}
			}
		}
	}
	return nil, false
}
func (n *Native) Server(ctx context.Context, k websocket.MessageType, data []byte) error {
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	if err := n.ctx.Err(); err != nil {
		return err
	}
	if held, err := n.holdCloud(wire.Decode(data, wire.ServerToClient), k, data); held || err != nil {
		return err
	}
	return n.server(ctx, k, data)
}

func (n *Native) server(ctx context.Context, k websocket.MessageType, data []byte) error {
	f := wire.Decode(data, wire.ServerToClient)
	if f.Server == nil {
		if len(data) >= 4 {
			n.mu.Lock()
			p := n.streams[binary.BigEndian.Uint32(data)]
			drop := n.blocked[binary.BigEndian.Uint32(data)] != nil || (p != nil && p.canceled)
			if p != nil && (p.streaming || p.markedTTS) && !drop {
				before := p.audio.granule
				out, err := p.audio.feed(data[4:])
				if err == nil && len(out) > 0 {
					err = n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, p.audioStream), out...))
					if err == nil && p.audio.granule > before {
						p.noteFirstAudio()
					}
				}
				if err != nil {
					p.cancel()
					n.abortListenLocked(p)
				}
				n.mu.Unlock()
				return err
			}
			n.mu.Unlock()
			if drop {
				return nil
			}
		}
		return n.down(ctx, k, data)
	}
	if sc := f.Server.GetStreamControl(); sc != nil {
		n.mu.Lock()
		if n.blocked[uint32(sc.GetStreamId())] != nil {
			if sc.GetClose() != nil {
				delete(n.blocked, uint32(sc.GetStreamId()))
			}
			n.mu.Unlock()
			return nil
		}
		p := n.tts[sc.GetMessageId()]
		if p == nil {
			p = n.streams[uint32(sc.GetStreamId())]
		}
		if sc.GetClose() != nil {
			delete(n.streams, uint32(sc.GetStreamId()))
		}
		original := n.requests[sc.GetMessageId()]
		if p != nil {
			if p.canceled {
				n.mu.Unlock()
				return nil
			}
			if close := sc.GetClose(); close != nil && close.GetReason() != stream.TStreamControl_TActionClose_OK && p.streaming {
				n.abortListenLocked(p)
				p.cancel()
			}
			if (p.streaming || p.markedTTS) && sc.GetClose() != nil {
				if err := p.audio.endSource(); err != nil {
					p.cancel()
					n.abortListenLocked(p)
					n.mu.Unlock()
					return err
				}
				if (p.audioIsProgress || p.earlyAudio) && sc.GetClose().GetReason() == 0 {
					if tail := p.audio.flushPending(0, 0); len(tail) > 0 {
						if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, p.audioStream), tail...)); err != nil {
							n.mu.Unlock()
							return err
						}
						p.noteFirstAudio()
					}
					if !p.audioWaiting {
						p.audioWaiting = true
						n.waitAudio(p)
						close(p.progressAudioDone)
					}
					n.mu.Unlock()
					return nil
				}
				end := p.audio.finish()
				if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, p.audioStream), end...)); err != nil {
					n.mu.Unlock()
					return err
				}
				sc.StreamId = int64(p.audioStream)
			}
			sc.MessageId = p.id
			finalSpeech := sc.GetClose() != nil && (!p.streaming || !p.audioIsProgress)
			out, err := f.Marshal()
			if err != nil {
				n.abortListenLocked(p)
				n.mu.Unlock()
				return err
			}
			err = n.down(ctx, k, out)
			if err != nil {
				n.abortListenLocked(p)
			} else if finalSpeech && sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
				if n.listenTurn == p {
					n.disarmListenLocked()
				}
				n.notify(p, "speech.finished")
				if p.afterSpeech {
					err = n.finishPlaybackLocked(p)
				}
				if err == nil {
					reply.Delivered(p.ctx)
				}
			}
			n.mu.Unlock()
			return err
		}
		drop := original != nil && original.local && (original.header.StreamId == nil || sc.GetStreamId() != original.header.GetStreamId())
		n.mu.Unlock()
		if drop {
			return nil
		}
		return n.down(ctx, k, data)
	}
	e := f.Server.GetEvent()
	if e == nil {
		return n.down(ctx, k, data)
	}

	n.mu.Lock()
	if f.Kind() == "TtsSpeak" {
		delete(n.streams, uint32(e.GetHeader().GetStreamId()))
		delete(n.blocked, uint32(e.GetHeader().GetStreamId()))
	}
	p, isTTS := n.findLocked(e.GetHeader())
	if r := e.GetAliceResponse(); r != nil {
		var ds []string
		for _, d := range r.GetResponse().GetDirectives() {
			ds = append(ds, d.GetType()+":"+d.GetName())
		}

		slog.Info("native_cloud_shape", "matched", p != nil, "directives", ds, "cards", len(r.GetResponse().GetCards()), "voice_text_bytes", len(r.GetVoiceResponse().GetOutputSpeech().GetText()))
	}
	if p == nil {
		n.mu.Unlock()
		return n.down(ctx, k, data)
	}
	if p.speech != nil && !isTTS && e.GetInputStartAck() != nil {
		n.mu.Unlock()
		return nil
	}
	if isTTS {
		if p.canceled {
			if e.GetTtsSpeak() != nil {
				n.blocked[uint32(e.GetHeader().GetStreamId())] = p
			}
			n.mu.Unlock()
			return nil
		}
		if e.GetEventException() != nil {
			h := e.GetHeader()
			ref := h.GetSubRequestRef()
			current := p.ttsID == h.GetRefMessageId() || p.ttsID == ref.GetMessageId() || p.ttsID == ref.GetRequestId()
			// The progress synthesis can already be finished while its ID is still current.
			if !current || (p.ttsID == p.progressTTS && p.audioWaiting) {
				n.mu.Unlock()
				return nil
			}
			n.finishListening(p)
			p.canceled = true
			p.cancel()
			n.abortListenLocked(p)
			n.takeCloudLocked(p, true)
		}
		e.Header.RefMessageId = p.id
		if ref := e.Header.SubRequestRef; ref != nil {
			ref.MessageId = p.id
			ref.RequestId = p.request.GetHeader().GetRequestId()
		}
		if e.GetTtsSpeak() != nil {
			if p.ttsID != p.progressTTS && p.firstSpeechAt.IsZero() {
				n.notify(p, "speech.started")
			}
			n.streams[uint32(e.Header.GetStreamId())] = p
			if p.streaming || p.markedTTS {
				if e.GetTtsSpeak().GetFormat() != "audio/opus" {
					p.cancel()
					n.abortListenLocked(p)
					n.mu.Unlock()
					return errors.New("joining speech segments requires Opus")
				}
				p.audioIsProgress = p.ttsID == p.progressTTS
				p.audio.next()
				p.audio.source.discardAudio = p.audioIsProgress
				if p.audioStarted {
					p.audioWaiting = false
					n.mu.Unlock()
					return nil
				}
				p.audioStream = uint32(e.Header.GetStreamId())
				p.audioStarted = true
			}
			slog.Info("native_tts_ready", "request", requestTag(p.id), "format", e.GetTtsSpeak().GetFormat(), "stream", e.Header.GetStreamId())
		}
		n.mu.Unlock()
		out, err := f.Marshal()
		if err != nil {
			return err
		}
		return n.down(ctx, k, out)
	}

	if f.Kind() == "TtsSpeak" {
		p.ttsStarted = true
		stream := uint32(e.GetHeader().GetStreamId())
		if n.cloudStreams[stream] == nil && !p.local && !p.canceled {
			n.cloudStreams[stream] = p
		}
		if p.local || p.canceled {
			n.blocked[stream] = p
		}
	}
	if p.local || p.canceled {
		n.mu.Unlock()
		return nil
	}
	if r := e.GetAliceResponse(); r != nil && p.cloud && !p.ttsStarted && canReplaceResponse(r) {
		text := ""
		for _, card := range r.GetResponse().GetCards() {
			text += card.GetText() + " "
		}
		if strings.TrimSpace(text) == "" {
			text = r.GetVoiceResponse().GetOutputSpeech().GetText()
		}

		if resolver, ok := n.resolver.(FallbackResolver); ok && n.isRefusal(text) {
			p.local = true
			if n.OnRoute != nil {
				n.OnRoute(p.id, "llm")
			}
			p.ttsID = newID()
			n.tts[p.ttsID] = p
			query := p.text
			n.mu.Unlock()
			n.wg.Go(func() {
				result, err := resolver.Fallback(p.ctx, query)
				if p.ctx.Err() != nil {
					return
				}
				if errors.Is(err, context.Canceled) {
					n.discardStale(p)
					return
				}
				if err != nil {
					n.discardSound(p)
					result.Answer = "Сейчас не получилось получить ответ локальной модели."
				}
				_ = n.sendCancel(p.ctx, p.id)
				if err := n.reply(p, result); err != nil {
					slog.Warn("native_reply_failed", "request", requestTag(p.id))
				}
				slog.Info("native_fallback", "request", requestTag(p.id), "route", "llm")
			})
			return nil
		}
		// A text-only cloud answer has no audio stream for the speaker.
		// Use the normal reply path only for a bare text card without actions.
		if p.speech != nil && !r.GetVoiceResponse().GetHasVoiceResponse() && len(r.GetResponse().GetDirectives()) == 0 && strings.TrimSpace(text) != "" {
			p.local = true
			p.ttsID = newID()
			n.tts[p.ttsID] = p
			n.mu.Unlock()
			n.wg.Go(func() {
				if err := n.reply(p, Resolution{Route: "yandex", Answer: strings.TrimSpace(text)}); err != nil {
					p.cancel()
				}
			})
			return nil
		}
	}
	emptyFinal := false
	switch f.Kind() {
	case "ServerRequestReady":
		slog.Info("native_server_ready", "request", requestTag(p.id))
	case "AsrResult":
		asr := e.GetAsrResult()
		aggregate := asr.GetAggregatedRecognition()
		if aggregate != nil && (!p.aggregateSeen || (aggregate.GetIsFinal() && !p.aggregateFinalSeen)) {
			p.aggregateSeen = true
			p.aggregateFinalSeen = p.aggregateFinalSeen || aggregate.GetIsFinal()
			slog.Info("native_asr_aggregate", "request", requestTag(p.id), "end_of_utt", asr.GetEndOfUtt(), "aggregate_present", true, "aggregate_final", aggregate.GetIsFinal(), "aggregate_index", aggregate.GetIndex(), "aggregate_text_bytes", len(aggregate.GetRecognizedText()))
		}
		if asr.GetEndOfUtt() {
			p.inputTiming.final = time.Now()
			n.finishListening(p)
			p.final = true
			slog.Info("native_asr_final", "request", requestTag(p.id), "hypotheses", len(asr.GetRecognition()), "code", asr.GetResponseCode().String(), "aggregate_present", aggregate != nil, "aggregate_final", aggregate.GetIsFinal(), "aggregate_index", aggregate.GetIndex(), "aggregate_text_bytes", len(aggregate.GetRecognizedText()))
		}
		if asr.GetEndOfUtt() && len(asr.GetRecognition()) > 0 {
			r := asr.GetRecognition()[0]
			p.text = r.GetNormalized()
			if p.text == "" {
				var words []string
				for _, w := range r.GetWords() {
					words = append(words, w.GetValue())
				}
				p.text = strings.Join(words, " ")
			}
		}
		emptyFinal = !p.started && asr.GetEndOfUtt() && asr.GetResponseCode() == asrcommon.EAsrResponseCode_OK && strings.TrimSpace(p.text) == ""

	}
	n.mu.Unlock()
	if emptyFinal {
		if listener, ok := n.resolver.(interface{ EmptyInput(context.Context) }); ok {
			listener.EmptyInput(p.ctx)
		}
	}
	n.maybeResolve(p)
	// Limit policy changes to replies correlated to this input. Unknown
	// events, pushes and unmodified frames pass through byte-for-byte.
	if !n.ShouldListen && suppressCloudListen(e) {
		out, err := f.Marshal()
		if err != nil {
			return err
		}
		data = out
		slog.Info("native_cloud_listen_suppressed", "request", requestTag(p.id), "event", f.Kind())
	}
	if err := n.down(ctx, k, data); err != nil {
		return err
	}
	n.captureCloud(p, e)
	return nil
}
func (n *Native) maybeResolve(p *nativeRequest) {
	n.mu.Lock()
	if p.started || p.canceled || (strings.TrimSpace(p.text) == "" && !p.final) {
		n.mu.Unlock()
		return
	}
	p.started = true
	audioInput, timing := p.audioInput, p.inputTiming
	p.inputTiming = speechTiming{}
	p.audioInput = nil
	p.audioInputDone = true
	text := p.text
	n.mu.Unlock()
	n.wg.Go(func() {
		if os.Getenv("QUASAR_AUTO_WHISPER") == "1" && strings.TrimSpace(text) != "" && len(audioInput) > 0 {
			n.startWhisper(p, audioInput, timing)
		}
		audioInput = nil
		if n.DecisionDelay > 0 {
			select {
			case <-time.After(n.DecisionDelay):
			case <-p.ctx.Done():
				return
			}
		}
		result := Resolution{Route: "yandex"}
		var err error
		if p.speech != nil && text == "" {
			result = Resolution{Route: "stt_failed", Answer: "Не удалось распознать речь."}
		} else if p.offline() || n.voice.Offline() {
			result = Resolution{Route: "offline"}
			if engine, ok := n.resolver.(*Engine); ok {
				result, err = engine.resolveOffline(p.ctx, text)
			}
		} else if n.resolver != nil && strings.TrimSpace(text) != "" {
			if routed, ok := n.resolver.(RoutedResolver); ok {
				decision := routed.Decide(llm.WithTraceTag(p.ctx, requestTag(p.id)), text)
				slog.Info("native_route_decision", "request", requestTag(p.id), "route", decision.Route, "source", decision.Source, "attempts", decision.Attempts)
				stop := func() {}
				if p.speech == nil && decision.Route != "yandex" && n.ProgressAfter > 0 {
					p.listenOnStreamStart = true
					stop = n.progress(p)
				}
				stop = sync.OnceFunc(stop)
				resolveCtx := p.ctx
				closeSpeech := func() {}
				if decision.Route == "llm" && n.canStream(p) && decision.Source != "dialogue_retry" && decision.Source != "bridge_configuration" {
					resolveCtx, closeSpeech = n.speechContext(p, stop)
				}
				result, err = routed.ResolveDecision(resolveCtx, text, decision)
				closeSpeech()
				stop()
			} else {
				result, err = n.resolver.Resolve(p.ctx, text)
			}
		}
		if p.ctx.Err() != nil {
			return
		}
		if errors.Is(err, context.Canceled) {
			n.discardStale(p)
			return
		}
		if err != nil {
			n.discardSound(p)
			if result.Route == "recovery" {
				slog.Warn("native_recovery_failed", "request", requestTag(p.id), "error", err)
				result.Answer = "Не удалось запланировать аварийное восстановление. Проверьте журнал Quasar Bridge и выполните восстановление по SSH."
			} else if result.Route == "diagnostics" {
				slog.Warn("native_diagnostics_failed", "request", requestTag(p.id), "error", err)
				result.Answer = "Не удалось изменить сетевой доступ к веб-интерфейсу. Проверьте журнал Quasar Bridge."
			} else if result.Route == "home" {
				result.Answer = "Не удалось подтвердить выполнение команды в умном доме."
			} else if result.Route == "command" {
				result.Answer = "Не удалось получить ответ от внешней команды."
			} else if result.Route == "service_media" {
				result.Answer = "Не удалось управлять воспроизведением. Проверьте подключение устройства."
			} else if result.Route == "music" {
				slog.Warn("native_music_failed", "request", requestTag(p.id), "error", err)
				result.Answer = "Не удалось включить музыку с этой страницы."
			} else {
				result.Route = "llm"
				result.Answer = "Сейчас не получилось получить ответ локальной модели."
			}
		}
		n.serverMu.Lock()
		n.mu.Lock()
		if p.canceled {
			n.mu.Unlock()
			n.serverMu.Unlock()
			return
		}
		if n.OnRoute != nil {
			n.OnRoute(p.id, result.Route)
		}
		p.route = result.Route
		p.outputPending = false
		if result.Route == "yandex" {
			if p.streaming {
				// A local player is already open and the cloud request was canceled.
				// Switching executors here would leave two incompatible streams.
				n.finishListening(p)
				p.canceled = true
				p.cancel()
				n.abortListenLocked(p)
				n.takeCloudLocked(p, true)
				n.cancel()
				n.mu.Unlock()
				n.serverMu.Unlock()
				slog.Warn("native_cloud_route_after_local_stream", "request", requestTag(p.id))
				return
			}
			p.local = false
			p.cloud = true
			frames := n.takeCloudLocked(p, false)
			var err error
			if p.gated {
				control := p.continuation
				if control == nil {
					control, err = n.makeContinue(p)
				}
				if err == nil {
					err = n.up(p.ctx, websocket.MessageBinary, control)
				}
			} else {
				input := p.input
				if p.speech != nil {
					input, err = p.textInput()
				}
				if err == nil {
					err = n.up(p.ctx, websocket.MessageBinary, input)
				}
				if err == nil && p.continuation != nil {
					err = n.up(p.ctx, websocket.MessageBinary, p.continuation)
				}
			}
			n.mu.Unlock()
			if err == nil {
				err = n.replayCloud(p.ctx, p, frames)
			}
			if err != nil {
				p.cancel()
				n.cancel()
			}
			n.serverMu.Unlock()
			slog.Info("native_route", "request", requestTag(p.id), "route", "yandex", "sent", err == nil)
			return
		}
		p.local = true
		n.takeCloudLocked(p, true)
		if !p.streaming {
			p.ttsID = newID()
			n.tts[p.ttsID] = p
		}
		n.mu.Unlock()
		n.serverMu.Unlock()
		slog.Info("native_route", "request", requestTag(p.id), "route", result.Route)
		if p.gated && !p.streaming {
			if err := n.sendCancel(p.ctx, p.id); err != nil {
				return
			}
		}
		if err := n.reply(p, result); err != nil {
			p.cancel()
			slog.Warn("native_reply_failed", "request", requestTag(p.id))
		}
	})
}
func (n *Native) sendCancel(ctx context.Context, id string) error {
	m := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: newID()}, Event: &client.TClientMessage_TEvent_CancelRequest{CancelRequest: &cancellation.TCancelRequest{RequestMessageId: id, Reason: &cancellation.TCancelRequest_LocalExecution{LocalExecution: &cancellation.TCancelRequest_TReasonLocalExecution{}}}}}}}
	b, err := (wire.Frame{Client: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.up(ctx, websocket.MessageBinary, b)
}
func (n *Native) reply(p *nativeRequest, result Resolution) error {
	p.private = result.private
	n.mu.Lock()
	p.afterSpeech = p.soundRequest != nil && p.soundRequest.AfterSpeech && p.soundDirective != nil
	n.mu.Unlock()
	if p.afterSpeech {
		reply.SuppressListening(p.ctx)
	}
	text := result.Answer
	voice := text
	speech := cmp.Or(result.speech, text)
	if result.Route == "llm" {
		voice = speechText(voice)
		speech = speechText(speech)
	}
	if p.streaming {
		if p.spokenPrefix != "" {
			// Compare the original text before URL removal, spacing and TTS transforms.
			raw := strings.TrimSpace(cmp.Or(result.speech, text))
			rest, ok := strings.CutPrefix(raw, p.spokenPrefix)
			if !ok {
				// Removing late TTS markup may also normalize earlier whitespace.
				rest, ok = strings.CutPrefix(strings.Join(strings.Fields(raw), " "), strings.Join(strings.Fields(p.spokenPrefix), " "))
			}
			if ok {
				speech = speechText(strings.TrimSpace(rest))
			}
		}
		return n.finishDeferred(p, text, voice, speech)
	}
	if p.afterSpeech {
		p.responseID = newID()
		if err := n.sendDeferredStart(p); err != nil {
			return err
		}
		if err := n.deferredPart(p, text, voice, false); err != nil {
			return err
		}
		return n.synthesize(p, speech)
	}
	requestID := p.request.GetHeader().GetRequestId()
	if requestID == "" {
		requestID = p.id
	}
	answer := &response.TAliceResponseProto{Header: &response.TAliceResponseProto_THeader{RequestId: new(requestID), ResponseId: new(newID()), DialogId: new(p.request.GetHeader().GetDialogId()), SequenceNumber: new(p.request.GetHeader().GetSequenceNumber())}, VoiceResponse: &response.TAliceResponseProto_TVoiceResponse{OutputSpeech: &response.TAliceResponseProto_TVoiceResponse_TOutputSpeech{Text: new(voice)}, HasVoiceResponse: true}, Response: &response.TAliceResponseProto_TResponse{Cards: []*response.TAliceResponseProto_TResponse_TCard{{Type: "simple_text", Text: new(text), CardId: new(newID())}}}}
	silentPlayback := n.hasSilentPlayback(p)
	var localAudio []byte
	offline := p.offline() || n.voice.Offline() || result.Route == "stt_failed"
	if offline && !silentPlayback && !p.private {
		if synth, ok := n.extensions.(interface {
			SynthesizeLocal(context.Context, string) ([]byte, error)
		}); ok {
			localAudio, _ = synth.SynthesizeLocal(p.ctx, speech)
		}
	}
	answer.VoiceResponse.ShouldListen = n.ShouldListen && !silentPlayback && reply.ListeningAllowed(p.ctx)
	if offline || p.speech != nil && n.voice.Mode == VoiceCloud {
		answer.VoiceResponse.ShouldListen = false
	}
	if silentPlayback || offline && len(localAudio) == 0 {
		answer.VoiceResponse.HasVoiceResponse = false
		answer.VoiceResponse.OutputSpeech.Text = new("")
	}
	answer.Response.Directives = n.takeSound(p)
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_AliceResponse{AliceResponse: answer}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if !p.gated && !p.cloud && p.speech == nil {
		if err := n.ack(p); err != nil {
			return err
		}
	}
	if err := n.down(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	if silentPlayback {
		n.notify(p, "media.changed")
	}
	n.captureDelivered(p, text, true, silentPlayback || len(answer.Response.Directives) > 0, true)
	if silentPlayback {
		return nil
	}
	if offline {
		if len(localAudio) > 0 {
			_, err := n.pluginSpeech(p, localAudio)
			return err
		}
		return nil
	}
	return n.synthesize(p, speech)
}
func (p *nativeRequest) offline() bool { return p.speech != nil && p.speech.rule.Mode == VoiceOffline }
func (n *Native) synthesize(p *nativeRequest, text string) error {
	if p.offline() || n.voice.Offline() {
		return nil
	}
	if n.extensions != nil && p.spokenPrefix == "" && p.ttsID != p.progressTTS && !p.private {
		audio, err := n.extensions.Synthesize(p.ctx, text)
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		if err == nil && len(audio) > 0 {
			if sent, sendErr := n.pluginSpeech(p, audio); sent {
				return sendErr
			}
		}
	}
	// Only synthesis needs the acoustic result. Routing (including the
	// Yandex pass-through), tools and text generation must not wait for it.
	if p.whisperDone != nil {
		select {
		case <-p.ctx.Done():
			return p.ctx.Err()
		case <-p.whisperDone:
		}
		if err := p.ctx.Err(); err != nil {
			return err
		}
	}
	if p.inputWhisper {
		text = `<speaker is_whisper="true">` + text
		slog.Info("tts_whisper_enabled", "request", requestTag(p.id))
	}
	if strings.Contains(text, "<speaker") {
		n.mu.Lock()
		p.markedTTS = true
		n.mu.Unlock()
	}
	t := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: p.ttsID}, Event: &client.TClientMessage_TEvent_TtsGenerate{TtsGenerate: &tts.TTtsGenerate{Text: new(text), Lang: new("ru-RU"), Format: new("audio/opus")}}}}}
	b, err := (wire.Frame{Client: t, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.up(p.ctx, websocket.MessageBinary, b)
}
func requestTag(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", sum[:4])
}

// Quasar uses Yandex TGUID spelling (8-8-8-8), not RFC UUID spelling.
func newID() string {
	return sound.NewStreamID()
}

func (n *Native) makeContinue(p *nativeRequest) ([]byte, error) {
	h := proto.Clone(p.header).(*header.TEventHeader)
	h.MessageId = newID()
	h.RefMessageId = ""
	h.StreamId = nil
	m := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: h, Event: &client.TClientMessage_TEvent_ContinueRequest{ContinueRequest: &continuation.TContinueRequest{RequestMessageId: p.id}}}}}
	return (wire.Frame{Client: m, Prefix: []byte("AAPI")}).Marshal()
}

func (n *Native) ack(p *nativeRequest) error {
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_InputStartAck{InputStartAck: &ack.TInputStartAck{RequestStartTime: uint64(time.Now().UnixMilli())}}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.down(p.ctx, websocket.MessageBinary, b)
}

func canReplaceResponse(r *response.TAliceResponseProto) bool {
	for _, d := range r.GetResponse().GetDirectives() {
		if d.GetType() != "client_action" || d.GetName() != "tts_play_placeholder" {
			return false
		}
	}
	return true
}

func (n *Native) isRefusal(text string) bool {
	if detector, ok := n.resolver.(interface{ IsRefusal(string) bool }); ok {
		return detector.IsRefusal(text)
	}
	return IsRefusal(text)
}

func (n *Native) discardStale(p *nativeRequest) {
	n.mu.Lock()
	n.finishListening(p)
	p.canceled = true
	p.cancel()
	n.takeCloudLocked(p, true)
	n.mu.Unlock()
	_ = n.sendCancel(n.ctx, p.id)
}
