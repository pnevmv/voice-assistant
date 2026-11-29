package client_test

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/cache"
	"unipd-voice-assistant/internal/llm/client"
	"unipd-voice-assistant/internal/llm/gateway"
	"unipd-voice-assistant/internal/llm/router"
)

// These tests run the client against the real gateway handler and router with a
// fake provider, so a change to the wire format on either side fails here.

type provider struct {
	mu    sync.Mutex
	steps []func() (*llm.ChatResponse, error)
	calls int
}

func (p *provider) Name() string { return "azure" }
func (p *provider) next() func() (*llm.ChatResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.calls
	if i >= len(p.steps) {
		i = len(p.steps) - 1
	}
	p.calls++
	return p.steps[i]
}
func (p *provider) Chat(context.Context, llm.ChatRequest) (*llm.ChatResponse, error) {
	return p.next()()
}
func (p *provider) ChatStream(context.Context, llm.ChatRequest) iter.Seq2[llm.Delta, error] {
	return func(yield func(llm.Delta, error) bool) {
		if !yield(llm.Delta{Text: "ci"}, nil) || !yield(llm.Delta{Text: "ao"}, nil) {
			return
		}
		yield(llm.Delta{FinishReason: "stop", Usage: &llm.Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000, TotalTokens: 2_000_000},
			Meta: &llm.CallMeta{ProviderRequestID: "prov-s", ProviderModel: "gpt-x", TTFTMS: 7}}, nil)
	}
}

type recorder struct {
	mu   sync.Mutex
	recs []llm.UsageRecord
}

func (r *recorder) Record(u llm.UsageRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, u)
	return nil
}

func gatewayFor(t *testing.T, p *provider) (*client.Client, *recorder) {
	t.Helper()
	rec := &recorder{}
	r := router.New(router.Config{
		Aliases: map[string][]router.Target{"smart": {{Provider: p, Model: "dep", Price: llm.Price{In: 1, Out: 2}}}},
		Retry:   router.RetryPolicy{MaxAttempts: 1},
		Ledger:  rec,
		Cache:   cache.New(10, time.Hour, nil),
	})
	mux := http.NewServeMux()
	gateway.New(r, []string{"smart"}, nil, nil).Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return client.New(srv.URL, client.WithCaller("rag")), rec
}

func okStep() func() (*llm.ChatResponse, error) {
	return func() (*llm.ChatResponse, error) {
		return &llm.ChatResponse{Content: "ciao", Model: "gpt-x", FinishReason: "stop", Provider: "azure",
			Usage: llm.Usage{PromptTokens: 1_000_000, CompletionTokens: 500_000, TotalTokens: 1_500_000},
			Meta:  llm.CallMeta{ProviderRequestID: "prov-1", Region: "East US"}}, nil
	}
}

func TestAgainstRealGatewayChatCacheAndLedger(t *testing.T) {
	c, rec := gatewayFor(t, &provider{steps: []func() (*llm.ChatResponse, error){okStep()}})
	zero := 0.0
	req := client.Request{Model: "smart", Messages: msgs("hi"), Temperature: &zero, Purpose: "answer", RequestID: "it-1"}

	r1, err := c.Chat(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// cost = (1M*1 + 0.5M*2)/1M = 2.0
	if r1.Content != "ciao" || r1.Usage.CostUSD != 2.0 || r1.Gateway.Provider != "azure" || r1.Gateway.Model != "dep" ||
		r1.Gateway.RequestID != "it-1" || r1.Gateway.Cached || r1.Gateway.Meta.ProviderRequestID != "prov-1" || r1.Gateway.Meta.Region != "East US" {
		t.Errorf("r1 = %+v", r1)
	}

	req.RequestID = "it-2"
	r2, err := c.Chat(context.Background(), req)
	if err != nil || !r2.Gateway.Cached || r2.Usage.CostUSD != 0 || r2.Usage.PromptTokens != 1_000_000 {
		t.Fatalf("second call must be a free cache hit: %+v err=%v", r2, err)
	}

	req.NoCache, req.RequestID = true, "it-3"
	if r3, err := c.Chat(context.Background(), req); err != nil || r3.Gateway.Cached {
		t.Errorf("NoCache must bypass: %+v err=%v", r3, err)
	}

	if len(rec.recs) != 3 || rec.recs[0].Caller != "rag" || rec.recs[0].Purpose != "answer" || rec.recs[0].RequestID != "it-1" || !rec.recs[1].Cached {
		t.Errorf("ledger = %+v", rec.recs)
	}
}

func TestAgainstRealGatewayStreaming(t *testing.T) {
	c, _ := gatewayFor(t, &provider{steps: []func() (*llm.ChatResponse, error){okStep()}})
	r, err := client.Collect(c.ChatStream(context.Background(), client.Request{Model: "smart", Messages: msgs("hi"), RequestID: "st-1"}))
	if err != nil {
		t.Fatal(err)
	}
	if r.Content != "ciao" || r.FinishReason != "stop" || r.Usage.CostUSD != 3.0 || r.Gateway.RequestID != "st-1" ||
		r.Gateway.Meta.TTFTMS != 7 || r.Gateway.Meta.ProviderRequestID != "prov-s" || r.Model != "gpt-x" {
		t.Errorf("stream response = %+v", r)
	}
}

func TestAgainstRealGatewayErrors(t *testing.T) {
	failing := func() (*llm.ChatResponse, error) {
		return nil, &llm.Error{Provider: "azure", Status: 503, Retryable: true, Err: errors.New("down")}
	}
	c, _ := gatewayFor(t, &provider{steps: []func() (*llm.ChatResponse, error){failing}})

	_, err := c.Chat(context.Background(), client.Request{Model: "nope", Messages: msgs("x")})
	var ae *client.APIError
	if !errors.As(err, &ae) || ae.Status != 404 || ae.Code != "model_not_found" || ae.Retryable || ae.RequestID == "" {
		t.Errorf("unknown alias: %v", err)
	}
	_, err = c.Chat(context.Background(), client.Request{Model: "smart", Messages: msgs("x")})
	if !errors.As(err, &ae) || ae.Status != 503 || ae.Code != "provider_unavailable" || !ae.Retryable {
		t.Errorf("all providers failed: %v", err)
	}
	ids, err := c.Models(context.Background())
	if err != nil || len(ids) != 1 || ids[0] != "smart" {
		t.Errorf("models = %v err=%v", ids, err)
	}
}
