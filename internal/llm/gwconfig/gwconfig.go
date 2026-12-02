// Package gwconfig loads the gateway routing file (config/gateway*.yaml) and
// builds the router from it. The file holds no secrets: providers name the
// environment variables that hold their key and, optionally, base URL.
package gwconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/cache"
	"unipd-voice-assistant/internal/llm/ollama"
	"unipd-voice-assistant/internal/llm/openai"
	"unipd-voice-assistant/internal/llm/router"
)

const (
	KindOpenAICompatible = "openai_compatible" // Authorization: Bearer
	KindAzureOpenAI      = "azure_openai"      // api-key header (Azure OpenAI / AI Foundry)
	KindAnthropic        = "anthropic"         // not implemented yet
	KindOllama           = "ollama"            // not implemented yet
)

type File struct {
	Providers []Provider       `yaml:"providers"`
	Models    map[string]Model `yaml:"models"`
	Retry     Retry            `yaml:"retry"`
	Breaker   Breaker          `yaml:"breaker"`
	Cache     Cache            `yaml:"cache"`
}

type Provider struct {
	Name            string        `yaml:"name"`
	Kind            string        `yaml:"kind"`
	BaseURL         string        `yaml:"base_url"`     // literal, non-secret
	BaseURLEnv      string        `yaml:"base_url_env"` // overrides base_url when the variable is set
	APIKeyEnv       string        `yaml:"api_key_env"`
	APIVersion      string        `yaml:"api_version"`
	OmitTemperature bool          `yaml:"omit_temperature"` // GPT-5 family accepts only the default
	LegacyMaxTokens bool          `yaml:"legacy_max_tokens"`
	Timeout         time.Duration `yaml:"timeout"` // per HTTP call, default 120s
}

const (
	TypeChat      = "chat" // default
	TypeEmbedding = "embedding"
)

type Model struct {
	// Type is "chat" (default) or "embedding".
	Type  string   `yaml:"type"`
	Chain []Target `yaml:"chain"` // first is primary, the rest are fallbacks in order
	// Dimensions is the vector size of an embedding alias. It is required there
	// and enforced on every response: the vector column has a fixed size.
	Dimensions int `yaml:"dimensions"`
}

type Target struct {
	Provider      string  `yaml:"provider"`
	Model         string  `yaml:"model"`    // concrete model or deployment name
	PriceIn       float64 `yaml:"price_in"` // USD per 1M tokens
	PriceOut      float64 `yaml:"price_out"`
	PriceCachedIn float64 `yaml:"price_cached_in"`
}

type Retry struct {
	MaxAttempts   int           `yaml:"max_attempts"`
	BaseDelay     time.Duration `yaml:"base_delay"`
	MaxDelay      time.Duration `yaml:"max_delay"`
	MaxRetryAfter time.Duration `yaml:"max_retry_after"`
}

type Breaker struct {
	Threshold int           `yaml:"threshold"`
	OpenFor   time.Duration `yaml:"open_for"`
}

type Cache struct {
	Enabled    bool          `yaml:"enabled"`
	MaxEntries int           `yaml:"max_entries"`
	TTL        time.Duration `yaml:"ttl"`
}

// Parse decodes and validates a config file. Unknown keys are errors so a
// typo such as "pirce_in" cannot silently make every call free.
func Parse(data []byte) (*File, error) {
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("gateway config: %w", err)
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

func Load(path string) (*File, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path comes from operator config (GATEWAY_CONFIG_FILE)
	if err != nil {
		return nil, fmt.Errorf("gateway config: %w", err)
	}
	return Parse(data)
}

// Validate collects every problem so they can be fixed in one pass.
func (f *File) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	known := map[string]bool{}
	kinds := map[string]string{}
	for i, p := range f.Providers {
		switch {
		case p.Name == "":
			add("providers[%d]: name is required", i)
		case known[p.Name]:
			add("providers: duplicate name %q", p.Name)
		}
		known[p.Name] = true
		kinds[p.Name] = p.Kind
		switch p.Kind {
		case KindOpenAICompatible, KindAzureOpenAI, KindAnthropic, KindOllama:
		default:
			add("provider %q: unknown kind %q", p.Name, p.Kind)
		}
		if p.Timeout < 0 {
			add("provider %q: negative timeout", p.Name)
		}
	}
	if len(f.Models) == 0 {
		add("models: at least one alias is required")
	}
	aliases := make([]string, 0, len(f.Models))
	for a := range f.Models {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)
	for _, a := range aliases {
		m := f.Models[a]
		switch m.Type {
		case "", TypeChat:
			if m.Dimensions != 0 {
				add("models.%s: dimensions only applies to type: embedding", a)
			}
		case TypeEmbedding:
			if m.Dimensions <= 0 {
				add("models.%s: an embedding alias needs dimensions > 0 (bge-m3 is 1024)", a)
			}
		default:
			add("models.%s: unknown type %q (chat or embedding)", a, m.Type)
		}
		if len(m.Chain) == 0 {
			add("models.%s: empty chain", a)
		}
		if m.Type == TypeEmbedding {
			// Vectors from different models are not comparable, and chunks store a
			// single embedding_model: a fallback to another model would silently
			// poison the index. Every provider of the alias must declare the same one.
			seen := map[string]bool{}
			var models []string
			for _, t := range m.Chain {
				if t.Model != "" && !seen[t.Model] {
					seen[t.Model] = true
					models = append(models, fmt.Sprintf("%q", t.Model))
				}
			}
			if len(models) > 1 {
				add("models.%s: all providers of an embedding alias must use the same model, found %s", a, strings.Join(models, ", "))
			}
		}
		for i, t := range m.Chain {
			if !known[t.Provider] {
				add("models.%s.chain[%d]: unknown provider %q", a, i, t.Provider)
			}
			if t.Model == "" {
				add("models.%s.chain[%d]: model is required", a, i)
			}
			if m.Type == TypeEmbedding && kinds[t.Provider] != "" && kinds[t.Provider] != KindOllama {
				add("models.%s.chain[%d]: provider %q (kind %s) cannot serve embeddings yet", a, i, t.Provider, kinds[t.Provider])
			}
			if t.PriceIn < 0 || t.PriceOut < 0 || t.PriceCachedIn < 0 {
				add("models.%s.chain[%d]: negative price", a, i)
			}
		}
	}
	r := f.Retry
	if r.MaxAttempts < 0 || r.BaseDelay < 0 || r.MaxDelay < 0 || r.MaxRetryAfter < 0 {
		add("retry: values must not be negative")
	}
	if r.MaxDelay > 0 && r.BaseDelay > r.MaxDelay {
		add("retry: base_delay %v exceeds max_delay %v", r.BaseDelay, r.MaxDelay)
	}
	if f.Breaker.Threshold < 0 || f.Breaker.OpenFor < 0 {
		add("breaker: values must not be negative")
	}
	if f.Cache.MaxEntries < 0 || f.Cache.TTL < 0 {
		add("cache: values must not be negative")
	}
	return errors.Join(errs...)
}

// Built is the result of Build.
type Built struct {
	Router *router.Router
	Cache  *cache.LRU // nil when caching is disabled
	// Skipped explains each provider that was left out (missing key, kind not
	// implemented yet). Log these at startup.
	Skipped []string
	// Aliases lists every alias that can be served (chat and embedding), sorted.
	Aliases []string
	// EmbeddingAliases is the subset of Aliases that serve /v1/embeddings.
	EmbeddingAliases []string
}

// capability is what one configured provider can do on this machine.
type capability struct {
	chat              llm.Provider
	embedder          llm.Embedder
	chatWhy, embedWhy string // why not, for error messages
}

// Build creates the providers and the router. getenv is os.Getenv in
// production. A provider that cannot be created (missing key, kind not
// implemented yet) is skipped and removed from every chain; an alias left with
// no usable provider is an error, because serving it would be impossible.
func Build(f *File, getenv func(string) string, ledger llm.Ledger) (*Built, error) {
	out := &Built{}
	caps := map[string]capability{}
	for _, p := range f.Providers {
		c := buildProvider(p, getenv)
		caps[p.Name] = c
		if c.chat == nil && c.embedder == nil {
			out.Skipped = append(out.Skipped, fmt.Sprintf("provider %q skipped: %s", p.Name, c.chatWhy))
		}
	}

	chat := map[string][]router.Target{}
	embed := map[string]router.EmbedChain{}
	var errs []error
	for name, m := range f.Models {
		isEmbed := m.Type == TypeEmbedding
		var dropped []string
		var targets []router.Target
		var etargets []router.EmbedTarget
		for _, t := range m.Chain {
			c := caps[t.Provider]
			price := llm.Price{In: t.PriceIn, Out: t.PriceOut, CachedIn: t.PriceCachedIn}
			switch {
			case isEmbed && c.embedder != nil:
				etargets = append(etargets, router.EmbedTarget{Embedder: c.embedder, Model: t.Model, Price: price})
			case !isEmbed && c.chat != nil:
				targets = append(targets, router.Target{Provider: c.chat, Model: t.Model, Price: price})
			case isEmbed:
				dropped = append(dropped, fmt.Sprintf("%s (%s)", t.Provider, c.embedWhy))
			default:
				dropped = append(dropped, fmt.Sprintf("%s (%s)", t.Provider, c.chatWhy))
			}
		}
		if len(targets)+len(etargets) == 0 {
			errs = append(errs, fmt.Errorf("alias %q has no usable provider: %s", name, strings.Join(dropped, "; ")))
			continue
		}
		out.Aliases = append(out.Aliases, name)
		if isEmbed {
			embed[name] = router.EmbedChain{Targets: etargets, Dimensions: m.Dimensions}
			out.EmbeddingAliases = append(out.EmbeddingAliases, name)
		} else {
			chat[name] = targets
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	sort.Strings(out.Aliases)
	sort.Strings(out.EmbeddingAliases)
	sort.Strings(out.Skipped)

	cfg := router.Config{
		Aliases:    chat,
		Embeddings: embed,
		Retry:      router.RetryPolicy{MaxAttempts: f.Retry.MaxAttempts, BaseDelay: f.Retry.BaseDelay, MaxDelay: f.Retry.MaxDelay, MaxRetryAfter: f.Retry.MaxRetryAfter},
		Breaker:    router.BreakerConfig{Threshold: f.Breaker.Threshold, OpenFor: f.Breaker.OpenFor},
		Ledger:     ledger,
	}
	if f.Cache.Enabled {
		max, ttl := f.Cache.MaxEntries, f.Cache.TTL
		if max == 0 {
			max = 5000
		}
		if ttl == 0 {
			ttl = 24 * time.Hour
		}
		out.Cache = cache.New(max, ttl, nil)
		cfg.Cache = out.Cache
	}
	out.Router = router.New(cfg)
	return out, nil
}

func buildProvider(p Provider, getenv func(string) string) capability {
	none := func(why string) capability { return capability{chatWhy: why, embedWhy: why} }
	if p.Kind == KindAnthropic {
		return none("kind anthropic is not implemented yet")
	}
	var key string
	if p.APIKeyEnv != "" {
		key = getenv(p.APIKeyEnv)
		if key == "" {
			return none("environment variable " + p.APIKeyEnv + " is empty")
		}
	}
	base := p.BaseURL
	if p.BaseURLEnv != "" {
		if v := getenv(p.BaseURLEnv); v != "" {
			base = v
		}
	}
	if base == "" {
		return none("no base URL (set base_url or the " + p.BaseURLEnv + " variable)")
	}
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	hc := &http.Client{Timeout: timeout}
	if p.Kind == KindOllama {
		o := ollama.New(ollama.Config{Name: p.Name, BaseURL: base, HTTPClient: hc})
		return capability{embedder: o, chatWhy: "kind ollama does not support chat yet"}
	}
	c := openai.New(openai.Config{
		Name: p.Name, BaseURL: base, APIKey: key,
		AzureKeyHeader:  p.Kind == KindAzureOpenAI,
		APIVersion:      p.APIVersion,
		OmitTemperature: p.OmitTemperature,
		LegacyMaxTokens: p.LegacyMaxTokens,
		HTTPClient:      hc,
	})
	return capability{chat: c, embedWhy: "kind " + p.Kind + " does not support embeddings yet"}
}
