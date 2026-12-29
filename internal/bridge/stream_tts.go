// Sentence boundaries adapted from klanva's quasar-bridge PR #149 (25466ad).
package bridge

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge/internal/llm"
)

// Called under n.mu only after forwarding a real Opus packet.
func (p *nativeRequest) noteFirstAudio() {
	if p.earlyAudio && p.firstSpeechAt.IsZero() {
		p.firstSpeechAt = time.Now()
		slog.Info("native_stream_first_audio", "request", requestTag(p.id), "elapsed_ms", p.firstSpeechAt.Sub(p.streamStart).Milliseconds())
	}
}

func (n *Native) canStream(p *nativeRequest) bool {
	if !n.StreamingTTS || n.voice.Offline() || p.offline() {
		return false
	}
	if n.extensions == nil {
		return true
	}
	voices, ok := n.extensions.(interface{ HasTTS() bool })
	return ok && !voices.HasTTS()
}

const firstSpeechBudget = 350 * time.Millisecond

// Serialize the one-shot timer with SSE callbacks. The resolver joins any
// in-flight send before comparing the validated answer with spokenPrefix.
func (n *Native) speechContext(p *nativeRequest, stopProgress func()) (context.Context, func()) {
	var mu sync.Mutex
	var buf strings.Builder
	var timer *time.Timer
	var firstText time.Time
	p.streamStart = time.Now()
	chunks := 0
	stopped := false

	send := func(done bool) {
		if stopped || p.ctx.Err() != nil || buf.Len() == 0 || chunks >= 16 {
			return
		}
		text := strings.TrimLeftFunc(buf.String(), unicode.IsSpace)
		tail := text[len(p.spokenPrefix):]
		if len(tail) > 4096 || ttsMarkup.MatchString(tail) || llm.ValidateAnswer(tail) != nil {
			stopped = true
			return
		}
		cut := len(tail)
		if !done {
			slow := time.Since(firstText) >= firstSpeechBudget
			cut = sentenceCut(tail, chunks == 0, slow)
			if cut <= 0 {
				return
			}
			// A word split needs lookahead. At an SSE boundary even a
			// Cyrillic dot could still be part of a URL.
			if strings.TrimSpace(tail[cut:]) == "" && !canSpeakBoundary(tail[:cut], slow) {
				return
			}
		}
		part := strings.TrimSpace(tail[:cut])
		if part == "" {
			return
		}
		if speechText(part) != part {
			stopped = true
			return
		}
		stopProgress()
		if !n.startSpeechPart(p, text[:len(p.spokenPrefix)+cut], part) {
			return
		}
		chunks++
		slog.Info("native_stream_chunk", "request", requestTag(p.id), "part", chunks, "elapsed_ms", time.Since(p.streamStart).Milliseconds(), "chars", utf8.RuneCountInString(part))
	}

	ctx := llm.WithTextDelta(llm.WithTraceTag(p.ctx, requestTag(p.id)), func(delta string) {
		mu.Lock()
		defer mu.Unlock()
		if stopped || delta == "" || p.ctx.Err() != nil {
			return
		}
		if buf.Len()+len(delta) > 32<<10 || chunks >= 16 || strings.ContainsAny(delta, "<>{}[]`｜") {
			stopped = true
			return
		}
		buf.WriteString(delta)
		if timer == nil && strings.TrimSpace(delta) != "" {
			firstText = time.Now()
			slog.Info("native_stream_first_text", "request", requestTag(p.id), "elapsed_ms", firstText.Sub(p.streamStart).Milliseconds())
			timer = time.AfterFunc(firstSpeechBudget, func() {
				mu.Lock()
				defer mu.Unlock()
				if chunks == 0 {
					send(false)
				}
			})
		}
		send(false)
	})
	ctx = llm.WithTextDone(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		send(true)
	})
	ctx = llm.WithResponseTelemetry(ctx, func(m llm.ResponseTelemetry) {
		slog.Info("native_stream_usage", "request", requestTag(p.id), "input_tokens", m.InputTokens, "cached_tokens", m.CachedTokens, "cache_reported", m.CacheReported, "cache_write_tokens", m.CacheWriteTokens, "cache_write_reported", m.CacheWriteReported)
	})
	return ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
	}
}

func (n *Native) startSpeechPart(p *nativeRequest, prefix, part string) bool {
	n.mu.Lock()
	if p.ctx.Err() != nil || n.listenTurn != p || p.canceled || p.soundRequest != nil {
		n.mu.Unlock()
		return false
	}
	first := !p.streaming
	if first {
		p.local = true
		p.streaming = true
		p.responseID = newID()
		p.listenOnStreamStart = p.speech == nil || n.voice.Mode != VoiceCloud
	} else {
		select {
		case <-p.progressAudioDone:
		default:
			n.mu.Unlock()
			return false
		}
		if p.earlyAudio {
			delete(n.tts, p.ttsID)
		}
	}
	p.earlyAudio = true
	p.progressAudioDone = make(chan struct{})
	p.ttsID = newID()
	n.tts[p.ttsID] = p
	p.spokenPrefix = prefix
	done := p.progressAudioDone
	n.mu.Unlock()
	if first {
		var err error
		if p.gated {
			err = n.sendCancel(p.ctx, p.id)
		} else if p.speech == nil {
			err = n.ack(p)
		}
		if err != nil || n.sendDeferredStart(p) != nil || n.deferredPart(p, "", "", false) != nil {
			p.cancel()
			return false
		}
	}
	if err := n.synthesize(p, part); err != nil {
		p.cancel()
		return false
	}
	// Do not leave finishDeferred blocked until request expiry if synthesis
	// stalls. Never replay a chunk whose delivery may already have begun.
	n.wg.Go(func() {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-p.ctx.Done():
		case <-timer.C:
			n.mu.Lock()
			select {
			case <-done:
				n.mu.Unlock()
				return
			default:
			}
			if p.progressAudioDone == done && p.earlyAudio {
				slog.Warn("native_stream_timeout", "request", requestTag(p.id))
				p.cancel()
				n.abortListenLocked(p)
			}
			n.mu.Unlock()
		}
	})
	return true
}

var commonAbbrevs = map[string]bool{
	"г": true, "т": true, "д": true, "е": true, "см": true, "руб": true,
	"тыс": true, "млн": true, "млрд": true, "ул": true, "кв": true,
	"проф": true, "им": true, "др": true, "пр": true, "стр": true,
	"рис": true, "в": true, "вв": true, "н": true, "э": true,
	"mr": true, "mrs": true, "ms": true, "dr": true, "st": true,
}

// danglingClauseWords are short prepositions/conjunctions where a mid-sentence
// word-boundary split would break natural Russian prosody.
var danglingClauseWords = map[string]bool{
	"в": true, "во": true, "на": true, "с": true, "со": true, "к": true, "ко": true,
	"о": true, "об": true, "обо": true, "у": true, "и": true, "а": true, "но": true,
	"не": true, "ни": true, "по": true, "из": true, "за": true, "от": true, "до": true,
	"для": true, "при": true, "под": true, "над": true, "без": true, "про": true,
	"или": true, "что": true, "как": true, "это": true, "чтобы": true, "чтоб": true,
	"если": true, "когда": true, "где": true, "ли": true, "же": true, "бы": true,
	"через": true, "между": true, "перед": true, "после": true, "около": true,
}

func canSpeakBoundary(part string, slow bool) bool {
	if strings.HasSuffix(part, "\n") {
		return true
	}
	end := strings.TrimSpace(part)
	last, size := utf8.DecodeLastRuneInString(end)
	switch last {
	case '!', '?', '…':
		return true
	case '.':
		return slow && isSafeCyrillicSentenceDot(end, len(end)-size)
	case ',', ';', ':', '—':
		return slow && !isPrecededByDigit(end, len(end)-size)
	}
	return false
}

func sentenceCut(s string, isFirst, slow bool) int {
	minRunes, clauseMin, wordMin := 36, 36, 96
	if isFirst {
		minRunes = 8
		if slow {
			minRunes, clauseMin, wordMin = 6, 22, 54
		}
	}
	runes := 0
	clauseCut := -1
	wordCut := -1
	parenDepth := 0
	bracketDepth := 0
	boldCount := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		next := i + size
		runes++
		switch r {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '*':
			if next < len(s) && s[next] == '*' {
				boldCount++
				i = next + 1
				runes++
				continue
			}
		}
		balanced := parenDepth == 0 && bracketDepth == 0 && boldCount%2 == 0
		if balanced && runes >= minRunes {
			if r == '\n' {
				return next
			}
			if r == '!' || r == '?' || r == '…' {
				end := next
				for end < len(s) {
					nr, nsize := utf8.DecodeRuneInString(s[end:])
					if nr == '.' || nr == '!' || nr == '?' || nr == '…' || nr == '"' || nr == '»' || nr == ')' {
						end += nsize
						continue
					}
					break
				}
				// Exclamation/question/ellipsis are unambiguous sentence endings even at end-of-buffer.
				if end == len(s) {
					return end
				}
				after, _ := utf8.DecodeRuneInString(s[end:])
				if unicode.IsSpace(after) {
					return end
				}
			}
			if r == '.' {
				end := next
				for end < len(s) {
					nr, nsize := utf8.DecodeRuneInString(s[end:])
					if nr == '.' || nr == '!' || nr == '?' || nr == '…' || nr == '"' || nr == '»' || nr == ')' {
						end += nsize
						continue
					}
					break
				}
				if end < len(s) {
					after, _ := utf8.DecodeRuneInString(s[end:])
					if unicode.IsSpace(after) && !isDotFalseBoundary(s, i) {
						return end
					}
				} else if isFirst && balanced && clauseCut < 0 && isSafeCyrillicSentenceDot(s, i) {
					// Check the final word before considering a trailing dot.
					return end
				}
			}
		}
		if isFirst && balanced && runes >= clauseMin && clauseCut < 0 {
			if r == ',' || r == ';' || r == ':' || r == '—' {
				if next < len(s) {
					after, _ := utf8.DecodeRuneInString(s[next:])
					if unicode.IsSpace(after) {
						clauseCut = next
					}
				} else if !isPrecededByDigit(s, i) {
					// Emit clause punctuation immediately at end-of-buffer unless after a digit (e.g. "3,14", "12:30").
					clauseCut = next
				}
			}
		}
		if isFirst && balanced && runes >= wordMin && wordCut < 0 && unicode.IsSpace(r) {
			if !endsWithDanglingWord(s[:i]) && !endsWithBareNumber(s[:i]) {
				wordCut = i
			}
		}
		i = next
	}
	if isFirst && clauseCut > 0 {
		return clauseCut
	}
	if isFirst && wordCut > 0 {
		return wordCut
	}
	return -1
}

func isPrecededByDigit(s string, idx int) bool {
	if idx <= 0 {
		return false
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:idx])
	return unicode.IsDigit(prev)
}

func endsWithBareNumber(prefix string) bool {
	trimmed := strings.TrimRightFunc(prefix, unicode.IsSpace)
	if trimmed == "" {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(trimmed)
	return unicode.IsDigit(last)
}

func isSafeCyrillicSentenceDot(s string, dotIdx int) bool {
	if isDotFalseBoundary(s, dotIdx) {
		return false
	}
	start := dotIdx
	cyrRunes := 0
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:start])
		if !unicode.IsLetter(r) {
			break
		}
		if !unicode.In(r, unicode.Cyrillic) {
			return false
		}
		cyrRunes++
		start -= size
	}
	return cyrRunes >= 3
}

func endsWithDanglingWord(prefix string) bool {
	trimmed := strings.TrimRightFunc(prefix, unicode.IsSpace)
	if trimmed == "" {
		return true
	}
	start := len(trimmed)
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(trimmed[:start])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' {
			break
		}
		start -= size
	}
	word := strings.ToLower(trimmed[start:])
	if word == "" || utf8.RuneCountInString(word) <= 1 {
		return true
	}
	return danglingClauseWords[word]
}

func isDotFalseBoundary(s string, dotIdx int) bool {
	if dotIdx <= 0 {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:dotIdx])
	// Don't split after digits ("1. ", "27.12") or single-letter initials ("А. С.").
	if unicode.IsDigit(prev) {
		return true
	}
	// Extract the word immediately preceding the dot.
	start := dotIdx
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:start])
		if !unicode.IsLetter(r) {
			break
		}
		start -= size
	}
	word := s[start:dotIdx]
	if utf8.RuneCountInString(word) <= 1 {
		return true
	}
	return commonAbbrevs[strings.ToLower(word)]
}
