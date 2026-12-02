// Package llm defines the provider-neutral types the gateway exposes and the
// interface each backend (OpenAI-compatible, Anthropic, Ollama) implements.
// Services other than the gateway never import a provider implementation; they
// talk HTTP to the gateway (see internal/llm/client, added in M1).
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"time"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

type Message struct {
	Role    Role   `json:"role"`
	Content string `json:"content"`
}

// ChatRequest is the gateway's internal request. Model is an alias from the
// gateway config ("fast", "smart", "extract") that resolves to an ordered
// provider chain, not a provider-specific model name.
type ChatRequest struct {
	Model       string
	Messages    []Message
	Temperature *float64
	MaxTokens   int
	Stop        []string
	// JSONSchema, when set, asks for structured output (used by deadline extraction).
	JSONSchema json.RawMessage
	// Metadata is free-form and used for accounting: caller, purpose, trace id.
	Metadata map[string]string
	// NoCache bypasses the response cache for this request (HTTP: Cache-Control: no-cache).
	NoCache bool
}

// Usage is what one call consumed. Providers fill the token fields from the
// API response; the gateway fills CostUSD from the configured Price (providers
// do not report money).
//
// CompletionTokens includes ReasoningTokens (reasoning models bill hidden
// "thinking" tokens as output), and PromptTokens includes CachedPromptTokens.
type Usage struct {
	PromptTokens       int     `json:"prompt_tokens"`
	CompletionTokens   int     `json:"completion_tokens"`
	TotalTokens        int     `json:"total_tokens"`
	CachedPromptTokens int     `json:"cached_prompt_tokens"`
	ReasoningTokens    int     `json:"reasoning_tokens"`
	CostUSD            float64 `json:"cost_usd"`
}

// CallMeta is the provider-side metadata of one call, kept for the usage log
// and returned to callers in the `gateway` block. Nothing here is a secret.
type CallMeta struct {
	HTTPStatus         int               `json:"http_status"`
	ProviderRequestID  string            `json:"provider_request_id,omitempty"` // x-request-id / apim-request-id / request-id
	ProviderResponseID string            `json:"provider_response_id,omitempty"`
	ProviderModel      string            `json:"provider_model,omitempty"` // model/version actually used (body "model")
	SystemFingerprint  string            `json:"system_fingerprint,omitempty"`
	Region             string            `json:"region,omitempty"`     // x-ms-region on Azure
	RateLimit          map[string]string `json:"rate_limit,omitempty"` // x-ratelimit-*, retry-after
	RawUsage           json.RawMessage   `json:"raw_usage,omitempty"`  // the provider's usage object, verbatim
	LatencyMS          int64             `json:"latency_ms"`
	TTFTMS             int64             `json:"ttft_ms,omitempty"` // streaming only: first content token
}

type ChatResponse struct {
	Content      string
	Provider     string // concrete provider that served the call
	Model        string // concrete model name
	FinishReason string
	Usage        Usage
	Meta         CallMeta
}

// Delta is one streamed piece. Usage, Meta and FinishReason are set on the last one.
type Delta struct {
	Text         string
	FinishReason string
	Usage        *Usage
	Meta         *CallMeta
}

// Provider is implemented once per backend. Implementations must be safe for
// concurrent use and must honour ctx cancellation. They do NOT retry or fall
// back; the gateway's router owns that policy.
type Provider interface {
	Name() string
	Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error)
	// ChatStream yields deltas until completion. Breaking out of the loop must
	// release the underlying connection.
	ChatStream(ctx context.Context, req ChatRequest) iter.Seq2[Delta, error]
}

// Error is returned by providers so the router can decide retry vs fallback.
type Error struct {
	Provider  string
	Status    int  // HTTP status, 0 if transport-level
	Retryable bool // 429, 5xx, timeouts, connection resets
	// RetryAfter is the provider's Retry-After hint, zero when absent.
	RetryAfter time.Duration
	// Meta is whatever response metadata was available (request id, rate limits).
	Meta CallMeta
	Err  error
}

func (e *Error) Error() string { return "llm provider " + e.Provider + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// ErrAllProvidersFailed is returned when the whole chain is exhausted.
var ErrAllProvidersFailed = errors.New("all providers failed")

// EmbedRequest asks for one vector per input. Model is a gateway alias
// ("embed") at the router and the concrete model name at a provider.
type EmbedRequest struct {
	Model string
	Input []string
	// InputType is a hint, "query" or "document"; providers that do not use it ignore it.
	InputType string
	Metadata  map[string]string
}

// EmbedResponse holds one L2-normalised vector per input, in input order.
type EmbedResponse struct {
	Embeddings [][]float32
	Provider   string
	Model      string
	Usage      Usage // PromptTokens is the number of input tokens; there are no completion tokens
	Meta       CallMeta
}

// Embedder is implemented by providers that can embed text. Like Provider, it
// does not retry or fall back: the router owns that policy.
type Embedder interface {
	Name() string
	Embed(ctx context.Context, req EmbedRequest) (*EmbedResponse, error)
}
