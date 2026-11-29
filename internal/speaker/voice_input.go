package speaker

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"strconv"
	"uuid"

	"github.com/skrashevich/quasar-bridge/internal/localfile"
	eventsource "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/data/event_source"
	ipc "github.com/skrashevich/quasar-go-genproto/proto/yandex_io/protos"
	"github.com/skrashevich/quasarc/protocol"
	"google.golang.org/protobuf/proto"
)

// StartVoiceInput keeps the aliced connection open until Bridge has forwarded
// the tagged request and audio or the caller's context ends.
func StartVoiceInput(ctx context.Context, configPath, source string, forwarded <-chan struct{}) error {
	raw, _, err := localfile.Read(configPath, localfile.Follow, 1<<20)
	var cfg struct {
		Aliced struct {
			Port int `json:"port"`
		} `json:"aliced"`
	}
	if err != nil || json.Unmarshal(raw, &cfg) != nil || cfg.Aliced.Port < 1 || cfg.Aliced.Port > 65535 {
		return errors.New("native aliced port is unavailable")
	}
	payload, err := voiceInputCall(source)
	if err != nil {
		return err
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Aliced.Port)))
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	bus := protocol.NewBus(conn, protocol.Auto, protocol.Envelope)
	if err := bus.WriteFrame(protocol.Frame{ID: uint64(ipc.QuasarMessage_TYPE_REMOTING), WT: 2, Payload: payload}); err != nil {
		return err
	}
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()
	select {
	case <-forwarded:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		select {
		case <-forwarded:
			return nil
		default:
			return errors.New("aliced disconnected before forwarding VoiceInput")
		}
	}
}

func voiceInputCall(source string) ([]byte, error) {
	// Native request IDs are TGUIDs in four groups of eight hex digits.
	id := uuid.NewV4()
	h := hex.EncodeToString(id[:])
	requestID := h[:8] + "-" + h[8:16] + "-" + h[16:24] + "-" + h[24:]
	method := &ipc.Remoting_AliceCapabilityMethod{
		Method:    ipc.Remoting_AliceCapabilityMethod_START_REQUEST.Enum(),
		RequestId: &requestID,
		SourceId:  &source,
		Events:    new(true),
		VinsRequest: &ipc.VinsRequest{
			Id:           &requestID,
			RequestType:  ipc.VinsRequest_VOICE_INPUT.Enum(),
			VoiceSession: new(true),
			IsSilent:     new(false),
			SaveContext:  new(true),
			EventSource:  &eventsource.TEventSource{Id: &source, Source: eventsource.TEventSource_Hardware, Event: eventsource.TEventSource_Click, Type: eventsource.TEventSource_Voice},
		},
	}
	return proto.Marshal(&ipc.Remoting{RemoteObjectId: new("AliceCapability"), Method: &ipc.Remoting_AliceCapabilityMethod_{AliceCapabilityMethod: method}})
}
