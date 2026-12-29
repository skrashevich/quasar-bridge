package platform

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestInvalidFrame(t *testing.T) {
	for _, s := range []string{
		`{"v":1,"v":1,"kind":"event","method":"ping","params":{}}`,
		`{"v":1,"kind":"event","method":"ping","params":null}`,
		`{"v":1,"kind":"request","method":"ping","params":{}}`,
		`{"v":1,"kind":"response","id":"a:1","result":{},"error":{}}`,
		`{"v":2,"kind":"event","method":"ping","params":{}}`,
	} {
		b := binary.BigEndian.AppendUint32(nil, uint32(len(s)+1))
		if _, err := Read(bytes.NewReader(append(append(b, 1), s...))); !errors.Is(err, ErrFrame) {
			t.Errorf("accepted %s", s)
		}
	}
	for _, b := range [][]byte{{0, 0, 0, 2, 3}, {0, 0, 0, 14, 2}, {1, 1, 0, 0, 1}, {0, 0, 0, 13, 2}} {
		if _, err := Read(bytes.NewReader(b)); !errors.Is(err, ErrFrame) {
			t.Error(b)
		}
	}
}

func TestPCMFrame(t *testing.T) {
	var buf bytes.Buffer
	f := Frame{StreamID: AdapterStream + 7, Seq: 15, PCM: []byte{1, 2, 3, 4}}
	if err := f.Write(&buf); err != nil {
		t.Fatal(err)
	}
	got, err := Read(&buf)
	if err != nil || got.StreamID != f.StreamID || got.Seq != f.Seq || !bytes.Equal(got.PCM, f.PCM) {
		t.Fatal(got, err)
	}
}
