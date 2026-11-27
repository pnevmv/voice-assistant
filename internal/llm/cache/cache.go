// Package cache is the gateway's in-process response cache: an LRU with a TTL,
// used only for deterministic (temperature 0) requests. A restart empties it,
// which costs money but never correctness (ADR-0007: no Redis).
package cache

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"unipd-voice-assistant/internal/llm"
)

// Cacheable reports whether a request may be served from / stored in the
// cache: it must be explicitly deterministic and must not ask for a bypass.
func Cacheable(req llm.ChatRequest) bool {
	return !req.NoCache && req.Temperature != nil && *req.Temperature == 0
}

// Storable reports whether a response may be stored: only complete answers.
// A response cut off by max_tokens or by a content filter is not reusable.
func Storable(resp *llm.ChatResponse) bool {
	return resp != nil && (resp.FinishReason == "stop" || resp.FinishReason == "")
}

// Key identifies a request by everything that influences the answer. The alias
// (not the concrete model) is part of it, so a fallback provider's answer is
// reused for the same alias.
func Key(req llm.ChatRequest) string {
	b, _ := json.Marshal(struct {
		Alias       string
		Messages    []llm.Message
		MaxTokens   int
		Stop        []string
		JSONSchema  json.RawMessage
		Temperature *float64
	}{req.Model, req.Messages, req.MaxTokens, req.Stop, req.JSONSchema, req.Temperature})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type entry struct {
	key     string
	resp    llm.ChatResponse
	expires time.Time
}

type Stats struct{ Hits, Misses, Evictions int64 }

type LRU struct {
	mu    sync.Mutex
	max   int
	ttl   time.Duration
	now   func() time.Time
	ll    *list.List
	items map[string]*list.Element

	hits, misses, evictions atomic.Int64
}

// New returns an LRU holding at most max entries, each valid for ttl.
// now may be nil (time.Now).
func New(max int, ttl time.Duration, now func() time.Time) *LRU {
	if max < 1 {
		max = 1
	}
	if now == nil {
		now = time.Now
	}
	return &LRU{max: max, ttl: ttl, now: now, ll: list.New(), items: map[string]*list.Element{}}
}

// Get returns a copy of the cached response.
func (c *LRU) Get(key string) (*llm.ChatResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		c.misses.Add(1)
		return nil, false
	}
	e := el.Value.(*entry)
	if c.ttl > 0 && !c.now().Before(e.expires) {
		c.remove(el)
		c.misses.Add(1)
		return nil, false
	}
	c.ll.MoveToFront(el)
	c.hits.Add(1)
	r := e.resp
	return &r, true
}

func (c *LRU) Set(key string, resp *llm.ChatResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := &entry{key: key, resp: *resp, expires: c.now().Add(c.ttl)}
	if el, ok := c.items[key]; ok {
		el.Value = e
		c.ll.MoveToFront(el)
		return
	}
	c.items[key] = c.ll.PushFront(e)
	for c.ll.Len() > c.max {
		c.remove(c.ll.Back())
		c.evictions.Add(1)
	}
}

func (c *LRU) remove(el *list.Element) {
	c.ll.Remove(el)
	delete(c.items, el.Value.(*entry).key)
}

func (c *LRU) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

func (c *LRU) Stats() Stats {
	return Stats{Hits: c.hits.Load(), Misses: c.misses.Load(), Evictions: c.evictions.Load()}
}
