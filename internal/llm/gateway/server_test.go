package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/cache"
	"unipd-voice-assistant/internal/llm/gateway"
	"unipd-voice-assistant/internal/llm/router"
)

type step struct {
	resp   *llm.ChatResponse
	err    error
	deltas []llm.Delta
}

type fake struct {
	name  string
	mu    sync.Mutex
	steps []step
	calls int
	last  llm.ChatRequest
}

func (f *fake) Name() string { return f.name }
func (f *fake) next(req llm.ChatRequest) step {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = req
	i := f.calls
	if i >= len(f.steps) {
		i = len(f.steps) - 1
	}
	f.calls++
	return f.steps[i]
}
func (f *fake) Chat(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	s := f.next(req)
	if s.err != nil {
		return nil, s.err
	}
	r := *s.resp
	r.Provider = f.name
	return &r, nil
}
func (f *fake) ChatStream(_ context.Context, req llm.ChatRequest) iter.Seq2[llm.Delta, error] {
	s := f.next(req)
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

var okResp = step{resp: &llm.ChatResponse{Content: "ciao", Model: "gpt-x-2026", FinishReason: "stop",
	Usage: llm.Usage{PromptTokens: 1_000_000, CompletionTokens: 500_000, TotalTokens: 1_500_000, CachedPromptTokens: 200_000, ReasoningTokens: 10},
	Meta:  llm.CallMeta{HTTPStatus: 200, ProviderRequestID: "prov-req", Region: "East US", ProviderResponseID: "chatcmpl-up"}}}

func apiFail(status int, retryable bool) step {
	return step{err: &llm.Error{Provider: "a", Status: status, Retryable: retryable, Err: errors.New("boom")}}
}

type env struct {
	srv *httptest.Server
	led *ledger
	p   *fake
}

func newEnv(t *testing.T, steps ...step) *env {
	t.Helper()
	p := &fake{name: "azure", steps: steps}
	led := &ledger{}
	r := router.New(router.Config{
		Aliases: map[string][]router.Target{"smart": {{Provider: p, Model: "dep", Price: llm.Price{In: 1, Out: 2, CachedIn: 0.5}}}},
		Retry:   router.RetryPolicy{MaxAttempts: 1},
		Ledger:  led,
		Cache:   cache.New(10, time.Hour, nil),
		Sleep:   func(context.Context, time.Duration) error { return nil },
	})
	mux := http.NewServeMux()
	gateway.New(r, []string{"smart"}, nil, nil).Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &env{srv: srv, led: led, p: p}
}

// reply is a response whose body has already been read and closed.
type reply struct {
	StatusCode int
	Header     http.Header
}

func do(t *testing.T, method, url, body string, hdr map[string]string) (reply, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return reply{StatusCode: resp.StatusCode, Header: resp.Header}, b
}

func (e *env) post(t *testing.T, body string, hdr map[string]string) (reply, []byte) {
	t.Helper()
	return do(t, http.MethodPost, e.srv.URL+"/v1/chat/completions", body, hdr)
}

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not JSON: %v: %s", err, b)
	}
	return m
}

func get(m map[string]any, path ...string) any {
	var cur any = m
	for _, k := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[k]
	}
	return cur
}

const simple = `{"model":"smart","messages":[{"role":"user","content":"hi"}]}`

func TestChatSuccessShapeUsageAndGatewayBlock(t *testing.T) {
	e := newEnv(t, okResp)
	resp, b := e.post(t, `{"model":"smart","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}],"max_tokens":50,"metadata":{"caller":"rag","purpose":"answer","evil":"x"}}`,
		map[string]string{"X-Request-Id": "my-req-1", "traceparent": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Request-Id") != "my-req-1" {
		t.Fatalf("status=%d rid=%q body=%s", resp.StatusCode, resp.Header.Get("X-Request-Id"), b)
	}
	m := decode(t, b)
	if get(m, "object") != "chat.completion" || get(m, "id") != "chatcmpl-my-req-1" || get(m, "model") != "gpt-x-2026" {
		t.Errorf("envelope wrong: %s", b)
	}
	ch := get(m, "choices").([]any)[0].(map[string]any)
	if get(ch, "message", "content") != "ciao" || get(ch, "message", "role") != "assistant" || ch["finish_reason"] != "stop" {
		t.Errorf("choice wrong: %v", ch)
	}
	// cost: (800k*1 + 200k*0.5 + 500k*2)/1M = 0.8+0.1+1.0 = 1.9
	if get(m, "usage", "cost_usd") != 1.9 || get(m, "usage", "prompt_tokens") != 1e6 ||
		get(m, "usage", "prompt_tokens_details", "cached_tokens") != 2e5 || get(m, "usage", "completion_tokens_details", "reasoning_tokens") != 10.0 {
		t.Errorf("usage wrong: %v", m["usage"])
	}
	g := get(m, "gateway").(map[string]any)
	if g["alias"] != "smart" || g["provider"] != "azure" || g["model"] != "dep" || g["attempts"] != 1.0 || g["fallback_used"] != false ||
		g["cached"] != false || g["request_id"] != "my-req-1" || g["trace_id"] != "0af7651916cd43dd8448eb211c80319c" {
		t.Errorf("gateway block wrong: %v", g)
	}
	if get(g, "meta", "provider_request_id") != "prov-req" || get(g, "meta", "region") != "East US" {
		t.Errorf("provider meta missing from gateway.meta: %v", g["meta"])
	}
	// What reached the provider and the ledger.
	if e.p.last.Model != "dep" || e.p.last.MaxTokens != 50 || len(e.p.last.Messages) != 2 {
		t.Errorf("provider got %+v", e.p.last)
	}
	rec := e.led.recs[0]
	if rec.Caller != "rag" || rec.Purpose != "answer" || rec.TraceID != "0af7651916cd43dd8448eb211c80319c" || rec.RequestID != "my-req-1" {
		t.Errorf("ledger = %+v", rec)
	}
	if _, ok := e.p.last.Metadata["evil"]; ok {
		t.Error("non-whitelisted metadata must be dropped")
	}
}

func TestRequestIDGeneratedWhenMissingOrMalformed(t *testing.T) {
	e := newEnv(t, okResp)
	for _, hdr := range []map[string]string{nil, {"X-Request-Id": "bad id with spaces!"}} {
		resp, _ := e.post(t, simple, hdr)
		id := resp.Header.Get("X-Request-Id")
		if len(id) != 16 {
			t.Errorf("hdr %v: generated id = %q", hdr, id)
		}
	}
}

func TestValidationErrors(t *testing.T) {
	e := newEnv(t, okResp)
	tests := map[string]string{
		"empty body":    ``,
		"bad json":      `{"model":`,
		"no model":      `{"messages":[{"role":"user","content":"x"}]}`,
		"no messages":   `{"model":"smart","messages":[]}`,
		"bad role":      `{"model":"smart","messages":[{"role":"robot","content":"x"}]}`,
		"tools":         `{"model":"smart","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function"}]}`,
		"n=2":           `{"model":"smart","messages":[{"role":"user","content":"x"}],"n":2}`,
		"image part":    `{"model":"smart","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		"negative max":  `{"model":"smart","messages":[{"role":"user","content":"x"}],"max_tokens":-1}`,
		"content shape": `{"model":"smart","messages":[{"role":"user","content":42}]}`,
	}
	for name, body := range tests {
		resp, b := e.post(t, body, nil)
		m := decode(t, b)
		if resp.StatusCode != http.StatusBadRequest || get(m, "error", "code") != "invalid_request" || get(m, "error", "request_id") == "" || get(m, "error", "retryable") != false {
			t.Errorf("%s: status=%d body=%s", name, resp.StatusCode, b)
		}
	}
	if e.p.callCount() != 0 {
		t.Error("invalid requests must never reach a provider")
	}
	huge := `{"model":"smart","messages":[{"role":"user","content":"` + strings.Repeat("x", 2<<20) + `"}]}`
	if resp, _ := e.post(t, huge, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("oversized body: status %d", resp.StatusCode)
	}
}

func TestContentPartsAndDeveloperRole(t *testing.T) {
	e := newEnv(t, okResp)
	body := `{"model":"smart","messages":[{"role":"developer","content":"rules"},{"role":"user","content":[{"type":"text","text":"ci"},{"type":"text","text":"ao"}]}],"stop":"END","max_completion_tokens":7,"max_tokens":9}`
	if resp, b := e.post(t, body, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	got := e.p.last
	if got.Messages[0].Role != llm.RoleSystem || got.Messages[1].Content != "ciao" || len(got.Stop) != 1 || got.Stop[0] != "END" || got.MaxTokens != 7 {
		t.Errorf("provider got %+v", got)
	}
}

func TestUnknownModelIs404AndNotAMetricLabel(t *testing.T) {
	e := newEnv(t, okResp)
	resp, b := e.post(t, `{"model":"user-controlled-name","messages":[{"role":"user","content":"x"}]}`, nil)
	if resp.StatusCode != http.StatusNotFound || get(decode(t, b), "error", "code") != "model_not_found" {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	_, mb := do(t, http.MethodGet, e.srv.URL+"/metrics", "", nil)
	if strings.Contains(string(mb), "user-controlled-name") || !strings.Contains(string(mb), `alias="unknown"`) {
		t.Errorf("metric labels must not contain user input:\n%s", mb)
	}
}

func TestProviderFailureMapping(t *testing.T) {
	e := newEnv(t, apiFail(503, true))
	resp, b := e.post(t, simple, nil)
	m := decode(t, b)
	if resp.StatusCode != http.StatusServiceUnavailable || get(m, "error", "code") != "provider_unavailable" || get(m, "error", "retryable") != true {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	e2 := newEnv(t, apiFail(400, false))
	resp, b = e2.post(t, simple, nil)
	if resp.StatusCode != http.StatusBadRequest || get(decode(t, b), "error", "code") != "provider_rejected" {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
}

func TestCacheHitAndBypassViaHeader(t *testing.T) {
	e := newEnv(t, okResp)
	body := `{"model":"smart","temperature":0,"messages":[{"role":"user","content":"hi"}]}`
	e.post(t, body, nil)
	_, b := e.post(t, body, nil)
	m := decode(t, b)
	if get(m, "gateway", "cached") != true || get(m, "usage", "cost_usd") != 0.0 || get(m, "usage", "prompt_tokens") != 1e6 || e.p.callCount() != 1 {
		t.Errorf("second call should be a free cache hit: calls=%d body=%s", e.p.callCount(), b)
	}
	_, b = e.post(t, body, map[string]string{"Cache-Control": "no-cache"})
	if get(decode(t, b), "gateway", "cached") != false || e.p.callCount() != 2 {
		t.Errorf("Cache-Control: no-cache must bypass the cache; calls=%d", e.p.callCount())
	}
}

// sseEvents splits an SSE body into (event, data) pairs.
func sseEvents(t *testing.T, body string) (events []struct{ Name, Data string }) {
	t.Helper()
	sc := bufio.NewScanner(strings.NewReader(body))
	var name string
	for sc.Scan() {
		switch line := sc.Text(); {
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			events = append(events, struct{ Name, Data string }{name, strings.TrimSpace(strings.TrimPrefix(line, "data:"))})
			name = ""
		}
	}
	return events
}

func TestStreamingSequence(t *testing.T) {
	final := llm.Delta{FinishReason: "stop", Usage: &llm.Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000, TotalTokens: 2_000_000},
		Meta: &llm.CallMeta{ProviderRequestID: "prov-s", TTFTMS: 42}}
	e := newEnv(t, step{deltas: []llm.Delta{{Text: "ci"}, {Text: "ao"}, final}})
	resp, b := e.post(t, `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-Id": "s-1"})
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") || resp.Header.Get("X-Request-Id") != "s-1" {
		t.Fatalf("status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	ev := sseEvents(t, string(b))
	if ev[len(ev)-1].Data != "[DONE]" {
		t.Fatalf("stream must end with [DONE]: %s", b)
	}
	var text string
	var sawRole, sawFinish bool
	var last map[string]any
	for _, x := range ev[:len(ev)-1] {
		m := decode(t, []byte(x.Data))
		if m["object"] != "chat.completion.chunk" || m["id"] != "chatcmpl-s-1" {
			t.Errorf("chunk envelope: %s", x.Data)
		}
		chs := m["choices"].([]any)
		if len(chs) == 0 {
			last = m
			continue
		}
		c := chs[0].(map[string]any)
		d := get(c, "delta").(map[string]any)
		if d["role"] == "assistant" {
			sawRole = true
		}
		if s, ok := d["content"].(string); ok {
			text += s
		}
		if c["finish_reason"] == "stop" {
			sawFinish = true
		}
		if _, has := m["usage"]; has {
			t.Errorf("intermediate chunks must not carry usage: %s", x.Data)
		}
	}
	if text != "ciao" || !sawRole || !sawFinish {
		t.Errorf("text=%q role=%v finish=%v", text, sawRole, sawFinish)
	}
	if last == nil || get(last, "usage", "cost_usd") != 3.0 || get(last, "gateway", "provider") != "azure" ||
		get(last, "gateway", "meta", "ttft_ms") != 42.0 || get(last, "gateway", "request_id") != "s-1" {
		t.Errorf("final usage+gateway chunk wrong: %v", last)
	}
}

func TestStreamErrorBeforeFirstTokenIsAPlainHTTPError(t *testing.T) {
	e := newEnv(t, apiFail(503, true))
	resp, b := e.post(t, `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") ||
		get(decode(t, b), "error", "code") != "provider_unavailable" {
		t.Errorf("%d %q %s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
}

func TestStreamErrorMidwayIsAnErrorEventWithoutDone(t *testing.T) {
	e := newEnv(t, step{deltas: []llm.Delta{{Text: "par"}}, err: &llm.Error{Provider: "a", Retryable: true, Err: errors.New("reset")}})
	resp, b := e.post(t, `{"model":"smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d (headers were already sent)", resp.StatusCode)
	}
	ev := sseEvents(t, string(b))
	last := ev[len(ev)-1]
	if last.Name != "error" || get(decode(t, []byte(last.Data)), "error", "code") == nil || strings.Contains(string(b), "[DONE]") {
		t.Errorf("want a final error event and no [DONE]:\n%s", b)
	}
}

func TestModels(t *testing.T) {
	e := newEnv(t, okResp)
	_, b := do(t, http.MethodGet, e.srv.URL+"/v1/models", "", nil)
	data := decode(t, b)["data"].([]any)
	if len(data) != 1 || data[0].(map[string]any)["id"] != "smart" {
		t.Errorf("models = %s", b)
	}
}

// chatOnly satisfies Chatter but not Embedder.
type chatOnly struct{ gateway.Chatter }

func TestEmbeddingsAre501WithoutAnEmbedder(t *testing.T) {
	mux := http.NewServeMux()
	gateway.New(chatOnly{}, []string{"smart"}, nil, nil).Routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	resp, b := do(t, http.MethodPost, srv.URL+"/v1/embeddings", `{"model":"embed","input":"x"}`, nil)
	if resp.StatusCode != http.StatusNotImplemented || get(decode(t, b), "error", "code") != "not_implemented" {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
}

func TestMetricsExposition(t *testing.T) {
	e := newEnv(t, okResp)
	body := `{"model":"smart","temperature":0,"messages":[{"role":"user","content":"hi"}]}`
	e.post(t, body, nil) // real call
	e.post(t, body, nil) // cache hit: counted as a hit, no tokens or cost
	resp, b := do(t, http.MethodGet, e.srv.URL+"/metrics", "", nil)
	out := string(b)
	for _, want := range []string{
		`llm_requests_total{alias="smart",provider="azure",status="ok"} 2`,
		`llm_cache_hits_total{alias="smart"} 1`,
		`llm_tokens_total{alias="smart",kind="prompt"} 1e+06`,
		`llm_tokens_total{alias="smart",kind="completion"} 500000`,
		`llm_tokens_total{alias="smart",kind="cached_prompt"} 200000`,
		`llm_tokens_total{alias="smart",kind="reasoning"} 10`,
		`llm_cost_usd_total{alias="smart"} 1.9`,
		`llm_request_duration_seconds_count{alias="smart"} 2`,
		`llm_request_duration_seconds_bucket{alias="smart",le="+Inf"} 2`,
		"# TYPE llm_request_duration_seconds histogram",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q\n%s", want, out)
		}
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("content type = %q", resp.Header.Get("Content-Type"))
	}
}

func TestMetricsCountFallback(t *testing.T) {
	a := &fake{name: "a", steps: []step{apiFail(500, true)}}
	b := &fake{name: "b", steps: []step{okResp}}
	r := router.New(router.Config{
		Aliases: map[string][]router.Target{"smart": {{Provider: a, Model: "m"}, {Provider: b, Model: "m"}}},
		Retry:   router.RetryPolicy{MaxAttempts: 1},
	})
	mux := http.NewServeMux()
	gateway.New(r, []string{"smart"}, nil, nil).Routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	_, bb := do(t, http.MethodPost, srv.URL+"/v1/chat/completions", simple, nil)
	if get(decode(t, bb), "gateway", "fallback_used") != true {
		t.Fatalf("body = %s", bb)
	}
	_, mb := do(t, http.MethodGet, srv.URL+"/metrics", "", nil)
	if !strings.Contains(string(mb), `llm_fallback_total{alias="smart"} 1`) {
		t.Errorf("fallback not counted:\n%s", mb)
	}
}

func TestFailedRequestsAddNoTokenSeries(t *testing.T) {
	e := newEnv(t, okResp)
	e.post(t, `{"model":"nope","messages":[{"role":"user","content":"x"}]}`, nil)
	_, b := do(t, http.MethodGet, e.srv.URL+"/metrics", "", nil)
	if strings.Contains(string(b), `llm_tokens_total{alias="unknown"`) {
		t.Errorf("failed requests must not create token series:\n%s", b)
	}
}

// The roadmap requires p95 gateway overhead (excluding provider time) < 10 ms.
// With an instantaneous in-memory provider, the whole HTTP round trip is overhead.
func TestGatewayOverheadP95(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	e := newEnv(t, okResp)
	body := `{"model":"smart","messages":[{"role":"user","content":"hi"}]}` // no temperature: never cached
	const n = 500
	d := make([]time.Duration, 0, n)
	for range n {
		start := time.Now()
		if resp, _ := e.post(t, body, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		d = append(d, time.Since(start))
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	p95 := d[n*95/100]
	t.Logf("gateway overhead: p50=%v p95=%v max=%v", d[n/2], p95, d[n-1])
	if p95 > 10*time.Millisecond {
		t.Errorf("p95 overhead %v exceeds 10ms", p95)
	}
}

func TestMetricsCounterFunc(t *testing.T) {
	m := gateway.NewMetrics()
	var n float64 = 3
	m.AddCounterFunc("llm_ledger_dropped_total", "Usage records dropped.", func() float64 { return n })
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	_, b := do(t, http.MethodGet, srv.URL, "", nil)
	if !strings.Contains(string(b), "# TYPE llm_ledger_dropped_total counter\nllm_ledger_dropped_total 3\n") {
		t.Errorf("func counter missing:\n%s", b)
	}
	n = 4 // read at scrape time, not registration time
	_, b = do(t, http.MethodGet, srv.URL, "", nil)
	if !strings.Contains(string(b), "llm_ledger_dropped_total 4") {
		t.Errorf("value must be read on every scrape:\n%s", b)
	}
}
