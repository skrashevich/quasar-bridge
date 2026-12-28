package plugins

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

const (
	sttChunkBytes = 3200 // 100 ms of mono 16 kHz s16le
	MaxSTTBytes   = 30 * 16000 * 2
)

type STTSpec struct {
	Languages         []string `json:"languages"`
	Format            string   `json:"format"`
	SampleRate        int      `json:"sample_rate"`
	Channels          int      `json:"channels"`
	Streaming         bool     `json:"streaming,omitzero"`
	PartialResults    bool     `json:"partial_results,omitzero"`
	EndpointDetection bool     `json:"endpoint_detection,omitzero"`
}

type Recognition struct {
	Text  string `json:"text"`
	Final bool   `json:"final"`
}

var languageID = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8}){0,3}$`)

func (spec STTSpec) valid() bool {
	if spec.Format != "s16le" || spec.SampleRate != 16000 || spec.Channels != 1 ||
		!spec.Streaming && (spec.PartialResults || spec.EndpointDetection) ||
		len(spec.Languages) == 0 || len(spec.Languages) > 128 {
		return false
	}
	for i, lang := range spec.Languages {
		if !languageID.MatchString(lang) || slices.Contains(spec.Languages[:i], lang) {
			return false
		}
	}
	return true
}

func (s *Store) SpeechRecognizer() bridge.Recognizer {
	if r := s.provider("stt"); r != nil && len(r.item.Package.Manifest.Uses.Network) == 0 {
		return func(ctx context.Context, lang string, audio <-chan []byte, partial chan<- string) (string, error) {
			return r.recognize(ctx, lang, audio, partial, true)
		}
	}
	return nil
}

// Bind the panel test to the installation displayed when the file was selected.
// Changing providers must never redirect an in-flight audio upload.
func (s *Store) RecognizeSample(ctx context.Context, id, key, language string, pcm []byte) (string, error) {
	r := s.provider("stt")
	if r == nil || r.item.Package.Manifest.ID != id || r.key != key {
		return "", errUnavailable
	}
	if len(pcm) == 0 || len(pcm) > MaxSTTBytes || len(pcm)%2 != 0 {
		return "", errAction
	}
	input := make(chan []byte, 1)
	input <- pcm
	close(input)
	return r.recognize(ctx, language, input, nil, false)
}

var errRecognition = errors.New("Служба распознавания вернула некорректный ответ.")

type shortRetry struct {
	pcm    []byte
	method string
}

// Keep the service and its PCM pipe pinned for one utterance. No replacement
// process may receive the tail of a session if the original child exits.
func (r *service) recognize(ctx context.Context, language string, audio <-chan []byte, partial chan<- string, live bool) (string, error) {
	spec := r.item.Package.Manifest.STT
	if spec == nil || !slices.Contains(r.item.Providers, "stt") || !slices.Contains(spec.Languages, language) || audio == nil {
		return "", errAction
	}
	ctx, release, err := r.store.acquire(ctx, r.item.Instance, r.key, r.item.Package.Artifact.SHA256)
	if err != nil {
		return "", err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	stop := context.AfterFunc(r.lifetime, cancel)
	defer stop()
	select {
	case r.lock <- struct{}{}:
		defer func() { <-r.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// The microphone stream may end at either the provider's endpoint
	// or the Station's timeout. Never retry web panel uploads.
	var retry shortRetry
	if !live {
		return r.recognizeLocked(ctx, language, audio, partial, nil)
	}
	text, err := r.recognizeLocked(ctx, language, audio, partial, &retry)
	if err != nil || len(retry.pcm) == 0 || ctx.Err() != nil || r.lifetime.Err() != nil {
		return text, err
	}
	// Keep the same provider and lock, but use a fresh recognition session.
	one := make(chan []byte, 1)
	one <- retry.pcm
	close(one)
	text, err = r.recognizeLocked(ctx, language, one, nil, nil)
	slog.Info("stt_short_retry", "method", retry.method, "samples", len(retry.pcm)/2, "recognized", err == nil && text != "")
	return text, err
}

func (r *service) recognizeLocked(ctx context.Context, language string, audio <-chan []byte, partial chan<- string, retry *shortRetry) (string, error) {
	spec := r.item.Package.Manifest.STT
	var short []byte
	id := rand.Text()
	completed := false
	finish := func(method, text string) (string, error) {
		completed = true
		text = strings.TrimSpace(text)
		if text == "" && retry != nil && ctx.Err() == nil {
			retry.pcm = shortCommand(short)
			retry.method = method
		}
		return text, nil
	}
	defer func() {
		if completed || r.child == nil || r.lifetime.Err() != nil {
			return
		}
		// Cancellation while waiting for audio leaves the transport intact.
		// Cancellation during an exchange already discarded the child.
		c, done := context.WithTimeout(r.lifetime, time.Second)
		defer done()
		if _, err := r.send(c, Request{Method: "stt.cancel", SessionID: id}); err != nil && r.child != nil {
			r.child.close(true)
			r.child = nil
		}
	}()
	ack, err := r.sttExchange(ctx, Request{SessionID: id, Method: "stt.start", Language: language, Format: spec.Format, SampleRate: spec.SampleRate, Channels: spec.Channels}, 15*time.Second)
	if err != nil {
		return "", err
	}
	if ack != nil {
		return "", errRecognition
	}
	total := 0
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case b, ok := <-audio:
			if !ok {
				if total == 0 {
					return "", errAction
				}
				last, err := r.sttExchange(ctx, Request{SessionID: id, Method: "stt.finish"}, 30*time.Second)
				if err != nil {
					return "", err
				}
				if last == nil || !last.Final {
					return "", errRecognition
				}
				return finish("stt.finish", last.Text)
			}
			if len(b) == 0 || len(b)%2 != 0 || len(b) > MaxSTTBytes-total {
				return "", errAction
			}
			for block := range slices.Chunk(b, sttChunkBytes) {
				total += len(block)
				if retry != nil {
					if total <= 6*16000*2 {
						short = append(short, block...)
					} else {
						short = nil
						retry = nil
					}
				}
				out, err := r.sttExchange(ctx, Request{SessionID: id, Method: "stt.push", Bytes: len(block), pcm: block}, 10*time.Second)
				if err != nil {
					return "", err
				}
				if out == nil {
					continue
				}
				if out.Final {
					if !spec.EndpointDetection {
						return "", errRecognition
					}
					return finish("stt.push", out.Text)
				}
				if !spec.PartialResults {
					return "", errRecognition
				}
				select {
				case partial <- out.Text:
				default:
				}
			}
		}
	}
}

// shortCommand re-frames a short utterance after an empty endpoint.
// Require sustained energy above the noise floor and a distinct pause.
// Keep 30 ms before the onset, 100 ms after it and clean padding on both
// sides for the recognizer's own speech detector. The source stays intact.
func shortCommand(pcm []byte) []byte {
	const frame = 160 * 2 // 10 ms, s16le
	var energy [600]int64
	n := len(pcm) / frame
	if n < 12 || n > len(energy) {
		return nil
	}
	var peak, loudest int64
	for i := range n {
		for pos := i * frame; pos < (i+1)*frame; pos += 2 {
			v := int64(int16(binary.LittleEndian.Uint16(pcm[pos:])))
			peak = max(peak, v, -v)
			energy[i] += v * v
		}
		loudest = max(loudest, energy[i])
	}
	if loudest < 160*400*400 {
		return nil
	}
	// About 15 dB below the loudest frame.
	start, end, active := n, 0, 0
	for i, e := range energy[:n] {
		if e*31 >= loudest {
			start = min(start, i)
			end = i + 1
			active++
		}
	}
	if active < 8 || end-start > 150 || n-active < 10 {
		return nil
	}
	voice := pcm[max(0, start-3)*frame : min(n, end+9)*frame]
	const lead, tail = 24 * frame, 20 * frame
	out := make([]byte, lead+len(voice)+tail)
	// Normalize towards -6 dBFS without amplifying noise by more than
	// 12 dB. Use wide arithmetic for negative full-scale samples.
	target := min(4*peak, 16384)
	for i := 0; i < len(voice); i += 2 {
		v := int64(int16(binary.LittleEndian.Uint16(voice[i:])))
		binary.LittleEndian.PutUint16(out[lead+i:], uint16(v*target/peak))
	}
	return out
}

// Only stt.start may launch the process. All later frames require that same child.
func (r *service) sttExchange(ctx context.Context, req Request, timeout time.Duration) (*Recognition, error) {
	if r.lifetime.Err() != nil || r.store.Catalog.Revoked(r.item.Package.Artifact.SHA256) {
		return nil, errUnavailable
	}
	op, done := context.WithTimeout(ctx, timeout)
	defer done()
	var res Response
	var err error
	if req.Method == "stt.start" {
		if r.item.Context {
			req.Context = bridge.ContextForPlugin(ctx)
		}
		res, err = r.callLocked(op, req)
	} else {
		if r.child == nil {
			return nil, errUnavailable
		}
		res, err = r.send(op, req)
	}
	if err != nil {
		return nil, err
	}
	if op.Err() != nil {
		return nil, op.Err()
	}
	if res.Status["state"] != "running" || res.Recognition != nil && !validText(res.Recognition.Text, 8000) {
		return nil, errRecognition
	}
	return res.Recognition, nil
}
