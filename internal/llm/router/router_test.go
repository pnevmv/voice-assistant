package router_test

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/cache"
	"unipd-voice-assistant/internal/llm/router"
)

// step is one scripted provider behaviour. The last step repeats forever.
type step struct {
	resp   *llm.ChatResponse
	err    error
	deltas []llm.Delta // streaming: yielded before err (if any)
}

type fake struct {
	name   string
	mu     sync.Mutex
	steps  []step
	calls  int
	models []string
}

func (f *fake) Name() string { return f.name }

func (f *fake) next(model string) step {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.models = append(f.models, model)
	i := f.calls
	if i >= len(f.steps) {
		i = len(f.steps) - 1
	}
	f.calls++
	return f.steps[i]
}

func (f *fake) Chat(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	s := f.next(req.Model)
	if s.err != nil {
		return nil, s.err
	}
	r := *s.resp
	r.Provider = f.name
	return &r, nil
}

func (f *fake) ChatStream(_ context.Context, req llm.ChatRequest) iter.Seq2[llm.Delta, error] {
	s := f.next(req.Model)
	return func(yield func(llm.Delta, error) bool) {
		for _, d := range s.deltas {
			if !yield(d, nil) {
				return
			}
		}
		if s.err != nil {
			yield(llm.Delta{}, s.err)
		}
	}
}

func (f *fake) callCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func ok(text string, u llm.Usage) step {
	return step{resp: &llm.ChatResponse{Content: text, Model: "m", FinishReason: "stop", Usage: u}}
}

func fail(status int, retryable bool, after time.Duration) step {
	return step{err: &llm.Error{Provider: "p", Status: status, Retryable: retryable, RetryAfter: after,
		Err: errors.New("boom"), Meta: llm.CallMeta{ProviderRequestID: "rid"}}}
}

type ledger struct {
	mu   sync.Mutex
	recs []llm.UsageRecord
}

func (l *ledger) Record(r llm.UsageRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, r)
	return nil
}

type harness struct {
	r      *router.Router
	now    time.Time
	sleeps []time.Duration
	led    *ledger
}

func newHarness(chain []router.Target, mod func(*router.Config)) *harness {
	h := &harness{now: time.Unix(1_800_000_000, 0), led: &ledger{}}
	cfg := router.Config{
		Aliases: map[string][]router.Target{"smart": chain},
		Retry:   router.RetryPolicy{MaxAttempts: 3, BaseDelay: 100 * time.Millisecond, MaxDelay: time.Second, MaxRetryAfter: 5 * time.Second},
		Breaker: router.BreakerConfig{Threshold: 3, OpenFor: time.Minute},
		Ledger:  h.led,
		Now:     func() time.Time { return h.now },
		Sleep:   func(_ context.Context, d time.Duration) error { h.sleeps = append(h.sleeps, d); return nil },
		Rand:    func() float64 { return 0.5 }, // jitter => 0.75 * delay
	}
	if mod != nil {
		mod(&cfg)
	}
	h.r = router.New(cfg)
	return h
}

func req() llm.ChatRequest {
	return llm.ChatRequest{Model: "smart", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		Metadata: map[string]string{"caller": "rag", "purpose": "answer"}}
}

func tgt(p llm.Provider, model string, price llm.Price) router.Target {
	return router.Target{Provider: p, Model: model, Price: price}
}

func TestRetryHonoursRetryAfter(t *testing.T) {
	p := &fake{name: "a", steps: []step{fail(429, true, 2*time.Second), ok("hi", llm.Usage{})}}
	h := newHarness([]router.Target{tgt(p, "dep", llm.Price{})}, nil)
	res, err := h.r.Chat(context.Background(), req())
	if err != nil {
		t.Fatal(err)
	}
	if res.Info.Attempts != 2 || res.Info.FallbackUsed || len(h.sleeps) != 1 || h.sleeps[0] != 2*time.Second {
		t.Errorf("info=%+v sleeps=%v", res.Info, h.sleeps)
	}
}

func TestRetryBackoffExponentialWithJitter(t *testing.T) {
	p := &fake{name: "a", steps: []step{fail(503, true, 0), fail(503, true, 0), ok("hi", llm.Usage{})}}
	h := newHarness([]router.Target{tgt(p, "dep", llm.Price{})}, nil)
	if _, err := h.r.Chat(context.Background(), req()); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{75 * time.Millisecond, 150 * time.Millisecond} // 0.75 * (100ms, 200ms)
	if len(h.sleeps) != 2 || h.sleeps[0] != want[0] || h.sleeps[1] != want[1] {
		t.Errorf("sleeps = %v, want %v", h.sleeps, want)
	}
}

func TestBackoffCappedAtMaxDelay(t *testing.T) {
	p := &fake{name: "a", steps: []step{fail(503, true, 0), fail(503, true, 0), ok("hi", llm.Usage{})}}
	h := newHarness([]router.Target{tgt(p, "dep", llm.Price{})}, func(c *router.Config) {
		c.Retry.BaseDelay, c.Retry.MaxDelay = 400*time.Millisecond, 500*time.Millisecond
	})
	_, _ = h.r.Chat(context.Background(), req())
	if h.sleeps[1] != 375*time.Millisecond { // 0.75 * capped 500ms
		t.Errorf("sleeps = %v", h.sleeps)
	}
}

func TestBadRequestNoRetryNoFallback(t *testing.T) {
	a := &fake{name: "a", steps: []step{fail(400, false, 0)}}
	b := &fake{name: "b", steps: []step{ok("hi", llm.Usage{})}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{}), tgt(b, "m", llm.Price{})}, nil)
	_, err := h.r.Chat(context.Background(), req())
	if !errors.Is(err, router.ErrBadRequest) {
		t.Fatalf("err = %v", err)
	}
	if a.callCount() != 1 || b.callCount() != 0 || len(h.sleeps) != 0 {
		t.Errorf("a=%d b=%d sleeps=%v", a.callCount(), b.callCount(), h.sleeps)
	}
}

func TestFallbackAfterRetriesExhausted(t *testing.T) {
	a := &fake{name: "a", steps: []step{fail(500, true, 0)}}
	b := &fake{name: "b", steps: []step{ok("from b", llm.Usage{})}}
	h := newHarness([]router.Target{tgt(a, "dep-a", llm.Price{}), tgt(b, "dep-b", llm.Price{})}, nil)
	res, err := h.r.Chat(context.Background(), req())
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "from b" || !res.Info.FallbackUsed || res.Info.Attempts != 4 || res.Info.Provider != "b" {
		t.Errorf("res=%+v info=%+v", res.Content, res.Info)
	}
	if a.callCount() != 3 || a.models[0] != "dep-a" || b.models[0] != "dep-b" {
		t.Errorf("a calls=%d models a=%v b=%v", a.callCount(), a.models, b.models)
	}
}

func TestAuthErrorFallsBackWithoutRetry(t *testing.T) {
	a := &fake{name: "a", steps: []step{fail(401, false, 0)}}
	b := &fake{name: "b", steps: []step{ok("hi", llm.Usage{})}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{}), tgt(b, "m", llm.Price{})}, nil)
	res, err := h.r.Chat(context.Background(), req())
	if err != nil || a.callCount() != 1 || !res.Info.FallbackUsed {
		t.Fatalf("err=%v a=%d", err, a.callCount())
	}
}

func TestLongRetryAfterSkipsToFallback(t *testing.T) {
	a := &fake{name: "a", steps: []step{fail(429, true, time.Minute)}}
	b := &fake{name: "b", steps: []step{ok("hi", llm.Usage{})}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{}), tgt(b, "m", llm.Price{})}, nil)
	if _, err := h.r.Chat(context.Background(), req()); err != nil {
		t.Fatal(err)
	}
	if a.callCount() != 1 || len(h.sleeps) != 0 {
		t.Errorf("a=%d sleeps=%v", a.callCount(), h.sleeps)
	}
}

func TestAllProvidersFailed(t *testing.T) {
	a := &fake{name: "a", steps: []step{fail(500, true, 0)}}
	b := &fake{name: "b", steps: []step{fail(502, true, 0)}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{}), tgt(b, "m", llm.Price{})}, nil)
	_, err := h.r.Chat(context.Background(), req())
	var le *llm.Error
	if !errors.Is(err, llm.ErrAllProvidersFailed) || !errors.As(err, &le) || le.Status != 502 {
		t.Fatalf("err = %v", err)
	}
	last := h.led.recs[len(h.led.recs)-1]
	if last.Status != "error" || last.ErrorClass != "all_providers_failed" || last.Attempts != 6 {
		t.Errorf("record = %+v", last)
	}
}

func TestUnknownAlias(t *testing.T) {
	h := newHarness(nil, nil)
	r := req()
	r.Model = "nope"
	if _, err := h.r.Chat(context.Background(), r); !errors.Is(err, router.ErrUnknownAlias) {
		t.Fatalf("err = %v", err)
	}
}

func TestBreakerOpensSkipsAndRecovers(t *testing.T) {
	a := &fake{name: "a", steps: []step{fail(500, true, 0)}}
	b := &fake{name: "b", steps: []step{ok("hi", llm.Usage{})}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{}), tgt(b, "m", llm.Price{})}, nil)
	ctx := context.Background()

	if _, err := h.r.Chat(ctx, req()); err != nil { // 3 failures on a => breaker opens
		t.Fatal(err)
	}
	if a.callCount() != 3 {
		t.Fatalf("a calls = %d", a.callCount())
	}
	if _, err := h.r.Chat(ctx, req()); err != nil { // open: a is skipped entirely
		t.Fatal(err)
	}
	if a.callCount() != 3 {
		t.Errorf("breaker open but a was called: %d", a.callCount())
	}

	h.now = h.now.Add(2 * time.Minute) // half-open: one probe; it fails => reopens after 1 call
	if _, err := h.r.Chat(ctx, req()); err != nil {
		t.Fatal(err)
	}
	if a.callCount() != 4 {
		t.Errorf("half-open should allow exactly one probe, a calls = %d", a.callCount())
	}
	if _, _ = h.r.Chat(ctx, req()); a.callCount() != 4 {
		t.Errorf("failed probe must reopen the breaker, a calls = %d", a.callCount())
	}

	h.now = h.now.Add(2 * time.Minute) // probe succeeds => closed again
	a.mu.Lock()
	a.steps, a.calls = []step{ok("a is back", llm.Usage{})}, 0
	a.mu.Unlock()
	res, err := h.r.Chat(ctx, req())
	if err != nil || res.Content != "a is back" || res.Info.FallbackUsed {
		t.Fatalf("res=%v err=%v", res, err)
	}
}

func TestCostAndLedgerRecord(t *testing.T) {
	u := llm.Usage{PromptTokens: 1000, CachedPromptTokens: 500, CompletionTokens: 200, TotalTokens: 1200, ReasoningTokens: 50}
	a := &fake{name: "azure", steps: []step{ok("hi", u)}}
	price := llm.Price{In: 0.2, Out: 1.25, CachedIn: 0.02}
	h := newHarness([]router.Target{tgt(a, "gpt-5.4-nano-x", price)}, nil)
	r := req()
	r.Metadata["trace_id"] = "tr-1"
	r.Metadata["request_id"] = "req-fixed"
	res, err := h.r.Chat(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	wantCost := (500*0.2 + 500*0.02 + 200*1.25) / 1e6
	if d := res.Usage.CostUSD - wantCost; d > 1e-12 || d < -1e-12 {
		t.Errorf("cost = %v, want %v", res.Usage.CostUSD, wantCost)
	}
	if len(h.led.recs) != 1 {
		t.Fatalf("records = %d, want exactly one per request", len(h.led.recs))
	}
	rec := h.led.recs[0]
	if rec.RequestID != "req-fixed" || res.Info.RequestID != "req-fixed" || rec.TraceID != "tr-1" || rec.Caller != "rag" ||
		rec.Purpose != "answer" || rec.ModelAlias != "smart" || rec.Provider != "azure" || rec.Model != "gpt-5.4-nano-x" ||
		rec.Status != "ok" || rec.Usage.ReasoningTokens != 50 || rec.Usage.CostUSD != res.Usage.CostUSD {
		t.Errorf("record = %+v", rec)
	}
}

func TestContextCancelledDuringBackoff(t *testing.T) {
	a := &fake{name: "a", steps: []step{fail(500, true, 0)}}
	b := &fake{name: "b", steps: []step{ok("hi", llm.Usage{})}}
	ctx, cancel := context.WithCancel(context.Background())
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{}), tgt(b, "m", llm.Price{})}, func(c *router.Config) {
		c.Sleep = func(ctx context.Context, _ time.Duration) error { cancel(); return ctx.Err() }
	})
	_, err := h.r.Chat(ctx, req())
	if !errors.Is(err, context.Canceled) || b.callCount() != 0 {
		t.Fatalf("err=%v b=%d", err, b.callCount())
	}
}

func collect(t *testing.T, seq iter.Seq2[llm.Delta, error]) (string, llm.Delta, error) {
	t.Helper()
	var text string
	var last llm.Delta
	for d, err := range seq {
		if err != nil {
			return text, last, err
		}
		text += d.Text
		last = d
	}
	return text, last, nil
}

func TestStreamFallbackBeforeFirstToken(t *testing.T) {
	a := &fake{name: "a", steps: []step{fail(503, true, 0)}} // errors before any token
	final := llm.Delta{FinishReason: "stop", Usage: &llm.Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000}, Meta: &llm.CallMeta{TTFTMS: 5}}
	b := &fake{name: "b", steps: []step{{deltas: []llm.Delta{{Text: "ci"}, {Text: "ao"}, final}}}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{}), tgt(b, "m", llm.Price{In: 1, Out: 2})}, nil)
	seq, info := h.r.ChatStream(context.Background(), req())
	text, last, err := collect(t, seq)
	if err != nil || text != "ciao" {
		t.Fatalf("text=%q err=%v", text, err)
	}
	if !info.FallbackUsed || info.Provider != "b" || info.Attempts != 4 {
		t.Errorf("info = %+v", info)
	}
	if last.Usage == nil || last.Usage.CostUSD != 3 {
		t.Errorf("final usage = %+v", last.Usage)
	}
	if len(h.led.recs) != 1 || !h.led.recs[0].Stream || h.led.recs[0].Meta.TTFTMS != 5 {
		t.Errorf("records = %+v", h.led.recs)
	}
}

func TestStreamNoFallbackAfterFirstToken(t *testing.T) {
	a := &fake{name: "a", steps: []step{{deltas: []llm.Delta{{Text: "par"}}, err: &llm.Error{Provider: "a", Retryable: true, Err: errors.New("reset")}}}}
	b := &fake{name: "b", steps: []step{{deltas: []llm.Delta{{Text: "x", FinishReason: "stop", Usage: &llm.Usage{}}}}}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{}), tgt(b, "m", llm.Price{})}, nil)
	seq, info := h.r.ChatStream(context.Background(), req())
	text, _, err := collect(t, seq)
	if err == nil || text != "par" {
		t.Fatalf("text=%q err=%v", text, err)
	}
	if b.callCount() != 0 || a.callCount() != 1 || len(h.sleeps) != 0 {
		t.Errorf("a=%d b=%d sleeps=%v: must not retry or fall back after the first token", a.callCount(), b.callCount(), h.sleeps)
	}
	if info.Provider != "a" || h.led.recs[0].Status != "error" {
		t.Errorf("info=%+v rec=%+v", info, h.led.recs[0])
	}
}

func TestStreamEarlyBreakDoesNotCountAsFailure(t *testing.T) {
	a := &fake{name: "a", steps: []step{{deltas: []llm.Delta{{Text: "a"}, {Text: "b", FinishReason: "stop", Usage: &llm.Usage{}}}}}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{})}, func(c *router.Config) { c.Breaker.Threshold = 1 })
	seq, _ := h.r.ChatStream(context.Background(), req())
	for _, err := range seq {
		_ = err
		break // the client went away after the first chunk
	}
	seq, _ = h.r.ChatStream(context.Background(), req())
	text, _, err := collect(t, seq)
	if err != nil || text != "ab" {
		t.Fatalf("a client disconnect must not trip the breaker: text=%q err=%v", text, err)
	}
}

func withCache(c *router.Config) { c.Cache = cache.New(100, time.Hour, nil) }

func req0() llm.ChatRequest {
	r := req()
	zero := 0.0
	r.Temperature = &zero
	return r
}

func TestCacheHitSkipsProviderAndCostsNothing(t *testing.T) {
	u := llm.Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000, TotalTokens: 2_000_000}
	a := &fake{name: "azure", steps: []step{ok("answer", u)}}
	h := newHarness([]router.Target{tgt(a, "dep", llm.Price{In: 1, Out: 2})}, withCache)
	ctx := context.Background()

	first, err := h.r.Chat(ctx, req0())
	if err != nil || first.Info.Cached || first.Usage.CostUSD != 3 {
		t.Fatalf("first: %+v err=%v", first, err)
	}
	second, err := h.r.Chat(ctx, req0())
	if err != nil {
		t.Fatal(err)
	}
	if a.callCount() != 1 {
		t.Fatalf("provider called %d times, want 1", a.callCount())
	}
	if !second.Info.Cached || second.Content != "answer" || second.Info.Provider != "azure" || second.Info.Attempts != 0 {
		t.Errorf("second info = %+v", second.Info)
	}
	if second.Usage.PromptTokens != 1_000_000 || second.Usage.CostUSD != 0 {
		t.Errorf("hit must keep original token counts but cost 0: %+v", second.Usage)
	}
	if first.Info.RequestID == second.Info.RequestID {
		t.Error("each request needs its own request id")
	}
	if len(h.led.recs) != 2 {
		t.Fatalf("records = %d", len(h.led.recs))
	}
	hit := h.led.recs[1]
	if !hit.Cached || hit.Usage != (llm.Usage{}) || hit.Status != "ok" || hit.Provider != "azure" || hit.Model != "m" {
		t.Errorf("ledger must record a hit with zero usage so the log sums to real spend: %+v", hit)
	}
}

func TestCacheNotUsedUnlessDeterministic(t *testing.T) {
	half, bypass := 0.5, req0()
	bypass.NoCache = true
	tests := map[string]llm.ChatRequest{
		"temperature unset": req(),
		"temperature 0.5":   func() llm.ChatRequest { r := req(); r.Temperature = &half; return r }(),
		"no-cache bypass":   bypass,
	}
	for name, r := range tests {
		a := &fake{name: "a", steps: []step{ok("x", llm.Usage{})}}
		h := newHarness([]router.Target{tgt(a, "m", llm.Price{})}, withCache)
		for range 2 {
			if _, err := h.r.Chat(context.Background(), r); err != nil {
				t.Fatal(err)
			}
		}
		if a.callCount() != 2 {
			t.Errorf("%s: provider called %d times, want 2 (no caching)", name, a.callCount())
		}
	}
}

func TestCacheDoesNotStoreErrorsOrTruncatedAnswers(t *testing.T) {
	a := &fake{name: "a", steps: []step{
		fail(400, false, 0), // error: not cached
		{resp: &llm.ChatResponse{Content: "cut off", FinishReason: "length"}}, // truncated: not cached
		ok("complete", llm.Usage{}),
	}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{})}, withCache)
	ctx := context.Background()
	_, _ = h.r.Chat(ctx, req0())
	r2, _ := h.r.Chat(ctx, req0())
	r3, _ := h.r.Chat(ctx, req0())
	r4, _ := h.r.Chat(ctx, req0())
	if r2.Content != "cut off" || r3.Content != "complete" || r3.Info.Cached || !r4.Info.Cached || r4.Content != "complete" {
		t.Errorf("r2=%q r3=%q cached(r3)=%v r4=%q cached(r4)=%v", r2.Content, r3.Content, r3.Info.Cached, r4.Content, r4.Info.Cached)
	}
	if a.callCount() != 3 {
		t.Errorf("calls = %d, want 3", a.callCount())
	}
}

func TestStreamingIsNeverCached(t *testing.T) {
	fin := llm.Delta{FinishReason: "stop", Usage: &llm.Usage{}, Meta: &llm.CallMeta{}}
	a := &fake{name: "a", steps: []step{{deltas: []llm.Delta{{Text: "x"}, fin}}}}
	h := newHarness([]router.Target{tgt(a, "m", llm.Price{})}, withCache)
	for range 2 {
		seq, _ := h.r.ChatStream(context.Background(), req0())
		if _, _, err := collect(t, seq); err != nil {
			t.Fatal(err)
		}
	}
	if a.callCount() != 2 {
		t.Errorf("stream calls = %d, want 2", a.callCount())
	}
}

// ---- embeddings -------------------------------------------------------------

type embStep struct {
	resp *llm.EmbedResponse
	err  error
}

type fakeEmb struct {
	name  string
	mu    sync.Mutex
	steps []embStep
	calls int
	last  llm.EmbedRequest
}

func (f *fakeEmb) Name() string { return f.name }
func (f *fakeEmb) Embed(_ context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = req
	i := f.calls
	if i >= len(f.steps) {
		i = len(f.steps) - 1
	}
	f.calls++
	s := f.steps[i]
	if s.err != nil {
		return nil, s.err
	}
	r := *s.resp
	r.Provider = f.name
	return &r, nil
}

func vecs(dims int, n int) *llm.EmbedResponse {
	e := make([][]float32, n)
	for i := range e {
		e[i] = make([]float32, dims)
		e[i][0] = 1
	}
	return &llm.EmbedResponse{Embeddings: e, Model: "bge-m3", Usage: llm.Usage{PromptTokens: 10, TotalTokens: 10},
		Meta: llm.CallMeta{ProviderRequestID: "emb-1"}}
}

func embHarness(chain router.EmbedChain, mod func(*router.Config)) *harness {
	return newHarness(nil, func(c *router.Config) {
		c.Embeddings = map[string]router.EmbedChain{"embed": chain}
		if mod != nil {
			mod(c)
		}
	})
}

func embReq() llm.EmbedRequest {
	return llm.EmbedRequest{Model: "embed", Input: []string{"a", "b"}, InputType: "document",
		Metadata: map[string]string{"caller": "indexer", "purpose": "embed", "request_id": "emb-req"}}
}

func TestEmbedSuccessCostAndLedger(t *testing.T) {
	p := &fakeEmb{name: "ollama", steps: []embStep{{resp: vecs(4, 2)}}}
	h := embHarness(router.EmbedChain{Targets: []router.EmbedTarget{{Embedder: p, Model: "bge-m3", Price: llm.Price{In: 100}}}, Dimensions: 4}, nil)
	res, err := h.r.Embed(context.Background(), embReq())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Embeddings) != 2 || res.Usage.CostUSD != 0.001 || res.Info.Alias != "embed" || res.Info.Provider != "ollama" || res.Info.Model != "bge-m3" || res.Info.RequestID != "emb-req" {
		t.Errorf("res = %+v info=%+v", res, res.Info)
	}
	if p.last.Model != "bge-m3" || p.last.InputType != "document" || len(p.last.Input) != 2 {
		t.Errorf("provider got %+v (the alias must be replaced by the concrete model)", p.last)
	}
	rec := h.led.recs[0]
	if rec.Caller != "indexer" || rec.Purpose != "embed" || rec.Usage.PromptTokens != 10 || rec.Meta.ProviderRequestID != "emb-1" || rec.Status != "ok" || rec.Stream {
		t.Errorf("ledger = %+v", rec)
	}
}

func TestEmbedRetriesThenFallsBack(t *testing.T) {
	a := &fakeEmb{name: "a", steps: []embStep{{err: &llm.Error{Provider: "a", Status: 503, Retryable: true, Err: errors.New("down")}}}}
	b := &fakeEmb{name: "b", steps: []embStep{{resp: vecs(4, 2)}}}
	h := embHarness(router.EmbedChain{Targets: []router.EmbedTarget{{Embedder: a, Model: "m1"}, {Embedder: b, Model: "m2"}}}, nil)
	res, err := h.r.Embed(context.Background(), embReq())
	if err != nil || !res.Info.FallbackUsed || res.Info.Attempts != 4 || res.Info.Provider != "b" || a.calls != 3 {
		t.Fatalf("res=%+v err=%v a.calls=%d", res, err, a.calls)
	}
}

func TestEmbedRejectsWrongDimensionsAndNeverReturnsThem(t *testing.T) {
	wrong := &fakeEmb{name: "wrong", steps: []embStep{{resp: vecs(768, 2)}}}
	right := &fakeEmb{name: "right", steps: []embStep{{resp: vecs(1024, 2)}}}
	h := embHarness(router.EmbedChain{Targets: []router.EmbedTarget{{Embedder: wrong, Model: "m"}, {Embedder: right, Model: "m"}}, Dimensions: 1024}, nil)
	res, err := h.r.Embed(context.Background(), embReq())
	if err != nil || res.Info.Provider != "right" || wrong.calls != 1 || len(res.Embeddings[0]) != 1024 {
		t.Fatalf("a dimension mismatch must not be retried and must fall back: err=%v wrong.calls=%d", err, wrong.calls)
	}

	h2 := embHarness(router.EmbedChain{Targets: []router.EmbedTarget{{Embedder: &fakeEmb{name: "w", steps: []embStep{{resp: vecs(768, 1)}}}, Model: "m"}}, Dimensions: 1024}, nil)
	res, err = h2.r.Embed(context.Background(), embReq())
	if res != nil || !errors.Is(err, llm.ErrAllProvidersFailed) || !strings.Contains(err.Error(), "dimension") {
		t.Errorf("wrong-sized vectors must never be returned: res=%v err=%v", res, err)
	}
}

func TestEmbedUnknownAliasAndBadRequest(t *testing.T) {
	h := embHarness(router.EmbedChain{Targets: []router.EmbedTarget{{Embedder: &fakeEmb{name: "a", steps: []embStep{{err: &llm.Error{Provider: "a", Status: 404, Err: errors.New("model not found")}}}}, Model: "m"}}}, nil)
	r := embReq()
	r.Model = "nope"
	if _, err := h.r.Embed(context.Background(), r); !errors.Is(err, router.ErrUnknownAlias) {
		t.Errorf("unknown alias: %v", err)
	}
	// 404 from the provider (model not pulled) is a provider problem, so it ends as "all providers failed".
	if _, err := h.r.Embed(context.Background(), embReq()); !errors.Is(err, llm.ErrAllProvidersFailed) {
		t.Errorf("model-not-found: %v", err)
	}
}

func TestEmbedAlwaysReportsTheModelThatProducedTheVectors(t *testing.T) {
	reported := vecs(4, 1)
	reported.Model = "bge-m3:latest"
	silent := vecs(4, 1)
	silent.Model = "" // a provider that does not say which model it used
	for name, tc := range map[string]struct {
		resp *llm.EmbedResponse
		want string
	}{"provider-reported name wins": {reported, "bge-m3:latest"}, "empty falls back to the configured model": {silent, "bge-m3"}} {
		p := &fakeEmb{name: "ollama", steps: []embStep{{resp: tc.resp}}}
		h := embHarness(router.EmbedChain{Targets: []router.EmbedTarget{{Embedder: p, Model: "bge-m3"}}, Dimensions: 4}, nil)
		res, err := h.r.Embed(context.Background(), embReq())
		if err != nil || res.Model != tc.want {
			t.Errorf("%s: model = %q (err %v), want %q", name, res.Model, err, tc.want)
		}
	}
}
