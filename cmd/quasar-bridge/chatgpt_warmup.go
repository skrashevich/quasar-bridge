package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Share only the transport (including the Station's TCP MSS override) with
// generation. HEAD needs no subscription, cookie jar or conversation data.
func chatGPTWarmup(client *http.Client) func(context.Context) {
	hc := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if client != nil {
		hc.Transport = client.Transport
	}
	var mu sync.Mutex
	var next time.Time
	return func(ctx context.Context) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil || time.Now().Before(next) {
			return
		}
		next = time.Now().Add(time.Minute)
		go func() {
			start := time.Now()
			req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://api.openai.com/v1/models", nil)
			if err != nil {
				return
			}
			resp, err := hc.Do(req)
			if err != nil {
				return
			}
			resp.Body.Close()
			// Even a 401 can leave a usable connection in the transport pool.
			slog.Debug("chatgpt_warmup", "status", resp.StatusCode, "elapsed_ms", time.Since(start).Milliseconds())
		}()
	}
}
