package bridge

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"os"
	"slices"
	"time"

	platformaudio "github.com/skrashevich/quasar-bridge/pkg/platform/audio"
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
		var decoder platformaudio.Decoder
		decoder.PageDone = timing.pageDone
		pcm, err := decoder.Feed(audio, true, 16000*10)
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
	var decoder platformaudio.Decoder
	return decoder.Feed(b, true, 16000*10)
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
