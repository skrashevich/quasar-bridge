package bridge

import (
	"log/slog"
	"regexp"
	"strconv"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/ttsvoice"
)

var (
	speakerTag = regexp.MustCompile(`<speaker\b[^<>]*>`)
	voiceAttr  = regexp.MustCompile(`\s*\bvoice\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

// dropUnknownVoices removes voice attributes the speaker's synthesizer rejects.
// UniProxy answers an unknown voice with EventException and the speaker stays
// stuck on the request, so an unknown voice falls back to the default one.
// A tag left without attributes is removed as well.
func dropUnknownVoices(text string) string {
	return speakerTag.ReplaceAllStringFunc(text, func(tag string) string {
		cleaned := voiceAttr.ReplaceAllStringFunc(tag, func(attr string) string {
			m := voiceAttr.FindStringSubmatch(attr)
			voice := m[1] + m[2]
			if ttsvoice.Known(voice) {
				return attr
			}
			slog.Warn("tts_voice_dropped", "voice", voice)
			return ""
		})
		if bare := strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(cleaned, ">"), "/")); bare == "<speaker" {
			return ""
		}
		return cleaned
	})
}

// voicePrefix returns the <speaker> tag that sets the configured voice and
// tempo for local speech, or "" when both are left at their defaults.
// Markup the model writes later in the text still overrides it.
func voicePrefix(voice string, speed float64) string {
	var attrs []string
	if voice != "" {
		attrs = append(attrs, `voice="`+voice+`"`)
	}
	if speed != 0 {
		attrs = append(attrs, `speed="`+strconv.FormatFloat(speed, 'f', -1, 64)+`"`)
	}
	if len(attrs) == 0 {
		return ""
	}
	return "<speaker " + strings.Join(attrs, " ") + ">"
}
