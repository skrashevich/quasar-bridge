package home

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

func (c *Controller) tryLocalCommand(ctx context.Context, text string) (string, bool, error) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 512 {
		return "", false, nil
	}
	domain, service, ok := strings.Cut(c.LocalCommandService, ".")
	if !ok || domain == "" || service == "" || strings.Contains(service, ".") {
		return "", false, errors.New("QUASAR_HOME_COMMAND_SERVICE must be a Home Assistant domain.service")
	}
	start := time.Now()
	raw, err := c.Tools.Call(ctx, "ha_call_service", map[string]any{
		"domain": domain, "service": service,
		"data": map[string]any{"text": text}, "wait": false, "return_response": true,
	})
	if err != nil {
		return "", false, fmt.Errorf("local home command could not be confirmed: %w", err)
	}
	var result struct {
		ServiceResponse struct {
			Handled *bool   `json:"handled"`
			Speech  *string `json:"speech"`
		} `json:"service_response"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.ServiceResponse.Handled == nil {
		return "", false, errors.New("local home command returned no definite result")
	}
	if !*result.ServiceResponse.Handled {
		return "", false, nil
	}
	if result.ServiceResponse.Speech == nil {
		return "", false, errors.New("local home command returned no speech field")
	}
	slog.Info("home_local_command", "elapsed_ms", time.Since(start).Milliseconds())
	return strings.TrimSpace(*result.ServiceResponse.Speech), true, nil
}
