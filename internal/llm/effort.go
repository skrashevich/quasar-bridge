package llm

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// A client is copied for routing. Share only this synchronized state, with
// separate keys for each API, endpoint, resolved model and use case.
type EffortCache struct {
	mu       sync.Mutex
	profiles map[string]effortProfile
	catalog  map[string][]string
}

type effortProfile struct {
	Until int64 `json:"until"`
	// Only complete, correct trials are eligible. A negative value denotes an
	// explicit rejection. Network errors and rate limits never enter the cache.
	Millis map[string]int64 `json:"median_ms"`
}

var fastModes = []string{"none", "minimal", "low", "default"}

func (c *Client) effortKey(model string) string {
	endpoint := strings.TrimRight(c.BaseURL, "/")
	if c.API == "chatgpt" {
		endpoint = "https://api.openai.com/v1"
	}
	role := "dialogue"
	if c.Classifier {
		role = "classifier"
	}
	sum := sha256.Sum256([]byte(c.API + "\x00" + endpoint + "\x00" + model + "\x00" + role))
	return hex.EncodeToString(sum[:])
}

func LoadEffortCache(path string) *EffortCache {
	cache := &EffortCache{profiles: make(map[string]effortProfile), catalog: make(map[string][]string)}
	if path == "" {
		return cache
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return cache
	}
	f, err := os.Open(path)
	if err != nil {
		return cache
	}
	defer f.Close()
	var saved map[string]effortProfile
	if json.UnmarshalRead(io.LimitReader(f, 65537), &saved) == nil && len(saved) <= 64 {
		for k, p := range saved {
			if len(k) == 64 && p.Until > time.Now().Unix() && p.Millis != nil {
				cache.profiles[k] = p
			}
		}
	}
	return cache
}

// Save only on an explicit benchmark. Normal voice requests need no writable
// filesystem and must not repeatedly write the speaker's flash.
func (cache *EffortCache) Save(path string) error {
	cache.mu.Lock()
	data, err := json.Marshal(cache.profiles, json.Deterministic(true))
	cache.mu.Unlock()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".qb-effort-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (c *Client) rememberCatalog(model string, levels []string) {
	cache := c.Efforts
	if cache == nil || len(levels) == 0 {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, classifier := range []bool{false, true} {
		copy := *c
		copy.Classifier = classifier
		cache.catalog[copy.effortKey(model)] = levels
	}
}

func (c *Client) recordEffort(model, mode string, ms int64) {
	if c.Efforts == nil || mode == "" {
		return
	}
	c.storeProfile(model, map[string]int64{mode: ms}, false)
}

func (c *Client) storeProfile(model string, values map[string]int64, replace bool) {
	cache := c.Efforts
	cache.mu.Lock()
	defer cache.mu.Unlock()
	key := c.effortKey(model)
	p, exists := cache.profiles[key]
	if !exists && len(cache.profiles) >= 64 {
		oldest := ""
		for k, v := range cache.profiles {
			if oldest == "" || v.Until < cache.profiles[oldest].Until {
				oldest = k
			}
		}
		delete(cache.profiles, oldest)
	}
	if replace || p.Until <= time.Now().Unix() {
		p = effortProfile{Until: time.Now().Add(7 * 24 * time.Hour).Unix(), Millis: map[string]int64{}}
	}
	for k, v := range values {
		p.Millis[k] = v
	}
	cache.profiles[key] = p
}

func (c *Client) chooseEffort(model, requested string, auto bool) (string, string) {
	if !auto && (!c.Classifier || requested == "") {
		return requested, "configured"
	}
	cache := c.Efforts
	if cache == nil {
		if auto {
			return "none", "unverified"
		}
		return requested, "configured"
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	key := c.effortKey(model)
	p := cache.profiles[key]
	if p.Until <= time.Now().Unix() {
		p = effortProfile{}
	}
	if !auto {
		if p.Millis[requested] < 0 {
			return "", "rejected"
		}
		return requested, "configured"
	}
	best := ""
	for _, mode := range fastModes {
		if ms := p.Millis[mode]; ms > 0 && (best == "" || ms < p.Millis[best]) {
			best = mode
		}
	}
	if best != "" {
		if best == "default" {
			return "", "measured"
		}
		return best, "measured"
	}
	if levels := cache.catalog[key]; len(levels) > 0 {
		for _, mode := range fastModes[:3] {
			if p.Millis[mode] >= 0 && slices.Contains(levels, mode) {
				return mode, "catalog"
			}
		}
		return "", "catalog"
	}
	if c.API == "chatgpt" || p.Millis["none"] < 0 {
		return "", "fallback"
	}
	return "none", "unverified"
}

type probeKey struct{}
type EffortTrial struct{ Prompt, ExpectedRoute string }
type EffortReport struct {
	Model      string             `json:"model"`
	Classifier bool               `json:"classifier"`
	Samples    map[string][]int64 `json:"samples_ms"`
	Rejected   []string           `json:"rejected"`
	Selected   string             `json:"selected"`
}

// CompareEfforts runs only on explicit request. Classification is timed to
// validated JSON, dialogue to the first text delta (whole answer if unstreamed).
func (c *Client) CompareEfforts(ctx context.Context, system string, trials []EffortTrial) (EffortReport, error) {
	r := EffortReport{Model: c.Model, Classifier: c.Classifier, Samples: map[string][]int64{}}
	if len(trials) == 0 || c.Efforts == nil {
		return r, errors.New("no effort trials or cache")
	}
	probe := *c
	probe.HostedTools = nil
	probe.SubscriptionModel = nil
	probe.Classifier = false
	probe.Efforts = nil
	probe.PromptCache = false
	for i, trial := range trials {
		for j := range fastModes {
			mode := fastModes[(i+j)%len(fastModes)]
			if slices.Contains(r.Rejected, mode) {
				continue
			}
			effort := mode
			if effort == "default" {
				effort = ""
			}
			probe.ReasoningEffort = effort
			if probe.API == "chat_completions" || probe.API == "" {
				probe.ChatParameters = make(map[string]any)
				for k, v := range c.ChatParameters {
					if k != "reasoning_effort" {
						probe.ChatParameters[k] = v
					}
				}
				if effort != "" {
					probe.ChatParameters["reasoning_effort"] = effort
				}
			}
			started := time.Now()
			var first time.Duration
			call, cancel := context.WithTimeout(ctx, 20*time.Second)
			call = context.WithValue(call, probeKey{}, true)
			if !c.Classifier {
				call = WithTextDelta(call, func(s string) {
					if first == 0 && strings.TrimSpace(s) != "" {
						first = time.Since(started)
					}
				})
			}
			answer, err := probe.Complete(call, []Message{{Role: "system", Content: system}, {Role: "user", Content: trial.Prompt}}, c.Classifier)
			elapsed := time.Since(started)
			cancel()
			if errors.Is(err, errEffortUnsupported) && effort != "" {
				r.Rejected = append(r.Rejected, mode)

				continue
			}
			if err != nil {
				return r, err
			}
			if c.Classifier {
				var choice struct {
					Route string `json:"route"`
				}
				if json.Unmarshal([]byte(answer), &choice) != nil || choice.Route != trial.ExpectedRoute {
					continue
				}
			}
			if first > 0 {
				elapsed = first
			}
			r.Samples[mode] = append(r.Samples[mode], max(1, elapsed.Milliseconds()))
		}
	}
	medians := map[string]int64{}
	for mode, samples := range r.Samples {
		if len(samples) != len(trials) {
			continue
		}
		ordered := slices.Clone(samples)
		slices.Sort(ordered)
		medians[mode] = ordered[len(ordered)/2]
	}
	if len(medians) == 0 {
		return r, errors.New("no mode answered all trials correctly")
	}
	for _, mode := range r.Rejected {
		medians[mode] = -1
	}
	c.storeProfile(c.Model, medians, true)
	selected, _ := c.chooseEffort(c.Model, "", true)
	r.Selected = cmp.Or(selected, "default")
	return r, nil
}
