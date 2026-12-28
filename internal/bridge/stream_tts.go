// Sentence boundaries adapted from klanva's quasar-bridge PR #149 (25466ad).
package bridge

import (
	"context"
	"log/slog"
	"strings"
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

// The SSE reader owns the text buffer. Keep at most one synthesis in flight.
// While audio is being delivered, accumulate subsequent sentences as one
// contiguous prefix. Only the validated final result enters the dialogue.
func (n *Native) speechContext(p *nativeRequest, stopProgress func()) context.Context {
	var buf strings.Builder
	p.streamStart = time.Now()
	chunks := 0
	stopped := false
	return llm.WithTextDelta(p.ctx, func(delta string) {
		if stopped || delta == "" || p.ctx.Err() != nil {
			return
		}
		if buf.Len()+len(delta) > 32<<10 || chunks >= 16 || strings.ContainsAny(delta, "<>{}[]`｜") {
			stopped = true
			return
		}
		buf.WriteString(delta)
		text := strings.TrimLeftFunc(buf.String(), unicode.IsSpace)
		tail := text[len(p.spokenPrefix):]
		// Bound rescanning when a model emits a long unbroken string.
		if len(tail) > 4096 || ttsMarkup.MatchString(tail) || llm.ValidateAnswer(tail) != nil {
			stopped = true
			return
		}
		// Keep a lookahead word. A boundary at the end of a delta could be a
		// decimal, abbreviation or the very end of the answer.
		minRunes := 36
		if chunks == 0 {
			minRunes = 12
		}
		cut := findSentenceCut(tail, minRunes, chunks == 0)
		if cut <= 0 || strings.TrimSpace(tail[cut:]) == "" {
			return
		}
		part := strings.TrimSpace(tail[:cut])
		if part == "" || speechText(part) != part {
			stopped = true
			return
		}
		stopProgress()
		if !n.startSpeechPart(p, text[:len(p.spokenPrefix)+cut], part) {
			return
		}
		chunks++
		slog.Info("native_stream_chunk", "request", requestTag(p.id), "part", chunks, "elapsed_ms", time.Since(p.streamStart).Milliseconds(), "chars", utf8.RuneCountInString(part))
	})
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

const firstClauseMinRunes = 36
const firstWordFallbackRunes = 96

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

func findSentenceCut(s string, minRunes int, isFirst bool) int {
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
		if runes >= minRunes {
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
					// A >=3-letter Cyrillic word followed by '.' cannot be a domain, decimal, or initial.
					return end
				}
			}
		}
		if isFirst && balanced && runes >= firstClauseMinRunes && clauseCut < 0 {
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
		if isFirst && balanced && runes >= firstWordFallbackRunes && wordCut < 0 && unicode.IsSpace(r) {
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
