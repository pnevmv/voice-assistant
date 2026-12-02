package router

import (
	"context"
	"errors"
	"fmt"

	"unipd-voice-assistant/internal/llm"
)

// EmbedTarget is one entry of an embedding chain.
type EmbedTarget struct {
	Embedder llm.Embedder
	Model    string
	Price    llm.Price
}

// EmbedChain is an ordered list of embedders for one alias. Dimensions, when
// set, is enforced on every vector: the vector column has a fixed size, so a
// provider that returns another size must be rejected, not stored.
type EmbedChain struct {
	Targets    []EmbedTarget
	Dimensions int
}

// EmbedResult is a completed embedding call. Usage.CostUSD is filled in.
type EmbedResult struct {
	*llm.EmbedResponse
	Info Info
}

var errDimensions = errors.New("embedding dimension mismatch")

// Embed runs an embedding request through the alias chain with the same retry,
// fallback, breaker and ledger policy as Chat. Embeddings are not cached.
func (r *Router) Embed(ctx context.Context, req llm.EmbedRequest) (*EmbedResult, error) {
	chain, ok := r.cfg.Embeddings[req.Model]
	if !ok || len(chain.Targets) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAlias, req.Model)
	}
	st := &callState{reqID: newRequestID(req.Metadata), alias: req.Model, start: r.cfg.Now()}
	for idx := range chain.Targets {
		t := chain.Targets[idx]
		asTarget := Target{Provider: namedProvider(t.Embedder.Name()), Model: t.Model, Price: t.Price}
		b := r.breakerFor(asTarget)
		if !b.allow(r.cfg.Now()) {
			st.lastErr = errBreakerOpen
			continue
		}
		treq := req
		treq.Model = t.Model
		for attempt := 1; ; attempt++ {
			st.attempts++
			resp, err := t.Embedder.Embed(ctx, treq)
			if err == nil {
				if derr := checkDimensions(resp, chain.Dimensions); derr != nil {
					// A model that returns the wrong size will do so on every call:
					// not retryable, and it counts against the breaker.
					err = &llm.Error{Provider: t.Embedder.Name(), Retryable: false, Meta: resp.Meta, Err: derr}
				}
			}
			if err == nil {
				b.success()
				if resp.Model == "" { // the indexer stores this in chunks.embedding_model: never empty
					resp.Model = t.Model
				}
				resp.Usage.CostUSD = t.Price.Cost(resp.Usage)
				info := r.record(st, &asTarget, req.Metadata, false, idx, resp.Usage, resp.Meta, "", nil)
				return &EmbedResult{EmbedResponse: resp, Info: info}, nil
			}
			st.lastErr = err
			var le *llm.Error
			if errors.As(err, &le) {
				st.lastMeta = le.Meta
			}
			v, wait := r.judge(ctx, b, err, attempt)
			if v == fatal {
				e := fatalErr(ctx, err)
				r.record(st, &asTarget, req.Metadata, false, idx, llm.Usage{}, st.lastMeta, "", e)
				return nil, e
			}
			if v == nextTarget {
				break
			}
			if serr := r.cfg.Sleep(ctx, wait); serr != nil {
				b.release()
				r.record(st, &asTarget, req.Metadata, false, idx, llm.Usage{}, st.lastMeta, "", serr)
				return nil, serr
			}
		}
	}
	err := wrapErr(llm.ErrAllProvidersFailed, st.lastErr)
	r.record(st, nil, req.Metadata, false, len(chain.Targets)-1, llm.Usage{}, st.lastMeta, "", err)
	return nil, err
}

func checkDimensions(resp *llm.EmbedResponse, want int) error {
	if want <= 0 {
		return nil
	}
	for i, v := range resp.Embeddings {
		if len(v) != want {
			return fmt.Errorf("%w: input %d has %d dimensions, the alias is configured for %d", errDimensions, i, len(v), want)
		}
	}
	return nil
}
