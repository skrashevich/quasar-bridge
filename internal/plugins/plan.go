package plugins

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
)

var errRevoked = errors.New("Эта версия расширения отозвана.")
var ErrChanged = errors.New("Состояние расширений изменилось. Откройте план заново.")

type Edit struct {
	Grants
	DisabledTools   []string       `json:"disabled_tools,omitempty"`
	Operation       string         `json:"operation"`
	ID              string         `json:"id"`
	SourceID        string         `json:"source_id,omitempty"`
	Settings        map[string]any `json:"settings,omitempty"`
	Bindings        []Binding      `json:"bindings,omitempty"`
	Generation      uint64         `json:"generation"`
	RoutingRevision string         `json:"routing_revision"`
}
type Plan struct {
	Operation string                `json:"operation"`
	Item      Installation          `json:"installation"`
	Warnings  []string              `json:"warnings"`
	FreeBytes int64                 `json:"free_bytes"`
	Policy    *bridge.RoutingPolicy `json:"-"`
	next      Registry
}

func (p *Plan) Downloads() bool { return p.Operation == "install" || p.Operation == "update" }
func (p *Plan) Removes() bool   { return p.Operation == "remove" || p.Operation == "purge" }

// station-wakeword tags the exact ID, not the display name.
func validateWakeWords(words []string) error {
	if words != nil && (len(words) == 0 || len(words) > 16) {
		return errors.New("Укажите от одного до шестнадцати ID слов активации.")
	}
	for i, id := range words {
		if !label(id, 80) || strings.ContainsFunc(id, unicode.IsSpace) {
			return errors.New("ID слова активации должен содержать от 1 до 80 символов без пробелов.")
		}
		if slices.Contains(words[:i], id) {
			return fmt.Errorf("Слово активации «%s» указано дважды.", id)
		}
	}
	return nil
}

// Keep policy independent of voice bindings. Media and volume can be
// selected by the active player even when no explicit phrase is configured.
func (s Snapshot) requestedDialogue(id string) dialogue.ActionMode {
	return cmp.Or(s.DialogueOverrides[id], s.Package.Manifest.Actions[id].Dialogue, dialogue.Preserve)
}

func (s Snapshot) dialogueMode(id string) dialogue.ActionMode {
	mode := s.requestedDialogue(id)
	if mode == dialogue.Append && !slices.Contains(s.AppendActions, id) {
		return dialogue.Preserve
	}
	return mode
}

func validateSnapshot(s Snapshot) error {
	m := s.Package.Manifest
	if err := s.validatePlatformGrant(); err != nil {
		return err
	}
	if s.Autostart && !m.Autostart || s.Context && !m.Context || !subset(s.Events, m.Events) || !subset(s.Providers, m.Providers) {
		return errors.New("Запрошенные возможности отсутствуют в манифесте.")
	}
	if _, err := s.Package.Manifest.ValidateSettings(s.runtimeSettings()); err != nil {
		return err
	}
	for id, mode := range s.DialogueOverrides {
		if _, ok := m.Actions[id]; !ok || !mode.Valid() {
			return errors.New("Проверьте действие и режим диалога.")
		}
	}
	for n, id := range s.AppendActions {
		if _, ok := m.Actions[id]; !ok || s.requestedDialogue(id) != dialogue.Append || slices.Contains(s.AppendActions[:n], id) {
			return errors.New("Проверьте разрешения на добавление реплик в диалог.")
		}
	}
	for n, id := range s.DisabledTools {
		if s.Package.Manifest.Actions[id].Tool == "" || slices.Contains(s.DisabledTools[:n], id) {
			return errors.New("Неизвестный или повторный инструмент.")
		}
	}
	used := map[string]bool{}
	for _, b := range s.Bindings {
		if _, ok := s.Package.Manifest.Actions[b.Action]; !ok || used[b.Action] {
			return errors.New("Неизвестное или повторное действие.")
		}
		if !s.Package.Manifest.Actions[b.Action].accepts(b.Arguments) {
			return errors.New("Проверьте параметры голосовой команды.")
		}
		used[b.Action] = true
		if err := validateWakeWords(b.WakeWords); err != nil {
			return err
		}
		if len(b.WakeWords) > 0 && b.ClassifierHint != "" {
			return errors.New("Для действия со словом активации отключите выбор классификатором.")
		}
		if len(b.Prefixes) > 16 || len(b.Prefixes) == 0 && len(b.WakeWords) == 0 && b.ClassifierHint == "" {
			return errors.New("Укажите слово активации, до шестнадцати фраз или описание для классификатора.")
		}
		if b.ClassifierHint != "" && !label(b.ClassifierHint, 240) {
			return errors.New("Проверьте подсказку классификатора.")
		}
		for _, p := range b.Prefixes {
			if !label(p, 80) || p != strings.TrimSpace(p) {
				return errors.New("Проверьте начало фразы.")
			}
		}
	}
	if s.Enabled && s.Package.Manifest.Service == "" && len(s.Bindings) == 0 {
		return errors.New("Сначала выберите действия.")
	}
	return nil
}

func conflict(base bridge.RoutingConfig, item Installation) error {
	for action := range item.Package.Manifest.Actions {
		id := commandID(item.Package.Manifest.ID, action)
		if _, exists := base.Commands[id]; exists || slices.ContainsFunc(base.Rules, func(r bridge.RoutingRule) bool { return r.Name == id }) {
			return fmt.Errorf("Имя %s занято ручной командой или правилом.", id)
		}
	}
	return nil
}

func (s *Store) ProblemFor(base bridge.RoutingConfig, i Installation) string {
	if err := s.CheckCompatibility(i.Package.Manifest); err != nil {
		return err.Error()
	}
	if reason := s.broken[i.Package.Manifest.ID]; reason != "" {
		return reason
	}
	if reason := s.Catalog.RevocationReason(i.Package.Artifact.SHA256); reason != "" {
		return "Запуск заблокирован. " + reason
	}
	if err := conflict(base, i); err != nil {
		return err.Error()
	}
	return ""
}

// ServicePath returns only the current, enabled and verified service.
func (s *Store) ServicePath(name string) string {
	for _, i := range s.state.Installed {
		pkg := i.Package
		if i.Enabled && s.CheckCompatibility(pkg.Manifest) == nil && pkg.Manifest.Service != "" && pkg.Manifest.ID == name && s.broken[pkg.Manifest.ID] == "" && !s.Catalog.Revoked(pkg.Artifact.SHA256) {
			return filepath.Join(s.release(pkg), "run")
		}
	}
	return ""
}

// Compose only appends to a detached copy. Never write this composite back to config.json.
func (s *Store) Compose(base bridge.RoutingConfig) bridge.RoutingConfig {
	if s == nil {
		return base
	}
	return s.compose(base, s.state, "")
}
func (s *Store) compose(base bridge.RoutingConfig, reg Registry, replacing string) bridge.RoutingConfig {
	if len(reg.Installed) == 0 {
		return base
	}
	cfg := base
	cfg.PluginGeneration = reg.Generation
	cfg.Commands = maps.Clone(base.Commands)
	cfg.Rules = slices.Clip(base.Rules)
	var named []bridge.RoutingRule
	cfg.Classifier.Commands = maps.Clone(base.Classifier.Commands)
	if cfg.Commands == nil {
		cfg.Commands = map[string]bridge.RoutingCommand{}
	}
	if cfg.Classifier.Commands == nil {
		cfg.Classifier.Commands = map[string]string{}
	}
	for _, i := range reg.Installed {
		p := i.Package
		if !i.Enabled || p.Manifest.Platform != nil || p.Manifest.Service != "" && s.disabled(p.Manifest.ID) || p.Manifest.ID != replacing && s.ProblemFor(base, i) != "" {
			continue
		}
		exe := filepath.Join(s.release(p), "run")
		key := snapshotKey(i)
		run := bridge.PluginRun{
			NeedsPlayer: p.Manifest.Playback || p.Manifest.Media,
			Offline:     len(p.Manifest.Uses.Network) == 0,
			Context:     i.Context, Secrets: i.secretValues(),
			Directory: filepath.Join(s.root, "data", i.Instance),
			Settings:  s.configPath(i), Version: p.Manifest.Version,
			Acquire: func(ctx context.Context) (context.Context, context.CancelFunc, error) {
				return s.acquire(ctx, i.Instance, key, p.Artifact.SHA256)
			},
		}
		names := musicNames(i.Snapshot)
		for _, binding := range i.Bindings {
			literal, prefixes, query := names.expand(binding)
			b := binding
			b.Prefixes = slices.Concat(literal, prefixes)
			id := commandID(p.Manifest.ID, b.Action)
			if query != nil {
				named = append(named, bridge.RoutingRule{Name: id + ".query", Route: "command", Command: id, Match: bridge.RoutingMatch{Regex: query.String(), WakeWords: b.WakeWords}})
			}
			runCopy := run
			runCopy.Prefixes = b.Prefixes
			runCopy.Dialogue = i.dialogueMode(b.Action)
			cmd := bridge.RoutingCommand{Path: exe, Args: []string{b.Action}, TimeoutMS: p.Manifest.Actions[b.Action].TimeoutMS, Plugin: &runCopy}
			if p.Target == "linux-sh" {
				cmd.Path = "/bin/sh"
				cmd.Args = []string{exe, b.Action}
			}
			if p.Manifest.Service != "" {
				runCopy.Service = func(ctx context.Context, text string) (string, error) {
					return s.voice(ctx, p.Manifest.ID, key, musicRequest(b, query, text), text)
				}
			}
			cfg.Commands[id] = cmd
			prefixRule := func(name string, phrases []string) bridge.RoutingRule {
				match := bridge.RoutingMatch{StartsWithAny: phrases, WakeWords: b.WakeWords}
				if len(phrases) > 0 && p.Manifest.Actions[b.Action].Exact {
					match.ExactPlugin = true
					match.Aliases = p.Manifest.Aliases
				}
				return bridge.RoutingRule{Name: name, Route: "command", Command: id, Match: match}
			}
			if len(prefixes) > 0 {
				rule := prefixRule(id+".name", prefixes)
				if !rule.Match.ExactPlugin {
					alts := make([]string, len(prefixes))
					for i, prefix := range prefixes {
						alts[i] = quoteWords(prefix)
					}
					rule.Match.Regex = `^(?:` + strings.Join(alts, "|") + `)(?:[,.!?\s]|$)`
				}
				named = append(named, rule)
			}
			if len(literal) > 0 || len(binding.Prefixes) == 0 && len(b.WakeWords) > 0 {
				cfg.Rules = append(cfg.Rules, prefixRule(id, literal))
			}
			if b.ClassifierHint != "" && len(b.WakeWords) == 0 {
				cfg.Classifier.Commands[id] = b.ClassifierHint
			}
		}
	}
	// An explicit service name disambiguates titles even when they contain
	// words like "свет" or "трек". Preserve rules before the stock catchalls.
	if len(named) > 0 {
		n := slices.IndexFunc(base.Rules, func(rule bridge.RoutingRule) bool {
			return rule.Name == "home_devices" || rule.Name == "yandex_services"
		})
		if n < 0 {
			n = len(base.Rules)
		}
		cfg.Rules = slices.Insert(cfg.Rules, n, named...)
	}
	return cfg
}

func newer(version, old string) bool {
	if !versionRE.MatchString(old) || !versionRE.MatchString(version) {
		return false
	}
	b := strings.Split(old, ".")
	for i, n := range strings.Split(version, ".") {
		if n != b[i] {
			return len(n) > len(b[i]) || len(n) == len(b[i]) && n > b[i]
		}
	}
	return false
}

func (s *Store) Plan(base bridge.RoutingConfig, e Edit, pkg Package) (*Plan, error) {
	if s.Problem != "" {
		return nil, errors.New(s.Problem)
	}
	if e.Generation != s.state.Generation {
		return nil, ErrChanged
	}
	p := &Plan{Operation: e.Operation, FreeBytes: s.FreeBytes(), next: s.state}
	p.next.Generation++
	p.next.Installed = slices.Clone(s.state.Installed)
	idx := s.state.index(e.ID)
	if (idx < 0) != (e.Operation == "install") {
		return nil, errors.New("Расширение уже установлено либо отсутствует.")
	}
	var i Installation
	if idx >= 0 {
		i = s.state.Installed[idx]
	}
	if p.Downloads() {
		if pkg.Manifest.ID != e.ID || pkg.Manifest.ID == "" {
			return nil, errors.New("Источник не соответствует ID расширения.")
		}
		if pkg.Catalog {
			if err := s.Catalog.Check(pkg.Source); err != nil {
				return nil, err
			}
		}
		if s.Catalog.Revoked(pkg.Artifact.SHA256) {
			return nil, errRevoked
		}
		if err := pkg.Artifact.checkResources(p.FreeBytes); err != nil {
			return nil, err
		}
	}
	switch e.Operation {
	case "install":
		if len(s.state.Installed) >= 64 {
			return nil, errors.New("Достигнут лимит установленных расширений.")
		}
		i.Instance = newInstance()
		i.Package = pkg
		i.Enabled = pkg.Manifest.Service != "" || len(e.Bindings) > 0
		idx = len(p.next.Installed)
		p.next.Installed = append(p.next.Installed, i)
	case "update":
		old := i.Package
		fromBundle := s.Catalog.IsBundled(old) && pkg.Catalog && s.Catalog.IsDefault() &&
			officialSource(pkg.Pin.Repository, pkg.Pin.RepositoryID, pkg.Pin.OwnerID)
		if (old.Manifest.Service == "") != (pkg.Manifest.Service == "") || old.File != pkg.File || old.Catalog != pkg.Catalog || !(sameSource(old.Pin, pkg.Pin) || fromBundle) {
			return nil, errors.New("Изменился источник, папка, формат тега или владелец расширения.")
		}
		if !newer(pkg.Manifest.Version, old.Manifest.Version) {
			return nil, errors.New("Для обновления нужна более новая версия.")
		}
		if old.Manifest.DataVersion != pkg.Manifest.DataVersion {
			return nil, errors.New("Новая версия использует несовместимый формат данных.")
		}
		previous := i.Snapshot
		previous.Platform = nil // rollback must not restore an old binding
		i.Previous = &previous
		i.Package = pkg
	case "configure":
	case "enable":
		i.Enabled = true
	case "disable":
		i.Enabled = false
	case "remove", "purge":
		p.next.Installed = slices.Delete(p.next.Installed, idx, idx+1)
	case "rollback":
		if i.Previous == nil {
			return nil, errors.New("Нет предыдущей версии.")
		}
		prev := *i.Previous
		prev.Platform = nil
		if (prev.Package.Manifest.Service == "") != (i.Package.Manifest.Service == "") || prev.Package.Manifest.ID != e.ID || prev.Package.Manifest.DataVersion != i.Package.Manifest.DataVersion {
			return nil, errors.New("Предыдущая версия несовместима.")
		}
		if err := s.loadSecrets(&prev, i.Instance); err != nil {
			return nil, err
		}
		prev.Enabled = i.Enabled
		i.Snapshot = prev
		i.Previous = nil
		if err := s.verify(prev, i.Instance); err != nil {
			return nil, err
		}
	case "move_up", "move_down":
		other := idx - 1
		if e.Operation == "move_down" {
			other = idx + 1
		}
		if other < 0 || other >= len(p.next.Installed) {
			return nil, errors.New("Нельзя переместить расширение дальше.")
		}
		p.next.Installed[idx], p.next.Installed[other] = p.next.Installed[other], i
		idx = other
	default:
		return nil, errors.New("Неизвестная операция с расширением.")
	}
	if p.Downloads() || e.Operation == "configure" {
		if err := i.setSettings(e.Settings); err != nil {
			return nil, err
		}
		if p.Downloads() && e.Platform != nil {
			return nil, errors.New("Сначала установите адаптер, затем отдельно разрешите подключение устройств.")
		}
		i.Grants = e.Grants
		i.Bindings = e.Bindings
		i.DisabledTools = e.DisabledTools
		if e.Operation == "install" && i.Package.Manifest.Service != "" && e.Bindings == nil {
			i.Bindings = i.Package.Manifest.DefaultBindings()
		}
		if i.Package.Manifest.Service == "" && len(i.Bindings) == 0 {
			i.Enabled = false
		}
	}
	replace := ""
	if !p.Removes() {
		if e.Operation != "disable" {
			if err := s.CheckCompatibility(i.Package.Manifest); err != nil {
				return nil, err
			}
			if err := conflict(base, i); err != nil {
				return nil, err
			}
			if s.Catalog.Revoked(i.Package.Artifact.SHA256) {
				return nil, errRevoked
			}
			if err := validateSnapshot(i.Snapshot); err != nil {
				return nil, err
			}
			if !p.Downloads() && e.Operation != "rollback" && s.broken[e.ID] != "" {
				return nil, errors.New(s.broken[e.ID])
			}
			replace = e.ID
		}
		p.next.Installed[idx] = i
	}
	if isReceiver(i.Package.Manifest) {
		p.next.AirPlayManaged = true
	}
	p.Item = i
	if i.Platform != nil && i.Enabled && !p.Removes() {
		p.Warnings = append(p.Warnings, "Адаптер сможет отправлять запросы от привязанных устройств, запускать команды, обращаться к модели и управлять умным домом.")
	}
	if !p.Removes() && i.Enabled && i.Package.Manifest.Service != "" {
		// Leave room for the host tools in providers limited to 128 functions.
		count := 0
		owners := map[string]string{}
		for _, item := range p.next.Installed {
			if !item.Enabled {
				continue
			}
			for _, role := range item.Providers {
				if owner := owners[role]; owner != "" {
					return nil, fmt.Errorf("Сначала отключите роль %s у расширения %s.", role, owner)
				}
				owners[role] = item.Package.Manifest.ID
			}
			for key, a := range item.Package.Manifest.Actions {
				if a.Tool != "" && !slices.Contains(item.DisabledTools, key) {
					count++
				}
			}
		}
		if count > 96 {
			return nil, errors.New("Выбрано больше 96 инструментов расширений. Выключите часть инструментов модели.")
		}
	}
	candidate := s.compose(base, p.next, replace)
	if !p.Removes() && i.Enabled {
		if err := bridge.CheckPluginWakeWords(candidate); err != nil {
			return nil, err
		}
	}
	policy, err := bridge.CompileRouting(candidate)
	if err != nil {
		return nil, err
	}
	p.Policy = policy
	if i.Enabled && !p.Removes() {
		for _, b := range i.Bindings {
			if b.ClassifierHint != "" && !base.ClassifierEnabled() {
				p.Warnings = append(p.Warnings, "Классификатор выключен в настройках маршрутизации.")
			}
			if len(b.WakeWords) > 0 {
				if len(b.Prefixes) == 0 {
					p.Warnings = append(p.Warnings, fmt.Sprintf("Действие «%s» получит все обычные запросы после слов активации «%s».", i.Package.Manifest.Actions[b.Action].Title, strings.Join(b.WakeWords, "», «")))
				}
				continue
			}
			for _, prefix := range b.Prefixes {
				d := policy.Preview(prefix, "")
				if d.Rule != "" && d.Command != commandID(e.ID, b.Action) {
					p.Warnings = append(p.Warnings, fmt.Sprintf("Фразу «%s» перехватит правило «%s».", prefix, d.Rule))
				}
			}
		}
	}
	return p, nil
}

// Commit is called under the same lock as config edits after rechecking the
// routing revision. Stage must already be on the registry filesystem.
func (s *Store) Commit(p *Plan, stage string) error {
	if p.next.Generation != s.state.Generation+1 {
		return ErrChanged
	}
	i := p.Item
	if !p.Removes() && p.Operation != "disable" {
		if s.Catalog.Revoked(i.Package.Artifact.SHA256) {
			return errRevoked
		}
		if p.Downloads() && i.Package.Catalog {
			if err := s.Catalog.Check(i.Package.Source); err != nil {
				return err
			}
		}
		if err := s.prepare(i, stage); err != nil {
			return err
		}
	}
	if p.Removes() {
		s.gate.Lock()
		defer s.gate.Unlock()
		if _, busy := s.running[i.Instance]; busy {
			return errors.New("Расширение занято. Повторите удаление после завершения запроса.")
		}
	}
	if err := s.persist(p.next); err != nil {
		return err
	}
	if p.Operation != "disable" {
		delete(s.broken, i.Package.Manifest.ID)
	}
	if p.Removes() {
		delete(s.allowed, i.Instance)
	} else {
		s.activate()
	}
	return nil
}

// Cleanup is deliberately separate. A failure to remove old files must never
// roll back a committed registry or prevent publication of the new policy.
func (s *Store) Cleanup(p *Plan) error {
	i := p.Item
	if !p.Removes() {
		if p.Operation == "disable" {
			return nil
		}
		return s.prune(i)
	}
	var err error
	if p.Operation == "purge" {
		err = os.RemoveAll(filepath.Join(s.root, "data", i.Instance))
	}
	if !pluginIDRE.MatchString(i.Package.Manifest.ID) {
		return errors.Join(err, errors.New("Некорректный ID."))
	}
	return errors.Join(err, os.RemoveAll(filepath.Join(s.root, "settings", i.Instance)), os.RemoveAll(filepath.Join(s.root, "releases", i.Package.Manifest.ID)))
}

// Retain only the installed and rollback snapshots. An in-flight invocation
// may still use older files. In that case defer GC to the next edit.
func (s *Store) prune(item Installation) error {
	s.gate.Lock()
	_, busy := s.running[item.Instance]
	s.gate.Unlock()
	if busy {
		return nil
	}
	releases := filepath.Join(s.root, "releases", item.Package.Manifest.ID)
	configs := filepath.Dir(s.configPath(item))
	keep := map[string]bool{item.Package.Pin.ManifestSHA256: true, filepath.Base(s.configPath(item)): true}
	if prev := item.Previous; prev != nil {
		keep[prev.Package.Pin.ManifestSHA256] = true
		keep[filepath.Base(s.configPath(Installation{Instance: item.Instance, Snapshot: *prev}))] = true
	}
	for _, dir := range []string{releases, configs} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if keep[name] {
				continue
			}
			if dir == configs {
				stem, ok := strings.CutSuffix(name, ".json")
				if !ok || !ValidSHA256(stem) || e.IsDir() {
					continue
				}
			} else if !ValidSHA256(name) || !e.IsDir() {
				continue
			}
			if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}
