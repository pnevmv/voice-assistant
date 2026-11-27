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

type Model struct {
	Chain []Target `yaml:"chain"` // first is primary, the rest are fallbacks in order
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
	for i, p := range f.Providers {
		switch {
		case p.Name == "":
			add("providers[%d]: name is required", i)
		case known[p.Name]:
			add("providers: duplicate name %q", p.Name)
		}
		known[p.Name] = true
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
		if len(m.Chain) == 0 {
			add("models.%s: empty chain", a)
		}
		for i, t := range m.Chain {
			if !known[t.Provider] {
				add("models.%s.chain[%d]: unknown provider %q", a, i, t.Provider)
			}
			if t.Model == "" {
				add("models.%s.chain[%d]: model is required", a, i)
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
	// Aliases lists the aliases that can be served, sorted.
	Aliases []string
}

// Build creates the providers and the router. getenv is os.Getenv in
// production. Providers that cannot be created are skipped and removed from
// every chain; an alias whose chain becomes empty is an error, because
// serving it would be impossible.
func Build(f *File, getenv func(string) string, ledger llm.Ledger) (*Built, error) {
	out := &Built{}
	providers := map[string]llm.Provider{}
	skipReason := map[string]string{}
	for _, p := range f.Providers {
		prov, why := buildProvider(p, getenv)
		if prov == nil {
			skipReason[p.Name] = why
			out.Skipped = append(out.Skipped, fmt.Sprintf("provider %q skipped: %s", p.Name, why))
			continue
		}
		providers[p.Name] = prov
	}

	aliases := map[string][]router.Target{}
	var errs []error
	for name, m := range f.Models {
		var chain []router.Target
		var dropped []string
		for _, t := range m.Chain {
			prov, ok := providers[t.Provider]
			if !ok {
				dropped = append(dropped, fmt.Sprintf("%s (%s)", t.Provider, skipReason[t.Provider]))
				continue
			}
			chain = append(chain, router.Target{Provider: prov, Model: t.Model,
				Price: llm.Price{In: t.PriceIn, Out: t.PriceOut, CachedIn: t.PriceCachedIn}})
		}
		if len(chain) == 0 {
			errs = append(errs, fmt.Errorf("alias %q has no usable provider: %s", name, strings.Join(dropped, "; ")))
			continue
		}
		aliases[name] = chain
		out.Aliases = append(out.Aliases, name)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	sort.Strings(out.Aliases)
	sort.Strings(out.Skipped)

	cfg := router.Config{
		Aliases: aliases,
		Retry:   router.RetryPolicy{MaxAttempts: f.Retry.MaxAttempts, BaseDelay: f.Retry.BaseDelay, MaxDelay: f.Retry.MaxDelay, MaxRetryAfter: f.Retry.MaxRetryAfter},
		Breaker: router.BreakerConfig{Threshold: f.Breaker.Threshold, OpenFor: f.Breaker.OpenFor},
		Ledger:  ledger,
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

func buildProvider(p Provider, getenv func(string) string) (llm.Provider, string) {
	switch p.Kind {
	case KindAnthropic, KindOllama:
		return nil, "kind " + p.Kind + " is not implemented yet"
	}
	var key string
	if p.APIKeyEnv != "" {
		key = getenv(p.APIKeyEnv)
		if key == "" {
			return nil, "environment variable " + p.APIKeyEnv + " is empty"
		}
	}
	base := p.BaseURL
	if p.BaseURLEnv != "" {
		if v := getenv(p.BaseURLEnv); v != "" {
			base = v
		}
	}
	if base == "" {
		return nil, "no base URL (set base_url or the " + p.BaseURLEnv + " variable)"
	}
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	return openai.New(openai.Config{
		Name: p.Name, BaseURL: base, APIKey: key,
		AzureKeyHeader:  p.Kind == KindAzureOpenAI,
		APIVersion:      p.APIVersion,
		OmitTemperature: p.OmitTemperature,
		LegacyMaxTokens: p.LegacyMaxTokens,
		HTTPClient:      &http.Client{Timeout: timeout},
	}), ""
}
