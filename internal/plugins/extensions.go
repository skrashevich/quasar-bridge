package plugins

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

// EnableBackground is called once by the long-running hybrid server. CLI
// probes, approval helpers and route previews must never start background jobs.
func (s *Store) EnableBackground() {
	p := &s.services
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.background = true
		s.backgroundLocked()
	}
}

func (s *Store) backgroundLocked() {
	p := &s.services
	if !p.background {
		return
	}
	var listeners []*service
	for _, r := range p.current {
		if len(r.item.Events) > 0 {
			if r.events == nil {
				r.events = make(chan Request, 16)
			}
			listeners = append(listeners, r)
		}
		if !r.started && (r.item.Autostart || r.events != nil) {
			r.started = true
			go r.runBackground()
		}
	}
	p.subscribers.Store(&listeners)
}

func (r *service) runBackground() {
	if r.item.Platform != nil {
		r.supervisePlatform()
		return
	}
	if r.item.Autostart {
		_, _ = r.call(r.lifetime, Request{Method: "start"})
	}
	if r.events == nil {
		return
	}
	for {
		select {
		case <-r.lifetime.Done():
			return
		case req := <-r.events:
			_, _ = r.call(r.lifetime, req)
		}
	}
}

// Native may notify while holding its stream mutex. Do not block the audio
// path on registry changes or a slow subscriber. Events carry no utterances.
func (s *Store) Notify(ctx context.Context, event string) {
	listeners := s.services.subscribers.Load()
	if listeners == nil {
		return
	}
	for _, r := range *listeners {
		if !slices.Contains(r.item.Events, event) {
			continue
		}
		req := Request{Method: "bridge.event", Event: event}
		if r.item.Context {
			req.Context = bridge.ContextForPlugin(ctx)
		}
		select {
		case r.events <- req:
		default:
		}
	}
}

// Dotted methods are outside the action namespace. They cannot be bound to
// arbitrary tools, phrases or panel controls.
func (r *service) extensionMethod(req Request) (Action, bool) {
	switch req.Method {
	case "playback.event":
		return Action{TimeoutMS: 45000}, req.callback != nil && r.item.Package.Manifest.Media && r.item.Package.Manifest.Playback
	case "bridge.event":
		return Action{TimeoutMS: 2000}, slices.Contains(r.item.Events, req.Event)
	case "memory.recall", "memory.remember":
		return Action{TimeoutMS: 2000}, slices.Contains(r.item.Providers, "memory")
	case "classifier.classify":
		return Action{TimeoutMS: 10000}, slices.Contains(r.item.Providers, "classifier")
	case "llm.chat":
		return Action{TimeoutMS: 60000}, slices.Contains(r.item.Providers, "llm")
	case "tts.synthesize":
		return Action{TimeoutMS: 15000}, slices.Contains(r.item.Providers, "tts")
	}
	return Action{}, false
}

func (s *Store) provider(role string) *service {
	p := &s.services
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, r := range p.current {
		if slices.Contains(r.item.Providers, role) && !s.Catalog.Revoked(r.item.Package.Artifact.SHA256) {
			return r
		}
	}
	return nil
}

func (s *Store) DialogueProviders() (llm.ChatProvider, bridge.MemoryProvider) {
	var chat llm.ChatProvider
	var memory bridge.MemoryProvider
	if r := s.provider("llm"); r != nil {
		chat = r.chat
	}
	if r := s.provider("memory"); r != nil {
		memory = r
	}
	return chat, memory
}

func (r *service) chat(ctx context.Context, messages []llm.Message, tools []llm.Tool) (llm.Message, error) {
	res, err := r.call(ctx, Request{Method: "llm.chat", Messages: messages, Tools: tools})
	if err != nil {
		return llm.Message{}, err
	}
	msg := res.Completion
	if msg == nil || msg.Role != "assistant" || msg.ToolCallID != "" || len(msg.ToolCalls) > 16 || (len(msg.ToolCalls) == 0 && strings.TrimSpace(msg.Content) == "") {
		return llm.Message{}, errors.New("Некорректный ответ модели расширения.")
	}
	for _, call := range msg.ToolCalls {
		if call.ID == "" || call.Type != "function" || !slices.ContainsFunc(tools, func(t llm.Tool) bool { return t.Function.Name == call.Function.Name }) {
			return llm.Message{}, errAction
		}
	}
	return *msg, nil
}

func (r *service) Recall(ctx context.Context, text string) string {
	res, err := r.call(ctx, Request{Method: "memory.recall", Text: text})
	facts, _ := res.Result.(string)
	if err != nil || len(facts) > 8192 {
		return ""
	}
	return facts
}

func (r *service) Remember(ctx context.Context, text, answer string) {
	_, _ = r.call(ctx, Request{Method: "memory.remember", Text: text, Answer: answer})
}

// HasTTS keeps streamed turns on the normal plugin path when a voice is installed.
func (s *Store) Classify(ctx context.Context, text string, commands map[string]string) (bridge.Classification, error) {
	r := s.provider("classifier")
	if r == nil {
		return bridge.Classification{}, errAction
	}
	reply, err := r.call(ctx, Request{Method: "classifier.classify", Text: text, Commands: commands})
	if err != nil {
		return bridge.Classification{}, err
	}
	if reply.Status["state"] != "running" || reply.Classification == nil {
		return bridge.Classification{}, errAction
	}
	return *reply.Classification, nil
}

func (s *Store) HasTTS() bool { return s.provider("tts") != nil }

func (s *Store) Synthesize(ctx context.Context, text string) ([]byte, error) {
	return s.synthesize(ctx, text, false)
}
func (s *Store) SynthesizeLocal(ctx context.Context, text string) ([]byte, error) {
	return s.synthesize(ctx, text, true)
}
func (s *Store) synthesize(ctx context.Context, text string, offline bool) ([]byte, error) {
	r := s.provider("tts")
	if r == nil || offline && len(r.item.Package.Manifest.Uses.Network) > 0 {
		return nil, nil
	}
	res, err := r.call(ctx, Request{Method: "tts.synthesize", Text: text})
	if err != nil {
		return nil, err
	}
	if len(res.Audio) == 0 || len(res.Audio) > 2<<20 {
		return nil, errors.New("Некорректный размер речи.")
	}
	return res.Audio, nil
}

func containsSecret(res Response, values []string) bool {
	if len(values) == 0 {
		return false
	}
	res.Audio = nil
	raw, err := json.Marshal(res)
	if err != nil {
		return true
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return err != io.EOF
		}
		if tok.Kind() != '"' {
			continue
		}
		value := tok.String()
		for _, secret := range values {
			// A short PIN can also be part of ordinary words or schema keys.
			if value == secret || len(secret) >= 4 && strings.Contains(value, secret) {
				return true
			}
		}
	}
}
