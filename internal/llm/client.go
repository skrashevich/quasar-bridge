package llm

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// Provider state is opaque and belongs only to this request's tool loop.
	ExtraContent jsontext.Value `json:"extra_content,omitempty"`
	// Preserve reasoning and other Responses items only for this tool loop.
	// They are deliberately absent from the Chat Completions wire format.
	responseOutput []jsontext.Value
}
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
	// In particular, Gemini requires extra_content.google.thought_signature
	// on the same call where it was received, without interpreting its value.
	ExtraContent jsontext.Value `json:"extra_content,omitempty"`
}
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}
type Function struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}
type Client struct {
	BaseURL         string
	Model           string
	APIKey          string
	API             string
	ReasoningEffort string
	MaxOutputTokens int
	HostedTools     []string
	ChatParameters  map[string]any
	HTTP            *http.Client
	// ErrorLog enables detailed operational logging of failed requests,
	// including the transport cause and a bounded provider response body.
	// It is off by default: those details can name the configured endpoint
	// or repeat credentials and request contents.
	ErrorLog bool
	// AccessToken supplies renewable subscription credentials for the ChatGPT API.
	// APIKey is never used in this mode.
	AccessToken func(context.Context) (string, error)
	// SubscriptionModel resolves the running Bridge's selection for each new ChatGPT request.
	SubscriptionModel func() string
}

var serviceMarkup = regexp.MustCompile(`(?i)(?:</?[|｜]|<\s*/?\s*(?:[\w.-]+:)?(?:(?:tool_calls?|function_calls?|tool_responses?|tool_results?|think(?:ing)?|analysis|reasoning(?:_content)?)\b|(?:function|parameter|invoke)(?:\s*=|\s+|\s*>|$)))`)

// ValidateAnswer rejects service markup rather than speaking unexecuted calls
// or internal reasoning. Structured planning bypasses this speech check.
func ValidateAnswer(text string) error {
	if serviceMarkup.MatchString(text) {
		return errors.New("LLM returned service markup instead of a final answer")
	}
	return nil
}

// ValidateChatParameters protects the request fields controlled by the bridge.
// Parameter values are validated by the configured API.
func ValidateChatParameters(parameters map[string]any) error {
	for key := range parameters {
		switch key {
		case "temperature", "max_tokens", "max_completion_tokens", "response_format", "chat_template_kwargs", "reasoning_effort":
		default:
			return errors.New("unsupported LLM chat parameter")
		}
	}
	return nil
}

func (c *Client) Complete(ctx context.Context, messages []Message, structured bool) (string, error) {
	m, err := c.chat(ctx, messages, structured, nil)
	if err != nil {
		return "", err
	}
	if len(m.ToolCalls) > 0 {
		return "", errors.New("unexpected tool call in plain completion")
	}
	return strings.TrimSpace(m.Content), nil
}
func (c *Client) Chat(ctx context.Context, messages []Message, tools []Tool) (Message, error) {
	return c.chat(ctx, messages, false, tools)
}

// AllowsToolPrefetch disables unsigned, client-invented function calls for
// Gemini. Let the model request tools and return its own signed calls instead.
// Ordinary Chat Completions and Responses clients keep their existing prefetch.
func (c *Client) AllowsToolPrefetch() bool {
	if c.API != "" && c.API != "chat_completions" {
		return true
	}
	model := strings.ToLower(strings.TrimSpace(c.Model))
	if _, last, ok := strings.CutLast(model, "/"); ok {
		model = last
	}
	if strings.HasPrefix(model, "gemini-") {
		return false
	}
	endpoint, err := url.Parse(c.BaseURL)
	return err != nil || !strings.EqualFold(endpoint.Hostname(), "generativelanguage.googleapis.com")
}

func (c *Client) chat(ctx context.Context, messages []Message, structured bool, tools []Tool) (Message, error) {
	if err := ValidateChatParameters(c.ChatParameters); err != nil {
		return Message{}, err
	}
	var m Message
	var err error
	switch c.API {
	case "", "chat_completions":
		m, err = c.chatCompletions(ctx, messages, structured, tools)
	case "responses", "chatgpt":
		if len(c.ChatParameters) > 0 {
			return Message{}, errors.New("LLM chat parameters require chat_completions API")
		}
		m, err = c.responses(ctx, messages, structured, tools)
	default:
		return Message{}, errors.New("unsupported LLM API")
	}
	if err != nil {
		return Message{}, err
	}
	if !structured && len(m.ToolCalls) == 0 {
		if err := ValidateAnswer(m.Content); err != nil {
			return Message{}, err
		}
	}
	return m, nil
}

func (c *Client) chatCompletions(ctx context.Context, messages []Message, structured bool, tools []Tool) (Message, error) {
	request := map[string]any{
		"model": c.Model, "messages": messages, "stream": false,
		"temperature": 0, "max_tokens": 1024,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
	}
	if structured {
		request["response_format"] = map[string]string{"type": "json_object"}
	}
	for key, value := range c.ChatParameters {
		if key == "response_format" && !structured {
			continue
		}
		if value == nil {
			delete(request, key)
		} else {
			request[key] = value
		}
	}
	if len(tools) > 0 {
		request["tools"] = tools
		request["tool_choice"] = "auto"
		request["parallel_tool_calls"] = false
	}
	data, err := c.post(ctx, "/chat/completions", request)
	if err != nil {
		return Message{}, err
	}
	var result struct {
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return Message{}, errors.New("invalid LLM response")
	}
	if len(result.Choices) == 0 || (strings.TrimSpace(result.Choices[0].Message.Content) == "" && len(result.Choices[0].Message.ToolCalls) == 0) {
		return Message{}, errors.New("LLM returned no answer")
	}
	switch result.Choices[0].FinishReason {
	case "length":
		return Message{}, errors.New("LLM answer exceeded token budget")
	case "error":
		// Some OpenAI-compatible gateways (e.g. Hermes Agent) report a failed provider call as
		// HTTP 200 with finish_reason "error" and a diagnostic text in content; speaking that
		// text would read an internal error message aloud.
		return Message{}, errors.New("LLM backend reported an error")
	}
	m := result.Choices[0].Message
	m.Role = "assistant"
	return m, nil
}

func (c *Client) post(ctx context.Context, path string, request any) ([]byte, error) {
	started := time.Now()
	data, err := c.sendRequest(ctx, path, request)
	if err != nil {
		c.logFailure(path, err, time.Since(started))
		return nil, err
	}
	return data, nil
}

// logFailure records one failed request. Everything beyond the safe error
// string — the transport cause and the provider response body — is written
// only when ErrorLog is enabled, because it can name the configured endpoint
// or repeat credentials and request contents.
func (c *Client) logFailure(endpoint string, err error, elapsed time.Duration) {
	if !c.ErrorLog {
		return
	}
	attrs := []any{"model", c.Model, "api", c.API, "endpoint", endpoint, "elapsed_ms", elapsed.Milliseconds(), "error_type", fmt.Sprintf("%T", err), "error", err.Error()}
	if failure, ok := err.(*transportFailure); ok {
		attrs = append(attrs, "transport_error", failure.cause.Error())
	}
	attrs = append(attrs, ErrorLogAttrs(err, true)...)
	slog.Warn("llm_request_failed", attrs...)
}

func (c *Client) sendRequest(ctx context.Context, path string, request any) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	baseURL, apiKey := c.BaseURL, c.APIKey
	if c.API == "chatgpt" {
		if baseURL != "" && strings.TrimRight(baseURL, "/") != "https://api.openai.com/v1" {
			return nil, errors.New("ChatGPT requires the official OpenAI endpoint")
		}
		baseURL = "https://api.openai.com/v1"
		if c.AccessToken == nil {
			return nil, errors.New("ChatGPT sign-in is required")
		}
		var err error
		apiKey, err = c.AccessToken(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("ChatGPT sign-in: %w", ctx.Err())
			}
			return nil, errors.New("ChatGPT sign-in unavailable; check credentials or sign in again")
		}
		if strings.TrimSpace(apiKey) == "" {
			return nil, errors.New("ChatGPT sign-in is required")
		}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, errors.New("cannot encode LLM request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid LLM endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	if c.API == "chatgpt" {
		req.Header.Set("Accept", "text/event-stream")
		// An OAuth credential is valid only for this endpoint. A redirect must not
		// forward it or turn an inference request into a different operation.
		clone := *hc
		clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &clone
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
		}
		return nil, &transportFailure{cause: err, message: "LLM transport failed"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if c.API == "chatgpt" {
			return nil, chatGPTHTTPError(resp)
		}
		return nil, llmHTTPError(resp)
	}
	if c.API == "chatgpt" {
		data, err := readResponseStream(resp.Body)
		if err != nil && ctx.Err() != nil {
			return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
		}
		return data, err
	}
	const maxResponseBytes = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
		}
		return nil, errors.New("cannot read LLM response")
	}
	if len(data) > maxResponseBytes {
		return nil, errors.New("LLM response exceeded size limit")
	}
	return data, nil
}
