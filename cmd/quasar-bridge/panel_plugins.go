package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

var errPluginCleanup = errors.New("Изменения применены, но часть файлов не удалось удалить. Проверьте журнал.")

const pluginPrefix = "/diagnostics/api/plugins"
const pluginTTL = 10 * time.Minute

type pluginPanel struct {
	speakers *bridge.SubscriptionMonitor
	c        *configurationControl
	store    *plugins.Store
	secret   []byte
	fetch    chan struct{}
	mu       sync.Mutex
	sessions map[string]*pluginSession
	working  bool
}
type pluginSession struct {
	until       time.Time
	sourceID    string
	source      plugins.Package
	plan        *pendingInstall
	submittedID string
	job         *pluginJob
	upload      *pendingInstall
}

type pendingInstall struct {
	*plugins.Plan
	ID           string `json:"plan_id"`
	Confirmation string `json:"confirmation"`
	revision     string
	expires      time.Time
}
type pluginJob struct {
	ID     string `json:"job_id"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

func newPluginPanel(c *configurationControl) *pluginPanel {
	p := &pluginPanel{c: c, store: plugins.OpenForEcosystem(c.path, c.active.ecosystem()), secret: []byte(rand.Text()), fetch: make(chan struct{}, 2), sessions: map[string]*pluginSession{}}
	if p.store.Problem != "" {
		slog.Warn("plugins_registry_unavailable", "error", p.store.Problem)
	}
	for _, item := range p.store.State().Installed {
		if problem := p.store.ProblemFor(c.active.Routing, item); problem != "" {
			slog.Warn("plugin_unavailable", "plugin", item.Package.Manifest.ID, "error", problem)
		}
	}
	return p
}
func (c *configurationControl) composite(cfg config) config {
	if c.plugins != nil {
		cfg.Routing = c.plugins.store.Compose(cfg.Routing)
	}
	return cfg
}

func (p *pluginPanel) register(register func(string, http.HandlerFunc)) {
	for _, method := range []string{"GET", "POST"} {
		register(method+" "+pluginPrefix+"/{action}", p.handle)
	}
	register("GET "+pluginPrefix+"/jobs/{job}", p.handle)
}

// Only expose word IDs and availability. station-wakeword's settings can also
// contain private webhook URLs and local commands.
func stationWakeWords(path string) map[string]bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 128<<10 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var cfg struct {
		Tag    bool `json:"tag_alice_wakeword"`
		DryRun bool `json:"dry_run"`
		Words  map[string]struct {
			Enabled bool     `json:"enabled"`
			Actions []string `json:"actions"`
		} `json:"words"`
	}
	if json.UnmarshalRead(io.LimitReader(f, 128<<10), &cfg) != nil {
		return nil
	}
	words := make(map[string]bool)
	for id, w := range cfg.Words {
		words[id] = cfg.Tag && !cfg.DryRun && w.Enabled && (len(w.Actions) == 0 || slices.Contains(w.Actions, "alice"))
	}
	return words
}

func (p *pluginPanel) inventory(token string) any {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	var words map[string]bool
	if p.c.active.aliceEnabled() {
		words = stationWakeWords("/data/wakeword/settings.json")
	}
	type entry struct {
		plugins.Installation
		PlatformDevices int32  `json:"platform_devices,omitzero"`
		Problem         string `json:"problem,omitempty"`
		ServiceKey      string `json:"service_key,omitempty"`
		MigratedRelease bool   `json:"migrated_release,omitempty"`
	}
	reg := p.store.State()
	list := make([]entry, 0, len(reg.Installed))
	for _, i := range reg.Installed {
		e := entry{Installation: i.Public(), MigratedRelease: i.Package.Pin.MigratedRelease(), Problem: p.store.ProblemFor(p.c.active.Routing, i)}
		if i.Package.Manifest.Service != "" && p.store.ServiceAvailable(i.Package.Manifest.ID) {
			e.ServiceKey = i.ServiceKey()
			if i.Package.Manifest.Platform != nil {
				e.PlatformDevices = p.store.PlatformDevices(i.Package.Manifest.ID)
			}
		}
		list = append(list, e)
	}
	voice, _ := p.store.VoicePolicy()
	return map[string]any{"ecosystem": p.c.active.ecosystem(), "alice_enabled": p.c.active.aliceEnabled(), "voice": voice, "wake_words": words, "csrf_token": token, "generation": reg.Generation, "installed": list, "routing_revision": p.c.engine.RoutingStatus().Revision, "classifier_enabled": p.c.active.Routing.ClassifierEnabled(), "device": plugins.CurrentDevice(), "free_bytes": p.store.FreeBytes(), "uid": os.Geteuid(), "problem": p.store.Problem}
}
func (p *pluginPanel) catalog() any {
	c := p.store.Catalog
	return map[string]any{
		"entries": c.List(), "status": c.Status(),
		"refresh_due": c.RefreshDue(), "default_catalog": c.IsDefault(),
	}
}

func (p *pluginPanel) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) > 1 || len(sites) == 1 && sites[0] != "same-origin" {
		writeDiagnosticError(w, 403, "Откройте раздел расширений из панели Bridge.")
		return
	}
	token := panelFormToken(w, r, p.secret, "quasar_plugin_session", pluginPrefix)
	action := r.PathValue("action")
	if r.Method == http.MethodGet {
		switch action {
		case "installed":
			writeDiagnosticJSON(w, 200, p.inventory(token))
		case "catalog":
			writeDiagnosticJSON(w, 200, p.catalog())
		default:
			p.mu.Lock()
			defer p.mu.Unlock()
			s := p.sessions[token]
			if s == nil || s.job == nil || s.job.ID != r.PathValue("job") || time.Now().After(s.until) {
				writeDiagnosticError(w, 404, "Задача не найдена.")
				return
			}
			writeDiagnosticJSON(w, 200, *s.job)
		}
		return
	}
	headers := r.Header.Values("X-Quasar-CSRF")
	if token == "" || r.Header.Get("Origin") != diagnosticOrigin(r) || len(headers) != 1 || !hmac.Equal([]byte(token), []byte(headers[0])) {
		writeDiagnosticError(w, 403, "Обновите страницу расширений.")
		return
	}
	if action == "voice" {
		var policy bridge.VoicePolicy
		if !readDiagnosticJSON(w, r, &policy) {
			return
		}
		if err := p.store.SaveVoicePolicy(policy); err != nil {
			writeDiagnosticError(w, 400, err.Error())
			return
		}
		writeDiagnosticJSON(w, 200, policy)
		return
	}
	if action == "recognize" {
		// This is a transcription test only. Do not route, journal or log
		// the sample, transcript or provider error.
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("Content-Type") != "application/octet-stream" {
			writeDiagnosticError(w, http.StatusUnsupportedMediaType, "Ожидается звук PCM 16 кГц, моно.")
			return
		}
		pcm, err := io.ReadAll(http.MaxBytesReader(w, r.Body, plugins.MaxSTTBytes))
		if err != nil || len(pcm) == 0 || len(pcm)%2 != 0 {
			writeDiagnosticError(w, 400, "Выберите запись длительностью до 30 секунд.")
			return
		}
		text, err := p.store.RecognizeSample(r.Context(), r.Header.Get("X-Quasar-Plugin"), r.Header.Get("X-Quasar-Service"), r.Header.Get("X-Quasar-Language"), pcm)
		if err != nil {
			writeDiagnosticError(w, http.StatusConflict, "Не удалось распознать речь. Проверьте настройки и состояние расширения.")
			return
		}
		writeDiagnosticJSON(w, 200, map[string]string{"text": text})
		return
	}
	if action == "service" {
		var req struct {
			ID        string         `json:"id"`
			Key       string         `json:"service_key"`
			Control   *int           `json:"control"`
			Arguments map[string]any `json:"arguments"`
		}
		if !readDiagnosticJSON(w, r, &req) {
			return
		}
		ctx := r.Context()
		if req.Control != nil && !p.store.UsesStationPlayer() {
			ctx = p.store.WithPlatformPlayer(ctx)
		} else if req.Control != nil && p.speakers != nil {
			ctx = p.speakers.WithPlayer(ctx)
		}
		res, err := p.store.PanelCall(ctx, req.ID, req.Key, req.Control, req.Arguments)
		if err != nil {
			writeDiagnosticError(w, http.StatusConflict, err.Error())
			return
		}
		writeDiagnosticJSON(w, 200, res)
		return
	}
	if action == "upload" {
		p.uploadFile(w, r, token)
		return
	}
	if action == "resolve" || action == "refresh" {
		select {
		case p.fetch <- struct{}{}:
			defer func() { <-p.fetch }()
		default:
			writeDiagnosticError(w, 429, "Уже идёт загрузка.")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
		if action == "refresh" {
			if !readDiagnosticJSON(w, r, &struct{}{}) {
				return
			}
			if err := p.store.Catalog.Refresh(ctx); err != nil {
				writeDiagnosticResult(w, nil, err)
				return
			}
			p.c.mu.Lock()
			p.store.RefreshPermissions()
			p.syncServices()
			err := p.c.engine.SetRouting(p.c.composite(p.c.active).Routing)
			p.c.mu.Unlock()
			writeDiagnosticResult(w, p.catalog(), err)
			return
		}
		var body struct {
			Manifest   string `json:"manifest"`
			Repository string `json:"repository"`
			Tree       bool   `json:"tree"`
			CatalogID  string `json:"catalog_id"`
			UpdateID   string `json:"update_id"`
		}
		if !readDiagnosticJSON(w, r, &body) {
			return
		}
		count := 0
		for _, value := range []string{body.Manifest, body.Repository, body.CatalogID, body.UpdateID} {
			if value != "" {
				count++
			}
		}
		if count != 1 || body.Tree && body.Repository == "" {
			writeDiagnosticError(w, 400, "Выберите один источник.")
			return
		}
		pkg := plugins.Package{Catalog: body.CatalogID != ""}
		var err error
		switch {
		case body.Manifest != "":
			pkg, err = plugins.FilePackage([]byte(body.Manifest))
		case pkg.Catalog:
			pkg.Source, err = p.store.Catalog.Resolve(ctx, body.CatalogID)
		case body.UpdateID != "":
			p.c.mu.Lock()
			var installed plugins.Package
			for _, i := range p.store.State().Installed {
				if i.Package.Manifest.ID == body.UpdateID {
					installed = i.Package
					break
				}
			}
			p.c.mu.Unlock()
			if installed.Manifest.ID == "" || installed.Catalog || installed.File {
				writeDiagnosticError(w, 400, "Выберите расширение, установленное напрямую из GitHub.")
				return
			}
			pkg.Source, err = p.store.GitHub.Update(ctx, installed.Source)
		default:
			choices, e := p.store.GitHub.Choices(ctx, body.Repository, body.Tree)
			if e != nil {
				writeDiagnosticResult(w, nil, e)
				return
			}
			if len(choices) > 1 {
				writeDiagnosticJSON(w, 200, map[string]any{"choices": choices})
				return
			}
			pkg.Source, err = p.store.GitHub.Resolve(ctx, choices[0].URL, false)
		}
		if err == nil {
			err = p.store.CheckCompatibility(pkg.Manifest)
		}
		if err != nil {
			writeDiagnosticResult(w, nil, err)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		s := p.session(token)
		if s == nil {
			writeDiagnosticError(w, 429, "Слишком много открытых планов.")
			return
		}
		s.sourceID = rand.Text()
		s.source = pkg
		writeDiagnosticJSON(w, 200, map[string]any{"source_id": s.sourceID, "source": pkg})
		return
	}
	// Decode first so a stalled client never holds a session or config lock.
	var edit plugins.Edit
	var request struct {
		WakeWord string `json:"wake_word,omitempty"`
		PlanID   string `json:"plan_id"`
		Text     string `json:"text,omitempty"`
		Trust    bool   `json:"trust,omitzero"`
	}
	var confirm struct {
		ChallengeID string `json:"challenge_id"`
		Code        string `json:"code"`
	}
	var target any = &request
	if action == "plan" {
		target = &edit
	} else if action == "confirm" {
		target = &confirm
	}
	if !readDiagnosticJSON(w, r, target) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.session(token)
	if s == nil {
		writeDiagnosticError(w, 429, "Слишком много открытых планов.")
		return
	}
	if action == "plan" {
		var pkg plugins.Package
		if edit.Operation == "install" || edit.Operation == "update" {
			if edit.SourceID == "" || s.sourceID != edit.SourceID {
				writeDiagnosticError(w, 410, "Выберите пакет заново.")
				return
			}
			pkg = s.source
		}
		plan, err := p.makePlan(r.Context(), edit, pkg)
		if err != nil {
			pluginError(w, err)
			return
		}
		if s.plan != nil {
			p.cancelChallenge(token, s.plan.ID)
		}
		plan.Confirmation = p.confirmation(r, plan)
		s.plan = plan
		view, details := *plan, *plan.Plan
		details.Item = details.Item.Public()
		view.Plan = &details
		writeDiagnosticJSON(w, 200, view)
		return
	}
	// Retrying after a lost response must return the same job.
	submittedID := request.PlanID
	if action == "confirm" {
		submittedID = confirm.ChallengeID
	}
	if (action == "apply" || action == "confirm") && s.job != nil && s.submittedID == submittedID {
		writeDiagnosticJSON(w, 200, *s.job)
		return
	}
	plan := s.plan
	if plan == nil || time.Now().After(plan.expires) || action != "confirm" && request.PlanID != plan.ID {
		writeDiagnosticError(w, 410, "Откройте план установки заново.")
		return
	}
	switch action {
	case "preview":
		if validDiagnosticText(w, request.Text) {
			writeDiagnosticJSON(w, 200, plan.Policy.Preview(request.Text, request.WakeWord))
		}
	case "apply", "challenge":
		if !request.Trust && !plan.Removes() && plan.Operation != "disable" {
			writeDiagnosticError(w, 400, "Подтвердите доверие к автору программы.")
			return
		}
		if p.working {
			writeDiagnosticError(w, 409, "Дождитесь завершения текущей операции.")
			return
		}
		if action == "apply" {
			if plan.Confirmation != "web" || p.confirmation(r, plan) != "web" {
				writeDiagnosticError(w, 403, "Подтвердите действие кодом с колонки.")
				return
			}
			p.startJob(w, s, plan, submittedID)
			return
		}
		if plan.Confirmation != "voice" {
			writeDiagnosticError(w, 400, "Для этого действия код не нужен. Обновите страницу.")
			return
		}
		// Audio playback can take seconds. Other sessions can still view inventory.
		p.mu.Unlock()
		ticket, err := p.c.approvals.begin(r.Context(), p.c.path, token, commandEdit{Action: "plugin", ID: plan.ID})
		p.mu.Lock()
		if err != nil {
			writeApprovalError(w, err)
			return
		}
		if s.plan != plan {
			p.cancelChallenge(token, plan.ID)
			writeApprovalError(w, errExpiredChallenge)
			return
		}
		writeDiagnosticJSON(w, 200, ticket)
	case "cancel":
		p.cancelChallenge(token, plan.ID)
		s.plan = nil
		writeDiagnosticJSON(w, 200, map[string]string{"status": "cancelled"})
	case "confirm":
		if p.working {
			writeDiagnosticError(w, 409, "Дождитесь завершения текущей операции.")
			return
		}
		approved, err := p.c.approvals.finish(p.c.path, token, confirm.ChallengeID, confirm.Code, false)
		if err != nil {
			writeApprovalError(w, err)
			return
		}
		if approved.ID != plan.ID || approved.Action != "plugin" {
			writeApprovalError(w, errExpiredChallenge)
			return
		}
		p.startJob(w, s, plan, submittedID)
	default:
		writeDiagnosticError(w, 404, "Неизвестное действие.")
	}
}

// The browser cannot choose its trust level. Only the exact embedded
// packages are available without a spoken challenge over the network.
// A local, unprivileged desktop installation can also work without Alice.
func (p *pluginPanel) confirmation(r *http.Request, plan *pendingInstall) string {
	_, local := diagnosticClient(r)
	if local && os.Geteuid() != 0 || p.store.Catalog.IsBundled(plan.Item.Package) {
		return "web"
	}
	return "voice"
}

func (p *pluginPanel) cancelChallenge(token, id string) {
	a := &p.c.approvals
	a.mu.Lock()
	defer a.mu.Unlock()
	if ch := a.pending; ch != nil && ch.session == token && ch.edit.Action == "plugin" && ch.edit.ID == id {
		a.pending = nil
	}
}

// Called with p.mu held after validating the session and its exact plan.
func (p *pluginPanel) startJob(w http.ResponseWriter, s *pluginSession, plan *pendingInstall, submittedID string) {
	job := &pluginJob{ID: rand.Text(), Status: "running"}
	s.plan = nil
	s.job = job
	s.submittedID = submittedID
	s.upload = nil
	if plan.Downloads() && plan.Item.Package.File {
		job.Status = "upload"
		s.upload = plan
	} else {
		p.working = true
		go p.execute(job, plan, nil)
	}
	writeDiagnosticJSON(w, 202, *job)
}

// Accept bytes only for the approved, unexpired plan in this browser session.
// Stream directly into staging without holding either session or config locks.
func (p *pluginPanel) uploadFile(w http.ResponseWriter, r *http.Request, token string) {
	p.mu.Lock()
	s := p.sessions[token]
	if s == nil || s.upload == nil || s.job.ID != r.Header.Get("X-Quasar-Job") || time.Now().After(s.upload.expires) {
		p.mu.Unlock()
		writeDiagnosticError(w, 410, "Подтвердите установку заново.")
		return
	}
	if p.working {
		p.mu.Unlock()
		writeDiagnosticError(w, 409, "Дождитесь завершения текущей операции.")
		return
	}
	plan, job := s.upload, s.job
	s.upload = nil
	job.Status = "running"
	p.working = true
	p.mu.Unlock()
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(90 * time.Second))
	defer controller.SetReadDeadline(time.Time{})
	p.execute(job, plan, http.MaxBytesReader(w, r.Body, plan.Item.Package.Artifact.Size+1))
	writeDiagnosticJSON(w, 200, *job)
}

func (p *pluginPanel) session(token string) *pluginSession {
	now := time.Now()
	for k, s := range p.sessions {
		if now.After(s.until) {
			delete(p.sessions, k)
		}
	}
	s := p.sessions[token]
	if s == nil {
		if len(p.sessions) >= 16 {
			return nil
		}
		s = &pluginSession{}
		p.sessions[token] = s
	}
	s.until = now.Add(pluginTTL)
	return s
}

func pluginError(w http.ResponseWriter, err error) {
	if errors.Is(err, plugins.ErrChanged) {
		writeDiagnosticError(w, http.StatusConflict, err.Error())
		return
	}
	writeDiagnosticResult(w, nil, err)
}

func (p *pluginPanel) makePlan(ctx context.Context, e plugins.Edit, pkg plugins.Package) (*pendingInstall, error) {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	cfg, _, err := p.c.routingForEdit(ctx, e.RoutingRevision)
	if err != nil {
		return nil, err
	}
	plan, err := p.store.Plan(cfg.Routing, e, pkg)
	if err != nil {
		return nil, err
	}
	return &pendingInstall{ID: rand.Text(), Plan: plan, revision: e.RoutingRevision, expires: time.Now().Add(pluginTTL)}, nil
}

func (p *pluginPanel) execute(job *pluginJob, plan *pendingInstall, upload io.Reader) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	err := p.apply(ctx, plan, upload)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.working = false
	job.Status = "done"
	if err != nil {
		if !errors.Is(err, errPluginCleanup) {
			job.Status = "failed"
		}
		job.Error = err.Error()
	}
	slog.Info("plugin_operation", "operation", plan.Operation, "plugin", plan.Item.Package.Manifest.ID, "version", plan.Item.Package.Manifest.Version, "status", job.Status)
}
func (p *pluginPanel) apply(ctx context.Context, plan *pendingInstall, upload io.Reader) error {
	var stage string
	if plan.Downloads() {
		var err error
		stage, err = p.store.StageWithReader(ctx, plan.Item.Package, upload)
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
	}
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	if _, _, err := p.c.routingForEdit(ctx, plan.revision); err != nil {
		return err
	}
	if time.Now().After(plan.expires) {
		return errExpiredChallenge
	}
	if err := p.importLegacySettings(ctx, plan.Plan, stage); err != nil {
		return err
	}
	if err := p.store.Commit(plan.Plan, stage); err != nil {
		return err
	}
	p.syncServices()
	p.c.engine.PublishRouting(plan.Policy)
	err := p.store.Cleanup(plan.Plan)
	if plan.Removes() && plan.Item.Package.Manifest.ID == "airplay" && plan.Item.Package.Manifest.Service != "" {
		err = errors.Join(err, cleanAirPlayCache(p.c.active.AirPlay.DataDir))
	}
	if err != nil {
		slog.Warn("plugin_cleanup_failed", "plugin", plan.Item.Package.Manifest.ID, "error", err)
		return errPluginCleanup
	}
	return nil
}

// Called at startup and under the configuration lock after a registry change.
// Stop the previous executable before its release can be pruned.
func (p *pluginPanel) syncServices() {
	cfg := p.c.active
	var opts map[string]plugins.ServiceOptions
	if p.legacyReceiver() {
		opts = map[string]plugins.ServiceOptions{"airplay": {Disabled: cfg.AirPlay.Disabled, Config: cfg.AirPlay}}
	}
	p.store.SyncServices(cfg.Routing, opts)
}
