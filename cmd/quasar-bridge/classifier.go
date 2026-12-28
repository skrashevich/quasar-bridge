package main

import (
	"maps"
	"net/http"
	"os"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

// Only the primary provider may reuse its credentials. A separately configured
// endpoint must never get the ChatGPT token or follow a redirect with dialogue.
func classifierClient(primary *llm.Client) func(bridge.ClassifierSettings) (bridge.Completer, string) {
	external := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	pinned := strings.TrimRight(os.Getenv("QUASAR_CLASSIFIER_BASE_URL"), "/")
	key := os.Getenv("QUASAR_CLASSIFIER_API_KEY")
	return func(s bridge.ClassifierSettings) (bridge.Completer, string) {
		client := *primary
		if s.Provider != "" && s.Provider != "inherit" {
			client = llm.Client{API: s.Provider, BaseURL: s.BaseURL, HTTP: external, Model: s.Model}
			if pinned != "" && strings.TrimRight(s.BaseURL, "/") == pinned {
				client.APIKey = key
			}
			if s.Provider == "chat_completions" {
				client.ChatParameters = map[string]any{"chat_template_kwargs": nil}
			}
		} else {
			if s.Model != "" {
				client.Model = s.Model
			} else if client.SubscriptionModel != nil {
				client.Model = client.SubscriptionModel()
			}
			client.SubscriptionModel = nil
		}
		if s.ReasoningEffort != "" {
			if client.API == "" || client.API == "chat_completions" {
				params := map[string]any{}
				maps.Copy(params, client.ChatParameters)
				params["reasoning_effort"] = s.ReasoningEffort
				client.ChatParameters = params
			} else {
				client.ReasoningEffort = s.ReasoningEffort
			}
		}
		return &client, client.Model
	}
}
