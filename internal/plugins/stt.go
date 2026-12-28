package plugins

import (
	"context"
	"crypto/rand"
	"errors"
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
		return r.recognize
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
	return r.recognize(ctx, language, input, nil)
}

var errRecognition = errors.New("Служба распознавания вернула некорректный ответ.")

// Keep the service and its PCM pipe pinned for one utterance. No replacement
// process may receive the tail of a session if the original child exits.
func (r *service) recognize(ctx context.Context, language string, audio <-chan []byte, partial chan<- string) (string, error) {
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
	id := rand.Text()
	completed := false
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
				completed = true
				return strings.TrimSpace(last.Text), nil
			}
			if len(b) == 0 || len(b)%2 != 0 || len(b) > MaxSTTBytes-total {
				return "", errAction
			}
			total += len(b)
			for block := range slices.Chunk(b, sttChunkBytes) {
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
					completed = true
					return strings.TrimSpace(out.Text), nil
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
