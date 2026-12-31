package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"hash/maphash"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type simpleRequestKey struct{}
type traceTagKey struct{}

// WithTraceTag correlates only model HTTP requests, never OAuth or tool traffic.
func WithTraceTag(ctx context.Context, tag string) context.Context {
	return context.WithValue(ctx, traceTagKey{}, tag)
}

func traceGeneration(req *http.Request) *http.Request {
	tag, _ := req.Context().Value(traceTagKey{}).(string)
	if tag == "" {
		return req
	}
	start := time.Now()
	var dnsStart, tlsStart, dnsMS, tlsMS, connMS atomic.Int64
	var reused atomic.Bool
	elapsed := func() int64 { return time.Since(start).Milliseconds() }
	trace := &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { dnsStart.Store(elapsed()) },
		DNSDone:           func(httptrace.DNSDoneInfo) { dnsMS.Store(elapsed() - dnsStart.Load()) },
		TLSHandshakeStart: func() { tlsStart.Store(elapsed()) },
		TLSHandshakeDone:  func(tls.ConnectionState, error) { tlsMS.Store(elapsed() - tlsStart.Load()) },
		GotConn:           func(info httptrace.GotConnInfo) { reused.Store(info.Reused); connMS.Store(elapsed()) },
		GotFirstResponseByte: func() {
			slog.Info("llm_http_first_byte", "request", tag, "reused", reused.Load(), "dns_ms", dnsMS.Load(), "tls_ms", tlsMS.Load(), "connection_ms", connMS.Load(), "elapsed_ms", elapsed())
		},
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
}

// WithSimpleRequest applies to one standalone dialogue turn. It must never
// change shared client settings, planning requests or the route classifier.
func WithSimpleRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, simpleRequestKey{}, true)
}

// The key identifies only the reusable prefix. Never hash transcripts,
// conversation history, credentials, tool outputs, timestamps or speaker IDs.
func promptKey(ctx context.Context, model string, messages []Message, definitions []any) (string, error) {
	var instructions []string
	for _, m := range messages {
		if m.Role != "system" && m.Role != "developer" {
			break
		}
		instructions = append(instructions, m.Content)
	}
	data, err := json.Marshal([]any{model, instructions, definitions}, json.Deterministic(true))
	if err != nil {
		return "", errors.New("cannot encode prompt cache prefix")
	}
	if tag, _ := ctx.Value(traceTagKey{}).(string); tag != "" {
		// Labels only compare within this process. Don't expose a portable
		// digest of private system instructions or any user/history data.
		var parts []jsontext.Value
		if json.Unmarshal(data, &parts) == nil && len(parts) == 3 {
			slog.Info("llm_prompt_prefix", "request", tag, "model", model,
				"instructions_id", strconv.FormatUint(maphash.Bytes(prefixSeed, parts[1]), 16), "instructions_bytes", len(parts[1]),
				"tools_id", strconv.FormatUint(maphash.Bytes(prefixSeed, parts[2]), 16), "tools_bytes", len(parts[2]))
		}
	}
	sum := sha256.Sum256(data)
	return "qb-v1-" + hex.EncodeToString(sum[:16]), nil
}

var prefixSeed = maphash.MakeSeed()

var errCacheUnsupported = errors.New("prompt cache key unsupported")
var errEffortUnsupported = errors.New("reasoning effort unsupported")

// Only retry explicit parameter rejections before the stream begins.
// Leave auth, quota, server and malformed responses to normal error handling.
func rejectedOptimization(resp *http.Response) error {
	if resp.StatusCode != 400 && resp.StatusCode != 422 {
		return nil
	}
	prefix, err := io.ReadAll(io.LimitReader(resp.Body, 16384))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(prefix), resp.Body), resp.Body}
	if err != nil {
		return nil
	}
	var envelope struct {
		Detail string `json:"detail"`
		Error  struct {
			Param   string `json:"param"`
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(prefix, &envelope) != nil {
		return nil
	}
	e := envelope.Error
	msg := strings.ToLower(e.Message + " " + e.Code + " " + envelope.Detail)
	if !strings.Contains(msg, "unsupported") && !strings.Contains(msg, "not support") && !strings.Contains(msg, "unknown parameter") && !strings.Contains(msg, "unknown_parameter") && !strings.Contains(msg, "unrecognized") {
		return nil
	}
	if e.Param == "prompt_cache_key" || strings.Contains(msg, "prompt_cache_key") {
		return errCacheUnsupported
	}
	if e.Param == "reasoning.effort" || e.Param == "reasoning_effort" || e.Param == "reasoning" || strings.Contains(msg, "reasoning.effort") || strings.Contains(msg, "reasoning_effort") {
		return errEffortUnsupported
	}
	return nil
}
