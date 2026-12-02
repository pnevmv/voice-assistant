// Command llmprobe makes one real call to the configured OpenAI-compatible or
// Azure endpoint and prints the full usage and metadata, so you can see what a
// call really costs before the gateway exists. It also appends the call to the
// usage log (LLM_USAGE_LOG), which is the format the gateway will write.
//
//	go run ./cmd/llmprobe -prompt "Say hi in Italian" [-stream] [-max-tokens 400]
//
// Environment (read from -env, default .env, without overriding real env vars):
//
//	AZURE_OPENAI_API_KEY / AZURE_OPENAI_BASE_URL   Azure endpoint (api-key header)
//	OPENAI_API_KEY / OPENAI_BASE_URL               used when no Azure key is set
//	LLM_MODEL            model or deployment name
//	LLM_TIMEOUT          e.g. 60s (default 120s)
//	LLM_USAGE_LOG        JSONL file the call is appended to
//	LLM_PRICE_IN, LLM_PRICE_OUT, LLM_PRICE_CACHED_IN   USD per 1M tokens
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/client"
	"unipd-voice-assistant/internal/llm/gwconfig"
	"unipd-voice-assistant/internal/llm/openai"
	"unipd-voice-assistant/internal/llm/router"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	envFile := flag.String("env", ".env", "env file to load (does not override the environment)")
	prompt := flag.String("prompt", "Rispondi in una frase: cos'è l'ISEE?", "user prompt")
	stream := flag.Bool("stream", false, "use streaming")
	maxTokens := flag.Int("max-tokens", 400, "completion token limit (reasoning models spend part of it on hidden reasoning)")
	legacy := flag.Bool("legacy-max-tokens", false, "send max_tokens instead of max_completion_tokens")
	keepTemp := flag.Bool("temperature", false, "send temperature 0 (GPT-5 family rejects it)")
	gatewayURL := flag.String("gateway", "", "send the request to a running gateway through the Go client (e.g. http://127.0.0.1:8081)")
	embedTexts := flag.String("embed", "", `with -gateway: embed these texts, separated by "|", and print dimensions, norms and pairwise cosine similarity`)
	configPath := flag.String("config", "", "build the router from this gateway YAML (e.g. config/gateway.local.yaml) and send the request through it")
	alias := flag.String("alias", "smart", "model alias to use with -config")
	repeat := flag.Int("repeat", 1, "with -config: send the same temperature-0 request this many times (the 2nd should be a cache hit)")
	breakPrimary := flag.Bool("break-primary", false, "route through the router with a deliberately invalid-key primary, to demonstrate fallback")
	flag.Parse()

	if err := loadEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if *gatewayURL != "" && *embedTexts != "" {
		return runEmbed(*gatewayURL, *alias, strings.Split(*embedTexts, "|"))
	}
	if *gatewayURL != "" {
		return runViaGateway(*gatewayURL, *alias, *prompt, *maxTokens, *repeat, *stream)
	}
	if *configPath != "" {
		return runConfigured(*configPath, *alias, *prompt, *maxTokens, *repeat)
	}
	cfg := openai.Config{Name: "azure", AzureKeyHeader: true, OmitTemperature: !*keepTemp, LegacyMaxTokens: *legacy}
	cfg.APIKey, cfg.BaseURL = os.Getenv("AZURE_OPENAI_API_KEY"), os.Getenv("AZURE_OPENAI_BASE_URL")
	if cfg.APIKey == "" {
		cfg = openai.Config{Name: "openai", APIKey: os.Getenv("OPENAI_API_KEY"), BaseURL: os.Getenv("OPENAI_BASE_URL"),
			OmitTemperature: !*keepTemp, LegacyMaxTokens: *legacy}
	}
	model := os.Getenv("LLM_MODEL")
	if cfg.APIKey == "" || cfg.BaseURL == "" || model == "" {
		return errors.New("need AZURE_OPENAI_API_KEY + AZURE_OPENAI_BASE_URL (or OPENAI_*) and LLM_MODEL")
	}
	timeout := 120 * time.Second
	if v := os.Getenv("LLM_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("LLM_TIMEOUT: %w", err)
		}
		timeout = d
	}
	cfg.HTTPClient = &http.Client{Timeout: timeout}
	price := llm.Price{In: envFloat("LLM_PRICE_IN"), Out: envFloat("LLM_PRICE_OUT"), CachedIn: envFloat("LLM_PRICE_CACHED_IN")}

	var ledger llm.Ledger
	if path := os.Getenv("LLM_USAGE_LOG"); path != "" {
		fl, err := llm.NewFileLedger(path)
		if err != nil {
			return err
		}
		defer func() { _ = fl.Close() }()
		ledger = fl
	}

	if *breakPrimary {
		return runRouted(cfg, model, price, ledger, *prompt, *maxTokens, timeout)
	}

	p := openai.New(cfg)
	req := llm.ChatRequest{Model: model, MaxTokens: *maxTokens,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: *prompt}}}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	rec := llm.UsageRecord{TS: time.Now().UTC(), RequestID: strconv.FormatInt(time.Now().UnixNano(), 36),
		Caller: "llmprobe", Purpose: "probe", ModelAlias: model, Provider: p.Name(), Model: model, Stream: *stream, Attempts: 1}

	var text string
	var callErr error
	if *stream {
		var sb strings.Builder
		for d, err := range p.ChatStream(ctx, req) {
			if err != nil {
				callErr = err
				break
			}
			sb.WriteString(d.Text)
			if d.Usage != nil {
				rec.Usage = *d.Usage
			}
			if d.Meta != nil {
				rec.Meta = *d.Meta
			}
			rec.FinishReason = d.FinishReason
		}
		text = sb.String()
	} else {
		resp, err := p.Chat(ctx, req)
		callErr = err
		if resp != nil {
			text, rec.Usage, rec.Meta, rec.FinishReason = resp.Content, resp.Usage, resp.Meta, resp.FinishReason
			rec.Model = resp.Model
		}
	}
	if callErr != nil {
		rec.Status, rec.ErrorClass = "error", "provider_error"
		var le *llm.Error
		if errors.As(callErr, &le) {
			rec.Meta = le.Meta
		}
	} else {
		rec.Status = "ok"
	}
	rec.Usage.CostUSD = price.Cost(rec.Usage)
	if ledger != nil {
		if err := ledger.Record(rec); err != nil {
			fmt.Fprintln(os.Stderr, "warning: usage log write failed:", err)
		}
	}

	if callErr != nil {
		fmt.Fprintln(os.Stderr, "call failed:", callErr)
	} else {
		fmt.Printf("--- answer ---\n%s\n\n", text)
	}
	out, _ := json.MarshalIndent(rec, "", "  ")
	fmt.Printf("--- usage record ---\n%s\n", out)
	if price == (llm.Price{}) {
		fmt.Fprintln(os.Stderr, "\nnote: cost_usd is 0 because LLM_PRICE_IN / LLM_PRICE_OUT (USD per 1M tokens) are not set")
	}
	if rec.Usage.ReasoningTokens > 0 {
		fmt.Fprintf(os.Stderr, "note: %d of %d completion tokens were hidden reasoning (billed as output)\n",
			rec.Usage.ReasoningTokens, rec.Usage.CompletionTokens)
	}
	return callErr
}

// runEmbed embeds the texts through the gateway and prints sizes and similarities.
func runEmbed(url, alias string, texts []string) error {
	if alias == "smart" { // the chat default makes no sense here
		alias = "embed"
	}
	c := client.New(url, client.WithCaller("llmprobe"))
	r, err := c.Embed(context.Background(), client.EmbedRequest{Model: alias, Input: texts, Purpose: "embed-demo", InputType: "query"})
	if err != nil {
		return err
	}
	g := r.Gateway
	fmt.Printf("alias=%s provider=%s model=%s vectors=%d dims=%d tokens=%d cost_usd=%.8f latency=%dms request=%s\n",
		alias, g.Provider, r.Model, len(r.Vectors), len(r.Vectors[0]), r.Usage.PromptTokens, r.Usage.CostUSD, g.LatencyMS, g.RequestID)
	for i, v := range r.Vectors {
		var n float64
		for _, x := range v {
			n += float64(x) * float64(x)
		}
		fmt.Printf("  [%d] norm=%.4f  %q\n", i, math.Sqrt(n), texts[i])
	}
	for i := range r.Vectors {
		for j := i + 1; j < len(r.Vectors); j++ {
			var dot float64
			for k := range r.Vectors[i] {
				dot += float64(r.Vectors[i][k]) * float64(r.Vectors[j][k])
			}
			fmt.Printf("  cosine[%d,%d] = %.3f\n", i, j, dot)
		}
	}
	return nil
}

// runViaGateway sends the request through the Go client to a running gateway.
func runViaGateway(url, alias, prompt string, maxTokens, repeat int, stream bool) error {
	c := client.New(url, client.WithCaller("llmprobe"))
	ids, err := c.Models(context.Background())
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "gateway aliases: %s\n", strings.Join(ids, ", "))
	zero := 0.0
	for i := 1; i <= repeat; i++ {
		req := client.Request{Model: alias, MaxTokens: maxTokens, Temperature: &zero, Purpose: "gateway-demo",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: prompt}}}
		var r *client.Response
		if stream {
			r, err = client.Collect(c.ChatStream(context.Background(), req))
		} else {
			r, err = c.Chat(context.Background(), req)
		}
		if err != nil {
			return fmt.Errorf("call %d: %w", i, err)
		}
		g := r.Gateway
		fmt.Printf("call %d: stream=%-5v cached=%-5v attempts=%d provider=%s tokens=%d/%d cost_usd=%.8f latency=%dms ttft=%dms req=%s\n",
			i, stream, g.Cached, g.Attempts, g.Provider, r.Usage.PromptTokens, r.Usage.CompletionTokens, r.Usage.CostUSD,
			g.LatencyMS, g.Meta.TTFTMS, g.RequestID)
		if i == 1 {
			fmt.Printf("answer: %s\n", r.Content)
		}
	}
	return nil
}

// runConfigured builds the router from a gateway YAML file and sends the same
// temperature-0 request repeat times, printing one line per call.
func runConfigured(path, alias, prompt string, maxTokens, repeat int) error {
	f, err := gwconfig.Load(path)
	if err != nil {
		return err
	}
	var ledger llm.Ledger
	if lp := os.Getenv("LLM_USAGE_LOG"); lp != "" {
		fl, err := llm.NewFileLedger(lp)
		if err != nil {
			return err
		}
		defer func() { _ = fl.Close() }()
		ledger = fl
	}
	b, err := gwconfig.Build(f, os.Getenv, ledger)
	if err != nil {
		return err
	}
	for _, w := range b.Skipped {
		fmt.Fprintln(os.Stderr, "warning:", w)
	}
	fmt.Fprintf(os.Stderr, "aliases: %s\n", strings.Join(b.Aliases, ", "))
	zero := 0.0
	var total float64
	for i := 1; i <= repeat; i++ {
		res, err := b.Router.Chat(context.Background(), llm.ChatRequest{Model: alias, MaxTokens: maxTokens, Temperature: &zero,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: prompt}},
			Metadata: map[string]string{"caller": "llmprobe", "purpose": "config-demo"}})
		if err != nil {
			return fmt.Errorf("call %d: %w", i, err)
		}
		total += res.Usage.CostUSD
		fmt.Printf("call %d: cached=%-5v attempts=%d provider=%s model=%s tokens=%d/%d cost_usd=%.8f latency=%dms\n",
			i, res.Info.Cached, res.Info.Attempts, res.Info.Provider, res.Info.Model,
			res.Usage.PromptTokens, res.Usage.CompletionTokens, res.Usage.CostUSD, res.Info.LatencyMS)
		if i == 1 {
			fmt.Printf("answer: %s\n", res.Content)
		}
	}
	if b.Cache != nil {
		st := b.Cache.Stats()
		fmt.Printf("cache: hits=%d misses=%d entries=%d  total cost this run: $%.8f\n", st.Hits, st.Misses, b.Cache.Len(), total)
	}
	return nil
}

// runRouted sends one request through the router whose primary uses an invalid
// key (HTTP 401) and whose fallback is the real endpoint.
func runRouted(cfg openai.Config, model string, price llm.Price, ledger llm.Ledger, prompt string, maxTokens int, timeout time.Duration) error {
	bad := cfg
	bad.Name, bad.APIKey = cfg.Name+"-broken", "invalid-key-for-fallback-demo"
	r := router.New(router.Config{
		Aliases: map[string][]router.Target{"smart": {
			{Provider: openai.New(bad), Model: model, Price: price},
			{Provider: openai.New(cfg), Model: model, Price: price},
		}},
		Ledger: ledger,
	})
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := r.Chat(ctx, llm.ChatRequest{Model: "smart", MaxTokens: maxTokens,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: prompt}},
		Metadata: map[string]string{"caller": "llmprobe", "purpose": "fallback-demo"}})
	if err != nil {
		return err
	}
	out, _ := json.MarshalIndent(map[string]any{"answer": res.Content, "usage": res.Usage, "gateway": res.Info}, "", "  ")
	fmt.Println(string(out))
	return nil
}

func envFloat(k string) float64 {
	v, _ := strconv.ParseFloat(os.Getenv(k), 64)
	return v
}

// loadEnv reads KEY=VALUE lines without overriding variables already set.
// Values are never printed.
func loadEnv(path string) error {
	f, err := os.Open(path) //nolint:gosec // path is a CLI flag chosen by the operator
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(strings.TrimPrefix(k, "export "))
		v = strings.TrimSpace(v)
		if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		v = strings.Trim(v, `"'`)
		if _, set := os.LookupEnv(k); !set && v != "" {
			_ = os.Setenv(k, v)
		}
	}
	return sc.Err()
}
