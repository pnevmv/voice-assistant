package openai_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/openai"
)

const chatJSON = `{"id":"chatcmpl-1","model":"gpt-5.4-nano-2026-03-01","system_fingerprint":"fp_x",
"choices":[{"message":{"role":"assistant","content":"ciao"},"finish_reason":"stop"}],
"usage":{"prompt_tokens":1000,"completion_tokens":300,"total_tokens":1300,
"prompt_tokens_details":{"cached_tokens":400},"completion_tokens_details":{"reasoning_tokens":250}}}`

func newServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *openai.Provider, openai.Config) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg := openai.Config{Name: "azure", BaseURL: srv.URL + "/openai/v1/", APIKey: "secret-key",
		AzureKeyHeader: true, OmitTemperature: true}
	return srv, openai.New(cfg), cfg
}

func TestChatUsageAndMeta(t *testing.T) {
	var gotBody map[string]any
	var gotKey, gotAuth, gotPath string
	_, p, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotAuth, gotPath = r.Header.Get("api-key"), r.Header.Get("Authorization"), r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("x-request-id", "req-123")
		w.Header().Set("x-ms-region", "Sweden Central")
		w.Header().Set("x-ratelimit-remaining-tokens", "99000")
		_, _ = w.Write([]byte(chatJSON))
	})
	temp := 0.2
	resp, err := p.Chat(context.Background(), llm.ChatRequest{
		Model: "my-deployment", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		Temperature: &temp, MaxTokens: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != "secret-key" || gotAuth != "" || gotPath != "/openai/v1/chat/completions" {
		t.Errorf("auth/path wrong: key=%q auth=%q path=%q", gotKey, gotAuth, gotPath)
	}
	if _, ok := gotBody["temperature"]; ok {
		t.Error("temperature must be omitted when OmitTemperature is set")
	}
	if gotBody["max_completion_tokens"] != float64(500) || gotBody["max_tokens"] != nil {
		t.Errorf("token limit param wrong: %v", gotBody)
	}
	want := llm.Usage{PromptTokens: 1000, CompletionTokens: 300, TotalTokens: 1300, CachedPromptTokens: 400, ReasoningTokens: 250}
	if resp.Usage != want {
		t.Errorf("usage = %+v, want %+v", resp.Usage, want)
	}
	m := resp.Meta
	if m.ProviderRequestID != "req-123" || m.Region != "Sweden Central" || m.ProviderResponseID != "chatcmpl-1" ||
		m.ProviderModel != "gpt-5.4-nano-2026-03-01" || m.SystemFingerprint != "fp_x" ||
		m.RateLimit["x-ratelimit-remaining-tokens"] != "99000" || m.HTTPStatus != 200 {
		t.Errorf("meta wrong: %+v", m)
	}
	if !strings.Contains(string(m.RawUsage), `"reasoning_tokens":250`) {
		t.Errorf("raw usage not kept verbatim: %s", m.RawUsage)
	}
	if resp.Content != "ciao" || resp.FinishReason != "stop" {
		t.Errorf("content/finish wrong: %+v", resp)
	}
}

func TestBearerAuthAndTemperature(t *testing.T) {
	var gotAuth string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_, _ = w.Write([]byte(chatJSON))
	}))
	defer srv.Close()
	p := openai.New(openai.Config{Name: "oai", BaseURL: srv.URL, APIKey: "k", LegacyMaxTokens: true})
	temp := 0.0
	if _, err := p.Chat(context.Background(), llm.ChatRequest{Model: "m", Temperature: &temp, MaxTokens: 7}); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer k" || body["temperature"] != float64(0) || body["max_tokens"] != float64(7) {
		t.Errorf("auth=%q body=%v", gotAuth, body)
	}
}

func TestRateLimitError(t *testing.T) {
	_, p, _ := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.Header().Set("x-request-id", "req-429")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	})
	_, err := p.Chat(context.Background(), llm.ChatRequest{Model: "m"})
	var le *llm.Error
	if !errors.As(err, &le) {
		t.Fatalf("want *llm.Error, got %v", err)
	}
	if !le.Retryable || le.Status != 429 || le.RetryAfter != 7*time.Second || le.Meta.ProviderRequestID != "req-429" {
		t.Errorf("error wrong: %+v", le)
	}
	if strings.Contains(err.Error(), "secret-key") {
		t.Error("API key leaked into error")
	}
}

func TestClientErrorNotRetryable(t *testing.T) {
	_, p, _ := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	_, err := p.Chat(context.Background(), llm.ChatRequest{Model: "m"})
	var le *llm.Error
	if !errors.As(err, &le) || le.Retryable {
		t.Fatalf("400 must be a non-retryable llm.Error, got %v", err)
	}
}

func TestStreamUsageInFinalChunk(t *testing.T) {
	var body map[string]any
	_, p, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("x-request-id", "req-s")
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range []string{
			`{"id":"","choices":[]}`, // Azure prompt-filter chunk
			`{"id":"c1","model":"gpt-5.4-nano-x","choices":[{"delta":{"content":"ci"}}]}`,
			`{"id":"c1","choices":[{"delta":{"content":"ao"},"finish_reason":"stop"}]}`,
			`{"id":"c1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"completion_tokens_details":{"reasoning_tokens":3}}}`,
		} {
			_, _ = w.Write([]byte("data: " + c + "\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})
	var text strings.Builder
	var last llm.Delta
	for d, err := range p.ChatStream(context.Background(), llm.ChatRequest{Model: "m"}) {
		if err != nil {
			t.Fatal(err)
		}
		text.WriteString(d.Text)
		last = d
	}
	so, _ := body["stream_options"].(map[string]any)
	if body["stream"] != true || so["include_usage"] != true {
		t.Errorf("stream must request usage: %v", body)
	}
	if text.String() != "ciao" || last.FinishReason != "stop" {
		t.Errorf("text=%q finish=%q", text.String(), last.FinishReason)
	}
	if last.Usage == nil || last.Usage.PromptTokens != 10 || last.Usage.ReasoningTokens != 3 || last.Usage.TotalTokens != 15 {
		t.Errorf("usage = %+v", last.Usage)
	}
	if last.Meta == nil || last.Meta.ProviderRequestID != "req-s" || last.Meta.ProviderModel != "gpt-5.4-nano-x" || last.Meta.TTFTMS < 0 {
		t.Errorf("meta = %+v", last.Meta)
	}
}

func TestStreamCancelReleasesConnection(t *testing.T) {
	_, p, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"c","choices":[{"delta":{"content":"a"}}]}` + "\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	for d, err := range p.ChatStream(context.Background(), llm.ChatRequest{Model: "m"}) {
		if err != nil || d.Text != "a" {
			t.Fatalf("d=%+v err=%v", d, err)
		}
		break // returning early must not hang or leak
	}
}

func TestBaseURLWithEndpointSuffixIsNormalised(t *testing.T) {
	for _, suffix := range []string{"", "/", "/responses", "/chat/completions"} {
		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_, _ = w.Write([]byte(chatJSON))
		}))
		p := openai.New(openai.Config{Name: "a", BaseURL: srv.URL + "/openai/v1" + suffix, APIKey: "k"})
		if _, err := p.Chat(context.Background(), llm.ChatRequest{Model: "m"}); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		if gotPath != "/openai/v1/chat/completions" {
			t.Errorf("suffix %q: path = %q", suffix, gotPath)
		}
	}
}
