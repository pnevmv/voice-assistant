package gateway

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/router"
)

// maxEmbedInputs bounds one request. The indexer batches below this; a larger
// request is almost certainly a mistake and would hold a provider connection.
const maxEmbedInputs = 128

type embedRequest struct {
	Model          string            `json:"model"`
	Input          json.RawMessage   `json:"input"`
	EncodingFormat string            `json:"encoding_format"`
	InputType      string            `json:"input_type"`
	Dimensions     *int              `json:"dimensions"`
	Metadata       map[string]string `json:"metadata"`
}

// inputs accepts a string or an array of strings (token arrays are not supported).
func (e embedRequest) inputs() ([]string, error) {
	var one string
	if err := json.Unmarshal(e.Input, &one); err == nil {
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(e.Input, &many); err != nil {
		return nil, errors.New("input must be a string or an array of strings")
	}
	return many, nil
}

func decodeEmbed(w http.ResponseWriter, r *http.Request, max int64) (embedRequest, []string, error) {
	var er embedRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, max)).Decode(&er); err != nil {
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			return er, nil, fmt.Errorf("request body exceeds %d bytes", max)
		case errors.Is(err, io.EOF):
			return er, nil, errors.New("empty request body")
		}
		return er, nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if er.Model == "" {
		return er, nil, errors.New("model is required")
	}
	if len(er.Input) == 0 {
		return er, nil, errors.New("input is required")
	}
	in, err := er.inputs()
	if err != nil {
		return er, nil, err
	}
	switch {
	case len(in) == 0:
		return er, nil, errors.New("input must not be empty")
	case len(in) > maxEmbedInputs:
		return er, nil, fmt.Errorf("at most %d inputs per request", maxEmbedInputs)
	case er.EncodingFormat != "" && er.EncodingFormat != "float" && er.EncodingFormat != "base64":
		return er, nil, errors.New(`encoding_format must be "float" or "base64"`)
	case er.InputType != "" && er.InputType != "query" && er.InputType != "document":
		return er, nil, errors.New(`input_type must be "query" or "document"`)
	case er.Dimensions != nil:
		return er, nil, errors.New("dimensions cannot be set per request: the size is fixed by the alias")
	}
	for i, s := range in {
		if s == "" {
			return er, nil, fmt.Errorf("input[%d] is empty", i)
		}
	}
	return er, in, nil
}

type embeddingData struct {
	Object    string `json:"object"`
	Index     int    `json:"index"`
	Embedding any    `json:"embedding"` // []float32, or a base64 string of little-endian float32s
}

type embeddingUsage struct {
	PromptTokens int     `json:"prompt_tokens"`
	TotalTokens  int     `json:"total_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

type embeddingResponse struct {
	Object  string          `json:"object"`
	Data    []embeddingData `json:"data"`
	Model   string          `json:"model"`
	Usage   embeddingUsage  `json:"usage"`
	Gateway gatewayBlock    `json:"gateway"`
}

func encodeBase64(v []float32) string {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func (s *Server) embeddings(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	rc := s.requestContext(w, r)
	if s.Embed == nil {
		rc.fail(w, http.StatusNotImplemented, apiError{Code: "not_implemented", Message: "embeddings are not available: no embedding provider is configured"})
		return
	}
	er, inputs, err := decodeEmbed(w, r, s.MaxBody)
	if err != nil {
		rc.fail(w, http.StatusBadRequest, apiError{Code: "invalid_request", Message: err.Error()})
		s.Metrics.Record(Outcome{Alias: "unknown", Status: "client_error", Seconds: s.now().Sub(start).Seconds()})
		return
	}
	label := er.Model
	if !s.known(label) {
		label = "unknown" // never label metrics by user input
	}
	md := map[string]string{"request_id": rc.requestID, "purpose": "embed"}
	if rc.traceID != "" {
		md["trace_id"] = rc.traceID
	}
	for _, k := range []string{"caller", "purpose"} {
		if v := er.Metadata[k]; v != "" {
			if len(v) > 64 {
				v = v[:64]
			}
			md[k] = v
		}
	}

	res, err := s.Embed.Embed(r.Context(), llm.EmbedRequest{Model: er.Model, Input: inputs, InputType: er.InputType, Metadata: md})
	if err != nil {
		status, e := classify(err)
		rc.fail(w, status, e)
		s.Metrics.Record(Outcome{Alias: label, Status: statusLabel(status), Seconds: s.now().Sub(start).Seconds()})
		s.Log.Warn("embeddings failed", "request_id", rc.requestID, "alias", label, "status", status, "err", err)
		return
	}
	s.Metrics.Record(outcome(label, "ok", res.Info, res.Usage, s.now().Sub(start)))

	data := make([]embeddingData, len(res.Embeddings))
	for i, v := range res.Embeddings {
		d := embeddingData{Object: "embedding", Index: i, Embedding: v}
		if er.EncodingFormat == "base64" {
			d.Embedding = encodeBase64(v)
		}
		data[i] = d
	}
	writeJSON(w, http.StatusOK, embeddingResponse{
		Object: "list", Data: data, Model: res.Model,
		Usage:   embeddingUsage{PromptTokens: res.Usage.PromptTokens, TotalTokens: res.Usage.TotalTokens, CostUSD: res.Usage.CostUSD},
		Gateway: gatewayBlock{Info: res.Info, TraceID: rc.traceID, Meta: &res.Meta},
	})
}

var _ Embedder = (*router.Router)(nil)
