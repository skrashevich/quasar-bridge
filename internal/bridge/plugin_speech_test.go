package bridge

import (
	"context"
	"slices"
	"testing"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/sound"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
)

type fakeSpeech struct {
	events []string
	audio  []byte
	calls  int
}

func (f *fakeSpeech) SpeechRecognizer() Recognizer                          { return nil }
func (f *fakeSpeech) DialogueProviders() (llm.ChatProvider, MemoryProvider) { return nil, nil }
func (f *fakeSpeech) Notify(_ context.Context, event string)                { f.events = append(f.events, event) }
func (f *fakeSpeech) Synthesize(context.Context, string) ([]byte, error) {
	f.calls++
	return f.audio, nil
}

func TestPluginSpeechAndPlaybackOrder(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		invalid, private, interrupted bool
	}{
		{"local", false, false, false}, {"invalid", true, false, false}, {"private", false, true, false}, {"interrupted", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ext := &fakeSpeech{audio: speechFixture(123)}
			if tc.invalid {
				ext.audio[len(ext.audio)-1] ^= 1
			}
			var frames []wire.Frame
			var upstream []wire.Frame
			n := NewNative(t.Context(), func(ctx context.Context, k websocket.MessageType, data []byte) error {
				upstream = append(upstream, wire.Decode(data, wire.ClientToServer))
				return nil
			}, func(ctx context.Context, k websocket.MessageType, data []byte) error {
				frames = append(frames, wire.Decode(data, wire.ServerToClient))
				return nil
			}, &Engine{Extensions: ext})
			defer n.cancel()
			ctx, cancel := context.WithCancel(reply.WithPolicy(t.Context()))
			defer cancel()
			p := &nativeRequest{ctx: ctx, cancel: cancel, id: newID(), ttsID: newID(), local: true, request: &request.TAliceRequestProto{}}
			n.requests[p.id], n.tts[p.ttsID], n.listenTurn = p, p, p
			if err := n.queueSound(ctx, p, sound.Request{URL: "https://example.org/radio.mp3", Live: true, AfterSpeech: true}); err != nil {
				t.Fatal(err)
			}
			if err := n.reply(p, Resolution{Route: "llm", Answer: "Включаю радио", private: tc.private}); err != nil {
				t.Fatal(err)
			}
			if tc.private && ext.calls != 0 {
				t.Fatal("private text sent to TTS plugin")
			}
			if tc.invalid || tc.private {
				if len(upstream) != 1 || upstream[0].Kind() != "TtsGenerate" {
					t.Fatal("no cloud fallback")
				}
				if tc.interrupted {
					n.listenTurn = nil
				}
				feedSpeech(t, n, p.ttsID, 123, false)
			} else if len(upstream) != 0 {
				t.Fatal("audio generated twice")
			}
			closed, played := false, false
			for _, f := range frames {
				if f.Server.GetStreamControl().GetClose() != nil {
					closed = true
				}
				part := f.Server.GetEvent().GetDeferredAliceResponse()
				for _, d := range part.GetBaseResponse().GetDirectives() {
					if d.GetName() == "audio_play" {
						if !closed || played || !part.GetIsLast() {
							t.Fatal("playback out of order")
						}
						if d.GetPayload().GetFields()["stream"].GetStructValue().GetFields()["type"].GetStringValue() != "FmRadio" {
							t.Fatal("not live")
						}
						played = true
					}
				}
			}
			want := []string{"speech.started", "speech.finished"}
			if !tc.interrupted {
				want = append(want, "media.changed")
			}
			if !closed || played == tc.interrupted || !slices.Equal(ext.events, want) {
				t.Fatal(closed, played, ext.events)
			}
		})
	}
}
