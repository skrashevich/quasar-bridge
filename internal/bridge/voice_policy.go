package bridge

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
)

// VoicePolicy is immutable for a connection. A change reopens the connection,
// so old stream IDs can never become eligible for forwarding under a new rule.
type VoicePolicy struct {
	Mode     string      `json:"mode"`
	Language string      `json:"language"`
	Rules    []VoiceRule `json:"rules"`
}

type VoiceRule struct {
	Word     string `json:"word"`
	Mode     string `json:"mode"`
	Language string `json:"language"`
}

const (
	VoiceCloud   = "yandex"
	VoiceText    = "local"
	VoiceOffline = "offline"
)

var voiceLanguage = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8}){0,3}$`)

func (p VoicePolicy) Validate() error {
	if len(p.Rules) > 64 {
		return errors.New("Слишком много правил распознавания.")
	}
	seen := map[string]bool{}
	for i := -1; i < len(p.Rules); i++ {
		mode, lang := p.Mode, p.Language
		if i >= 0 {
			r := p.Rules[i]
			if strings.TrimSpace(r.Word) != r.Word || seen[strings.ToLower(r.Word)] || r.Word == "" || len(r.Word) > 128 || strings.ContainsAny(r.Word, "\r\n\x00") || seen[stationWakewordTag(r.Word)] {
				return errors.New("Укажите разные непустые идентификаторы слов активации.")
			}
			seen[strings.ToLower(r.Word)] = true
			seen[stationWakewordTag(r.Word)] = true
			mode, lang = r.Mode, r.Language
		}
		if (mode != VoiceCloud && mode != VoiceText && mode != VoiceOffline) || !voiceLanguage.MatchString(lang) {
			return errors.New("Проверьте режим распознавания и код языка.")
		}
	}
	return nil
}
func (p VoicePolicy) selectInput(tag, phrase string) VoiceRule {
	for _, r := range p.Rules {
		if tag != "" && (tag == r.Word || tag == stationWakewordTag(r.Word)) {
			return r
		}
	}
	for _, r := range p.Rules {
		if phrase != "" && strings.EqualFold(strings.TrimSpace(phrase), r.Word) {
			return r
		}
	}
	return VoiceRule{Mode: p.Mode, Language: p.Language}
}
func (p VoicePolicy) privateInput() bool {
	if p.Mode != "" && p.Mode != VoiceCloud {
		return true
	}
	for _, r := range p.Rules {
		if r.Mode != VoiceCloud {
			return true
		}
	}
	return false
}
func (p VoicePolicy) Offline() bool {
	if p.Mode != VoiceOffline {
		return false
	}
	for _, r := range p.Rules {
		if r.Mode != VoiceOffline {
			return false
		}
	}
	return true
}

// Only explicit, local plugin actions are eligible. In particular do not run
// the classifier, a cloud fallback, dialogue memory or an external command.
func (e *Engine) resolveOffline(ctx context.Context, text string) (Resolution, error) {
	tag, _ := ctx.Value(wakewordTagKey{}).(string)
	policy := e.policy()
	if decision, ok := policy.match(text, tag); ok && decision.Route == "command" {
		cmd := policy.commands[decision.Command]
		if cmd != nil && cmd.Plugin != nil && cmd.Plugin.Offline {
			// Bypass Decide's normal append policy. Offline speech must never
			// become context for a subsequent online request.
			decision.handler = cmd
			if cmd.Plugin.Dialogue == dialogue.Reset {
				decision.actionMode = dialogue.Reset
			}
			return e.ResolveDecision(ctx, text, decision)
		}
	}
	return Resolution{Route: "offline", Answer: "Нет подходящей локальной команды."}, nil
}
