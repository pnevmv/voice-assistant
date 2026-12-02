// Package router owns the gateway's reliability policy: alias → provider chain,
// retry with exponential backoff and jitter (honouring Retry-After), fallback
// to the next provider, a per-target circuit breaker, cost computation and the
// usage ledger. Providers never retry or fall back themselves.
package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"sync"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/cache"
)

// Target is one entry of an alias chain: a provider, the concrete model or
// deployment name to send, and its price.
type Target struct {
	Provider llm.Provider
	Model    string
	Price    llm.Price
}

func (t Target) key() string { return t.Provider.Name() + "/" + t.Model }

type RetryPolicy struct {
	MaxAttempts   int           // per target, including the first call
	BaseDelay     time.Duration // delay before the 2nd attempt; doubles each time
	MaxDelay      time.Duration
	MaxRetryAfter time.Duration // a longer Retry-After skips to the next target instead of waiting
}

type BreakerConfig struct {
	Threshold int           // consecutive failures that open the breaker
	OpenFor   time.Duration // how long it stays open before one probe is allowed
}

type Config struct {
	Aliases map[string][]Target
	// Embeddings maps an embedding alias ("embed") to its provider chain.
	Embeddings map[string]EmbedChain
	Retry      RetryPolicy
	Breaker    BreakerConfig
	Ledger     llm.Ledger // optional
	// Cache, when set, serves repeated temperature-0 non-streaming requests
	// without calling a provider. Streaming requests are never cached.
	Cache Cache

	// Injectable for tests.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
	Rand  func() float64 // in [0,1)
}

var (
	// ErrUnknownAlias: the requested model is not an alias in the config.
	ErrUnknownAlias = errors.New("unknown model alias")
	// ErrBadRequest wraps a provider rejection that no other provider can fix
	// (HTTP 400/413/422): returned immediately, no retry, no fallback.
	ErrBadRequest  = errors.New("request rejected by provider")
	errBreakerOpen = errors.New("circuit breaker open")
)

// Info describes how a request was served; it becomes the `gateway` block.
type Info struct {
	RequestID    string `json:"request_id"`
	Alias        string `json:"alias"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Attempts     int    `json:"attempts"`
	FallbackUsed bool   `json:"fallback_used"`
	Cached       bool   `json:"cached"`
	LatencyMS    int64  `json:"latency_ms"`
}

// Result is a completed non-streaming call. Usage.CostUSD is filled in.
type Result struct {
	*llm.ChatResponse
	Info Info
}

// Cache is satisfied by *cache.LRU.
type Cache interface {
	Get(key string) (*llm.ChatResponse, bool)
	Set(key string, resp *llm.ChatResponse)
}

type Router struct {
	cfg      Config
	mu       sync.Mutex
	breakers map[string]*breaker
}

func New(cfg Config) *Router {
	if cfg.Retry.MaxAttempts < 1 {
		cfg.Retry.MaxAttempts = 3
	}
	if cfg.Retry.BaseDelay <= 0 {
		cfg.Retry.BaseDelay = 300 * time.Millisecond
	}
	if cfg.Retry.MaxDelay <= 0 {
		cfg.Retry.MaxDelay = 5 * time.Second
	}
	if cfg.Retry.MaxRetryAfter <= 0 {
		cfg.Retry.MaxRetryAfter = 10 * time.Second
	}
	if cfg.Breaker.Threshold < 1 {
		cfg.Breaker.Threshold = 5
	}
	if cfg.Breaker.OpenFor <= 0 {
		cfg.Breaker.OpenFor = 30 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	if cfg.Rand == nil {
		cfg.Rand = mrand.Float64
	}
	return &Router{cfg: cfg, breakers: map[string]*breaker{}}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *Router) breakerFor(t Target) *breaker {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.breakers[t.key()]
	if !ok {
		b = &breaker{threshold: r.cfg.Breaker.Threshold, openFor: r.cfg.Breaker.OpenFor}
		r.breakers[t.key()] = b
	}
	return b
}

// callState accumulates what the ledger and the gateway block need.
type callState struct {
	reqID    string
	alias    string
	start    time.Time
	attempts int
	cached   bool
	lastErr  error
	lastMeta llm.CallMeta
}

// namedProvider lets a cache hit be recorded under the provider that originally
// produced the answer.
type namedProvider string

func (n namedProvider) Name() string { return string(n) }
func (namedProvider) Chat(context.Context, llm.ChatRequest) (*llm.ChatResponse, error) {
	return nil, errors.New("not callable")
}
func (namedProvider) ChatStream(context.Context, llm.ChatRequest) iter.Seq2[llm.Delta, error] {
	return func(yield func(llm.Delta, error) bool) { yield(llm.Delta{}, errors.New("not callable")) }
}

func newRequestID(md map[string]string) string {
	if id := md["request_id"]; id != "" {
		return id
	}
	var b [8]byte
	_, _ = rand.Read(b[:]) // crypto/rand never fails on supported platforms
	return hex.EncodeToString(b[:])
}

// outcome of one attempt, decided in one place for Chat and ChatStream.
type verdict int

const (
	retrySame  verdict = iota // wait and call the same target again
	nextTarget                // give up on this target, try the next one
	fatal                     // stop everything (client error, cancellation)
)

// judge classifies an attempt error and updates the breaker. It returns the
// verdict and, for retrySame, how long to wait first.
func (r *Router) judge(ctx context.Context, b *breaker, err error, attempt int) (verdict, time.Duration) {
	if ctx.Err() != nil {
		b.release()
		return fatal, 0
	}
	var le *llm.Error
	if errors.As(err, &le) {
		switch le.Status {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
			b.release() // our request is at fault, not the provider's health
			return fatal, 0
		}
	}
	b.failure(r.cfg.Now())
	if le == nil || !le.Retryable || attempt >= r.cfg.Retry.MaxAttempts || b.isOpen(r.cfg.Now()) {
		return nextTarget, 0
	}
	if le.RetryAfter > 0 {
		if le.RetryAfter > r.cfg.Retry.MaxRetryAfter {
			return nextTarget, 0
		}
		return retrySame, le.RetryAfter
	}
	d := r.cfg.Retry.BaseDelay << (attempt - 1)
	if d <= 0 || d > r.cfg.Retry.MaxDelay {
		d = r.cfg.Retry.MaxDelay
	}
	// Jitter in [d/2, d] so synchronised clients do not retry in lockstep.
	return retrySame, d/2 + time.Duration(r.cfg.Rand()*float64(d/2))
}

func (r *Router) record(st *callState, t *Target, md map[string]string, stream bool, idx int, usage llm.Usage, meta llm.CallMeta, finish string, err error) Info {
	info := Info{RequestID: st.reqID, Alias: st.alias, Attempts: st.attempts, FallbackUsed: idx > 0, Cached: st.cached,
		LatencyMS: r.cfg.Now().Sub(st.start).Milliseconds()}
	rec := llm.UsageRecord{TS: st.start.UTC(), RequestID: st.reqID, TraceID: md["trace_id"],
		Caller: md["caller"], Purpose: md["purpose"], ModelAlias: st.alias,
		Stream: stream, Cached: st.cached, Attempts: st.attempts, FallbackUsed: idx > 0, FinishReason: finish,
		LatencyMS: info.LatencyMS, Usage: usage, Meta: meta}
	if t != nil {
		info.Provider, info.Model = t.Provider.Name(), t.Model
		rec.Provider, rec.Model = info.Provider, info.Model
	}
	if err != nil {
		rec.Status, rec.ErrorClass = "error", classOf(err)
	} else {
		rec.Status = "ok"
	}
	if r.cfg.Ledger != nil {
		if lerr := r.cfg.Ledger.Record(rec); lerr != nil {
			// Never fail the request over accounting.
			slog.Warn("usage ledger write failed", "request_id", st.reqID, "err", lerr)
		}
	}
	return info
}

func classOf(err error) string {
	var le *llm.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	case errors.Is(err, llm.ErrAllProvidersFailed): // before the *llm.Error cases: it wraps the last one
		return "all_providers_failed"
	case errors.Is(err, ErrBadRequest):
		return "bad_request"
	case errors.As(err, &le) && le.Status == http.StatusTooManyRequests:
		return "rate_limited"
	case errors.As(err, &le) && le.Status >= 500:
		return "provider_5xx"
	case errors.As(err, &le) && le.Status == 0:
		return "transport"
	}
	return "provider_error"
}

// fatalErr maps a fatal attempt error to what the caller sees: the context
// error when the caller cancelled, otherwise ErrBadRequest wrapping the cause.
func fatalErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", ErrBadRequest, err)
}

func wrapErr(chainErr, last error) error {
	if last == nil {
		return chainErr
	}
	return fmt.Errorf("%w: %w", chainErr, last)
}

// Chat runs a non-streaming request through the alias chain.
func (r *Router) Chat(ctx context.Context, req llm.ChatRequest) (*Result, error) {
	chain, ok := r.cfg.Aliases[req.Model]
	if !ok || len(chain) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAlias, req.Model)
	}
	st := &callState{reqID: newRequestID(req.Metadata), alias: req.Model, start: r.cfg.Now()}
	useCache := r.cfg.Cache != nil && cache.Cacheable(req)
	var ckey string
	if useCache {
		ckey = cache.Key(req)
		if hit, ok := r.cfg.Cache.Get(ckey); ok {
			// A hit costs nothing: the response shows the original token counts
			// (clients may rely on them) with cost 0, but the ledger records
			// zero usage so summing the log gives the real spend.
			st.cached = true
			hit.Usage.CostUSD = 0
			t := Target{Provider: namedProvider(hit.Provider), Model: hit.Model}
			info := r.record(st, &t, req.Metadata, false, 0, llm.Usage{}, llm.CallMeta{}, hit.FinishReason, nil)
			return &Result{ChatResponse: hit, Info: info}, nil
		}
	}
	for idx := range chain {
		t := chain[idx]
		b := r.breakerFor(t)
		if !b.allow(r.cfg.Now()) {
			st.lastErr = errBreakerOpen
			continue
		}
		treq := req
		treq.Model = t.Model
		for attempt := 1; ; attempt++ {
			st.attempts++
			resp, err := t.Provider.Chat(ctx, treq)
			if err == nil {
				b.success()
				if useCache && cache.Storable(resp) {
					r.cfg.Cache.Set(ckey, resp)
				}
				resp.Usage.CostUSD = t.Price.Cost(resp.Usage)
				info := r.record(st, &t, req.Metadata, false, idx, resp.Usage, resp.Meta, resp.FinishReason, nil)
				return &Result{ChatResponse: resp, Info: info}, nil
			}
			st.lastErr = err
			var le *llm.Error
			if errors.As(err, &le) {
				st.lastMeta = le.Meta
			}
			v, wait := r.judge(ctx, b, err, attempt)
			if v == fatal {
				e := fatalErr(ctx, err)
				r.record(st, &t, req.Metadata, false, idx, llm.Usage{}, st.lastMeta, "", e)
				return nil, e
			}
			if v == nextTarget {
				break
			}
			if serr := r.cfg.Sleep(ctx, wait); serr != nil {
				b.release()
				r.record(st, &t, req.Metadata, false, idx, llm.Usage{}, st.lastMeta, "", serr)
				return nil, serr
			}
		}
	}
	err := wrapErr(llm.ErrAllProvidersFailed, st.lastErr)
	r.record(st, nil, req.Metadata, false, len(chain)-1, llm.Usage{}, st.lastMeta, "", err)
	return nil, err
}

// ChatStream runs a streaming request. Retry and fallback are only possible
// before the first content token has been yielded: after that the stream is
// committed to one provider and an error ends it (clients retry the request).
//
// The returned *Info is filled in before the final delta is yielded (and also
// when the stream ends with an error); the final delta carries Usage with
// CostUSD set.
func (r *Router) ChatStream(ctx context.Context, req llm.ChatRequest) (iter.Seq2[llm.Delta, error], *Info) {
	info := &Info{}
	seq := func(yield func(llm.Delta, error) bool) {
		chain, ok := r.cfg.Aliases[req.Model]
		if !ok || len(chain) == 0 {
			yield(llm.Delta{}, fmt.Errorf("%w: %q", ErrUnknownAlias, req.Model))
			return
		}
		st := &callState{reqID: newRequestID(req.Metadata), alias: req.Model, start: r.cfg.Now()}
		for idx := range chain {
			t := chain[idx]
			b := r.breakerFor(t)
			if !b.allow(r.cfg.Now()) {
				st.lastErr = errBreakerOpen
				continue
			}
			treq := req
			treq.Model = t.Model
			for attempt := 1; ; attempt++ {
				st.attempts++
				started, recorded := false, false
				var streamErr error
				for d, err := range t.Provider.ChatStream(ctx, treq) {
					if err != nil {
						streamErr = err
						break
					}
					if d.Text != "" {
						started = true
					}
					if d.Usage != nil || d.Meta != nil { // final delta
						var u llm.Usage
						if d.Usage != nil {
							u = *d.Usage
							u.CostUSD = t.Price.Cost(u)
							d.Usage = &u
						}
						var m llm.CallMeta
						if d.Meta != nil {
							m = *d.Meta
						}
						b.success()
						*info = r.record(st, &t, req.Metadata, true, idx, u, m, d.FinishReason, nil)
						recorded = true
					}
					if !yield(d, nil) {
						b.release()
						return
					}
				}
				if streamErr == nil {
					b.success()
					if !recorded { // provider ended without a final delta
						*info = r.record(st, &t, req.Metadata, true, idx, llm.Usage{}, llm.CallMeta{}, "", nil)
					}
					return
				}
				st.lastErr = streamErr
				var le *llm.Error
				if errors.As(streamErr, &le) {
					st.lastMeta = le.Meta
				}
				if started { // committed: no fallback after the first token
					b.failure(r.cfg.Now())
					*info = r.record(st, &t, req.Metadata, true, idx, llm.Usage{}, st.lastMeta, "", streamErr)
					yield(llm.Delta{}, streamErr)
					return
				}
				v, wait := r.judge(ctx, b, streamErr, attempt)
				if v == fatal {
					e := fatalErr(ctx, streamErr)
					*info = r.record(st, &t, req.Metadata, true, idx, llm.Usage{}, st.lastMeta, "", e)
					yield(llm.Delta{}, e)
					return
				}
				if v == nextTarget {
					break
				}
				if serr := r.cfg.Sleep(ctx, wait); serr != nil {
					b.release()
					*info = r.record(st, &t, req.Metadata, true, idx, llm.Usage{}, st.lastMeta, "", serr)
					yield(llm.Delta{}, serr)
					return
				}
			}
		}
		err := wrapErr(llm.ErrAllProvidersFailed, st.lastErr)
		*info = r.record(st, nil, req.Metadata, true, len(chain)-1, llm.Usage{}, st.lastMeta, "", err)
		yield(llm.Delta{}, err)
	}
	return seq, info
}
