package lightmusic

import (
	"encoding/binary"
	"testing"
)

func stateField(id int, n uint64) []byte {
	b := binary.AppendUvarint(nil, uint64(id<<3))
	return binary.AppendUvarint(b, n)
}
func TestMusicGate(t *testing.T) {
	g := &musicGate{}
	play := append(stateField(1, 1), stateField(21, 1)...)
	g.apply(84, play)
	if !g.allowed.Load() {
		t.Fatal("music blocked")
	}
	g.apply(3, stateField(1, 2))
	if g.allowed.Load() {
		t.Fatal("Alice speech enabled")
	}
	g.apply(3, stateField(1, 0))
	if !g.allowed.Load() {
		t.Fatal("music not resumed")
	}
	g.apply(84, append(stateField(2, 1), stateField(21, 1)...))
	if g.allowed.Load() {
		t.Fatal("pause enabled")
	}
	g.apply(84, append(stateField(1, 1), stateField(21, 4)...))
	if g.allowed.Load() {
		t.Fatal("video enabled")
	}
}
