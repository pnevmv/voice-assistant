package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"

	"unipd-voice-assistant/internal/llm"
)

// DefaultEmbedBatch is the batch size EmbedAll uses; the gateway accepts up to 128.
const DefaultEmbedBatch = 64

// EmbedRequest asks for one vector per input. Model is an embedding alias ("embed").
type EmbedRequest struct {
	Model string
	Input []string
	// InputType is "query" or "document"; empty means unspecified.
	InputType   string
	Purpose     string // recorded in the usage ledger (default "embed")
	RequestID   string
	TraceParent string
}

// EmbedResponse holds the vectors in input order. Vectors are L2-normalised and
// have the size configured for the alias (1024 for bge-m3).
type EmbedResponse struct {
	Vectors [][]float32
	Model   string
	Usage   llm.Usage // PromptTokens = input tokens; CostUSD is the gateway's computed cost
	Gateway Gateway
}

type wireEmbedReq struct {
	Model          string            `json:"model"`
	Input          []string          `json:"input"`
	EncodingFormat string            `json:"encoding_format"`
	InputType      string            `json:"input_type,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

type wireEmbedResp struct {
	Data []struct {
		Index     int    `json:"index"`
		Embedding string `json:"embedding"` // base64 little-endian float32
	} `json:"data"`
	Model string `json:"model"`
	Usage struct {
		PromptTokens int     `json:"prompt_tokens"`
		TotalTokens  int     `json:"total_tokens"`
		CostUSD      float64 `json:"cost_usd"`
	} `json:"usage"`
	Gateway Gateway `json:"gateway"`
}

// Embed embeds up to 128 inputs in one call. Use EmbedAll for more.
func (c *Client) Embed(ctx context.Context, req EmbedRequest) (*EmbedResponse, error) {
	if req.Model == "" {
		return nil, errors.New("client: embedding alias is required")
	}
	if len(req.Input) == 0 {
		return nil, errors.New("client: input must not be empty")
	}
	w := wireEmbedReq{Model: req.Model, Input: req.Input, EncodingFormat: "base64", InputType: req.InputType, Metadata: map[string]string{}}
	if c.caller != "" {
		w.Metadata["caller"] = c.caller
	}
	if req.Purpose != "" {
		w.Metadata["purpose"] = req.Purpose
	}
	body, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("client: encode request: %w", err)
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if req.RequestID != "" {
		hr.Header.Set("X-Request-Id", req.RequestID)
	}
	if req.TraceParent != "" {
		hr.Header.Set("traceparent", req.TraceParent)
	}
	resp, err := c.http.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp)
	}
	var wr wireEmbedResp
	if err := json.NewDecoder(resp.Body).Decode(&wr); err != nil {
		return nil, fmt.Errorf("client: decode embeddings: %w", err)
	}
	if len(wr.Data) != len(req.Input) {
		return nil, fmt.Errorf("client: gateway returned %d vectors for %d inputs", len(wr.Data), len(req.Input))
	}
	out := &EmbedResponse{Model: wr.Model, Gateway: wr.Gateway, Vectors: make([][]float32, len(wr.Data)),
		Usage: llm.Usage{PromptTokens: wr.Usage.PromptTokens, TotalTokens: wr.Usage.TotalTokens, CostUSD: wr.Usage.CostUSD}}
	for _, d := range wr.Data {
		if d.Index < 0 || d.Index >= len(out.Vectors) || out.Vectors[d.Index] != nil {
			return nil, fmt.Errorf("client: bad vector index %d", d.Index)
		}
		v, err := decodeVector(d.Embedding)
		if err != nil {
			return nil, fmt.Errorf("client: vector %d: %w", d.Index, err)
		}
		out.Vectors[d.Index] = v
	}
	return out, nil
}

func decodeVector(s string) ([]float32, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw)%4 != 0 {
		return nil, fmt.Errorf("%d bytes is not a float32 vector", len(raw))
	}
	v := make([]float32, len(raw)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
	}
	return v, nil
}

// EmbedAll embeds any number of inputs by splitting them into batches (64 by
// default) and concatenating the results in order. Usage and cost are summed;
// Gateway is the last batch's block. It stops at the first failing batch.
func (c *Client) EmbedAll(ctx context.Context, req EmbedRequest, batchSize int) (*EmbedResponse, error) {
	if batchSize <= 0 {
		batchSize = DefaultEmbedBatch
	}
	if batchSize > 128 {
		batchSize = 128
	}
	var out EmbedResponse
	for start := 0; start < len(req.Input); start += batchSize {
		end := min(start+batchSize, len(req.Input))
		r := req
		r.Input = req.Input[start:end]
		got, err := c.Embed(ctx, r)
		if err != nil {
			return nil, fmt.Errorf("embedding inputs %d-%d: %w", start, end-1, err)
		}
		if out.Model != "" && got.Model != out.Model {
			// A fallback to another model mid-run would mix incomparable vectors.
			return nil, fmt.Errorf("embedding model changed between batches (%q, then %q): refusing to mix vectors from different models", out.Model, got.Model)
		}
		out.Vectors = append(out.Vectors, got.Vectors...)
		out.Model, out.Gateway = got.Model, got.Gateway
		out.Usage.PromptTokens += got.Usage.PromptTokens
		out.Usage.TotalTokens += got.Usage.TotalTokens
		out.Usage.CostUSD += got.Usage.CostUSD
	}
	if len(req.Input) == 0 {
		return nil, errors.New("client: input must not be empty")
	}
	return &out, nil
}
