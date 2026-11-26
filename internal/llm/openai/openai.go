// Package openai implements llm.Provider for OpenAI-compatible chat endpoints,
// including Azure OpenAI / Azure AI Foundry (same wire format, different auth).
package openai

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
	"net/url"
	"strconv"
	"strings"
	"time"

	"unipd-voice-assistant/internal/llm"
)

// Config describes one endpoint. APIKey is never logged or returned.
type Config struct {
	Name    string
	BaseURL string // e.g. https://api.openai.com/v1 or https://<res>.services.ai.azure.com/openai/v1
	APIKey  string
	// AzureKeyHeader sends the key as `api-key` instead of `Authorization: Bearer`.
	AzureKeyHeader bool
	// APIVersion, when set, is sent as ?api-version= (classic Azure deployments).
	APIVersion string
	// OmitTemperature drops `temperature` (GPT-5 family accepts only the default).
	OmitTemperature bool
	// LegacyMaxTokens sends `max_tokens` instead of `max_completion_tokens`.
	LegacyMaxTokens bool
	HTTPClient      *http.Client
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
	cfg.BaseURL = normaliseBaseURL(cfg.BaseURL)
	return &Provider{cfg: cfg, client: c}
}

// normaliseBaseURL accepts a base URL that someone copied together with an
// endpoint path (".../openai/v1/responses", ".../chat/completions") and reduces
// it to the API root, so the same env var can serve both styles.
func normaliseBaseURL(u string) string {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	for _, suffix := range []string{"/chat/completions", "/responses"} {
		u = strings.TrimSuffix(u, suffix)
	}
	return u
}

func (p *Provider) Name() string { return p.cfg.Name }

type chatBody struct {
	Model               string          `json:"model"`
	Messages            []llm.Message   `json:"messages"`
	Temperature         *float64        `json:"temperature,omitempty"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
	Stop                []string        `json:"stop,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       *streamOptions  `json:"stream_options,omitempty"`
	ResponseFormat      json.RawMessage `json:"response_format,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatRequest.Model must already be the concrete model / deployment name here:
// the gateway router resolves aliases before calling a provider.
func (p *Provider) body(req llm.ChatRequest, stream bool) ([]byte, error) {
	b := chatBody{Model: req.Model, Messages: req.Messages, Stop: req.Stop, Stream: stream}
	if !p.cfg.OmitTemperature {
		b.Temperature = req.Temperature
	}
	if p.cfg.LegacyMaxTokens {
		b.MaxTokens = req.MaxTokens
	} else {
		b.MaxCompletionTokens = req.MaxTokens
	}
	if stream {
		b.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	if len(req.JSONSchema) > 0 {
		rf, err := json.Marshal(map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "result", "strict": true, "schema": req.JSONSchema},
		})
		if err != nil {
			return nil, err
		}
		b.ResponseFormat = rf
	}
	return json.Marshal(b)
}

func (p *Provider) newRequest(ctx context.Context, body []byte) (*http.Request, error) {
	u := p.cfg.BaseURL + "/chat/completions"
	if p.cfg.APIVersion != "" {
		u += "?" + url.Values{"api-version": {p.cfg.APIVersion}}.Encode()
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	if p.cfg.AzureKeyHeader {
		r.Header.Set("api-key", p.cfg.APIKey)
	} else {
		r.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	return r, nil
}

type wireUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (w wireUsage) usage() llm.Usage {
	total := w.TotalTokens
	if total == 0 {
		total = w.PromptTokens + w.CompletionTokens
	}
	return llm.Usage{
		PromptTokens:       w.PromptTokens,
		CompletionTokens:   w.CompletionTokens,
		TotalTokens:        total,
		CachedPromptTokens: w.PromptTokensDetails.CachedTokens,
		ReasoningTokens:    w.CompletionTokensDetails.ReasoningTokens,
	}
}

type wireChoice struct {
	Message      struct{ Content string } `json:"message"`
	Delta        struct{ Content string } `json:"delta"`
	FinishReason string                   `json:"finish_reason"`
}

type wireResponse struct {
	ID                string          `json:"id"`
	Model             string          `json:"model"`
	SystemFingerprint string          `json:"system_fingerprint"`
	Choices           []wireChoice    `json:"choices"`
	Usage             json.RawMessage `json:"usage"`
}

// headerMeta extracts the non-secret response headers worth keeping.
func headerMeta(resp *http.Response) llm.CallMeta {
	m := llm.CallMeta{HTTPStatus: resp.StatusCode}
	for _, h := range []string{"x-request-id", "apim-request-id", "request-id"} {
		if v := resp.Header.Get(h); v != "" {
			m.ProviderRequestID = v
			break
		}
	}
	m.Region = resp.Header.Get("x-ms-region")
	for k, v := range resp.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-ratelimit-") || lk == "retry-after" || lk == "retry-after-ms" {
			if m.RateLimit == nil {
				m.RateLimit = map[string]string{}
			}
			m.RateLimit[lk] = strings.Join(v, ",")
		}
	}
	return m
}

func (p *Provider) transportError(err error) error {
	retryable := !errors.Is(err, context.Canceled)
	return &llm.Error{Provider: p.cfg.Name, Retryable: retryable, Err: err}
}

func (p *Provider) statusError(resp *http.Response, meta llm.CallMeta) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	e := &llm.Error{
		Provider:  p.cfg.Name,
		Status:    resp.StatusCode,
		Retryable: resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
		Meta:      meta,
		Err:       fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(b))),
	}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			e.RetryAfter = time.Duration(n) * time.Second
		} else if t, err := http.ParseTime(s); err == nil {
			e.RetryAfter = time.Until(t)
		}
	} else if s := resp.Header.Get("retry-after-ms"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			e.RetryAfter = time.Duration(n) * time.Millisecond
		}
	}
	return e
}

func (p *Provider) Chat(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	body, err := p.body(req, false)
	if err != nil {
		return nil, err
	}
	hr, err := p.newRequest(ctx, body)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := p.client.Do(hr)
	if err != nil {
		return nil, p.transportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	meta := headerMeta(resp)
	meta.LatencyMS = time.Since(start).Milliseconds()
	if resp.StatusCode != http.StatusOK {
		return nil, p.statusError(resp, meta)
	}
	raw, err := io.ReadAll(resp.Body)
	meta.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		return nil, p.transportError(err)
	}
	var w wireResponse
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, &llm.Error{Provider: p.cfg.Name, Status: resp.StatusCode, Meta: meta, Err: fmt.Errorf("decode response: %w", err)}
	}
	out := &llm.ChatResponse{Provider: p.cfg.Name, Model: w.Model}
	if len(w.Choices) > 0 {
		out.Content = w.Choices[0].Message.Content
		out.FinishReason = w.Choices[0].FinishReason
	}
	applyWire(&meta, w)
	if len(w.Usage) > 0 && string(w.Usage) != "null" {
		var wu wireUsage
		if err := json.Unmarshal(w.Usage, &wu); err == nil {
			out.Usage = wu.usage()
		}
	}
	out.Meta = meta
	return out, nil
}

func applyWire(m *llm.CallMeta, w wireResponse) {
	// Streamed chunks repeat or omit these fields; never overwrite with empty.
	if w.ID != "" {
		m.ProviderResponseID = w.ID
	}
	if w.Model != "" {
		m.ProviderModel = w.Model
	}
	if w.SystemFingerprint != "" {
		m.SystemFingerprint = w.SystemFingerprint
	}
	if len(w.Usage) > 0 && string(w.Usage) != "null" {
		m.RawUsage = append(json.RawMessage(nil), w.Usage...)
	}
}

func (p *Provider) ChatStream(ctx context.Context, req llm.ChatRequest) iter.Seq2[llm.Delta, error] {
	return func(yield func(llm.Delta, error) bool) {
		body, err := p.body(req, true)
		if err != nil {
			yield(llm.Delta{}, err)
			return
		}
		hr, err := p.newRequest(ctx, body)
		if err != nil {
			yield(llm.Delta{}, err)
			return
		}
		start := time.Now()
		resp, err := p.client.Do(hr)
		if err != nil {
			yield(llm.Delta{}, p.transportError(err))
			return
		}
		defer func() { _ = resp.Body.Close() }()
		meta := headerMeta(resp)
		if resp.StatusCode != http.StatusOK {
			meta.LatencyMS = time.Since(start).Milliseconds()
			yield(llm.Delta{}, p.statusError(resp, meta))
			return
		}

		var (
			finish string
			usage  *llm.Usage
			first  bool
		)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			data, ok := strings.CutPrefix(line, "data:")
			if !ok {
				continue
			}
			data = strings.TrimSpace(data)
			if data == "[DONE]" {
				break
			}
			var w wireResponse
			if err := json.Unmarshal([]byte(data), &w); err != nil {
				yield(llm.Delta{}, &llm.Error{Provider: p.cfg.Name, Status: resp.StatusCode, Meta: meta, Err: fmt.Errorf("decode chunk: %w", err)})
				return
			}
			if w.ID != "" {
				applyWire(&meta, w)
			}
			if len(w.Usage) > 0 && string(w.Usage) != "null" {
				var wu wireUsage
				if err := json.Unmarshal(w.Usage, &wu); err == nil {
					u := wu.usage()
					usage = &u
				}
			}
			for _, c := range w.Choices {
				if c.FinishReason != "" {
					finish = c.FinishReason
				}
				if c.Delta.Content == "" {
					continue
				}
				if !first {
					first = true
					meta.TTFTMS = time.Since(start).Milliseconds()
				}
				if !yield(llm.Delta{Text: c.Delta.Content}, nil) {
					return
				}
			}
		}
		meta.LatencyMS = time.Since(start).Milliseconds()
		if err := sc.Err(); err != nil {
			yield(llm.Delta{}, p.transportError(err))
			return
		}
		yield(llm.Delta{FinishReason: finish, Usage: usage, Meta: &meta}, nil)
	}
}
