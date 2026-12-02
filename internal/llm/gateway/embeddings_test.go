package gateway_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/gateway"
	"unipd-voice-assistant/internal/llm/router"
)

type embedder struct {
	name  string
	mu    sync.Mutex
	dims  int
	err   error
	calls int
	last  llm.EmbedRequest
}

func (e *embedder) Name() string { return e.name }
func (e *embedder) Embed(_ context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	e.last = req
	if e.err != nil {
		return nil, e.err
	}
	out := make([][]float32, len(req.Input))
	for i := range out {
		out[i] = make([]float32, e.dims)
		out[i][0] = 0.6
		out[i][1] = 0.8
	}
	return &llm.EmbedResponse{Embeddings: out, Model: "bge-m3:latest", Usage: llm.Usage{PromptTokens: 40, TotalTokens: 40},
		Meta: llm.CallMeta{HTTPStatus: 200, ProviderModel: "bge-m3:latest", LatencyMS: 12}}, nil
}

func embedEnv(t *testing.T, targets ...*embedder) (*httptest.Server, *ledger) {
	t.Helper()
	led := &ledger{}
	var ts []router.EmbedTarget
	for _, e := range targets {
		ts = append(ts, router.EmbedTarget{Embedder: e, Model: "bge-m3", Price: llm.Price{In: 1000}})
	}
	r := router.New(router.Config{
		Embeddings: map[string]router.EmbedChain{"embed": {Targets: ts, Dimensions: 1024}},
		Retry:      router.RetryPolicy{MaxAttempts: 1},
		Ledger:     led,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})
	mux := http.NewServeMux()
	gateway.New(r, []string{"embed"}, nil, nil).Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led
}

func TestEmbeddingsFloatResponse(t *testing.T) {
	em := &embedder{name: "ollama", dims: 1024}
	srv, led := embedEnv(t, em)
	resp, b := do(t, http.MethodPost, srv.URL+"/v1/embeddings",
		`{"model":"embed","input":["uno","due"],"input_type":"document","metadata":{"caller":"indexer"}}`, map[string]string{"X-Request-Id": "e-1"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Request-Id") != "e-1" {
		t.Fatalf("%d %s", resp.StatusCode, b[:min(len(b), 300)])
	}
	m := decode(t, b)
	data := m["data"].([]any)
	if m["object"] != "list" || len(data) != 2 || m["model"] != "bge-m3:latest" {
		t.Fatalf("envelope: object=%v n=%d model=%v", m["object"], len(data), m["model"])
	}
	d0 := data[0].(map[string]any)
	vec := d0["embedding"].([]any)
	if d0["object"] != "embedding" || d0["index"] != 0.0 || len(vec) != 1024 || math.Abs(vec[0].(float64)-0.6) > 1e-6 {
		t.Errorf("data[0] wrong: object=%v index=%v len=%d", d0["object"], d0["index"], len(vec))
	}
	// 40 tokens * $1000 per 1M = 0.04
	if get(m, "usage", "prompt_tokens") != 40.0 || get(m, "usage", "total_tokens") != 40.0 || get(m, "usage", "cost_usd") != 0.04 {
		t.Errorf("usage = %v", m["usage"])
	}
	g := get(m, "gateway").(map[string]any)
	if g["alias"] != "embed" || g["provider"] != "ollama" || g["request_id"] != "e-1" || get(g, "meta", "provider_model") != "bge-m3:latest" {
		t.Errorf("gateway = %v", g)
	}
	if em.last.Model != "bge-m3" || em.last.InputType != "document" || len(em.last.Input) != 2 {
		t.Errorf("embedder got %+v", em.last)
	}
	rec := led.recs[0]
	if rec.Caller != "indexer" || rec.Purpose != "embed" || rec.ModelAlias != "embed" || rec.Usage.PromptTokens != 40 || rec.RequestID != "e-1" {
		t.Errorf("ledger = %+v", rec)
	}
}

func TestEmbeddingsBase64MatchesWhatTheStockOpenAIClientExpects(t *testing.T) {
	srv, _ := embedEnv(t, &embedder{name: "ollama", dims: 1024})
	_, b := do(t, http.MethodPost, srv.URL+"/v1/embeddings", `{"model":"embed","input":"uno","encoding_format":"base64"}`, nil)
	s, ok := get(decode(t, b), "data").([]any)[0].(map[string]any)["embedding"].(string)
	if !ok {
		t.Fatalf("base64 mode must return a string: %s", b[:200])
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) != 4*1024 {
		t.Fatalf("len=%d err=%v", len(raw), err)
	}
	f0 := math.Float32frombits(binary.LittleEndian.Uint32(raw[0:4]))
	f1 := math.Float32frombits(binary.LittleEndian.Uint32(raw[4:8]))
	if math.Abs(float64(f0)-0.6) > 1e-6 || math.Abs(float64(f1)-0.8) > 1e-6 {
		t.Errorf("little-endian float32 decoding gave %v %v", f0, f1)
	}
}

func TestEmbeddingsValidation(t *testing.T) {
	em := &embedder{name: "ollama", dims: 1024}
	srv, _ := embedEnv(t, em)
	many := `["` + strings.Repeat(`x","`, 128) + `x"]`
	tests := map[string]string{
		"no body":          ``,
		"no model":         `{"input":"x"}`,
		"no input":         `{"model":"embed"}`,
		"input not string": `{"model":"embed","input":5}`,
		"token arrays":     `{"model":"embed","input":[[1,2,3]]}`,
		"empty list":       `{"model":"embed","input":[]}`,
		"empty string":     `{"model":"embed","input":["ok",""]}`,
		"too many":         `{"model":"embed","input":` + many + `}`,
		"bad encoding":     `{"model":"embed","input":"x","encoding_format":"hex"}`,
		"bad input_type":   `{"model":"embed","input":"x","input_type":"title"}`,
		"dimensions":       `{"model":"embed","input":"x","dimensions":256}`,
	}
	for name, body := range tests {
		resp, b := do(t, http.MethodPost, srv.URL+"/v1/embeddings", body, nil)
		if resp.StatusCode != http.StatusBadRequest || get(decode(t, b), "error", "code") != "invalid_request" {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if em.calls != 0 {
		t.Error("invalid requests must never reach the embedder")
	}
}

func TestEmbeddingsUnknownAliasAndChatAliasConfusion(t *testing.T) {
	srv, _ := embedEnv(t, &embedder{name: "ollama", dims: 1024})
	resp, b := do(t, http.MethodPost, srv.URL+"/v1/embeddings", `{"model":"smart","input":"x"}`, nil)
	if resp.StatusCode != http.StatusNotFound || get(decode(t, b), "error", "code") != "model_not_found" {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	// and the embedding alias is not a chat model
	resp, b = do(t, http.MethodPost, srv.URL+"/v1/chat/completions", `{"model":"embed","messages":[{"role":"user","content":"x"}]}`, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("chat with an embedding alias: %d %s", resp.StatusCode, b)
	}
}

func TestEmbeddingsFallbackAndDimensionGuard(t *testing.T) {
	down := &embedder{name: "a", dims: 1024, err: &llm.Error{Provider: "a", Status: 503, Retryable: true, Err: errors.New("down")}}
	ok := &embedder{name: "b", dims: 1024}
	srv, _ := embedEnv(t, down, ok)
	_, b := do(t, http.MethodPost, srv.URL+"/v1/embeddings", `{"model":"embed","input":"x"}`, nil)
	if get(decode(t, b), "gateway", "fallback_used") != true || get(decode(t, b), "gateway", "provider") != "b" {
		t.Errorf("fallback not used: %s", b[:300])
	}

	wrong := &embedder{name: "w", dims: 768}
	srv2, _ := embedEnv(t, wrong)
	resp, b := do(t, http.MethodPost, srv2.URL+"/v1/embeddings", `{"model":"embed","input":"x"}`, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || strings.Contains(string(b), `"embedding"`) {
		t.Errorf("a wrong-sized vector must never reach the caller: %d %s", resp.StatusCode, b)
	}
}

func TestEmbeddingMetrics(t *testing.T) {
	srv, _ := embedEnv(t, &embedder{name: "ollama", dims: 1024})
	do(t, http.MethodPost, srv.URL+"/v1/embeddings", `{"model":"embed","input":"x"}`, nil)
	_, b := do(t, http.MethodGet, srv.URL+"/metrics", "", nil)
	for _, want := range []string{`llm_requests_total{alias="embed",provider="ollama",status="ok"} 1`, `llm_tokens_total{alias="embed",kind="prompt"} 40`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("metrics missing %q\n%s", want, b)
		}
	}
}
