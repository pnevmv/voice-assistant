package llm

import "math"

// Price is USD per 1M tokens, taken from the gateway config. CachedIn is the
// price of cached prompt tokens; zero means "same as In".
type Price struct {
	In       float64 `yaml:"price_in"`
	Out      float64 `yaml:"price_out"`
	CachedIn float64 `yaml:"price_cached_in"`
}

// Cost returns the USD cost of u. Cached prompt tokens are billed at CachedIn
// (when set) and the rest of the prompt at In; completion tokens (reasoning
// tokens included) at Out.
func (p Price) Cost(u Usage) float64 {
	cached := u.CachedPromptTokens
	if cached > u.PromptTokens {
		cached = u.PromptTokens
	}
	cachedPrice := p.CachedIn
	if cachedPrice == 0 {
		cachedPrice = p.In
	}
	const perMillion = 1e6
	usd := (float64(u.PromptTokens-cached)*p.In +
		float64(cached)*cachedPrice +
		float64(u.CompletionTokens)*p.Out) / perMillion
	return math.Round(usd*1e10) / 1e10 // drop float noise; 1e-10 USD is far below any real cost
}
