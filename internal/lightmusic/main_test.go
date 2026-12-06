package lightmusic

import (
	"encoding/binary"
	"math"
	"math/cmplx"
	"testing"
)

func TestWLEDWireFormat(t *testing.T) {
	var b [16]byte
	for i := range b {
		b[i] = byte(i + 1)
	}
	p := packet(123, 45, true, b, 67, 440)
	if len(p) != 44 || string(p[:6]) != "00002\x00" || p[16] != 1 || p[18] != 1 || p[33] != 16 {
		t.Fatalf("bad packet: %x", p)
	}
	for off, want := range map[int]float32{8: 123, 12: 45, 36: 67, 40: 440} {
		if got := math.Float32frombits(binary.LittleEndian.Uint32(p[off:])); got != want {
			t.Fatalf("offset %d: %v != %v", off, got, want)
		}
	}
}
func TestFFTTone(t *testing.T) {
	a := make([]complex128, 512)
	for i := range a {
		a[i] = complex(math.Sin(2*math.Pi*32*float64(i)/512), 0)
	}
	fft(a)
	if math.Abs(cmplx.Abs(a[32])-256) > 1e-6 || cmplx.Abs(a[31]) > 1e-6 {
		t.Fatal("incorrect spectrum")
	}
}
