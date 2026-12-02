// Package ollama implements llm.Embedder for a local Ollama server
// (POST /api/embed), used for bge-m3 embeddings. Chat is not implemented yet.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"unipd-voice-assistant/internal/llm"
)

type Config struct {
	Name    string
	BaseURL string // e.g. http://localhost:11434
	// KeepAlive keeps the model loaded between calls ("5m" is Ollama's default).
	// A cold load of a model takes seconds and would hit the first request.
	KeepAlive  string
	HTTPClient *http.Client
}

type Provider struct {
	cfg    Config
	client *http.Client
}

func New(cfg Config) *Provider {
	c := cfg.HTTPClient
	if c == nil {
		c = &http.Client{Timeout: 120 * time.Second}
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	return &Provider{cfg: cfg, client: c}
}

func (p *Provider) Name() string { return p.cfg.Name }

type embedBody struct {
	Model     string   `json:"model"`
	Input     []string `json:"input"`
	KeepAlive string   `json:"keep_alive,omitempty"`
}

type embedResp struct {
	Model           string      `json:"model"`
	Embeddings      [][]float32 `json:"embeddings"`
	TotalDuration   int64       `json:"total_duration"`
	LoadDuration    int64       `json:"load_duration"`
	PromptEvalCount int         `json:"prompt_eval_count"`
}

func (p *Provider) Embed(ctx context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	if len(req.Input) == 0 {
		return nil, errors.New("ollama: no input")
	}
	body, err := json.Marshal(embedBody{Model: req.Model, Input: req.Input, KeepAlive: p.cfg.KeepAlive})
	if err != nil {
		return nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.BaseURL+"/api/embed", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := p.client.Do(hr)
	if err != nil {
		return nil, &llm.Error{Provider: p.cfg.Name, Retryable: !errors.Is(err, context.Canceled), Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	meta := llm.CallMeta{HTTPStatus: resp.StatusCode, LatencyMS: time.Since(start).Milliseconds()}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &llm.Error{Provider: p.cfg.Name, Status: resp.StatusCode, Meta: meta,
			Retryable: resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
			Err:       fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))}
	}
	var r embedResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, &llm.Error{Provider: p.cfg.Name, Status: resp.StatusCode, Meta: meta, Err: fmt.Errorf("decode response: %w", err)}
	}
	meta.LatencyMS = time.Since(start).Milliseconds()
	meta.ProviderModel = r.Model
	meta.RawUsage, _ = json.Marshal(map[string]int64{ // keep Ollama's own timing figures
		"total_duration_ns": r.TotalDuration, "load_duration_ns": r.LoadDuration, "prompt_eval_count": int64(r.PromptEvalCount)})
	if len(r.Embeddings) != len(req.Input) {
		return nil, &llm.Error{Provider: p.cfg.Name, Status: resp.StatusCode, Meta: meta,
			Err: fmt.Errorf("got %d embeddings for %d inputs", len(r.Embeddings), len(req.Input))}
	}
	for i, v := range r.Embeddings {
		if len(v) == 0 {
			return nil, &llm.Error{Provider: p.cfg.Name, Status: resp.StatusCode, Meta: meta, Err: fmt.Errorf("empty embedding for input %d", i)}
		}
		if !Normalize(v) {
			return nil, &llm.Error{Provider: p.cfg.Name, Status: resp.StatusCode, Meta: meta, Err: fmt.Errorf("embedding %d is not a finite non-zero vector", i)}
		}
	}
	return &llm.EmbedResponse{Embeddings: r.Embeddings, Provider: p.cfg.Name, Model: r.Model, Meta: meta,
		Usage: llm.Usage{PromptTokens: r.PromptEvalCount, TotalTokens: r.PromptEvalCount}}, nil
}

// Normalize scales v to unit L2 length in place (the schema and the cosine
// search assume it) and reports false if v is zero or contains NaN/Inf. A
// vector that is already unit length is left untouched.
func Normalize(v []float32) bool {
	var sum float64
	for _, x := range v {
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
		sum += f * f
	}
	if sum == 0 {
		return false
	}
	norm := math.Sqrt(sum)
	if math.Abs(norm-1) < 1e-4 {
		return true
	}
	for i := range v {
		v[i] = float32(float64(v[i]) / norm)
	}
	return true
}
