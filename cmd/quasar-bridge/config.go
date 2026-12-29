package main

import (
	"encoding/json/v2"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/assistant"
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/chatgpt"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/journal"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/plugins"
)

type progressConfig struct {
	Enabled    bool `json:"enabled"`
	AfterMS    int  `json:"after_ms"`
	IntervalMS int  `json:"interval_ms"`
}

type diagnosticsConfig struct {
	NetworkAccess bool `json:"network_access"`
	Port          int  `json:"port"`
}

type platformConfig struct {
	Ecosystem string `json:"ecosystem,omitempty"`
	Alice     struct {
		Enabled *bool `json:"enabled,omitzero"`
	} `json:"alice,omitzero"`
}

func (c config) aliceEnabled() bool {
	if c.Platforms.Alice.Enabled != nil {
		return *c.Platforms.Alice.Enabled
	}
	return c.ecosystem() == plugins.Yandex
}

func (c config) ecosystem() string {
	if c.Platforms.Ecosystem != "" {
		return c.Platforms.Ecosystem
	}
	if c.Platforms.Alice.Enabled != nil && !*c.Platforms.Alice.Enabled {
		return ""
	}
	return plugins.Yandex
}

type config struct {
	Platforms           platformConfig       `json:"platforms,omitzero"`
	AirPlay             airPlayConfig        `json:"airplay"`
	Diagnostics         diagnosticsConfig    `json:"diagnostics"`
	DialogueContext     dialogue.Config      `json:"dialogue_context"`
	LocalProgress       progressConfig       `json:"local_progress"`
	AssistantTools      assistant.Config     `json:"assistant_tools"`
	ConversationLog     journal.Config       `json:"conversation_log"`
	Listen              string               `json:"listen"`
	Upstream            string               `json:"upstream"`
	TLSCert             string               `json:"tls_cert"`
	TLSKey              string               `json:"tls_key"`
	AllowedIPs          []string             `json:"allowed_ips"`
	Mode                string               `json:"mode"`
	LLMBaseURL          string               `json:"llm_base_url"`
	LLMSystemPrompt     string               `json:"llm_system_prompt,omitempty"`
	LLMModel            string               `json:"llm_model"`
	LLMAPI              string               `json:"llm_api"`
	LLMChatGPTAuthFile  string               `json:"llm_chatgpt_auth_file"`
	LLMReasoningEffort  string               `json:"llm_reasoning_effort"`
	LLMMaxOutputTokens  int                  `json:"llm_max_output_tokens"`
	LLMHostedTools      []string             `json:"llm_hosted_tools"`
	LLMChatParameters   map[string]any       `json:"llm_chat_parameters"`
	LLMStripPrefixes    []string             `json:"llm_strip_prefixes"`
	LLMPromptCache      bool                 `json:"llm_prompt_cache"`
	LLMConnectionWarmup bool                 `json:"llm_connection_warmup"`
	StreamingTTS        bool                 `json:"streaming_tts"`
	LLMTTSMarkup        bool                 `json:"llm_tts_markup"`
	HomeWarmArea        string               `json:"home_warm_area"`
	ListenAfterReply    bool                 `json:"listen_after_reply"`
	Routing             bridge.RoutingConfig `json:"routing"`
}

func readConfig(path string) (config, error) {
	return readConfigForCommand(path, false)
}

// Discovery and sign-in run before the installer has selected a model. Every
// other setting still receives the same validation as the running service.
func readConfigForCommand(path string, modelOptional bool) (config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return config{}, errors.New("cannot read configuration file")
	}
	return parseConfig(raw, modelOptional)
}

func parseConfig(raw []byte, modelOptional bool) (config, error) {
	cfg := config{Diagnostics: diagnosticsConfig{Port: 2704}, DialogueContext: dialogue.DefaultConfig(), Routing: bridge.DefaultRoutingConfig(), ConversationLog: journal.DefaultConfig(), AssistantTools: assistant.DefaultConfig(), LocalProgress: progressConfig{AfterMS: 2000, IntervalMS: 4000}, LLMAPI: "chat_completions", LLMMaxOutputTokens: 4096, ListenAfterReply: true, LLMStripPrefixes: bridge.DefaultStripPrefixes(), LLMTTSMarkup: true}
	// Pick defaults before overlaying the user's routes. Never rewrite explicit
	// Alice rules into permission to send commands to another vendor.
	var profile struct {
		Platforms platformConfig `json:"platforms"`
	}
	if json.Unmarshal(raw, &profile) == nil && !(config{Platforms: profile.Platforms}).aliceEnabled() {
		cfg.Mode = "hybrid"
		cfg.AirPlay.Disabled = true
		cfg.Routing.DefaultRoute = "llm"
		cfg.Routing.Classifier.OnError = "llm"
		for n, r := range cfg.Routing.Rules {
			if r.Route == "yandex" {
				cfg.Routing.Rules[n].Route = "native"
			}
		}
	}
	if json.Unmarshal(raw, &cfg, json.RejectUnknownMembers(true)) != nil {
		return cfg, errors.New("invalid configuration JSON")
	}
	if cfg.Platforms.Ecosystem != "" && !plugins.ValidEcosystem(cfg.Platforms.Ecosystem) {
		return cfg, errors.New("invalid platforms.ecosystem")
	}
	if len(cfg.Routing.Commands) == 0 {
		cfg.Routing.Commands = nil
	}
	// An empty argv is omitted when the panel serializes a command catalog.
	for id, cmd := range cfg.Routing.Commands {
		if cmd.Args != nil && len(cmd.Args) == 0 {
			cmd.Args = nil
			cfg.Routing.Commands[id] = cmd
		}
	}
	if len(cfg.Routing.Classifier.Commands) == 0 {
		cfg.Routing.Classifier.Commands = nil
	}
	for name, target := range map[string]*string{
		"QUASAR_LISTEN": &cfg.Listen, "QUASAR_UPSTREAM": &cfg.Upstream,
		"QUASAR_TLS_CERT": &cfg.TLSCert, "QUASAR_TLS_KEY": &cfg.TLSKey,
		"QUASAR_MODE": &cfg.Mode, "QUASAR_LLM_BASE_URL": &cfg.LLMBaseURL,
		"QUASAR_LLM_SYSTEM_PROMPT": &cfg.LLMSystemPrompt,
		"QUASAR_LLM_MODEL":         &cfg.LLMModel, "QUASAR_HOME_WARM_AREA": &cfg.HomeWarmArea,
		"QUASAR_LLM_API": &cfg.LLMAPI, "QUASAR_LLM_REASONING_EFFORT": &cfg.LLMReasoningEffort,
		"QUASAR_LLM_CHATGPT_AUTH_FILE": &cfg.LLMChatGPTAuthFile,
	} {
		if value, ok := os.LookupEnv(name); ok {
			*target = value
		}
	}
	if value, ok := os.LookupEnv("QUASAR_LLM_CHAT_PARAMETERS"); ok {
		// Replace the complete map: {} also clears parameters from config.json.
		cfg.LLMChatParameters = nil
		if !strings.HasPrefix(strings.TrimSpace(value), "{") || json.Unmarshal([]byte(value), &cfg.LLMChatParameters) != nil {
			return cfg, errors.New("QUASAR_LLM_CHAT_PARAMETERS must be a JSON object")
		}
	}
	if value, ok := os.LookupEnv("QUASAR_ALLOWED_IPS"); ok {
		cfg.AllowedIPs = nil
		for item := range strings.SplitSeq(value, ",") {
			if item = strings.TrimSpace(item); item != "" {
				cfg.AllowedIPs = append(cfg.AllowedIPs, item)
			}
		}
	}
	if len(cfg.AllowedIPs) == 0 {
		cfg.AllowedIPs = nil
	}
	if cfg.Listen == "" {
		cfg.Listen = "localhost:8443"
	}
	if cfg.aliceEnabled() && cfg.Upstream == "" {
		cfg.Upstream = "wss://uniproxy.alice.yandex.net/uni.ws"
	}
	if cfg.Mode == "" {
		cfg.Mode = "observe"
	}
	if cfg.LLMAPI == "" {
		cfg.LLMAPI = "chat_completions"
	}
	if cfg.LLMAPI != "chat_completions" && cfg.LLMAPI != "responses" && cfg.LLMAPI != "chatgpt" {
		return cfg, errors.New("llm_api must be chat_completions, responses or chatgpt")
	}
	if cfg.LLMAPI == "chatgpt" {
		if cfg.LLMBaseURL == "" {
			cfg.LLMBaseURL = "https://api.openai.com/v1"
		}
		if strings.TrimRight(cfg.LLMBaseURL, "/") != "https://api.openai.com/v1" {
			return cfg, errors.New("chatgpt requires llm_base_url https://api.openai.com/v1")
		}
		if cfg.LLMChatGPTAuthFile == "" {
			path, err := chatgpt.DefaultPath()
			if err != nil {
				return cfg, err
			}
			cfg.LLMChatGPTAuthFile = path
		}
	}
	if len(cfg.LLMChatParameters) == 0 {
		cfg.LLMChatParameters = nil
	} else {
		if cfg.LLMAPI != "chat_completions" {
			return cfg, errors.New("llm_chat_parameters requires llm_api chat_completions")
		}
		if err := llm.ValidateChatParameters(cfg.LLMChatParameters); err != nil {
			return cfg, err
		}
	}
	if cfg.LLMMaxOutputTokens <= 0 {
		return cfg, errors.New("llm_max_output_tokens must be positive")
	}
	if cfg.LLMReasoningEffort != "" {
		if cfg.LLMAPI != "responses" && cfg.LLMAPI != "chatgpt" {
			return cfg, errors.New("llm_reasoning_effort requires llm_api responses or chatgpt")
		}
		if !slices.Contains([]string{"auto", "none", "minimal", "low", "medium", "high", "xhigh", "max"}, cfg.LLMReasoningEffort) {
			return cfg, errors.New("invalid llm_reasoning_effort")
		}
	}
	if len(cfg.LLMHostedTools) == 0 {
		cfg.LLMHostedTools = nil
	} else {
		if cfg.LLMAPI != "responses" && cfg.LLMAPI != "chatgpt" {
			return cfg, errors.New("llm_hosted_tools requires llm_api responses or chatgpt")
		}
		seen := make(map[string]bool, len(cfg.LLMHostedTools))
		for _, name := range cfg.LLMHostedTools {
			if cfg.LLMAPI == "chatgpt" && name != "web_search" {
				return cfg, errors.New("chatgpt llm_hosted_tools supports only web_search")
			}
			if name != "web_search" && name != "code_interpreter" {
				return cfg, errors.New("llm_hosted_tools supports web_search and code_interpreter")
			}
			if seen[name] {
				return cfg, errors.New("duplicate llm_hosted_tools entry")
			}
			seen[name] = true
		}
	}
	if _, _, err := net.SplitHostPort(cfg.Listen); err != nil {
		return cfg, errors.New("listen must include host and port")
	}
	if cfg.Mode != "observe" && cfg.Mode != "hybrid" {
		return cfg, errors.New("mode must be observe or hybrid")
	}
	if !cfg.aliceEnabled() && cfg.Mode != "hybrid" {
		return cfg, errors.New("platforms.alice.enabled=false requires hybrid mode")
	}
	if cfg.aliceEnabled() && !validEndpoint(cfg.Upstream, "ws", "wss") {
		return cfg, errors.New("invalid upstream URL")
	}
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return cfg, errors.New("TLS certificate and key must be set together")
	}
	for _, ip := range cfg.AllowedIPs {
		if _, err := netip.ParseAddr(ip); err != nil {
			return cfg, errors.New("allowed_ips must contain IP addresses")
		}
	}
	if cfg.LLMBaseURL != "" && !validEndpoint(cfg.LLMBaseURL, "http", "https") {
		return cfg, errors.New("invalid LLM URL")
	}
	if cfg.Mode == "hybrid" {
		if cfg.LLMBaseURL == "" || (!modelOptional && cfg.LLMModel == "") {
			return cfg, errors.New("hybrid mode requires LLM URL and model")
		}
		if endpoint := os.Getenv("QUASAR_HOME_MCP_URL"); endpoint != "" && !validEndpoint(endpoint, "http", "https") {
			return cfg, errors.New("invalid QUASAR_HOME_MCP_URL")
		}
	}
	if cfg.LocalProgress.AfterMS < 100 || cfg.LocalProgress.AfterMS > 10000 || cfg.LocalProgress.IntervalMS < 1000 || cfg.LocalProgress.IntervalMS > 10000 {
		return cfg, errors.New("invalid local_progress timing")
	}
	if cfg.Diagnostics.Port < 1 || cfg.Diagnostics.Port > 65535 {
		return cfg, errors.New("diagnostics.port must be in 1..65535")
	}
	if err := cfg.DialogueContext.Validate(); err != nil {
		return cfg, err
	}
	if err := cfg.AssistantTools.Validate(); err != nil {
		return cfg, err
	}
	if err := cfg.ConversationLog.Validate(); err != nil {
		return cfg, err
	}
	cfg.AirPlay.defaults()
	if err := cfg.AirPlay.validate(); err != nil {
		return cfg, err
	}
	if _, err := bridge.CompileRouting(cfg.Routing); err != nil {
		return cfg, err
	}
	return cfg, nil
}
func validEndpoint(raw string, schemes ...string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	for _, scheme := range schemes {
		if u.Scheme == scheme {
			return true
		}
	}
	return false
}
