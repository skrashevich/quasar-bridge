package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"slices"

	opus "github.com/skrashevich/go-opus"
)

const (
	whisperAudioLimit  = 192 * 1024
	maxWhisperSamples  = 16000 * 10 // 10s @ 16kHz
	whisperFrameLen    = 400        // 25ms @ 16kHz
	whisperFrameHop    = 160        // 10ms @ 16kHz
	whisperEnergyBlock = 80         // gcd(whisperFrameLen, whisperFrameHop)
	whisperMinLag      = 40         // 400Hz max F0
	whisperMaxLag      = 200        // 80Hz min F0
	whisperPeakRatio   = 0.2        // exact full-utterance peak-relative gate
	whisperMinActive   = 35
)

// Experimental acoustic heuristic calibrated on this speaker. No audio is
// written to disk or sent to an additional service. Unknown input stays normal.
func (n *Native) collectWhisperAudio(data []byte) {
	if os.Getenv("QUASAR_AUTO_WHISPER") != "1" || len(data) < 4 {
		return
	}
	stream := int64(binary.BigEndian.Uint32(data[:4]))
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, p := range n.requests {
		if p.canceled || p.ctx.Err() != nil {
			p.audioInput = nil
			p.audioInputDone = true
			continue
		}
		if p.header == nil || p.header.GetStreamId() != stream || p.audioInputDone {
			continue
		}
		if len(p.audioInput)+len(data)-4 > whisperAudioLimit {
			p.audioInput = nil
			p.audioInputDone = true
			return
		}
		p.audioInput = append(p.audioInput, data[4:]...)
		return
	}
}

func decodeWhisperOpus(b []byte) (pcm []float32, err error) {
	// Bound both compressed input and decoded duration, reject malformed streams.
	if len(b) > whisperAudioLimit {
		return nil, errors.New("audio limit")
	}
	d, err := opus.NewDecoderWithOutput(16000, 1)
	if err != nil {
		return nil, err
	}
	var packet []byte
	headers := 0
	pcm = make([]float32, 0, min(maxWhisperSamples, max(16000, len(b)*4)))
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
					packet = packet[:0]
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
			packet = packet[:0]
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

func dotFloat32(x, y []float32) float32 {
	n := len(x)
	if n == 0 {
		return 0
	}
	_ = y[n-1]
	var c0, c1, c2, c3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		c0 += x[i] * y[i]
		c1 += x[i+1] * y[i+1]
		c2 += x[i+2] * y[i+2]
		c3 += x[i+3] * y[i+3]
	}
	sum := (c0 + c1) + (c2 + c3)
	for ; i < n; i++ {
		sum += x[i] * y[i]
	}
	return sum
}

// maxAutocorrLag returns the exact normalized autocorrelation peak and its lag
// across every integer lag in [minLag, maxLag] (step 1, both even and odd lags).
func maxAutocorrLag(a *[whisperFrameLen]float32, den float32, minLag, maxLag int) (float64, int) {
	if den <= 0 {
		return 0, 0
	}
	var bestC float32
	bestLag := 0
	lag := minLag
	for ; lag+3 <= maxLag && lag+3 < whisperFrameLen; lag += 4 {
		// Evaluate 4 consecutive lags (even and odd, step 1) in one pass,
		// reusing each loaded sample across 4 independent accumulators.
		c0 := a[lag]*a[0] + a[lag+1]*a[1] + a[lag+2]*a[2]
		c1 := a[lag+1]*a[0] + a[lag+2]*a[1]
		c2 := a[lag+2] * a[0]
		var c3 float32
		s := a[lag+3:]
		b0 := a[3 : whisperFrameLen-lag]
		b1 := a[2 : whisperFrameLen-lag-1]
		b2 := a[1 : whisperFrameLen-lag-2]
		b3 := a[0 : whisperFrameLen-lag-3]
		_ = b0[len(s)-1]
		_ = b1[len(s)-1]
		_ = b2[len(s)-1]
		_ = b3[len(s)-1]
		for i, x := range s {
			c0 += x * b0[i]
			c1 += x * b1[i]
			c2 += x * b2[i]
			c3 += x * b3[i]
		}
		if c0 > bestC {
			bestC, bestLag = c0, lag
		}
		if c1 > bestC {
			bestC, bestLag = c1, lag+1
		}
		if c2 > bestC {
			bestC, bestLag = c2, lag+2
		}
		if c3 > bestC {
			bestC, bestLag = c3, lag+3
		}
	}
	for ; lag <= maxLag; lag++ {
		c := dotFloat32(a[lag:], a[:whisperFrameLen-lag])
		if c > bestC {
			bestC, bestLag = c, lag
		}
	}
	return float64(bestC) / float64(den), bestLag
}

func acousticWhisper(pcm []float32) whisperMetrics {
	var m whisperMetrics
	if len(pcm) < 16000/2 {
		return m
	}
	numFrames := (len(pcm)-whisperFrameLen)/whisperFrameHop + 1
	if numFrames <= 0 {
		return m
	}
	// Build an O(1) prefix-sum table of squared signal energy on 80-sample blocks
	// (gcd(400, 160) = 80), avoiding 2.5x redundant squaring across overlapping
	// frames and keeping float64 accumulation to prevent cancellation.
	numBlocks := len(pcm) / whisperEnergyBlock
	var sumSqStack [1024]float64
	var sumSq []float64
	if numBlocks+1 <= len(sumSqStack) {
		sumSq = sumSqStack[:numBlocks+1]
	} else {
		sumSq = make([]float64, numBlocks+1)
	}
	var acc float64
	for b := range numBlocks {
		blk := pcm[b*whisperEnergyBlock : (b+1)*whisperEnergyBlock]
		var s0, s1, s2, s3 float32
		for i := 0; i < whisperEnergyBlock; i += 4 {
			v0, v1, v2, v3 := blk[i], blk[i+1], blk[i+2], blk[i+3]
			s0 += v0 * v0
			s1 += v1 * v1
			s2 += v2 * v2
			s3 += v3 * v3
		}
		acc += float64(s0+s1) + float64(s2+s3)
		sumSq[b+1] = acc
	}
	peakE := 0.0
	for fi := range numFrames {
		e := sumSq[fi*2+5] - sumSq[fi*2]
		if e > peakE {
			peakE = e
		}
	}
	if math.Sqrt(peakE/whisperFrameLen) < 1e-5 {
		return m
	}
	// Exact global peak-relative energy gate (rms >= peak*0.2 <=> e >= peakE*0.04).
	threshE := peakE * (whisperPeakRatio * whisperPeakRatio)
	var zcrStack [512]float64
	var corrStack [512]float64
	zcrs := zcrStack[:0]
	corrs := corrStack[:0]
	if numFrames > len(zcrStack) {
		zcrs = make([]float64, 0, numFrames)
		corrs = make([]float64, 0, numFrames)
	}
	voiced := 0
	var a [whisperFrameLen]float32
	for fi := range numFrames {
		if sumSq[fi*2+5]-sumSq[fi*2] < threshE {
			continue
		}
		f := pcm[fi*whisperFrameHop : fi*whisperFrameHop+whisperFrameLen]
		mean := f[0]
		z := 0
		prevGe := f[0] >= 0
		for i := 1; i < whisperFrameLen; i++ {
			v := f[i]
			mean += v
			ge := v >= 0
			if ge != prevGe {
				z++
				prevGe = ge
			}
		}
		mean /= whisperFrameLen
		var d0, d1, d2, d3 float32
		for i := 0; i < whisperFrameLen; i += 4 {
			x0 := f[i] - mean
			x1 := f[i+1] - mean
			x2 := f[i+2] - mean
			x3 := f[i+3] - mean
			a[i], a[i+1], a[i+2], a[i+3] = x0, x1, x2, x3
			d0 += x0 * x0
			d1 += x1 * x1
			d2 += x2 * x2
			d3 += x3 * x3
		}
		den := (d0 + d1) + (d2 + d3)
		best, _ := maxAutocorrLag(&a, den, whisperMinLag, whisperMaxLag)
		zcrs = append(zcrs, float64(z)/whisperFrameLen)
		corrs = append(corrs, best)
		if best > .45 {
			voiced++
		}
	}
	m.Active = len(zcrs)
	if m.Active < whisperMinActive {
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
