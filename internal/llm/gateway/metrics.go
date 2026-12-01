package gateway

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// Metrics is a tiny Prometheus text-format registry (counters and one
// histogram family), enough for the gateway without a dependency. M6 may swap
// it for the official client; the series names are the contract.
type Metrics struct {
	mu       sync.Mutex
	counters map[string]*counter
	hist     map[string]*histogram
	funcs    map[string]funcCounter // counters owned by other components (e.g. the usage ledger)
}

type funcCounter struct {
	help string
	fn   func() float64
}

// AddCounterFunc exposes a monotonically increasing value read at scrape time.
func (m *Metrics) AddCounterFunc(name, help string, fn func() float64) {
	m.mu.Lock()
	m.funcs[name] = funcCounter{help: help, fn: fn}
	m.mu.Unlock()
}

type counter struct {
	help   string
	series map[string]float64 // rendered label set -> value
}

type histogram struct {
	help    string
	buckets []float64
	series  map[string]*histSeries
}

type histSeries struct {
	counts []uint64 // per bucket, non-cumulative
	sum    float64
	n      uint64
}

var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

func NewMetrics() *Metrics {
	m := &Metrics{counters: map[string]*counter{}, hist: map[string]*histogram{}, funcs: map[string]funcCounter{}}
	m.counters["llm_requests_total"] = &counter{help: "Gateway requests by alias, serving provider and outcome.", series: map[string]float64{}}
	m.counters["llm_tokens_total"] = &counter{help: "Tokens consumed (cache hits excluded), by alias and kind.", series: map[string]float64{}}
	m.counters["llm_cost_usd_total"] = &counter{help: "Spend in USD computed from configured prices (cache hits excluded).", series: map[string]float64{}}
	m.counters["llm_cache_hits_total"] = &counter{help: "Requests served from the response cache.", series: map[string]float64{}}
	m.counters["llm_fallback_total"] = &counter{help: "Requests served by a fallback provider.", series: map[string]float64{}}
	m.hist["llm_request_duration_seconds"] = &histogram{help: "End-to-end gateway latency.", buckets: latencyBuckets, series: map[string]*histSeries{}}
	return m
}

func labels(kv ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, kv[i], escape(kv[i+1]))
	}
	return b.String()
}

func escape(s string) string {
	return strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n").Replace(s)
}

func (m *Metrics) add(name, lbl string, v float64) {
	m.mu.Lock()
	m.counters[name].series[lbl] += v
	m.mu.Unlock()
}

func (m *Metrics) observe(name, lbl string, v float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hist[name]
	s := h.series[lbl]
	if s == nil {
		s = &histSeries{counts: make([]uint64, len(h.buckets)+1)}
		h.series[lbl] = s
	}
	i := sort.SearchFloat64s(h.buckets, v) // first bucket with bound >= v
	s.counts[i]++
	s.sum += v
	s.n++
}

// Record accounts one finished request.
func (m *Metrics) Record(o Outcome) {
	provider := o.Provider
	if provider == "" {
		provider = "none"
	}
	m.add("llm_requests_total", labels("alias", o.Alias, "provider", provider, "status", o.Status), 1)
	m.observe("llm_request_duration_seconds", labels("alias", o.Alias), o.Seconds)
	if o.Status != "ok" { // failed requests consumed nothing we can attribute
		return
	}
	if o.Cached {
		m.add("llm_cache_hits_total", labels("alias", o.Alias), 1)
		return
	}
	if o.Fallback {
		m.add("llm_fallback_total", labels("alias", o.Alias), 1)
	}
	m.add("llm_tokens_total", labels("alias", o.Alias, "kind", "prompt"), float64(o.PromptTokens))
	m.add("llm_tokens_total", labels("alias", o.Alias, "kind", "completion"), float64(o.CompletionTokens))
	m.add("llm_tokens_total", labels("alias", o.Alias, "kind", "cached_prompt"), float64(o.CachedPromptTokens))
	m.add("llm_tokens_total", labels("alias", o.Alias, "kind", "reasoning"), float64(o.ReasoningTokens))
	m.add("llm_cost_usd_total", labels("alias", o.Alias), o.CostUSD)
}

// Outcome is what Record needs from one request.
type Outcome struct {
	Alias, Provider, Status                                             string
	Cached, Fallback                                                    bool
	PromptTokens, CompletionTokens, CachedPromptTokens, ReasoningTokens int
	CostUSD, Seconds                                                    float64
}

func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		m.write(w)
	})
}

func (m *Metrics) write(out io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Writes to a failing client connection are not actionable here.
	w := &errSink{w: out}
	names := make([]string, 0, len(m.counters))
	for n := range m.counters {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := m.counters[n]
		_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", n, c.help, n)
		keys := sortedKeys(c.series)
		for _, k := range keys {
			_, _ = fmt.Fprintf(w, "%s{%s} %s\n", n, k, num(c.series[k]))
		}
	}
	fnames := make([]string, 0, len(m.funcs))
	for n := range m.funcs {
		fnames = append(fnames, n)
	}
	sort.Strings(fnames)
	for _, n := range fnames {
		f := m.funcs[n]
		_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %s\n", n, f.help, n, n, num(f.fn()))
	}
	for n, h := range m.hist {
		_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", n, h.help, n)
		for _, k := range sortedHistKeys(h.series) {
			s := h.series[k]
			var cum uint64
			for i, ub := range h.buckets {
				cum += s.counts[i]
				_, _ = fmt.Fprintf(w, "%s_bucket{%s,le=\"%s\"} %d\n", n, k, num(ub), cum)
			}
			cum += s.counts[len(h.buckets)]
			_, _ = fmt.Fprintf(w, "%s_bucket{%s,le=\"+Inf\"} %d\n%s_sum{%s} %s\n%s_count{%s} %d\n", n, k, cum, n, k, num(s.sum), n, k, s.n)
		}
	}
}

type errSink struct{ w io.Writer }

func (e *errSink) Write(p []byte) (int, error) {
	n, _ := e.w.Write(p)
	return n, nil
}

func num(v float64) string { return fmt.Sprintf("%g", v) }

func sortedKeys(m map[string]float64) []string {
	k := make([]string, 0, len(m))
	for s := range m {
		k = append(k, s)
	}
	sort.Strings(k)
	return k
}

func sortedHistKeys(m map[string]*histSeries) []string {
	k := make([]string, 0, len(m))
	for s := range m {
		k = append(k, s)
	}
	sort.Strings(k)
	return k
}
