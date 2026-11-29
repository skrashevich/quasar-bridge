package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
)

func registerVoiceOGG(mux *http.ServeMux, queue *bridge.VoiceOGGQueue, start func(context.Context, string, <-chan struct{}) error) {
	mux.HandleFunc("POST /diagnostics/api/voice-input", localDiagnostics(func(w http.ResponseWriter, r *http.Request) {
		if queue == nil {
			writeDiagnosticError(w, http.StatusServiceUnavailable, "Voice input upload requires hybrid mode")
			return
		}
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		codec, codecSpecified := params["codecs"]
		if err != nil || mediaType != "audio/ogg" || (codecSpecified && !strings.EqualFold(codec, "opus")) {
			writeDiagnosticError(w, http.StatusUnsupportedMediaType, "Content-Type must be audio/ogg with Opus audio")
			return
		}
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(time.Now().Add(10 * time.Second))
		audio, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bridge.VoiceOGGMaxBytes))
		_ = controller.SetReadDeadline(time.Time{})
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			writeDiagnosticError(w, http.StatusRequestEntityTooLarge, "Ogg Opus body exceeds 192 KiB")
			return
		}
		if err != nil {
			writeDiagnosticError(w, http.StatusBadRequest, "Cannot read Ogg Opus body")
			return
		}
		source, forwarded, err := queue.Enqueue(audio)
		if errors.Is(err, bridge.ErrVoiceOGGPending) {
			writeDiagnosticError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeDiagnosticError(w, http.StatusBadRequest, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		if err := start(ctx, source, forwarded); err != nil {
			queue.Discard(source)
			slog.Warn("voice_ogg_start_failed", "error", err)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				writeDiagnosticError(w, http.StatusGatewayTimeout, "VoiceInput upload was not forwarded before the deadline")
				return
			}
			writeDiagnosticError(w, http.StatusBadGateway, "Cannot start native VoiceInput through aliced")
			return
		}
		writeDiagnosticJSON(w, http.StatusAccepted, map[string]string{"event_source_id": source})
	}))
}
