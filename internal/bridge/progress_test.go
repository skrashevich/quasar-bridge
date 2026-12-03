package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/assistant"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	exception "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/event_exception"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_speak"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	endpoint "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/endpoint"
	"google.golang.org/protobuf/encoding/protowire"
)

func delayedLLM(release <-chan struct{}) *Engine {
	return &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, structured bool) (string, error) {
		if structured {
			return `{"route":"llm"}`, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return "Готовый ответ", nil
		}
	})}
}
func TestSlowLocalRequestUsesDeferredResponses(t *testing.T) {
	for _, finalStream := range []uint32{72, 88} {
		for _, omitID := range []bool{false, true} {
			for _, voice := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d/omit_id=%v/voice=%v", finalStream, omitID, voice), func(t *testing.T) { testSlowLocalRequest(t, finalStream, omitID, voice, true) })
			}
		}
	}
	t.Run("listening_disabled", func(t *testing.T) { testSlowLocalRequest(t, 72, false, true, false) })
}

type heldSpokenAnswer struct{ release <-chan struct{} }

func (c heldSpokenAnswer) Chat(ctx context.Context, _ []llm.Message, _ []llm.Tool) (llm.Message, error) {
	select {
	case <-ctx.Done():
		return llm.Message{}, ctx.Err()
	case <-c.release:
		return llm.Message{Role: "assistant", Content: "Готовый ответ."}, nil
	}
}

func TestDeferredSpokenAnswerListensWithToolsAvailable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools *assistant.Tools
	}{
		{"read_only", &assistant.Tools{Config: assistant.Config{Web: true, Time: true, Timezone: "UTC"}}},
		{"speaker_tools", &assistant.Tools{Config: assistant.Config{Configuration: true, PlaySound: true}, Configuration: struct{ assistant.BridgeConfiguration }{}, AirPlay: airPlayListeningController{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Hold the model until the first envelope, before it has chosen a tool.
			release := make(chan struct{})
			engine := &Engine{Assistant: &assistant.Agent{Client: heldSpokenAnswer{release}, Tools: tc.tools, MaxRounds: 1, MaxCalls: 1}}
			n, up, down := soundSession(t, engine)
			n.ProgressAfter = time.Millisecond
			if err := n.Client(t.Context(), websocket.MessageBinary, airPlayListeningInput("tool-policy", "Напиши код сортировки на Go")); err != nil {
				t.Fatal(err)
			}
			r := airPlayListeningResponse(t, down)
			if !r.GetResponse().GetIsStreaming() || !r.GetVoiceResponse().GetShouldListen() {
				t.Fatal("ordinary speech did not schedule listening at stream start")
			}
			for {
				if ev := nextSoundFrame(t, up).Client.GetEvent(); ev.GetTtsGenerate() != nil {
					feedSpeech(t, n, ev.GetHeader().GetMessageId(), 72, false)
					break
				}
			}
			close(release)
			for {
				part := nextSoundFrame(t, down).Server.GetEvent().GetDeferredAliceResponse()
				if len(part.GetBaseResponse().GetDirectives()) > 0 {
					t.Fatal("ordinary spoken answer emitted an action")
				}
				if part.GetIsLast() {
					if !part.GetBaseResponse().GetShouldListen() || part.GetBaseResponse().GetText() != "Готовый ответ." {
						t.Fatal("final speech or listening lost")
					}
					break
				}
			}
		})
	}
}

func testSlowLocalRequest(t *testing.T, finalStream uint32, omitID, voice, shouldListen bool) {
	release := make(chan struct{})
	down := make(chan wire.Frame, 20)
	up := make(chan wire.Frame, 20)
	n := NewNative(t.Context(), func(ctx context.Context, k websocket.MessageType, b []byte) error {
		up <- wire.Decode(b, wire.ClientToServer)
		return nil
	}, func(ctx context.Context, k websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, delayedLLM(release))
	defer n.Close()
	n.ShouldListen = shouldListen
	n.ProgressAfter = 5 * time.Millisecond
	n.ProgressInterval = 10 * time.Millisecond
	input := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "slow-request"}, Event: &client.TClientMessage_TEvent_TextInput{TextInput: &request.TAliceRequestProto{Header: &request.TAliceRequestProto_THeader{RequestId: new("application-request")}, Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Text: new("история")}}}}}}}
	if voice {
		input.GetEvent().Event = &client.TClientMessage_TEvent_VoiceInput{VoiceInput: input.GetEvent().GetTextInput()}
	}
	if err := n.Client(t.Context(), websocket.MessageBinary, aa(input)); err != nil {
		t.Fatal(err)
	}
	next := func() wire.Frame {
		t.Helper()
		select {
		case f := <-down:
			return f
		case <-time.After(time.Second):
			t.Fatal("missing progress frame")
			return wire.Frame{}
		}
	}
	if !voice {
		if f := next(); f.Kind() != "InputStartAck" {
			t.Fatalf("first=%s", f.Kind())
		}
	}
	initial := next()
	if initial.Kind() != "AliceResponse" || !initial.Server.GetEvent().GetAliceResponse().GetResponse().GetIsStreaming() {
		t.Fatal("missing initial streaming response")
	}
	if got := initial.Server.GetEvent().GetAliceResponse().GetVoiceResponse().GetShouldListen(); got != shouldListen {
		t.Fatalf("initial answer should_listen=%v, want %v", got, shouldListen)
	}
	part := next().Server.GetEvent().GetDeferredAliceResponse()
	if part == nil || part.GetIsLast() || part.GetRequestId() != "application-request" || part.GetBaseResponse().GetText() != "" {
		t.Fatal("invalid keepalive")
	}
	if part.GetBaseResponse().GetShouldListen() {
		t.Fatal("keepalive reopened listening")
	}
	var firstTTS wire.Frame
	canceledCloud := false
	for {
		select {
		case firstTTS = <-up:
			if firstTTS.Kind() == "CancelRequest" {
				canceledCloud = true
			}
		case <-time.After(time.Second):
			t.Fatal("missing initial synthesis")
		}
		if firstTTS.Kind() == "TtsGenerate" {
			break
		}
	}
	if voice && !canceledCloud {
		t.Fatal("voice request was not canceled in cloud")
	}
	if firstTTS.Kind() != "TtsGenerate" || firstTTS.Client.GetEvent().GetTtsGenerate().GetText() == "Сейчас проверю." {
		t.Fatal("spoken filler was synthesized")
	}
	setupSpeech := []byte{0xf8, 0x12, 0x34, 0x56}
	feedSpeech(t, n, firstTTS.Client.GetEvent().GetHeader().GetMessageId(), 72, omitID, setupSpeech)
	for len(down) > 0 {
		initial := <-down
		if initial.Kind() == "opaque" && bytes.Contains(initial.Raw, setupSpeech) {
			t.Fatal("setup speech was forwarded to speaker")
		}
		if initial.Kind() == "StreamControl" {
			t.Fatal("initial audio closed")
		}
	}
	close(release)
	for {
		f := next()
		r := f.Server.GetEvent().GetDeferredAliceResponse()
		if r != nil && r.GetIsLast() {
			if got := r.GetBaseResponse().GetShouldListen(); got != shouldListen {
				t.Fatalf("final answer should_listen=%v, want %v", got, shouldListen)
			}
			unknown := r.GetBaseResponse().ProtoReflect().GetUnknown()
			num, typ, count := protowire.ConsumeTag(unknown)
			voice, _ := protowire.ConsumeString(unknown[count:])
			if num != 2 || typ != protowire.BytesType || voice != "Готовый ответ" {
				t.Fatal("missing legacy Voice speech delta")
			}
			if r.GetBaseResponse().GetText() != "Готовый ответ" {
				t.Fatal("wrong final text")
			}
			break
		}
	}
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" || f.Client.GetEvent().GetTtsGenerate().GetText() != "Готовый ответ" || f.Client.GetEvent().GetHeader().GetMessageId() == firstTTS.Client.GetEvent().GetHeader().GetMessageId() {
			t.Fatalf("unexpected up=%s", f.Kind())
		}
		feedSpeech(t, n, f.Client.GetEvent().GetHeader().GetMessageId(), finalStream, omitID)
		for {
			out := next()
			if out.Kind() == "TtsSpeak" {
				t.Fatal("final TTS started a second player")
			}
			if close := out.Server.GetStreamControl(); close != nil {
				if close.GetStreamId() != 72 || close.GetMessageId() != "slow-request" {
					t.Fatal("final audio was not correlated")
				}
				break
			}
			if out.Kind() == "opaque" && binary.BigEndian.Uint32(out.Raw) != 72 {
				t.Fatal("final audio did not use original stream")
			}
		}
	case <-time.After(time.Second):
		t.Fatal("no final TTS")
	}
}

func speechFixture(serial uint32) []byte {
	return speechPacketFixture(serial, []byte{0xf8, 0xff, 0xfe})
}
func speechPacketFixture(serial uint32, packet []byte) []byte {
	o := oggSpeech{serial: serial}
	head := append([]byte("OpusHead"), []byte{1, 1, 0, 0, 0x80, 0xbb, 0, 0, 0, 0, 0}...)
	tags := append([]byte("OpusTags"), make([]byte, 8)...)
	b := o.page(head, 2, 0)
	b = append(b, o.page(tags, 0, 0)...)
	return append(b, o.page(packet, 4, 960)...)
}
func startSpeech(t *testing.T, n *Native, id string, streamID uint32) {
	t.Helper()
	if err := n.Server(t.Context(), websocket.MessageBinary, ttsSpeakFrame(id, streamID)); err != nil {
		t.Fatal(err)
	}
}

func ttsSpeakFrame(id string, streamID uint32) []byte {
	speak := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: id, StreamId: new(int64(streamID))}, Event: &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}}}}}
	return aa(speak)
}

func feedSpeech(t *testing.T, n *Native, id string, streamID uint32, omitID bool, packet ...[]byte) {
	t.Helper()
	startSpeech(t, n, id, streamID)
	source := speechFixture(streamID)
	if len(packet) > 0 {
		source = nil
		for i, p := range packet {
			source = append(source, speechPacketFixture(streamID+uint32(i), p)...)
		}
	}
	sendSpeechPackets(t, n, streamID, source)
	if omitID {
		id = ""
	}
	closeSpeech(t, n, id, streamID)
}

func sendSpeechPackets(t *testing.T, n *Native, streamID uint32, source []byte) {
	t.Helper()
	audio := append(binary.BigEndian.AppendUint32(nil, streamID), source...)
	if err := n.Server(t.Context(), websocket.MessageBinary, audio); err != nil {
		t.Fatal(err)
	}
}

func closeSpeech(t *testing.T, n *Native, id string, streamID uint32) {
	t.Helper()
	closeStream := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{MessageId: id, StreamId: int64(streamID), Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(closeStream)); err != nil {
		t.Fatal(err)
	}
}

func TestNativeCancellationDuringDownstreamWrite(t *testing.T) {
	for _, phase := range []string{"tts speak", "wait audio"} {
		t.Run(phase, func(t *testing.T) {
			var resolver Resolver = immediateRoute{"llm"}
			if phase == "wait audio" {
				resolver = waitingRoute{route: "llm"}
			}
			n, up, _ := soundSession(t, resolver)
			blocked := make(chan struct{})
			unblock := make(chan struct{})
			defer close(unblock)

			down := n.down
			n.down = func(ctx context.Context, k websocket.MessageType, data []byte) error {
				frame := wire.Decode(data, wire.ServerToClient)
				if (phase == "tts speak" && frame.Kind() == "TtsSpeak") ||
					(phase == "wait audio" && frame.Kind() == "opaque" && bytes.Contains(data, []byte{0xf8, 0xff, 0xfe})) {
					select {
					case <-blocked:
					default:
						close(blocked)
						<-unblock
					}
				}
				return down(ctx, k, data)
			}
			if phase == "wait audio" {
				n.ProgressAfter = time.Millisecond
				n.ProgressInterval = time.Hour
			}
			const requestID = "blocked-write"
			if err := n.Client(t.Context(), websocket.MessageBinary, soundInput(requestID)); err != nil {
				t.Fatal(err)
			}
			ttsID := nextSoundFrame(t, up).Client.GetEvent().GetHeader().GetMessageId()
			if phase == "wait audio" {
				feedSpeech(t, n, ttsID, 72, false)
			} else {
				speechDone := make(chan error, 1)
				t.Cleanup(func() {
					if err := <-speechDone; err != nil {
						t.Error(err)
					}
				})
				go func() { speechDone <- n.Server(t.Context(), websocket.MessageBinary, ttsSpeakFrame(ttsID, 72)) }()
			}
			select {
			case <-blocked:
			case <-time.After(2 * time.Second):
				t.Fatal("downstream write did not start")
			}

			cancelDone := make(chan error, 1)
			go func() { cancelDone <- n.Client(t.Context(), websocket.MessageBinary, cloudGateCancel(requestID)) }()
			select {
			case err := <-cancelDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("downstream write blocked cancellation")
			}
			if got := nextSoundFrame(t, up).Client.GetEvent().GetCancelRequest().GetRequestMessageId(); got != ttsID {
				t.Fatalf("canceled TTS %q, want %q", got, ttsID)
			}
		})
	}
}

func TestProgressCancellationStopsWithoutFinalAnswer(t *testing.T) {
	release := make(chan struct{})
	down := make(chan wire.Frame, 20)
	n := NewNative(t.Context(), func(context.Context, websocket.MessageType, []byte) error { return nil }, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, delayedLLM(release))
	n.ProgressAfter = time.Millisecond
	n.ProgressInterval = time.Millisecond
	input := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "cancel-test"}, Event: &client.TClientMessage_TEvent_TextInput{TextInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Text: new("история")}}}}}}}
	if err := n.Client(t.Context(), websocket.MessageBinary, aa(input)); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case f := <-down:
			if f.Kind() == "AliceResponse" {
				n.Close()
				goto closed
			}
		case <-time.After(time.Second):
			n.Close()
			t.Fatal("progress never started")
		}
	}
closed:
	close(release)
	for len(down) > 0 {
		f := <-down
		if f.Server.GetEvent().GetDeferredAliceResponse().GetIsLast() {
			t.Fatal("canceled request produced a final answer")
		}
	}
}

func TestSpokenLocalRoutesScheduleFollowup(t *testing.T) {
	for _, route := range []string{"home", "command"} {
		t.Run(route, func(t *testing.T) {
			n, r, _, down := newCloudGateSession(t, route)
			n.ProgressAfter = time.Millisecond
			close(r.decision)
			if err := n.Client(t.Context(), websocket.MessageBinary, cloudGateInput("local", "question")); err != nil {
				t.Fatal(err)
			}
			ev := wire.Decode(nextCloudGate(t, down), wire.ServerToClient).Server.GetEvent()
			if !ev.GetAliceResponse().GetVoiceResponse().GetShouldListen() {
				t.Fatalf("%s speech did not schedule follow-up", route)
			}
		})
	}
}

// A cancel after IsLast (but before the audio ends) must still reach the
// speaker. A deferred text part after IsLast would be too late.
func TestAbortDeferredFollowup(t *testing.T) {
	for _, stage := range []string{"waiting", "synthesizing", "delivered", "superseded", "disabled"} {
		t.Run(stage, func(t *testing.T) {
			n, r, up, down := newCloudGateSession(t, "llm")
			n.ShouldListen = stage != "disabled"
			n.ProgressAfter = time.Millisecond
			close(r.decision)
			if err := n.Client(t.Context(), websocket.MessageBinary, cloudGateInput("first", "question")); err != nil {
				t.Fatal(err)
			}
			nextTTS := func() string {
				for {
					ev := wire.Decode(nextCloudGate(t, up), wire.ClientToServer).Client.GetEvent()
					if ev.GetTtsGenerate() != nil {
						return ev.GetHeader().GetMessageId()
					}
				}
			}
			first := nextTTS()
			if stage == "delivered" || stage == "synthesizing" {
				feedSpeech(t, n, first, 72, false)
				close(r.answer)
				final := nextTTS()
				if stage == "delivered" {
					feedSpeech(t, n, final, 88, false)
				}
			}
			if stage == "superseded" {
				nextCloudGate(t, r.deciding)
				nextCloudGate(t, r.executing)
				if err := n.Client(t.Context(), websocket.MessageBinary, cloudGateInput("second", "new question")); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := n.Client(t.Context(), websocket.MessageBinary, cloudGateCancel("first")); err != nil {
					t.Fatal(err)
				}
			}
			var revoked int
			for len(down) > 0 {
				ev := wire.Decode(<-down, wire.ServerToClient).Server.GetEvent()
				for _, d := range ev.GetPush().GetDirectives() {
					if d.GetDirectiveType() == endpoint.TCapability_InvalidateAutoListenDirectiveType {
						if ev.GetHeader().GetRefMessageId() != "first" {
							t.Fatal("unscoped abort directive")
						}
						revoked++
					}
				}
			}
			want := 0
			if stage == "waiting" || stage == "synthesizing" {
				want = 1
			}
			if revoked != want {
				t.Fatalf("%s: %d revocations, want %d", stage, revoked, want)
			}
		})
	}
}

func TestProgressSynthesisFailureRevokesOnLiveSession(t *testing.T) {
	n, r, _, down := newCloudGateSession(t, "home")
	n.ProgressAfter = time.Millisecond
	up := n.up
	n.up = func(ctx context.Context, k websocket.MessageType, data []byte) error {
		if wire.Decode(data, wire.ClientToServer).Kind() == "TtsGenerate" {
			return errors.New("synthesis unavailable")
		}
		return up(ctx, k, data)
	}
	close(r.decision)
	if err := n.Client(t.Context(), websocket.MessageBinary, cloudGateInput("aborted", "question")); err != nil {
		t.Fatal(err)
	}
	for {
		ev := wire.Decode(nextCloudGate(t, down), wire.ServerToClient).Server.GetEvent()
		if ev.GetPush() != nil {
			ds := ev.GetPush().GetDirectives()
			if ev.GetHeader().GetRefMessageId() != "aborted" || len(ds) != 1 || ds[0].GetDirectiveType() != endpoint.TCapability_InvalidateAutoListenDirectiveType {
				t.Fatal("wrong cleanup after synthesis failure")
			}
			break
		}
	}
}

func TestDeferredTTSEventException(t *testing.T) {
	for _, stage := range []string{"progress", "final"} {
		t.Run(stage, func(t *testing.T) {
			const requestID = "voice-request"
			const failure = "synthesis failed"
			n, r, up, down := newCloudGateSession(t, "llm")
			n.ProgressAfter = time.Millisecond
			close(r.decision)
			if err := n.Client(t.Context(), websocket.MessageBinary, cloudGateInput(requestID, "question")); err != nil {
				t.Fatal(err)
			}
			requestCtx := nextCloudGate(t, r.executing)
			initial := wire.Decode(nextCloudGate(t, down), wire.ServerToClient).Server.GetEvent()
			if !initial.GetAliceResponse().GetVoiceResponse().GetShouldListen() {
				t.Fatal("initial response did not schedule listening")
			}
			nextTTS := func() string {
				for {
					ev := wire.Decode(nextCloudGate(t, up), wire.ClientToServer).Client.GetEvent()
					if ev.GetTtsGenerate() != nil {
						return ev.GetHeader().GetMessageId()
					}
				}
			}
			errorFrame := func(ttsID string) []byte {
				return aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
					Header: &header.TEventHeader{MessageId: newID(), RefMessageId: ttsID},
					Event: &server.TServerMessage_TEvent_EventException{EventException: &exception.TEventException{
						Error: &exception.TEventException_TError{ErrorMessage: failure},
					}},
				}}})
			}
			ttsID := nextTTS()
			if stage == "final" {
				progressID := ttsID
				feedSpeech(t, n, progressID, 72, false)
				sendCloudGate(t, n, errorFrame(progressID))
				if err := requestCtx.Err(); err != nil {
					t.Fatalf("completed progress synthesis canceled the request: %v", err)
				}
				close(r.answer)
				ttsID = nextTTS()
				for {
					ev := wire.Decode(nextCloudGate(t, down), wire.ServerToClient).Server.GetEvent()
					if ev.GetEventException() != nil {
						t.Fatal("error from the completed progress synthesis reached the speaker")
					}
					if ev.GetDeferredAliceResponse().GetIsLast() {
						break
					}
				}
				sendCloudGate(t, n, errorFrame(progressID))
				if err := requestCtx.Err(); err != nil {
					t.Fatalf("stale progress error canceled final synthesis: %v", err)
				}
			}
			sendCloudGate(t, n, errorFrame(ttsID))
			var revocations int
			for {
				ev := wire.Decode(nextCloudGate(t, down), wire.ServerToClient).Server.GetEvent()
				for _, d := range ev.GetPush().GetDirectives() {
					if d.GetDirectiveType() == endpoint.TCapability_InvalidateAutoListenDirectiveType {
						if ev.GetHeader().GetRefMessageId() != requestID {
							t.Fatal("revocation was not correlated with the speaker input")
						}
						revocations++
					}
				}
				if received := ev.GetEventException(); received != nil {
					if received.GetError().GetErrorMessage() != failure || ev.GetHeader().GetRefMessageId() != requestID {
						t.Fatal("synthesis error was altered or lost its speaker input reference")
					}
					break
				}
			}
			if revocations != 1 || !errors.Is(requestCtx.Err(), context.Canceled) {
				t.Fatalf("at synthesis error: got %d revocations and request error %v, want 1 revocation and cancellation", revocations, requestCtx.Err())
			}
			const lateStreamID = 88
			sendCloudGate(t, n, errorFrame(ttsID), cloudGateSpeak(ttsID, lateStreamID),
				append(binary.BigEndian.AppendUint32(nil, lateStreamID), speechFixture(lateStreamID)...), cloudGateClose(ttsID, lateStreamID))
			assertCloudGateQuiet(t, down)
		})
	}
}

func TestFastLocalAndYandexRequestsDoNotStartProgress(t *testing.T) {
	for _, route := range []string{"llm", "yandex"} {
		t.Run(route, func(t *testing.T) {
			down := make(chan wire.Frame, 10)
			finished := make(chan struct{}, 1)
			r := immediateRoute{route}
			n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, b []byte) error {
				if route == "yandex" && wire.Decode(b, wire.ClientToServer).Kind() == "TextInput" {
					finished <- struct{}{}
				}
				return nil
			}, func(_ context.Context, _ websocket.MessageType, b []byte) error {
				f := wire.Decode(b, wire.ServerToClient)
				down <- f
				if f.Kind() == "AliceResponse" {
					finished <- struct{}{}
				}
				return nil
			}, r)
			n.ProgressAfter = time.Hour
			n.WaitMusic = &WaitMusic{packets: []waitMusicPacket{{[]byte{0xf8, 0x12, 0x34}, 960}}}
			input := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "fast-test"}, Event: &client.TClientMessage_TEvent_TextInput{TextInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Text: new("вопрос")}}}}}}}
			if err := n.Client(t.Context(), websocket.MessageBinary, aa(input)); err != nil {
				t.Fatal(err)
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("resolution blocked")
			}
			n.Close()
			for len(down) > 0 {
				f := <-down
				if f.Server.GetEvent().GetAliceResponse().GetResponse().GetIsStreaming() || f.Kind() == "DeferredAliceResponse" {
					t.Fatal("unexpected progress")
				}
			}
		})
	}
}

type immediateRoute struct{ route string }

func (r immediateRoute) Decide(context.Context, string) RouteDecision {
	return RouteDecision{Route: r.route}
}
func (r immediateRoute) Resolve(ctx context.Context, s string) (Resolution, error) {
	return r.ResolveDecision(ctx, s, r.Decide(ctx, s))
}
func (r immediateRoute) ResolveDecision(context.Context, string, RouteDecision) (Resolution, error) {
	return Resolution{Route: r.route, Answer: "Быстрый ответ"}, nil
}

type supersededRoute struct{ waitingRoute }

func (r supersededRoute) ResolveDecision(ctx context.Context, _ string, _ RouteDecision) (Resolution, error) {
	select {
	case <-r.release:
	case <-ctx.Done():
	}
	return Resolution{Route: "llm"}, context.Canceled
}

func TestSupersededRequestClosesDeferredPlayback(t *testing.T) {
	for _, phase := range []string{"before setup", "during setup", "while music plays"} {
		t.Run(phase, func(t *testing.T) { testSupersededProgress(t, phase) })
	}
}

func testSupersededProgress(t *testing.T, phase string) {
	t.Helper()
	release := make(chan struct{})
	n, up, down := soundSession(t, supersededRoute{waitingRoute{release: release, route: "llm"}})
	n.ProgressAfter = time.Millisecond
	n.ProgressInterval = time.Hour
	music := []byte{0xf8, 0x12, 0x34, 0x67}
	n.WaitMusic = &WaitMusic{packets: []waitMusicPacket{{music, 960}}}
	if err := n.Client(t.Context(), websocket.MessageBinary, soundInput("superseded")); err != nil {
		t.Fatal(err)
	}
	setup := nextSoundFrame(t, up).Client.GetEvent()
	if setup.GetTtsGenerate() == nil {
		t.Fatal("missing setup synthesis")
	}
	id := setup.GetHeader().GetMessageId()
	if phase == "during setup" {
		startSpeech(t, n, id, 72)
	}
	if phase == "while music plays" {
		feedSpeech(t, n, id, 72, false)
		for {
			frame := nextSoundFrame(t, down)
			if frame.Kind() == "opaque" && bytes.Contains(frame.Raw, music) {
				break
			}
		}
	}
	close(release)
	var ended, closed, finalized bool
	for (phase == "while music plays" && !ended) || (phase != "before setup" && !closed) || !finalized {
		f := nextSoundFrame(t, down)
		if f.Kind() == "opaque" && len(f.Raw) > 9 && f.Raw[9]&4 != 0 {
			if phase != "while music plays" {
				t.Fatal("sent Ogg EOS without an Opus header")
			}
			ended = true
		}
		if sc := f.Server.GetStreamControl(); sc.GetClose() != nil {
			if sc.GetStreamId() != 72 || sc.GetMessageId() != "superseded" {
				t.Fatal("closed a different stream")
			}
			closed = true
		}
		if result := f.Server.GetEvent().GetDeferredAliceResponse(); result.GetIsLast() {
			if result.GetBaseResponse().GetShouldListen() || result.GetBaseResponse().GetText() != "" {
				t.Fatal("superseded request spoke or reopened listening")
			}
			finalized = true
		}
	}

	if phase == "before setup" {
		// UniProxy may finish synthesizing after the request was superseded.
		feedSpeech(t, n, id, 72, false)
		select {
		case f := <-down:
			t.Fatalf("late TTS escaped cancellation: %s", f.Kind())
		default:
		}
	}
}
