package plugins

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	platform "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

const (
	maxManifestBytes = 64 << 10
	maxArtifactBytes = 16 << 20
)

type Manifest struct {
	Ecosystems          []string            `json:"ecosystems,omitempty"`
	Platform            *platform.Spec      `json:"platform,omitzero"`
	Autostart           bool                `json:"autostart,omitzero"`
	Context             bool                `json:"context,omitzero"`
	Events              []string            `json:"events,omitempty"`
	STT                 *STTSpec            `json:"stt,omitempty"`
	Providers           []string            `json:"providers,omitempty"`
	Playback            bool                `json:"playback,omitzero"`
	Service             string              `json:"service,omitempty"`
	Panel               *Panel              `json:"panel,omitempty"`
	Media               bool                `json:"media,omitzero"`
	Aliases             map[string][]string `json:"aliases,omitempty"`
	Schema              int                 `json:"schema"`
	ID                  string              `json:"id"`
	Name                string              `json:"name"`
	Version             string              `json:"version"`
	Summary             string              `json:"summary"`
	InstallInstructions string              `json:"install_instructions,omitempty"`
	License             string              `json:"license"`
	Protocol            int                 `json:"protocol"`
	DataVersion         int                 `json:"data_version"`
	Uses                Uses                `json:"uses"`
	Actions             map[string]Action   `json:"actions"`
	Settings            map[string]Setting  `json:"settings,omitempty"`
	Artifacts           map[string]Artifact `json:"artifacts"`
}

type Uses struct {
	Storage bool     `json:"storage"`
	Network []string `json:"network"`
}

type Action struct {
	Dialogue          dialogue.ActionMode  `json:"dialogue,omitzero"`
	WakeWords         []string             `json:"wake_words,omitempty"`
	VoiceArguments    map[string]any       `json:"voice_arguments,omitempty"`
	Tool              string               `json:"tool,omitempty"`
	Parameters        map[string]Parameter `json:"parameters,omitempty"`
	Exact             bool                 `json:"exact,omitzero"`
	SuppressListening bool                 `json:"suppress_listening,omitzero"`
	Title             string               `json:"title"`
	Effect            string               `json:"effect"`
	Example           string               `json:"example"`
	Prefixes          []string             `json:"prefixes,omitempty"`
	ClassifierHint    string               `json:"classifier_hint,omitempty"`
	TimeoutMS         int                  `json:"timeout_ms,omitzero"`
}

type Setting struct {
	Type    string   `json:"type"`
	Label   string   `json:"label"`
	Default any      `json:"default,omitzero"`
	Options []string `json:"options,omitempty"`
}

type Artifact struct {
	TreeSHA256   string `json:"tree_sha256,omitzero"`
	Format       string `json:"format,omitzero"`
	Entrypoint   string `json:"entrypoint,omitzero"`
	Storage      string `json:"storage,omitzero"`
	UnpackedSize int64  `json:"unpacked_size,omitzero"`
	MinMemory    int64  `json:"min_memory,omitzero"`
	Audio        string `json:"audio,omitzero"`
	GStreamer    string `json:"gstreamer,omitzero"`

	File   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

var (
	pluginIDRE     = regexp.MustCompile("^[a-z][a-z0-9-]{0,37}$")
	actionIDRE     = regexp.MustCompile("^[a-z][a-z0-9-]{0,22}$")
	settingIDRE    = regexp.MustCompile("^[a-z][a-z0-9_]{0,31}$")
	versionRE      = regexp.MustCompile("^(0|[1-9][0-9]*)([.](0|[1-9][0-9]*)){2}$")
	hostLabelRE    = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
	artifactFileRE = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$")
	sha256RE       = regexp.MustCompile("^[0-9a-f]{64}$")
)

func ValidSHA256(s string) bool { return sha256RE.MatchString(s) }

func validText(s string, limit int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= limit &&
		!strings.ContainsFunc(s, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
		})
}

func label(s string, limit int) bool {
	return strings.TrimSpace(s) != "" && validText(s, limit)
}

// Check nulls and explicit zero values that cannot be distinguished from
// omitted fields after unmarshaling. No manifest property accepts null.
func checkManifestJSON(raw []byte) error {
	if len(raw) > maxManifestBytes {
		return errors.New("plugin.json exceeds 64 KiB")
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	storage, service, requiresService := false, false, false
	for {
		tok, err := dec.ReadToken()
		if err == io.EOF {
			break
		}
		if err != nil || dec.StackDepth() > 8 {
			return errors.New("invalid plugin.json")
		}
		switch tok.Kind() {
		case 'n':
			return errors.New("null in plugin.json")
		case 't', 'f':
			switch dec.StackPointer() {
			case "/uses/storage":
				storage = true
			case "/autostart", "/playback", "/media":
				requiresService = true
			}
		case '"':
			if dec.StackPointer() == "/service" {
				if tok.String() == "" {
					return errors.New("empty plugin service")
				}
				service = true
			}
			// Instructions may span lines. Keep the original text for display.
			if dec.StackPointer() == "/install_instructions" && !label(strings.ReplaceAll(tok.String(), "\n", " "), 2048) {
				return errors.New("invalid install_instructions")
			}
			if tok.String() == "" && dec.StackDepth() == 3 && strings.HasPrefix(string(dec.StackPointer()), "/actions/") && dec.StackPointer().LastToken() == "dialogue" {
				return errors.New("empty action dialogue")
			}
			if tok.String() == "" && dec.StackPointer().LastToken() == "classifier_hint" {
				return errors.New("empty classifier_hint")
			}
		case '0':
			if n, _ := tok.Float(); n == 0 && dec.StackPointer().LastToken() == "timeout_ms" {
				return errors.New("timeout_ms must be positive")
			}
		}
	}
	if requiresService && !service {
		return errors.New("media, playback and autostart require a service")
	}
	if !storage {
		return errors.New("missing uses.storage")
	}
	return nil
}

func ParseManifest(raw []byte) (Manifest, error) {
	if err := checkManifestJSON(raw); err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)); err != nil {
		return Manifest{}, errors.New("invalid or unknown field in plugin.json")
	}
	if !validEcosystems(m.Ecosystems) || m.Platform != nil && len(m.Ecosystems) == 0 {
		return Manifest{}, errors.New("expected distinct ecosystem IDs, required for platform adapters")
	}
	if m.Schema != 1 || m.Protocol != 1 || m.DataVersion < 1 || m.DataVersion > 65535 {
		return Manifest{}, errors.New("unsupported plugin schema, protocol or data_version")
	}
	if !pluginIDRE.MatchString(m.ID) || len(m.Version) > 32 || !versionRE.MatchString(m.Version) ||
		!label(m.Name, 80) || !label(m.Summary, 240) || !label(m.License, 80) {
		return Manifest{}, errors.New("invalid plugin identity, version, summary or license")
	}
	if m.Uses.Network == nil || len(m.Uses.Network) > 12 {
		return Manifest{}, errors.New("invalid uses.network")
	}
	for i, host := range m.Uses.Network {
		if len(host) > 253 || slices.Contains(m.Uses.Network[:i], host) {
			return Manifest{}, errors.New("invalid or repeated network host")
		}
		for part := range strings.SplitSeq(host, ".") {
			if !hostLabelRE.MatchString(part) {
				return Manifest{}, errors.New("invalid network host label")
			}
		}
	}
	if err := m.validateService(); err != nil {
		return Manifest{}, err
	}
	if len(m.Actions) == 0 {
		return Manifest{}, errors.New("missing plugin actions")
	}
	if len(m.Actions) > 24 || len(m.Settings) > 16 || len(m.Artifacts) == 0 {
		return Manifest{}, errors.New("invalid number of actions, settings or artifacts")
	}
	titles, prefixes := map[string]bool{}, map[string]map[string]bool{}
	for key, a := range m.Actions {
		if !actionIDRE.MatchString(key) || !uniqueLabel(titles, a.Title) || !label(a.Example, 160) ||
			(a.Effect != "read" && a.Effect != "write") || a.TimeoutMS < 0 || a.TimeoutMS > 60000 ||
			a.ClassifierHint != "" && !label(a.ClassifierHint, 240) || a.Prefixes != nil && len(a.Prefixes) == 0 || len(a.Prefixes) > 16 {
			return Manifest{}, errors.New("invalid plugin action")
		}
		if a.Dialogue == "" {
			a.Dialogue = dialogue.Preserve
		}
		if !a.Dialogue.Valid() {
			return Manifest{}, fmt.Errorf("invalid dialogue mode for action %s", key)
		}
		if err := validateWakeWords(a.WakeWords); err != nil {
			return Manifest{}, fmt.Errorf("action %s: %w", key, err)
		}
		scopes := a.WakeWords
		if len(scopes) == 0 {
			scopes = []string{""}
		}
		for _, word := range scopes {
			if prefixes[word] == nil {
				prefixes[word] = map[string]bool{}
			}
			for _, p := range a.Prefixes {
				if !uniqueLabel(prefixes[word], p) {
					return Manifest{}, errors.New("invalid or duplicate action prefix")
				}
			}
		}
		if a.TimeoutMS == 0 {
			a.TimeoutMS = 10000
		}
		m.Actions[key] = a
	}
	for key, s := range m.Settings {
		if s.Type == "secret" {
			if s.Default != nil && s.Default != "" {
				return Manifest{}, errors.New("secret defaults must be empty")
			}
			s.Default = ""
			m.Settings[key] = s
		}
		if !settingIDRE.MatchString(key) || !label(s.Label, 80) || (s.Type == "choice") != (s.Options != nil) ||
			s.Options != nil && (len(s.Options) < 1 || len(s.Options) > 20) {
			return Manifest{}, errors.New("invalid plugin setting")
		}
		for i, o := range s.Options {
			if !label(o, 80) || slices.Contains(s.Options[:i], o) {
				return Manifest{}, errors.New("invalid or duplicate setting option")
			}
		}
	}
	if _, err := m.ValidateSettings(nil); err != nil {
		return Manifest{}, err
	}
	names := map[string]bool{"plugin.json": true}
	for target, a := range m.Artifacts {
		if !validTarget(target) || !a.validFor(target, m.Service) {
			return Manifest{}, errors.New("unsupported plugin target or invalid bundle")
		}
		name := strings.ToLower(a.File)
		if !artifactFileRE.MatchString(a.File) || names[name] || a.Size < 1 || a.Size > a.maxSize() || !ValidSHA256(a.SHA256) {
			return Manifest{}, errors.New("invalid or duplicate plugin artifact")
		}
		names[name] = true
	}
	return m, nil
}

func uniqueLabel(seen map[string]bool, s string) bool {
	if !label(s, 80) {
		return false
	}
	key := strings.ToLower(strings.Join(strings.Fields(s), " "))
	if seen[key] {
		return false
	}
	seen[key] = true
	return true
}

func (m Manifest) ValidateSettings(values map[string]any) (map[string]any, error) {
	for key := range values {
		if _, ok := m.Settings[key]; !ok {
			return nil, errors.New("unknown plugin setting")
		}
	}
	out := make(map[string]any, len(m.Settings))
	for key, s := range m.Settings {
		v, ok := values[key]
		if !ok {
			v = s.Default
		}
		if !s.accepts(v) {
			return nil, fmt.Errorf("invalid value for plugin setting %s", key)
		}
		out[key] = v
	}
	return out, nil
}

func (s Setting) accepts(v any) bool {
	switch s.Type {
	case "choice":
		value, ok := v.(string)
		return ok && slices.Contains(s.Options, value)
	case "secret":
		value, ok := v.(string)
		return ok && len(value) <= 4096 && validText(value, 4096)
	case "string":
		value, ok := v.(string)
		return ok && validText(value, 256)
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "integer":
		switch n := v.(type) {
		case int:
			return n >= math.MinInt32 && n <= math.MaxInt32
		case int32:
			return true
		case int64:
			return n >= math.MinInt32 && n <= math.MaxInt32
		case float64:
			return n >= math.MinInt32 && n <= math.MaxInt32 && math.Trunc(n) == n
		}
	}
	return false
}

func (m Manifest) SelectArtifact() (string, Artifact, error) {
	return m.selectFor(CurrentDevice())
}
