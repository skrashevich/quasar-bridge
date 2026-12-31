package bridge

import (
	"fmt"
	"strings"
)

// CheckPluginWakeWords checks a proposed composite configuration before saving
// either a plugin edit or manual routes. Manual rules retain their ordered
// semantics with respect to each other. Untagged rules are fallbacks.
func CheckPluginWakeWords(cfg RoutingConfig) error {
	owners := make(map[string][]RoutingRule)
	for _, r := range cfg.Rules {
		if r.Disabled {
			continue
		}
		for _, id := range r.Match.WakeWords {
			for _, prev := range owners[id] {
				if cfg.Commands[r.Command].Plugin == nil && cfg.Commands[prev.Command].Plugin == nil {
					continue
				}
				if wakePhrasesOverlap(prev.Match, r.Match) {
					return fmt.Errorf("Слово активации «%s» назначено пересекающимся правилам «%s» и «%s». Выберите другое слово или разделите правила по фразам.", id, prev.Name, r.Name)
				}
			}
			owners[id] = append(owners[id], r)
		}
	}
	return nil
}

// Without a prefix (including a manual regex) we conservatively reserve the ID.
// For exact phrases, test the original and normalized spellings on both sides.
func wakePhrasesOverlap(a, b RoutingMatch) bool {
	if len(a.StartsWithAny) == 0 || len(b.StartsWithAny) == 0 {
		return true
	}
	matches := func(m RoutingMatch, phrase, input string) bool {
		if m.ExactPlugin {
			return normalizePhrase(input, m.Aliases) == normalizePhrase(phrase, m.Aliases)
		}
		return strings.HasPrefix(strings.ToLower(input), strings.ToLower(phrase))
	}
	for _, x := range a.StartsWithAny {
		for _, y := range b.StartsWithAny {
			if matches(a, x, y) || matches(b, y, x) ||
				a.ExactPlugin && matches(b, y, normalizePhrase(x, a.Aliases)) ||
				b.ExactPlugin && matches(a, x, normalizePhrase(y, b.Aliases)) {
				return true
			}
		}
	}
	return false
}
