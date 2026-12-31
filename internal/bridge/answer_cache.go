package bridge

import (
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	answerCacheStaticTTL = 60 * time.Minute
	answerCacheLiveTTL   = 3 * time.Minute
	answerCacheMaxBytes  = 2048
)

var reAnswerCacheBypass = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:обнов\p{L}*|заново|свеж\p{L}*|ещ[её]\s+раз|друг(?:ой|ую|ое|ие)|придума\p{L}*|сочин\p{L}*|напиш\p{L}*|случайн\p{L}*|анекдот\p{L}*|шутк\p{L}*|сказк\p{L}*|стих\p{L}*|истори\p{L}*\s+на\s+ночь|монетк\p{L}*|кубик\p{L}*)(?:$|[^\p{L}\p{N}])`)

type answerCacheEntry struct {
	key       string
	answer    string
	expiresAt time.Time
	lastUsed  time.Time
}

// AnswerCache is a tiny bounded RAM TTL cache for standalone normalized LLM
// queries (zero dialogue history, non-private, non-markup). Repeated queries
// answer in <1ms and can trigger speculative Pre-TTS before EndOfUtt.
type AnswerCache struct {
	mu      sync.Mutex
	maxSize int
	entries map[string]*answerCacheEntry
	nowFn   func() time.Time
}

// NewAnswerCache creates a bounded in-memory answer cache.
func NewAnswerCache(maxSize int) *AnswerCache {
	if maxSize <= 0 {
		maxSize = 64
	}
	return &AnswerCache{
		maxSize: maxSize,
		entries: make(map[string]*answerCacheEntry, maxSize),
		nowFn:   time.Now,
	}
}

func (c *AnswerCache) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func cacheKeyForQuery(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || len(trimmed) > 300 || reAnswerCacheBypass.MatchString(trimmed) {
		return "", false
	}
	norm := normalizeSpecText(trimmed)
	if norm == "" {
		return "", false
	}
	return norm, true
}

// Get returns a cached answer if present and unexpired.
func (c *AnswerCache) Get(query string) (string, bool) {
	if c == nil {
		return "", false
	}
	key, ok := cacheKeyForQuery(query)
	if !ok {
		return "", false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, exists := c.entries[key]
	if !exists {
		return "", false
	}
	if !now.Before(ent.expiresAt) {
		delete(c.entries, key)
		return "", false
	}
	ent.lastUsed = now
	return ent.answer, true
}

// Put stores a standalone non-private answer with a TTL tuned to query volatility.
func (c *AnswerCache) Put(query, answer string) {
	if c == nil {
		return
	}
	answer = strings.TrimSpace(answer)
	if answer == "" || len(answer) > answerCacheMaxBytes || strings.Contains(strings.ToLower(answer), "<speaker") {
		return
	}
	key, ok := cacheKeyForQuery(query)
	if !ok {
		return
	}
	ttl := answerCacheStaticTTL
	if needsWebSearch(query) {
		ttl = answerCacheLiveTTL
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if ent, exists := c.entries[key]; exists {
		ent.answer = answer
		ent.expiresAt = now.Add(ttl)
		ent.lastUsed = now
		return
	}
	if len(c.entries) >= c.maxSize {
		// Evict expired entries first, then oldest-used entry.
		var victimKey string
		var victimTime time.Time
		for k, v := range c.entries {
			if !now.Before(v.expiresAt) {
				delete(c.entries, k)
				continue
			}
			if victimKey == "" || v.lastUsed.Before(victimTime) {
				victimKey = k
				victimTime = v.lastUsed
			}
		}
		if len(c.entries) >= c.maxSize && victimKey != "" {
			delete(c.entries, victimKey)
		}
	}
	c.entries[key] = &answerCacheEntry{
		key:       key,
		answer:    answer,
		expiresAt: now.Add(ttl),
		lastUsed:  now,
	}
}
