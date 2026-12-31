package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const maxStreamBytes = 2 << 20

// ResponseTelemetry captures per-turn token, prompt-cache, and hosted web_search
// telemetry extracted from OpenAI Responses SSE frames.
type ResponseTelemetry struct {
	InputTokens        int
	CachedTokens       int
	CacheReported      bool
	CacheWriteTokens   int
	CacheWriteReported bool
	WebSearchCalls     int
	WebSearchMS        int64
}

type textDeltaKey struct{}
type textDoneKey struct{}
type webSearchStartKey struct{}
type responseTelemetryKey struct{}

// WithTextDelta registers an optional streaming callback invoked as output_text
// deltas arrive over SSE. Used by sentence-streaming TTS to start speech early.
func WithTextDelta(ctx context.Context, fn func(string)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, textDeltaKey{}, fn)
}

func textDeltaFromContext(ctx context.Context) func(string) {
	fn, _ := ctx.Value(textDeltaKey{}).(func(string))
	return fn
}

// WithTextDone registers an optional callback invoked on response.output_text.done
// so streaming TTS can flush the final sentence without waiting for response.completed.
func WithTextDone(ctx context.Context, fn func()) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, textDoneKey{}, fn)
}

func textDoneFromContext(ctx context.Context) func() {
	fn, _ := ctx.Value(textDoneKey{}).(func())
	return fn
}

// WithWebSearchStart registers an optional callback invoked once when OpenAI
// begins executing a hosted web_search call during SSE streaming.
func WithWebSearchStart(ctx context.Context, fn func()) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, webSearchStartKey{}, fn)
}

func webSearchStartFromContext(ctx context.Context) func() {
	fn, _ := ctx.Value(webSearchStartKey{}).(func())
	return fn
}

// WithResponseTelemetry registers an optional callback invoked on response.completed
// with token usage, prompt-cache hits, and hosted web_search telemetry.
func WithResponseTelemetry(ctx context.Context, fn func(ResponseTelemetry)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, responseTelemetryKey{}, fn)
}

func responseTelemetryFromContext(ctx context.Context) func(ResponseTelemetry) {
	fn, _ := ctx.Value(responseTelemetryKey{}).(func(ResponseTelemetry))
	return fn
}

// WithoutSpeech prevents a private or tool-backed response from being spoken
// before the whole answer and its directives have been checked.
func WithoutSpeech(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, textDoneKey{}, (func())(nil))
	return context.WithValue(ctx, textDeltaKey{}, (func(string))(nil))
}

// readResponseStream releases output only after the terminal response. Some
// providers omit its output array, so retain completed items, never deltas.
func readResponseStream(body io.Reader) ([]byte, error) {
	return readResponseStreamWithCallbacks(body, nil, nil)
}

func readResponseStreamWithDelta(body io.Reader, onDelta func(string)) ([]byte, error) {
	return readResponseStreamWithCallbacks(body, onDelta, nil)
}

var (
	sseDoneMarker   = []byte("[DONE]")
	sseUTF8BOM      = []byte("\xef\xbb\xbf")
	sseDataPrefix   = []byte("data:")
	sseDeltaNeedle  = []byte(`"response.output_text.delta"`)
	sseDoneNeedle   = []byte(`"response.output_text.done"`)
	sseHeavyNeedles = [][]byte{
		[]byte(`"response.completed"`),
		[]byte(`"response.output_item.added"`),
		[]byte(`"response.output_item.done"`),
		[]byte(`"response.failed"`),
		[]byte(`"response.incomplete"`),
		[]byte(`"error"`),
	}
)

// extractSSEDeltaFast scans a JSON object with a reusable jsontext.Decoder without reflection,
// verifying full JSON syntax and returning (eventType, delta, ok).
func extractSSEDeltaFast(dec *jsontext.Decoder, br *bytes.Reader, payload []byte) (eventType string, delta string, ok bool) {
	br.Reset(payload)
	dec.Reset(br)
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return "", "", false
	}
	for dec.PeekKind() != '}' {
		kTok, err := dec.ReadToken()
		if err != nil || kTok.Kind() != '"' {
			return "", "", false
		}
		key := kTok.String()
		switch key {
		case "type":
			vTok, err := dec.ReadToken()
			if err != nil || vTok.Kind() != '"' {
				return "", "", false
			}
			eventType = vTok.String()
		case "delta":
			if dec.PeekKind() == '"' {
				vTok, err := dec.ReadToken()
				if err != nil {
					return "", "", false
				}
				delta = vTok.String()
			} else if err := dec.SkipValue(); err != nil {
				return "", "", false
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return "", "", false
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil { // closing '}'
		return "", "", false
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return "", "", false
	}
	return eventType, delta, eventType != ""
}

func isHeavySSEEvent(payload []byte) bool {
	for _, needle := range sseHeavyNeedles {
		if bytes.Contains(payload, needle) {
			return true
		}
	}
	return false
}

type streamHooks struct {
	onDelta          func(string)
	onDone           func()
	onWebSearchStart func()
	onTelemetry      func(ResponseTelemetry)
}

func readResponseStreamWithCallbacks(body io.Reader, onDelta func(string), onDone func()) ([]byte, error) {
	return readResponseStreamWithHooks(body, streamHooks{onDelta: onDelta, onDone: onDone})
}

func readResponseStreamWithHooks(body io.Reader, hooks streamHooks) ([]byte, error) {
	limited := &io.LimitedReader{R: body, N: maxStreamBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 4096), maxStreamBytes+1)
	var data bytes.Buffer
	var sseReader bytes.Reader
	sseDec := jsontext.NewDecoder(&sseReader)
	items := make(map[int]jsontext.Value)
	first := true
	var (
		wsNotified    bool
		wsFirstStart  time.Time
		wsActiveStart time.Time
		wsElapsed     time.Duration
		wsCalls       int
		wsItemCalls   int
	)
	recordWebSearchStart := func() {
		now := time.Now()
		if wsFirstStart.IsZero() {
			wsFirstStart = now
		}
		if wsActiveStart.IsZero() {
			wsActiveStart = now
		}
		if !wsNotified {
			wsNotified = true
			if hooks.onWebSearchStart != nil {
				hooks.onWebSearchStart()
			}
		}
	}
	recordWebSearchCompleted := func() {
		wsCalls++
		if !wsActiveStart.IsZero() {
			wsElapsed += time.Since(wsActiveStart)
			wsActiveStart = time.Time{}
		}
	}
	// Status messages and function arguments never belong to the spoken reply.
	allowSpeech := true
	consume := func() ([]byte, error) {
		if data.Len() == 0 {
			return nil, nil
		}
		payload := data.Bytes()
		if bytes.Equal(payload, sseDoneMarker) {
			data.Reset()
			return nil, errors.New("LLM response stream not completed")
		}
		// Zero-reflection fast path for the 95%+ high-frequency SSE events
		// (deltas, output_text.done, web_search lifecycle, and progress frames).
		if bytes.Contains(payload, sseDeltaNeedle) {
			evType, delta, ok := extractSSEDeltaFast(sseDec, &sseReader, payload)
			if !ok {
				data.Reset()
				return nil, errors.New("invalid LLM response stream")
			}
			if evType == "response.output_text.delta" {
				data.Reset()
				if allowSpeech && hooks.onDelta != nil && delta != "" {
					hooks.onDelta(delta)
				}
				return nil, nil
			}
		} else if bytes.Contains(payload, sseDoneNeedle) {
			evType, _, ok := extractSSEDeltaFast(sseDec, &sseReader, payload)
			if !ok {
				data.Reset()
				return nil, errors.New("invalid LLM response stream")
			}
			if evType == "response.output_text.done" {
				data.Reset()
				if allowSpeech && hooks.onDone != nil {
					hooks.onDone()
				}
				return nil, nil
			}
		} else if !isHeavySSEEvent(payload) {
			evType, _, ok := extractSSEDeltaFast(sseDec, &sseReader, payload)
			if !ok {
				data.Reset()
				return nil, errors.New("invalid LLM response stream")
			}
			switch evType {
			case "response.web_search_call.in_progress", "response.web_search_call.searching":
				data.Reset()
				recordWebSearchStart()
				return nil, nil
			case "response.web_search_call.completed":
				data.Reset()
				recordWebSearchCompleted()
				return nil, nil
			case "response.output_text.delta", "response.output_text.done", "response.output_item.added", "response.output_item.done", "response.completed", "response.failed", "error", "response.incomplete":
				// Fall through to full handler below.
			default:
				data.Reset()
				return nil, nil
			}
		}
		var event struct {
			Type        string         `json:"type"`
			Response    jsontext.Value `json:"response"`
			OutputIndex *int           `json:"output_index"`
			Item        jsontext.Value `json:"item"`
			Delta       string         `json:"delta"`
		}
		err := json.Unmarshal(payload, &event)
		if err != nil || event.Type == "" {
			data.Reset()
			return nil, errors.New("invalid LLM response stream")
		}
		switch event.Type {
		case "response.output_text.delta":
			data.Reset()
			if allowSpeech && hooks.onDelta != nil && event.Delta != "" {
				hooks.onDelta(event.Delta)
			}
			return nil, nil
		case "response.output_text.done":
			data.Reset()
			if allowSpeech && hooks.onDone != nil {
				hooks.onDone()
			}
			return nil, nil
		case "response.web_search_call.in_progress", "response.web_search_call.searching":
			data.Reset()
			recordWebSearchStart()
			return nil, nil
		case "response.web_search_call.completed":
			data.Reset()
			recordWebSearchCompleted()
			return nil, nil
		case "response.output_item.added":
			var item struct {
				Type  string `json:"type"`
				Role  string `json:"role"`
				Phase string `json:"phase"`
			}
			allowSpeech = json.Unmarshal(event.Item, &item) == nil && item.Type == "message" && item.Role == "assistant" && (item.Phase == "" || item.Phase == "final_answer")
			data.Reset()
			return nil, nil
		case "response.output_item.done":
			itemCopy := bytes.Clone(event.Item)
			data.Reset()
			var item struct {
				Type string `json:"type"`
			}
			if event.OutputIndex == nil || *event.OutputIndex < 0 || json.Unmarshal(itemCopy, &item) != nil || item.Type == "" {
				return nil, errors.New("invalid LLM response stream")
			}
			if _, duplicate := items[*event.OutputIndex]; duplicate {
				return nil, errors.New("invalid LLM response stream")
			}
			if item.Type == "web_search_call" {
				wsItemCalls++
			}
			items[*event.OutputIndex] = itemCopy
			return nil, nil
		case "response.completed":
			respCopy := bytes.Clone(event.Response)
			data.Reset()
			if len(respCopy) == 0 || string(respCopy) == "null" {
				return nil, errors.New("invalid LLM response stream")
			}
			emitTelemetry := func(finalResp []byte) {
				if hooks.onTelemetry == nil {
					return
				}
				var meta struct {
					Usage struct {
						InputTokens        int `json:"input_tokens"`
						InputTokensDetails struct {
							CachedTokens     *int `json:"cached_tokens"`
							CacheWriteTokens *int `json:"cache_write_tokens"`
						} `json:"input_tokens_details"`
					} `json:"usage"`
					Output []struct {
						Type string `json:"type"`
					} `json:"output"`
				}
				_ = json.Unmarshal(finalResp, &meta)
				calls := wsCalls
				if calls == 0 {
					if wsItemCalls > 0 {
						calls = wsItemCalls
					} else {
						for _, out := range meta.Output {
							if out.Type == "web_search_call" {
								calls++
							}
						}
					}
					if calls == 0 && !wsFirstStart.IsZero() {
						calls = 1
					}
				}
				elapsed := wsElapsed
				if !wsActiveStart.IsZero() {
					elapsed += time.Since(wsActiveStart)
				} else if elapsed == 0 && !wsFirstStart.IsZero() {
					elapsed = time.Since(wsFirstStart)
				}
				details := meta.Usage.InputTokensDetails
				m := ResponseTelemetry{
					InputTokens:        meta.Usage.InputTokens,
					CacheReported:      details.CachedTokens != nil,
					CacheWriteReported: details.CacheWriteTokens != nil,
					WebSearchCalls:     calls,
					WebSearchMS:        elapsed.Milliseconds(),
				}
				if details.CachedTokens != nil {
					m.CachedTokens = *details.CachedTokens
				}
				if details.CacheWriteTokens != nil {
					m.CacheWriteTokens = *details.CacheWriteTokens
				}
				hooks.onTelemetry(m)
			}
			if len(items) > 0 {
				var response map[string]jsontext.Value
				var output []jsontext.Value
				if json.Unmarshal(respCopy, &response) != nil {
					return nil, errors.New("invalid LLM response stream")
				}
				if raw, ok := response["output"]; ok && json.Unmarshal(raw, &output) != nil {
					return nil, errors.New("invalid LLM response stream")
				}
				if len(output) == 0 {
					// Allocate by item count, never by an untrusted output index.
					output = make([]jsontext.Value, len(items))
					for index, item := range items {
						if index >= len(output) {
							return nil, errors.New("invalid LLM response stream")
						}
						output[index] = item
					}
					var err error
					response["output"], err = json.Marshal(output)
					if err != nil {
						return nil, errors.New("invalid LLM response stream")
					}
					merged, err := json.Marshal(response)
					if err != nil {
						return nil, errors.New("invalid LLM response stream")
					}
					emitTelemetry(merged)
					return merged, nil
				}
			}
			emitTelemetry(respCopy)
			return respCopy, nil
		case "response.failed", "error":
			coded := chatGPTErrorCode(payload)
			data.Reset()
			if coded != nil {
				return nil, coded
			}
			return nil, errors.New("LLM response failed")
		case "response.incomplete":
			data.Reset()
			return nil, errors.New("LLM response incomplete")
		default:
			data.Reset()
			return nil, nil
		}
	}
	for scanner.Scan() {
		if limited.N <= 0 {
			return nil, errors.New("LLM response exceeded size limit")
		}
		line := scanner.Bytes()
		if first {
			line = bytes.TrimPrefix(line, sseUTF8BOM)
			first = false
		}
		if len(line) == 0 {
			if response, err := consume(); response != nil || err != nil {
				return response, err
			}
			continue
		}
		if !bytes.HasPrefix(line, sseDataPrefix) {
			continue
		}
		value := line[len(sseDataPrefix):]
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		if data.Len() > 0 {
			data.WriteByte('\n')
		}
		data.Write(value)
	}
	if limited.N <= 0 {
		return nil, errors.New("LLM response exceeded size limit")
	}
	if scanner.Err() != nil {
		return nil, errors.New("cannot read LLM response stream")
	}
	if response, err := consume(); response != nil || err != nil {
		return response, err
	}
	return nil, errors.New("LLM response stream not completed")
}

// Only documented error codes are surfaced; upstream messages may contain
// request data or account details and are deliberately discarded.
func chatGPTErrorCode(data []byte) error {
	type codedError struct {
		Code string `json:"code"`
	}
	var envelope struct {
		Code     string     `json:"code"`
		Error    codedError `json:"error"`
		Response struct {
			Error codedError `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return nil
	}
	code := envelope.Error.Code
	if code == "" {
		code = envelope.Response.Error.Code
	}
	if code == "" {
		code = envelope.Code
	}
	switch code {
	case "subscription_sharing_usage_limit_exceeded":
		return errors.New("ChatGPT usage limit reached; review https://chatgpt.com/settings/usage")
	case "subscription_sharing_user_not_eligible":
		return errors.New("ChatGPT plan usage is unavailable for this account or workspace")
	case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		return errors.New("ChatGPT usage is temporarily unavailable; retry later")
	case "subscription_sharing_unsupported_capability":
		return errors.New("ChatGPT rejected an unsupported model, input or tool")
	case "subscription_sharing_route_not_supported":
		return errors.New("ChatGPT plan usage does not support this API route")
	case "subscription_sharing_invalid_user":
		return errors.New("ChatGPT authentication rejected; sign in again")
	case "chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context":
		return errors.New("ChatGPT plan permission does not authorize this operation")
	default:
		return nil
	}
}

func chatGPTHTTPError(response *http.Response) error {
	data, err := io.ReadAll(io.LimitReader(response.Body, 16<<10))
	if err == nil {
		if coded := chatGPTErrorCode(data); coded != nil {
			return coded
		}
	}
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return errors.New("ChatGPT authentication rejected; sign in again")
	case http.StatusForbidden:
		return errors.New("ChatGPT plan access denied")
	case http.StatusTooManyRequests:
		return errors.New("ChatGPT usage limit reached; review https://chatgpt.com/settings/usage")
	default:
		return fmt.Errorf("ChatGPT returned HTTP %d", response.StatusCode)
	}
}
