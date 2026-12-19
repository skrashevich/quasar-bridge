package bridge

import (
	"context"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
)

type stickyStartKey struct{}

// WithStickyStart запоминает момент, когда пользователь начал говорить: окно sticky проверяется по нему, а не по времени окончания распознавания длинной фразы.
func WithStickyStart(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, stickyStartKey{}, t)
}

func stickyNow(ctx context.Context) time.Time {
	if t, ok := ctx.Value(stickyStartKey{}).(time.Time); ok {
		return t
	}
	return time.Now()
}

// stickyEntry — закреплённый за диалогом маршрут и время, до которого он действует.
type stickyEntry struct {
	route string
	until time.Time
}

// stickyRemember запоминает маршрут диалога при выборе маршрута и продлевает его по окончании озвучки (ticket == nil). Закрепляются только llm/home, а маршрут по умолчанию запись не меняет, чтобы ответ Яндекса не переводил диалог в Яндекс.
func (e *Engine) stickyRemember(ctx context.Context, ticket *dialogue.Ticket, route, source string) {
	p := e.policy()
	key := dialogue.SpeakerKey(ctx)
	if !p.stickyEnabled || key == "" {
		return
	}
	e.stickyMu.Lock()
	defer e.stickyMu.Unlock()
	now := time.Now()
	if ticket != nil && !e.dialogue().Current(ctx, *ticket) {
		return
	}
	switch {
	case source == "dialogue_reset":
		delete(e.sticky, key)
	case ticket == nil: // окончание озвучки: окно ttl_seconds считается от конца ответа
		if v, ok := e.sticky[key]; ok && v.route == route {
			e.sticky[key] = stickyEntry{route: v.route, until: now.Add(p.stickyTTL)}
		}
	case (route == "llm" || route == "home") && route != p.defaultRoute:
		if e.sticky == nil {
			e.sticky = make(map[string]stickyEntry)
		}
		e.sticky[key] = stickyEntry{route: route, until: now.Add(p.stickyTTL)}
	}
}

// stickyLookup возвращает маршрут, закреплённый за диалогом, пока не истекло окно.
func (e *Engine) stickyLookup(ctx context.Context) (string, bool) {
	p := e.policy()
	key := dialogue.SpeakerKey(ctx)
	if !p.stickyEnabled || key == "" {
		return "", false
	}
	e.stickyMu.Lock()
	defer e.stickyMu.Unlock()
	v, ok := e.sticky[key]
	if !ok || !stickyNow(ctx).Before(v.until) {
		return "", false
	}
	return v.route, true
}

// stickyAfterPlayback продлевает закреплённый маршрут по окончании озвучки ответа.
func (e *Engine) stickyAfterPlayback(ctx context.Context, route string) {
	e.stickyRemember(ctx, nil, route, "playback_finished")
}
