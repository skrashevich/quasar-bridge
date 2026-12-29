package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"os"
	"slices"
	"time"

	opus "github.com/skrashevich/go-opus"
)

// Experimental acoustic heuristic calibrated on this speaker. No audio is
// written to disk or sent to an additional service. Unknown input stays normal.
func (n *Native) collectWhisperAudio(data []byte) {
	if os.Getenv("QUASAR_AUTO_WHISPER") != "1" || len(data) < 4 {
		return
	}
	received := time.Now()
	stream := int64(binary.BigEndian.Uint32(data[:4]))
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, p := range n.requests {
		if p.canceled || p.ctx.Err() != nil {
			p.audioInput = nil
			p.inputTiming = speechTiming{}
			p.audioInputDone = true
			continue
		}
		if p.header == nil || p.header.GetStreamId() != stream || p.audioInputDone {
			continue
		}
		if len(p.audioInput)+len(data)-4 > 192*1024 {
			p.audioInput = nil
			p.inputTiming = speechTiming{}
			p.audioInputDone = true
			return
		}
		p.audioInput = append(p.audioInput, data[4:]...)
		if len(data) > 4 && len(p.inputTiming.chunks) < 1024 {
			p.inputTiming.chunks = append(p.inputTiming.chunks, speechChunk{end: len(p.audioInput), at: received})
		}
		return
	}
}

// Start before handing the request to any resolver. The audio buffer has
// been detached under n.mu. No other goroutine appends to it after this point.
func (n *Native) startWhisper(p *nativeRequest, audio []byte, timing speechTiming) {
	p.whisperDone = make(chan struct{})
	n.wg.Go(func() {
		defer close(p.whisperDone)
		if p.ctx.Err() != nil {
			return
		}
		start := time.Now()
		var decoder inputOpus
		decoder.pageDone = timing.pageDone
		pcm, err := decoder.feed(audio, true, 16000*10)
		if err != nil {
			slog.Info("acoustic_whisper_unavailable", "request", requestTag(p.id), "audio_bytes", len(audio), "reason", err.Error())
			return
		}
		if p.ctx.Err() != nil {
			return
		}
		timing.report(requestTag(p.id), pcm, len(audio))
		m := acousticWhisper(pcm)
		p.inputWhisper = m.Whisper
		slog.Info("acoustic_whisper", "request", requestTag(p.id), "whisper", m.Whisper, "active_frames", m.Active, "zcr", m.ZCR, "periodicity", m.Periodicity, "voiced_fraction", m.Voiced, "elapsed_ms", time.Since(start).Milliseconds())
	})
}

func decodeWhisperOpus(b []byte) (pcm []float32, err error) {
	// Bound both compressed input and decoded duration, reject malformed streams.
	if len(b) > 192*1024 {
		return nil, errors.New("audio limit")
	}
	var decoder inputOpus
	return decoder.feed(b, true, 16000*10)
}

// One decoder per utterance. WebSocket frames may split a page or packet.
type inputOpus struct {
	d               opus.Decoder
	pending, packet []byte
	headers         int
	scratch         [1920]float32
	pageDone        func(int, int) // Optional byte/sample offsets for one-shot timing.
}

func (o *inputOpus) feed(chunk []byte, final bool, limit int) (pcm []float32, err error) {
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
		if oggChecksum(page) != binary.LittleEndian.Uint32(page[22:26]) {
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
					return pcm, nil
				}
				pcm = append(pcm, o.scratch[:count]...)
			}
			o.headers++
			o.packet = nil
		}
		if o.pageDone != nil {
			o.pageDone(len(chunk)-len(b), len(pcm))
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

type whisperMetrics struct {
	Active                   int
	ZCR, Periodicity, Voiced float64
	Whisper                  bool
}

func acousticWhisper(pcm []float32) whisperMetrics {
	var m whisperMetrics
	if len(pcm) < 16000/2 {
		return m
	}
	var energies []float64
	peak := 0.0
	for i := 0; i+400 <= len(pcm); i += 160 {
		e := 0.0
		for _, v := range pcm[i : i+400] {
			e += float64(v) * float64(v)
		}
		e = math.Sqrt(e / 400)
		energies = append(energies, e)
		if e > peak {
			peak = e
		}
	}
	if peak < 1e-5 {
		return m
	}
	var zcrs, corrs []float64
	voiced := 0
	for fi, rms := range energies {
		if rms < peak*.12 {
			continue
		}
		f := pcm[fi*160 : fi*160+400]
		mean := 0.0
		z := 0
		for i, v := range f {
			mean += float64(v)
			if i > 0 && (v >= 0) != (f[i-1] >= 0) {
				z++
			}
		}
		mean /= 400
		var a [400]float64
		den := 0.0
		for i, v := range f {
			a[i] = float64(v) - mean
			den += a[i] * a[i]
		}
		best := 0.0
		for lag := 40; lag <= 200; lag++ {
			c := 0.0
			for i := lag; i < 400; i++ {
				c += a[i] * a[i-lag]
			}
			if den > 0 && c/den > best {
				best = c / den
			}
		}
		zcrs = append(zcrs, float64(z)/400)
		corrs = append(corrs, best)
		if best > .45 {
			voiced++
		}
	}
	m.Active = len(zcrs)
	if m.Active < 35 {
		return m
	}
	slices.Sort(zcrs)
	slices.Sort(corrs)
	m.ZCR = zcrs[len(zcrs)/2]
	m.Periodicity = corrs[len(corrs)/2]
	m.Voiced = float64(voiced) / float64(m.Active)
	m.Whisper = m.ZCR > .22 && m.Periodicity < .30 && m.Voiced < .18
	return m
}
