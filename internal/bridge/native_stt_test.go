package bridge

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	logspotter "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/log_spotter"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	eventsource "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/data/event_source"
)

type voiceFixture struct {
	fakeSpeech
	recognize Recognizer
}

func (v *voiceFixture) SpeechRecognizer() Recognizer   { return v.recognize }
func (v *voiceFixture) Notify(context.Context, string) {}

func speechFrames(t *testing.T, tag string) [][]byte {
	t.Helper()
	b, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	event := func(e *client.TClientMessage_TEvent) []byte {
		return aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: e}})
	}
	input := &request.TAliceRequestProto{EventSource: &eventsource.TEventSource{Id: new(tag)}, SpotterPhrase: new("private"), Request: &request.TAliceRequestProto_TRequest{}}
	frames := [][]byte{event(&client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "activation", StreamId: new(int64(2))}, Event: &client.TClientMessage_TEvent_LogSpotter{LogSpotter: &logspotter.TLogSpotter{}}}),
		{0, 0, 0, 2, 7, 9},
		event(&client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "speech", StreamId: new(int64(3))}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: input}})}
	for len(b) > 0 {
		size := min(281, len(b))
		frames = append(frames, append(binary.BigEndian.AppendUint32(nil, 3), b[:size]...))
		b = b[size:]
	}
	sc := &stream.TStreamControl{MessageId: "speech", StreamId: 3, Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}}
	return append(frames, aa(&client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: sc}}), []byte{0, 0, 0, 3, 42, 43})
}

func TestLocalSpeechOnlyForwardsApprovedText(t *testing.T) {
	for _, mode := range []string{"text", "missing", "failed", "damaged", "offline", "early", "no_speech", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var called atomic.Int32
			host := new(voiceFixture)
			if mode != "missing" {
				host.recognize = func(ctx context.Context, language string, audio <-chan []byte, _ chan<- string) (string, error) {
					if language != "uk" {
						return "", errors.New("wrong language")
					}
					total := 0
					for b := range audio {
						total += len(b)
						if mode == "early" {
							break
						}
					}
					if total == 0 || mode == "failed" {
						return "", errors.New("recognizer unavailable")
					}
					return "test transcript", nil
				}
			}
			up := make(chan wire.Frame, 128)
			down := make(chan wire.Frame, 128)
			n := NewNative(ctx, func(_ context.Context, _ websocket.MessageType, b []byte) error {
				up <- wire.Decode(b, wire.ClientToServer)
				return nil
			},
				func(_ context.Context, _ websocket.MessageType, b []byte) error {
					down <- wire.Decode(b, wire.ServerToClient)
					return nil
				},
				resolverFunc(func(context.Context, string) (Resolution, error) {
					called.Add(1)
					return Resolution{Route: "yandex"}, nil
				}))
			defer n.Close()
			n.extensions = host
			selection := VoiceText
			if mode == "offline" {
				selection = VoiceOffline
			}
			n.voice = VoicePolicy{Mode: VoiceCloud, Language: "ru", Rules: []VoiceRule{{Word: "lab", Language: "uk", Mode: selection}}}
			frames := speechFrames(t, stationWakewordTag("lab"))
			accept := mode == "text" || mode == "early" || mode == "no_speech"
			if mode == "no_speech" || mode == "cancel" {
				spot := &stream.TStreamControl{MessageId: "speech", StreamId: 3,
					Action: &stream.TStreamControl_SpotterEnd{SpotterEnd: &stream.TStreamControl_TActionSpotterEnd{}}}
				frames = slices.Insert(frames, 3, aa(&client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: spot}}))
				reason := stream.TStreamControl_TActionClose_NO_SPEECH
				if mode == "cancel" {
					reason = stream.TStreamControl_TActionClose_CANCEL
				}
				close := &stream.TStreamControl{MessageId: "speech", StreamId: 3,
					Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{Reason: reason}}}
				frames[len(frames)-2] = aa(&client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: close}})
			}
			if mode == "damaged" {
				frames[3][4] ^= 1
			}
			for _, b := range frames {
				if err := n.Client(ctx, websocket.MessageBinary, b); err != nil {
					t.Fatal(err)
				}
			}
			for {
				select {
				case <-ctx.Done():
					t.Fatal("no final response")
				case f := <-up:
					if !accept || f.Kind() != "TextInput" {
						t.Fatalf("unexpected upstream %s", f.Kind())
					}
					e := f.Client.GetEvent()
					if e.GetHeader().StreamId != nil || e.GetTextInput().GetSpotterPhrase() != "" || e.GetTextInput().GetRequest().GetEvent().GetText() != "test transcript" {
						t.Fatal("unsafe text input")
					}
					n.wg.Wait()
					if len(up) != 0 || called.Load() != 1 {
						t.Fatal("duplicate upstream input")
					}
					return
				case f := <-down:
					if f.Kind() == "AliceResponse" {
						n.wg.Wait()
						if len(up) != 0 || called.Load() != 0 || accept {
							t.Fatal("unexpected routing")
						}
						return
					}
				}
			}
		})
	}
}

func TestOfflineVoiceProxyDoesNotDial(t *testing.T) {
	var dialed, executed atomic.Bool
	cloud := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dialed.Store(true) }))
	defer cloud.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e := &Engine{Extensions: &voiceFixture{recognize: func(_ context.Context, _ string, in <-chan []byte, _ chan<- string) (string, error) {
		for range in {
		}
		return "test", nil
	}}}
	cfg := DefaultRoutingConfig()
	cfg.Commands = map[string]RoutingCommand{"test": {Path: "/test", Plugin: &PluginRun{Offline: true,
		Acquire: func(c context.Context) (context.Context, context.CancelFunc, error) { return c, func() {}, nil },
		Service: func(context.Context, string) (string, error) { executed.Store(true); return "local answer", nil }}}}
	cfg.Rules = []RoutingRule{{Name: "test", Route: "command", Command: "test", Match: RoutingMatch{ContainsAny: []string{"test"}}}}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(&Proxy{Upstream: "ws" + strings.TrimPrefix(cloud.URL, "http"),
		Voice:      func() (VoicePolicy, <-chan struct{}) { return VoicePolicy{Mode: VoiceOffline, Language: "ru"}, nil },
		NewSession: func(c context.Context, up, down Sender) Session { return NewNative(c, up, down, e) }})
	defer proxy.Close()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(proxy.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	for _, b := range speechFrames(t, "") {
		if err := ws.Write(ctx, websocket.MessageBinary, b); err != nil {
			t.Fatal(err)
		}
	}
	for {
		_, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if r := wire.Decode(b, wire.ServerToClient).Server.GetEvent().GetAliceResponse(); r != nil {
			if dialed.Load() || !executed.Load() || r.GetVoiceResponse().GetHasVoiceResponse() || r.GetResponse().GetCards()[0].GetText() != "local answer" {
				t.Fatal("invalid offline answer")
			}
			break
		}
	}
}

func TestVoiceRulePriority(t *testing.T) {
	p := VoicePolicy{Mode: VoiceOffline, Language: "ru", Rules: []VoiceRule{
		{Word: "Алиса", Mode: VoiceCloud, Language: "ru"},
		{Word: "lab", Mode: VoiceText, Language: "en"},
	}}
	if p.Validate() != nil || p.Offline() {
		t.Fatal("invalid mixed policy")
	}
	if p.selectInput("", "алиса").Mode != VoiceCloud || p.selectInput("lab", "Алиса").Language != "en" || p.selectInput("", "").Mode != VoiceOffline {
		t.Fatal("unexpected voice rule priority")
	}
	if p.selectInput(stationWakewordTag("lab"), "").Mode != VoiceText {
		t.Fatal("tagged command ignored")
	}
	p.Rules = append(p.Rules, VoiceRule{Word: "АЛИСА", Mode: VoiceCloud, Language: "en"})
	if p.Validate() == nil {
		t.Fatal("ambiguous phrase accepted")
	}
}

func TestTrimInvocation(t *testing.T) {
	for raw, want := range map[string]string{
		"Алиса, сколько места на колонке?": "сколько места на колонке?",
		"алиса": "", "включи Алису": "включи Алису", "Алисам привет": "Алисам привет",
		"Мой помощник! Время": "Время", "как дела": "как дела",
	} {
		if got := trimInvocation(raw, "Мой помощник"); got != want {
			t.Errorf("got %q, expected %q", got, want)
		}
	}
}

func TestSpotterEndDropsPrerollKeepsOpusState(t *testing.T) {
	audio, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	s := &localSpeech{pcm: make(chan []byte, 3), cancel: func() {}, waitUntil: time.Now().Add(time.Second)}
	n := &Native{voiceStreams: map[uint32]*localSpeech{1: s}}
	s.push(audio, false)
	if len(s.pcm) > 0 || len(s.preRoll) == 0 {
		t.Fatal("forwarded activation")
	}
	sc := &stream.TStreamControl{StreamId: 1, MessageId: "wake", Action: &stream.TStreamControl_SpotterEnd{SpotterEnd: &stream.TStreamControl_TActionSpotterEnd{}}}
	f := wire.Frame{Client: &client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: sc}}}
	if handled, err := n.voiceControl(t.Context(), f); !handled || err != nil {
		t.Fatal("missed boundary")
	}
	if s.decoder.Packets() < 3 || len(s.preRoll) != 0 || s.skipped == 0 {
		t.Fatal("invalid decoder state")
	}
	s.push(audio, true)
	if len(s.pcm) != 1 || len(<-s.pcm) != 2*s.skipped {
		t.Fatal("unexpected output")
	}
}

func TestSilenceOpusLead(t *testing.T) {
	const lsb = float32(1.0 / 32768)
	for _, n := range []int{40, 160, 320, 960} {
		noise := slices.Repeat([]float32{lsb / 2, -lsb / 2}, n/2)
		silenceOpusLead(noise)
		if !slices.Equal(noise, make([]float32, n)) {
			t.Fatal("residual noise in initial silence")
		}
	}
	samples := slices.Repeat([]float32{lsb / 2}, 480)
	samples[200] = 16 * lsb
	want := slices.Clone(samples)
	clear(want[:160])
	silenceOpusLead(samples)
	if !slices.Equal(samples, want) {
		t.Fatal("changed onset, quiet ending or timing")
	}
}

func TestLocalSpeechStreamClose(t *testing.T) {
	audio, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		reason         stream.TStreamControl_TActionClose_EReason
		preroll, abort bool
	}{
		{"normal", stream.TStreamControl_TActionClose_OK, false, false},
		{"no_speech_after_input", stream.TStreamControl_TActionClose_NO_SPEECH, false, false},
		{"no_speech_only_preroll", stream.TStreamControl_TActionClose_NO_SPEECH, true, true},
		{"cancel", stream.TStreamControl_TActionClose_CANCEL, false, true},
		{"error", stream.TStreamControl_TActionClose_INTERNAL_ERROR, false, true},
		{"stop", stream.TStreamControl_TActionClose_STOP_RECORDING, false, true},
		{"source_lost", stream.TStreamControl_TActionClose_AUDIO_SOURCE_STOPPED, false, true},
		{"unknown", 99, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := &localSpeech{pcm: make(chan []byte, 2), cancel: cancel}
			if tc.preroll {
				s.waitUntil = time.Now().Add(time.Minute)
			}
			n := &Native{voiceStreams: map[uint32]*localSpeech{1: s}}
			s.push(audio, false)
			sc := &stream.TStreamControl{StreamId: 1, Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{Reason: tc.reason}}}
			f := wire.Frame{Client: &client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: sc}}}
			if handled, err := n.voiceControl(ctx, f); !handled || err != nil {
				t.Fatal("missed close", err)
			}
			if !s.closed || len(n.voiceStreams) != 0 || (ctx.Err() != nil) != tc.abort || s.closeReason != tc.reason.String() {
				t.Fatalf("close=%q closed=%v ctx=%v problem=%q", s.closeReason, s.closed, ctx.Err(), s.problem)
			}
			if tc.preroll && len(s.pcm) != 0 {
				t.Fatal("forwarded activation audio")
			}
			if !tc.abort && (len(s.pcm) != 1 || s.problem != "") {
				t.Fatal("lost audio", s.problem)
			}
		})
	}
}
