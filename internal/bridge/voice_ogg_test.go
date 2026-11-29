package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	eventsource "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/data/event_source"
)

func TestVoiceOGGReplacesOnlyTheTaggedStreamOnce(t *testing.T) {
	audio, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	var queue VoiceOGGQueue
	source, forwarded, err := queue.Enqueue(audio)
	if err != nil {
		t.Fatal(err)
	}
	var upstream [][]byte
	send := func(_ context.Context, _ websocket.MessageType, data []byte) error {
		upstream = append(upstream, bytes.Clone(data))
		return nil
	}
	n := NewNative(t.Context(), send, nil, nil)
	n.VoiceOGG = &queue
	t.Cleanup(n.Close)
	input := func(n *Native, id, source string, streamID uint32) {
		t.Helper()
		event := &client.TClientMessage_TEvent{
			Header: &header.TEventHeader{MessageId: id, StreamId: new(int64(streamID))},
			Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
				Format: new("audio/opus"), EventSource: &eventsource.TEventSource{Id: &source},
			}},
		}
		if err := n.Client(t.Context(), websocket.MessageBinary, aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: event}})); err != nil {
			t.Fatal(err)
		}
	}
	input(n, "ordinary", "button", 13)
	if len(upstream) != 1 {
		t.Fatalf("ordinary input produced %d frames", len(upstream))
	}
	select {
	case <-forwarded:
		t.Fatal("ordinary request acknowledged the queued clip")
	default:
	}
	upstream = nil
	input(n, "replace", source, 42)
	if len(upstream) < 3 {
		t.Fatalf("want VoiceInput, audio and close, got %d frames", len(upstream))
	}
	start := wire.Decode(upstream[0], wire.ClientToServer).Client.GetEvent()
	if start.GetHeader().GetMessageId() != "replace" || !start.GetVoiceInput().GetRequest().GetUniproxyOptions().GetWaitClientApproval() {
		t.Fatal("VoiceInput did not retain its identity or approval gating")
	}
	var sent []byte
	for _, frame := range upstream[1 : len(upstream)-1] {
		if len(frame) <= 4 || binary.BigEndian.Uint32(frame) != 42 {
			t.Fatal("replacement used a different stream")
		}
		sent = append(sent, frame[4:]...)
	}
	if !bytes.Equal(sent, audio) {
		t.Fatal("replacement changed the Ogg payload")
	}
	closeFrame := upstream[len(upstream)-1]
	end := wire.Decode(closeFrame, wire.ClientToServer).Client.GetStreamControl()
	if end.GetStreamId() != 42 || end.GetMessageId() != "replace" || end.GetClose() == nil || end.GetClose().GetReason() != stream.TStreamControl_TActionClose_OK {
		t.Fatalf("unexpected close message: %v", end)
	}
	select {
	case <-forwarded:
	default:
		t.Fatal("forwarding did not acknowledge the queued clip")
	}
	upstream = nil
	stock := append(binary.BigEndian.AppendUint32(nil, 42), "stock audio"...)
	other := append(binary.BigEndian.AppendUint32(nil, 13), "other audio"...)
	nextSource, _, err := queue.Enqueue(audio)
	if err != nil {
		t.Fatal(err)
	}
	input(n, "second-clip", nextSource, 43)
	if len(upstream) < 3 {
		t.Fatal("new upload was not forwarded")
	}
	secondStock := append(binary.BigEndian.AppendUint32(nil, 43), "second stock audio"...)
	upstream = nil
	for _, frame := range [][]byte{stock, closeFrame, secondStock, other} {
		if err := n.Client(t.Context(), websocket.MessageBinary, frame); err != nil {
			t.Fatal(err)
		}
	}
	if len(upstream) != 1 || !bytes.Equal(upstream[0], other) {
		t.Fatal("stock frames leaked or an unrelated stream was suppressed")
	}
	upstream = nil
	input(n, "reuse", source, 42)
	if err := n.Client(t.Context(), websocket.MessageBinary, stock); err != nil {
		t.Fatal(err)
	}
	if len(upstream) != 2 || !bytes.Equal(upstream[1], stock) {
		t.Fatal("stream reuse did not restore stock audio")
	}
	upstream = nil
	otherSession := NewNative(t.Context(), send, nil, nil)
	otherSession.VoiceOGG = &queue
	t.Cleanup(otherSession.Close)
	input(otherSession, "second-connection", nextSource, 42)
	if len(upstream) != 1 {
		t.Fatal("a second connection reused the same clip")
	}
}

func TestVoiceOGGQueueExpiresAndRejectsOverwrite(t *testing.T) {
	audio, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	var queue VoiceOGGQueue
	source, forwarded, err := queue.Enqueue(audio)
	if err != nil || source == "" || forwarded == nil {
		t.Fatalf("enqueue = %q, %v, %v", source, forwarded, err)
	}
	if _, _, err := queue.Enqueue(audio); !errors.Is(err, ErrVoiceOGGPending) {
		t.Fatalf("second enqueue = %v, want occupied queue", err)
	}
	queue.mu.Lock()
	queue.pending.expires = time.Now().Add(-time.Second)
	queue.mu.Unlock()
	if got := queue.take(source); got != nil {
		t.Fatal("expired clip was used")
	}
	nextSource, _, err := queue.Enqueue(audio)
	if err != nil || nextSource == source {
		t.Fatalf("enqueue after expiry = %q, %v", nextSource, err)
	}
	if queue.take(source) != nil {
		t.Fatal("old source claimed a later clip")
	}
	clip := queue.take(nextSource)
	if clip == nil || !bytes.Equal(clip.audio, audio) || queue.take(nextSource) != nil {
		t.Fatal("only the new source should claim the clip once")
	}
}
