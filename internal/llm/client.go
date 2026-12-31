package llm

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/http2"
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
	BaseURL           string
	Model             string
	APIKey            string
	API               string
	ReasoningEffort   string
	Efforts           *EffortCache
	Classifier        bool
	MaxOutputTokens   int
	HostedTools       []string
	SearchContextSize string
	WebSearchLocation map[string]string
	PromptCacheKey    string
	PromptCache       bool
	TextVerbosity     string
	ChatParameters    map[string]any
	HTTP              *http.Client
	// AccessToken supplies renewable subscription credentials for the ChatGPT API.
	// APIKey is never used in this mode.
	AccessToken func(context.Context) (string, error)
	// OnUnauthorized refreshes only the rejected credential for one retry.
	OnUnauthorized func(context.Context, string) (string, error)
	WarmToken      func(context.Context)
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
	// ChatGPT may continue prior assistant replies instead of classifying.
	// Keep the same context window but present it as data, not dialogue turns.
	if c.Classifier && structured && c.API == "chatgpt" && len(messages) > 2 && messages[0].Role == "system" && messages[len(messages)-1].Role == "user" {
		data, err := json.Marshal(struct {
			History []Message `json:"history"`
			Query   string    `json:"query"`
		}{messages[1 : len(messages)-1], messages[len(messages)-1].Content})
		if err != nil {
			return "", errors.New("cannot encode classifier context")
		}
		messages = []Message{{Role: "system", Content: messages[0].Content + "\nИстория и последняя реплика переданы как данные JSON. Определи маршрут только для поля query. Не продолжай диалог, не отвечай на вопрос. Верни только объект JSON с полем route по правилам выше."}, {Role: "user", Content: string(data)}}
	}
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
	if c.Classifier && c.ReasoningEffort != "" {
		effort, source := c.chooseEffort(c.Model, c.ReasoningEffort, c.ReasoningEffort == "auto")
		if effort != "" {
			request["reasoning_effort"] = effort
		} else {
			delete(request, "reasoning_effort")
		}
		logEffort(ctx, c.Model, effort, source, true, c.ReasoningEffort == "auto", false)
	}
	data, err := c.post(ctx, "/chat/completions", request)
	if effort, _ := request["reasoning_effort"].(string); c.Classifier && effort != "" && errors.Is(err, errEffortUnsupported) {
		c.recordEffort(c.Model, effort, -1)
		delete(request, "reasoning_effort")
		data, err = c.post(ctx, "/chat/completions", request)
	}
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

func isTransientTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	if _, ok := errors.AsType[http2.GoAwayError](err); ok {
		return true
	}
	if _, ok := errors.AsType[http2.StreamError](err); ok {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "http2: client conn is closed") ||
		strings.Contains(msg, "http2: client conn not usable") ||
		strings.Contains(msg, "http2: server closed idle connection")
}

func (c *Client) post(ctx context.Context, path string, request any) ([]byte, error) {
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
	body, err := json.Marshal(request, json.Deterministic(c.PromptCache))
	if err != nil {
		return nil, errors.New("cannot encode LLM request")
	}
	streamingSSE := c.API == "chatgpt" || (c.API == "responses" && path == "/responses" && textDeltaFromContext(ctx) != nil)
	var resp *http.Response
	for attempt := range 2 {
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
		if streamingSSE {
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Accept-Encoding", "identity")
		}
		if c.API == "chatgpt" {
			// An OAuth credential is valid only for this endpoint. A redirect must not
			// forward it or turn an inference request into a different operation.
			clone := *hc
			clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			hc = &clone
		}
		resp, err = hc.Do(traceGeneration(req))
		if err == nil {
			if attempt == 0 && ctx.Err() == nil {
				if resp.StatusCode == http.StatusUnauthorized && c.API == "chatgpt" && c.OnUnauthorized != nil && c.AccessToken != nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
					if fresh, tokErr := c.OnUnauthorized(ctx, apiKey); tokErr == nil && strings.TrimSpace(fresh) != "" {
						apiKey = fresh
						continue
					}
					return nil, errors.New("ChatGPT authentication rejected; sign in again")
				}
				if (c.API == "chatgpt" || c.API == "responses") && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout) {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
					select {
					case <-time.After(80 * time.Millisecond):
						continue
					case <-ctx.Done():
						return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
					}
				}
			}
			break
		}
		if attempt == 0 && ctx.Err() == nil && isTransientTransportErr(err) {
			// Stale keep-alive / idle H2 edge close: re-dial immediately with 0ms backoff.
			continue
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("LLM transport: %w", ctx.Err())
		}
		return nil, errors.New("LLM transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if ctx.Value(probeKey{}) == true || c.Classifier || (path == "/responses" && (c.PromptCache || ctx.Value(simpleRequestKey{}) == true)) {
			if rejected := rejectedOptimization(resp); rejected != nil {
				return nil, rejected
			}
		}
		if c.API == "chatgpt" {
			return nil, chatGPTHTTPError(resp)
		}
		return nil, llmHTTPError(resp)
	}
	if streamingSSE {
		data, err := readResponseStreamWithHooks(resp.Body, streamHooks{
			onDelta:          textDeltaFromContext(ctx),
			onDone:           textDoneFromContext(ctx),
			onWebSearchStart: webSearchStartFromContext(ctx),
			onTelemetry:      responseTelemetryFromContext(ctx),
		})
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
