package bridge

import (
	"bytes"
	"encoding/binary"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestStopSpotterUsesOnlySupportedOmniPCM(t *testing.T) {
	pcm := []byte{1, 0, 2, 0}
	channel := func(name string, rate uint64) []byte {
		value := ipcBytes(nil, 2, []byte(name))
		value = ipcBytes(value, 3, pcm)
		value = protowire.AppendVarint(protowire.AppendTag(value, 7, protowire.VarintType), rate)
		return protowire.AppendVarint(protowire.AppendTag(value, 8, protowire.VarintType), 1)
	}
	for _, tc := range []struct {
		name string
		rate uint64
		ok   bool
	}{{"vqe_0", 16000, true}, {"vqe_gain", 16000, false}, {"vqe_0", 48000, false}} {
		var wire bytes.Buffer
		if err := writeQuasarIPC(&wire, ipcAudioData, ipcBytes(nil, 1, channel(tc.name, tc.rate))); err != nil {
			t.Fatal(err)
		}
		packet := wire.Bytes()
		if int(binary.LittleEndian.Uint32(packet)) != len(packet)-4 {
			t.Fatal("wrong IPC length")
		}
		got := quasarOmniPCM(packet[4:])
		if tc.ok && !bytes.Equal(got, pcm) || !tc.ok && got != nil {
			t.Fatalf("channel %s at %d: unexpected PCM %v", tc.name, tc.rate, got)
		}
	}
}
