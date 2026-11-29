package bridge

import (
	"context"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
)

// llmQuestion uses the first final ASR hypothesis's existing words. It never
// guesses masked characters, selects another hypothesis, or changes routing text.
// Callers read request state while holding n.mu.
func (n *Native) llmQuestion(p *nativeRequest) string {
	if n.LLMUseASRWords && !p.isText {
		if p.words != "" {
			return p.words
		}
		if p.started {
			return p.routingText
		}
	}
	return p.text
}

func (n *Native) llmContext(p *nativeRequest) context.Context {
	if n.LLMUseASRWords && !p.isText && p.words != "" && p.words != p.routingText {
		return dialogue.WithRoutingText(p.ctx, p.routingText)
	}
	return p.ctx
}

func originalASRWords(r *recognition.TAsrRecognition) string {
	var words []string
	for _, word := range r.GetWords() {
		if value := word.GetValue(); strings.TrimSpace(value) != "" {
			words = append(words, value)
		}
	}
	return strings.Join(words, " ")
}
