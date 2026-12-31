// Package audio decodes mono Ogg/Opus for the Bridge and platform adapters.
package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"

	opus "github.com/skrashevich/go-opus"
)

// One decoder per utterance. WebSocket frames may split a page or packet.
type Decoder struct {
	d               opus.Decoder
	pending, packet []byte
	headers         int
	truncated       bool
	scratch         [1920]float32
	PageDone        func(int, int) // Optional byte/sample offsets for one-shot timing.
}

func (o *Decoder) Feed(chunk []byte, final bool, limit int) (pcm []float32, err error) {
	b := append(o.pending, chunk...)
	for len(b) >= 27 {
		if string(b[:4]) != "OggS" || b[4] != 0 {
			return nil, errors.New("invalid ogg")
		}
		count := int(b[26])
		if len(b) < 27+count {
			break
		}
		size := 27 + count
		for _, v := range b[27 : 27+count] {
			size += int(v)
		}
		if len(b) < size {
			break
		}
		page := b[:size]
		b = b[size:]
		if Checksum(page) != binary.LittleEndian.Uint32(page[22:26]) {
			return nil, errors.New("ogg checksum")
		}
		pos := 27 + count
		for _, v := range page[27 : 27+count] {
			o.packet = append(o.packet, page[pos:pos+int(v)]...)
			pos += int(v)
			if len(o.packet) > 65536 {
				return nil, errors.New("packet limit")
			}
			if v == 255 {
				continue
			}
			if bytes.HasPrefix(o.packet, []byte("OpusHead")) {
				if len(o.packet) < 19 || o.packet[9] != 1 || o.packet[18] != 0 {
					return nil, errors.New("unsupported audio")
				}
				// Station pre-roll may begin a new logical Opus stream. Its
				// headers are metadata, not compressed sound packets.
				o.d, err = opus.NewDecoderWithOutput(16000, 1)
				if err != nil {
					return nil, err
				}
				o.headers = 0
			} else if bytes.HasPrefix(o.packet, []byte("OpusTags")) {
				if o.headers == 0 {
					return nil, errors.New("tags before head")
				}
				if o.headers > 1 {
					o.packet = nil
					continue
				}
			} else {
				if o.headers < 2 {
					return nil, errors.New("missing audio headers")
				}
				count, err := o.d.DecodeToFloat32(o.packet, o.scratch[:])
				if err != nil {
					return nil, err
				}
				if count < 0 || count > len(o.scratch) {
					return nil, errors.New("sample limit")
				}
				if len(pcm)+count > limit {
					o.truncated = true
					return pcm, nil
				}
				pcm = append(pcm, o.scratch[:count]...)
			}
			o.headers++
			o.packet = nil
		}
		if o.PageDone != nil {
			o.PageDone(len(chunk)-len(b), len(pcm))
		}
	}
	o.pending = b
	if !final {
		return pcm, nil
	}
	if len(b) != 0 || len(o.packet) != 0 {
		return nil, errors.New("truncated ogg stream")
	}
	if o.headers < 3 {
		return nil, errors.New("no audio")
	}
	return pcm, nil
}

func (o *Decoder) Packets() int { return o.headers }

// Decode converts a complete provider Ogg/Opus response to the negotiated
// mono rate. Reject overlong answers instead of silently dropping their tail.
func Decode(ogg []byte) ([]byte, error) {
	const limit = 16000 * 60
	if len(ogg) == 0 || len(ogg) > 2<<20 {
		return nil, errors.New("invalid speech size")
	}
	var d Decoder
	samples, err := d.Feed(ogg, true, limit+1)
	if err != nil || d.truncated || len(samples) == 0 || len(samples) > limit {
		return nil, errors.New("invalid platform speech")
	}
	pcm := make([]byte, 2*len(samples))
	for i, s := range samples {
		v := int16(min(32767, max(-32768, math.Round(float64(s)*32768))))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	return pcm, nil
}

var oggCRCTable4 = func() [4][256]uint32 {
	var t [4][256]uint32
	for i := range 256 {
		r := uint32(i) << 24
		for range 8 {
			if r&0x80000000 != 0 {
				r = (r << 1) ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		t[0][i] = r
	}
	for i := range 256 {
		c := t[0][i]
		for k := 1; k < 4; k++ {
			c = (c << 8) ^ t[0][byte(c>>24)]
			t[k][i] = c
		}
	}
	return t
}()

func oggCRCUpdate(crc uint32, b []byte) uint32 {
	i := 0
	for ; i+4 <= len(b); i += 4 {
		c := crc ^ (uint32(b[i])<<24 | uint32(b[i+1])<<16 | uint32(b[i+2])<<8 | uint32(b[i+3]))
		crc = oggCRCTable4[3][byte(c>>24)] ^
			oggCRCTable4[2][byte(c>>16)] ^
			oggCRCTable4[1][byte(c>>8)] ^
			oggCRCTable4[0][byte(c)]
	}
	for ; i < len(b); i++ {
		crc = (crc << 8) ^ oggCRCTable4[0][byte(crc>>24)^b[i]]
	}
	return crc
}

func Checksum(b []byte) uint32 {
	if len(b) < 26 {
		return oggCRCUpdate(0, b)
	}
	crc := oggCRCUpdate(0, b[:22])
	// Bytes 22..25 are treated as zero during Ogg CRC calculation.
	crc = oggCRCTable4[3][byte(crc>>24)] ^
		oggCRCTable4[2][byte(crc>>16)] ^
		oggCRCTable4[1][byte(crc>>8)] ^
		oggCRCTable4[0][byte(crc)]
	return oggCRCUpdate(crc, b[26:])
}
