package bridge

import "strings"

// llmQuestion uses the first final ASR hypothesis's existing words. It never
// guesses masked characters, selects another hypothesis, or changes routing text.
// Callers read request state while holding n.mu.
func (n *Native) llmQuestion(p *nativeRequest) string {
	if n.LLMUseASRWords && strings.TrimSpace(p.words) != "" {
		return p.words
	}
	return p.text
}
