package ollama_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/ollama"
)

func serve(t *testing.T, h http.HandlerFunc) *ollama.Provider {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return ollama.New(ollama.Config{Name: "ollama", BaseURL: srv.URL + "/", KeepAlive: "10m"})
}

func norm(v []float32) float64 {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	return math.Sqrt(s)
}

func TestEmbedSuccess(t *testing.T) {
	var body map[string]any
	var path string
	p := serve(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_, _ = w.Write([]byte(`{"model":"bge-m3","embeddings":[[3,4,0],[0,0,2]],"total_duration":123456,"load_duration":1000,"prompt_eval_count":17}`))
	})
	resp, err := p.Embed(context.Background(), llm.EmbedRequest{Model: "bge-m3", Input: []string{"uno", "due"}})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/api/embed" || body["model"] != "bge-m3" || body["keep_alive"] != "10m" || len(body["input"].([]any)) != 2 {
		t.Errorf("request: path=%q body=%v", path, body)
	}
	if len(resp.Embeddings) != 2 || resp.Provider != "ollama" || resp.Model != "bge-m3" {
		t.Fatalf("resp = %+v", resp)
	}
	for i, v := range resp.Embeddings {
		if math.Abs(norm(v)-1) > 1e-6 {
			t.Errorf("vector %d not unit length: %v", i, norm(v))
		}
	}
	if resp.Embeddings[0][0] < 0.59 || resp.Embeddings[0][0] > 0.61 { // 3/5
		t.Errorf("normalisation changed the direction: %v", resp.Embeddings[0])
	}
	if resp.Usage.PromptTokens != 17 || resp.Usage.TotalTokens != 17 || resp.Usage.CompletionTokens != 0 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	if resp.Meta.ProviderModel != "bge-m3" || !strings.Contains(string(resp.Meta.RawUsage), `"prompt_eval_count":17`) || resp.Meta.HTTPStatus != 200 {
		t.Errorf("meta = %+v raw=%s", resp.Meta, resp.Meta.RawUsage)
	}
}

func TestAlreadyNormalisedVectorIsUntouched(t *testing.T) {
	v := []float32{0.6, 0.8}
	if !ollama.Normalize(v) || v[0] != 0.6 || v[1] != 0.8 {
		t.Errorf("v = %v", v)
	}
}

func TestBadVectorsAreRejected(t *testing.T) {
	for name, body := range map[string]string{
		"zero vector":    `{"model":"m","embeddings":[[0,0,0]]}`,
		"empty vector":   `{"model":"m","embeddings":[[]]}`,
		"count mismatch": `{"model":"m","embeddings":[[1,0],[0,1]]}`,
	} {
		p := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
		_, err := p.Embed(context.Background(), llm.EmbedRequest{Model: "m", Input: []string{"x"}})
		var le *llm.Error
		if !errors.As(err, &le) || le.Retryable {
			t.Errorf("%s: want a non-retryable *llm.Error, got %v", name, err)
		}
	}
	if _, err := serve(t, func(http.ResponseWriter, *http.Request) {}).Embed(context.Background(), llm.EmbedRequest{Model: "m"}); err == nil {
		t.Error("empty input must be an error")
	}
}

func TestErrorClassification(t *testing.T) {
	for _, tt := range []struct {
		status    int
		retryable bool
	}{{404, false}, {400, false}, {429, true}, {500, true}, {503, true}} {
		p := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tt.status)
			_, _ = w.Write([]byte(`{"error":"model \"bge-m3\" not found, try pulling it first"}`))
		})
		_, err := p.Embed(context.Background(), llm.EmbedRequest{Model: "bge-m3", Input: []string{"x"}})
		var le *llm.Error
		if !errors.As(err, &le) || le.Status != tt.status || le.Retryable != tt.retryable || !strings.Contains(le.Error(), "pulling") {
			t.Errorf("status %d: %v (%+v)", tt.status, err, le)
		}
	}
}

func TestConnectionRefusedIsRetryableAndCancelIsNot(t *testing.T) {
	p := ollama.New(ollama.Config{Name: "ollama", BaseURL: "http://127.0.0.1:1"})
	_, err := p.Embed(context.Background(), llm.EmbedRequest{Model: "m", Input: []string{"x"}})
	var le *llm.Error
	if !errors.As(err, &le) || !le.Retryable || le.Status != 0 {
		t.Errorf("connection refused: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = p.Embed(ctx, llm.EmbedRequest{Model: "m", Input: []string{"x"}})
	if !errors.As(err, &le) || le.Retryable {
		t.Errorf("cancelled: %v", err)
	}
}
