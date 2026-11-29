package speaker

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	ipc "github.com/skrashevich/quasar-go-genproto/proto/yandex_io/protos"
	"github.com/skrashevich/quasarc/protocol"
	"google.golang.org/protobuf/proto"
)

func TestStartVoiceInputWaitsForForwarding(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "quasar.cfg")
	data := fmt.Appendf(nil, `{"aliced":{"port":%d}}`, listener.Addr().(*net.TCPAddr).Port)
	if err := os.WriteFile(config, data, 0600); err != nil {
		t.Fatal(err)
	}
	const source = "voice-ogg-test"
	forwarded := make(chan struct{})
	result := make(chan error, 1)
	go func() { result <- StartVoiceInput(ctx, config, source, forwarded) }()
	conn, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	bus := protocol.NewBus(conn, protocol.Envelope, protocol.Envelope)
	frame, err := bus.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	var call ipc.Remoting
	if frame.ID != uint64(ipc.QuasarMessage_TYPE_REMOTING) || proto.Unmarshal(frame.Payload, &call) != nil {
		t.Fatal("expected native Remoting frame")
	}
	method := call.GetAliceCapabilityMethod()
	request := method.GetVinsRequest()
	if call.GetRemoteObjectId() != "AliceCapability" || method.GetMethod() != ipc.Remoting_AliceCapabilityMethod_START_REQUEST ||
		method.GetSourceId() != source || request.GetEventSource().GetId() != source ||
		request.GetRequestType() != ipc.VinsRequest_VOICE_INPUT || !request.GetSaveContext() || method.GetRequestId() == "" || method.GetRequestId() != request.GetId() {
		t.Fatalf("unexpected VoiceInput RPC: %v", &call)
	}
	select {
	case err := <-result:
		t.Fatalf("returned before the clip was forwarded: %v", err)
	default:
	}
	close(forwarded)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
