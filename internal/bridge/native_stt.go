package bridge

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	platformaudio "github.com/skrashevich/quasar-bridge/pkg/platform/audio"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	logack "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/log_ack"
	statack "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/request_stat_ack"
	spotter "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/spotter_validation"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	syncstate "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/synchronize_state_response"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

// Access to the decoder, queue and stream table is serialized by Native.mu.
// Unknown streams are private. Only an explicit cloud input opens forwarding.
type localSpeech struct {
	rule           VoiceRule
	preRoll        []float32
	waitUntil      time.Time
	skipped        int
	decoder        platformaudio.Decoder
	pcm            chan []byte
	cancel         context.CancelFunc
	bytes, samples int
	peak           float32
	peakAt         int
	energy         float64
	closeReason    string
	gain           float32
	problem        string
	closed         bool
}

func (s *localSpeech) end() {
	if !s.closed {
		close(s.pcm)
		s.closed = true
	}
	s.decoder = platformaudio.Decoder{}
	s.preRoll = nil
}

func (s *localSpeech) push(chunk []byte, eof bool) {
	if s.closed {
		return
	}
	if !s.decode(chunk, eof) {
		s.cancel()
		s.end()
		return
	}
	if eof {
		s.end()
	}
}

func (s *localSpeech) decode(chunk []byte, eof bool) bool {
	const maxSamples = 30 * 16000
	s.bytes += len(chunk)
	if s.bytes > 1<<20 {
		s.problem = "byte_limit"
		return false
	}
	remaining := maxSamples - s.samples - len(s.preRoll)
	samples, err := s.decoder.Feed(chunk, eof, remaining+1)
	if err != nil || len(samples) > remaining {
		s.problem = "decode"
		if err != nil {
			slog.Warn("native_stt_audio_invalid", "samples", s.samples, "error", err)
		}
		return false
	}
	// The Station sends buffered sound before the actual command. Decode
	// these packets to preserve Opus state, but wait for the SpotterEnd
	// boundary before exposing microphone data to the recognizer. Clients
	// without a boundary retain their first syllables and still work at EOF.
	if !s.waitUntil.IsZero() {
		s.preRoll = append(s.preRoll, samples...)
		if !eof && len(s.preRoll) < 5*16000 && time.Now().Before(s.waitUntil) {
			return true
		}
		s.waitUntil = time.Time{}
		samples, s.preRoll = s.preRoll, nil
	}
	if len(samples) == 0 {
		return true
	}
	if s.peak == 0 {
		silenceOpusLead(samples)
	}
	s.samples += len(samples)
	b := make([]byte, len(samples)*2)
	// Some firmware streams are very quiet. Limit gain to 40 dB and
	// release slowly to avoid pumping background noise between words.
	for i, v := range samples {
		amplitude := max(v, -v)
		s.energy += float64(v) * float64(v)
		if amplitude > s.peak {
			s.peak = amplitude
			s.peakAt = s.samples - len(samples) + i
		}
		s.gain = max(amplitude, s.gain*0.9999)
		v *= min(100, 0.75/max(0.001, s.gain))
		binary.LittleEndian.PutUint16(b[2*i:], uint16(int16(max(-32768, min(32767, v*32768)))))
	}
	select {
	case s.pcm <- b:
		return true
	default:
		s.problem = "queue_limit"
		return false
	}
}

// Opus can decode a quiet lead-in into sub-LSB noise. The 40 dB gain
// below would turn this into a signal that biases the recognizer on
// short words. Keep the timing and pass the first audible frame intact.
func silenceOpusLead(samples []float32) {
	const frame = 160 // 10 ms at 16 kHz
	for block := range slices.Chunk(samples, frame) {
		var energy float32
		for _, v := range block {
			energy += v * v
		}
		if energy >= float32(len(block))/(32768*32768) {
			return
		}
		clear(block)
	}
}

func (n *Native) voiceEvent(ctx context.Context, id string, e *server.TServerMessage_TEvent) error {
	e.Header = &header.TEventHeader{MessageId: newID(), RefMessageId: id}
	return n.voiceMessage(ctx, &server.TServerMessage{Message: &server.TServerMessage_Event{Event: e}})
}

func (n *Native) voiceMessage(ctx context.Context, m *server.TServerMessage) error {
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.down(ctx, websocket.MessageBinary, b)
}

func (n *Native) voiceControl(ctx context.Context, f wire.Frame) (bool, error) {
	e := f.Client.GetEvent()
	id := e.GetHeader().GetMessageId()
	reply := new(server.TServerMessage_TEvent)
	switch f.Kind() {
	case "LogSpotter":
		// May precede VoiceInput and carry a recording of the wake word.
		reply.Event = &server.TServerMessage_TEvent_LogAck{LogAck: &logack.TLogAck{}}
	case "MatchedUser", "AsrRecognize", "RecordInput", "AudioTranscriptionInputRequest", "TranslateInput", "MusicInput":
		return true, nil
	case "RequestStat":
		reply.Event = &server.TServerMessage_TEvent_RequestStatAck{RequestStatAck: &statack.TRequestStatAck{}}
	case "SynchronizeStateRequest":
		if !n.voice.Offline() {
			return false, nil
		}
		reply.Event = &server.TServerMessage_TEvent_SynchronizeStateResponse{SynchronizeStateResponse: &syncstate.TSynchronizeStateResponse{SessionId: n.connectionScope}}
	case "StreamControl":
		sc := f.Client.GetStreamControl()
		key := uint32(sc.GetStreamId())
		n.mu.Lock()
		defer n.mu.Unlock()
		s, ok := n.voiceStreams[key]
		if s != nil && !s.closed && sc.GetSpotterEnd() != nil && !s.waitUntil.IsZero() {
			s.skipped = len(s.preRoll)
			s.preRoll = nil
			s.waitUntil = time.Time{}
		}
		if sc.GetClose() != nil {
			delete(n.voiceStreams, key)
			if s != nil && !s.closed {
				reason := sc.GetClose().GetReason()
				s.closeReason = reason.String()
				// The Station can time out waiting for a cloud ASR result.
				// Let the local recognizer finish audio already delivered
				// after the wake word. Never flush a cancelled recording.
				if reason == stream.TStreamControl_TActionClose_OK ||
					(reason == stream.TStreamControl_TActionClose_NO_SPEECH && s.samples > 0) {
					s.push(nil, true)
				} else {
					s.problem = "aborted"
					s.cancel()
					s.end()
				}
			}
		}
		return !ok || s != nil, nil
	case "opaque":
		return true, nil
	default:
		if f.Legacy != nil {
			return true, nil
		}
		return false, nil
	}
	return true, n.voiceEvent(ctx, id, reply)
}

func (n *Native) inputBytes(data []byte) (bool, bool) {
	if len(data) < 4 {
		return false, false
	}
	key := binary.BigEndian.Uint32(data)
	n.mu.Lock()
	defer n.mu.Unlock()
	s, ok := n.voiceStreams[key]
	if !ok {
		return false, false
	}
	if s == nil {
		return true, true
	}
	s.push(data[4:], false)
	return true, false
}

// The Station can include the activation phrase in the microphone pre-roll.
// Remove only a whole leading invocation, never a name inside the command.
func trimInvocation(text, word string) string {
	text = strings.TrimSpace(text)
	for _, name := range []string{strings.TrimSpace(word), "Алиса", "Яндекс"} {
		if name == "" || len(text) < len(name) || !strings.EqualFold(text[:len(name)], name) {
			continue
		}
		tail := text[len(name):]
		if rest := strings.TrimLeft(tail, " ,.!?…—–-:\t"); rest != tail || tail == "" {
			return rest
		}
	}
	return text
}

// Never reuse VoiceInput or its unknown protobuf fields for cloud text routing.
func (p *nativeRequest) textInput() ([]byte, error) {
	in := &request.TAliceRequestProto{
		Header: p.request.GetHeader(), Application: p.request.GetApplication(),
		Lang: p.request.Lang, Firmware: p.request.Firmware, TtsOptions: p.request.TtsOptions,
		Request: &request.TAliceRequestProto_TRequest{VoiceSession: new(true), Event: &common.TEvent{Type: common.EEventType_text_input.Enum(), Text: new(p.text)}},
	}
	e := &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: p.id}, Event: &client.TClientMessage_TEvent_TextInput{TextInput: in}}
	return (wire.Frame{Client: &client.TClientMessage{Message: &client.TClientMessage_Event{Event: e}}, Prefix: []byte("AAPI")}).Marshal()
}

func (n *Native) startRecognition(p *nativeRequest, ctx context.Context) error {
	if err := n.ack(p); err != nil {
		return err
	}
	if p.request.GetEnableSpotterValidation() {
		err := n.voiceEvent(p.ctx, p.id, &server.TServerMessage_TEvent{Event: &server.TServerMessage_TEvent_SpotterValidation{SpotterValidation: &spotter.TSpotterValidation{Result: spotter.TSpotterValidation_Ok}}})
		if err != nil {
			return err
		}
	}
	var recognize Recognizer
	if n.extensions != nil {
		recognize = n.extensions.SpeechRecognizer()
	}
	n.wg.Go(func() {
		start := time.Now()
		s := p.speech
		defer s.cancel()
		var text string
		err := errors.New("no speech provider")
		if recognize != nil {
			text, err = recognize(ctx, s.rule.Language, s.pcm, nil)
		}
		raw := strings.TrimSpace(text)
		text = trimInvocation(raw, p.request.GetSpotterPhrase())
		n.mu.Lock()
		s.end()
		// A completed stream can still receive late frames. Retain only
		// its closed marker, not the remaining buffered microphone data.
		s.pcm = nil
		n.finishListening(p)
		if p.canceled || p.ctx.Err() != nil || n.listenTurn != p {
			n.mu.Unlock()
			return
		}
		if err != nil || ctx.Err() != nil {
			if s.problem == "" {
				s.problem = "provider"
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.problem = "timeout"
			}
			text = ""
		}
		n.mu.Unlock()
		slog.Info("native_local_stt", "request", requestTag(p.id), "mode", s.rule.Mode,
			"samples", s.samples, "skipped", s.skipped, "peak", int(s.peak*32768),
			"peak_ms", s.peakAt/16, "rms", int(math.Sqrt(s.energy/float64(max(s.samples, 1)))*32768),
			"close_reason", s.closeReason, "words", len(strings.Fields(text)), "invocation", raw != text,
			"issue", s.problem, "recognized", text != "", "elapsed_ms", time.Since(start).Milliseconds())
		result := &asr.TAsrResult{EndOfUtt: new(true), ResponseCode: recognition.EAsrResponseCode_OK.Enum(), Recognition: []*recognition.TAsrRecognition{{Normalized: new(text)}}}
		if n.voiceEvent(p.ctx, p.id, &server.TServerMessage_TEvent{Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: result}}) != nil {
			return
		}
		if n.onLocalText != nil && s.rule.Mode == VoiceText && text != "" {
			n.onLocalText(p.id, text)
		}
		sc := &stream.TStreamControl{MessageId: p.id, StreamId: p.header.GetStreamId(), Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}}
		if n.voiceMessage(p.ctx, &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: sc}}) != nil {
			return
		}
		n.mu.Lock()
		p.text, p.final = text, true
		n.mu.Unlock()
		n.maybeResolve(p)
	})
	return nil
}
