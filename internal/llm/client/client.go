// Package client is the typed Go client for the LLM gateway. Every service
// other than the gateway (rag, crawler, voice) uses it instead of importing a
// provider: it speaks the gateway's OpenAI-compatible HTTP surface and exposes
// the extensions (cost, request ids, provider metadata) as typed fields.
//
// The client does not retry: the gateway already retries and falls back across
// providers. A returned *APIError carries Retryable for callers with their own
// backoff (for example the indexer worker).
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"os"
	"strings"
	"time"

	"unipd-voice-assistant/internal/llm"
)

// Request is a chat request. Model is a gateway alias ("smart", "fast", ...).
type Request struct {
	Model       string
	Messages    []llm.Message
	Temperature *float64 // 0 makes the request cacheable
	MaxTokens   int
	Stop        []string
	// JSONSchema asks for structured output (deadline extraction).
	JSONSchema json.RawMessage
	// Purpose is recorded in the usage ledger (answer | rewrite | extract | judge ...).
	Purpose string
	// NoCache bypasses the gateway's response cache for this request.
	NoCache bool
	// RequestID is sent as X-Request-Id; empty lets the gateway generate one.
	RequestID string
	// TraceParent is a W3C traceparent to propagate (voice → rag → gateway).
	TraceParent string
}

// Gateway describes how the request was served.
type Gateway struct {
	RequestID    string       `json:"request_id"`
	TraceID      string       `json:"trace_id"`
	Alias        string       `json:"alias"`
	Provider     string       `json:"provider"`
	Model        string       `json:"model"`
	Attempts     int          `json:"attempts"`
	FallbackUsed bool         `json:"fallback_used"`
	Cached       bool         `json:"cached"`
	LatencyMS    int64        `json:"latency_ms"`
	Meta         llm.CallMeta `json:"meta"`
}

// Response is a completed chat call. Usage.CostUSD is the gateway's computed
// cost (0 for a cache hit).
type Response struct {
	Content      string
	FinishReason string
	Model        string // concrete model reported by the provider
	Usage        llm.Usage
	Gateway      Gateway
}

// Chunk is one streamed piece. Text is set on content chunks; the last chunk
// has Done = true and carries FinishReason, Usage and Gateway.
type Chunk struct {
	Text         string
	Done         bool
	FinishReason string
	Usage        *llm.Usage
	Gateway      *Gateway
}

// APIError is an error response from the gateway.
type APIError struct {
	Status    int
	Code      string // invalid_request, model_not_found, provider_unavailable, ...
	Message   string
	Retryable bool
	RequestID string
	TraceID   string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("gateway %d %s: %s", e.Status, e.Code, e.Message)
	if e.RequestID != "" {
		s += " (request " + e.RequestID + ")"
	}
	return s
}

// Client talks to one gateway. It is safe for concurrent use.
type Client struct {
	base    string
	http    *http.Client
	caller  string
	timeout time.Duration
}

type Option func(*Client)

// WithCaller sets metadata.caller (rag | crawler | voice | eval) for accounting.
func WithCaller(name string) Option { return func(c *Client) { c.caller = name } }

// WithHTTPClient replaces the HTTP client (tests, custom transports).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithTimeout bounds each non-streaming call (default 120s). Streaming calls
// are bounded only by their context.
func WithTimeout(d time.Duration) Option { return func(c *Client) { c.timeout = d } }

func New(baseURL string, opts ...Option) *Client {
	c := &Client{base: strings.TrimRight(baseURL, "/"), http: &http.Client{}, timeout: 120 * time.Second}
	for _, o := range opts {
		o(c)
	}
	return c
}

// NewFromEnv builds a client for GATEWAY_URL (default http://localhost:8081).
func NewFromEnv(caller string, opts ...Option) *Client {
	url := os.Getenv("GATEWAY_URL")
	if url == "" {
		url = "http://localhost:8081"
	}
	return New(url, append([]Option{WithCaller(caller)}, opts...)...)
}

// ---- wire ------------------------------------------------------------------

type wireReq struct {
	Model          string            `json:"model"`
	Messages       []llm.Message     `json:"messages"`
	Temperature    *float64          `json:"temperature,omitempty"`
	MaxTokens      int               `json:"max_tokens,omitempty"`
	Stop           []string          `json:"stop,omitempty"`
	Stream         bool              `json:"stream,omitempty"`
	ResponseFormat *wireFormat       `json:"response_format,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

type wireFormat struct {
	Type       string `json:"type"`
	JSONSchema struct {
		Name   string          `json:"name"`
		Strict bool            `json:"strict"`
		Schema json.RawMessage `json:"schema"`
	} `json:"json_schema"`
}

type wireUsage struct {
	PromptTokens        int     `json:"prompt_tokens"`
	CompletionTokens    int     `json:"completion_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	CostUSD             float64 `json:"cost_usd"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (w wireUsage) usage() llm.Usage {
	return llm.Usage{PromptTokens: w.PromptTokens, CompletionTokens: w.CompletionTokens, TotalTokens: w.TotalTokens,
		CachedPromptTokens: w.PromptTokensDetails.CachedTokens, ReasoningTokens: w.CompletionTokensDetails.ReasoningTokens, CostUSD: w.CostUSD}
}

type wireResp struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage   *wireUsage `json:"usage"`
	Gateway *Gateway   `json:"gateway"`
}

type wireError struct {
	Error struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
		TraceID   string `json:"trace_id"`
		RequestID string `json:"request_id"`
	} `json:"error"`
}

func (c *Client) build(ctx context.Context, req Request, stream bool) (*http.Request, error) {
	if req.Model == "" {
		return nil, errors.New("client: model alias is required")
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("client: messages must not be empty")
	}
	w := wireReq{Model: req.Model, Messages: req.Messages, Temperature: req.Temperature, MaxTokens: req.MaxTokens,
		Stop: req.Stop, Stream: stream}
	if len(req.JSONSchema) > 0 {
		f := &wireFormat{Type: "json_schema"}
		f.JSONSchema.Name, f.JSONSchema.Strict, f.JSONSchema.Schema = "result", true, req.JSONSchema
		w.ResponseFormat = f
	}
	if c.caller != "" || req.Purpose != "" {
		w.Metadata = map[string]string{}
		if c.caller != "" {
			w.Metadata["caller"] = c.caller
		}
		if req.Purpose != "" {
			w.Metadata["purpose"] = req.Purpose
		}
	}
	body, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("client: encode request: %w", err)
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if stream {
		hr.Header.Set("Accept", "text/event-stream")
	}
	if req.RequestID != "" {
		hr.Header.Set("X-Request-Id", req.RequestID)
	}
	if req.TraceParent != "" {
		hr.Header.Set("traceparent", req.TraceParent)
	}
	if req.NoCache {
		hr.Header.Set("Cache-Control", "no-cache")
	}
	return hr, nil
}

// apiError turns a non-2xx response into *APIError, tolerating non-JSON bodies
// (a proxy's HTML error page, for example).
func apiError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &APIError{Status: resp.StatusCode, RequestID: resp.Header.Get("X-Request-Id")}
	var we wireError
	if json.Unmarshal(b, &we) == nil && we.Error.Code != "" {
		e.Code, e.Message, e.Retryable = we.Error.Code, we.Error.Message, we.Error.Retryable
		e.TraceID = we.Error.TraceID
		if we.Error.RequestID != "" {
			e.RequestID = we.Error.RequestID
		}
		return e
	}
	e.Code = "http_error"
	e.Message = strings.TrimSpace(string(b))
	if len(e.Message) > 200 {
		e.Message = e.Message[:200] + "…"
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	e.Retryable = resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout
	return e
}

// Chat sends a non-streaming request.
func (c *Client) Chat(ctx context.Context, req Request) (*Response, error) {
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	hr, err := c.build(ctx, req, false)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp)
	}
	var w wireResp
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return nil, fmt.Errorf("client: decode response: %w", err)
	}
	out := &Response{Model: w.Model}
	if len(w.Choices) > 0 {
		out.Content, out.FinishReason = w.Choices[0].Message.Content, w.Choices[0].FinishReason
	}
	if w.Usage != nil {
		out.Usage = w.Usage.usage()
	}
	if w.Gateway != nil {
		out.Gateway = *w.Gateway
	}
	return out, nil
}

// ChatStream sends a streaming request and yields content chunks, then one
// final chunk with Done = true. Breaking out of the loop closes the connection.
// A failure before the first byte arrives as a normal *APIError; a failure
// after streamed content has started is an *APIError from the stream's error
// event, or io.ErrUnexpectedEOF if the connection dropped.
func (c *Client) ChatStream(ctx context.Context, req Request) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		hr, err := c.build(ctx, req, true)
		if err != nil {
			yield(Chunk{}, err)
			return
		}
		resp, err := c.http.Do(hr)
		if err != nil {
			yield(Chunk{}, fmt.Errorf("client: %w", err))
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			yield(Chunk{}, apiError(resp))
			return
		}

		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
		var event, finish string
		done := false
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				event = ""
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if data == "[DONE]" {
					done = true
					continue
				}
				if event == "error" {
					var we wireError
					_ = json.Unmarshal([]byte(data), &we)
					yield(Chunk{}, &APIError{Status: http.StatusOK, Code: orDefault(we.Error.Code, "stream_error"), Message: we.Error.Message,
						Retryable: we.Error.Retryable, RequestID: we.Error.RequestID, TraceID: we.Error.TraceID})
					return
				}
				var w wireResp
				if err := json.Unmarshal([]byte(data), &w); err != nil {
					yield(Chunk{}, fmt.Errorf("client: decode stream chunk: %w", err))
					return
				}
				ch, ok := toChunk(w)
				if !ok {
					continue
				}
				if ch.FinishReason != "" && !ch.Done { // remembered, reported on the final chunk
					finish = ch.FinishReason
					continue
				}
				if ch.Done {
					ch.FinishReason = finish
				}
				if !yield(ch, nil) {
					return
				}
			}
		}
		if err := sc.Err(); err != nil {
			yield(Chunk{}, fmt.Errorf("client: read stream: %w", err))
			return
		}
		if !done {
			yield(Chunk{}, fmt.Errorf("client: stream ended before [DONE]: %w", io.ErrUnexpectedEOF))
		}
	}
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// toChunk converts one decoded SSE chunk: content text, a finish_reason marker
// (folded into the final chunk by the caller), or the final usage + gateway
// chunk (empty choices) which becomes the Done chunk.
func toChunk(w wireResp) (Chunk, bool) {
	if w.Usage != nil && w.Gateway != nil { // final chunk
		u := w.Usage.usage()
		return Chunk{Done: true, Usage: &u, Gateway: w.Gateway}, true
	}
	if len(w.Choices) == 0 {
		return Chunk{}, false
	}
	c := w.Choices[0]
	if c.Delta.Content != "" {
		return Chunk{Text: c.Delta.Content}, true
	}
	if c.FinishReason != "" {
		return Chunk{FinishReason: c.FinishReason}, true
	}
	return Chunk{}, false
}

// Collect drains a stream into a Response: the concatenated text, the finish
// reason, and the final usage and gateway block.
func Collect(seq iter.Seq2[Chunk, error]) (*Response, error) {
	var out Response
	var sb strings.Builder
	sawDone := false
	for ch, err := range seq {
		if err != nil {
			return nil, err
		}
		sb.WriteString(ch.Text)
		if ch.FinishReason != "" {
			out.FinishReason = ch.FinishReason
		}
		if ch.Done {
			sawDone = true
			if ch.Usage != nil {
				out.Usage = *ch.Usage
			}
			if ch.Gateway != nil {
				out.Gateway = *ch.Gateway
				out.Model = ch.Gateway.Meta.ProviderModel
			}
		}
	}
	if !sawDone {
		return nil, fmt.Errorf("client: stream had no final chunk: %w", io.ErrUnexpectedEOF)
	}
	out.Content = sb.String()
	return &out, nil
}

// Models lists the aliases the gateway can serve.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("client: decode models: %w", err)
	}
	ids := make([]string, 0, len(out.Data))
	for _, d := range out.Data {
		ids = append(ids, d.ID)
	}
	return ids, nil
}
