package gwconfig_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/gwconfig"
)

const valid = `
providers:
  - { name: azure, kind: azure_openai, base_url_env: AZ_URL, api_key_env: AZ_KEY, omit_temperature: true, timeout: 45s }
  - { name: oai, kind: openai_compatible, base_url: "https://api.example/v1", api_key_env: OAI_KEY }
  - { name: anth, kind: anthropic, api_key_env: ANTH_KEY }
models:
  smart:
    chain:
      - { provider: anth,  model: big,  price_in: 3, price_out: 15 }
      - { provider: azure, model: dep,  price_in: 0.2, price_out: 1.25, price_cached_in: 0.02 }
  fast:
    chain:
      - { provider: oai, model: small }
retry: { max_attempts: 4, base_delay: 200ms, max_delay: 2s, max_retry_after: 7s }
breaker: { threshold: 2, open_for: 10s }
cache: { enabled: true, max_entries: 10, ttl: 1h }
`

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseValid(t *testing.T) {
	f, err := gwconfig.Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if f.Retry.MaxAttempts != 4 || f.Retry.BaseDelay != 200*time.Millisecond || f.Retry.MaxRetryAfter != 7*time.Second ||
		f.Breaker.OpenFor != 10*time.Second || f.Cache.TTL != time.Hour || f.Providers[0].Timeout != 45*time.Second {
		t.Errorf("durations/numbers not parsed: %+v", f)
	}
	tg := f.Models["smart"].Chain[1]
	if tg.PriceIn != 0.2 || tg.PriceOut != 1.25 || tg.PriceCachedIn != 0.02 || !f.Providers[0].OmitTemperature {
		t.Errorf("target = %+v", tg)
	}
}

func TestParseRejectsProblems(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"typo in key", "providers: []\nmodels: {a: {chain: [{provider: x, model: m, pirce_in: 1}]}}", "pirce_in"},
		{"unknown kind", "providers: [{name: a, kind: weird}]\nmodels: {s: {chain: [{provider: a, model: m}]}}", `unknown kind "weird"`},
		{"unknown provider ref", "providers: [{name: a, kind: ollama}]\nmodels: {s: {chain: [{provider: zzz, model: m}]}}", `unknown provider "zzz"`},
		{"empty chain", "providers: [{name: a, kind: ollama}]\nmodels: {s: {chain: []}}", "empty chain"},
		{"no models", "providers: [{name: a, kind: ollama}]", "at least one alias"},
		{"duplicate provider", "providers: [{name: a, kind: ollama}, {name: a, kind: ollama}]\nmodels: {s: {chain: [{provider: a, model: m}]}}", "duplicate name"},
		{"negative price", "providers: [{name: a, kind: ollama}]\nmodels: {s: {chain: [{provider: a, model: m, price_in: -1}]}}", "negative price"},
		{"missing model", "providers: [{name: a, kind: ollama}]\nmodels: {s: {chain: [{provider: a}]}}", "model is required"},
		{"base > max delay", "providers: [{name: a, kind: ollama}]\nmodels: {s: {chain: [{provider: a, model: m}]}}\nretry: {base_delay: 10s, max_delay: 1s}", "exceeds max_delay"},
	}
	for _, tt := range tests {
		_, err := gwconfig.Parse([]byte(tt.yaml))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want containing %q", tt.name, err, tt.want)
		}
	}
}

func TestParseReportsAllProblemsAtOnce(t *testing.T) {
	_, err := gwconfig.Parse([]byte("providers: [{name: a, kind: nope}]\nmodels: {s: {chain: [{provider: b, model: m, price_out: -2}]}}"))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"unknown kind", "unknown provider", "negative price"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestBuildAliasWithoutUsableProviderIsAnError(t *testing.T) {
	f, _ := gwconfig.Parse([]byte(valid))
	_, err := gwconfig.Build(f, env(map[string]string{"AZ_URL": "https://x/openai/v1", "AZ_KEY": "k"}), nil) // OAI_KEY unset
	if err == nil || !strings.Contains(err.Error(), `alias "fast" has no usable provider`) || !strings.Contains(err.Error(), "OAI_KEY") {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildAzureOnly(t *testing.T) {
	f, _ := gwconfig.Parse([]byte(valid))
	b, err := gwconfig.Build(f, env(map[string]string{"AZ_URL": "https://x/openai/v1", "AZ_KEY": "secret-az", "OAI_KEY": "secret-oai"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(b.Aliases, ",") != "fast,smart" {
		t.Errorf("aliases = %v", b.Aliases)
	}
	if len(b.Skipped) != 1 || !strings.Contains(b.Skipped[0], `"anth"`) || !strings.Contains(b.Skipped[0], "not implemented") {
		t.Errorf("skipped = %v", b.Skipped)
	}
	for _, s := range b.Skipped {
		if strings.Contains(s, "secret") {
			t.Errorf("a secret leaked into a startup message: %q", s)
		}
	}
	if b.Cache == nil || b.Router == nil {
		t.Error("router and cache must be built")
	}
	if _, err := b.Router.Chat(context.Background(), llm.ChatRequest{Model: "nope"}); err == nil {
		t.Error("unknown alias must fail")
	}
}

func TestBuildEmptyKeyEnvSkipsProviderAndFailsAliasThatNeedsIt(t *testing.T) {
	f, _ := gwconfig.Parse([]byte(valid))
	// AZ_KEY is empty and anth is not implemented, so "smart" has nothing left.
	_, err := gwconfig.Build(f, env(map[string]string{"AZ_URL": "https://x", "OAI_KEY": "k"}), nil)
	if err == nil || !strings.Contains(err.Error(), `alias "smart" has no usable provider`) || !strings.Contains(err.Error(), "AZ_KEY") {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildCacheDisabledAndDefaults(t *testing.T) {
	f, err := gwconfig.Parse([]byte("providers: [{name: o, kind: openai_compatible, base_url: 'http://x', api_key_env: K}]\nmodels: {s: {chain: [{provider: o, model: m}]}}"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := gwconfig.Build(f, env(map[string]string{"K": "v"}), nil)
	if err != nil || b.Cache != nil {
		t.Fatalf("err=%v cache=%v (cache must be off unless enabled)", err, b.Cache)
	}
}

func TestShippedConfigsAreValid(t *testing.T) {
	for _, p := range []string{"../../../config/gateway.example.yaml", "../../../config/gateway.local.yaml", "../../../config/gateway.extract-compare.yaml"} {
		if _, err := gwconfig.Load(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestLocalConfigBuildsWithAzureOnly(t *testing.T) {
	f, err := gwconfig.Load("../../../config/gateway.local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b, err := gwconfig.Build(f, env(map[string]string{"AZURE_OPENAI_BASE_URL": "https://x/openai/v1/responses", "AZURE_OPENAI_API_KEY": "k"}), nil)
	if err != nil || strings.Join(b.Aliases, ",") != "embed,extract,fast,smart" {
		t.Fatalf("err=%v aliases=%v", err, b.Aliases)
	}
}

func TestExampleConfigNeedsKeysForItsAliases(t *testing.T) {
	f, _ := gwconfig.Load("../../../config/gateway.example.yaml")
	_, err := gwconfig.Build(f, env(nil), nil)
	if err == nil {
		t.Fatal("the example config cannot be served with no keys at all")
	}
}

func TestEmbeddingAliasValidation(t *testing.T) {
	const head = "providers: [{name: o, kind: ollama, base_url: 'http://x'}, {name: a, kind: azure_openai, base_url: 'http://y', api_key_env: K}]\n"
	tests := []struct{ name, yaml, want string }{
		{"needs dimensions", head + "models: {e: {type: embedding, chain: [{provider: o, model: m}]}}", "needs dimensions"},
		{"dimensions on chat", head + "models: {c: {dimensions: 8, chain: [{provider: a, model: m}]}}", "only applies to type: embedding"},
		{"unknown type", head + "models: {c: {type: image, chain: [{provider: a, model: m}]}}", `unknown type "image"`},
		{"azure cannot embed yet", head + "models: {e: {type: embedding, dimensions: 8, chain: [{provider: a, model: m}]}}", "cannot serve embeddings"},
	}
	for _, tt := range tests {
		if _, err := gwconfig.Parse([]byte(tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want containing %q", tt.name, err, tt.want)
		}
	}
}

func TestBuildEmbeddingAndChatSideBySide(t *testing.T) {
	f, err := gwconfig.Parse([]byte(`
providers:
  - { name: o, kind: ollama, base_url: "http://localhost:11434" }
  - { name: a, kind: azure_openai, base_url: "http://x/openai/v1", api_key_env: K }
models:
  smart: { chain: [{ provider: a, model: dep }] }
  embed: { type: embedding, dimensions: 1024, chain: [{ provider: o, model: bge-m3 }] }
`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := gwconfig.Build(f, env(map[string]string{"K": "k"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(b.Aliases, ",") != "embed,smart" || strings.Join(b.EmbeddingAliases, ",") != "embed" || len(b.Skipped) != 0 {
		t.Errorf("aliases=%v embedding=%v skipped=%v", b.Aliases, b.EmbeddingAliases, b.Skipped)
	}
}

func TestOllamaInAChatChainIsSkippedWithAReason(t *testing.T) {
	f, err := gwconfig.Parse([]byte(`
providers:
  - { name: o, kind: ollama, base_url: "http://localhost:11434" }
models:
  fast: { chain: [{ provider: o, model: qwen2.5 }] }
`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = gwconfig.Build(f, env(nil), nil)
	if err == nil || !strings.Contains(err.Error(), "does not support chat yet") {
		t.Errorf("err = %v", err)
	}
}

func TestEmbeddingAliasWithoutBaseURLIsAnError(t *testing.T) {
	f, _ := gwconfig.Parse([]byte("providers: [{name: o, kind: ollama, base_url_env: OLLAMA_URL}]\nmodels: {e: {type: embedding, dimensions: 4, chain: [{provider: o, model: m}]}}"))
	if _, err := gwconfig.Build(f, env(nil), nil); err == nil || !strings.Contains(err.Error(), "OLLAMA_URL") {
		t.Errorf("err = %v", err)
	}
}

func TestEmbeddingChainMustUseOneModel(t *testing.T) {
	const providers = "providers: [{name: o1, kind: ollama, base_url: 'http://a'}, {name: o2, kind: ollama, base_url: 'http://b'}]\n"
	_, err := gwconfig.Parse([]byte(providers + "models: {embed: {type: embedding, dimensions: 1024, chain: [{provider: o1, model: bge-m3}, {provider: o2, model: nomic-embed-text}]}}"))
	if err == nil || !strings.Contains(err.Error(), "same model") || !strings.Contains(err.Error(), `"bge-m3"`) || !strings.Contains(err.Error(), `"nomic-embed-text"`) {
		t.Errorf("mixed models must be rejected, naming both: %v", err)
	}
	if _, err := gwconfig.Parse([]byte(providers + "models: {embed: {type: embedding, dimensions: 1024, chain: [{provider: o1, model: bge-m3}, {provider: o2, model: bge-m3}]}}")); err != nil {
		t.Errorf("the same model on two providers is fine: %v", err)
	}
	// Chat aliases may mix models freely (fallback to a different model is normal there).
	if _, err := gwconfig.Parse([]byte("providers: [{name: a, kind: azure_openai, base_url: 'http://x', api_key_env: K}, {name: b, kind: openai_compatible, base_url: 'http://y', api_key_env: K}]\nmodels: {smart: {chain: [{provider: a, model: m1}, {provider: b, model: m2}]}}")); err != nil {
		t.Errorf("chat chains may mix models: %v", err)
	}
}
