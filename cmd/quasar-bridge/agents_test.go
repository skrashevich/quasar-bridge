package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/assistant"
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

const agentConfigBody = `{
  "llm_max_output_tokens": 2048,
  "llm_agents": {
    "jarvis": {"base_url": "http://hermes.lan:8642/v1", "model": "hermes-agent", "api_key_env": "QUASAR_AGENT_JARVIS_API_KEY", "tts_markup": false},
    "friday": {"base_url": "https://llm.example.invalid/v1", "model": "other", "api": "responses", "system_prompt": "Ты Пятница."}
  },
  "routing": {"default_route": "yandex", "rules": [
    {"name": "jarvis", "route": "llm", "agent": "jarvis", "match": {"wake_words": ["джарвис"]}},
    {"name": "friday", "route": "llm", "agent": "friday", "match": {"wake_words": ["пятница"]}}
  ]}
}`

func TestReadConfigLLMAgents(t *testing.T) {
	cfg, err := readConfig(configFile(t, agentConfigBody))
	if err != nil {
		t.Fatal(err)
	}
	jarvis, friday := cfg.LLMAgents["jarvis"], cfg.LLMAgents["friday"]
	if jarvis.API != "chat_completions" || jarvis.MaxOutputTokens != 2048 || jarvis.TTSMarkup == nil || *jarvis.TTSMarkup {
		t.Fatalf("defaults not applied: %+v", jarvis)
	}
	if friday.API != "responses" || friday.SystemPrompt != "Ты Пятница." || friday.TTSMarkup != nil {
		t.Fatalf("explicit values lost: %+v", friday)
	}
	if got := cfg.Routing.Rules[0].Agent; got != "jarvis" {
		t.Fatalf("rule agent = %q", got)
	}
}

func TestReadConfigWithoutLLMAgentsIsUnchanged(t *testing.T) {
	cfg, err := readConfig(configFile(t, `{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLMAgents != nil {
		t.Fatalf("agents appeared from nowhere: %+v", cfg.LLMAgents)
	}
	if agents := newEngineAgents(cfg, nil); agents != nil {
		t.Fatalf("engine agents = %+v", agents)
	}
}

func TestReadConfigRejectsInvalidLLMAgents(t *testing.T) {
	const ok = `"base_url":"http://hermes.lan:8642/v1","model":"m"`
	rule := func(route, agent string) string {
		return `"routing":{"default_route":"yandex","rules":[{"name":"r","route":"` + route + `","agent":"` + agent + `","match":{"wake_words":["w"]}}]}`
	}
	for name, body := range map[string]string{
		"rule names an unknown agent":     `{"llm_agents":{"a":{` + ok + `}},` + rule("llm", "b") + `}`,
		"rule names an agent without any": `{` + rule("llm", "a") + `}`,
		"agent on a home rule":            `{"llm_agents":{"a":{` + ok + `}},` + rule("home", "a") + `}`,
		"upper case agent name":           `{"llm_agents":{"Jarvis":{` + ok + `}}}`,
		"missing base_url":                `{"llm_agents":{"a":{"model":"m"}}}`,
		"base_url scheme":                 `{"llm_agents":{"a":{"base_url":"ftp://h/v1","model":"m"}}}`,
		"base_url credentials":            `{"llm_agents":{"a":{"base_url":"http://user:pass@h/v1","model":"m"}}}`,
		"missing model":                   `{"llm_agents":{"a":{"base_url":"http://h/v1"}}}`,
		"chatgpt api":                     `{"llm_agents":{"a":{` + ok + `,"api":"chatgpt"}}}`,
		"api_key_env is not a name":       `{"llm_agents":{"a":{` + ok + `,"api_key_env":"my key"}}}`,
		"negative max_output_tokens":      `{"llm_agents":{"a":{` + ok + `,"max_output_tokens":-1}}}`,
		"chat_parameters with responses":  `{"llm_agents":{"a":{` + ok + `,"api":"responses","chat_parameters":{"temperature":0.2}}}}`,
		"unsupported chat parameter":      `{"llm_agents":{"a":{` + ok + `,"chat_parameters":{"tools":[]}}}}`,
		"tools without assistant_tools":   `{"llm_agents":{"a":{` + ok + `,"assistant_tools":true}}}`,
		"unknown member":                  `{"llm_agents":{"a":{` + ok + `,"api_key":"secret"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readConfig(configFile(t, body))
			if err == nil {
				t.Fatal("configuration accepted")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error repeats a configuration value: %v", err)
			}
		})
	}
}

func TestReadConfigAcceptsAgentToolsWhenAssistantToolsAreEnabled(t *testing.T) {
	body := `{"assistant_tools":{"enabled":true},"llm_agents":{"a":{"base_url":"http://h/v1","model":"m","assistant_tools":true}}}`
	if _, err := readConfig(configFile(t, body)); err != nil {
		t.Fatal(err)
	}
}

func TestNewEngineAgents(t *testing.T) {
	t.Setenv("QUASAR_AGENT_JARVIS_API_KEY", "agent-key")
	cfg, err := readConfig(configFile(t, agentConfigBody))
	if err != nil {
		t.Fatal(err)
	}
	cfg.LLMTTSMarkup = true
	agents := newEngineAgents(cfg, nil)
	jarvis, friday := agents["jarvis"], agents["friday"]
	client, ok := jarvis.LLM.(*llm.Client)
	if !ok || client.BaseURL != "http://hermes.lan:8642/v1" || client.Model != "hermes-agent" || client.APIKey != "agent-key" || client.API != "chat_completions" || client.MaxOutputTokens != 2048 {
		t.Fatalf("agent client: %+v", jarvis.LLM)
	}
	if friend := friday.LLM.(*llm.Client); friend.APIKey != "" || friend.API != "responses" {
		t.Fatalf("agent without api_key_env: %+v", friend)
	}
	if jarvis.TTSMarkup || !friday.TTSMarkup {
		t.Fatalf("tts_markup: jarvis=%v friday=%v", jarvis.TTSMarkup, friday.TTSMarkup)
	}
	if jarvis.Assistant != nil || friday.SystemPrompt != "Ты Пятница." {
		t.Fatalf("unexpected agent: %+v %+v", jarvis, friday)
	}
}

func TestAgentToolsAreOptIn(t *testing.T) {
	cfg := config{LLMMaxOutputTokens: 4096, AssistantTools: assistant.Config{Enabled: true}, LLMAgents: llmAgents{
		"plain": {BaseURL: "http://h/v1", Model: "m"},
		"tools": {BaseURL: "http://h/v1", Model: "m", AssistantTools: true},
	}}
	agents := newEngineAgents(cfg, &assistant.Tools{})
	if agents["plain"].Assistant != nil {
		t.Fatal("tools were enabled without assistant_tools")
	}
	if agents["tools"].Assistant == nil {
		t.Fatal("assistant_tools ignored")
	}
}

type completerFunc func(context.Context, []llm.Message, bool) (string, error)

func (f completerFunc) Complete(ctx context.Context, m []llm.Message, s bool) (string, error) {
	return f(ctx, m, s)
}

func TestCheckLLMAgents(t *testing.T) {
	var failing string
	agent := func(name string) *bridge.Agent {
		return &bridge.Agent{LLM: completerFunc(func(context.Context, []llm.Message, bool) (string, error) {
			if name == failing {
				return "", errors.New("offline")
			}
			return "связь", nil
		})}
	}
	agents := map[string]*bridge.Agent{"b": agent("b"), "a": agent("a")}
	var out bytes.Buffer
	if err := checkLLMAgents(t.Context(), agents, &out); err != nil || out.String() != "LLM agent a: ok\nLLM agent b: ok\n" {
		t.Fatalf("output %q err %v", out.String(), err)
	}
	failing = "b"
	out.Reset()
	err := checkLLMAgents(t.Context(), agents, &out)
	if err == nil || !strings.Contains(err.Error(), "LLM agent b") || out.String() != "LLM agent a: ok\n" {
		t.Fatalf("failure not reported: output %q err %v", out.String(), err)
	}
}

func TestCheckLLMAgentsReportsEveryFailure(t *testing.T) {
	offline := errors.New("offline")
	dead := &bridge.Agent{LLM: completerFunc(func(context.Context, []llm.Message, bool) (string, error) { return "", offline })}
	alive := &bridge.Agent{LLM: completerFunc(func(context.Context, []llm.Message, bool) (string, error) { return "связь", nil })}
	var out bytes.Buffer
	err := checkLLMAgents(t.Context(), map[string]*bridge.Agent{"a": dead, "b": alive, "c": dead}, &out)
	if !errors.Is(err, offline) || !strings.Contains(err.Error(), "LLM agent a") || !strings.Contains(err.Error(), "LLM agent c") || out.String() != "LLM agent b: ok\n" {
		t.Fatalf("not every failure was reported: output %q err %v", out.String(), err)
	}
}

func TestRoutingToolsKeepAndValidateRuleAgent(t *testing.T) {
	c := configurationFixture(t, `{"llm_model":"old","llm_agents":{"jarvis":{"base_url":"http://hermes.lan:8642/v1","model":"m"}},"routing":{"rules":[],"default_route":"yandex"}}`)
	tools := &assistant.Tools{Config: assistant.DefaultConfig(), Configuration: c}
	rule := func(agent string) map[string]any {
		return map[string]any{"name": "jarvis", "route": "llm", "agent": agent, "match": map[string]any{"wake_words": []string{"джарвис"}}}
	}

	routingToolCall(t, tools, "set_quasar_bridge_routing_rule", map[string]any{"rule": rule("jarvis")})
	value, err := tools.Call(t.Context(), "test_quasar_bridge_routing", `{"text":"привет","wake_word":"джарвис"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var preview struct {
		Active bridge.RouteDecision `json:"active"`
	}
	if err := json.Unmarshal(raw, &preview); err != nil || preview.Active.Route != "llm" || preview.Active.Agent != "jarvis" {
		t.Fatalf("preview lost the agent: %s %v", raw, err)
	}

	// The same validation as for the configuration file applies to voice changes.
	rejected, err := json.Marshal(map[string]any{"expected_revision": routingRevisionFromTool(t, tools), "rule": rule("ghost")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tools.Call(t.Context(), "set_quasar_bridge_routing_rule", string(rejected)); err == nil {
		t.Fatal("a rule naming an unknown agent was saved")
	}
}

func TestReloadChangesRuleAgentButNotAgentBackends(t *testing.T) {
	path := configFile(t, agentConfigBody)
	initial, err := readConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	engine := new(bridge.Engine)
	if err := engine.SetRouting(initial.Routing); err != nil {
		t.Fatal(err)
	}
	// Pointing a rule at another existing agent needs no restart.
	swapped := strings.Replace(agentConfigBody, `"agent": "jarvis"`, `"agent": "friday"`, 1)
	if err := os.WriteFile(path, []byte(swapped), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reloadRouting(path, initial, engine); err != nil {
		t.Fatalf("rule agent change rejected: %v", err)
	}
	// Changing where an agent lives is bound to the running clients.
	moved := strings.Replace(agentConfigBody, `http://hermes.lan:8642/v1`, `http://elsewhere.lan:8642/v1`, 1)
	if err := os.WriteFile(path, []byte(moved), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reloadRouting(path, initial, engine); err == nil || !strings.Contains(err.Error(), "restart required") {
		t.Fatalf("agent backend change accepted: %v", err)
	}
}
