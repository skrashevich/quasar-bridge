package wire

import (
	speechkit "github.com/skrashevich/quasar-go-genproto/proto/alice/cuttlefish/library/speechkit_proto"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type Direction int

const (
	ClientToServer Direction = iota
	ServerToClient
)

var (
	clientEventOneof = (&client.TClientMessage_TEvent{}).ProtoReflect().Descriptor().Oneofs().ByName(protoreflect.Name("Event"))
	serverEventOneof = (&server.TServerMessage_TEvent{}).ProtoReflect().Descriptor().Oneofs().ByName(protoreflect.Name("Event"))
)

type Frame struct {
	Raw    []byte
	Prefix []byte
	Client *client.TClientMessage
	Server *server.TServerMessage
	Legacy *speechkit.TSpeechkitMessage
	kind   string
}

func Decode(data []byte, d Direction) Frame {
	if len(data) > 4 && data[0] == 'A' && data[1] == 'A' && data[2] == 'P' && data[3] == 'I' {
		f := decodeBare(data[4:], d)
		if f.Kind() != "opaque" {
			f.Raw = data
			f.Prefix = data[:4]
			return f
		}
	}
	return decodeBare(data, d)
}

func decodeBare(data []byte, d Direction) Frame {
	f := Frame{Raw: data}
	if d == ClientToServer {
		var m client.TClientMessage
		if proto.Unmarshal(data, &m) == nil {
			if e := m.GetEvent(); e != nil && e.GetHeader() != nil {
				if name := clientEventName(e); name != "" {
					f.Client = &m
					f.kind = name
					return f
				}
			}
			if sc := m.GetStreamControl(); sc != nil && sc.GetMessageId() != "" {
				f.Client = &m
				f.kind = "StreamControl"
				return f
			}
		}
	} else {
		var m server.TServerMessage
		if proto.Unmarshal(data, &m) == nil {
			if e := m.GetEvent(); e != nil && e.GetHeader() != nil {
				if name := serverEventName(e); name != "" {
					f.Server = &m
					f.kind = name
					return f
				}
			}
			if sc := m.GetStreamControl(); sc != nil && (sc.GetMessageId() != "" || sc.GetClose() != nil && sc.GetStreamId() != 0) {
				f.Server = &m
				f.kind = "StreamControl"
				return f
			}
		}
	}
	var legacy speechkit.TSpeechkitMessage
	if proto.Unmarshal(data, &legacy) == nil && legacy.GetHeader().GetName() != "" && legacy.GetPayload().GetTypeUrl() != "" {
		f.Legacy = &legacy
		f.kind = legacy.GetHeader().GetName()
	}
	return f
}
func clientEventName(m *client.TClientMessage_TEvent) string {
	if clientEventOneof == nil {
		return eventName(m)
	}
	if field := m.ProtoReflect().WhichOneof(clientEventOneof); field != nil {
		return string(field.Name())
	}
	return ""
}
func serverEventName(m *server.TServerMessage_TEvent) string {
	if serverEventOneof == nil {
		return eventName(m)
	}
	if field := m.ProtoReflect().WhichOneof(serverEventOneof); field != nil {
		return string(field.Name())
	}
	return ""
}
func eventName(m proto.Message) string {
	r := m.ProtoReflect()
	one := r.Descriptor().Oneofs().ByName(protoreflect.Name("Event"))
	if one == nil {
		return ""
	}
	if field := r.WhichOneof(one); field != nil {
		return string(field.Name())
	}
	return ""
}
func (f Frame) Kind() string {
	if f.kind != "" {
		return f.kind
	}
	if f.Client != nil {
		if e := f.Client.GetEvent(); e != nil {
			return clientEventName(e)
		}
		return "StreamControl"
	}
	if f.Server != nil {
		if e := f.Server.GetEvent(); e != nil {
			return serverEventName(e)
		}
		return "StreamControl"
	}
	if f.Legacy != nil {
		return f.Legacy.GetHeader().GetName()
	}
	return "opaque"
}
func (f Frame) Marshal() ([]byte, error) {
	var msg proto.Message
	switch {
	case f.Client != nil:
		msg = f.Client
	case f.Server != nil:
		msg = f.Server
	case f.Legacy != nil:
		msg = f.Legacy
	default:
		if len(f.Prefix) > 0 {
			out := make([]byte, len(f.Prefix)+len(f.Raw))
			copy(out, f.Prefix)
			copy(out[len(f.Prefix):], f.Raw)
			return out, nil
		}
		return f.Raw, nil
	}
	size := proto.Size(msg)
	out := make([]byte, len(f.Prefix), len(f.Prefix)+size)
	copy(out, f.Prefix)
	out, err := proto.MarshalOptions{UseCachedSize: true}.MarshalAppend(out, msg)
	if err != nil {
		return nil, err
	}
	return out, nil
}
