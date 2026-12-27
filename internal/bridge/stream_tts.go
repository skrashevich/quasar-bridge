package bridge

import (
	"context"
	"encoding/binary"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_generate"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

const (
	firstSentenceMinRunes  = 4
	nextSentenceMinRunes   = 18
	firstClauseMinRunes    = 10
	firstWordFallbackRunes = 15
	earlyKeepaliveInterval = 4 * time.Second
	defaultTTSWatchdog     = 2500 * time.Millisecond
)

// Word-boundary regexes for live web-search intent. Using explicit boundaries
// avoids false positives on static words like "процент", "оценка", "центр",
// "реакция", "транзакция", "за счёт", "найди корень", etc.
var (
	reWebSearchExplicit = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:поищ\p{L}*|погугл\p{L}*|загугл\p{L}*|гугл\p{L}*|ресерч\p{L}*|рес[её]рч\p{L}*|исследован\p{L}*|research\p{L}*|web[\s-]*search|google|look\s+up|в интернете|в сети|на сайте|на ютубе|в телеграме|на вики|на озоне|на вайлдберриз|на авито|на яндекс маркете)(?:$|[^\p{L}\p{N}])`)

	reWebSearchStaticVeto = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:` +
		`как (?:работает|устроен\p{L}*|летает|образует\p{L}*|происходит)|` +
		`кто (?:изобр[её]л|написал|открыл|создал|основал)|` +
		`дата (?:рождения|смерти|основания|создания)|` +
		`последн(?:ий|яя|ее|ие) (?:император|царь|король|книга|роман|слово)|` +
		`при скольких градусах|температура (?:кипения|плавления|замерзания)|` +
		`за сч[её]т|` +
		`найд(?:и|ите|ём|ем|и-ка)\s+(?:корень|синоним\p{L}*|антоним\p{L}*|площадь|периметр|производн\p{L}*|рифм\p{L}*|ошибк\p{L}*|значение|сумму|разность|интеграл|гипотенуз\p{L}*)` +
		`)(?:$|[^\p{L}\p{N}])`)

	reWebSearchLive = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:` +
		// Lookup verbs ("найди / проверь / узнай / посмотри / глянь / выясни / пробей / зачекай")
		`найд(?:и|ите|и-ка)|найти|провер(?:ь|ьте|ить)|узна(?:й|йте|ть)|выясн(?:и|ите|ить)|посмотр(?:и|ите|еть)|глян(?:ь|ьте)|пробе(?:й|йте)|зачека(?:й|йте)|чекн(?:и|ите)|подскажи (?:где|как доехать|какой сейчас)|сравни(?:\s+цены)?|есть(?:\s+ли)?\s+так(?:ая|ой|ое|ие)|существует\s+ли|что\s+за\s+модел\p{L}*|` +
		// Temporal / recency
		`сегодня|вчера|завтра|сейчас|нынче|текущ\p{L}*|на этой неделе|в этом месяце|в этом году|на днях|недавно|свеж\p{L}*|актуальн\p{L}*|` +
		// News / live status / releases / outages
		`новост\p{L}*|сводк\p{L}*|что нового|что случилось|что произошло|почему не работает|работает ли|упал\p{L}* ли|лежит ли|сбо[йяе]\p{L}*|заблокировали ли|разблокировали ли|открыт\p{L}* ли|` +
		`выход\p{L}* фильма|вышел ли|вышла ли|вышло ли|уже вышел|когда выйдет|когда выходит|дата выхода|анонс\p{L}*|презентаци\p{L}*|релиз\p{L}*|новинк\p{L}*|новая серия|новая модель|последн(?:ие новости|ий релиз|ее обновление|яя версия|яя модель)|` +
		// Prices / markets / shopping / macro
		`курс\p{L}*|доллар\p{L}*|евро|юан\p{L}*|биткоин\p{L}*|крипт\p{L}*|эфириум\p{L}*|котировк\p{L}*|ключев\p{L}* ставк\p{L}*|ставка цб|инфляци\p{L}*|` +
		`акци(?:я|и|й|ю|ями|ях)|цен(?:а|ы|е|у|ой|ах|ник\p{L}*)|скидк\p{L}*|распродаж\p{L}*|сколько стоит|поч[её]м|где купить|где поесть|куда сходить|` +
		// Weather / traffic / transport / local places
		`погод\p{L}*|прогноз\p{L}*|расписан\p{L}*|электричк\p{L}*|рейс\p{L}*|авиабилет\p{L}*|пробк\p{L}*|афиш\p{L}*|билет\p{L}*|концерт\p{L}*|в прокате|ближайш\p{L}*|` +
		`график работы|режим работы|во сколько откры\p{L}*|во сколько закры\p{L}*|адрес\p{L}* (?:магазина|кафе|ресторана|офиса|аптеки|клиники)|номер телефона|` +
		// Sports / awards / current officeholders
		`матч\p{L}*|турнир\p{L}*|чемпионат\p{L}*|лига чемпионов|выиграл\p{L}*|победил\p{L}*|победител\p{L}*|лауреат\p{L}*|кто на первом месте|кто лидирует|какой сч[её]т|сч[её]т в матче|` +
		`кто (?:сейчас )?(?:президент|мэр|премьер|глава|тренер|чемпион|губернатор|директор)|` +
		`оскар\p{L}*|нобелевск\p{L}*|преми[яию]\p{L}*|номинац\p{L}*|` +
		// Calendar / reviews / ratings / charts
		`праздник\p{L}*|какой (?:сегодня )?день|какое (?:сегодня )?число|отзыв\p{L}*|рейтинг\p{L}*|обзор\p{L}*|итог\p{L}* года|итог\p{L}* в |спотифа\p{L}*|spotify|wrapped|чарт\p{L}*|топ(?:[\s-]\d+|ов\p{L}*)?|самы[ейх]\s+(?:популярн|лучш)\p{L}*|тренд\p{L}*|` +
		// English live triggers
		`today|yesterday|tomorrow|weather|forecast|latest news|breaking news|bitcoin|stock price|who is the president|price of` +
		`)(?:$|[^\p{L}\p{N}])`)

	reYearToken = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(\d{4})(?:$|[^\p{L}\p{N}])`)
)

// needsWebSearch returns true when the query likely requires live/current web data.
// Plain knowledge, explanation, math, translation, and chat queries skip hosted web_search
// overhead for significantly faster TTFT.
func needsWebSearch(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if reWebSearchExplicit.MatchString(trimmed) {
		return true
	}
	if reWebSearchStaticVeto.MatchString(trimmed) {
		return false
	}
	if reWebSearchLive.MatchString(trimmed) {
		return true
	}
	nowYear := time.Now().Year()
	for _, m := range reYearToken.FindAllStringSubmatch(trimmed, -1) {
		if len(m) < 2 {
			continue
		}
		if y, err := strconv.Atoi(m[1]); err == nil && y >= nowYear-1 && y <= nowYear+1 {
			return true
		}
	}
	return false
}

var commonAbbrevs = map[string]bool{
	"г": true, "т": true, "д": true, "е": true, "см": true, "руб": true,
	"тыс": true, "млн": true, "млрд": true, "ул": true, "кв": true,
	"проф": true, "им": true, "др": true, "пр": true, "стр": true,
	"рис": true, "в": true, "вв": true, "н": true, "э": true,
	"mr": true, "mrs": true, "ms": true, "dr": true, "st": true,
}

// sentenceSplitter accumulates streaming LLM deltas and emits complete sentences
// suitable for immediate Yandex TTS synthesis.
type sentenceSplitter struct {
	mu      sync.Mutex
	buf     string
	emitted int
	aborted bool
}

// hasStreamingAbortMarkup detects actual SSML (<speaker) or LLM service markup
// (<|, </, fullwidth ｜) without aborting on ordinary math/comparison "<" or "|".
func hasStreamingAbortMarkup(s string) bool {
	if strings.Contains(s, "<|") || strings.Contains(s, "</") || strings.Contains(s, "｜") {
		return true
	}
	if strings.Contains(strings.ToLower(s), "<speaker") {
		return true
	}
	return false
}

// Feed appends a delta and returns any complete sentences ready for TTS.
// If SSML or service markup appears:
//   - before any sentence was emitted: aborts early streaming cleanly (returns nil);
//   - after >=1 sentence was emitted: stops splitting early chunks but retains all
//     remaining text in buf so Flush() returns the complete unsent suffix without truncation.
func (s *sentenceSplitter) Feed(delta string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if delta == "" {
		return nil
	}
	if s.aborted {
		if s.emitted > 0 {
			s.buf += delta
		}
		return nil
	}
	// Check both the incoming delta and the joined boundary (e.g. "<" + "speaker").
	tailStart := max(0, len(s.buf)-10)
	if hasStreamingAbortMarkup(s.buf[tailStart:] + delta) {
		s.aborted = true
		if s.emitted > 0 {
			s.buf += delta
		}
		return nil
	}
	s.buf += delta
	var ready []string
	for {
		minRunes := nextSentenceMinRunes
		if s.emitted == 0 {
			minRunes = firstSentenceMinRunes
		}
		idx := findSentenceCut(s.buf, minRunes, s.emitted == 0)
		if idx <= 0 {
			break
		}
		chunk := strings.TrimSpace(s.buf[:idx])
		s.buf = strings.TrimLeftFunc(s.buf[idx:], unicode.IsSpace)
		if chunk != "" {
			s.emitted++
			ready = append(ready, chunk)
		}
	}
	return ready
}

// Flush returns any remaining buffered text and marks the splitter done.
func (s *sentenceSplitter) Flush() (remaining string, emittedCount int, aborted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rem := strings.TrimSpace(s.buf)
	s.buf = ""
	return rem, s.emitted, s.aborted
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

// sendTtsGenerate sends a TtsGenerate event directly without touching n.mu.
func (n *Native) sendTtsGenerate(ctx context.Context, ttsID, text string, whisper bool) error {
	if whisper {
		text = `<speaker is_whisper="true">` + text
	}
	t := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: ttsID},
		Event: &client.TClientMessage_TEvent_TtsGenerate{TtsGenerate: &tts.TTtsGenerate{
			Text: new(text), Lang: new("ru-RU"), Format: new("audio/opus"),
		}},
	}}}
	b, err := (wire.Frame{Client: t, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.up(ctx, websocket.MessageBinary, b)
}

func (n *Native) ttsWatchdog() time.Duration {
	if n.ttsWatchdogTimeout > 0 {
		return n.ttsWatchdogTimeout
	}
	return defaultTTSWatchdog
}

// armTTSWatchdog monitors an active TtsGenerate for TtsSpeak arrival; if Yandex
// UniProxy stalls silently beyond the watchdog timeout, cancels the stale ID
// and retries once with a fresh ttsID so the speaker never hangs silently.
func (n *Native) armTTSWatchdog(p *nativeRequest, ttsID, text string, whisper bool) {
	timeout := n.ttsWatchdog()
	if timeout <= 0 || ttsID == "" || strings.TrimSpace(text) == "" {
		return
	}
	n.wg.Go(func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-p.ctx.Done():
			return
		case <-timer.C:
		}
		n.mu.Lock()
		if p.canceled || p.ctx.Err() != nil || p.ttsID != ttsID || p.ttsSpeakID == ttsID || p.ttsRetriedID == ttsID {
			n.mu.Unlock()
			return
		}
		delete(n.tts, ttsID)
		retryID := newID()
		p.ttsID = retryID
		p.ttsRetriedID = retryID
		if p.cueCaptureID == ttsID {
			p.cueCaptureID = retryID
		}
		n.tts[retryID] = p
		n.mu.Unlock()

		slog.Warn("native_tts_watchdog_retry", "request", requestTag(p.id), "timeout_ms", timeout.Milliseconds())
		_ = n.sendCancel(p.ctx, ttsID)
		if err := n.sendTtsGenerate(p.ctx, retryID, text, whisper); err != nil {
			p.cancel()
		}
	})
}

// abortOpenStream cleanly closes an opened IsStreaming response (e.g. if the
// first TtsGenerate fails after sendDeferredStart) so Station does not stay
// stuck holding DIALOG_CHANNEL / music ducking until its internal timeout.
func (n *Native) abortOpenStream(p *nativeRequest) {
	_ = n.deferredPart(p, "", "", true)
	n.mu.Lock()
	n.abortListenLocked(p)
	n.mu.Unlock()
}

// waitWhisperReady waits for parallel acoustic whisper detection if active.
// On real turns whisper finishes while the user speaks or while LLM thinks (0ms wait);
// a 250ms ceiling prevents false misses under heavy CPU load or -race testing.
func (n *Native) waitWhisperReady(p *nativeRequest) {
	n.mu.Lock()
	done := p.whisperDone
	n.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-p.ctx.Done():
	case <-time.After(250 * time.Millisecond):
	}
}

func (p *nativeRequest) clearNextTTS(n *Native, id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if p.nextTTSID != id {
		return
	}
	delete(n.tts, id)
	if p.nextTTSStream != 0 {
		delete(n.streams, p.nextTTSStream)
	}
	p.nextTTSID = ""
	p.nextTTSStream = 0
	p.nextTTSBuf = nil
	p.nextTTSBytes = 0
	p.nextTTSReady = false
	p.nextTTSClosed = false
}

// keepaliveEarlyStream sends periodic empty DeferredAliceResponse heartbeats
// while an early-streamed LLM turn is still generating so maind never hits
// its per-turn timeout on long multi-paragraph answers.
func (n *Native) keepaliveEarlyStream(p *nativeRequest) {
	n.wg.Go(func() {
		ticker := time.NewTicker(earlyKeepaliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				n.mu.Lock()
				done := p.canceled || p.llmFinished || !p.earlyStream
				n.mu.Unlock()
				if done {
					return
				}
				if err := n.deferredPart(p, "", "", false); err != nil {
					return
				}
			}
		}
	})
}

// enqueueStreamSpeech dispatches or queues a completed LLM sentence for immediate TTS playback.
// Never blocks the caller (OpenAI SSE reader) on WebSocket I/O or progressAudioDone.
func (n *Native) enqueueStreamSpeech(p *nativeRequest, rawChunk string) {
	chunk := strings.TrimSpace(speechText(rawChunk))
	if chunk == "" || strings.Contains(chunk, "<speaker") {
		return
	}
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || p.soundRequest != nil {
		n.mu.Unlock()
		return
	}
	if !p.streaming {
		p.local = true
		p.streaming = true
		p.earlyStream = true
		p.responseID = newID()
		ttsID := newID()
		p.ttsID = ttsID
		p.ttsInFlight = true
		ready := make(chan struct{})
		p.streamReady = ready
		n.tts[ttsID] = p
		gated := p.gated
		n.mu.Unlock()

		n.wg.Go(func() {
			if gated {
				if n.sendCancel(p.ctx, p.id) != nil {
					close(ready)
					p.cancel()
					return
				}
			} else {
				if n.ack(p) != nil {
					close(ready)
					p.cancel()
					return
				}
			}
			if n.sendDeferredStart(p) != nil {
				close(ready)
				p.cancel()
				return
			}
			if n.deferredPart(p, "", "", false) != nil {
				close(ready)
				n.abortOpenStream(p)
				p.cancel()
				return
			}
			close(ready)
			n.keepaliveEarlyStream(p)
			n.waitWhisperReady(p)
			n.mu.Lock()
			canceled := p.canceled || p.ctx.Err() != nil
			whisper := p.inputWhisper
			n.mu.Unlock()
			if canceled {
				return
			}
			slog.Info("native_stream_tts_started", "request", requestTag(p.id), "chunk_bytes", len(chunk))
			if err := n.sendTtsGenerate(p.ctx, ttsID, chunk, whisper); err != nil {
				n.abortOpenStream(p)
				p.cancel()
				return
			}
			n.armTTSWatchdog(p, ttsID, chunk, whisper)
		})
		return
	}
	if !p.earlyStream {
		// Progress primer already opened the deferred stream; queue chunk and
		// hand off once progressAudioDone closes without blocking SSE reading.
		p.earlyStream = true
		p.ttsQueue = append(p.ttsQueue, chunk)
		doneCh := p.progressAudioDone
		n.mu.Unlock()
		n.wg.Go(func() {
			if doneCh != nil {
				select {
				case <-doneCh:
				case <-p.ctx.Done():
					return
				}
			}
			n.mu.Lock()
			if p.canceled || p.ctx.Err() != nil || p.ttsInFlight || len(p.ttsQueue) == 0 {
				n.mu.Unlock()
				return
			}
			merged := strings.Join(p.ttsQueue, " ")
			p.ttsQueue = nil
			ttsID := newID()
			p.ttsID = ttsID
			p.ttsInFlight = true
			n.tts[ttsID] = p
			whisper := p.inputWhisper
			n.mu.Unlock()
			slog.Info("native_stream_tts_attached", "request", requestTag(p.id), "chunk_bytes", len(merged))
			if err := n.sendTtsGenerate(p.ctx, ttsID, merged, whisper); err != nil {
				n.abortOpenStream(p)
				p.cancel()
				return
			}
			n.armTTSWatchdog(p, ttsID, merged, whisper)
		})
		return
	}
	if p.ttsInFlight {
		if p.nextTTSID == "" {
			if p.audioStarted && len(p.ttsQueue) == 0 {
				nextID := newID()
				p.nextTTSID = nextID
				n.tts[nextID] = p
				whisper := p.inputWhisper
				n.mu.Unlock()
				n.wg.Go(func() {
					if err := n.sendTtsGenerate(p.ctx, nextID, chunk, whisper); err != nil {
						p.clearNextTTS(n, nextID)
					}
				})
				return
			}
			if !p.audioStarted {
				p.ttsQueue = append(p.ttsQueue, chunk)
				queuedRunes := 0
				for _, q := range p.ttsQueue {
					queuedRunes += utf8.RuneCountInString(q)
				}
				if queuedRunes >= 45 {
					merged := strings.Join(p.ttsQueue, " ")
					p.ttsQueue = nil
					nextID := newID()
					p.nextTTSID = nextID
					n.tts[nextID] = p
					whisper := p.inputWhisper
					ready := p.streamReady
					n.mu.Unlock()
					n.wg.Go(func() {
						if ready != nil {
							select {
							case <-ready:
							case <-p.ctx.Done():
								return
							}
						}
						if err := n.sendTtsGenerate(p.ctx, nextID, merged, whisper); err != nil {
							p.clearNextTTS(n, nextID)
						}
					})
					return
				}
				n.mu.Unlock()
				return
			}
		}
		p.ttsQueue = append(p.ttsQueue, chunk)
		n.mu.Unlock()
		return
	}
	ttsID := newID()
	p.ttsID = ttsID
	p.ttsInFlight = true
	n.tts[ttsID] = p
	whisper := p.inputWhisper
	ready := p.streamReady
	n.mu.Unlock()
	n.wg.Go(func() {
		if ready != nil {
			select {
			case <-ready:
			case <-p.ctx.Done():
				return
			}
		}
		if err := n.sendTtsGenerate(p.ctx, ttsID, chunk, whisper); err != nil {
			p.cancel()
			return
		}
		n.armTTSWatchdog(p, ttsID, chunk, whisper)
	})
}

// finishEarlyStream finalizes a turn whose first sentence(s) already streamed to TTS.
func (n *Native) finishEarlyStream(p *nativeRequest, text, voice, tail string) error {
	n.mu.Lock()
	ready := p.streamReady
	n.mu.Unlock()
	if ready != nil {
		select {
		case <-ready:
		case <-p.ctx.Done():
			return p.ctx.Err()
		}
	}
	tail = strings.TrimSpace(speechText(tail))
	if err := n.deferredPart(p, text, voice, true); err != nil {
		return err
	}
	n.serverMu.Lock()
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil {
		n.mu.Unlock()
		n.serverMu.Unlock()
		return nil
	}
	p.llmFinished = true
	if tail != "" {
		if p.ttsInFlight {
			if p.nextTTSID == "" {
				var nextText string
				if len(p.ttsQueue) > 0 {
					p.ttsQueue = append(p.ttsQueue, tail)
					nextText = strings.Join(p.ttsQueue, " ")
					p.ttsQueue = nil
				} else {
					nextText = tail
				}
				nextID := newID()
				p.nextTTSID = nextID
				n.tts[nextID] = p
				whisper := p.inputWhisper
				n.mu.Unlock()
				n.serverMu.Unlock()
				n.wg.Go(func() {
					if err := n.sendTtsGenerate(p.ctx, nextID, nextText, whisper); err != nil {
						p.clearNextTTS(n, nextID)
					}
				})
				return nil
			}
			p.ttsQueue = append(p.ttsQueue, tail)
			n.mu.Unlock()
			n.serverMu.Unlock()
			return nil
		}
		if len(p.ttsQueue) > 0 {
			p.ttsQueue = append(p.ttsQueue, tail)
			tail = strings.Join(p.ttsQueue, " ")
			p.ttsQueue = nil
		}
		ttsID := newID()
		p.ttsID = ttsID
		p.ttsInFlight = true
		n.tts[ttsID] = p
		whisper := p.inputWhisper
		n.mu.Unlock()
		n.serverMu.Unlock()
		if err := n.sendTtsGenerate(p.ctx, ttsID, tail, whisper); err != nil {
			return err
		}
		n.armTTSWatchdog(p, ttsID, tail, whisper)
		return nil
	}
	if len(p.ttsQueue) > 0 && p.ttsInFlight && p.nextTTSID == "" {
		merged := strings.Join(p.ttsQueue, " ")
		p.ttsQueue = nil
		nextID := newID()
		p.nextTTSID = nextID
		n.tts[nextID] = p
		whisper := p.inputWhisper
		n.mu.Unlock()
		n.serverMu.Unlock()
		n.wg.Go(func() {
			if err := n.sendTtsGenerate(p.ctx, nextID, merged, whisper); err != nil {
				p.clearNextTTS(n, nextID)
			}
		})
		return nil
	}
	if len(p.ttsQueue) > 0 && !p.ttsInFlight {
		merged := strings.Join(p.ttsQueue, " ")
		p.ttsQueue = nil
		ttsID := newID()
		p.ttsID = ttsID
		p.ttsInFlight = true
		n.tts[ttsID] = p
		whisper := p.inputWhisper
		n.mu.Unlock()
		n.serverMu.Unlock()
		if err := n.sendTtsGenerate(p.ctx, ttsID, merged, whisper); err != nil {
			return err
		}
		n.armTTSWatchdog(p, ttsID, merged, whisper)
		return nil
	}
	if p.ttsInFlight {
		n.mu.Unlock()
		n.serverMu.Unlock()
		return nil
	}
	// All chunks finished playing while LLM was finalizing; close the Ogg stream now.
	if !p.audioStarted {
		if n.listenTurn == p {
			n.disarmListenLocked()
		}
		n.mu.Unlock()
		n.serverMu.Unlock()
		reply.Delivered(p.ctx)
		return nil
	}
	p.audioWaiting = false
	p.audioWaitGen++
	end := p.audio.finish()
	if len(end) == 0 {
		// Previous chunk's StreamControl(Close) already flushed the last audio packet
		// with flags=0; emit a 20ms EOS silence page so Station cleanly ends playback.
		end = p.audio.finishSilence()
	}
	streamID := p.audioStream
	n.mu.Unlock()

	defer n.serverMu.Unlock()
	if err := n.down(p.ctx, websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, streamID), end...)); err != nil {
		return err
	}
	m := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
		MessageId: p.id, StreamId: int64(streamID),
		Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}},
	}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err := n.down(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	n.mu.Lock()
	if n.listenTurn == p {
		n.disarmListenLocked()
	}
	n.mu.Unlock()
	reply.Delivered(p.ctx)
	return nil
}
