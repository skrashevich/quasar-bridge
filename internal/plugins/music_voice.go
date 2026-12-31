package plugins

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Music bindings are expanded only in the runtime policy. The saved bindings
// keep their placeholders so a settings edit also updates the voice routes.
type musicVoice struct {
	enabled  bool
	names    []string
	suffixes []string
}

func musicNames(s Snapshot) musicVoice {
	m := s.Package.Manifest
	if !m.Media || m.Service != "stdio" {
		return musicVoice{}
	}
	value := func(key string) string {
		// Never interpolate credentials or arbitrary configuration fields.
		if m.Settings[key].Type != "string" {
			return ""
		}
		v, _ := s.Settings[key].(string)
		return strings.Join(strings.Fields(v), " ")
	}
	name := value("service_name")
	if name == "" {
		return musicVoice{enabled: true}
	}
	list := func(items []string, key string) []string {
		for item := range strings.SplitSeq(value(key), ",") {
			if item = strings.TrimSpace(item); item != "" && !slices.Contains(items, item) {
				items = append(items, item)
			}
		}
		return items
	}
	return musicVoice{enabled: true, names: list([]string{name}, "service_aliases"), suffixes: list(nil, "query_suffixes")}
}

// The title must precede the entire source, including the preposition.
// Older catalog players can opt in with an explicit list in their binding
// while keeping their original manifest, settings, and update source.
func (v musicVoice) endings(end string) []string {
	if end == "{query_suffixes}" {
		return v.suffixes
	}
	names := v.names
	if inline, ok := strings.CutPrefix(end, "{music_source:"); ok && strings.HasSuffix(inline, "}") {
		names = strings.Split(strings.TrimSuffix(inline, "}"), ",")
		end = "{music_source}"
	}
	if end == "{music_source}" {
		out := slices.Clone(v.suffixes)
		for _, name := range names {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			for _, prep := range []string{"из ", "с "} {
				out = append(out, prep+name, prep+name+"а", prep+name+" музыки")
			}
			for _, prep := range []string{"на ", "в "} {
				out = append(out, prep+name, prep+name+"е", prep+name+" музыке")
			}
		}
		return out
	}
	var out []string
	if strings.Contains(end, "{service_name}") {
		for _, name := range names {
			out = append(out, strings.Replace(end, "{service_name}", name, 1))
		}
	}
	return out
}

func (v musicVoice) expand(b Binding) (literal, named []string, queryPattern *regexp.Regexp) {
	if !v.enabled {
		return b.Prefixes, nil, nil
	}
	var patterns []string
	for _, phrase := range b.Prefixes {
		start, end, query := strings.Cut(phrase, " {query} ")
		switch {
		case query:
			if b.Arguments["query"] != "" {
				continue
			}
			// Only a complete, named request may claim a common verb.
			endings := v.endings(end)
			if len(endings) == 0 || start == "" {
				continue
			}
			alts := make([]string, len(endings))
			for i, ending := range endings {
				alts[i] = quoteWords(ending)
			}
			verb := quoteWords(start)
			if strings.HasPrefix(end, "{music_source") {
				verb += `(?:\s+(?:песню|трек))?`
			}
			patterns = append(patterns, verb+`\s+(\S.*?)\s+(?:`+strings.Join(alts, "|")+`)`)
		case strings.Contains(phrase, "{service_name}"):
			for _, name := range v.names {
				named = append(named, strings.Replace(phrase, "{service_name}", name, 1))
			}
		default:
			literal = append(literal, phrase)
		}
	}
	if len(patterns) == 0 {
		return literal, named, nil
	}
	// All variable parts are quoted and bounded by manifest and binding limits.
	re := regexp.MustCompile(`(?i)^\s*(?:алиса[,\s]+)?(?:` + strings.Join(patterns, "|") + `)[.!?,\s]*$`)
	return literal, named, re
}

func quoteWords(s string) string {
	return strings.ReplaceAll(regexp.QuoteMeta(s), " ", `\s+`)
}

// Copy arguments per invocation. The same command may run on several speakers.
func musicRequest(b Binding, re *regexp.Regexp, text string) Binding {
	if re == nil {
		return b
	}
	if captures := re.FindStringSubmatch(text); captures != nil {
		for _, query := range captures[1:] {
			if query != "" {
				b.Arguments = maps.Clone(b.Arguments)
				b.Arguments["query"] = strings.Trim(query, " «».,")
				break
			}
		}
	}
	return b
}
