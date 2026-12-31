package bridge

import (
	"context"
	"encoding/binary"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	asr "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	recognition "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_speak"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

func TestSentenceSplitterV6ImmediateRussianCutsAndGuards(t *testing.T) {
	// Immediate clause cut on comma/dash without trailing space once >=10 runes.
	var s1 sentenceSplitter
	if got := s1.Feed("Сегодня в Москве,"); !slices.Equal(got, []string{"Сегодня в Москве,"}) {
		t.Fatalf("expected immediate comma cut at EOB, got %q", got)
	}

	// Digit guard: decimal comma "3,14" and time colon "12:30" must NOT split at EOB.
	var s2 sentenceSplitter
	if got := s2.Feed("Примерно 12:"); len(got) != 0 {
		t.Fatalf("digit colon should not split at EOB, got %q", got)
	}
	var s3 sentenceSplitter
	if got := s3.Feed("Пи равно 3,"); len(got) != 0 {
		t.Fatalf("digit comma should not split at EOB, got %q", got)
	}

	// Immediate Cyrillic period cut at EOB for >=3-letter Cyrillic word on first chunk.
	var s4 sentenceSplitter
	if got := s4.Feed("Погода отличная."); !slices.Equal(got, []string{"Погода отличная."}) {
		t.Fatalf("expected immediate Cyrillic dot cut at EOB, got %q", got)
	}
	// Domains and abbreviations must still wait for whitespace.
	var s5 sentenceSplitter
	if got := s5.Feed("Сайт example."); len(got) != 0 {
		t.Fatalf("ASCII domain dot should not cut at EOB, got %q", got)
	}
	var s6 sentenceSplitter
	if got := s6.Feed("В 1995 г."); len(got) != 0 {
		t.Fatalf("abbreviation dot should not cut at EOB, got %q", got)
	}

	// Bare-number tail guard on word fallback: "Сейчас около 15 " must NOT split before "градусов".
	var s7 sentenceSplitter
	if got := s7.Feed("Сейчас около 15 "); len(got) != 0 {
		t.Fatalf("bare number tail should not split, got %q", got)
	}
	if got := s7.Feed("градусов "); !slices.Equal(got, []string{"Сейчас около 15 градусов"}) {
		t.Fatalf("expected clean split after unit word, got %q", got)
	}

	// Unclosed markdown bold / brackets must suppress mid-token word fallback.
	var s8 sentenceSplitter
	if got := s8.Feed("Открой **важную новость "); len(got) != 0 {
		t.Fatalf("unclosed **bold should not split mid-span, got %q", got)
	}
	var s9 sentenceSplitter
	if got := s9.Feed("Подробнее [на сайте "); len(got) != 0 {
		t.Fatalf("unclosed [bracket should not split mid-link, got %q", got)
	}
}

func TestCanonicalSpecKeyAndSpeculativeITNHit(t *testing.T) {
	if got, want := canonicalSpecKey("Ну, сколько стоит айфон шестнадцать, пожалуйста?"), canonicalSpecKey("Сколько стоит айфон 16?"); got != want {
		t.Fatalf("canonicalSpecKey mismatch: %q vs %q", got, want)
	}
	if got, want := canonicalSpecKey("События две тысячи двадцать шесть"), canonicalSpecKey("События 2026"); got != want {
		t.Fatalf("year canonicalSpecKey mismatch: %q vs %q", got, want)
	}
	// Negations must NEVER be stripped as fillers.
	if canonicalSpecKey("не включай свет") == canonicalSpecKey("включай свет") {
		t.Fatal("negation was wrongly stripped by canonicalSpecKey")
	}

	up := make(chan wire.Frame, 32)
	down := make(chan wire.Frame, 64)
	var llmCalls atomic.Int32
	engine := &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
		llmCalls.Add(1)
		if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
			onDelta("Айфон 16 стоит от семидесяти тысяч рублей.")
		}
		if onDone := llm.TextDoneForTest(ctx); onDone != nil {
			onDone()
		}
		return "Айфон 16 стоит от семидесяти тысяч рублей.", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := engine.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, engine)
	defer n.Close()
	n.StreamingTTS = true
	n.SpeculativeASR = true
	n.SpeculativeIdleDelay = 15 * time.Millisecond

	voiceIn := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "spec-itn-req"},
		Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{
			Header:  &request.TAliceRequestProto_THeader{RequestId: new("app-spec-itn")},
			Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}},
		}},
	}}}
	voiceBytes, err := (wire.Frame{Client: voiceIn, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Client(t.Context(), websocket.MessageBinary, voiceBytes); err != nil {
		t.Fatal(err)
	}
	<-up // consume gated VoiceInput

	// Partial 1 uses spoken number + filler.
	partial1 := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-itn-1", RefMessageId: "spec-itn-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(false),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("ну сколько стоит айфон шестнадцать")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial1)); err != nil {
		t.Fatal(err)
	}
	<-down

	// Wait for speculative pre-TTS before EndOfUtt.
	var preTTSID string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" {
			t.Fatalf("expected speculative pre-TTS, got %s", f.Kind())
		}
		preTTSID = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("speculative pre-TTS did not launch")
	}

	// Partial 2 is canonical-equivalent (Yandex ITN switches "шестнадцать" -> "16") — MUST NOT abort!
	partial2 := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-itn-2", RefMessageId: "spec-itn-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(false),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("сколько стоит айфон 16")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(partial2)); err != nil {
		t.Fatal(err)
	}
	<-down

	feedSpeech(t, n, preTTSID, 95, false)

	// Final EndOfUtt has ITN digits + trailing courtesy filler — must count as SPEC HIT (1 LLM call total!).
	finalASR := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "asr-itn-3", RefMessageId: "spec-itn-req"},
		Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: &asr.TAsrResult{
			ResponseCode: new(recognition.EAsrResponseCode_OK),
			EndOfUtt:     new(true),
			Recognition:  []*recognition.TAsrRecognition{{Normalized: new("Сколько стоит айфон 16, пожалуйста?")}},
		}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(finalASR)); err != nil {
		t.Fatal(err)
	}

	var sawSpeak, sawAudio, sawClose bool
	deadline := time.After(2 * time.Second)
	for !(sawSpeak && sawAudio && sawClose) {
		select {
		case f := <-down:
			if f.Server == nil && len(f.Raw) > 4 && binary.BigEndian.Uint32(f.Raw[:4]) == 95 {
				sawAudio = true
			} else if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
				sawSpeak = true
			} else if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for canonical spec hit delivery: speak=%v audio=%v close=%v", sawSpeak, sawAudio, sawClose)
		}
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 LLM call on canonical ITN spec hit, got %d", llmCalls.Load())
	}
}

func TestPreviewRouteDialogueFollowupAndStandaloneAnswerCache(t *testing.T) {
	var calls atomic.Int32
	eng := &Engine{
		AnswerCache: NewAnswerCache(16),
		LLM: completionFunc(func(_ context.Context, _ []llm.Message, _ bool) (string, error) {
			calls.Add(1)
			return "Ответ модели.", nil
		}),
	}
	cfg := DefaultRoutingConfig()
	cfg.DefaultRoute = "yandex"
	if err := eng.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	ctx := dialogue.WithSpeaker(t.Context(), "followup-speaker")
	if _, err := eng.Fallback(ctx, "Столица Японии"); err != nil {
		t.Fatal(err)
	}
	// Follow-up must preview as "llm" via read-only dialogue.View even when defaultRoute is yandex.
	if d := eng.PreviewRoute(ctx, "А подробнее?"); d.Route != "llm" || d.Source != "dialogue_followup" {
		t.Fatalf("expected PreviewRoute followup to route llm/dialogue_followup, got %+v", d)
	}
	// Standalone repeated query during active dialogue window must hit AnswerCache (0 extra LLM calls).
	if res, err := eng.Fallback(ctx, "столица японии?"); err != nil || res.Answer != "Ответ модели." {
		t.Fatalf("standalone repeat during dialogue failed: res=%+v err=%v", res, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected AnswerCache hit on standalone query within dialogue window, got %d calls", calls.Load())
	}
	// Anaphoric/follow-up query must NOT falsely hit AnswerCache.
	if _, err := eng.Fallback(ctx, "А подробнее?"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected follow-up to bypass AnswerCache, got %d calls", calls.Load())
	}
}

func TestWebSearchCueLiveCaptureCachedSpliceAndWhisperSkip(t *testing.T) {
	cueCache := newWebCueCache()

	runTurn := func(t *testing.T, reqID string, whisper bool, expectCached bool) (uint32, []string) {
		t.Helper()
		up := make(chan wire.Frame, 32)
		down := make(chan wire.Frame, 64)
		releaseLLM := make(chan struct{})
		engine := &Engine{LLM: completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
			if onWS := llm.WebSearchStartForTest(ctx); onWS != nil {
				onWS()
			}
			<-releaseLLM
			if onDelta := llm.TextDeltaForTest(ctx); onDelta != nil {
				onDelta("Курс доллара сегодня девяносто рублей.")
			}
			if onDone := llm.TextDoneForTest(ctx); onDone != nil {
				onDone()
			}
			if onTel := llm.ResponseTelemetryForTest(ctx); onTel != nil {
				onTel(llm.ResponseTelemetry{InputTokens: 500, CachedTokens: 320, WebSearchCalls: 1, WebSearchMS: 850})
			}
			return "Курс доллара сегодня девяносто рублей.", nil
		})}
		cfg := DefaultRoutingConfig()
		cfg.Rules = nil
		cfg.DefaultRoute = "llm"
		if err := engine.SetRouting(cfg); err != nil {
			t.Fatal(err)
		}
		n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
			up <- wire.Decode(data, wire.ClientToServer)
			return nil
		}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
			down <- decodeServerFrame(websocket.MessageBinary, data)
			return nil
		}, engine)
		defer n.Close()
		n.StreamingTTS = true
		n.webCues = cueCache
		n.ProgressAfter = 2 * time.Second

		pctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pctx = engine.Prepare(pctx)
		p := &nativeRequest{
			id: reqID,
			request: &request.TAliceRequestProto{
				Header: &request.TAliceRequestProto_THeader{RequestId: new("app-" + reqID)},
			},
			text:         "Какой курс доллара?",
			final:        true,
			ctx:          pctx,
			cancel:       cancel,
			inputWhisper: whisper,
		}
		n.mu.Lock()
		n.requests[p.id] = p
		n.listenTurn = p
		n.mu.Unlock()

		n.maybeResolve(p)

		var ttsTexts []string
		var openedStream uint32

		if whisper {
			// Whisper mode must NOT emit audible cue while searching.
			select {
			case f := <-up:
				if f.Kind() == "TtsGenerate" {
					t.Fatalf("whisper turn unexpectedly sent cue TtsGenerate: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
				}
			case <-time.After(60 * time.Millisecond):
			}
			close(releaseLLM)
			var ansID string
			deadline := time.After(2 * time.Second)
			for ansID == "" {
				select {
				case f := <-up:
					if f.Kind() == "TtsGenerate" {
						ttsTexts = append(ttsTexts, f.Client.GetEvent().GetTtsGenerate().GetText())
						ansID = f.Client.GetEvent().GetHeader().GetMessageId()
					}
				case <-deadline:
					t.Fatal("timed out waiting for whisper answer TtsGenerate")
				}
			}
			feedSpeech(t, n, ansID, 120, false)
			return 120, ttsTexts
		}

		if !expectCached {
			// Cold cache: expect live cue TtsGenerate first, feed Yandex audio -> populates RAM cache.
			var cueID string
			deadline := time.After(2 * time.Second)
			for cueID == "" {
				select {
				case f := <-up:
					if f.Kind() == "TtsGenerate" {
						ttsTexts = append(ttsTexts, f.Client.GetEvent().GetTtsGenerate().GetText())
						cueID = f.Client.GetEvent().GetHeader().GetMessageId()
					}
				case <-deadline:
					t.Fatal("timed out waiting for live web_search cue TtsGenerate")
				}
			}
			feedSpeech(t, n, cueID, 110, false)
			openedStream = 110
		} else {
			// Warm RAM cache: expect TtsSpeak + Ogg audio downstream with ZERO cue TtsGenerate upstream!
			var sawSpeak, sawCueAudio bool
			deadline := time.After(2 * time.Second)
			for !(sawSpeak && sawCueAudio) {
				select {
				case f := <-down:
					if f.Server != nil && f.Server.GetEvent().GetTtsSpeak() != nil {
						sawSpeak = true
						openedStream = uint32(f.Server.GetEvent().GetHeader().GetStreamId())
					} else if f.Server == nil && len(f.Raw) > 4 {
						sawCueAudio = true
					}
				case <-deadline:
					t.Fatalf("timed out waiting for RAM-cached cue: speak=%v audio=%v", sawSpeak, sawCueAudio)
				}
			}
			for len(up) > 0 {
				f := <-up
				if f.Kind() == "TtsGenerate" {
					t.Fatalf("RAM-cached cue must not send upstream TtsGenerate, got %q", f.Client.GetEvent().GetTtsGenerate().GetText())
				}
			}
		}

		// Now release real answer from OpenAI -> must synthesize and splice onto the EXACT same openedStream!
		close(releaseLLM)
		var ansID string
		deadline := time.After(2 * time.Second)
		for ansID == "" {
			select {
			case f := <-up:
				if f.Kind() == "TtsGenerate" {
					ttsTexts = append(ttsTexts, f.Client.GetEvent().GetTtsGenerate().GetText())
					ansID = f.Client.GetEvent().GetHeader().GetMessageId()
				}
			case <-deadline:
				t.Fatal("timed out waiting for real answer TtsGenerate after cue")
			}
		}
		feedSpeech(t, n, ansID, 111, false)

		var splicedOnSameStream, sawEOS, sawClose bool
		deadline = time.After(2 * time.Second)
		for !(splicedOnSameStream && sawEOS && sawClose) {
			select {
			case f := <-down:
				if f.Server == nil && len(f.Raw) > 4 {
					sid := binary.BigEndian.Uint32(f.Raw[:4])
					if sid == openedStream {
						splicedOnSameStream = true
						// Scan all Ogg pages inside the binary frame for EOS flag (0x04).
						for off := 4; off+27 <= len(f.Raw); {
							if string(f.Raw[off:off+4]) != "OggS" {
								break
							}
							if f.Raw[off+5]&4 != 0 {
								sawEOS = true
							}
							segs := int(f.Raw[off+26])
							if off+27+segs > len(f.Raw) {
								break
							}
							sz := 27 + segs
							for _, l := range f.Raw[off+27 : off+27+segs] {
								sz += int(l)
							}
							off += sz
						}
					}
				} else if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
					if uint32(f.Server.GetStreamControl().GetStreamId()) == openedStream {
						sawClose = true
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for spliced final audio on stream %d: spliced=%v eos=%v close=%v canceled=%v llmFinished=%v ttsInFlight=%v ctxErr=%v",
					openedStream, splicedOnSameStream, sawEOS, sawClose, p.canceled, p.llmFinished, p.ttsInFlight, p.ctx.Err())
			}
		}
		return openedStream, ttsTexts
	}

	// Pre-fill all 3 cue texts into cache by warming them or running 3 cold turns, then 4th turn hits cache!
	for i := range webSearchCueTexts {
		_, texts := runTurn(t, "ws-cold-"+string(rune('1'+i)), false, false)
		if len(texts) != 2 || texts[0] != webSearchCueTexts[i] {
			t.Fatalf("cold turn %d expected cue %q + answer, got %q", i, webSearchCueTexts[i], texts)
		}
	}
	// 4th turn rotates back to cue 0 -> MUST hit RAM cache with 0ms WAN cue RTT!
	cachedStream, cachedTexts := runTurn(t, "ws-cached-4", false, true)
	if cachedStream < 0x40000000 {
		t.Fatalf("expected non-colliding high synthetic stream ID, got %d", cachedStream)
	}
	if len(cachedTexts) != 1 || !strings.Contains(cachedTexts[0], "Курс доллара") {
		t.Fatalf("cached turn expected only 1 upstream TtsGenerate (real answer), got %q", cachedTexts)
	}
	// 5th turn with inputWhisper=true -> skips audible cue cleanly.
	_, whisperTexts := runTurn(t, "ws-whisper-5", true, false)
	if len(whisperTexts) != 1 || !strings.Contains(whisperTexts[0], `<speaker is_whisper="true">`) {
		t.Fatalf("whisper turn expected single whispered answer TtsGenerate, got %q", whisperTexts)
	}
}

func TestEarlyNextTTSLookaheadBeforeAudioStarted(t *testing.T) {
	up := make(chan wire.Frame, 16)
	down := make(chan wire.Frame, 32)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, nil)
	defer n.Close()

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{
		id: "early-lookahead",
		request: &request.TAliceRequestProto{
			Header: &request.TAliceRequestProto_THeader{RequestId: new("app-early-lookahead")},
		},
		ctx:    pctx,
		cancel: cancel,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	// Dispatch Chunk 1; do NOT send TtsSpeak yet (p.audioStarted remains false!).
	n.enqueueStreamSpeech(p, "Конечно!")
	var id1 string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" {
			t.Fatalf("expected chunk 1 TtsGenerate, got %s", f.Kind())
		}
		id1 = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("chunk 1 TtsGenerate not sent")
	}

	// Finalize with Chunk 2 tail while Chunk 1 TtsSpeak has NOT arrived yet -> must launch lookahead nextTTSID immediately!
	if err := n.finishEarlyStream(p, "Конечно! Вот подробный ответ.", "Конечно! Вот подробный ответ.", "Вот подробный ответ."); err != nil {
		t.Fatal(err)
	}
	var id2 string
	select {
	case f := <-up:
		if f.Kind() != "TtsGenerate" || f.Client.GetEvent().GetTtsGenerate().GetText() != "Вот подробный ответ." {
			t.Fatalf("expected immediate lookahead TtsGenerate before audioStarted, got %s %q", f.Kind(), f.Client.GetEvent().GetTtsGenerate().GetText())
		}
		id2 = f.Client.GetEvent().GetHeader().GetMessageId()
	case <-time.After(2 * time.Second):
		t.Fatal("lookahead nextTTSID did not launch before audioStarted")
	}

	// Feed Chunk 2 BEFORE Chunk 1 finishes (proving serverFrame buffers lookahead safely).
	feedSpeech(t, n, id2, 132, false)
	feedSpeech(t, n, id1, 131, false)

	var sawClose bool
	deadline := time.After(2 * time.Second)
	for !sawClose {
		select {
		case f := <-down:
			if f.Server != nil && f.Server.GetStreamControl().GetClose() != nil {
				sawClose = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for spliced stream close after early lookahead")
		}
	}
}

func TestTTSWatchdogRetriesStalledTtsGenerateOnce(t *testing.T) {
	up := make(chan wire.Frame, 16)
	down := make(chan wire.Frame, 32)
	n := NewNative(t.Context(), func(_ context.Context, _ websocket.MessageType, data []byte) error {
		up <- wire.Decode(data, wire.ClientToServer)
		return nil
	}, func(_ context.Context, _ websocket.MessageType, data []byte) error {
		down <- decodeServerFrame(websocket.MessageBinary, data)
		return nil
	}, nil)
	defer n.Close()
	n.ttsWatchdogTimeout = 40 * time.Millisecond

	pctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &nativeRequest{
		id: "tts-watchdog",
		request: &request.TAliceRequestProto{
			Header: &request.TAliceRequestProto_THeader{RequestId: new("app-watchdog")},
		},
		ctx:    pctx,
		cancel: cancel,
	}
	n.mu.Lock()
	n.requests[p.id] = p
	n.listenTurn = p
	n.mu.Unlock()

	n.enqueueStreamSpeech(p, "Проверка сторожевого таймера.")
	var firstID, retryID string
	var sawCancel bool
	deadline := time.After(2 * time.Second)
	for retryID == "" {
		select {
		case f := <-up:
			switch f.Kind() {
			case "TtsGenerate":
				id := f.Client.GetEvent().GetHeader().GetMessageId()
				if firstID == "" {
					firstID = id
				} else {
					retryID = id
				}
			case "CancelRequest":
				if f.Client.GetEvent().GetCancelRequest().GetRequestMessageId() == firstID {
					sawCancel = true
				}
			}
		case <-deadline:
			t.Fatalf("watchdog did not retry stalled TtsGenerate: first=%q retry=%q cancel=%v", firstID, retryID, sawCancel)
		}
	}
	if !sawCancel || retryID == firstID {
		t.Fatalf("expected cancel of %q and fresh retryID, got retry=%q cancel=%v", firstID, retryID, sawCancel)
	}
	// Deliver TtsSpeak on retryID -> must disarm any further retry!
	speak := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{
		Header: &header.TEventHeader{MessageId: "speak-retry", RefMessageId: retryID, StreamId: new(int64(140))},
		Event:  &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &tts.TTtsSpeak{Format: "audio/opus"}},
	}}}
	if err := n.Server(t.Context(), websocket.MessageBinary, aa(speak)); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-up:
		if f.Kind() == "TtsGenerate" {
			t.Fatalf("unexpected second retry after TtsSpeak arrived: %q", f.Client.GetEvent().GetTtsGenerate().GetText())
		}
	case <-time.After(100 * time.Millisecond):
	}
}
