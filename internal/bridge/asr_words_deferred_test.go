package bridge

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/llm"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	exception "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/event_exception"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	endpoint "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/endpoint"
)

func TestASRWordsDeferredFollowup(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, stage := range []string{"delivered", "cancel", "progress_error", "final_error", "listening_disabled"} {
			t.Run(fmt.Sprintf("words=%v/%s", enabled, stage), func(t *testing.T) {
				release := make(chan struct{})
				classified, completed := make(chan string, 1), make(chan string, 1)
				contexts := make(chan context.Context, 1)
				engine := &Engine{LLM: completionFunc(func(ctx context.Context, m []llm.Message, structured bool) (string, error) {
					question := m[len(m)-1].Content
					if structured {
						classified <- question
						return `{"route":"llm"}`, nil
					}
					completed <- question
					contexts <- ctx
					select {
					case <-ctx.Done():
						return "", ctx.Err()
					case <-release:
						return "Готовый ответ", nil
					}
				})}
				policy := DefaultRoutingConfig()
				policy.Rules, policy.DefaultRoute, policy.Classifier.Enabled = nil, "yandex", new(true)
				if err := engine.SetRouting(policy); err != nil {
					t.Fatal(err)
				}
				n, up, down := soundSession(t, engine)
				n.LLMUseASRWords = enabled
				n.ShouldListen = stage != "listening_disabled"
				n.ProgressAfter, n.ProgressInterval = time.Millisecond, time.Hour
				const requestID = "asr-deferred"
				asrWordsSend(t, n, true, cloudGateInput(requestID, ""))
				asrWordsSend(t, n, false, asrWordsResult(requestID, "число 10", true, "число", "десять"))
				if got := asrWordsReceive(t, classified); got != "число 10" {
					t.Fatalf("classifier received %q", got)
				}
				want := "число 10"
				if enabled {
					want = "число десять"
				}
				if got := asrWordsReceive(t, completed); got != want {
					t.Fatalf("LLM received %q, want %q", got, want)
				}
				requestCtx := asrWordsReceive(t, contexts)
				for {
					ev := nextSoundFrame(t, down).Server.GetEvent()
					if r := ev.GetAliceResponse(); r != nil {
						if !r.GetResponse().GetIsStreaming() || r.GetVoiceResponse().GetShouldListen() != n.ShouldListen {
							t.Fatal("initial deferred listening policy changed")
						}
						break
					}
				}
				nextTTS := func() string {
					for {
						ev := nextSoundFrame(t, up).Client.GetEvent()
						if ev.GetTtsGenerate() != nil {
							return ev.GetHeader().GetMessageId()
						}
					}
				}
				ttsID := nextTTS()
				asrWordsSend(t, n, false, asrWordsResult(requestID, "поздний результат", true, "поздние", "слова"))
				errorFrame := func(id string) []byte {
					return aa(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
						Header: &header.TEventHeader{RefMessageId: id},
						Event: &server.TServerMessage_TEvent_EventException{EventException: &exception.TEventException{
							Error: &exception.TEventException_TError{ErrorMessage: "synthesis failed"},
						}},
					}}})
				}
				final := stage == "delivered" || stage == "final_error" || stage == "listening_disabled"
				if final {
					feedSpeech(t, n, ttsID, 72, false)
					close(release)
					ttsID = nextTTS()
					for {
						part := nextSoundFrame(t, down).Server.GetEvent().GetDeferredAliceResponse()
						if part.GetIsLast() {
							if part.GetRequestId() != "application-"+requestID || part.GetBaseResponse().GetShouldListen() != n.ShouldListen || part.GetBaseResponse().GetText() != "Готовый ответ" {
								t.Fatal("final deferred answer or listening correlation changed")
							}
							break
						}
					}
				}
				switch stage {
				case "delivered", "listening_disabled":
					feedSpeech(t, n, ttsID, 88, false)
				case "cancel":
					asrWordsSend(t, n, true, cloudGateCancel(requestID))
				default:
					asrWordsSend(t, n, false, errorFrame(ttsID))
				}
				if stage == "cancel" || stage == "progress_error" || stage == "final_error" {
					select {
					case <-requestCtx.Done():
					case <-time.After(time.Second):
						t.Fatal("LLM context not canceled")
					}
					const lateStreamID = 91
					nonClose := aa(&server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
						MessageId: ttsID, StreamId: lateStreamID, Action: &stream.TStreamControl_LazyTTS{LazyTTS: &stream.TStreamControl_TActionLazyTTS{}},
					}}})
					sendCloudGate(t, n, cloudGateSpeak(ttsID, lateStreamID), nonClose,
						append(binary.BigEndian.AppendUint32(nil, lateStreamID), speechFixture(lateStreamID)...), cloudGateClose(ttsID, lateStreamID))
				}
				// Join request goroutines before checking that late ASR did not restart work.
				n.Close()
				if len(classified) != 0 || len(completed) != 0 {
					t.Fatal("late ASR restarted classification or completion")
				}
				revocations, failures := 0, 0
				aborted := false
				for len(down) > 0 {
					f := <-down
					ev := f.Server.GetEvent()
					for _, d := range ev.GetPush().GetDirectives() {
						if d.GetDirectiveType() == endpoint.TCapability_InvalidateAutoListenDirectiveType {
							if ev.GetHeader().GetRefMessageId() != requestID {
								t.Fatal("unscoped listening revocation")
							}
							revocations++
							aborted = true
						}
					}
					if ev.GetEventException() != nil {
						if ev.GetHeader().GetRefMessageId() != requestID {
							t.Fatal("TTS error lost input correlation")
						}
						failures++
					}
					if aborted {
						if f.Kind() == "TtsSpeak" || f.Kind() == "opaque" || ev.GetDeferredAliceResponse().GetIsLast() {
							t.Fatal("canceled synthesis reached the speaker")
						}
					}
				}
				wantRevocations, wantFailures := 0, 0
				if stage == "cancel" || stage == "progress_error" || stage == "final_error" {
					wantRevocations = 1
				}
				if stage == "progress_error" || stage == "final_error" {
					wantFailures = 1
				}
				if revocations != wantRevocations || failures != wantFailures {
					t.Fatalf("revocations=%d, failures=%d; want %d, %d", revocations, failures, wantRevocations, wantFailures)
				}
			})
		}
	}
}
