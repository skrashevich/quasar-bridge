package plugins

import (
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/platform"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/sound"
)

type ServiceOptions struct {
	Disabled bool
	Config   any // Optional compatibility settings from the host, never its entire config.
}
type servicePool struct {
	outputs     platform.Players
	engine      *bridge.Engine
	listen      bool
	players     []*service
	background  bool
	subscribers atomic.Pointer[[]*service]
	sequence    atomic.Uint64
	mu          sync.RWMutex
	current     map[string]*service
	options     map[string]ServiceOptions
	closed      bool
}
type service struct {
	ready              atomic.Pointer[atomic.Int32]
	manualStop         bool
	store              *Store
	events             chan Request
	started            bool
	mediaState         string // serialized by lock
	output             *sound.Output
	track              *sound.Track
	paused             bool
	progress           playbackProgress
	playbackError      string
	activity           atomic.Uint64
	item               Installation
	key                string
	config             any
	exe, dir, settings string
	lock               chan struct{}
	child              *child
	lifetime           context.Context
	cancel             context.CancelFunc
	failure            string
}

var errUnavailable = errors.New("Служба отключена или изменилась.")
var errAction = errors.New("Недопустимое действие или параметры службы.")

// Called under the registry lock. Unrelated edits must not interrupt a stream.
// Old callbacks retain a snapshot key, never a path to a replacement program.
func (s *Store) SyncServices(base bridge.RoutingConfig, opts map[string]ServiceOptions) {
	p := &s.services
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.options = opts
	old := p.current
	next := map[string]*service{}
	for _, i := range s.state.Installed {
		m := i.Package.Manifest
		if m.Platform != nil && (i.Platform == nil || p.engine == nil) || m.Service == "" || !i.Enabled || opts[m.ID].Disabled || s.ProblemFor(base, i) != "" {
			continue
		}
		key := snapshotKey(i)
		if r := old[m.ID]; r != nil && r.key == key {
			next[m.ID] = r
			delete(old, m.ID)
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		cfg := opts[m.ID].Config
		if cfg == nil {
			cfg = i.runtimeSettings()
		}
		next[m.ID] = &service{store: s,
			item: i, key: key, config: cfg, exe: filepath.Join(s.release(i.Package), "run"),
			dir: filepath.Join(s.root, "data", i.Instance), settings: s.configPath(i),
			lifetime: ctx, cancel: cancel, lock: make(chan struct{}, 1),
		}
	}
	shutdownServices(old)
	p.players = nil
	for _, i := range s.state.Installed {
		if r := next[i.Package.Manifest.ID]; r != nil && i.Package.Manifest.Media {
			p.players = append(p.players, r)
		}
	}
	p.current = next
	s.backgroundLocked()
	p.mu.Unlock()
}
func (s *Store) CloseServices() {
	p := &s.services
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.subscribers.Store(nil)
	shutdownServices(p.current)
	p.current = nil
	p.players = nil
}

func shutdownServices(items map[string]*service) {
	var wg sync.WaitGroup
	for _, r := range items {
		r.cancel()
		wg.Go(r.shutdown)
	}
	wg.Wait()
}
func (r *service) shutdown() {
	r.lock <- struct{}{}
	defer func() { <-r.lock }()
	r.clearTrack()
	if r.child != nil {
		r.child.close(false)
		r.child = nil
	}
}
func (s *Store) service(id string) *service {
	p := &s.services
	p.mu.RLock()
	defer p.mu.RUnlock()
	r := p.current[id]
	if r == nil || s.Catalog.Revoked(r.item.Package.Artifact.SHA256) {
		return nil
	}
	return r
}
func (s *Store) ServiceAvailable(id string) bool { return s.service(id) != nil }
func (s *Store) disabled(id string) bool {
	s.services.mu.RLock()
	defer s.services.mu.RUnlock()
	return s.services.options[id].Disabled
}

func (r *service) call(ctx context.Context, req Request) (Response, error) {
	m := r.item.Package.Manifest
	action, ok := m.Actions[req.Method]
	if !ok {
		action, ok = r.extensionMethod(req)
	}
	if req.Method != "classifier.classify" && req.callback == nil && r.item.Context && req.Context == nil && req.Method != "start" && req.Method != "status" && req.Method != "stop" {
		req.Context = bridge.ContextForPlugin(ctx)
	}
	if !ok || !action.accepts(req.Args) {
		return Response{}, errAction
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(action.TimeoutMS)*time.Millisecond)
	defer cancel()
	stop := context.AfterFunc(r.lifetime, cancel)
	defer stop()
	select {
	case r.lock <- struct{}{}:
	case <-ctx.Done():
		return Response{}, ctx.Err()
	}
	// The media process owns the stream, even when a browser or a voice
	// request goes away. Finish reading its one outstanding reply under
	// the service lock. Callers can still leave immediately.
	if m.Media {
		type result struct {
			response Response
			err      error
		}
		done := make(chan result, 1)
		go func() {
			defer func() { <-r.lock }()
			res, err := r.callLocked(ctx, req)
			done <- result{res, err}
		}()
		select {
		case out := <-done:
			return out.response, out.err
		case <-ctx.Done():
			return Response{}, ctx.Err()
		}
	}
	defer func() { <-r.lock }()
	return r.callLocked(ctx, req)
}

func (r *service) callLocked(ctx context.Context, req Request) (Response, error) {
	m := r.item.Package.Manifest
	if r.lifetime.Err() != nil || ctx.Err() != nil {
		return Response{}, errUnavailable
	}
	if m.Platform != nil && (req.Method == "stop" || req.Method == "start") {
		r.manualStop = req.Method == "stop"
	}
	if r.child != nil {
		select {
		case <-r.child.done:
			r.clearTrack()
			r.child.close(false)
			r.child = nil
			r.failure = "Служба завершилась."
		default:
		}
	}
	if req.callback != nil && (r.child == nil || r.paused || req.callback != r.track || r.output != sound.CurrentOutput(ctx) || r.output.Current.Load() != req.callback) {
		return Response{}, errUnavailable
	}
	if m.Media && (req.Method == "media" || req.Method == "volume") {
		if r.child == nil {
			return Response{}, errUnavailable
		}
		status, err := r.send(ctx, Request{Method: "status"})
		if err != nil || !supportsMedia(status.Status, req) || r.child == nil {
			return Response{}, errUnavailable
		}
	}
	if r.child == nil {
		if req.Method == "status" || req.Method == "stop" || req.Method == "bridge.event" {
			return Response{Status: map[string]any{"state": "stopped", "error": r.failure}, Message: m.Name + " выключен."}, nil
		}
		c, err := r.launch()
		if err != nil {
			r.failure = "Не удалось запустить службу."
			if r.item.Package.Artifact.Format != "" {
				r.failure += " " + err.Error()
			}
			return Response{}, errors.New(r.failure)
		}
		r.child = c
		r.failure = ""
		if req.Method != "start" {
			if _, err := r.send(ctx, Request{Method: "start", Config: r.config}); err != nil {
				return Response{}, err
			}
		}
	}
	if req.Method == "start" {
		req.Config = r.config
	}
	return r.send(ctx, req)
}
func (r *service) send(ctx context.Context, req Request) (Response, error) {
	m := r.item.Package.Manifest
	if m.Playback && m.Media && req.Method != "start" && req.Method != "stop" {
		req.Player = r.player(ctx)
		// A service with one queue cannot control or take focus on a second speaker.
		if out := sound.CurrentOutput(ctx); out != nil && r.output != nil && r.output != out {
			return Response{}, errUnavailable
		}
		if req.Event == "stopped" && sound.CurrentPlayback(ctx).PlayerState != "Stopped" {
			req.Player.OffsetMS = nil
		}
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	transport := ctx
	if m.Media && req.SessionID == "" {
		// A cancelled caller must not close shared pipes. Keep a separate
		// hard limit for a genuinely unresponsive plugin and honour shutdown.
		action, ok := m.Actions[req.Method]
		if !ok {
			action, _ = r.extensionMethod(req)
		}
		var cancel context.CancelFunc
		transport, cancel = context.WithTimeout(r.lifetime, time.Duration(action.TimeoutMS)*time.Millisecond)
		defer cancel()
	}
	res, err := r.child.exchange(transport, m.serviceRequest(req))
	if err != nil {
		r.clearTrack()
		r.child.close(true)
		r.child = nil
		r.failure = "Служба не ответила или вернула неверные данные."
		if errors.Is(transport.Err(), context.DeadlineExceeded) {
			r.failure = "Служба не ответила вовремя. Запустите её снова."
		}
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		return Response{}, errors.New(r.failure)
	}
	if containsSecret(res, r.item.secretValues()) {
		res = Response{}
		err = errors.New("Ответ расширения содержит секретное значение.")
	} else if res.Classification != nil && req.Method != "classifier.classify" || req.Method == "classifier.classify" && res.Playback != nil {
		err = errAction
	} else if (res.Recognition != nil && req.SessionID == "") || (req.SessionID != "" && res.Playback != nil) {
		err = errAction
	} else if res.Audio != nil && req.Method != "tts.synthesize" || res.Completion != nil && req.Method != "llm.chat" {
		err = errAction
	} else if res.Error != "" {
		err = errors.New(res.Error)
	}
	if req.Method == "start" && res.Status["state"] != "running" && err == nil {
		err = errors.New("Служба не запустилась.")
	}
	if req.Method == "start" && err == nil {
		r.servePlatform(r.child)
	}
	if req.Method == "stop" || req.Method == "start" && err != nil || res.Status["state"] == "stopped" {
		r.clearTrack()
		r.child.close(false)
		r.child = nil
		if err != nil {
			r.failure = err.Error()
		}
	}
	if req.Method == "classifier.classify" {
		return res, err
	}
	if req.SessionID != "" {
		// A failed audio exchange may have left unread samples on the
		// separate pipe. Never use that pipe for the next utterance.
		if err != nil && r.child != nil {
			r.clearTrack()
			r.child.close(true)
			r.child = nil
		}
		return res, err
	}
	if res.Playback != nil {
		p := res.Playback
		res.Playback = nil // playback URLs can contain credentials
		if err == nil {
			err = r.play(ctx, req, *p)
			if err != nil && m.Media && m.Playback {
				r.playbackError = "Не удалось передать команду плееру. Проверьте подключение колонки."
			}
		}
	}
	if m.Playback && m.Media {
		r.updatePlayback(req, &res, err, time.Now())
	}
	if err == nil {
		if m.Media && (req.Method == "status" || req.Method == "stop" || res.Status["connected"] != nil) {
			r.observe(ctx, req, res.Status)
		}
		if req.Method == "start" && res.Message == "" {
			res.Message = m.Name + " включён."
		}
		if req.Method == "stop" && res.Message == "" {
			res.Message = m.Name + " выключен."
		}
		if req.Method == "status" && res.Message == "" && res.Status["state"] == "running" {
			res.Message = m.Name + " работает."
		}
		if res.Message == "" {
			res.Message = "Готово."
		}
		if m.Actions[req.Method].SuppressListening {
			reply.SuppressListening(ctx)
		}
	}
	return res, err
}

func (s *Store) CallService(ctx context.Context, id string, req Request) (Response, error) {
	r := s.service(id)
	if r == nil {
		return Response{}, errUnavailable
	}
	return r.call(ctx, req)
}

// Panel requests may poll status or invoke exactly one declared control.
// Bind the entire view to its registry snapshot, including fixed arguments.
func (s *Store) PanelCall(ctx context.Context, id, key string, control *int, args map[string]any) (Response, error) {
	r := s.service(id)
	if r == nil || r.key != key {
		return Response{}, errUnavailable
	}
	if !r.item.Package.Manifest.Media {
		ctx = sound.WithPlayer(ctx, nil)
	}
	panel := r.item.Package.Manifest.Panel
	if panel == nil {
		return Response{}, errUnavailable
	}
	req := Request{Method: "status", Args: args}
	if control != nil {
		if *control < 0 || *control >= len(panel.Controls) {
			return Response{}, errAction
		}
		c := panel.Controls[*control]
		req.Method = c.Action
		if c.Arguments != nil {
			if len(args) > 0 {
				return Response{}, errAction
			}
			req.Args = c.Arguments
		}
		if c.When != "" {
			st, err := r.call(ctx, Request{Method: "status"})
			if err != nil || st.Status[c.When] != true {
				return Response{}, errUnavailable
			}
		}
	}
	return r.call(ctx, req)
}
func (i Installation) ServiceKey() string { return snapshotKey(i) }

// PlatformTools only exposes media for a negotiated player
type PlatformTools struct{ Store *Store }

func (p PlatformTools) Definitions() []llm.Tool { return p.Store.definitions(false) }
func (p PlatformTools) DefinitionsFor(ctx context.Context) []llm.Tool {
	return p.Store.definitions(sound.HasPlayer(ctx))
}
func (p PlatformTools) Call(ctx context.Context, name, raw string) (any, error) {
	return p.Store.callTool(ctx, name, raw, sound.HasPlayer(ctx))
}
func (s *Store) Definitions() []llm.Tool { return s.definitions(true) }
func (s *Store) definitions(player bool) []llm.Tool {
	p := &s.services
	p.mu.RLock()
	defer p.mu.RUnlock()
	var result []llm.Tool
	for _, id := range slices.Sorted(maps.Keys(p.current)) {
		i := p.current[id].item
		if !player && (i.Package.Manifest.Media || i.Package.Manifest.Playback) || s.Catalog.Revoked(i.Package.Artifact.SHA256) {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(i.Package.Manifest.Actions)) {
			a := i.Package.Manifest.Actions[key]
			if a.Tool == "" || slices.Contains(i.DisabledTools, key) {
				continue
			}
			props := map[string]any{}
			required := []string{}
			for _, name := range slices.Sorted(maps.Keys(a.Parameters)) {
				props[name] = a.Parameters[name].schema()
				required = append(required, name)
			}
			result = append(result, llm.Tool{Type: "function", Function: llm.Function{Name: toolName(id, key), Description: a.Tool, Parameters: map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}}})
		}
	}
	return result
}
func (s *Store) Call(ctx context.Context, name, raw string) (any, error) {
	return s.callTool(ctx, name, raw, true)
}
func (s *Store) callTool(ctx context.Context, name, raw string, player bool) (any, error) {
	suffix, ok := strings.CutPrefix(name, "p_")
	id, key, found := strings.Cut(suffix, "_")
	if !ok || !found || len(raw) > 16000 {
		return nil, errAction
	}
	r := s.service(id)
	if r == nil || !player && (r.item.Package.Manifest.Media || r.item.Package.Manifest.Playback) || r.item.Package.Manifest.Actions[key].Tool == "" || slices.Contains(r.item.DisabledTools, key) {
		return nil, errUnavailable
	}
	var args map[string]any
	if json.Unmarshal([]byte(raw), &args) != nil || args == nil {
		return nil, errAction
	}
	return r.call(ctx, Request{Method: key, Args: args})
}

func (s *Store) voice(ctx context.Context, id, key string, binding Binding, text string) (string, error) {
	r := s.service(id)
	if r == nil || r.key != key {
		return "", errUnavailable
	}
	req := Request{Method: binding.Action, Text: text, Args: binding.Arguments}
	if r.item.Context {
		req.Context = bridge.ContextForPlugin(ctx).WithPrefix(text, binding.Prefixes)
	}
	res, err := r.call(ctx, req)
	return res.Message, err
}
