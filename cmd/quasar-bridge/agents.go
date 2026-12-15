package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"

	"github.com/skrashevich/quasar-bridge/internal/assistant"
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

// llmAgentConfig describes one extra LLM backend that a routing rule can select
// with "agent". Unset system_prompt, tts_markup and max_output_tokens inherit the
// main llm_* settings; the API key is read only from the environment.
type llmAgentConfig struct {
	BaseURL         string         `json:"base_url"`
	Model           string         `json:"model"`
	API             string         `json:"api,omitempty"`
	APIKeyEnv       string         `json:"api_key_env,omitempty"`
	SystemPrompt    string         `json:"system_prompt,omitempty"`
	TTSMarkup       *bool          `json:"tts_markup,omitempty"`
	AssistantTools  bool           `json:"assistant_tools,omitempty"`
	MaxOutputTokens int            `json:"max_output_tokens,omitempty"`
	ChatParameters  map[string]any `json:"chat_parameters,omitempty"`
}

// llmAgents maps an agent name, as used by routing rules, to its backend.
type llmAgents map[string]llmAgentConfig

var envName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// validateLLMAgents checks llm_agents, fills its defaults and verifies that every
// routing rule names an agent that exists.
func validateLLMAgents(cfg *config) error {
	if len(cfg.LLMAgents) == 0 {
		cfg.LLMAgents = nil
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.LLMAgents)) {
		a := cfg.LLMAgents[name]
		fail := func(reason string) error { return fmt.Errorf("llm_agents.%s: %s", name, reason) }
		if !bridge.ValidAgentName(name) {
			return fmt.Errorf("llm_agents: invalid agent name %q", name)
		}
		if !validEndpoint(a.BaseURL, "http", "https") {
			return fail("invalid base_url")
		}
		if a.Model == "" {
			return fail("model is required")
		}
		if a.API == "" {
			a.API = "chat_completions"
		}
		if a.API != "chat_completions" && a.API != "responses" {
			return fail("api must be chat_completions or responses")
		}
		if a.APIKeyEnv != "" && !envName.MatchString(a.APIKeyEnv) {
			return fail("api_key_env must be an environment variable name")
		}
		if a.MaxOutputTokens == 0 {
			a.MaxOutputTokens = cfg.LLMMaxOutputTokens
		}
		if a.MaxOutputTokens < 0 {
			return fail("max_output_tokens must be positive")
		}
		if len(a.ChatParameters) == 0 {
			a.ChatParameters = nil
		} else {
			if a.API != "chat_completions" {
				return fail("chat_parameters requires api chat_completions")
			}
			if err := llm.ValidateChatParameters(a.ChatParameters); err != nil {
				return fail(err.Error())
			}
		}
		if a.AssistantTools && !cfg.AssistantTools.Enabled {
			return fail("assistant_tools requires assistant_tools.enabled")
		}
		cfg.LLMAgents[name] = a
	}
	for _, rule := range cfg.Routing.Rules {
		if rule.Agent == "" {
			continue
		}
		if _, ok := cfg.LLMAgents[rule.Agent]; !ok {
			return fmt.Errorf("routing rule %q: unknown llm agent %q", rule.Name, rule.Agent)
		}
	}
	return nil
}

// newEngineAgents builds the backends of llm_agents. tools is shared with the
// main assistant and used only by agents that set assistant_tools.
func newEngineAgents(cfg config, tools *assistant.Tools) map[string]*bridge.Agent {
	if len(cfg.LLMAgents) == 0 {
		return nil
	}
	agents := make(map[string]*bridge.Agent, len(cfg.LLMAgents))
	for name, a := range cfg.LLMAgents {
		var key string
		if a.APIKeyEnv != "" {
			if key = os.Getenv(a.APIKeyEnv); key == "" {
				slog.Warn("llm agent api_key_env is not set; requests are sent without a key", "agent", name, "env", a.APIKeyEnv)
			}
		}
		client := &llm.Client{BaseURL: a.BaseURL, Model: a.Model, APIKey: key, API: a.API, MaxOutputTokens: a.MaxOutputTokens, ChatParameters: a.ChatParameters}
		agent := &bridge.Agent{LLM: client, SystemPrompt: a.SystemPrompt, TTSMarkup: cfg.LLMTTSMarkup}
		if a.TTSMarkup != nil {
			agent.TTSMarkup = *a.TTSMarkup
		}
		if a.AssistantTools && tools != nil {
			agent.Assistant = &assistant.Agent{Client: client, Tools: tools, SystemPrompt: cfg.AssistantTools.SystemPrompt, MaxRounds: cfg.AssistantTools.MaxRounds, MaxCalls: cfg.AssistantTools.MaxCalls}
		}
		agents[name] = agent
	}
	return agents
}

// checkLLMAgents sends the same probe as -check-backends does to the main LLM.
// It probes every agent and returns all failures together.
func checkLLMAgents(ctx context.Context, agents map[string]*bridge.Agent, out io.Writer) error {
	var failures []error
	for _, name := range slices.Sorted(maps.Keys(agents)) {
		if _, err := agents[name].LLM.Complete(ctx, []llm.Message{{Role: "user", Content: "Ответь одним словом: связь"}}, false); err != nil {
			failures = append(failures, fmt.Errorf("LLM agent %s: %w", name, err))
			continue
		}
		fmt.Fprintf(out, "LLM agent %s: ok\n", name)
	}
	return errors.Join(failures...)
}
