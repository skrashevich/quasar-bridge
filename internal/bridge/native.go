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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"
	directive "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/directives"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	asrproto "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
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
	Route   string
	Answer  string
	speech  string // Optional TTS text with markup, separate from the displayed answer.
	private bool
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
type speculativeResolver interface {
	PreviewRoute(context.Context, string) RouteDecision
	AllowsSpeculative() bool
}

type speculativeRun struct {
	text      string
	norm      string
	canonical string
	decision  RouteDecision
	ctx       context.Context
	cancel    context.CancelFunc
	aborted   atomic.Bool
	started   time.Time

	deliveryMu       sync.Mutex
	deltas           []string
	firstDelta       time.Time
	onDelta          func(string)
	preSplitter      *sentenceSplitter
	preStarted       bool
	preChunks        []string
	onPreChunk       func(string)
	preTextDone      bool
	webSearchStarted atomic.Bool
	onWebSearch      func()
	telemetryMu      sync.Mutex
	telemetry        llm.ResponseTelemetry

	// Pre-synthesized TTS state (guarded by Native.mu).
	preTTSID       string
	preTTSStream   uint32
	preTTSSpeak    *server.TServerMessage
	preTTSBuf      [][]byte
	preTTSBytes    int
	preTTSClosed   bool
	preTTSUsed     bool
	whisperChecked bool
	whisper        bool

	result Resolution
	err    error
	done   chan struct{}
}

func (s *speculativeRun) markWebSearchStart() {
	if !s.webSearchStarted.CompareAndSwap(false, true) {
		return
	}
	s.deliveryMu.Lock()
	fn := s.onWebSearch
	s.deliveryMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *speculativeRun) attachWebSearch(fn func()) {
	if fn == nil {
		return
	}
	s.deliveryMu.Lock()
	s.onWebSearch = fn
	already := s.webSearchStarted.Load() && s.firstDelta.IsZero()
	s.deliveryMu.Unlock()
	if already {
		fn()
	}
}

func (s *speculativeRun) setTelemetry(rt llm.ResponseTelemetry) {
	s.telemetryMu.Lock()
	s.telemetry = rt
	s.telemetryMu.Unlock()
}

func (s *speculativeRun) getTelemetry() llm.ResponseTelemetry {
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	return s.telemetry
}

func (s *speculativeRun) abort() {
	s.aborted.Store(true)
	s.cancel()
}

func (s *speculativeRun) handleDeltaWithPreTTS(delta string, launchFirst func(string)) {
	if delta == "" {
		return
	}
	s.deliveryMu.Lock()
	if s.firstDelta.IsZero() {
		s.firstDelta = time.Now()
	}
	if s.onDelta != nil {
		fn := s.onDelta
		s.deliveryMu.Unlock()
		fn(delta)
		return
	}
	if s.preSplitter == nil {
		s.deltas = append(s.deltas, delta)
		s.deliveryMu.Unlock()
		return
	}
	chunks := s.preSplitter.Feed(delta)
	var firstChunk string
	var liveChunks []string
	onChunk := s.onPreChunk
	for _, c := range chunks {
		if onChunk != nil {
			liveChunks = append(liveChunks, c)
		} else if !s.preStarted {
			s.preStarted = true
			firstChunk = c
		} else {
			s.preChunks = append(s.preChunks, c)
		}
	}
	s.deliveryMu.Unlock()
	if firstChunk != "" && launchFirst != nil {
		launchFirst(firstChunk)
	}
	for _, c := range liveChunks {
		onChunk(c)
	}
}

func (s *speculativeRun) handleTextDone(launchFirst func(string)) {
	s.deliveryMu.Lock()
	if s.preTextDone {
		s.deliveryMu.Unlock()
		return
	}
	s.preTextDone = true
	if s.preSplitter == nil {
		s.deliveryMu.Unlock()
		return
	}
	rem, _, _ := s.preSplitter.Flush()
	if rem == "" {
		s.deliveryMu.Unlock()
		return
	}
	onChunk := s.onPreChunk
	var firstChunk string
	if onChunk == nil {
		if !s.preStarted {
			s.preStarted = true
			firstChunk = rem
		} else {
			s.preChunks = append(s.preChunks, rem)
		}
	}
	s.deliveryMu.Unlock()
	if onChunk != nil {
		onChunk(rem)
	} else if firstChunk != "" && launchFirst != nil {
		launchFirst(firstChunk)
	}
}

// handleCompleteForPreTTS launches pre-TTS for an already-complete local or
// cached answer in one single Yandex TTS call (preserving natural prosody and
// avoiding unnecessary mid-phrase splitting).
func (s *speculativeRun) handleCompleteForPreTTS(text string, launchFirst func(string)) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	s.deliveryMu.Lock()
	if s.firstDelta.IsZero() {
		s.firstDelta = time.Now()
	}
	if s.preStarted || s.onPreChunk != nil {
		s.deliveryMu.Unlock()
		return
	}
	s.preStarted = true
	s.preTextDone = true
	s.deliveryMu.Unlock()
	if launchFirst != nil {
		launchFirst(text)
	}
}

func (s *speculativeRun) attachPreChunks(fn func(string)) []string {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	s.onPreChunk = fn
	queued := s.preChunks
	s.preChunks = nil
	return queued
}

func (s *speculativeRun) attachDelta(fn func(string)) {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	s.onDelta = fn
	for _, d := range s.deltas {
		fn(d)
	}
	s.deltas = nil
}

func (s *speculativeRun) firstDeltaTime() time.Time {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	return s.firstDelta
}

type nativeRequest struct {
	audioInput                      []byte
	audioInputDone                  bool
	inputWhisper                    bool
	whisperEarlyDone                bool
	whisperDone                     chan struct{}
	musicPlaying                    bool
	streaming                       bool
	listenOnStreamStart             bool
	partial                         atomic.Uint32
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
	ttsSpeakID                      string
	ttsRetriedID                    string
	progressTTS                     string
	stopProgress                    func()
	markedTTS                       bool // <speaker> can produce chained Opus streams.
	audio                           oggSpeech
	audioIsProgress                 bool
	audioStarted                    bool
	audioStream                     uint32
	audioWaiting                    bool
	audioWaitGen                    uint64
	progressAudioDone               chan struct{}
	streamReady                     chan struct{}
	earlyStream                     bool
	firstDeltaSeen                  atomic.Bool
	ttsInFlight                     bool
	llmFinished                     bool
	ttsQueue                        []string
	nextTTSID                       string
	nextTTSStream                   uint32
	nextTTSBuf                      [][]byte
	nextTTSBytes                    int
	nextTTSReady                    bool
	nextTTSClosed                   bool
	cueCaptureID                    string
	cueCaptureText                  string
	cueCaptureSpeak                 *server.TServerMessage
	cueCapturePages                 [][]byte
	cueCaptureBytes                 int
	webSearchSeen                   atomic.Bool
	telemetryMu                     sync.Mutex
	telemetry                       llm.ResponseTelemetry
	specAttempts                    int
	spec                            *speculativeRun
	specTimerCancel                 context.CancelFunc
	specCandidate                   string
	specPartialN                    int
	turnStarted                     time.Time
	firstTTSAt                      time.Time
	soundRequest                    *sound.Request
	soundDirective                  *soundDirective
	soundSealed                     bool
	expires                         *time.Timer
}

func (p *nativeRequest) setTelemetry(rt llm.ResponseTelemetry) {
	p.telemetryMu.Lock()
	p.telemetry = rt
	p.telemetryMu.Unlock()
}

func (p *nativeRequest) getTelemetry() llm.ResponseTelemetry {
	p.telemetryMu.Lock()
	defer p.telemetryMu.Unlock()
	return p.telemetry
}

type Native struct {
	connectionScope    string
	ctx                context.Context
	cancel             context.CancelFunc
	up, down           Sender
	resolver           Resolver
	mu                 sync.Mutex
	listenTurn         *nativeRequest // Most recently accepted input on this speaker connection.
	stopListenAbort    func() bool    // Non-nil only after this turn actually sent ShouldListen.
	serverMu           sync.Mutex     // Orders inbound output and pending response replay.
	requests           map[string]*nativeRequest
	tts                map[string]*nativeRequest
	streams            map[uint32]*nativeRequest
	blocked            map[uint32]*nativeRequest
	cloudStreams       map[uint32]*nativeRequest
	cloudBytes         int
	wg                 sync.WaitGroup
	webCues            *webCueCache
	ttsWatchdogTimeout time.Duration
	OnRoute            func(id, route string)
	OnVoiceWake        func()
	GateText           bool
	ShouldListen       bool
	StreamingTTS         bool
	SpeculativeASR       bool
	SpeculativeIdleDelay time.Duration
	SkipListenOnMusic    bool
	DecisionDelay        time.Duration
	ProgressAfter     time.Duration
	ProgressInterval  time.Duration
}

func (n *Native) streamingTTSEnabled() bool {
	return n.StreamingTTS
}

func (n *Native) skipListenOnMusicEnabled() bool {
	return n.SkipListenOnMusic
}

func (n *Native) speculativeASREnabled() bool {
	return n.SpeculativeASR
}

func (n *Native) autoWhisperEnabled() bool {
	return os.Getenv("QUASAR_AUTO_WHISPER") == "1"
}

func isRawOggAudioFrame(k websocket.MessageType, data []byte) bool {
	return k == websocket.MessageBinary && len(data) >= 8 &&
		data[4] == 'O' && data[5] == 'g' && data[6] == 'g' && data[7] == 'S'
}

func (n *Native) activeModelName() string {
	if e, ok := n.resolver.(*Engine); ok && e.LLM != nil {
		if lc, ok := e.LLM.(*llm.Client); ok {
			if lc.SubscriptionModel != nil {
				if m := lc.SubscriptionModel(); m != "" {
					return m
				}
			}
			return lc.Model
		}
	}
	return ""
}

func (n *Native) stopSpecLocked(p *nativeRequest) {
	if p.specTimerCancel != nil {
		p.specTimerCancel()
		p.specTimerCancel = nil
	}
	if p.spec != nil {
		n.cleanupSpecPreTTSLocked(p.spec)
		p.spec.abort()
		p.spec = nil
	}
}

func (n *Native) cleanupSpecPreTTSLocked(s *speculativeRun) {
	if s == nil || s.preTTSID == "" || s.preTTSUsed {
		return
	}
	id := s.preTTSID
	streamID := s.preTTSStream
	closed := s.preTTSClosed
	delete(n.tts, id)
	if streamID != 0 {
		delete(n.streams, streamID)
	}
	s.preTTSID = ""
	s.preTTSStream = 0
	s.preTTSSpeak = nil
	s.preTTSBuf = nil
	s.preTTSBytes = 0
	s.preTTSClosed = false
	if !closed {
		n.wg.Go(func() { _ = n.sendCancel(n.ctx, id) })
	}
}

func NewNative(ctx context.Context, up, down Sender, resolver Resolver) *Native {
	ctx, cancel := context.WithCancel(ctx)
	return &Native{connectionScope: newID(), ctx: ctx, cancel: cancel, up: up, down: down, resolver: resolver, ShouldListen: true, requests: map[string]*nativeRequest{}, tts: map[string]*nativeRequest{}, streams: map[uint32]*nativeRequest{}, blocked: map[uint32]*nativeRequest{}, cloudStreams: map[uint32]*nativeRequest{}}
}
func (n *Native) Close() {
	n.cancel()
	n.mu.Lock()
	n.disarmListenLocked()
	n.listenTurn = nil
	for _, p := range n.requests {
		p.canceled = true
		p.cancel()
		if p.expires != nil {
			p.expires.Stop()
		}
		n.stopSpecLocked(p)
		n.takeCloudLocked(p, false)
	}
	n.mu.Unlock()
	n.wg.Wait()
}
func (n *Native) Client(ctx context.Context, k websocket.MessageType, data []byte) error {
	if err := n.ctx.Err(); err != nil {
		return err
	}
	if k == websocket.MessageBinary && n.autoWhisperEnabled() {
		n.collectWhisperAudio(data)
	}
	if isRawOggAudioFrame(k, data) {
		return n.up(ctx, k, data)
	}
	return n.ClientFrame(ctx, k, data, wire.Decode(data, wire.ClientToServer))
}

func (n *Native) ClientFrame(ctx context.Context, k websocket.MessageType, data []byte, f wire.Frame) error {
	if err := n.ctx.Err(); err != nil {
		return err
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
		if req != nil && n.OnVoiceWake != nil {
			n.OnVoiceWake()
		}
	case "SpeechInput":
		req = e.GetSpeechInput()
	}
	if req != nil && f.Kind() == "TextInput" && strings.TrimSpace(req.GetRequest().GetEvent().GetText()) == "" {
		return n.up(ctx, k, data)
	}
	if req != nil {
		id := e.GetHeader().GetMessageId()
		if id == "" {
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
		deviceState := decodeDeviceState(req)
		playerState := nativePlaybackStateFrom(deviceState)
		pctx = sound.WithPlaybackState(pctx, playerState)
		slog.Info("native_player_state", "request", requestTag(id), "present", playerState.Present, "player_state", playerState.PlayerState, "offset_known", playerState.OffsetKnown, "offset_ms", playerState.OffsetMS, "has_stream", playerState.StreamID != "", "stream_tag", requestTag(playerState.StreamID))
		p := &nativeRequest{id: id, request: proto.Clone(req).(*request.TAliceRequestProto), text: req.GetRequest().GetEvent().GetText(), ctx: pctx, cancel: cancel, outputPending: true, musicPlaying: nativeMusicPlayingFrom(deviceState, time.Now())}
		p.ctx = sound.WithPlayer(p.ctx, func(ctx context.Context, request sound.Request) error {
			return n.queueSound(ctx, p, request)
		})
		p.header = proto.Clone(e.GetHeader()).(*header.TEventHeader)
		p.isText = f.Kind() == "TextInput"
		p.input = append([]byte{}, data...)
		p.gated = !p.isText || n.GateText

		slog.Info("native_request_shape", "request", requestTag(id), "text_bytes", len(p.text), "event_type", req.GetRequest().GetEvent().GetType().String(), "stream", e.GetHeader().GetStreamId(), "unknown_request_bytes", len(req.ProtoReflect().GetUnknown()), "payload_bytes", len(req.GetRequest().GetEvent().GetPayloadRaw()))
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
			p.canceled = true
			p.cancel()
			n.stopSpecLocked(p)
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
			for id, q := range n.tts {
				if q == p {
					delete(n.tts, id)
				}
			}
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
		n.requests[id] = p
		n.disarmListenLocked()
		n.listenTurn = p
		n.mu.Unlock()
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
		if p != nil && (p.canceled || p.local) {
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
			p.canceled = true
			p.cancel()
			n.stopSpecLocked(p)
			n.abortListenLocked(p)
			n.takeCloudLocked(p, true)
			ttsID = p.ttsID
		}
		n.mu.Unlock()
		if ttsID != "" {
			_ = n.sendCancel(ctx, ttsID)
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
func decodeServerFrame(k websocket.MessageType, data []byte) wire.Frame {
	if isRawOggAudioFrame(k, data) {
		return wire.Frame{Raw: data}
	}
	return wire.Decode(data, wire.ServerToClient)
}

func (n *Native) Server(ctx context.Context, k websocket.MessageType, data []byte) error {
	return n.ServerFrame(ctx, k, data, decodeServerFrame(k, data))
}

func (n *Native) ServerFrame(ctx context.Context, k websocket.MessageType, data []byte, f wire.Frame) error {
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	if err := n.ctx.Err(); err != nil {
		return err
	}
	if held, err := n.holdCloud(f, k, data); held || err != nil {
		return err
	}
	return n.serverFrame(ctx, k, data, f)
}

func (n *Native) server(ctx context.Context, k websocket.MessageType, data []byte) error {
	return n.serverFrame(ctx, k, data, decodeServerFrame(k, data))
}

func (n *Native) serverFrame(ctx context.Context, k websocket.MessageType, data []byte, f wire.Frame) error {
	if f.Server == nil {
		if len(data) >= 4 {
			streamID := binary.BigEndian.Uint32(data)
			n.mu.Lock()
			p := n.streams[streamID]
			drop := n.blocked[streamID] != nil || (p != nil && p.canceled)
			if p != nil && p.spec != nil && p.spec.preTTSID != "" && !p.spec.preTTSUsed && streamID == p.spec.preTTSStream && !drop {
				const maxSpecPreTTSBytes = 256 * 1024
				payload := data[4:]
				if len(payload) > 0 && p.spec.preTTSBytes+len(payload) <= maxSpecPreTTSBytes {
					cp := make([]byte, len(payload))
					copy(cp, payload)
					p.spec.preTTSBuf = append(p.spec.preTTSBuf, cp)
					p.spec.preTTSBytes += len(cp)
				}
				n.mu.Unlock()
				return nil
			}
			if p != nil && p.earlyStream && p.nextTTSID != "" && streamID == p.nextTTSStream && !drop {
				const maxLookaheadBytes = 512 * 1024
				payload := data[4:]
				if len(payload) > 0 && p.nextTTSBytes+len(payload) <= maxLookaheadBytes {
					cp := make([]byte, len(payload))
					copy(cp, payload)
					p.nextTTSBuf = append(p.nextTTSBuf, cp)
					p.nextTTSBytes += len(cp)
				}
				n.mu.Unlock()
				return nil
			}
			if p != nil && (p.streaming || p.markedTTS) && !drop {
				if p.cueCaptureID != "" && p.ttsID == p.cueCaptureID && streamID == p.audioStream {
					payload := data[4:]
					if len(payload) > 0 && p.cueCaptureBytes+len(payload) <= maxWebCueBytes {
						cp := make([]byte, len(payload))
						copy(cp, payload)
						p.cueCapturePages = append(p.cueCapturePages, cp)
						p.cueCaptureBytes += len(cp)
					}
				}
				out, err := p.audio.feed(data[4:])
				audioStream := p.audioStream
				if err != nil {
					p.cancel()
					n.abortListenLocked(p)
					n.mu.Unlock()
					return err
				}
				n.mu.Unlock()
				if len(out) > 0 {
					if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, audioStream), out...)); err != nil {
						n.mu.Lock()
						p.cancel()
						n.abortListenLocked(p)
						n.mu.Unlock()
						return err
					}
				}
				return nil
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
		if p != nil && p.spec != nil && p.spec.preTTSID != "" && !p.spec.preTTSUsed && ((sc.GetMessageId() != "" && sc.GetMessageId() == p.spec.preTTSID) || (p.spec.preTTSStream != 0 && uint32(sc.GetStreamId()) == p.spec.preTTSStream)) {
			if sc.GetClose() != nil {
				delete(n.tts, p.spec.preTTSID)
				if sc.GetClose().GetReason() != stream.TStreamControl_TActionClose_OK {
					p.spec.preTTSID = ""
					p.spec.preTTSStream = 0
					p.spec.preTTSSpeak = nil
					p.spec.preTTSBuf = nil
					p.spec.preTTSBytes = 0
					p.spec.preTTSClosed = false
				} else {
					p.spec.preTTSClosed = true
				}
			}
			n.mu.Unlock()
			return nil
		}
		if p != nil && p.nextTTSID != "" && ((sc.GetMessageId() != "" && sc.GetMessageId() == p.nextTTSID) || (p.nextTTSStream != 0 && uint32(sc.GetStreamId()) == p.nextTTSStream)) {
			if sc.GetClose() != nil {
				delete(n.tts, p.nextTTSID)
				if sc.GetClose().GetReason() != stream.TStreamControl_TActionClose_OK {
					p.nextTTSBuf = nil
					p.nextTTSBytes = 0
					p.nextTTSID = ""
					p.nextTTSStream = 0
					p.nextTTSReady = false
					p.nextTTSClosed = false
				} else {
					p.nextTTSClosed = true
				}
			}
			n.mu.Unlock()
			return nil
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
				if p.audioIsProgress && sc.GetClose().GetReason() == 0 {
					tail := p.audio.flushPending(0, 0)
					audioStream := p.audioStream
					if !p.audioWaiting {
						p.audioWaiting = true
						n.waitAudio(p)
						close(p.progressAudioDone)
					}
					n.mu.Unlock()
					if len(tail) > 0 {
						if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, audioStream), tail...)); err != nil {
							return err
						}
					}
					return nil
				}
				if p.earlyStream && sc.GetClose().GetReason() == 0 {
					if msgID := sc.GetMessageId(); msgID != "" && msgID != p.progressTTS {
						delete(n.tts, msgID)
					}
					if p.cueCaptureID != "" && (sc.GetMessageId() == p.cueCaptureID || p.ttsID == p.cueCaptureID) {
						n.finishCueCaptureLocked(p)
					}
					var spliced []byte
					if p.nextTTSID != "" {
						tail := p.audio.flushPending(0, 0)
						spliced = append(spliced, tail...)
						p.audio.next()
						p.audio.source.discardAudio = false
						for _, raw := range p.nextTTSBuf {
							out, feedErr := p.audio.feed(raw)
							if feedErr != nil {
								p.cancel()
								n.abortListenLocked(p)
								n.mu.Unlock()
								return feedErr
							}
							spliced = append(spliced, out...)
						}
						promotedID := p.nextTTSID
						wasReady := p.nextTTSReady
						wasClosed := p.nextTTSClosed
						p.nextTTSID = ""
						p.nextTTSStream = 0
						p.nextTTSBuf = nil
						p.nextTTSBytes = 0
						p.nextTTSReady = false
						p.nextTTSClosed = false
						if !wasClosed {
							// Lookahead sentence is still streaming live from Yandex; promote to active.
							p.ttsID = promotedID
							if wasReady {
								p.ttsSpeakID = promotedID
							} else if !p.audioWaiting {
								// Chunk 1 finished before lookahead TtsSpeak arrived; keep Ogg stream alive.
								p.audioWaiting = true
								n.waitAudioAfter(p, 800*time.Millisecond)
							}
							p.ttsInFlight = true
							audioStream := p.audioStream
							var launchNextID, launchNextText string
							whisper := p.inputWhisper
							if len(p.ttsQueue) > 0 {
								launchNextText = strings.Join(p.ttsQueue, " ")
								p.ttsQueue = nil
								launchNextID = newID()
								p.nextTTSID = launchNextID
								n.tts[launchNextID] = p
							}
							n.mu.Unlock()
							if len(spliced) > 0 {
								if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, audioStream), spliced...)); err != nil {
									return err
								}
							}
							if launchNextID != "" {
								n.wg.Go(func() {
									if err := n.sendTtsGenerate(p.ctx, launchNextID, launchNextText, whisper); err != nil {
										p.clearNextTTS(n, launchNextID)
									}
								})
							}
							return nil
						}
						// Lookahead sentence already completed; finalize its Ogg segment and fall through.
						if err := p.audio.endSource(); err != nil {
							p.cancel()
							n.abortListenLocked(p)
							n.mu.Unlock()
							return err
						}
					}
					if len(p.ttsQueue) > 0 || !p.llmFinished {
						tail := append(spliced, p.audio.flushPending(0, 0)...)
						audioStream := p.audioStream
						if len(p.ttsQueue) > 0 {
							// Coalesce all queued sentences into one Yandex TTS call to eliminate
							// serial round-trip gaps and preserve natural Russian intonation.
							nextText := strings.Join(p.ttsQueue, " ")
							p.ttsQueue = nil
							nextID := newID()
							p.ttsID = nextID
							n.tts[nextID] = p
							p.ttsInFlight = true
							whisper := p.inputWhisper
							n.mu.Unlock()
							if len(tail) > 0 {
								if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, audioStream), tail...)); err != nil {
									return err
								}
							}
							n.wg.Go(func() {
								if err := n.sendTtsGenerate(p.ctx, nextID, nextText, whisper); err != nil {
									p.cancel()
									return
								}
								n.armTTSWatchdog(p, nextID, nextText, whisper)
							})
							return nil
						}
						p.ttsInFlight = false
						if !p.audioWaiting {
							p.audioWaiting = true
							// Sentence 1 already buffered seconds of audio in the speaker;
							// delay silence keepalive so normal inter-sentence gaps stay 0ms.
							n.waitAudioAfter(p, 1200*time.Millisecond)
						}
						n.mu.Unlock()
						if len(tail) > 0 {
							if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, audioStream), tail...)); err != nil {
								return err
							}
						}
						return nil
					}
					p.ttsInFlight = false
					if len(spliced) > 0 {
						end := append(spliced, p.audio.finish()...)
						if len(end) == len(spliced) {
							end = append(end, p.audio.finishSilence()...)
						}
						audioStream := p.audioStream
						sc.StreamId = int64(audioStream)
						sc.MessageId = p.id
						out, err := f.Marshal()
						if err != nil {
							n.abortListenLocked(p)
							n.mu.Unlock()
							return err
						}
						n.mu.Unlock()
						if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, audioStream), end...)); err != nil {
							n.mu.Lock()
							p.cancel()
							n.abortListenLocked(p)
							n.mu.Unlock()
							return err
						}
						err = n.down(ctx, k, out)
						n.mu.Lock()
						if err != nil {
							n.abortListenLocked(p)
						} else if sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
							if n.listenTurn == p {
								n.disarmListenLocked()
							}
							reply.Delivered(p.ctx)
						}
						n.mu.Unlock()
						return err
					}
				}
				end := p.audio.finish()
				if len(end) == 0 {
					end = p.audio.finishSilence()
				}
				audioStream := p.audioStream
				sc.StreamId = int64(audioStream)
				sc.MessageId = p.id
				finalSpeech := !p.streaming || !p.audioIsProgress
				out, err := f.Marshal()
				if err != nil {
					n.abortListenLocked(p)
					n.mu.Unlock()
					return err
				}
				n.mu.Unlock()
				if err := n.down(ctx, k, append(binary.BigEndian.AppendUint32(nil, audioStream), end...)); err != nil {
					n.mu.Lock()
					n.abortListenLocked(p)
					n.mu.Unlock()
					return err
				}
				err = n.down(ctx, k, out)
				n.mu.Lock()
				if err != nil {
					n.abortListenLocked(p)
				} else if finalSpeech && sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
					if n.listenTurn == p {
						n.disarmListenLocked()
					}
					reply.Delivered(p.ctx)
				}
				n.mu.Unlock()
				return err
			}
			sc.MessageId = p.id
			finalSpeech := sc.GetClose() != nil && (!p.streaming || !p.audioIsProgress)
			out, err := f.Marshal()
			if err != nil {
				n.abortListenLocked(p)
				n.mu.Unlock()
				return err
			}
			n.mu.Unlock()
			err = n.down(ctx, k, out)
			n.mu.Lock()
			if err != nil {
				n.abortListenLocked(p)
			} else if finalSpeech && sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
				if n.listenTurn == p {
					n.disarmListenLocked()
				}
				reply.Delivered(p.ctx)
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
			if p.spec != nil && p.spec.preTTSID != "" && !p.spec.preTTSUsed && (p.spec.preTTSID == h.GetRefMessageId() || p.spec.preTTSID == ref.GetMessageId() || p.spec.preTTSID == ref.GetRequestId()) {
				delete(n.tts, p.spec.preTTSID)
				if p.spec.preTTSStream != 0 {
					delete(n.streams, p.spec.preTTSStream)
				}
				p.spec.preTTSID = ""
				p.spec.preTTSStream = 0
				p.spec.preTTSSpeak = nil
				p.spec.preTTSBuf = nil
				p.spec.preTTSBytes = 0
				p.spec.preTTSClosed = false
				n.mu.Unlock()
				return nil
			}
			if p.nextTTSID != "" && (p.nextTTSID == h.GetRefMessageId() || p.nextTTSID == ref.GetMessageId() || p.nextTTSID == ref.GetRequestId()) {
				delete(n.tts, p.nextTTSID)
				if p.nextTTSStream != 0 {
					delete(n.streams, p.nextTTSStream)
				}
				p.nextTTSID = ""
				p.nextTTSStream = 0
				p.nextTTSBuf = nil
				p.nextTTSBytes = 0
				p.nextTTSReady = false
				p.nextTTSClosed = false
				n.mu.Unlock()
				return nil
			}
			current := p.ttsID == h.GetRefMessageId() || p.ttsID == ref.GetMessageId() || p.ttsID == ref.GetRequestId()
			// The progress synthesis can already be finished while its ID is still current.
			if !current || (p.ttsID == p.progressTTS && p.audioWaiting) {
				n.mu.Unlock()
				return nil
			}
			p.canceled = true
			p.cancel()
			n.abortListenLocked(p)
			n.takeCloudLocked(p, true)
		}
		if e.GetTtsSpeak() != nil {
			h := e.GetHeader()
			ref := h.GetSubRequestRef()
			if p.spec != nil && p.spec.preTTSID != "" && !p.spec.preTTSUsed && (p.spec.preTTSID == h.GetRefMessageId() || p.spec.preTTSID == ref.GetMessageId() || p.spec.preTTSID == ref.GetRequestId()) {
				if e.GetTtsSpeak().GetFormat() != "audio/opus" {
					delete(n.tts, p.spec.preTTSID)
					p.spec.preTTSID = ""
					n.mu.Unlock()
					return nil
				}
				p.spec.preTTSStream = uint32(h.GetStreamId())
				p.spec.preTTSSpeak = proto.Clone(f.Server).(*server.TServerMessage)
				n.streams[p.spec.preTTSStream] = p
				n.mu.Unlock()
				return nil
			}
			if p.earlyStream && p.nextTTSID != "" && (p.nextTTSID == h.GetRefMessageId() || p.nextTTSID == ref.GetMessageId() || p.nextTTSID == ref.GetRequestId()) {
				if e.GetTtsSpeak().GetFormat() != "audio/opus" {
					delete(n.tts, p.nextTTSID)
					p.nextTTSID = ""
					p.nextTTSReady = false
					n.mu.Unlock()
					return nil
				}
				p.nextTTSStream = uint32(h.GetStreamId())
				p.nextTTSReady = true
				n.streams[p.nextTTSStream] = p
				n.mu.Unlock()
				return nil
			}
		}
		e.Header.RefMessageId = p.id
		if ref := e.Header.SubRequestRef; ref != nil {
			ref.MessageId = p.id
			ref.RequestId = p.request.GetHeader().GetRequestId()
		}
		if e.GetTtsSpeak() != nil {
			p.ttsSpeakID = p.ttsID
			if p.cueCaptureID != "" && p.ttsID == p.cueCaptureID && e.GetTtsSpeak().GetFormat() == "audio/opus" {
				p.cueCaptureSpeak = proto.Clone(f.Server).(*server.TServerMessage)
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
				if !p.audioIsProgress && p.firstTTSAt.IsZero() {
					p.firstTTSAt = time.Now()
				}
				p.audio.next()
				p.audio.source.discardAudio = p.audioIsProgress
				if p.audioStarted {
					p.audioWaiting = false
					p.audioWaitGen++
					n.mu.Unlock()
					return nil
				}
				p.audioStream = uint32(e.Header.GetStreamId())
				p.audioStarted = true
				var prefetchID, prefetchText string
				whisper := p.inputWhisper
				if p.earlyStream && p.nextTTSID == "" && len(p.ttsQueue) > 0 {
					prefetchText = strings.Join(p.ttsQueue, " ")
					p.ttsQueue = nil
					prefetchID = newID()
					p.nextTTSID = prefetchID
					n.tts[prefetchID] = p
				}
				if prefetchID != "" {
					n.wg.Go(func() {
						if err := n.sendTtsGenerate(p.ctx, prefetchID, prefetchText, whisper); err != nil {
							p.clearNextTTS(n, prefetchID)
						}
					})
				}
			} else if p.firstTTSAt.IsZero() {
				p.firstTTSAt = time.Now()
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
			useStream := n.streamingTTSEnabled()
			if !useStream {
				p.ttsID = newID()
				n.tts[p.ttsID] = p
			} else {
				p.listenOnStreamStart = true
			}
			query := p.text
			fbStart := time.Now()
			p.turnStarted = fbStart
			n.mu.Unlock()
			n.wg.Go(func() {
				fbCtx := llm.WithResponseTelemetry(p.ctx, func(rt llm.ResponseTelemetry) {
					p.setTelemetry(rt)
				})
				var splitter *sentenceSplitter
				var firstDelta time.Time
				if useStream {
					splitter = &sentenceSplitter{}
					fbCtx = llm.WithWebSearchStart(fbCtx, func() {
						p.webSearchSeen.Store(true)
						n.triggerWebSearchCue(p)
					})
					fbCtx = llm.WithTextDelta(fbCtx, func(delta string) {
						if delta != "" {
							p.firstDeltaSeen.Store(true)
							if firstDelta.IsZero() {
								firstDelta = time.Now()
							}
						}
						for _, chunk := range splitter.Feed(delta) {
							n.enqueueStreamSpeech(p, chunk)
						}
					})
					fbCtx = llm.WithTextDone(fbCtx, func() {
						if rem, _, _ := splitter.Flush(); rem != "" {
							n.enqueueStreamSpeech(p, rem)
						}
					})
				} else {
					fbCtx = llm.WithWebSearchStart(fbCtx, func() {
						p.webSearchSeen.Store(true)
					})
				}
				result, err := resolver.Fallback(fbCtx, query)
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
				n.mu.Lock()
				earlyStream := p.earlyStream
				if !earlyStream && p.ttsID == "" {
					p.ttsID = newID()
					n.tts[p.ttsID] = p
				}
				firstTTS := p.firstTTSAt
				n.mu.Unlock()
				if earlyStream {
					var rem string
					if err != nil {
						rem = result.Answer
					} else if splitter != nil {
						rem, _, _ = splitter.Flush()
					}
					voice := speechText(result.Answer)
					if finishErr := n.finishEarlyStream(p, result.Answer, voice, rem); finishErr != nil {
						p.cancel()
						slog.Warn("native_reply_failed", "request", requestTag(p.id))
					}
				} else {
					_ = n.sendCancel(p.ctx, p.id)
					if err := n.reply(p, result); err != nil {
						slog.Warn("native_reply_failed", "request", requestTag(p.id))
					}
				}
				n.recordTurnMetric(p, "llm", query, earlyStream, false, 0, fbStart, firstDelta, firstTTS)
				slog.Info("native_fallback", "request", requestTag(p.id), "route", "llm", "streaming_tts", earlyStream)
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
			p.final = true
			if p.specTimerCancel != nil {
				p.specTimerCancel()
				p.specTimerCancel = nil
			}
			slog.Info("native_asr_final", "request", requestTag(p.id), "hypotheses", len(asr.GetRecognition()), "code", asr.GetResponseCode().String(), "aggregate_present", aggregate != nil, "aggregate_final", aggregate.GetIsFinal(), "aggregate_index", aggregate.GetIndex(), "aggregate_text_bytes", len(aggregate.GetRecognizedText()))
		}
		if asr.GetEndOfUtt() && len(asr.GetRecognition()) > 0 {
			p.text = extractAsrRecognition(asr)
		} else if !asr.GetEndOfUtt() && asr.GetResponseCode() == asrcommon.EAsrResponseCode_OK && n.speculativeASREnabled() {
			n.handleSpeculativePartialLocked(p, asr)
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
	turnStarted := time.Now()
	p.turnStarted = turnStarted
	audioInput := p.audioInput
	p.audioInput = nil
	p.audioInputDone = true
	text := p.text
	if p.specTimerCancel != nil {
		p.specTimerCancel()
		p.specTimerCancel = nil
	}
	spec := p.spec
	p.spec = nil
	n.mu.Unlock()
	n.wg.Go(func() {
		if n.DecisionDelay > 0 {
			select {
			case <-time.After(n.DecisionDelay):
			case <-p.ctx.Done():
				if spec != nil {
					spec.abort()
				}
				return
			}
		}
		result := Resolution{Route: "yandex"}
		var err error
		var splitter *sentenceSplitter
		var decideMS int64
		var firstDelta time.Time
		specHit := false

		startParallelWhisper := func() {
			if !n.autoWhisperEnabled() || strings.TrimSpace(text) == "" || len(audioInput) == 0 {
				audioInput = nil
				return
			}
			n.mu.Lock()
			existingDone := p.whisperDone
			earlyReady := p.whisperEarlyDone
			n.mu.Unlock()
			if existingDone != nil {
				select {
				case <-existingDone:
					n.mu.Lock()
					earlyReady = p.whisperEarlyDone
					n.mu.Unlock()
				default:
					// Early mic-capture whisper is already decoding in flight; reuse it
					// rather than spawning a second concurrent Opus decode.
					audioInput = nil
					return
				}
			}
			if existingDone != nil && (earlyReady || len(audioInput) <= earlyWhisperThresholdBytes) {
				audioInput = nil
				return
			}
			rawAudio := audioInput
			audioInput = nil
			done := make(chan struct{})
			n.mu.Lock()
			p.whisperDone = done
			n.mu.Unlock()
			n.wg.Go(func() {
				defer close(done)
				inputBytes := len(rawAudio)
				pcm, decErr := decodeWhisperOpus(rawAudio)
				if decErr == nil {
					m := acousticWhisper(pcm)
					n.mu.Lock()
					p.inputWhisper = m.Whisper
					n.mu.Unlock()
					slog.Info("acoustic_whisper", "request", requestTag(p.id), "whisper", m.Whisper, "active_frames", m.Active, "zcr", m.ZCR, "periodicity", m.Periodicity, "voiced_fraction", m.Voiced)
				} else {
					slog.Info("acoustic_whisper_unavailable", "request", requestTag(p.id), "audio_bytes", inputBytes, "reason", decErr.Error())
				}
			})
		}

		if spec != nil {
			finalNorm := normalizeSpecText(text)
			finalCanon := canonicalSpecKey(text)
			matched := !spec.aborted.Load() && finalNorm == spec.norm
			if !matched && !spec.aborted.Load() && finalCanon != "" && finalCanon == spec.canonical {
				if specRes, ok := n.resolver.(speculativeResolver); ok {
					if specRes.PreviewRoute(p.ctx, text).Route == spec.decision.Route {
						matched = true
					}
				}
			}
			if matched {
				specHit = true
			} else {
				slog.Info("native_speculative_miss", "request", requestTag(p.id), "partial_bytes", len(spec.text), "final_bytes", len(text), "elapsed_ms", turnStarted.Sub(spec.started).Milliseconds())
				n.mu.Lock()
				n.cleanupSpecPreTTSLocked(spec)
				n.mu.Unlock()
				spec.abort()
				spec = nil
			}
		}

		if n.resolver != nil && strings.TrimSpace(text) != "" {
			if specHit {
				n.mu.Lock()
				hasPreTTS := spec.preTTSID != ""
				whisperChecked := spec.whisperChecked
				specWhisper := spec.whisper
				if whisperChecked {
					p.inputWhisper = specWhisper
					audioInput = nil
				}
				n.mu.Unlock()
				if !whisperChecked {
					startParallelWhisper()
				}
				slog.Info("native_speculative_hit", "request", requestTag(p.id), "route", spec.decision.Route, "headstart_ms", turnStarted.Sub(spec.started).Milliseconds())
				specAlreadyDone := false
				select {
				case <-spec.done:
					specAlreadyDone = true
					result, err = spec.result, spec.err
					firstDelta = spec.firstDeltaTime()
				default:
				}
				if spec.webSearchStarted.Load() {
					p.webSearchSeen.Store(true)
				}
				if hasPreTTS {
					p.firstDeltaSeen.Store(true)
					splitter = spec.preSplitter
					promoted := n.promoteSpecPreTTS(p, spec)
					if promoted {
						queued := spec.attachPreChunks(func(chunk string) {
							p.firstDeltaSeen.Store(true)
							n.enqueueStreamSpeech(p, chunk)
						})
						for _, chunk := range queued {
							n.enqueueStreamSpeech(p, chunk)
						}
					}
					if !specAlreadyDone {
						select {
						case <-spec.done:
							result, err = spec.result, spec.err
							firstDelta = spec.firstDeltaTime()
						case <-p.ctx.Done():
							spec.abort()
							return
						}
					}
				} else if !specAlreadyDone {
					useStream := spec.decision.Route == "llm" && n.streamingTTSEnabled()
					if n.ProgressAfter > 0 || useStream {
						n.mu.Lock()
						p.listenOnStreamStart = true
						n.mu.Unlock()
					}
					stop := func() {}
					if n.ProgressAfter > 0 {
						stop = n.progress(p)
					}
					if useStream {
						spec.attachWebSearch(func() {
							p.webSearchSeen.Store(true)
							n.triggerWebSearchCue(p)
						})
						if spec.preSplitter != nil {
							splitter = spec.preSplitter
							queued := spec.attachPreChunks(func(chunk string) {
								p.firstDeltaSeen.Store(true)
								n.enqueueStreamSpeech(p, chunk)
							})
							for _, chunk := range queued {
								p.firstDeltaSeen.Store(true)
								n.enqueueStreamSpeech(p, chunk)
							}
						} else {
							splitter = &sentenceSplitter{}
							spec.attachDelta(func(delta string) {
								if delta != "" {
									p.firstDeltaSeen.Store(true)
								}
								for _, chunk := range splitter.Feed(delta) {
									n.enqueueStreamSpeech(p, chunk)
								}
							})
						}
					}
					select {
					case <-spec.done:
						result, err = spec.result, spec.err
						firstDelta = spec.firstDeltaTime()
					case <-p.ctx.Done():
						spec.abort()
						stop()
						return
					}
					stop()
				}
				if spec.webSearchStarted.Load() {
					p.webSearchSeen.Store(true)
				}
				p.setTelemetry(spec.getTelemetry())
				if err == nil {
					if committer, ok := n.resolver.(interface {
						CommitSpeculative(context.Context, string, Resolution)
					}); ok {
						committer.CommitSpeculative(p.ctx, text, result)
					}
				}
			} else if routed, ok := n.resolver.(RoutedResolver); ok {
				decideStart := time.Now()
				decision := routed.Decide(p.ctx, text)
				decideMS = time.Since(decideStart).Milliseconds()
				slog.Info("native_route_decision", "request", requestTag(p.id), "route", decision.Route, "source", decision.Source)
				if decision.Route != "yandex" {
					startParallelWhisper()
				} else {
					audioInput = nil
				}
				useStream := decision.Route == "llm" && n.streamingTTSEnabled()
				if (decision.Route != "yandex" && n.ProgressAfter > 0) || useStream {
					n.mu.Lock()
					p.listenOnStreamStart = true
					n.mu.Unlock()
				}
				stop := func() {}
				if decision.Route != "yandex" && n.ProgressAfter > 0 {
					stop = n.progress(p)
				}
				resolveCtx := llm.WithResponseTelemetry(p.ctx, func(rt llm.ResponseTelemetry) {
					p.setTelemetry(rt)
				})
				if useStream {
					splitter = &sentenceSplitter{}
					resolveCtx = llm.WithWebSearchStart(resolveCtx, func() {
						p.webSearchSeen.Store(true)
						n.triggerWebSearchCue(p)
					})
					resolveCtx = llm.WithTextDelta(resolveCtx, func(delta string) {
						if delta != "" {
							p.firstDeltaSeen.Store(true)
							if firstDelta.IsZero() {
								firstDelta = time.Now()
							}
						}
						for _, chunk := range splitter.Feed(delta) {
							n.enqueueStreamSpeech(p, chunk)
						}
					})
					resolveCtx = llm.WithTextDone(resolveCtx, func() {
						if rem, _, _ := splitter.Flush(); rem != "" {
							n.enqueueStreamSpeech(p, rem)
						}
					})
				} else {
					resolveCtx = llm.WithWebSearchStart(resolveCtx, func() {
						p.webSearchSeen.Store(true)
					})
				}
				result, err = routed.ResolveDecision(resolveCtx, text, decision)
				stop()
			} else {
				startParallelWhisper()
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
			} else if result.Route == "airplay" {
				result.Answer = "Не удалось изменить состояние AirPlay. Проверьте журнал Quasar Bridge."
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
			gated := p.gated
			inputBytes := p.input
			contBytes := p.continuation
			p.input = nil
			p.continuation = nil
			var err error
			var control []byte
			if gated {
				control = contBytes
				if control == nil {
					control, err = n.makeContinue(p)
				}
			}
			n.mu.Unlock()
			if err == nil {
				if gated {
					err = n.up(p.ctx, websocket.MessageBinary, control)
				} else {
					err = n.up(p.ctx, websocket.MessageBinary, inputBytes)
					if err == nil && contBytes != nil {
						err = n.up(p.ctx, websocket.MessageBinary, contBytes)
					}
				}
			}
			if err == nil {
				err = n.replayCloud(p.ctx, p, frames)
			}
			if err != nil {
				p.cancel()
				n.cancel()
			}
			n.serverMu.Unlock()
			n.recordTurnMetric(p, "yandex", text, false, false, decideMS, turnStarted, time.Time{}, time.Time{})
			slog.Info("native_route", "request", requestTag(p.id), "route", "yandex", "sent", err == nil)
			return
		}
		p.local = true
		p.input = nil
		p.continuation = nil
		n.takeCloudLocked(p, true)
		earlyStream := p.earlyStream
		firstTTS := p.firstTTSAt
		if !p.streaming {
			p.ttsID = newID()
			n.tts[p.ttsID] = p
		}
		n.mu.Unlock()
		n.serverMu.Unlock()
		slog.Info("native_route", "request", requestTag(p.id), "route", result.Route)
		if earlyStream {
			var rem string
			if err != nil {
				// Speak the error message cleanly instead of cutting off in silence.
				rem = result.Answer
			} else if splitter != nil {
				rem, _, _ = splitter.Flush()
			}
			voice := result.Answer
			if result.Route == "llm" {
				voice = speechText(voice)
			}
			if finishErr := n.finishEarlyStream(p, result.Answer, voice, rem); finishErr != nil {
				p.cancel()
				slog.Warn("native_reply_failed", "request", requestTag(p.id))
			}
			n.recordTurnMetric(p, result.Route, text, true, specHit, decideMS, turnStarted, firstDelta, firstTTS)
			return
		}
		if p.gated && !p.streaming {
			if err := n.sendCancel(p.ctx, p.id); err != nil {
				return
			}
		}
		if err := n.reply(p, result); err != nil {
			p.cancel()
			slog.Warn("native_reply_failed", "request", requestTag(p.id))
		}
		n.recordTurnMetric(p, result.Route, text, false, specHit, decideMS, turnStarted, firstDelta, firstTTS)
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
	text := result.Answer
	voice := text
	speech := cmp.Or(result.speech, text)
	if result.Route == "llm" {
		voice = speechText(voice)
		speech = speechText(speech)
	}
	if p.streaming {
		return n.finishDeferred(p, text, voice, speech)
	}
	requestID := p.request.GetHeader().GetRequestId()
	if requestID == "" {
		requestID = p.id
	}
	answer := &response.TAliceResponseProto{Header: &response.TAliceResponseProto_THeader{RequestId: new(requestID), ResponseId: new(newID()), DialogId: new(p.request.GetHeader().GetDialogId()), SequenceNumber: new(p.request.GetHeader().GetSequenceNumber())}, VoiceResponse: &response.TAliceResponseProto_TVoiceResponse{OutputSpeech: &response.TAliceResponseProto_TVoiceResponse_TOutputSpeech{Text: new(voice)}, HasVoiceResponse: true}, Response: &response.TAliceResponseProto_TResponse{Cards: []*response.TAliceResponseProto_TResponse_TCard{{Type: "simple_text", Text: new(text), CardId: new(newID())}}}}
	silentPlayback := n.hasSilentPlayback(p)
	suppressMusicListen := n.skipListenOnMusicEnabled() && p.musicPlaying && !endsWithQuestion(text)
	allowListen := n.ShouldListen && !silentPlayback && !suppressMusicListen && reply.ListeningAllowed(p.ctx)
	answer.VoiceResponse.ShouldListen = allowListen
	if silentPlayback {
		answer.VoiceResponse.HasVoiceResponse = false
		answer.VoiceResponse.OutputSpeech.Text = new("")
	}
	answer.Response.Directives = n.takeSound(p)
	if !silentPlayback && p.musicPlaying && len(answer.Response.Directives) == 0 {
		// Hold DIALOG_CHANNEL cleanly while speaking over music so audio focus
		// returns smoothly to CONTENT_CHANNEL at the exact end of TTS.
		answer.Response.Directives = []*directive.TDirective{{Type: "client_action", Name: "tts_play_placeholder"}}
	}
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_AliceResponse{AliceResponse: answer}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if !p.gated && !p.cloud {
		if err := n.ack(p); err != nil {
			return err
		}
	}
	if err := n.down(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	n.captureDelivered(p, text, true, silentPlayback || hasActionDirectives(answer.Response.Directives), true)
	if silentPlayback {
		return nil
	}
	return n.synthesize(p, speech)
}

func hasActionDirectives(directives []*directive.TDirective) bool {
	for _, d := range directives {
		if d.GetType() != "client_action" || d.GetName() != "tts_play_placeholder" {
			return true
		}
	}
	return false
}
func (n *Native) synthesize(p *nativeRequest, text string) error {
	n.waitWhisperReady(p)
	n.mu.Lock()
	whisper := p.inputWhisper
	n.mu.Unlock()
	rawText := text
	if whisper {
		text = `<speaker is_whisper="true">` + text
		slog.Info("tts_whisper_enabled", "request", requestTag(p.id))
	}
	if strings.Contains(text, "<speaker") {
		n.mu.Lock()
		p.markedTTS = true
		n.mu.Unlock()
	}
	n.mu.Lock()
	ttsID := p.ttsID
	isProgress := ttsID == p.progressTTS
	n.mu.Unlock()
	t := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: ttsID}, Event: &client.TClientMessage_TEvent_TtsGenerate{TtsGenerate: &tts.TTtsGenerate{Text: new(text), Lang: new("ru-RU"), Format: new("audio/opus")}}}}}
	b, err := (wire.Frame{Client: t, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err := n.up(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	if !isProgress {
		n.armTTSWatchdog(p, ttsID, rawText, whisper)
	}
	return nil
}
func endsWithQuestion(text string) bool {
	trimmed := strings.TrimRight(text, " \t\r\n\"'»”’)]}")
	return strings.HasSuffix(trimmed, "?")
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
	p.canceled = true
	p.cancel()
	n.stopSpecLocked(p)
	n.takeCloudLocked(p, true)
	n.mu.Unlock()
	_ = n.sendCancel(n.ctx, p.id)
}

func extractAsrRecognition(asr *asrproto.TAsrResult) string {
	if len(asr.GetRecognition()) > 0 {
		r := asr.GetRecognition()[0]
		if norm := r.GetNormalized(); norm != "" {
			return norm
		}
		var words []string
		for _, w := range r.GetWords() {
			words = append(words, w.GetValue())
		}
		if len(words) > 0 {
			return strings.Join(words, " ")
		}
	}
	if agg := asr.GetAggregatedRecognition(); agg != nil {
		return agg.GetRecognizedText()
	}
	return ""
}

var incompleteSpecTailWords = map[string]bool{
	"и": true, "а": true, "но": true, "или": true, "что": true, "как": true,
	"в": true, "во": true, "на": true, "по": true, "о": true, "об": true,
	"от": true, "до": true, "для": true, "про": true, "при": true, "под": true,
	"над": true, "из": true, "за": true, "с": true, "со": true, "у": true, "к": true, "ко": true,
	"ну": true, "вот": true, "этот": true, "эта": true, "это": true, "эти": true,
	"если": true, "когда": true, "чтобы": true, "чтоб": true, "ли": true, "же": true, "бы": true,
	"который": true, "которая": true, "которое": true, "которые": true,
	"не": true, "ни": true, "уже": true, "еще": true, "очень": true, "просто": true, "типа": true, "короче": true,
}

func normalizeSpecText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "ё", "е")
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
		} else {
			space = true
		}
	}
	res := b.String()
	// Strip leading wakeword prefixes so partials match normalized finals.
	for _, prefix := range []string{"слушай алиса ", "привет алиса ", "окей алиса ", "алиса "} {
		if strings.HasPrefix(res, prefix) {
			res = strings.TrimPrefix(res, prefix)
			break
		}
	}
	return res
}

var specEdgeFillers = map[string]bool{
	"ну": true, "эм": true, "мм": true, "ээ": true, "э": true,
	"вот": true, "пожалуйста": true, "плиз": true,
}

// canonicalSpecKey folds Russian spoken numbers to digits, collapses hyphens
// (already normalized to spaces), and strips edge hesitation/courtesy fillers
// (never negations or content words) so Yandex final ITN matches speculative runs.
func canonicalSpecKey(s string) string {
	norm := normalizeSpecText(s)
	if norm == "" {
		return ""
	}
	folded := foldRussianSpecNumbers(norm)
	fields := strings.Fields(folded)
	start, end := 0, len(fields)
	for start < end && specEdgeFillers[fields[start]] {
		start++
	}
	for end > start && specEdgeFillers[fields[end-1]] {
		end--
	}
	if start >= end {
		return folded
	}
	return strings.Join(fields[start:end], " ")
}

// handleSpeculativePartialLocked inspects non-final AsrResult frames under n.mu.
// Launches speculative LLM immediately when Yandex marks AggregatedRecognition.IsFinal=true
// or when an identical complete partial repeats, OR after a short idle-stability timer
// (default 100ms, 90ms for >=3 words) while Yandex EPD waits in silence before EndOfUtt.
func (n *Native) handleSpeculativePartialLocked(p *nativeRequest, asr *asrproto.TAsrResult) {
	if p.started || p.canceled || p.local || p.cloud {
		return
	}
	cand := strings.TrimSpace(extractAsrRecognition(asr))
	norm := normalizeSpecText(cand)
	canon := canonicalSpecKey(cand)
	if p.spec != nil {
		if norm == "" || norm == p.spec.norm || (canon != "" && canon == p.spec.canonical) {
			return
		}
		n.cleanupSpecPreTTSLocked(p.spec)
		p.spec.abort()
		p.spec = nil
	}
	if p.specTimerCancel != nil {
		p.specTimerCancel()
		p.specTimerCancel = nil
	}
	agg := asr.GetAggregatedRecognition()
	aggFinal := agg != nil && agg.GetIsFinal()
	if !aggFinal && p.specAttempts >= 4 {
		return
	}
	fields := strings.Fields(norm)
	if len(fields) < 2 || utf8.RuneCountInString(norm) < 8 {
		p.specCandidate = norm
		p.specPartialN = 0
		return
	}
	if aggFinal {
		p.specCandidate = norm
		n.wg.Go(func() { n.tryLaunchSpeculative(p, cand, norm, canon, true) })
		return
	}
	if incompleteSpecTailWords[fields[len(fields)-1]] {
		p.specCandidate = norm
		p.specPartialN = 0
		return
	}
	if norm == p.specCandidate && p.specPartialN >= 1 {
		p.specPartialN++
		n.wg.Go(func() { n.tryLaunchSpeculative(p, cand, norm, canon, false) })
		return
	}
	p.specCandidate = norm
	p.specPartialN = 1
	idleDelay := n.SpeculativeIdleDelay
	if idleDelay <= 0 {
		idleDelay = 100 * time.Millisecond
		if len(fields) >= 3 {
			idleDelay = 90 * time.Millisecond
		}
	}
	tctx, tcancel := context.WithCancel(p.ctx)
	p.specTimerCancel = tcancel
	n.wg.Go(func() {
		timer := time.NewTimer(idleDelay)
		defer timer.Stop()
		select {
		case <-tctx.Done():
			return
		case <-timer.C:
		}
		n.tryLaunchSpeculative(p, cand, norm, canon, false)
	})
}

func (n *Native) startSpecPreTTS(p *nativeRequest, spec *speculativeRun, rawChunk string) {
	chunk := strings.TrimSpace(speechText(rawChunk))
	if chunk == "" || strings.Contains(chunk, "<speaker") {
		return
	}
	// Reserve spec.preTTSID synchronously so instant AnswerCache/FastPath hits
	// cannot race spec.done before promoteSpecPreTTS sees preTTSID.
	n.mu.Lock()
	if p.started || p.canceled || p.spec != spec || spec.aborted.Load() || spec.preTTSID != "" || p.ctx.Err() != nil {
		n.mu.Unlock()
		return
	}
	preID := newID()
	spec.preTTSID = preID
	n.tts[preID] = p
	whisperDone := p.whisperDone
	earlyReady := p.whisperEarlyDone
	whisper := p.inputWhisper
	var audioSnap []byte
	if whisperDone == nil && n.autoWhisperEnabled() && len(p.audioInput) > 0 {
		audioSnap = append([]byte(nil), p.audioInput...)
	}
	n.mu.Unlock()

	n.wg.Go(func() {
		w := whisper
		checked := earlyReady
		if whisperDone != nil {
			select {
			case <-whisperDone:
				n.mu.Lock()
				w = p.inputWhisper
				checked = true
				n.mu.Unlock()
			case <-spec.ctx.Done():
				return
			case <-time.After(15 * time.Millisecond):
			}
		} else if len(audioSnap) > 0 {
			if pcm, err := decodeWhisperOpus(audioSnap); err == nil {
				w = acousticWhisper(pcm).Whisper
			}
			checked = true
		}
		if checked {
			n.mu.Lock()
			spec.whisperChecked = true
			spec.whisper = w
			n.mu.Unlock()
		}
		slog.Info("native_speculative_pre_tts", "request", requestTag(p.id), "chunk_bytes", len(chunk), "whisper", w)
		if err := n.sendTtsGenerate(spec.ctx, preID, chunk, w); err != nil {
			n.mu.Lock()
			if spec.preTTSID == preID && !spec.preTTSUsed {
				delete(n.tts, preID)
				spec.preTTSID = ""
			}
			n.mu.Unlock()
		}
	})
}

// promoteSpecPreTTS transitions a pre-synthesized (in-flight or buffered) speculative
// TTS stream into the confirmed live turn right after EndOfUtt for near-0ms first audio.
func (n *Native) promoteSpecPreTTS(p *nativeRequest, spec *speculativeRun) bool {
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || spec.preTTSID == "" || spec.preTTSUsed {
		n.mu.Unlock()
		return false
	}
	preID := spec.preTTSID
	spec.preTTSUsed = true
	p.local = true
	p.streaming = true
	p.earlyStream = true
	p.listenOnStreamStart = true
	p.responseID = newID()
	p.ttsID = preID
	p.ttsInFlight = true
	ready := make(chan struct{})
	p.streamReady = ready
	gated := p.gated
	n.mu.Unlock()

	if gated {
		// Fire WAN sendCancel concurrently so loopback deferredStart + buffered audio
		// flush to 127.0.0.1 with zero WAN write serialization.
		n.wg.Go(func() {
			if err := n.sendCancel(p.ctx, p.id); err != nil {
				p.cancel()
			}
		})
	} else {
		if n.ack(p) != nil {
			close(ready)
			p.cancel()
			return false
		}
	}
	if n.sendDeferredStart(p) != nil {
		close(ready)
		p.cancel()
		return false
	}
	if n.deferredPart(p, "", "", false) != nil {
		close(ready)
		n.abortOpenStream(p)
		p.cancel()
		return false
	}
	close(ready)
	n.keepaliveEarlyStream(p)

	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil {
		n.mu.Unlock()
		return false
	}
	speak := spec.preTTSSpeak
	if speak == nil {
		// Pre-TTS is still in flight upstream; serverFrame will deliver it directly.
		n.mu.Unlock()
		return true
	}
	p.ttsSpeakID = preID
	streamID := spec.preTTSStream
	buf := spec.preTTSBuf
	closed := spec.preTTSClosed
	spec.preTTSSpeak = nil
	spec.preTTSBuf = nil
	spec.preTTSBytes = 0

	speak.GetEvent().Header.RefMessageId = p.id
	if ref := speak.GetEvent().Header.SubRequestRef; ref != nil {
		ref.MessageId = p.id
		ref.RequestId = p.request.GetHeader().GetRequestId()
	}
	speakBytes, err := (wire.Frame{Server: speak, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		n.mu.Unlock()
		return false
	}
	p.audio.next()
	p.audio.source.discardAudio = false
	p.audioStream = streamID
	p.audioStarted = true
	if p.firstTTSAt.IsZero() {
		p.firstTTSAt = time.Now()
	}
	var outAudio []byte
	for _, raw := range buf {
		chunkOut, feedErr := p.audio.feed(raw)
		if feedErr != nil {
			n.mu.Unlock()
			p.cancel()
			return false
		}
		outAudio = append(outAudio, chunkOut...)
	}
	if closed {
		if err := p.audio.endSource(); err != nil {
			n.mu.Unlock()
			p.cancel()
			return false
		}
		outAudio = append(outAudio, p.audio.flushPending(0, 0)...)
		p.ttsInFlight = false
		if !p.audioWaiting {
			p.audioWaiting = true
			n.waitAudioAfter(p, 1200*time.Millisecond)
		}
	}
	n.mu.Unlock()

	slog.Info("native_speculative_pre_tts_delivered", "request", requestTag(p.id), "buffered_bytes", len(outAudio), "already_closed", closed)
	if err := n.down(p.ctx, websocket.MessageBinary, speakBytes); err != nil {
		p.cancel()
		return false
	}
	if len(outAudio) > 0 {
		if err := n.down(p.ctx, websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, streamID), outAudio...)); err != nil {
			p.cancel()
			return false
		}
	}
	return true
}

func (n *Native) tryLaunchSpeculative(p *nativeRequest, text, norm, canonical string, force bool) {
	specRes, ok := n.resolver.(speculativeResolver)
	if !ok || !specRes.AllowsSpeculative() {
		return
	}
	routed, ok := n.resolver.(RoutedResolver)
	if !ok {
		return
	}
	// Pure read-only route preview (never consumes dialogue state or calls classifier LLM).
	decision := specRes.PreviewRoute(p.ctx, text)
	if (decision.Route != "llm" && decision.Route != "fastpath") || decision.Source == "dialogue_retry" || decision.Source == "dialogue_reset" || decision.Source == "bridge_configuration" {
		return
	}
	n.mu.Lock()
	if p.started || p.canceled || p.local || p.cloud || (!force && p.specAttempts >= 4) || p.spec != nil || p.specCandidate != norm || p.ctx.Err() != nil {
		n.mu.Unlock()
		return
	}
	p.specAttempts++
	specCtx, specCancel := context.WithCancel(p.ctx)
	var preSplitter *sentenceSplitter
	if n.streamingTTSEnabled() {
		preSplitter = &sentenceSplitter{}
	}
	spec := &speculativeRun{
		text:        text,
		norm:        norm,
		canonical:   canonical,
		decision:    decision,
		ctx:         specCtx,
		cancel:      specCancel,
		started:     time.Now(),
		preSplitter: preSplitter,
		done:        make(chan struct{}),
	}
	p.spec = spec
	n.mu.Unlock()

	slog.Info("native_speculative_launch", "request", requestTag(p.id), "route", decision.Route, "text_bytes", len(text))
	defer close(spec.done)
	defer specCancel()
	launchPreTTS := func(chunk string) {
		n.startSpecPreTTS(p, spec, chunk)
	}
	if decision.Route == "fastpath" {
		fp, ok := n.resolver.(interface{ PreviewFastPath(string) (string, bool) })
		if !ok {
			return
		}
		ans, ok := fp.PreviewFastPath(text)
		if !ok || strings.TrimSpace(ans) == "" {
			return
		}
		spec.result = Resolution{Route: "llm", Answer: ans}
		if n.streamingTTSEnabled() {
			spec.handleCompleteForPreTTS(ans, launchPreTTS)
		}
		return
	}
	resolveCtx := llm.WithWebSearchStart(withSpeculativeRun(specCtx), func() {
		spec.markWebSearchStart()
	})
	resolveCtx = llm.WithResponseTelemetry(resolveCtx, func(rt llm.ResponseTelemetry) {
		spec.setTelemetry(rt)
	})
	resolveCtx = llm.WithTextDelta(resolveCtx, func(delta string) {
		spec.handleDeltaWithPreTTS(delta, launchPreTTS)
	})
	resolveCtx = llm.WithTextDone(resolveCtx, func() {
		spec.handleTextDone(launchPreTTS)
	})
	spec.result, spec.err = routed.ResolveDecision(resolveCtx, text, decision)
	if spec.err == nil && strings.TrimSpace(spec.result.Answer) != "" && n.streamingTTSEnabled() {
		// Instant cache hits return without streaming deltas; pre-synthesize as one clean chunk.
		spec.handleCompleteForPreTTS(spec.result.Answer, launchPreTTS)
	}
}

func foldRussianSpecNumbers(s string) string {
	words := map[string]int{
		"ноль": 0, "нуль": 0, "один": 1, "одна": 1, "два": 2, "две": 2, "три": 3, "четыре": 4,
		"пять": 5, "шесть": 6, "семь": 7, "восемь": 8, "девять": 9, "десять": 10,
		"одиннадцать": 11, "двенадцать": 12, "тринадцать": 13, "четырнадцать": 14, "пятнадцать": 15,
		"шестнадцать": 16, "семнадцать": 17, "восемнадцать": 18, "девятнадцать": 19,
		"двадцать": 20, "тридцать": 30, "сорок": 40, "пятьдесят": 50, "шестьдесят": 60,
		"семьдесят": 70, "восемьдесят": 80, "девяносто": 90, "сто": 100, "двести": 200,
		"триста": 300, "четыреста": 400, "пятьсот": 500, "шестьсот": 600, "семьсот": 700,
		"восемьсот": 800, "девятьсот": 900,
	}
	fields := strings.Fields(s)
	out := make([]string, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		w := strings.ToLower(fields[i])
		if w == "тысяча" || w == "тысячи" || w == "тысяч" {
			total := 1000
			for i+1 < len(fields) {
				if nv, ok := words[strings.ToLower(fields[i+1])]; ok && nv > 0 && nv < 1000 {
					total += nv
					i++
					continue
				}
				break
			}
			out = append(out, strconv.Itoa(total))
			continue
		}
		if val, ok := words[w]; ok {
			if i+1 < len(fields) {
				next := strings.ToLower(fields[i+1])
				if val >= 1 && val < 10 && (next == "тысячи" || next == "тысяч" || next == "тысяча") {
					total := val * 1000
					i++
					for i+1 < len(fields) {
						if nv, ok2 := words[strings.ToLower(fields[i+1])]; ok2 && nv > 0 && nv < 1000 {
							total += nv
							i++
							continue
						}
						break
					}
					out = append(out, strconv.Itoa(total))
					continue
				}
			}
			total := val
			for i+1 < len(fields) {
				if nv, ok2 := words[strings.ToLower(fields[i+1])]; ok2 {
					if (total >= 20 && total < 100 && total%10 == 0 && nv > 0 && nv < 10) ||
						(total >= 100 && total%100 == 0 && nv > 0 && nv < 100) ||
						(total >= 100 && total%10 == 0 && total%100 >= 20 && nv > 0 && nv < 10) {
						total += nv
						i++
						continue
					}
				}
				break
			}
			out = append(out, strconv.Itoa(total))
			continue
		}
		out = append(out, fields[i])
	}
	return strings.Join(out, " ")
}

func (n *Native) recordTurnMetric(p *nativeRequest, route, query string, streamingTTS, specHit bool, decideMS int64, turnStart, firstDelta, firstTTS time.Time) {
}
