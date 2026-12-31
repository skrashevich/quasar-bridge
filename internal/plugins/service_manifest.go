package plugins

import (
	"errors"
	"maps"
	"slices"
	"strings"
)

// A parameter is required. The panel and the model use the same schema.
type Parameter struct {
	Type    string   `json:"type"`
	Label   string   `json:"label"`
	Enum    []string `json:"enum,omitempty"`
	Minimum *int     `json:"minimum,omitzero"`
	Maximum *int     `json:"maximum,omitzero"`
}

type Panel struct {
	Title       string         `json:"title"`
	Description string         `json:"description,omitempty"`
	Fields      []PanelField   `json:"fields"`
	Controls    []PanelControl `json:"controls"`
}
type PanelField struct {
	Type   string            `json:"type,omitzero"`
	When   string            `json:"when,omitzero"`
	Hosts  []string          `json:"hosts,omitempty"`
	Key    string            `json:"key"`
	Label  string            `json:"label"`
	Values map[string]string `json:"values,omitempty"`
}
type PanelControl struct {
	HideUnavailable bool           `json:"hide_unavailable,omitzero"`
	Action          string         `json:"action"`
	Label           string         `json:"label,omitempty"`
	When            string         `json:"when,omitempty"`
	Arguments       map[string]any `json:"arguments,omitempty"`
}

func (p Parameter) schema() map[string]any {
	obj := map[string]any{"type": p.Type, "description": p.Label}
	if len(p.Enum) > 0 {
		obj["enum"] = p.Enum
	}
	if p.Minimum != nil {
		obj["minimum"] = *p.Minimum
	}
	if p.Maximum != nil {
		obj["maximum"] = *p.Maximum
	}
	if p.Type == "string" {
		obj["maxLength"] = 512
	}
	return obj
}

func (p Parameter) valid() bool {
	if !label(p.Label, 80) || len(p.Enum) > 32 || p.Enum != nil && (p.Type != "string" || len(p.Enum) == 0) {
		return false
	}
	for i, v := range p.Enum {
		if !label(v, 80) || slices.Contains(p.Enum[:i], v) {
			return false
		}
	}
	if p.Type == "integer" {
		return (p.Minimum == nil || *p.Minimum >= -2147483648) && (p.Maximum == nil || *p.Maximum <= 2147483647) && (p.Minimum == nil || p.Maximum == nil || *p.Minimum <= *p.Maximum)
	}
	return (p.Type == "string" || p.Type == "boolean") && p.Minimum == nil && p.Maximum == nil
}

func (a Action) accepts(args map[string]any) bool {
	if len(args) != len(a.Parameters) {
		return false
	}
	for key, p := range a.Parameters {
		v := args[key]
		switch p.Type {
		case "string":
			s, ok := v.(string)
			if !ok || !validText(s, 512) || len(p.Enum) > 0 && !slices.Contains(p.Enum, s) {
				return false
			}
		case "integer":
			if !(Setting{Type: "integer"}).accepts(v) {
				return false
			}
			var n int
			switch value := v.(type) {
			case float64:
				n = int(value)
			case int:
				n = value
			default:
				return false
			}
			if p.Minimum != nil && n < *p.Minimum || p.Maximum != nil && n > *p.Maximum {
				return false
			}
		case "boolean":
			if _, ok := v.(bool); !ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func subset(values, allowed []string) bool {
	for n, v := range values {
		if !slices.Contains(allowed, v) || slices.Contains(values[:n], v) {
			return false
		}
	}
	return true
}

func (m *Manifest) validateService() error {
	if err := m.validatePlatform(); err != nil {
		return err
	}
	if m.Service != "stdio" && (m.Autostart || m.Playback || m.Events != nil || m.Providers != nil) {
		return errors.New("background features require a stdio service")
	}
	if !subset(m.Events, []string{"listening.started", "listening.finished", "speech.started", "speech.finished", "media.changed"}) ||
		!subset(m.Providers, []string{"llm", "memory", "tts", "stt", "classifier"}) {
		return errors.New("invalid or duplicate event or provider")
	}
	if (m.STT != nil) != slices.Contains(m.Providers, "stt") || m.STT != nil && !m.STT.valid() {
		return errors.New("stt requires a matching provider, language list and mono 16 kHz s16le input")
	}
	if m.Service != "" && m.Service != "stdio" {
		if err := legacyManifest(m); err != nil {
			return err
		}
	}
	if m.Service == "" && (m.Panel != nil || m.Media || m.Aliases != nil) {
		return errors.New("panel, aliases and media require a service")
	}
	if m.Service != "" {
		for _, id := range []string{"start", "status", "stop"} {
			a, ok := m.Actions[id]
			if !ok || len(a.Parameters) > 0 || (a.Effect == "read") != (id == "status") {
				return errors.New("service requires start, status and stop actions without parameters")
			}
		}
		if m.Media {
			media := m.Actions["media"]
			volume, hasVolume := m.Actions["volume"]
			if len(media.Parameters) != 1 || media.Parameters["action"].Type != "string" || hasVolume && (len(volume.Parameters) != 1 || volume.Parameters["volume"].Type != "integer") {
				return errors.New("media requires media(action) and optionally volume(volume)")
			}
		}
	}
	for _, a := range m.Actions {
		if (a.VoiceArguments != nil || len(a.Prefixes) > 0 || len(a.WakeWords) > 0) && !a.accepts(a.VoiceArguments) {
			return errors.New("missing or invalid voice arguments")
		}
		if m.Service == "" && (a.VoiceArguments != nil || a.Tool != "" || a.Parameters != nil || a.SuppressListening || a.Exact) || len(a.Parameters) > 8 || a.Tool != "" && !label(a.Tool, 512) {
			return errors.New("invalid service action or tool")
		}
		for k, p := range a.Parameters {
			if !settingIDRE.MatchString(k) || !p.valid() {
				return errors.New("invalid action parameter")
			}
		}
	}
	if len(m.Aliases) > 8 {
		return errors.New("too many aliases")
	}
	seen := map[string]bool{}
	for key, variants := range m.Aliases {
		if !label(key, 40) || strings.ContainsAny(key, " \t") || len(variants) < 1 || len(variants) > 12 {
			return errors.New("invalid aliases")
		}
		for _, s := range variants {
			if !uniqueLabel(seen, s) {
				return errors.New("duplicate or invalid alias")
			}
		}
	}
	p := m.Panel
	if p == nil {
		return nil
	}
	if !label(p.Title, 80) || !validText(p.Description, 512) || p.Fields == nil || p.Controls == nil || len(p.Fields) > 16 || len(p.Controls) > 32 {
		return errors.New("invalid service panel")
	}
	keys := map[string]bool{}
	for _, f := range p.Fields {
		if keys[f.Key] || !settingIDRE.MatchString(f.Key) || !label(f.Label, 80) || len(f.Values) > 16 {
			return errors.New("invalid panel field")
		}
		if f.When != "" && !settingIDRE.MatchString(f.When) || f.Type != "" && f.Type != "code" && f.Type != "link" && f.Type != "expires" || (f.Type == "link") != (len(f.Hosts) > 0) || len(f.Hosts) > 8 || f.Type != "" && len(f.Values) > 0 {
			return errors.New("invalid panel field presentation")
		}
		for _, host := range f.Hosts {
			if len(host) > 253 || !strings.Contains(host, ".") || host != strings.ToLower(host) {
				return errors.New("invalid link host")
			}
			for part := range strings.SplitSeq(host, ".") {
				if !hostLabelRE.MatchString(part) {
					return errors.New("invalid link host")
				}
			}
		}
		keys[f.Key] = true
		for k, v := range f.Values {
			if !label(k, 80) || !label(v, 80) {
				return errors.New("invalid panel value label")
			}
		}
	}
	for _, c := range p.Controls {
		a, ok := m.Actions[c.Action]
		if c.HideUnavailable && c.When == "" || !ok || c.Label != "" && !label(c.Label, 80) || c.When != "" && !settingIDRE.MatchString(c.When) || c.Arguments != nil && !a.accepts(c.Arguments) {
			return errors.New("invalid panel control")
		}
	}
	return nil
}

func (m Manifest) DefaultBindings() []Binding {
	var result []Binding
	for _, id := range slices.Sorted(maps.Keys(m.Actions)) {
		a := m.Actions[id]
		if len(a.Prefixes) > 0 || len(a.WakeWords) > 0 {
			result = append(result, Binding{Action: id, Prefixes: a.Prefixes, WakeWords: a.WakeWords, Arguments: a.VoiceArguments})
		}
	}
	return result
}

// IDs use hyphens but never underscores, making this encoding unambiguous.
func toolName(id, action string) string {
	return "p_" + id + "_" + action
}
