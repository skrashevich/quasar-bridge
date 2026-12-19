package bridge

import (
	"context"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
)

// stickyEntry — маршрут, закреплённый за текущим диалогом колонки.
// until — момент, после которого запись не действует (обновляется на
// каждом решении и продлевается на ttl_seconds).
type stickyEntry struct {
	route string
	until time.Time
}

// stickyRemember запоминает маршрут диалога после принятого решения.
// Запоминаются только локальные маршруты (llm, home): маршрут по умолчанию
// (например yandex, а также короткое правило «стоп») запись не меняет, чтобы
// ответ Яндекса не переводил весь диалог в Яндекс.
func (e *Engine) stickyRemember(ctx context.Context, decision RouteDecision) {
	p := e.policy()
	if !p.stickyEnabled {
		return
	}
	key := dialogue.SpeakerKey(ctx)
	if key == "" {
		return
	}
	if decision.Source == "dialogue_reset" {
		// «Начни новый разговор» сбрасывает закреплённый маршрут.
		e.stickyMu.Lock()
		delete(e.sticky, key)
		e.stickyMu.Unlock()
		return
	}
	if decision.Route != "llm" && decision.Route != "home" {
		return
	}
	if decision.Route == p.defaultRoute {
		return
	}
	e.stickyMu.Lock()
	defer e.stickyMu.Unlock()
	if e.sticky == nil {
		e.sticky = make(map[string]stickyEntry)
	}
	now := time.Now()
	if len(e.sticky) > 256 {
		for k, v := range e.sticky {
			if now.After(v.until) {
				delete(e.sticky, k)
			}
		}
	}
	e.sticky[key] = stickyEntry{route: decision.Route, until: now.Add(p.stickyTTL)}
}

// stickyLookup возвращает маршрут, закреплённый за диалогом, если он ещё жив.
func (e *Engine) stickyLookup(ctx context.Context) (string, bool) {
	p := e.policy()
	if !p.stickyEnabled {
		return "", false
	}
	key := dialogue.SpeakerKey(ctx)
	if key == "" {
		return "", false
	}
	e.stickyMu.Lock()
	defer e.stickyMu.Unlock()
	v, ok := e.sticky[key]
	if !ok || !time.Now().Before(v.until) {
		return "", false
	}
	return v.route, true
}
