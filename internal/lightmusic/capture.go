package lightmusic

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"math/cmplx"
	"net"
	"net/http"
	"time"
)

// Native WLED 0.15.4 V2 packet includes the alignment gaps in its C struct.
func packet(raw, smooth float64, peak bool, bands [16]byte, magnitude, frequency float64) []byte {
	p := make([]byte, 44)
	copy(p, "00002\x00")
	put := func(off int, v float64) { binary.LittleEndian.PutUint32(p[off:], math.Float32bits(float32(v))) }
	put(8, raw)
	put(12, smooth)
	if peak {
		p[16] = 1
	}
	copy(p[18:34], bands[:])
	put(36, magnitude)
	put(40, frequency)
	return p
}

func fft(a []complex128) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		b := n >> 1
		for ; j&b != 0; b >>= 1 {
			j ^= b
		}
		j ^= b
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		step := cmplx.Exp(complex(0, -2*math.Pi/float64(size)))
		for base := 0; base < n; base += size {
			w := complex(1, 0)
			for j := 0; j < size/2; j++ {
				u, v := a[base+j], w*a[base+j+size/2]
				a[base+j], a[base+j+size/2] = u+v, u-v
				w *= step
			}
		}
	}
}

func capture(ctx context.Context, cfg Config, gateState *musicGate) {
	reader, err := newMixerReader(ctx)
	if err != nil {
		log.Printf("lightmusic capture unavailable: %v", err)
		return
	}
	defer reader.Close()
	input := io.Reader(reader)
	controlHost, _, err := net.SplitHostPort(cfg.Destination)
	if err != nil {
		return
	}
	session := &wledSession{base: "http://" + net.JoinHostPort(controlHost, "80"), file: cfg.StateFile, preset: cfg.Preset, segments: cfg.Segments, controls: &cfg.Controls, client: &http.Client{Timeout: 3 * time.Second}}
	defer func() { session.retry = time.Time{}; session.update(false) }()
	addr, err := net.ResolveUDPAddr("udp4", cfg.Destination)
	if err != nil {
		return
	}
	conn, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		return
	}
	defer conn.Close()
	log.Printf("lightmusic capture: digital mixer -> %s", cfg.Destination)
	buf := make([]byte, 1920*4*2)
	history := make([]float64, 512)
	edges := [17]float64{40, 80, 120, 180, 250, 350, 500, 700, 1000, 1400, 2000, 2800, 3800, 4800, 5800, 6800, 8000}
	var smoothed, background float64
	reference := 60.0
	lastStat := time.Now()
	var count int64
	for ctx.Err() == nil {
		if _, err = io.ReadFull(input, buf); err != nil {
			log.Printf("capture ended: %v", err)
			return
		}
		copy(history, history[320:])
		sum := 0.0
		for i := 0; i < 320; i++ {
			v := 0.0
			for j := 0; j < 6; j++ {
				off := (i*6 + j) * 8
				v += float64(int16(binary.LittleEndian.Uint16(buf[off:])))
			}
			v /= 6
			history[192+i] = v
			sum += v * v
		}
		rms := math.Sqrt(sum / 320)
		if gateState != nil && !gateState.allowed.Load() {
			rms = 0
			clear(history)
			smoothed = 0
			background = 0
		}
		reference = math.Max(30, math.Max(rms, reference*.995))
		level := 0.0
		if rms > 4.0 {
			level = math.Min(255, 180*rms/reference)
		}
		smoothed = smoothed*.65 + level*.35
		background = background*.96 + level*.04
		peak := level > background*1.35 && level > 50
		var bands [16]byte
		spectrum := make([]complex128, 512)
		mean := 0.0
		for _, v := range history {
			mean += v
		}
		mean /= 512
		for i, v := range history {
			spectrum[i] = complex((v-mean)*(.5-.5*math.Cos(2*math.Pi*float64(i)/511)), 0)
		}
		fft(spectrum)
		maxMag, maxBin := 0.0, 1
		for k := 1; k < 256; k++ {
			m := cmplx.Abs(spectrum[k]) / 128
			if m > maxMag {
				maxMag, maxBin = m, k
			}
		}
		if rms > 4.0 {
			for band := 0; band < 16; band++ {
				energy, n := 0.0, 0
				for k := 1; k < 256; k++ {
					freq := float64(k) * 16000 / 512
					if freq >= edges[band] && freq < edges[band+1] {
						m := cmplx.Abs(spectrum[k]) / 128
						energy += m * m
						n++
					}
				}
				if n > 0 {
					bands[band] = byte(math.Min(255, 180*math.Sqrt(math.Sqrt(energy/float64(n))/reference)))
				}
			}
		}
		enabled := gateState == nil || gateState.enabled.Load()
		if session.update(enabled) {
			if gateState != nil {
				session.applyProfile(gateState.profile.Load())
			}
			if _, err = conn.Write(packet(level, smoothed, peak, bands, maxMag, float64(maxBin)*16000/512)); err != nil {
				log.Printf("UDP: %v", err)
			}
		}
		count++
		if time.Since(lastStat) >= 30*time.Second {
			log.Printf("frames=%d rms=%.1f level=%.1f reference=%.1f", count, rms, level, reference)
			lastStat = time.Now()
		}
	}
}
