package bridge

import (
	"context"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

// DeviceID is a pseudonymous device/session key. It does not identify a human.
type PluginContext struct {
	Prefix    string `json:"prefix,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	DeviceID  string `json:"device_id,omitempty"`
	Source    string `json:"source"`
	InputType string `json:"input_type,omitempty"`
	WakeWord  string `json:"wake_word,omitempty"`
}

func ContextForPlugin(ctx context.Context) *PluginContext {
	o, _ := ctx.Value(commandOriginKey{}).(commandOrigin)
	tag, _ := ctx.Value(wakewordTagKey{}).(string)
	source := "query"
	switch o.InputType {
	case "VoiceInput", "SpeechInput":
		source = "voice"
	case "TextInput":
		source = "text"
	}
	return &PluginContext{RequestID: o.RequestID, DeviceID: dialogue.SpeakerKey(ctx), Source: source, InputType: o.InputType, WakeWord: tag}
}

// WithPrefix reports only a literal match. A classifier or an alias may
// select an action without the user having said any of its prefixes.
func (c *PluginContext) WithPrefix(text string, prefixes []string) *PluginContext {
	words := strings.Fields(text)
	longest := 0
	for _, prefix := range prefixes {
		fields := strings.Fields(prefix)
		if n := len(fields); n <= len(words) && n > longest && strings.EqualFold(strings.Join(words[:n], " "), strings.Join(fields, " ")) {
			c.Prefix, longest = prefix, n
		}
	}
	return c
}

type MemoryProvider interface {
	Recall(context.Context, string) string
	Remember(context.Context, string, string)
}

type ExtensionHost interface {
	DialogueProviders() (llm.ChatProvider, MemoryProvider)
	Synthesize(context.Context, string) ([]byte, error)
	Notify(context.Context, string)
}

func (n *Native) notify(p *nativeRequest, event string) {
	if n.extensions != nil {
		n.extensions.Notify(p.ctx, event)
	}
}
