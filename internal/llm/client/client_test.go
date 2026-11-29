package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/client"
)

const okBody = `{"id":"chatcmpl-r1","object":"chat.completion","model":"gpt-x-2026",
"choices":[{"index":0,"message":{"role":"assistant","content":"ciao"},"finish_reason":"stop"}],
"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"cost_usd":0.0042,
 "prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":7}},
"gateway":{"request_id":"r1","trace_id":"t1","alias":"smart","provider":"azure","model":"dep","attempts":2,
 "fallback_used":true,"cached":false,"latency_ms":1234,
 "meta":{"http_status":200,"provider_request_id":"prov-1","region":"East US","provider_model":"gpt-x-2026","latency_ms":1200,"ttft_ms":0}}}`

type captured struct {
	body map[string]any
	hdr  http.Header
	path string
}

func server(t *testing.T, h func(w http.ResponseWriter, r *http.Request, c *captured)) (*httptest.Server, *captured) {
	t.Helper()
	c := &captured{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.hdr, c.path = r.Header.Clone(), r.URL.Path
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &c.body)
		}
		h(w, r, c)
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

func msgs(s string) []llm.Message { return []llm.Message{{Role: llm.RoleUser, Content: s}} }

func TestChatDecodesEverything(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) { _, _ = w.Write([]byte(okBody)) })
	c := client.New(srv.URL, client.WithCaller("rag"))
	r, err := c.Chat(context.Background(), client.Request{Model: "smart", Messages: msgs("hi")})
	if err != nil {
		t.Fatal(err)
	}
	if r.Content != "ciao" || r.FinishReason != "stop" || r.Model != "gpt-x-2026" {
		t.Errorf("response = %+v", r)
	}
	want := llm.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120, CachedPromptTokens: 40, ReasoningTokens: 7, CostUSD: 0.0042}
	if r.Usage != want {
		t.Errorf("usage = %+v, want %+v", r.Usage, want)
	}
	g := r.Gateway
	if g.RequestID != "r1" || g.TraceID != "t1" || g.Alias != "smart" || g.Provider != "azure" || g.Model != "dep" || g.Attempts != 2 ||
		!g.FallbackUsed || g.Cached || g.LatencyMS != 1234 || g.Meta.ProviderRequestID != "prov-1" || g.Meta.Region != "East US" {
		t.Errorf("gateway = %+v", g)
	}
}

func TestChatSendsTheExpectedWireRequest(t *testing.T) {
	srv, cap := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) { _, _ = w.Write([]byte(okBody)) })
	zero := 0.0
	c := client.New(srv.URL, client.WithCaller("crawler"))
	_, err := c.Chat(context.Background(), client.Request{
		Model: "extract", Messages: msgs("x"), Temperature: &zero, MaxTokens: 300, Stop: []string{"END"},
		JSONSchema: json.RawMessage(`{"type":"object"}`), Purpose: "extract", NoCache: true,
		RequestID: "req-9", TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	b := cap.body
	if cap.path != "/v1/chat/completions" || b["model"] != "extract" || b["temperature"] != 0.0 || b["max_tokens"] != 300.0 || b["stream"] != nil {
		t.Errorf("body = %v", b)
	}
	md := b["metadata"].(map[string]any)
	if md["caller"] != "crawler" || md["purpose"] != "extract" {
		t.Errorf("metadata = %v", md)
	}
	rf := b["response_format"].(map[string]any)
	js := rf["json_schema"].(map[string]any)
	if rf["type"] != "json_schema" || js["strict"] != true || js["schema"].(map[string]any)["type"] != "object" {
		t.Errorf("response_format = %v", rf)
	}
	if cap.hdr.Get("X-Request-Id") != "req-9" || cap.hdr.Get("Cache-Control") != "no-cache" ||
		cap.hdr.Get("traceparent") == "" || cap.hdr.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", cap.hdr)
	}
}

func TestZeroTemperatureIsSentButUnsetIsOmitted(t *testing.T) {
	srv, cap := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) { _, _ = w.Write([]byte(okBody)) })
	c := client.New(srv.URL)
	_, _ = c.Chat(context.Background(), client.Request{Model: "m", Messages: msgs("x")})
	if _, has := cap.body["temperature"]; has {
		t.Error("unset temperature must be omitted (so the provider default applies)")
	}
	zero := 0.0
	_, _ = c.Chat(context.Background(), client.Request{Model: "m", Messages: msgs("x"), Temperature: &zero})
	if v, has := cap.body["temperature"]; !has || v != 0.0 {
		t.Error("an explicit 0 must be sent: it makes the request cacheable")
	}
}

func TestRequestValidation(t *testing.T) {
	c := client.New("http://unused.invalid")
	if _, err := c.Chat(context.Background(), client.Request{Messages: msgs("x")}); err == nil {
		t.Error("missing model must fail locally")
	}
	if _, err := c.Chat(context.Background(), client.Request{Model: "m"}); err == nil {
		t.Error("missing messages must fail locally")
	}
}

func TestAPIErrors(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		code      string
		retryable bool
	}{
		{"json 503", 503, `{"error":{"code":"provider_unavailable","message":"no provider","retryable":true,"request_id":"r7","trace_id":"t7"}}`, "provider_unavailable", true},
		{"json 400", 400, `{"error":{"code":"invalid_request","message":"model is required","retryable":false}}`, "invalid_request", false},
		{"json 404", 404, `{"error":{"code":"model_not_found","message":"unknown model alias"}}`, "model_not_found", false},
		{"html 502 from a proxy", 502, `<html>Bad Gateway</html>`, "http_error", true},
		{"empty 500", 500, ``, "http_error", false},
	}
	for _, tt := range tests {
		srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
			w.WriteHeader(tt.status)
			_, _ = w.Write([]byte(tt.body))
		})
		_, err := client.New(srv.URL).Chat(context.Background(), client.Request{Model: "m", Messages: msgs("x")})
		var ae *client.APIError
		if !errors.As(err, &ae) || ae.Status != tt.status || ae.Code != tt.code || ae.Retryable != tt.retryable {
			t.Errorf("%s: err = %v (%+v)", tt.name, err, ae)
		}
	}
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"provider_unavailable","message":"x","request_id":"r7","trace_id":"t7"}}`))
	})
	_, err := client.New(srv.URL).Chat(context.Background(), client.Request{Model: "m", Messages: msgs("x")})
	var ae *client.APIError
	if !errors.As(err, &ae) || ae.RequestID != "r7" || ae.TraceID != "t7" || !strings.Contains(err.Error(), "r7") {
		t.Errorf("request/trace ids must survive: %v", err)
	}
}

func TestTransportErrorAndTimeout(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, r *http.Request, _ *captured) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	c := client.New(srv.URL, client.WithTimeout(100*time.Millisecond))
	start := time.Now()
	_, err := c.Chat(context.Background(), client.Request{Model: "m", Messages: msgs("x")})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Errorf("err = %v after %v", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.New(srv.URL).Chat(ctx, client.Request{Model: "m", Messages: msgs("x")}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context: %v", err)
	}
	if _, err := client.New("http://127.0.0.1:1").Chat(context.Background(), client.Request{Model: "m", Messages: msgs("x")}); err == nil {
		t.Error("connection refused must be an error")
	}
}

func TestModels(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"fast"},{"id":"smart"}]}`))
	})
	ids, err := client.New(srv.URL).Models(context.Background())
	if err != nil || strings.Join(ids, ",") != "fast,smart" {
		t.Errorf("ids=%v err=%v", ids, err)
	}
}

// ---- streaming ---------------------------------------------------------------

func sse(w http.ResponseWriter, lines ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, l := range lines {
		_, _ = fmt.Fprint(w, l+"\n\n")
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

const (
	roleChunk   = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`
	finalChunk  = `data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"cost_usd":0.001},"gateway":{"request_id":"s1","provider":"azure","alias":"fast","cached":false,"meta":{"provider_model":"gpt-x","ttft_ms":42}}}`
	finishChunk = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`
)

func content(s string) string {
	return `data: {"choices":[{"index":0,"delta":{"content":"` + s + `"},"finish_reason":null}]}`
}

func TestStreamYieldsTextThenOneDoneChunk(t *testing.T) {
	srv, cap := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		sse(w, roleChunk, content("ci"), content("ao"), finishChunk, finalChunk, "data: [DONE]")
	})
	c := client.New(srv.URL, client.WithCaller("voice"))
	var texts []string
	var done []client.Chunk
	for ch, err := range c.ChatStream(context.Background(), client.Request{Model: "fast", Messages: msgs("hi")}) {
		if err != nil {
			t.Fatal(err)
		}
		if ch.Text != "" {
			texts = append(texts, ch.Text)
		}
		if ch.Done {
			done = append(done, ch)
		}
	}
	if strings.Join(texts, "|") != "ci|ao" || len(done) != 1 {
		t.Fatalf("texts=%v done=%d", texts, len(done))
	}
	d := done[0]
	if d.FinishReason != "length" || d.Usage.CostUSD != 0.001 || d.Usage.TotalTokens != 15 || d.Gateway.Provider != "azure" || d.Gateway.Meta.TTFTMS != 42 {
		t.Errorf("final chunk = %+v usage=%+v gw=%+v", d, d.Usage, d.Gateway)
	}
	if cap.body["stream"] != true || cap.hdr.Get("Accept") != "text/event-stream" {
		t.Errorf("must request streaming: body=%v accept=%q", cap.body, cap.hdr.Get("Accept"))
	}
}

func TestCollect(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		sse(w, roleChunk, content("ci"), content("ao"), finishChunk, finalChunk, "data: [DONE]")
	})
	r, err := client.Collect(client.New(srv.URL).ChatStream(context.Background(), client.Request{Model: "fast", Messages: msgs("hi")}))
	if err != nil || r.Content != "ciao" || r.FinishReason != "length" || r.Usage.PromptTokens != 10 || r.Model != "gpt-x" || r.Gateway.RequestID != "s1" {
		t.Errorf("r=%+v err=%v", r, err)
	}
}

func TestStreamErrorBeforeFirstByteIsAnAPIError(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"provider_unavailable","message":"x","retryable":true}}`))
	})
	_, err := client.Collect(client.New(srv.URL).ChatStream(context.Background(), client.Request{Model: "m", Messages: msgs("x")}))
	var ae *client.APIError
	if !errors.As(err, &ae) || ae.Status != 503 || !ae.Retryable {
		t.Errorf("err = %v", err)
	}
}

func TestStreamErrorEventMidway(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		sse(w, roleChunk, content("par"), "event: error\ndata: "+`{"error":{"code":"provider_unavailable","message":"reset","retryable":true,"request_id":"s2"}}`)
	})
	var got string
	var gotErr error
	for ch, err := range client.New(srv.URL).ChatStream(context.Background(), client.Request{Model: "m", Messages: msgs("x")}) {
		if err != nil {
			gotErr = err
			break
		}
		got += ch.Text
	}
	var ae *client.APIError
	if got != "par" || !errors.As(gotErr, &ae) || ae.Code != "provider_unavailable" || !ae.Retryable || ae.RequestID != "s2" {
		t.Errorf("got=%q err=%v", got, gotErr)
	}
}

func TestStreamDroppedConnectionIsUnexpectedEOF(t *testing.T) {
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		sse(w, roleChunk, content("par")) // no [DONE]
	})
	_, err := client.Collect(client.New(srv.URL).ChatStream(context.Background(), client.Request{Model: "m", Messages: msgs("x")}))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("err = %v", err)
	}
}

func TestStreamEarlyBreakClosesTheConnection(t *testing.T) {
	closed := make(chan struct{})
	srv, _ := server(t, func(w http.ResponseWriter, r *http.Request, _ *captured) {
		sse(w, roleChunk, content("a"))
		select {
		case <-r.Context().Done():
			close(closed)
		case <-time.After(5 * time.Second):
		}
	})
	for ch, err := range client.New(srv.URL).ChatStream(context.Background(), client.Request{Model: "m", Messages: msgs("x")}) {
		if err != nil {
			t.Fatal(err)
		}
		if ch.Text == "a" {
			break
		}
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("breaking out of the stream must close the connection (server saw no disconnect)")
	}
}
