package bridge

import (
	"context"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
)

// A stage is visited at most once. Zero requests the legacy route-only LLM format.
type ClassifierStage struct {
	Type          string  `json:"type"`
	MinConfidence float64 `json:"min_confidence"`
}

// Diagnostics omit utterances, command arguments and model responses.
type ClassifierAttempt struct {
	ClassifierStage
	Confidence *float64 `json:"confidence,omitempty"`
	Issue      string   `json:"issue,omitempty"`
	Cached     bool     `json:"cached,omitzero"`
	ElapsedMS  float64  `json:"elapsed_ms"`
}

func (c ClassifierSettings) stages() []ClassifierStage {
	if c.Cascade != nil {
		return c.Cascade
	}
	var stages []ClassifierStage
	if c.Local != "" {
		threshold := c.MinConfidence
		if threshold == 0 {
			threshold = .8
		}
		stages = append(stages, ClassifierStage{c.Local, threshold})
	}
	if c.Local == "" || c.LocalFallback != "on_error" {
		stages = append(stages, ClassifierStage{"llm", 0})
	}
	return stages
}

func (e *Engine) classify(ctx context.Context, p *RoutingPolicy, text string, snapshot dialogue.Snapshot) RouteDecision {
	cfg := p.classifier
	fallback := RouteDecision{Source: "classifier_fallback", Route: cfg.OnError}
	attempts := make([]ClassifierAttempt, 0, len(p.stages))
	for _, stage := range p.stages {
		if ctx.Err() != nil {
			fallback.Source = "classifier_error"
			break
		}
		start := time.Now()
		var d RouteDecision
		if stage.Type == "llm" {
			d = e.llmDecision(ctx, p, text, snapshot, stage.MinConfidence)
		} else {
			cfg.Local, cfg.MinConfidence = stage.Type, stage.MinConfidence
			d = e.localDecision(ctx, cfg, text, snapshot.PrivateHistory)
		}
		attempts = append(attempts, ClassifierAttempt{
			ClassifierStage: stage, Confidence: d.Confidence, Issue: d.LocalIssue,
			Cached: d.Source == "classifier_cache", ElapsedMS: float64(time.Since(start).Microseconds()) / 1000,
		})
		if ctx.Err() != nil {
			fallback.Source = "classifier_error"
			break
		}
		if d.Route != "" {
			// The old API exposed the declined local score alongside the LLM decision.
			if cfg.Cascade == nil && stage.Type == "llm" {
				d.LocalIssue, d.Confidence = fallback.LocalIssue, fallback.Confidence
			}
			d.Attempts = attempts
			return d
		}
		if cfg.Cascade == nil && stage.Type == "llm" {
			fallback.Source = "classifier_error"
		} else {
			fallback.LocalIssue, fallback.Confidence = d.LocalIssue, d.Confidence
		}
	}
	fallback.Attempts = attempts
	return fallback
}
