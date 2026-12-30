// Package platform defines the private duplex channel of a Quasar Bridge
// platform plugin. It depends only on the standard library.
package platform

import (
	"bytes"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
)

const (
	Version              = 1
	MaxJSON              = 64 << 10
	MaxPCM               = 16 << 10
	AdapterStream uint64 = 1 << 63
	EnvFD                = "QUASAR_PLUGIN_PLATFORM_FD"
)

type Spec struct {
	Versions     []int    `json:"api_versions"`
	Mode         string   `json:"mode"`
	Models       []string `json:"device_models"`
	Capabilities []string `json:"capabilities"`
	MaxDevices   int      `json:"max_devices"`
}

type Format struct {
	Codec    string `json:"codec"`
	Rate     int    `json:"rate"`
	Channels int    `json:"channels"`
}

func Mono16K() Format { return Format{Codec: "pcm_s16le", Rate: 16000, Channels: 1} }

type Message struct {
	V      int     `json:"v"`
	Kind   string  `json:"kind"`
	ID     string  `json:"id,omitempty"`
	Method string  `json:"method,omitempty"`
	Params *Params `json:"params,omitzero"`
	Result *Result `json:"result,omitzero"`
	Error  *Error  `json:"error,omitzero"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

type Params struct {
	Media        *Media   `json:"media,omitzero"`
	Versions     []int    `json:"versions,omitempty"`
	Adapter      string   `json:"adapter,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Endpoint     string   `json:"endpoint,omitempty"`
	Model        string   `json:"model,omitempty"`
	MuteUnknown  bool     `json:"mute_unknown,omitzero"`
	Muted        *bool    `json:"muted,omitzero"`
	Language     string   `json:"language,omitempty"`
	DeviceID     string   `json:"device_id,omitempty"`
	TurnID       string   `json:"turn_id,omitempty"`
	OutputID     string   `json:"output_id,omitempty"`
	Source       string   `json:"source,omitempty"`
	WakeID       string   `json:"wake_id,omitempty"`
	Text         string   `json:"text,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	State        string   `json:"state,omitempty"`
	Status       string   `json:"status,omitempty"`
	Stage        string   `json:"stage,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	Format       Format   `json:"format,omitzero"`
	StreamID     uint64   `json:"stream_id,omitzero"`
	LastSeq      *uint32  `json:"last_seq,omitzero"`
	Bytes        int      `json:"bytes,omitzero"`
}

type Result struct {
	Version      int      `json:"version,omitzero"`
	Generation   string   `json:"generation,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	MaxJSON      int      `json:"max_json,omitzero"`
	MaxPCM       int      `json:"max_pcm,omitzero"`
	DeviceID     string   `json:"device_id,omitempty"`
	TurnID       string   `json:"turn_id,omitempty"`
	Credits      int      `json:"credits,omitzero"`
	Accepted     bool     `json:"accepted,omitzero"`
}

func Request(id, method string, p Params) Message {
	return Message{V: Version, Kind: "request", ID: id, Method: method, Params: &p}
}
func Event(method string, p Params) Message {
	return Message{V: Version, Kind: "event", Method: method, Params: &p}
}
func Response(id string, r Result) Message {
	return Message{V: Version, Kind: "response", ID: id, Result: &r}
}
func Failure(id, code string) Message {
	return Message{V: Version, Kind: "response", ID: id, Error: &Error{Code: code}}
}

// Open adopts the descriptor inherited at launch. Call once, then use one
// reader and one writer. No TCP listener or shared filesystem socket is needed.
func Open() (net.Conn, error) {
	n, err := strconv.Atoi(os.Getenv(EnvFD))
	if err != nil || n < 3 {
		return nil, errors.New("platform descriptor unavailable")
	}
	f := os.NewFile(uintptr(n), "platform")
	if f == nil {
		return nil, errors.New("invalid platform descriptor")
	}
	defer f.Close()
	return net.FileConn(f)
}

// Frame contains either a control message or a binary PCM fragment.
type Frame struct {
	Message
	StreamID uint64
	Seq      uint32
	PCM      []byte
}

var ErrFrame = errors.New("invalid platform frame")

func Read(r io.Reader) (Frame, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(h[:4])
	if n < 2 || n > MaxJSON+1 || h[4] != 1 && (h[4] != 2 || n < 15 || n > MaxPCM+13 || n%2 == 0) {
		return Frame{}, ErrFrame
	}
	b := make([]byte, n-1)
	if _, err := io.ReadFull(r, b); err != nil {
		return Frame{}, err
	}
	if h[4] == 2 {
		id := binary.BigEndian.Uint64(b)
		if id == 0 {
			return Frame{}, ErrFrame
		}
		return Frame{StreamID: id, Seq: binary.BigEndian.Uint32(b[8:]), PCM: b[12:]}, nil
	}
	dec := jsontext.NewDecoder(bytes.NewReader(b))
	for {
		tok, err := dec.ReadToken()
		if err == io.EOF {
			break
		}
		if err != nil || dec.StackDepth() > 12 || tok.Kind() == 'n' {
			return Frame{}, ErrFrame
		}
	}
	var m Message
	if json.Unmarshal(b, &m) != nil || m.V != Version || len(m.ID) > 96 || len(m.Method) > 64 {
		return Frame{}, ErrFrame
	}
	switch m.Kind {
	case "request", "event":
		if (m.Kind == "request") != (m.ID != "") || m.Method == "" || m.Params == nil || m.Result != nil || m.Error != nil {
			return Frame{}, ErrFrame
		}
	case "response":
		if m.ID == "" || m.Method != "" || m.Params != nil || (m.Error == nil) == (m.Result == nil) {
			return Frame{}, ErrFrame
		}
	default:
		return Frame{}, ErrFrame
	}
	return Frame{Message: m}, nil
}

func (m Message) Write(w io.Writer) error { return (Frame{Message: m}).Write(w) }

func (f Frame) Write(w io.Writer) error {
	var b []byte
	if f.PCM != nil {
		if f.StreamID == 0 || len(f.PCM) == 0 || len(f.PCM) > MaxPCM || len(f.PCM)%2 != 0 {
			return ErrFrame
		}
		b = make([]byte, 17+len(f.PCM))
		b[4] = 2
		binary.BigEndian.PutUint64(b[5:], f.StreamID)
		binary.BigEndian.PutUint32(b[13:], f.Seq)
		copy(b[17:], f.PCM)
	} else {
		data, err := json.Marshal(f.Message)
		if err != nil || len(data) > MaxJSON {
			return ErrFrame
		}
		b = append([]byte{0, 0, 0, 0, 1}, data...)
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)-4))
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}
