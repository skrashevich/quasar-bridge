package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"os"
	"slices"

	opus "github.com/skrashevich/go-opus"
)

const earlyWhisperThresholdBytes = 4096

// Experimental acoustic heuristic calibrated on this speaker. No audio is
// written to disk or sent to an additional service. Unknown input stays normal.
func (n *Native) collectWhisperAudio(data []byte) {
	if os.Getenv("QUASAR_AUTO_WHISPER") != "1" || len(data) < 4 {
		return
	}
	stream := int64(binary.BigEndian.Uint32(data[:4]))
	n.mu.Lock()
	var launchReq *nativeRequest
	var rawSnap []byte
	var done chan struct{}
	for _, p := range n.requests {
		if p.canceled || p.ctx.Err() != nil {
			p.audioInput = nil
			p.audioInputDone = true
			continue
		}
		if p.header == nil || p.header.GetStreamId() != stream || p.audioInputDone {
			continue
		}
		if len(p.audioInput)+len(data)-4 > 192*1024 {
			p.audioInput = nil
			p.audioInputDone = true
			n.mu.Unlock()
			return
		}
		p.audioInput = append(p.audioInput, data[4:]...)
		if len(p.audioInput) >= earlyWhisperThresholdBytes && p.whisperDone == nil && !p.started {
			done = make(chan struct{})
			p.whisperDone = done
			rawSnap = append([]byte(nil), p.audioInput...)
			launchReq = p
		}
		n.mu.Unlock()
		if launchReq != nil {
			n.wg.Go(func() {
				defer close(done)
				pcm, decErr := decodeWhisperOpus(rawSnap)
				if decErr == nil {
					m := acousticWhisper(pcm)
					n.mu.Lock()
					launchReq.inputWhisper = m.Whisper
					if m.Active >= 35 {
						launchReq.whisperEarlyDone = true
					}
					n.mu.Unlock()
					slog.Info("acoustic_whisper_early", "request", requestTag(launchReq.id), "whisper", m.Whisper, "active_frames", m.Active)
				}
			})
		}
		return
	}
	n.mu.Unlock()
}

func decodeWhisperOpus(b []byte) (pcm []float32, err error) {
	// Bound both compressed input and decoded duration, reject malformed streams.
	if len(b) > 192*1024 {
		return nil, errors.New("audio limit")
	}
	d, err := opus.NewDecoderWithOutput(16000, 1)
	if err != nil {
		return nil, err
	}
	var packet []byte
	headers := 0
	const maxWhisperSamples = 16000*2 + 16000/2 // 2.5s @ 16kHz
	pcm = make([]float32, 0, maxWhisperSamples)
	scratch := make([]float32, 1920)
	for len(b) >= 27 {
		if string(b[:4]) != "OggS" || b[4] != 0 {
			return nil, errors.New("invalid ogg")
		}
		count := int(b[26])
		if len(b) < 27+count {
			return nil, errors.New("truncated ogg lacing")
		}
		size := 27 + count
		for _, v := range b[27 : 27+count] {
			size += int(v)
		}
		if len(b) < size {
			return nil, errors.New("truncated ogg page")
		}
		page := b[:size]
		b = b[size:]
		if oggChecksum(page) != binary.LittleEndian.Uint32(page[22:26]) {
			return nil, errors.New("ogg checksum")
		}
		pos := 27 + count
		for _, v := range page[27 : 27+count] {
			packet = append(packet, page[pos:pos+int(v)]...)
			pos += int(v)
			if len(packet) > 65536 {
				return nil, errors.New("packet limit")
			}
			if v == 255 {
				continue
			}
			if bytes.HasPrefix(packet, []byte("OpusHead")) {
				if len(packet) < 19 || packet[9] != 1 || packet[18] != 0 {
					return nil, errors.New("unsupported audio")
				}
				// Station pre-roll may begin a new logical Opus stream. Its
				// headers are metadata, not compressed sound packets.
				d, err = opus.NewDecoderWithOutput(16000, 1)
				if err != nil {
					return nil, err
				}
				headers = 0
			} else if bytes.HasPrefix(packet, []byte("OpusTags")) {
				if headers == 0 {
					return nil, errors.New("tags before head")
				}
				if headers > 1 {
					packet = nil
					continue
				}
			} else {
				if headers < 2 {
					return nil, errors.New("missing audio headers")
				}
				count, err := d.DecodeToFloat32(packet, scratch)
				if err != nil {
					return nil, err
				}
				if count < 0 || count > len(scratch) {
					return nil, errors.New("sample limit")
				}
				if len(pcm)+count > maxWhisperSamples {
					return pcm, nil
				}
				pcm = append(pcm, scratch[:count]...)
			}
			headers++
			packet = nil
		}
	}
	if len(b) != 0 || len(packet) != 0 {
		return nil, errors.New("truncated ogg stream")
	}
	if headers < 3 {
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
	numFrames := (len(pcm) - 400)/160 + 1
	if numFrames <= 0 {
		return m
	}
	energies := make([]float32, numFrames)
	peak := float32(0)
	for fi := range numFrames {
		off := fi * 160
		var e float32
		for _, v := range pcm[off : off+400] {
			e += v * v
		}
		rms := float32(math.Sqrt(float64(e) / 400))
		energies[fi] = rms
		if rms > peak {
			peak = rms
		}
	}
	if peak < 1e-5 {
		return m
	}
	thresh := peak * 0.12
	activeIdx := make([]int, 0, numFrames)
	for fi, rms := range energies {
		if rms >= thresh {
			activeIdx = append(activeIdx, fi)
		}
	}
	m.Active = len(activeIdx)
	if m.Active < 35 {
		return m
	}
	// Subsample evenly if >90 active frames to bound ARM64 CPU (~15-20ms total)
	// while preserving statistically identical medians.
	evalIdx := activeIdx
	if len(activeIdx) > 90 {
		evalIdx = make([]int, 0, 80)
		for i := range 80 {
			evalIdx = append(evalIdx, activeIdx[i*len(activeIdx)/80])
		}
	}
	zcrs := make([]float64, 0, len(evalIdx))
	corrs := make([]float64, 0, len(evalIdx))
	voiced := 0
	var a [400]float32
	for _, fi := range evalIdx {
		f := pcm[fi*160 : fi*160+400]
		var mean float32
		z := 0
		for i, v := range f {
			mean += v
			if i > 0 && (v >= 0) != (f[i-1] >= 0) {
				z++
			}
		}
		mean /= 400
		var den float32
		for i, v := range f {
			d := v - mean
			a[i] = d
			den += d * d
		}
		best := 0.0
		if den > 0 {
			// Coarse step-2 lag search + fine +-1 refinement around peak (2x faster, exact peak).
			var bestC float32
			bestLag := 40
			for lag := 40; lag <= 200; lag += 2 {
				var c float32
				for i := lag; i < 400; i++ {
					c += a[i] * a[i-lag]
				}
				if c > bestC {
					bestC = c
					bestLag = lag
				}
			}
			for _, lag := range [2]int{bestLag - 1, bestLag + 1} {
				if lag < 40 || lag > 200 {
					continue
				}
				var c float32
				for i := lag; i < 400; i++ {
					c += a[i] * a[i-lag]
				}
				if c > bestC {
					bestC = c
				}
			}
			best = float64(bestC) / float64(den)
		}
		zcrs = append(zcrs, float64(z)/400)
		corrs = append(corrs, best)
		if best > .45 {
			voiced++
		}
	}
	slices.Sort(zcrs)
	slices.Sort(corrs)
	m.ZCR = zcrs[len(zcrs)/2]
	m.Periodicity = corrs[len(corrs)/2]
	m.Voiced = float64(voiced) / float64(len(evalIdx))
	m.Whisper = m.ZCR > .22 && m.Periodicity < .30 && m.Voiced < .18
	return m
}
