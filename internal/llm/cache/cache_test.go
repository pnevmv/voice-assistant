package cache_test

import (
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/cache"
)

func f(v float64) *float64 { return &v }

func TestCacheable(t *testing.T) {
	tests := []struct {
		name string
		req  llm.ChatRequest
		want bool
	}{
		{"temperature 0", llm.ChatRequest{Temperature: f(0)}, true},
		{"temperature 0.2", llm.ChatRequest{Temperature: f(0.2)}, false},
		{"temperature unset", llm.ChatRequest{}, false},
		{"bypass", llm.ChatRequest{Temperature: f(0), NoCache: true}, false},
	}
	for _, tt := range tests {
		if got := cache.Cacheable(tt.req); got != tt.want {
			t.Errorf("%s: Cacheable = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestStorable(t *testing.T) {
	for fr, want := range map[string]bool{"stop": true, "": true, "length": false, "content_filter": false} {
		if got := cache.Storable(&llm.ChatResponse{FinishReason: fr}); got != want {
			t.Errorf("finish %q: Storable = %v, want %v", fr, got, want)
		}
	}
	if cache.Storable(nil) {
		t.Error("nil must not be storable")
	}
}

func TestKeyDependsOnEverythingThatChangesTheAnswer(t *testing.T) {
	base := llm.ChatRequest{Model: "smart", Temperature: f(0), MaxTokens: 100,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}
	k := cache.Key(base)
	if cache.Key(base) != k {
		t.Fatal("key must be stable")
	}
	vary := map[string]func(r *llm.ChatRequest){
		"alias":   func(r *llm.ChatRequest) { r.Model = "fast" },
		"message": func(r *llm.ChatRequest) { r.Messages = []llm.Message{{Role: llm.RoleUser, Content: "ho"}} },
		"role":    func(r *llm.ChatRequest) { r.Messages = []llm.Message{{Role: llm.RoleSystem, Content: "hi"}} },
		"max":     func(r *llm.ChatRequest) { r.MaxTokens = 200 },
		"stop":    func(r *llm.ChatRequest) { r.Stop = []string{"x"} },
		"schema":  func(r *llm.ChatRequest) { r.JSONSchema = []byte(`{"type":"object"}`) },
	}
	for name, mod := range vary {
		r := base
		mod(&r)
		if cache.Key(r) == k {
			t.Errorf("changing %s must change the key", name)
		}
	}
	// Metadata (caller, trace id) must NOT change the key: it does not affect the answer.
	r := base
	r.Metadata = map[string]string{"trace_id": "x", "caller": "rag"}
	if cache.Key(r) != k {
		t.Error("metadata must not be part of the key")
	}
}

func TestLRUEvictionOrderAndStats(t *testing.T) {
	c := cache.New(2, time.Hour, nil)
	c.Set("a", &llm.ChatResponse{Content: "A"})
	c.Set("b", &llm.ChatResponse{Content: "B"})
	if _, ok := c.Get("a"); !ok { // touch a: b is now least recently used
		t.Fatal("a missing")
	}
	c.Set("c", &llm.ChatResponse{Content: "C"})
	if _, ok := c.Get("b"); ok {
		t.Error("b should have been evicted")
	}
	if r, ok := c.Get("a"); !ok || r.Content != "A" {
		t.Error("a should survive")
	}
	if st := c.Stats(); st.Evictions != 1 || st.Hits != 2 || st.Misses != 1 || c.Len() != 2 {
		t.Errorf("stats = %+v len=%d", st, c.Len())
	}
}

func TestTTLExpiry(t *testing.T) {
	now := time.Unix(1000, 0)
	c := cache.New(10, time.Minute, func() time.Time { return now })
	c.Set("k", &llm.ChatResponse{Content: "v"})
	now = now.Add(59 * time.Second)
	if _, ok := c.Get("k"); !ok {
		t.Fatal("should still be valid")
	}
	now = now.Add(2 * time.Second)
	if _, ok := c.Get("k"); ok {
		t.Fatal("should have expired")
	}
	if c.Len() != 0 {
		t.Error("expired entry should be removed")
	}
}

func TestGetReturnsACopy(t *testing.T) {
	c := cache.New(10, time.Hour, nil)
	c.Set("k", &llm.ChatResponse{Content: "orig"})
	r, _ := c.Get("k")
	r.Content = "mutated"
	if r2, _ := c.Get("k"); r2.Content != "orig" {
		t.Error("callers must not be able to mutate cached entries")
	}
}
