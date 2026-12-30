package bridge

import (
	"context"
	"errors"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/configvoice"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/sound"
)

// PlatformTurn reserves the same dialogue ticket as Alice, before recognition.
// Keep the installation namespace distinct from firmware IDs and CLI sessions.
func (e *Engine) PlatformTurn(ctx context.Context, device, request, wake, source string) context.Context {
	ctx = dialogue.WithSpeaker(ctx, "platform:"+device)
	input := "VoiceInput"
	if source == "text" {
		input = "TextInput"
	}
	ctx = context.WithValue(ctx, commandOriginKey{}, commandOrigin{RequestID: request, InputType: input, logTag: requestTag(request)})
	if wake != "" {
		ctx = context.WithValue(ctx, wakewordTagKey{}, stationWakewordTag(wake))
	}
	return e.Prepare(reply.WithPolicy(ctx))
}

// ResolvePlatform shares rules, command plugins, providers and dialogue with the
// current engine. The Station's player, admin tools and live session are never
// inherited by an external speaker. A native decision is returned to the owner
// of this turn, never sent to the Alice upstream.
func (e *Engine) ResolvePlatform(ctx context.Context, text string, native bool) (Resolution, error) {
	return e.ResolvePlatformWithCommit(ctx, text, native, nil)
}

// ResolvePlatformWithCommit selects the route once and keeps its handler and
// dialogue ticket. For a tentative turn the adapter must release the local
// executor before any command, tool, answer generation or dialogue mutation.
func (e *Engine) ResolvePlatformWithCommit(ctx context.Context, text string, native bool, commit func() error) (Resolution, error) {
	if err := ctx.Err(); err != nil {
		return Resolution{}, err
	}
	if configvoice.InConversation(text, e.dialogue().View(ctx).Messages) {
		return Resolution{}, errors.New("configuration unavailable on external speaker")
	}
	external := Engine{PlatformOnly: true, Dialogue: e.dialogue(), Extensions: e.Extensions, Home: e.Home, LLM: e.LLM,
		Assistant: e.PlatformAssistant, Classifier: e.Classifier, AutoReasoning: e.AutoReasoning, SystemPrompt: e.SystemPrompt, StripPrefixes: e.StripPrefixes}
	if sound.HasPlayer(ctx) {
		external.Services = e.Services
	}
	policy := *e.policy()
	// Do not let an Alice classification or another installation populate this decision.
	policy.cache = nil
	external.PublishRouting(&policy)
	d := external.decide(ctx, text, commit != nil)
	if d.Route == "diagnostics" || d.Route == "recovery" {
		return Resolution{}, errors.New("administration unavailable on external speaker")
	}
	if d.Route == "native" && native {
		return Resolution{Route: "native"}, ctx.Err()
	}
	if commit != nil {
		if err := commit(); err != nil {
			return Resolution{}, err
		}
		if ctx.Err() != nil {
			return Resolution{}, ctx.Err()
		}
		if d.Source == "dialogue" && d.Route == "home" {
			external.dialogue().TakeHomeQuestion(ctx, d.ticket)
		}
	}
	switch d.Route {
	case "command":
		if d.handler != nil && d.handler.Plugin != nil && d.handler.Plugin.NeedsPlayer && !sound.HasPlayer(ctx) {
			return Resolution{Route: "unsupported", Answer: "Плеер этой колонки пока недоступен."}, nil
		}
	case "native":
		return Resolution{Route: "unsupported", Answer: "Штатный помощник этой колонки недоступен."}, nil
	case "yandex":
		// Legacy classifier labels are not authorization to forward an utterance.
		if d.Source == "home_disabled" || d.Rule != "" {
			return Resolution{Route: "unsupported", Answer: "Эта команда недоступна на этой колонке."}, nil
		}
		d.Route = "llm"
	}
	r, err := external.ResolveDecision(ctx, text, d)
	if err != nil {
		return Resolution{}, err
	}
	if r.private || r.Route == "yandex" {
		return Resolution{}, errors.New("unavailable platform response")
	}
	r.Answer = strings.TrimSpace(ttsMarkup.ReplaceAllString(r.Answer, "$1"))
	return r, ctx.Err()
}
