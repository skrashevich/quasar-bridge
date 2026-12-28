package bridge

import (
	"context"
	"errors"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/assistant"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	endpoint "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/endpoint"
	"google.golang.org/protobuf/encoding/protowire"
)

type airPlayListeningController struct {
	controlErr, statusErr error
	wait                  <-chan struct{}
}

func (c airPlayListeningController) Control(ctx context.Context, action string) (string, error) {
	if action == "start" && c.wait != nil {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-c.wait:
		}
	}
	return "Готово.", c.controlErr
}
func (c airPlayListeningController) Definitions() []llm.Tool {
	var tools []llm.Tool
	for _, id := range []string{"start", "stop", "status", "media"} {
		tools = append(tools, llm.Tool{Type: "function", Function: llm.Function{Name: "p_airplay_" + id}})
	}
	return tools
}
func (c airPlayListeningController) Call(ctx context.Context, name, args string) (any, error) {
	return c.invoke(ctx, strings.TrimPrefix(name, "p_airplay_"))
}
func (c airPlayListeningController) invoke(ctx context.Context, action string) (string, error) {
	msg, err := c.Control(ctx, action)
	if err == nil && action == "start" {
		reply.SuppressListening(ctx)
	}
	if err == nil {
		err = c.statusErr
	}
	return msg, err
}

func receiverRules(cfg *RoutingConfig, call func(context.Context, string) (string, error)) {
	cfg.Commands = map[string]RoutingCommand{}
	for action, text := range map[string]string{"start": "включи airplay", "stop": "выключи airplay", "status": "статус airplay"} {
		id := "p.airplay." + action
		cfg.Commands[id] = RoutingCommand{Path: "/unused", Plugin: &PluginRun{
			Acquire: func(ctx context.Context) (context.Context, context.CancelFunc, error) { return ctx, func() {}, nil },
			Service: func(ctx context.Context, _ string) (string, error) { return call(ctx, action) },
		}}
		cfg.Rules = append(cfg.Rules, RoutingRule{Name: id, Route: "command", Command: id, Match: RoutingMatch{StartsWithAny: []string{text}, ExactPlugin: true}})
	}
}

type airPlayListeningChat struct {
	tool, args string
	wait       <-chan struct{}
	finalErr   error
}

func (c airPlayListeningChat) Chat(ctx context.Context, messages []llm.Message, _ []llm.Tool) (llm.Message, error) {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			if messages[i].Content == "информация" {
				return llm.Message{Role: "assistant", Content: "Обычный ответ."}, nil
			}
			break
		}
	}
	if messages[len(messages)-1].Role != "tool" {
		return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "airplay", Type: "function", Function: llm.FunctionCall{Name: c.tool, Arguments: c.args}}}}, nil
	}
	if c.wait != nil {
		select {
		case <-ctx.Done():
			return llm.Message{}, ctx.Err()
		case <-c.wait:
		}
	}
	return llm.Message{Role: "assistant", Content: "Готово."}, c.finalErr
}

func airPlayListeningEngine(t *testing.T, control airPlayListeningController, chat airPlayListeningChat) *Engine {
	t.Helper()
	e := &Engine{Assistant: &assistant.Agent{Tools: &assistant.Tools{Plugins: control}, Client: chat, MaxRounds: 2, MaxCalls: 2}}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	receiverRules(&cfg, control.invoke)
	cfg.DefaultRoute = "llm"
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	return e
}

func airPlayListeningInput(id, text string) []byte {
	return aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: id}, Event: &client.TClientMessage_TEvent_TextInput{TextInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Text: new(text)}}}}}}})
}

func airPlayListeningResponse(t *testing.T, down <-chan wire.Frame) *response.TAliceResponseProto {
	t.Helper()
	for {
		if r := nextSoundFrame(t, down).Server.GetEvent().GetAliceResponse(); r != nil {
			return r
		}
	}
}

// Missing success-only suppression reopens the microphone after starting AirPlay;
// route/text-based suppression would also break the status, stop and failure cases.
func TestAirPlayStartSuppressesListeningOnlyForSuccessfulRequest(t *testing.T) {
	failure := errors.New("fixture failure")
	for _, tc := range []struct {
		name, text, tool, args          string
		controlErr, statusErr, finalErr error
		disableListening, wantListen    bool
	}{
		{name: "native_start", text: "включи airplay"},
		{name: "native_start_config_disabled", text: "включи airplay", disableListening: true},
		{name: "native_start_failed", text: "включи airplay", controlErr: failure, wantListen: true},
		{name: "native_status", text: "статус airplay", wantListen: true},
		{name: "native_stop", text: "выключи airplay", wantListen: true},
		{name: "native_pause", text: "пауза", wantListen: true},
		{name: "tool_start", tool: "p_airplay_start", args: `{}`},
		{name: "tool_start_failed", tool: "p_airplay_start", args: `{}`, controlErr: failure, wantListen: true},
		{name: "tool_status", tool: "p_airplay_status", args: `{}`, wantListen: true},
		{name: "tool_stop", tool: "p_airplay_stop", args: `{}`, wantListen: true},
		{name: "tool_pause", tool: "p_airplay_media", args: `{"action":"pause"}`, wantListen: true},
		{name: "tool_start_then_status_error", tool: "p_airplay_start", args: `{}`, statusErr: failure},
		{name: "tool_start_then_model_error", tool: "p_airplay_start", args: `{}`, finalErr: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := airPlayListeningEngine(t, airPlayListeningController{controlErr: tc.controlErr, statusErr: tc.statusErr}, airPlayListeningChat{tool: tc.tool, args: tc.args, finalErr: tc.finalErr})
			n, _, down := soundSession(t, engine)
			n.ShouldListen = !tc.disableListening
			text := tc.text
			if text == "" {
				text = "подготовь приёмник по моей просьбе"
			}
			if err := n.Client(t.Context(), websocket.MessageBinary, airPlayListeningInput("airplay", text)); err != nil {
				t.Fatal(err)
			}
			voice := airPlayListeningResponse(t, down).GetVoiceResponse()
			if voice.GetShouldListen() != tc.wantListen {
				t.Fatalf("should_listen=%v, want %v", voice.GetShouldListen(), tc.wantListen)
			}
			if !voice.GetHasVoiceResponse() || voice.GetOutputSpeech().GetText() == "" {
				t.Fatal("AirPlay response lost its spoken confirmation")
			}
			if err := n.Client(t.Context(), websocket.MessageBinary, airPlayListeningInput("next", "информация")); err != nil {
				t.Fatal(err)
			}
			if next := airPlayListeningResponse(t, down).GetVoiceResponse(); next.GetShouldListen() != !tc.disableListening {
				t.Fatal("AirPlay listening policy leaked into the next request")
			}
		})
	}
}

func TestAirPlayStartDeferredResponseKeepsSpeechWithoutListening(t *testing.T) {
	for _, mode := range []string{"native", "tool", "tool_model_error", "tool_starts_after_placeholder"} {
		t.Run(mode, func(t *testing.T) {
			release := make(chan struct{})
			control := airPlayListeningController{}
			chat := airPlayListeningChat{tool: "p_airplay_start", args: `{}`}
			text := "подготовь приёмник по моей просьбе"
			if mode == "native" {
				control.wait = release
				text = "включи airplay"
			} else if mode == "tool_starts_after_placeholder" {
				control.wait = release
			} else {
				chat.wait = release
				if mode == "tool_model_error" {
					chat.finalErr = errors.New("model failed after starting AirPlay")
				}
			}
			engine := airPlayListeningEngine(t, control, chat)
			n, up, down := soundSession(t, engine)
			n.ProgressAfter = time.Millisecond
			n.ProgressInterval = time.Millisecond
			if err := n.Client(t.Context(), websocket.MessageBinary, airPlayListeningInput("stream", text)); err != nil {
				t.Fatal(err)
			}
			initial := airPlayListeningResponse(t, down)
			scheduled := initial.GetVoiceResponse().GetShouldListen()
			if !initial.GetResponse().GetIsStreaming() || ((mode == "native" || mode == "tool_starts_after_placeholder") && !scheduled) {
				t.Fatalf("unexpected initial AirPlay response: scheduled=%v", scheduled)
			}
			for {
				f := nextSoundFrame(t, up)
				if f.Kind() == "TtsGenerate" {
					feedSpeech(t, n, f.Client.GetEvent().GetHeader().GetMessageId(), 72, false)
					break
				}
			}
			for parts := 0; parts < 2; {
				if part := nextSoundFrame(t, down).Server.GetEvent().GetDeferredAliceResponse(); part != nil {
					if part.GetIsLast() || part.GetBaseResponse().GetShouldListen() {
						t.Fatal("AirPlay keepalive reopened listening")
					}
					parts++
				}
			}
			// A concurrent request on another socket uses the same Engine and tools.
			// Successful AirPlay start must not change that request's microphone policy.
			other, _, otherDown := soundSession(t, engine)
			if err := other.Client(t.Context(), websocket.MessageBinary, airPlayListeningInput("other", "информация")); err != nil {
				t.Fatal(err)
			}
			if !airPlayListeningResponse(t, otherDown).GetVoiceResponse().GetShouldListen() {
				t.Fatal("AirPlay policy leaked to a concurrent request")
			}
			close(release)
			revoked := 0
			for {
				part := nextSoundFrame(t, down).Server.GetEvent().GetDeferredAliceResponse()
				for _, d := range part.GetBaseResponse().GetDirectives() {
					if d.GetDirectiveType() == endpoint.TCapability_InvalidateAutoListenDirectiveType {
						revoked++
					}
				}
				if part == nil || !part.GetIsLast() {
					continue
				}
				if part.GetBaseResponse().GetShouldListen() || part.GetBaseResponse().GetText() == "" {
					t.Fatal("AirPlay final response reopened listening or lost confirmation")
				}
				if (scheduled && revoked != 1) || (!scheduled && revoked != 0) {
					t.Fatalf("scheduled=%v, got %d revocations before final speech", scheduled, revoked)
				}
				unknown := part.GetBaseResponse().ProtoReflect().GetUnknown()
				num, typ, count := protowire.ConsumeTag(unknown)
				voice, _ := protowire.ConsumeString(unknown[count:])
				if num != 2 || typ != protowire.BytesType || voice == "" {
					t.Fatal("AirPlay final response lost legacy speech")
				}
				break
			}
			for {
				if speech := nextSoundFrame(t, up).Client.GetEvent().GetTtsGenerate(); speech != nil {
					if speech.GetText() == "" {
						t.Fatal("AirPlay confirmation was not synthesized")
					}
					break
				}
			}
		})
	}
}
