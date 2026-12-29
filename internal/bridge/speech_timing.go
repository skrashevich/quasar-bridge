package bridge

import (
	"log/slog"
	"slices"
	"time"
)

// Frame receipt times, not microphone timestamps. Only the existing, bounded
// whisper capture is used. The estimate never controls listening or routing.
type speechChunk struct {
	end, samples int
	at           time.Time
}
type speechTiming struct {
	chunks []speechChunk
	cursor int
	final  time.Time
}

// Ogg pages can span frames, and one frame can finish several pages. Mark
// the frame that actually delivered the last byte needed to decode each page.
func (s *speechTiming) pageDone(end, samples int) {
	for s.cursor < len(s.chunks) && s.chunks[s.cursor].end < end {
		s.cursor++
	}
	if s.cursor < len(s.chunks) {
		s.chunks[s.cursor].samples = samples
	}
}

// Estimate the end of sustained activity at two thresholds. Ignore isolated
// clicks and reject input with no clear contrast between noise and speech.
func speechEnds(pcm []float32) (soft, loud int) {
	const step = 160 // 10 ms at 16 kHz
	if len(pcm) < step*30 {
		return
	}
	power := make([]float64, len(pcm)/step)
	for i := range power {
		for _, x := range pcm[i*step : (i+1)*step] {
			power[i] += float64(x) * float64(x)
		}
	}
	sorted := slices.Clone(power)
	slices.Sort(sorted)
	noise, signal := sorted[len(sorted)/10], sorted[len(sorted)*95/100]
	if signal < max(1e-8, noise*16) {
		return
	}
	last := func(threshold float64) int {
		for i := len(power) - 1; i >= 4; i-- {
			if power[i] < threshold {
				continue
			}
			count := 0
			for _, p := range power[i-4 : i+1] {
				if p >= threshold {
					count++
				}
			}
			if count >= 3 {
				return (i + 1) * step
			}
		}
		return 0
	}
	return last(max(noise*6.25, signal*.0016)), last(max(noise*12.25, signal*.01))
}

func (s *speechTiming) report(tag string, pcm []float32, size int) {
	if s.final.IsZero() {
		return
	}
	if len(s.chunks) == 0 || s.chunks[len(s.chunks)-1].end != size || len(pcm) >= 160000 {
		slog.Info("native_asr_timing_unavailable", "request", tag, "reason", "capture_limit")
		return
	}
	soft, loud := speechEnds(pcm)
	if soft == 0 || loud == 0 {
		slog.Info("native_asr_timing_unavailable", "request", tag, "reason", "low_contrast")
		return
	}
	end, last := s.arrivals(soft, len(pcm))
	if end.IsZero() || last.IsZero() || last.After(s.final) {
		return
	}
	tail := (len(pcm) - soft) / 16
	lag := s.final.Sub(end).Milliseconds()
	gap := s.final.Sub(last).Milliseconds()
	slog.Info("native_asr_timing", "request", tag, "audio_ms", len(pcm)/16,
		"quiet_tail_ms", tail, "last_audio_to_final_ms", gap, "speech_end_to_final_ms", lag,
		"threshold_spread_ms", (soft-loud)/16, "pacing_delta_ms", lag-gap-int64(tail))
}

func (s *speechTiming) arrivals(soft, total int) (end, last time.Time) {
	for _, c := range s.chunks {
		if c.samples >= soft && end.IsZero() {
			end = c.at.Add(-time.Duration(c.samples-soft) * time.Second / 16000)
		}
		if c.samples == total {
			last = c.at
			break
		}
	}
	return end, last
}
