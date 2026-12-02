package client_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"net/http/httptest"
	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/cache"
	"unipd-voice-assistant/internal/llm/client"
	"unipd-voice-assistant/internal/llm/gateway"
	"unipd-voice-assistant/internal/llm/router"
)

func b64(v []float32) string {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func TestEmbedWireFormatAndDecoding(t *testing.T) {
	srv, cap := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		// Return the vectors out of order to prove the client honours "index".
		_, _ = fmt.Fprintf(w, `{"object":"list","model":"bge-m3:latest","data":[
			{"object":"embedding","index":1,"embedding":%q},{"object":"embedding","index":0,"embedding":%q}],
			"usage":{"prompt_tokens":12,"total_tokens":12,"cost_usd":0.5},
			"gateway":{"request_id":"e1","alias":"embed","provider":"ollama","attempts":1}}`, b64([]float32{0, 1}), b64([]float32{1, 0}))
	})
	c := client.New(srv.URL, client.WithCaller("indexer"))
	r, err := c.Embed(context.Background(), client.EmbedRequest{Model: "embed", Input: []string{"a", "b"}, InputType: "document", Purpose: "embed", RequestID: "e1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Vectors) != 2 || r.Vectors[0][0] != 1 || r.Vectors[1][1] != 1 || r.Model != "bge-m3:latest" || r.Usage.PromptTokens != 12 || r.Usage.CostUSD != 0.5 || r.Gateway.Provider != "ollama" {
		t.Errorf("r = %+v", r)
	}
	if cap.path != "/v1/embeddings" || cap.body["encoding_format"] != "base64" || cap.body["input_type"] != "document" || cap.hdr.Get("X-Request-Id") != "e1" {
		t.Errorf("request: path=%s body=%v", cap.path, cap.body)
	}
	if md := cap.body["metadata"].(map[string]any); md["caller"] != "indexer" || md["purpose"] != "embed" {
		t.Errorf("metadata = %v", md)
	}
}

func TestEmbedErrors(t *testing.T) {
	c := client.New("http://unused.invalid")
	if _, err := c.Embed(context.Background(), client.EmbedRequest{Input: []string{"x"}}); err == nil {
		t.Error("missing alias must fail locally")
	}
	if _, err := c.Embed(context.Background(), client.EmbedRequest{Model: "embed"}); err == nil {
		t.Error("empty input must fail locally")
	}
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"provider_unavailable","message":"x","retryable":true}}`))
	})
	_, err := client.New(srv.URL).Embed(context.Background(), client.EmbedRequest{Model: "embed", Input: []string{"x"}})
	var ae *client.APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusServiceUnavailable || !ae.Retryable {
		t.Errorf("err = %v", err)
	}
	// A gateway answer with the wrong number of vectors must not be trusted.
	srv2, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		_, _ = fmt.Fprintf(w, `{"data":[{"index":0,"embedding":%q}],"usage":{}}`, b64([]float32{1}))
	})
	if _, err := client.New(srv2.URL).Embed(context.Background(), client.EmbedRequest{Model: "embed", Input: []string{"a", "b"}}); err == nil {
		t.Error("vector count mismatch must be an error")
	}
	srv3, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":"!!notbase64"}],"usage":{}}`))
	})
	if _, err := client.New(srv3.URL).Embed(context.Background(), client.EmbedRequest{Model: "embed", Input: []string{"a"}}); err == nil {
		t.Error("undecodable vector must be an error")
	}
}

func TestEmbedAllSplitsInOrderAndSumsUsage(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	srv, _ := server(t, func(w http.ResponseWriter, r *http.Request, c *captured) {
		in := c.body["input"].([]any)
		mu.Lock()
		sizes = append(sizes, len(in))
		mu.Unlock()
		var data []string
		for i, x := range in {
			// Encode the input's own number in the vector so order can be checked.
			var n float32
			_, _ = fmt.Sscanf(x.(string), "t%f", &n)
			data = append(data, fmt.Sprintf(`{"index":%d,"embedding":%q}`, i, b64([]float32{n})))
		}
		_, _ = fmt.Fprintf(w, `{"data":[%s],"model":"m","usage":{"prompt_tokens":%d,"total_tokens":%d,"cost_usd":1}}`, strings.Join(data, ","), len(in), len(in))
	})
	var inputs []string
	for i := range 130 {
		inputs = append(inputs, fmt.Sprintf("t%d", i))
	}
	r, err := client.New(srv.URL).EmbedAll(context.Background(), client.EmbedRequest{Model: "embed", Input: inputs}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(sizes) != "[64 64 2]" {
		t.Errorf("batch sizes = %v, want [64 64 2]", sizes)
	}
	if len(r.Vectors) != 130 || r.Vectors[0][0] != 0 || r.Vectors[64][0] != 64 || r.Vectors[129][0] != 129 {
		t.Errorf("order lost: n=%d", len(r.Vectors))
	}
	if r.Usage.PromptTokens != 130 || r.Usage.CostUSD != 3 {
		t.Errorf("usage = %+v", r.Usage)
	}
}

func TestEmbedAllStopsAtTheFirstFailingBatch(t *testing.T) {
	calls := 0
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, _ *captured) {
		calls++
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"provider_unavailable","message":"x","retryable":true}}`))
	})
	inputs := make([]string, 200)
	for i := range inputs {
		inputs[i] = "x"
	}
	_, err := client.New(srv.URL).EmbedAll(context.Background(), client.EmbedRequest{Model: "embed", Input: inputs}, 50)
	var ae *client.APIError
	if !errors.As(err, &ae) || calls != 1 || !strings.Contains(err.Error(), "inputs 0-49") {
		t.Errorf("calls=%d err=%v", calls, err)
	}
}

// ---- against the real gateway handler ----------------------------------------

type fakeEmbedder struct{}

func (fakeEmbedder) Name() string { return "ollama" }
func (fakeEmbedder) Embed(_ context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	out := make([][]float32, len(req.Input))
	for i := range out {
		out[i] = make([]float32, 1024)
		out[i][i%1024] = 1
	}
	return &llm.EmbedResponse{Embeddings: out, Model: "bge-m3:latest", Usage: llm.Usage{PromptTokens: 10 * len(req.Input), TotalTokens: 10 * len(req.Input)}}, nil
}

func TestEmbedAgainstRealGateway(t *testing.T) {
	rec := &recorder{}
	r := router.New(router.Config{
		Embeddings: map[string]router.EmbedChain{"embed": {Targets: []router.EmbedTarget{{Embedder: fakeEmbedder{}, Model: "bge-m3", Price: llm.Price{In: 100}}}, Dimensions: 1024}},
		Ledger:     rec,
		Cache:      cache.New(1, time.Hour, nil),
	})
	mux := http.NewServeMux()
	gateway.New(r, []string{"embed"}, nil, nil).Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, client.WithCaller("indexer"))

	inputs := make([]string, 150)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("chunk %d", i)
	}
	resp, err := c.EmbedAll(context.Background(), client.EmbedRequest{Model: "embed", Input: inputs, InputType: "document"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Vectors) != 150 || len(resp.Vectors[0]) != 1024 || resp.Vectors[7][7] != 1 || resp.Vectors[7][8] != 0 {
		t.Fatalf("vectors wrong: n=%d", len(resp.Vectors))
	}
	// 1500 tokens * $100 per 1M = 0.15
	if resp.Usage.PromptTokens != 1500 || math.Abs(resp.Usage.CostUSD-0.15) > 1e-9 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	if len(rec.recs) != 3 || rec.recs[0].Caller != "indexer" || rec.recs[0].Purpose != "embed" || rec.recs[0].ModelAlias != "embed" {
		t.Errorf("3 batches must give 3 ledger rows with caller/purpose: %+v", rec.recs)
	}
}

func TestEmbedAllRefusesToMixModels(t *testing.T) {
	call := 0
	srv, _ := server(t, func(w http.ResponseWriter, _ *http.Request, c *captured) {
		call++
		model := "bge-m3"
		if call == 2 {
			model = "some-other-model" // e.g. a fallback provider answered the second batch
		}
		in := c.body["input"].([]any)
		var data []string
		for i := range in {
			data = append(data, fmt.Sprintf(`{"index":%d,"embedding":%q}`, i, b64([]float32{1})))
		}
		_, _ = fmt.Fprintf(w, `{"data":[%s],"model":%q,"usage":{}}`, strings.Join(data, ","), model)
	})
	inputs := make([]string, 6)
	for i := range inputs {
		inputs[i] = "x"
	}
	_, err := client.New(srv.URL).EmbedAll(context.Background(), client.EmbedRequest{Model: "embed", Input: inputs}, 2)
	if err == nil || !strings.Contains(err.Error(), "refusing to mix") || !strings.Contains(err.Error(), "bge-m3") {
		t.Errorf("err = %v", err)
	}
	if call != 2 {
		t.Errorf("must stop at the first mismatching batch, made %d calls", call)
	}
}
