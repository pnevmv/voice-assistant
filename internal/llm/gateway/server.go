// Package gateway is the HTTP surface of the LLM gateway: an OpenAI-compatible
// /v1/chat/completions (JSON and SSE) with two extensions, a `usage.cost_usd`
// field and a `gateway` block describing how the request was served (provider,
// attempts, fallback, cache, request ids, provider metadata). See
// docs/ARCHITECTURE.md §4.1.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/router"
)

// Chatter is what the server needs from the router (*router.Router).
type Chatter interface {
	Chat(ctx context.Context, req llm.ChatRequest) (*router.Result, error)
	ChatStream(ctx context.Context, req llm.ChatRequest) (iter.Seq2[llm.Delta, error], *router.Info)
}

type Server struct {
	Router  Chatter
	Aliases []string // aliases that can be served; used by /v1/models and to bound metric labels
	Metrics *Metrics
	Log     *slog.Logger
	// MaxBody bounds the request body (default 1 MiB).
	MaxBody int64
	now     func() time.Time
}

func New(r Chatter, aliases []string, m *Metrics, log *slog.Logger) *Server {
	a := append([]string(nil), aliases...)
	sort.Strings(a)
	if m == nil {
		m = NewMetrics()
	}
	if log == nil {
		log = slog.Default()
	}
	return &Server{Router: r, Aliases: a, Metrics: m, Log: log, MaxBody: 1 << 20, now: time.Now}
}

// Routes mounts the gateway on mux (health endpoints are added by platform.Run).
func (s *Server) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("POST /v1/embeddings", s.embeddings)
	mux.HandleFunc("GET /v1/models", s.models)
	mux.Handle("GET /metrics", s.Metrics.Handler())
}

// ---- errors ---------------------------------------------------------------

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	TraceID   string `json:"trace_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, e apiError) {
	writeJSON(w, status, map[string]apiError{"error": e})
}

// classify maps a router error to an HTTP status and error body.
func classify(err error) (int, apiError) {
	switch {
	case errors.Is(err, context.Canceled):
		return 499, apiError{Code: "client_closed_request", Message: "the client cancelled the request"}
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, apiError{Code: "timeout", Message: "the request timed out", Retryable: true}
	case errors.Is(err, router.ErrUnknownAlias):
		return http.StatusNotFound, apiError{Code: "model_not_found", Message: err.Error()}
	case errors.Is(err, router.ErrBadRequest):
		return http.StatusBadRequest, apiError{Code: "provider_rejected", Message: "the provider rejected the request: " + err.Error()}
	case errors.Is(err, llm.ErrAllProvidersFailed):
		return http.StatusServiceUnavailable, apiError{Code: "provider_unavailable", Message: "no provider could serve the request", Retryable: true}
	}
	return http.StatusInternalServerError, apiError{Code: "internal_error", Message: "internal error"}
}

func statusLabel(status int) string {
	switch {
	case status == 499:
		return "cancelled"
	case status >= 500:
		return "error"
	case status >= 400:
		return "client_error"
	}
	return "ok"
}

// ---- request handling ---------------------------------------------------------

var (
	idRe          = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	traceparentRe = regexp.MustCompile(`^[0-9a-f]{2}-([0-9a-f]{32})-[0-9a-f]{16}-[0-9a-f]{2}$`)
)

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// reqCtx is everything derived from headers.
type reqCtx struct {
	requestID, traceID string
}

func (s *Server) requestContext(w http.ResponseWriter, r *http.Request) reqCtx {
	rc := reqCtx{requestID: r.Header.Get("X-Request-Id")}
	if !idRe.MatchString(rc.requestID) {
		rc.requestID = newID()
	}
	if m := traceparentRe.FindStringSubmatch(r.Header.Get("traceparent")); m != nil {
		rc.traceID = m[1]
	}
	w.Header().Set("X-Request-Id", rc.requestID)
	return rc
}

func (rc reqCtx) fail(w http.ResponseWriter, status int, e apiError) {
	e.RequestID, e.TraceID = rc.requestID, rc.traceID
	writeError(w, status, e)
}

func (s *Server) known(alias string) bool {
	i := sort.SearchStrings(s.Aliases, alias)
	return i < len(s.Aliases) && s.Aliases[i] == alias
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	rc := s.requestContext(w, r)
	wr, err := decodeChat(w, r, s.MaxBody)
	if err == nil {
		err = wr.validate()
	}
	if err != nil {
		rc.fail(w, http.StatusBadRequest, apiError{Code: "invalid_request", Message: err.Error()})
		s.Metrics.Record(Outcome{Alias: "unknown", Status: "client_error", Seconds: s.now().Sub(start).Seconds()})
		return
	}
	creq := wr.toLLM(rc, r.Header.Get("Cache-Control"))
	label := creq.Model
	if !s.known(label) {
		label = "unknown" // bound metric cardinality: never label by user input
	}
	if wr.Stream {
		s.streamChat(w, r, rc, wr, creq, label, start)
		return
	}

	res, err := s.Router.Chat(r.Context(), creq)
	if err != nil {
		status, e := classify(err)
		rc.fail(w, status, e)
		s.Metrics.Record(Outcome{Alias: label, Status: statusLabel(status), Seconds: s.now().Sub(start).Seconds()})
		s.Log.Warn("chat failed", "request_id", rc.requestID, "alias", label, "status", status, "err", err)
		return
	}
	s.Metrics.Record(outcome(label, "ok", res.Info, res.Usage, s.now().Sub(start)))
	writeJSON(w, http.StatusOK, chatResponse{
		ID: "chatcmpl-" + res.Info.RequestID, Object: "chat.completion", Created: s.now().Unix(), Model: res.Model,
		Choices: []choice{{Index: 0, Message: &outMessage{Role: "assistant", Content: res.Content}, FinishReason: finish(res.FinishReason)}},
		Usage:   toUsage(res.Usage),
		Gateway: &gatewayBlock{Info: res.Info, TraceID: rc.traceID, Meta: &res.Meta},
	})
}

func outcome(alias, status string, info router.Info, u llm.Usage, d time.Duration) Outcome {
	return Outcome{Alias: alias, Provider: info.Provider, Status: status, Cached: info.Cached, Fallback: info.FallbackUsed,
		PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, CachedPromptTokens: u.CachedPromptTokens,
		ReasoningTokens: u.ReasoningTokens, CostUSD: u.CostUSD, Seconds: d.Seconds()}
}

func finish(f string) string {
	if f == "" {
		return "stop"
	}
	return f
}

func (s *Server) models(w http.ResponseWriter, _ *http.Request) {
	data := make([]map[string]any, 0, len(s.Aliases))
	for _, a := range s.Aliases {
		data = append(data, map[string]any{"id": a, "object": "model", "owned_by": "gateway"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// embeddings is a placeholder until an embedding provider exists (M1 follow-up).
func (s *Server) embeddings(w http.ResponseWriter, r *http.Request) {
	rc := s.requestContext(w, r)
	rc.fail(w, http.StatusNotImplemented, apiError{Code: "not_implemented",
		Message: "embeddings are not available yet: no embedding provider is configured"})
}

// ---- streaming ------------------------------------------------------------

func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, rc reqCtx, wr chatRequest, creq llm.ChatRequest, label string, start time.Time) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		rc.fail(w, http.StatusInternalServerError, apiError{Code: "internal_error", Message: "streaming is not supported by this connection"})
		return
	}
	seq, info := s.Router.ChatStream(r.Context(), creq)
	id, created := "chatcmpl-"+rc.requestID, s.now().Unix()
	started := false
	begin := func() {
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		started = true
		send(w, flusher, chunk(id, created, label, delta{Role: "assistant", Content: ""}, ""))
	}

	for d, err := range seq {
		if err != nil {
			status, e := classify(err)
			s.Metrics.Record(Outcome{Alias: label, Provider: info.Provider, Status: statusLabel(status), Seconds: s.now().Sub(start).Seconds()})
			s.Log.Warn("stream failed", "request_id", rc.requestID, "alias", label, "started", started, "err", err)
			if !started { // nothing sent yet: a normal HTTP error
				rc.fail(w, status, e)
				return
			}
			e.RequestID, e.TraceID = rc.requestID, rc.traceID
			b, _ := json.Marshal(map[string]apiError{"error": e})
			_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", b)
			flusher.Flush()
			return
		}
		if !started {
			begin()
		}
		if d.Text != "" {
			if !send(w, flusher, chunk(id, created, label, delta{Content: d.Text}, "")) {
				return // client gone; the router releases the connection
			}
		}
		if d.Usage != nil || d.Meta != nil { // final delta: finish chunk, then usage + gateway
			var u llm.Usage
			if d.Usage != nil {
				u = *d.Usage
			}
			s.Metrics.Record(outcome(label, "ok", *info, u, s.now().Sub(start)))
			send(w, flusher, chunk(id, created, label, delta{}, finish(d.FinishReason)))
			send(w, flusher, chatResponse{ID: id, Object: "chat.completion.chunk", Created: created, Model: label,
				Choices: []choice{}, Usage: toUsage(u), Gateway: &gatewayBlock{Info: *info, TraceID: rc.traceID, Meta: d.Meta}})
		}
	}
	if started {
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}
}

func send(w http.ResponseWriter, f http.Flusher, v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		return false
	}
	f.Flush()
	return true
}

func chunk(id string, created int64, model string, d delta, finishReason string) chatResponse {
	c := choice{Index: 0, Delta: &d}
	if finishReason != "" {
		c.FinishReason = finishReason
	}
	return chatResponse{ID: id, Object: "chat.completion.chunk", Created: created, Model: model, Choices: []choice{c}}
}

// trimCacheControl reports whether the header asks to bypass the cache.
func bypassCache(h string) bool {
	for _, p := range strings.Split(h, ",") {
		if strings.EqualFold(strings.TrimSpace(p), "no-cache") {
			return true
		}
	}
	return false
}
