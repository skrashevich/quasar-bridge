package assistant

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/llm"
)

type serviceTools struct{ calls []string }

func (t *serviceTools) Definitions() []llm.Tool {
	return []llm.Tool{definition("p_airplay_media", "Управление", map[string]any{"action": map[string]any{"type": "string"}}, []string{"action"})}
}
func (t *serviceTools) Call(ctx context.Context, name, args string) (any, error) {
	t.calls = append(t.calls, name+args)
	return map[string]any{"connected": true, "playing": false}, nil
}

func TestServiceHistoryBarrier(t *testing.T) {
	agent := Agent{Tools: &Tools{Plugins: &serviceTools{}}}
	if agent.allowedAfterHistory("p_airplay_media") || (&mcpRequestTools{}).AllowedAfterHistory("p_airplay_media") {
		t.Fatal("private history leaked to plugin")
	}
}

func TestAgentAirPlayToolRoundTrip(t *testing.T) {
	receiver := &serviceTools{}
	round := 0
	agent := Agent{Tools: &Tools{Plugins: receiver}, MaxRounds: 2, MaxCalls: 2, Client: chatFunc(func(_ context.Context, messages []llm.Message, definitions []llm.Tool) (llm.Message, error) {
		round++
		if round == 1 {
			if len(definitions) != 1 || definitions[0].Function.Name != "p_airplay_media" {
				t.Fatal("AirPlay capabilities missing from model context")
			}
			return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "pause", Type: "function", Function: llm.FunctionCall{Name: "p_airplay_media", Arguments: `{"action":"pause"}`}}}}, nil
		}
		last := messages[len(messages)-1]
		if last.Role != "tool" || last.ToolCallID != "pause" || !strings.Contains(last.Content, `"connected":true`) || !strings.Contains(last.Content, `"playing":false`) {
			t.Fatalf("model did not receive actual paused status: %+v", last)
		}
		return llm.Message{Role: "assistant", Content: "Пауза."}, nil
	})}
	answer, err := agent.Complete(t.Context(), []llm.Message{{Role: "user", Content: "поставь AirPlay на паузу"}}, false)
	if err != nil || answer != "Пауза." || round != 2 || !reflect.DeepEqual(receiver.calls, []string{`p_airplay_media{"action":"pause"}`}) {
		t.Fatalf("answer=%q calls=%v rounds=%d err=%v", answer, receiver.calls, round, err)
	}
}
