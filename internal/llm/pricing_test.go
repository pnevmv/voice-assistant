package llm

import (
	"math"
	"testing"
)

func TestPriceCost(t *testing.T) {
	tests := []struct {
		name  string
		price Price
		usage Usage
		want  float64
	}{
		{"plain", Price{In: 1, Out: 4}, Usage{PromptTokens: 1_000_000, CompletionTokens: 500_000}, 3},
		{"cached discount", Price{In: 1, Out: 4, CachedIn: 0.1}, Usage{PromptTokens: 1_000_000, CachedPromptTokens: 400_000}, 0.64},
		{"cached price unset = full price", Price{In: 1, Out: 4}, Usage{PromptTokens: 1_000_000, CachedPromptTokens: 400_000}, 1},
		{"reasoning is part of completion", Price{Out: 4}, Usage{CompletionTokens: 300_000, ReasoningTokens: 250_000}, 1.2},
		{"cached cannot exceed prompt", Price{In: 1, CachedIn: 0.5}, Usage{PromptTokens: 100, CachedPromptTokens: 900}, 0.00005},
		{"no float noise", Price{In: 0.2, Out: 1.25}, Usage{PromptTokens: 19, CompletionTokens: 48}, 0.0000638},
		{"zero price", Price{}, Usage{PromptTokens: 5, CompletionTokens: 5}, 0},
	}
	for _, tt := range tests {
		if got := tt.price.Cost(tt.usage); math.Abs(got-tt.want) > 1e-12 {
			t.Errorf("%s: cost = %v, want %v", tt.name, got, tt.want)
		}
	}
}
