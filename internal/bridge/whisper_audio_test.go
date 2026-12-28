package bridge

import (
	"context"
	"encoding/binary"
	"math"
	"math/rand"
	"os"
	"slices"
	"testing"
	"time"

	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
)

func TestAcousticWhisperSignalClasses(t *testing.T) {
	silence := make([]float32, 32000)
	voiced := make([]float32, 32000)
	noise := make([]float32, 32000)
	r := rand.New(rand.NewSource(8))
	for i := range voiced {
		voiced[i] = float32(.01 * math.Sin(2*math.Pi*160*float64(i)/16000))
		noise[i] = float32(.01 * (r.Float64()*2 - 1))
	}
	if acousticWhisper(silence).Whisper {
		t.Fatal("silence classified as whisper")
	}
	if acousticWhisper(voiced).Whisper {
		t.Fatal("voiced speech classified as whisper")
	}
	if !acousticWhisper(noise).Whisper {
		t.Fatal("aperiodic signal not detected")
	}
	// Noise also scores as whisper: caller must require recognized speech. This
	// remains a heuristic, not a validated general-purpose classifier.
	if acousticWhisper(noise[:1000]).Whisper {
		t.Fatal("short input classified")
	}
}
func TestWhisperRejectsMalformedAudio(t *testing.T) {
	for _, b := range [][]byte{nil, []byte("garbage"), make([]byte, 193*1024)} {
		if _, e := decodeWhisperOpus(b); e == nil {
			t.Fatal("accepted malformed input")
		}
	}
}

func TestWhisperOpusDecodeVoiced(t *testing.T) {
	b, e := os.ReadFile("testdata/whisper-voiced.ogg")
	if e != nil {
		t.Fatal(e)
	}
	pcm, e := decodeWhisperOpus(b)
	if e != nil {
		t.Fatal(e)
	}
	if len(pcm) < 15000 || len(pcm) > 18000 {
		t.Fatalf("unexpected sample count %d", len(pcm))
	}
	m := acousticWhisper(pcm)
	if m.Active < 35 || m.Whisper {
		t.Fatalf("decoded tone misclassified: %+v", m)
	}
}

func TestWhisperOpusChainedHeaders(t *testing.T) {
	b, e := os.ReadFile("testdata/whisper-voiced.ogg")
	if e != nil {
		t.Fatal(e)
	}
	b = append(b, append([]byte(nil), b...)...)
	pcm, e := decodeWhisperOpus(b)
	if e != nil {
		t.Fatal(e)
	}
	if len(pcm) < 30000 || len(pcm) > 36000 {
		t.Fatalf("unexpected chained samples %d", len(pcm))
	}
	if acousticWhisper(pcm).Whisper {
		t.Fatal("chained tone classified as whisper")
	}
}

// Automatic whisper must use the same Ogg chain joining as model TTS markup.
func TestAutomaticWhisperJoinsSpeechSegments(t *testing.T) {
	n, up, down := soundSession(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	p := &nativeRequest{ctx: ctx, cancel: cancel, expires: time.NewTimer(time.Hour), id: "auto-whisper", ttsID: "auto-whisper-tts", inputWhisper: true}
	n.requests[p.id] = p
	n.tts[p.ttsID] = p
	if err := n.reply(p, Resolution{Route: "llm", Answer: "Готово."}); err != nil {
		t.Fatal(err)
	}
	generated := nextSoundFrame(t, up).Client.GetEvent()
	if got := generated.GetTtsGenerate().GetText(); got != `<speaker is_whisper="true">Готово.` {
		t.Fatalf("synthesis = %q", got)
	}
	first, second := []byte{0xf8, 0x12, 0x34, 0x56}, []byte{0xf8, 0x65, 0x43, 0x21}
	feedSpeech(t, n, generated.GetHeader().GetMessageId(), 88, true, first, second)
	checkMarkedReply(t, down, "Готово.", first, second)
}

func TestWhisperRejectsTruncatedOgg(t *testing.T) {
	b, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"partial payload", b[:len(b)-1]},
		{"partial page header", append(append([]byte(nil), b...), []byte("OggS")...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeWhisperOpus(tc.data); err == nil {
				t.Fatal("truncated audio accepted")
			}
		})
	}
}

func TestWhisperIgnoresCanceledInputStream(t *testing.T) {
	t.Setenv("QUASAR_AUTO_WHISPER", "1")
	for _, expired := range []bool{false, true} {
		t.Run(map[bool]string{false: "canceled", true: "expired"}[expired], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stale := &nativeRequest{ctx: ctx, header: &header.TEventHeader{StreamId: new(int64(17))}, canceled: !expired}
			if expired {
				cancel()
			}
			n := &Native{requests: map[string]*nativeRequest{"stale": stale}}
			chunk := append(binary.BigEndian.AppendUint32(nil, 17), []byte("ogg")...)
			n.collectWhisperAudio(chunk)
			if len(stale.audioInput) != 0 {
				t.Fatal("canceled request collected new audio")
			}
			current := &nativeRequest{ctx: t.Context(), header: &header.TEventHeader{StreamId: new(int64(17))}}
			n.requests["current"] = current
			for range 64 {
				n.collectWhisperAudio(chunk)
			}
			if len(current.audioInput) != 64*3 {
				t.Fatal("reused stream lost audio to a canceled request")
			}
		})
	}
}

func TestAcousticWhisperPreSpeechNoiseDoesNotFalseTrigger(t *testing.T) {
	// 2.5s (~250 frames, well above 40 frames) of quiet aperiodic background
	// noise between wakeword and speech, followed by 0.5s of voiced speech.
	// By itself the quiet noise classifies as whisper (and would even false-trigger
	// under a looser 0.12 threshold), but with full-utterance global peak*0.2 gating
	// the pre-speech noise is ignored and voiced speech is classified accurately.
	r := rand.New(rand.NewSource(42))
	noiseLen := 40000 // 2.5s @ 16kHz
	voicedLen := 8000 // 0.5s @ 16kHz
	pcm := make([]float32, noiseLen+voicedLen)
	// Uniform noise in [-0.026, +0.026] has RMS ~0.015 (15% of speech RMS 0.10):
	// would slip past a 0.12 gate and outnumber speech frames (>5:1), flipping
	// Whisper=true, but is cleanly rejected by peak*0.2.
	for i := range noiseLen {
		pcm[i] = float32(0.026 * (r.Float64()*2 - 1))
	}
	// Voiced 160Hz sine wave with amplitude 0.1414 -> RMS ~0.10.
	for i := range voicedLen {
		pcm[noiseLen+i] = float32(0.1414 * math.Sin(2*math.Pi*160*float64(i)/16000))
	}

	noiseOnly := acousticWhisper(pcm[:noiseLen])
	if !noiseOnly.Whisper || noiseOnly.Active < 150 {
		t.Fatalf("expected pre-speech noise alone to score as whisper, got %+v", noiseOnly)
	}

	m := acousticWhisper(pcm)
	if m.Whisper {
		t.Fatalf("quiet pre-speech noise false-triggered whisper: %+v", m)
	}
	if m.Active > 60 {
		t.Fatalf("expected quiet pre-speech frames to be gated out by peak*0.2, got active=%d (%+v)", m.Active, m)
	}
	if m.Periodicity < 0.60 || m.Voiced < 0.85 {
		t.Fatalf("voiced speech after pre-speech noise misclassified: %+v", m)
	}
}

func TestAcousticWhisperOddLagExact(t *testing.T) {
	// Sharp periodic dipole pulses at odd lags (101 -> ~158.4Hz, 137 -> ~116.8Hz)
	// with a low aperiodic noise floor (giving ZCR > 0.22). At adjacent even lags
	// (lag-1, lag+1) the dipole correlation is negative, so a step-2 coarse search
	// misses the odd peak completely and misclassifies the signal as whisper.
	for _, wantLag := range []int{101, 137} {
		t.Run("lag_"+string(rune('0'+wantLag/100))+string(rune('0'+(wantLag/10)%10))+string(rune('0'+wantLag%10)), func(t *testing.T) {
			r := rand.New(rand.NewSource(int64(wantLag)))
			pcm := make([]float32, 32000) // 2.0s @ 16kHz
			for i := range pcm {
				pcm[i] = float32(0.05 * (r.Float64()*2 - 1))
				switch i % wantLag {
				case 0:
					pcm[i] += 1.0
				case 1:
					pcm[i] -= 1.0
				}
			}

			// Direct verification of exact lag selection on a single frame.
			var frame [whisperFrameLen]float32
			var mean float32
			for i := range whisperFrameLen {
				mean += pcm[i]
			}
			mean /= whisperFrameLen
			var den float32
			for i := range whisperFrameLen {
				d := pcm[i] - mean
				frame[i] = d
				den += d * d
			}
			best, gotLag := maxAutocorrLag(&frame, den, whisperMinLag, whisperMaxLag)
			if gotLag != wantLag {
				t.Fatalf("maxAutocorrLag got lag=%d (corr=%.4f), want exact odd lag=%d", gotLag, best, wantLag)
			}
			if best < 0.50 {
				t.Fatalf("expected strong periodicity at odd lag=%d, got %.4f", wantLag, best)
			}

			// End-to-end acousticWhisper must classify voiced odd-lag speech as non-whisper.
			m := acousticWhisper(pcm)
			if m.Whisper {
				t.Fatalf("odd-lag=%d voiced signal misclassified as whisper: %+v", wantLag, m)
			}
			if m.Periodicity < 0.50 || m.Voiced < 0.90 {
				t.Fatalf("odd-lag=%d metrics too low: %+v", wantLag, m)
			}
		})
	}
}

func TestWhisperMultiPageOggFullPreservationAndParallelEndOfUtt(t *testing.T) {
	t.Setenv("QUASAR_AUTO_WHISPER", "1")
	voiced, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	aperiodic, err := os.ReadFile("testdata/whisper-aperiodic.ogg")
	if err != nil {
		t.Fatal(err)
	}
	// Chain to guarantee multi-page Ogg streams strictly > 4096 bytes.
	voicedLong := append(append([]byte(nil), voiced...), voiced...)
	aperiodicLong := append(append([]byte(nil), aperiodic...), aperiodic...)
	if len(voicedLong) <= 4096 || len(aperiodicLong) <= 4096 {
		t.Fatalf("expected multi-page test fixtures > 4096 bytes, got %d and %d", len(voicedLong), len(aperiodicLong))
	}

	// Verify non-page-aligned 333-byte chunks preserve the entire stream without
	// mid-stream truncation or early decode errors.
	n := &Native{requests: map[string]*nativeRequest{}}
	req := &nativeRequest{ctx: t.Context(), header: &header.TEventHeader{StreamId: new(int64(42))}}
	n.requests["full"] = req
	for off := 0; off < len(voicedLong); off += 333 {
		end := min(off+333, len(voicedLong))
		chunk := append(binary.BigEndian.AppendUint32(nil, 42), voicedLong[off:end]...)
		n.collectWhisperAudio(chunk)
	}
	if len(req.audioInput) != len(voicedLong) {
		t.Fatalf("collected %d bytes, want full %d bytes", len(req.audioInput), len(voicedLong))
	}
	if req.whisperDone != nil {
		t.Fatal("whisper goroutine launched before EndOfUtt")
	}
	pcm, err := decodeWhisperOpus(req.audioInput)
	if err != nil {
		t.Fatalf("decode full multi-page ogg failed: %v", err)
	}
	if len(pcm) < 30000 {
		t.Fatalf("full chained ogg truncated: got %d samples, want >= 30000", len(pcm))
	}

	// Verify parallel EndOfUtt launch and race-free ownership handoff while trailing
	// audio chunks arrive concurrently.
	for _, tc := range []struct {
		name        string
		audio       []byte
		wantWhisper bool
	}{
		{"multi-page-aperiodic", aperiodicLong, true},
		{"multi-page-voiced", voicedLong, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, up, _ := soundSession(t, nil)
			defer srv.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &nativeRequest{
				ctx:     ctx,
				cancel:  cancel,
				expires: time.NewTimer(time.Hour),
				id:      "req-" + tc.name,
				ttsID:   "tts-" + tc.name,
				header:  &header.TEventHeader{StreamId: new(int64(77))},
				text:    "расскажи сказку",
				final:   true,
			}
			srv.mu.Lock()
			srv.requests[p.id] = p
			srv.tts[p.ttsID] = p
			srv.mu.Unlock()

			// Feed multi-page Ogg in non-page-aligned 333-byte chunks (>4096 bytes).
			for off := 0; off < len(tc.audio); off += 333 {
				end := min(off+333, len(tc.audio))
				chunk := append(binary.BigEndian.AppendUint32(nil, 77), tc.audio[off:end]...)
				srv.collectWhisperAudio(chunk)
			}

			// Trigger EndOfUtt parallel launch and concurrently send trailing chunks.
			srv.resolver = resolverFunc(func(context.Context, string) (Resolution, error) {
				return Resolution{Route: "llm", Answer: "Готово."}, nil
			})
			doneTrailing := make(chan struct{})
			go func() {
				defer close(doneTrailing)
				trailing := append(binary.BigEndian.AppendUint32(nil, 77), []byte("trailing-after-end-of-utt")...)
				for range 32 {
					srv.collectWhisperAudio(trailing)
				}
			}()
			srv.maybeResolve(p)
			<-doneTrailing

			generated := nextSoundFrame(t, up).Client.GetEvent()
			gotText := generated.GetTtsGenerate().GetText()
			wantText := "Готово."
			if tc.wantWhisper {
				wantText = `<speaker is_whisper="true">Готово.`
			}
			if gotText != wantText {
				t.Fatalf("tts text = %q, want %q", gotText, wantText)
			}
		})
	}
}

func TestAcousticWhisperExactMatchesFloat64Reference(t *testing.T) {
	// Reference implementation: straightforward float64 step-1 scan with peak*0.2 gate.
	refAcousticWhisper := func(pcm []float32) whisperMetrics {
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
			if rms < peak*0.2 {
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

	voicedOgg, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		t.Fatal(err)
	}
	voicedPCM, err := decodeWhisperOpus(voicedOgg)
	if err != nil {
		t.Fatal(err)
	}
	aperiodicOgg, err := os.ReadFile("testdata/whisper-aperiodic.ogg")
	if err != nil {
		t.Fatal(err)
	}
	aperiodicPCM, err := decodeWhisperOpus(aperiodicOgg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		pcm  []float32
	}{
		{"voiced-ogg", voicedPCM},
		{"aperiodic-ogg", aperiodicPCM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := acousticWhisper(tc.pcm)
			want := refAcousticWhisper(tc.pcm)
			if got.Active != want.Active || got.Whisper != want.Whisper || got.ZCR != want.ZCR || got.Voiced != want.Voiced {
				t.Fatalf("mismatch: got=%+v want=%+v", got, want)
			}
			if math.Abs(got.Periodicity-want.Periodicity) > 1e-5 {
				t.Fatalf("periodicity drift too large: got=%.8f want=%.8f", got.Periodicity, want.Periodicity)
			}
		})
	}
}

func BenchmarkDetectWhisper(b *testing.B) {
	voicedOgg, err := os.ReadFile("testdata/whisper-voiced.ogg")
	if err != nil {
		b.Fatal(err)
	}
	voicedPCM, err := decodeWhisperOpus(voicedOgg)
	if err != nil {
		b.Fatal(err)
	}
	aperiodicOgg, err := os.ReadFile("testdata/whisper-aperiodic.ogg")
	if err != nil {
		b.Fatal(err)
	}
	aperiodicPCM, err := decodeWhisperOpus(aperiodicOgg)
	if err != nil {
		b.Fatal(err)
	}
	longPCM := make([]float32, 0, len(voicedPCM)*5)
	for range 5 {
		longPCM = append(longPCM, voicedPCM...)
	}
	b.Run("AcousticVoiced1s", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = acousticWhisper(voicedPCM)
		}
	})
	b.Run("AcousticAperiodic1s", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = acousticWhisper(aperiodicPCM)
		}
	})
	b.Run("AcousticVoiced5s", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = acousticWhisper(longPCM)
		}
	})
	b.Run("DecodeAndAcousticVoiced", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			pcm, err := decodeWhisperOpus(voicedOgg)
			if err != nil {
				b.Fatal(err)
			}
			_ = acousticWhisper(pcm)
		}
	})
}
