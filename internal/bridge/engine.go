package bridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/configvoice"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/playback"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/webaddress"
)

const defaultSystemPrompt = "Ты голосовой помощник пользователя. Отвечай по-русски, кратко и по существу, обычно до трёх предложений. Ответ будет прочитан вслух: без Markdown и служебных рассуждений. Выполняй внешние действия только доступными инструментами по явному запросу пользователя. Не заявляй о выполнении действий без успешного результата инструмента; если инструмента нет, прямо скажи об этом. Для Home Assistant есть отдельный обработчик умного дома."

type Completer interface {
	Complete(context.Context, []llm.Message, bool) (string, error)
}
type HomeHandler interface {
	Handle(context.Context, string) (string, error)
}
type PlaybackController interface {
	Active(context.Context) bool
	Control(context.Context, string) (string, error)
}
type MusicStarter interface {
	CanStartMusic(string) bool
	StartMusic(context.Context, string) (string, error)
}
type Engine struct {
	Configuration bool
	Recovery      func(context.Context, string) (string, error)
	SystemPrompt  string
	Diagnostics   func(context.Context, bool) (string, error)
	AirPlay       AirPlayController
	LLM           Completer
	Assistant     Completer
	Home          HomeHandler
	Playback      PlaybackController
	Music         MusicStarter
	Dialogue      *dialogue.Store
	AnswerCache   *AnswerCache
	TTSMarkup     bool
	// StripPrefixes are model addresses removed only from outbound requests.
	// An empty list disables stripping.
	StripPrefixes []string
	dialogueOnce  sync.Once
	routing       atomic.Pointer[RoutingPolicy]
}

type speculativeRunKey struct{}

func withSpeculativeRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, speculativeRunKey{}, true)
}

func isSpeculativeRun(ctx context.Context) bool {
	v, _ := ctx.Value(speculativeRunKey{}).(bool)
	return v
}

// AllowsSpeculative reports whether speculative ASR -> LLM pre-launch is safe.
func (e *Engine) AllowsSpeculative() bool {
	return e.Assistant == nil
}

// CommitSpeculative persists a confirmed speculative hit into dialogue history.
func (e *Engine) CommitSpeculative(ctx context.Context, text string, res Resolution) {
	if res.Route != "llm" || strings.TrimSpace(res.Answer) == "" {
		return
	}
	ctx, _, ticket := e.dialogue().Start(ctx)
	if !e.dialogue().Current(ctx, ticket) {
		return
	}
	_ = e.dialogue().Commit(ctx, ticket, text, res.Answer, res.private)
}

// PreviewRoute performs a pure read-only route decision without mutating
// dialogue state or invoking the classifier LLM.
func (e *Engine) PreviewRoute(ctx context.Context, text string) RouteDecision {
	p := e.policy()
	if configvoice.RecoveryAction(text) != "" {
		return RouteDecision{Route: "recovery", Source: "bridge_recovery"}
	}
	if _, ok := configvoice.DiagnosticsCommand(text); ok {
		return RouteDecision{Route: "diagnostics", Source: "bridge_diagnostics"}
	}
	if e.AirPlay != nil && airPlayCommand(text) != "" {
		return RouteDecision{Route: "airplay", Source: "airplay"}
	}
	if isRetryCommand(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_retry"}
	}
	if dialogue.IsReset(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_reset"}
	}
	if e.Playback != nil && playback.Command(text) != "" && e.Playback.Active(ctx) {
		return RouteDecision{Route: "playback", Source: "playback"}
	}
	wakewordTag, _ := ctx.Value(wakewordTagKey{}).(string)
	if d, ok := p.match(text, wakewordTag); ok {
		if d.Route == "home" && e.Home == nil {
			d.Route = "yandex"
			d.Source = "home_disabled"
		}
		if d.Route == "llm" && e.Music != nil && e.Music.CanStartMusic(text) {
			d.Route = "music"
		}
		return d
	}
	snapshot := e.dialogue().View(ctx)
	if snapshot.Route == "llm" && len(snapshot.Messages) > 0 && (dialogue.IsFollowup(text) || hasRussianAnaphora(text)) {
		return RouteDecision{Route: "llm", Source: "dialogue_followup"}
	}
	if !p.classifierEnabled {
		route := p.defaultRoute
		if route == "home" && e.Home == nil {
			return RouteDecision{Route: "yandex", Source: "home_disabled"}
		}
		return RouteDecision{Route: route, Source: "default"}
	}
	return RouteDecision{Route: "classify", Source: "default"}
}

func hasRussianAnaphora(text string) bool {
	norm := dialogue.Normalize(text)
	if norm == "" {
		return false
	}
	for _, prefix := range []string{"а ", "но ", "и ", "еще ", "подробнее", "почему ", "зачем ", "как это", "что это"} {
		if strings.HasPrefix(norm, prefix) {
			return true
		}
	}
	for _, w := range strings.Fields(norm) {
		switch w {
		case "он", "она", "оно", "они", "это", "этот", "эта", "эти", "этого", "этой", "этом",
			"его", "ее", "их", "ему", "ей", "им", "ним", "ней", "ними", "там", "туда", "оттуда",
			"еще", "подробнее", "дальше", "выше", "раньше", "предыдущий", "предыдущем":
			return true
		}
	}
	return false
}

func (e *Engine) dialogue() *dialogue.Store {
	e.dialogueOnce.Do(func() {
		if e.Dialogue == nil {
			e.Dialogue = dialogue.New(dialogue.DefaultConfig())
		}
	})
	return e.Dialogue
}

// Prepare reserves this speaker's request before ASR/classification can finish late.
func (e *Engine) Prepare(ctx context.Context) context.Context {
	if ctx.Err() != nil {
		return ctx
	}
	ctx, _, _ = e.dialogue().Start(ctx)
	return ctx
}

func (e *Engine) Resolve(ctx context.Context, text string) (Resolution, error) {
	return e.ResolveDecision(ctx, text, e.Decide(ctx, text))
}
func (e *Engine) ResolveDecision(ctx context.Context, text string, decision RouteDecision) (Resolution, error) {
	route := decision.Route
	if decision.prepared {
		ctx = e.dialogue().Use(ctx, decision.ticket)
	} else {
		ctx = e.Prepare(ctx)
	}
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	if ctx.Err() != nil {
		return Resolution{Route: route}, ctx.Err()
	}

	if !e.dialogue().Current(ctx, ticket) {
		return Resolution{Route: route}, context.Canceled
	}
	if decision.Source == "dialogue_retry" {
		return e.retryQuestion(ctx, ticket)
	}
	if decision.Source == "dialogue_reset" {
		e.dialogue().ClearReplay(ctx, ticket)
		if !e.dialogue().Clear(ctx, ticket) {
			return Resolution{Route: route}, context.Canceled
		}
		return Resolution{Route: "llm", Answer: "Начинаем новый разговор."}, nil
	}
	if (route != "llm" && route != "home") || (snapshot.Route != "" && snapshot.Route != route) {
		if !e.dialogue().Clear(ctx, ticket) {
			return Resolution{Route: route}, context.Canceled
		}
		snapshot = dialogue.Snapshot{}
	}
	result := Resolution{Route: route}
	switch route {
	case "command":
		if decision.handler == nil {
			err := errors.New("routing command is unavailable")
			origin, _ := ctx.Value(commandOriginKey{}).(commandOrigin)
			slog.Error("routing_command_failed", "command", decision.Command, "source", decision.Source, "rule", decision.Rule, "request", origin.logTag, "stage", "resolve", "error", err)
			return result, err
		}
		answer, err := decision.handler.run(ctx, text, decision)
		if !e.dialogue().Current(ctx, ticket) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "diagnostics":
		enabled, ok := configvoice.DiagnosticsCommand(text)
		if !ok || e.Diagnostics == nil {
			return result, errors.New("live diagnostics control is unavailable")
		}
		answer, err := e.Diagnostics(ctx, enabled)
		result.Answer = answer
		return result, err
	case "recovery":
		action := configvoice.RecoveryAction(text)
		if action == "" || e.Recovery == nil {
			return result, errors.New("emergency recovery is unavailable")
		}
		answer, err := e.Recovery(ctx, action)
		if err == nil {
			reply.SuppressListening(ctx)
		}
		result.Answer = answer
		return result, err
	case "airplay":
		if e.AirPlay == nil {
			return Resolution{Route: "yandex"}, nil
		}
		action := airPlayCommand(text)
		if decision.Source == "airplay_media" {
			controller, ok := e.AirPlay.(AirPlayMediaController)
			if !ok || !controller.Active(ctx) {
				return Resolution{Route: "yandex"}, nil
			}
			action = airPlayMediaCommand(text)
			if action == "" {
				return result, errors.New("unknown AirPlay media control")
			}
			answer, err := controller.ControlMedia(ctx, action)
			result.Answer = answer
			return result, err
		}
		if action == "" {
			return result, errors.New("unknown AirPlay control")
		}
		answer, err := e.AirPlay.Control(ctx, action)
		if err == nil && action == "start" {
			reply.SuppressListening(ctx)
		}
		result.Answer = answer
		return result, err
	case "music":
		if e.Music == nil {
			return result, errors.New("music playback is unavailable")
		}
		answer, err := e.Music.StartMusic(ctx, text)
		if !e.dialogue().Current(ctx, ticket) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "playback":
		if e.Playback == nil {
			return Resolution{Route: "yandex"}, nil
		}
		action := playback.Command(text)
		if action == "" {
			return result, errors.New("unknown playback control")
		}
		answer, err := e.Playback.Control(ctx, action)
		if !e.dialogue().Current(ctx, ticket) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "home":
		if e.Home == nil {
			return Resolution{Route: "yandex"}, nil
		}
		question := e.stripModelPrefix(text)
		var answer string
		var err error
		if contextual, ok := e.Home.(interface {
			HandleDialogue(context.Context, string, []llm.Message) (string, error)
		}); ok {
			answer, err = contextual.HandleDialogue(ctx, question, snapshot.Messages)
		} else {
			answer, err = e.Home.Handle(ctx, question)
		}
		if !e.dialogue().Current(ctx, ticket) || (err == nil && !e.dialogue().CommitRoute(ctx, ticket, "home", question, answer, false)) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "llm":
		return e.Fallback(ctx, text)
	default:
		return Resolution{Route: "yandex"}, nil
	}
}
func (e *Engine) Fallback(ctx context.Context, text string) (Resolution, error) {
	if strings.Contains(strings.ToLower(text), "сайт") || webaddress.MusicRequest(text) {
		text = webaddress.Normalize(text)
	}
	r := Resolution{Route: "llm"}
	if e.LLM == nil && e.Assistant == nil {
		return r, errors.New("LLM is not configured")
	}
	answerer := e.LLM
	if e.Assistant != nil {
		answerer = e.Assistant
	}
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	if !e.dialogue().Current(ctx, ticket) {
		return r, context.Canceled
	}
	system := e.SystemPrompt
	if strings.TrimSpace(system) == "" {
		system = defaultSystemPrompt
	}
	attachHistory := len(snapshot.Messages) > 0
	standalone := !attachHistory || (!dialogue.IsFollowup(text) && !hasRussianAnaphora(text))
	cacheEligible := e.AnswerCache != nil && e.Assistant == nil && !e.TTSMarkup && standalone
	if cacheEligible {
		if cached, ok := e.AnswerCache.Get(text); ok {
			r.setModelAnswer(cached, false)
			if isSpeculativeRun(ctx) {
				return r, nil
			}
			if !e.dialogue().Commit(ctx, ticket, text, r.Answer, false) {
				return Resolution{Route: r.Route}, context.Canceled
			}
			return r, nil
		}
	}
	messages := []llm.Message{{Role: "system", Content: system + e.ttsInstructions()}}
	messages = append(messages, snapshot.Messages...)
	messages = append(messages, llm.Message{Role: "user", Content: text})
	messages = e.modelMessages(messages)
	private := snapshot.PrivateHistory
	var answer string
	var err error
	if contextual, ok := answerer.(interface {
		CompleteDialogue(context.Context, []llm.Message, bool) (string, bool, error)
	}); ok {
		answer, private, err = contextual.CompleteDialogue(ctx, messages, private)
	} else {
		answer, err = answerer.Complete(ctx, messages, false)
	}
	if !e.dialogue().Current(ctx, ticket) {
		return r, context.Canceled
	}
	if err != nil {
		r.Answer = answer
		return r, err
	}
	r.setModelAnswer(answer, e.TTSMarkup)
	r.private = private
	if cacheEligible && !private && strings.TrimSpace(r.Answer) != "" {
		e.AnswerCache.Put(text, r.Answer)
	}
	if isSpeculativeRun(ctx) {
		return r, nil
	}
	if !e.dialogue().Commit(ctx, ticket, text, r.Answer, private) {
		return Resolution{Route: r.Route}, context.Canceled
	}
	return r, nil
}
func containsOne(text string, needles []string) bool {
	for _, s := range needles {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}
func (e *Engine) SetRouting(cfg RoutingConfig) error {
	p, err := CompileRouting(cfg)
	if err != nil {
		return err
	}
	e.routing.Store(p)
	return nil
}
func (e *Engine) policy() *RoutingPolicy {
	if p := e.routing.Load(); p != nil {
		return p
	}
	return builtInRouting
}

type RoutingStatus struct {
	Revision          string
	ActiveRules       int
	ClassifierEnabled bool
	DefaultRoute      string
}

func (e *Engine) RoutingStatus() RoutingStatus {
	p := e.policy()
	return RoutingStatus{Revision: p.revision, ActiveRules: len(p.rules), ClassifierEnabled: p.classifierEnabled, DefaultRoute: p.defaultRoute}
}
func (e *Engine) IsRefusal(text string) bool { return e.policy().isRefusal(text) }
func IsRefusal(text string) bool             { return builtInRouting.isRefusal(text) }

// DecideWithWakeWord supplies the same activation tag as a speaker session.
func (e *Engine) DecideWithWakeWord(ctx context.Context, text, word string) RouteDecision {
	if word != "" {
		ctx = context.WithValue(ctx, wakewordTagKey{}, stationWakewordTag(word))
	}
	return e.Decide(ctx, text)
}

func (e *Engine) Decide(ctx context.Context, text string) (decision RouteDecision) {
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	p := e.policy()
	defer func() {
		// Choose the cloud path before Native can start local progress/TTS.
		if decision.Route == "home" && e.Home == nil {
			decision.Route = "yandex"
			decision.Source = "home_disabled"
		}
		decision.ticket = ticket
		decision.prepared = true
		if decision.Route == "command" {
			decision.handler = p.commands[decision.Command]
		}
	}()
	awaitingHomeReply := snapshot.Route == "home" && e.dialogue().TakeHomeQuestion(ctx, ticket)
	if configvoice.RecoveryAction(text) != "" {
		return RouteDecision{Route: "recovery", Source: "bridge_recovery"}
	}
	if _, ok := configvoice.DiagnosticsCommand(text); ok {
		return RouteDecision{Route: "diagnostics", Source: "bridge_diagnostics"}
	}
	if e.Configuration && configvoice.InConversation(text, snapshot.Messages) {
		return RouteDecision{Route: "llm", Source: "bridge_configuration"}
	}
	if e.AirPlay != nil && airPlayCommand(text) != "" {
		return RouteDecision{Route: "airplay", Source: "airplay"}
	}
	if isRetryCommand(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_retry"}
	}
	if dialogue.IsReset(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_reset"}
	}
	if controller, ok := e.AirPlay.(AirPlayMediaController); ok && airPlayMediaCommand(text) != "" && controller.Active(ctx) {
		return RouteDecision{Route: "airplay", Source: "airplay_media"}
	}
	if e.Playback != nil && playback.Command(text) != "" && e.Playback.Active(ctx) {
		return RouteDecision{Route: "playback", Source: "playback"}
	}
	wakewordTag, _ := ctx.Value(wakewordTagKey{}).(string)
	if d, ok := p.match(text, wakewordTag); ok {
		if d.Route == "llm" && e.Music != nil && e.Music.CanStartMusic(text) {
			d.Route = "music"
		}
		return d
	}
	if len(snapshot.Messages) > 0 && (awaitingHomeReply || dialogue.IsFollowup(text)) {
		return RouteDecision{Route: snapshot.Route, Source: "dialogue"}
	}
	if !p.classifierEnabled {
		return RouteDecision{Route: p.defaultRoute, Source: "default"}
	}
	failed := RouteDecision{Route: p.classifier.OnError, Source: "classifier_error"}
	if e.LLM == nil {
		return failed
	}
	classCtx, cancel := context.WithTimeout(ctx, time.Duration(p.classifier.TimeoutMS)*time.Millisecond)
	defer cancel()
	messages := []llm.Message{{Role: "system", Content: p.classifier.Prompt}}
	messages = append(messages, snapshot.Messages...)
	messages = append(messages, llm.Message{Role: "user", Content: text})
	answer, err := e.LLM.Complete(classCtx, messages, true)
	if err != nil {
		return failed
	}
	var choice struct {
		Route string `json:"route"`
	}
	data := []byte(answer)
	if json.Unmarshal(data, &choice) != nil {
		return failed
	}
	if directRoute(choice.Route) {
		return RouteDecision{Route: choice.Route, Source: "classifier"}
	}
	var command struct {
		Route   string `json:"route"`
		Command string `json:"command"`
	}
	if choice.Route != "command" || json.Unmarshal(data, &command, json.RejectUnknownMembers(true)) != nil || p.classifier.Commands[command.Command] == "" {
		return failed
	}
	return RouteDecision{Route: "command", Command: command.Command, Source: "classifier"}
}
