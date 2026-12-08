package bridge

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	eventsource "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/data/event_source"

	"github.com/skrashevich/quasar-bridge/internal/journal"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

// The conversation journal must name the agent from the moment a request is
// routed: the question was journaled earlier, without a route.
func TestConversationJournalsTheAgentOfARoutedRequest(t *testing.T) {
	w := new(journal.Writer)
	defer w.Close()
	c := journal.DefaultConfig()
	c.Enabled = true
	c.Path = filepath.Join(t.TempDir(), "turns.jsonl")
	if err := w.Configure(c); err != nil {
		t.Fatal(err)
	}
	log := newConversation(w)
	input := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "device-request"}, Event: &client.TClientMessage_TEvent_TextInput{TextInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Text: new("секретный вопрос")}}}}}}}
	log.client(aa(input))
	log.agent("device-request", "jarvis")
	log.route("device-request", "llm")

	data, err := os.ReadFile(c.Path)
	if err != nil {
		t.Fatal(err)
	}
	var events []journal.Event
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e journal.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	if len(events) != 3 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Event != "request" || events[0].Agent != "" {
		t.Fatalf("the question precedes routing and carries no agent: %+v", events[0])
	}
	for _, e := range events[1:] {
		if e.Event != "route" || e.Agent != "jarvis" {
			t.Fatalf("routed events must name the agent: %+v", e)
		}
	}
	if events[2].Route != "llm" {
		t.Fatalf("route lost: %+v", events[2])
	}
}

func TestConversationWithoutAgentWritesNoAgentField(t *testing.T) {
	w := new(journal.Writer)
	defer w.Close()
	c := journal.DefaultConfig()
	c.Enabled = true
	c.Path = filepath.Join(t.TempDir(), "turns.jsonl")
	if err := w.Configure(c); err != nil {
		t.Fatal(err)
	}
	log := newConversation(w)
	log.route("device-request", "llm")
	data, err := os.ReadFile(c.Path)
	if err != nil || strings.Contains(string(data), "agent") {
		t.Fatalf("journal format changed for the main LLM: %q %v", data, err)
	}
}

// The tools of an agent, and of the main LLM, read the journal under their own scope.
func TestFallbackScopesJournalReadsToTheHandler(t *testing.T) {
	var scopes []string
	probe := func(name string) completionFunc {
		return func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
			scopes = append(scopes, name+":main="+boolText(journal.Visible(ctx, ""))+",jarvis="+boolText(journal.Visible(ctx, "jarvis")))
			return "ответ", nil
		}
	}
	e := &Engine{LLM: probe("main"), Agents: map[string]*Agent{"jarvis": {LLM: probe("jarvis")}}}
	if err := e.SetRouting(agentRouting()); err != nil {
		t.Fatal(err)
	}
	ask(t, e, t.Context(), "Расскажи про Рим", "")
	ask(t, e, t.Context(), "Расскажи про Рим", agentWord)
	want := []string{"main:main=true,jarvis=false", "jarvis:main=false,jarvis=true"}
	if strings.Join(scopes, " ") != strings.Join(want, " ") {
		t.Fatalf("scopes = %q, want %q", scopes, want)
	}
}

func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// A routed request reports its agent to the journal before the answer is produced.
func TestNativeReportsTheAgentOfAWakewordRequest(t *testing.T) {
	const jarvis = "1fb379a3-a415-567d-9bc5-977cd44928b3" // station-wakeword tag of "джарвис"
	var main, agent recorded
	e := newAgentEngine(t, &main, &agent)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	send := func(context.Context, websocket.MessageType, []byte) error { return nil }
	n := NewNative(ctx, send, send, e)
	defer n.Close()
	agents := make(chan [2]string, 4)
	routes := make(chan [2]string, 4)
	n.OnAgent = func(id, name string) { agents <- [2]string{id, name} }
	n.OnRoute = func(id, route string) { routes <- [2]string{id, route} }

	for _, tc := range []struct{ id, tag, route, agent string }{
		{"tagged", jarvis, "llm", "jarvis"},
		{"plain", "", "llm", ""},
	} {
		req := &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{}}}
		if tc.tag != "" {
			req.EventSource = &eventsource.TEventSource{Id: new(tc.tag)}
		}
		input := &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: tc.id}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: req}}
		if err := n.Client(ctx, websocket.MessageBinary, aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: input}})); err != nil {
			t.Fatal(err)
		}
		result := &server.TServerMessage_TEvent{
			Header: &header.TEventHeader{RefMessageId: tc.id},
			Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
				EndOfUtt:    new(true),
				Recognition: []*recognition.TAsrRecognition{{Normalized: new("расскажи про Рим")}},
			}},
		}
		if err := n.Server(ctx, websocket.MessageBinary, aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: result}})); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-routes:
			if got != [2]string{tc.id, tc.route} {
				t.Fatalf("%s: route %v", tc.id, got)
			}
		case <-ctx.Done():
			t.Fatalf("%s: no route decision", tc.id)
		}
		if tc.agent == "" {
			select {
			case got := <-agents:
				t.Fatalf("%s: unexpected agent report %v", tc.id, got)
			default:
			}
			continue
		}
		select {
		case got := <-agents:
			if got != [2]string{tc.id, tc.agent} {
				t.Fatalf("%s: agent report %v", tc.id, got)
			}
		default:
			t.Fatalf("%s: the agent was not reported", tc.id)
		}
	}
}
