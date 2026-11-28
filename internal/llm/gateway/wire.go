package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/router"
)

// ---- inbound ---------------------------------------------------------------

type chatRequest struct {
	Model               string            `json:"model"`
	Messages            []wireMessage     `json:"messages"`
	Temperature         *float64          `json:"temperature"`
	MaxTokens           int               `json:"max_tokens"`
	MaxCompletionTokens int               `json:"max_completion_tokens"`
	Stop                json.RawMessage   `json:"stop"`
	Stream              bool              `json:"stream"`
	N                   *int              `json:"n"`
	Tools               json.RawMessage   `json:"tools"`
	ResponseFormat      *responseFormat   `json:"response_format"`
	Metadata            map[string]string `json:"metadata"`
}

type responseFormat struct {
	Type       string `json:"type"`
	JSONSchema *struct {
		Schema json.RawMessage `json:"schema"`
	} `json:"json_schema"`
}

type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// text accepts the two OpenAI shapes: a string, or an array of text parts.
func (m wireMessage) text() (string, error) {
	if len(m.Content) == 0 || string(m.Content) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(m.Content, &parts); err != nil {
		return "", errors.New("message content must be a string or an array of text parts")
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type != "text" {
			return "", fmt.Errorf("content part type %q is not supported (text only)", p.Type)
		}
		b.WriteString(p.Text)
	}
	return b.String(), nil
}

func decodeChat(w http.ResponseWriter, r *http.Request, max int64) (chatRequest, error) {
	var wr chatRequest
	body := http.MaxBytesReader(w, r.Body, max)
	dec := json.NewDecoder(body)
	if err := dec.Decode(&wr); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return wr, fmt.Errorf("request body exceeds %d bytes", max)
		}
		if errors.Is(err, io.EOF) {
			return wr, errors.New("empty request body")
		}
		return wr, fmt.Errorf("invalid JSON: %w", err)
	}
	switch {
	case wr.Model == "":
		return wr, errors.New("model is required")
	case len(wr.Messages) == 0:
		return wr, errors.New("messages must not be empty")
	case wr.N != nil && *wr.N != 1:
		return wr, errors.New("n other than 1 is not supported")
	case len(wr.Tools) > 0 && string(wr.Tools) != "null" && string(wr.Tools) != "[]":
		return wr, errors.New("tools are not supported")
	case wr.MaxTokens < 0 || wr.MaxCompletionTokens < 0:
		return wr, errors.New("max_tokens must not be negative")
	}
	return wr, nil
}

// toLLM converts the validated request; errors in message shape were checked
// by validate().
func (wr chatRequest) toLLM(rc reqCtx, cacheControl string) llm.ChatRequest {
	req := llm.ChatRequest{Model: wr.Model, Temperature: wr.Temperature, NoCache: bypassCache(cacheControl)}
	req.MaxTokens = wr.MaxCompletionTokens
	if req.MaxTokens == 0 {
		req.MaxTokens = wr.MaxTokens
	}
	for _, m := range wr.Messages {
		role := llm.Role(m.Role)
		if m.Role == "developer" {
			role = llm.RoleSystem
		}
		t, _ := m.text() // shape validated in validate()
		req.Messages = append(req.Messages, llm.Message{Role: role, Content: t})
	}
	if len(wr.Stop) > 0 {
		var one string
		var many []string
		if json.Unmarshal(wr.Stop, &one) == nil && one != "" {
			req.Stop = []string{one}
		} else if json.Unmarshal(wr.Stop, &many) == nil {
			req.Stop = many
		}
	}
	if wr.ResponseFormat != nil && wr.ResponseFormat.Type == "json_schema" && wr.ResponseFormat.JSONSchema != nil {
		req.JSONSchema = wr.ResponseFormat.JSONSchema.Schema
	}
	// Only whitelisted, bounded metadata reaches the usage ledger; ids come from headers.
	req.Metadata = map[string]string{"request_id": rc.requestID}
	if rc.traceID != "" {
		req.Metadata["trace_id"] = rc.traceID
	}
	for _, k := range []string{"caller", "purpose"} {
		if v := wr.Metadata[k]; v != "" {
			if len(v) > 64 {
				v = v[:64]
			}
			req.Metadata[k] = v
		}
	}
	return req
}

// validate checks message roles and content shape.
func (wr chatRequest) validate() error {
	for i, m := range wr.Messages {
		switch m.Role {
		case "system", "user", "assistant", "developer":
		default:
			return fmt.Errorf("messages[%d]: unsupported role %q", i, m.Role)
		}
		if _, err := m.text(); err != nil {
			return fmt.Errorf("messages[%d]: %w", i, err)
		}
	}
	return nil
}

// ---- outbound --------------------------------------------------------------

type chatResponse struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []choice      `json:"choices"`
	Usage   *usage        `json:"usage,omitempty"`   // absent on intermediate stream chunks
	Gateway *gatewayBlock `json:"gateway,omitempty"` // absent on intermediate stream chunks
}

type choice struct {
	Index        int         `json:"index"`
	Message      *outMessage `json:"message,omitempty"`
	Delta        *delta      `json:"delta,omitempty"`
	FinishReason string      `json:"finish_reason"`
}

type outMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type delta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

type usage struct {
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

func toUsage(u llm.Usage) *usage {
	o := &usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens, CostUSD: u.CostUSD}
	o.PromptTokensDetails.CachedTokens = u.CachedPromptTokens
	o.CompletionTokensDetails.ReasoningTokens = u.ReasoningTokens
	return o
}

// gatewayBlock is the extension block: how the request was served, plus the
// provider's own metadata (request id, region, rate limits, raw usage).
type gatewayBlock struct {
	router.Info
	TraceID string        `json:"trace_id,omitempty"`
	Meta    *llm.CallMeta `json:"meta,omitempty"`
}
