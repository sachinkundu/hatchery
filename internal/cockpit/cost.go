package cockpit

import (
	"fmt"
	"math"
	"strings"

	"hatchery/internal/models"
	"hatchery/internal/trajectory"
)

const tokensPerMillion = 1_000_000.0

// EstimateStepCostUSD estimates the USD cost of a single model step using cfg.Catalog pricing
// (falling back to models.DefaultConfig when cfg.Catalog is empty). Unlisted models safely
// return 0, and negative token counts are clamped to 0.
func EstimateStepCostUSD(cfg models.Config, modelID string, usage trajectory.TokenUsage) float64 {
	if len(cfg.Catalog) == 0 {
		cfg = models.DefaultConfig()
	}
	pricing, ok := models.PricingForModel(cfg, modelID)
	if !ok {
		return 0
	}

	input := float64(max(usage.InputTokens, 0))
	output := float64(max(usage.OutputTokens, 0))
	thinking := float64(max(usage.ThinkingTokens, 0))
	cacheRead := float64(max(usage.CacheReadTokens, 0))

	cost := (input*pricing.Input +
		output*pricing.Output +
		thinking*pricing.Thinking +
		cacheRead*pricing.CacheRead) / tokensPerMillion
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		return 0
	}
	return cost
}

// SumStepCostsUSD sums positive, finite step costs in USD.
func SumStepCostsUSD(costs ...float64) float64 {
	var total float64
	for _, c := range costs {
		if math.IsNaN(c) || math.IsInf(c, 0) || c <= 0 {
			continue
		}
		total += c
	}
	return total
}

// FormatTokensCompact formats a token count for the Cockpit overview strip
// (e.g. 142400 -> "142K TOK", 950 -> "950 TOK", 1500000 -> "1.5M TOK", 0 -> "0 TOK").
func FormatTokensCompact(tokens int) string {
	if tokens <= 0 {
		return "0 TOK"
	}
	if tokens < 1_000 {
		return fmt.Sprintf("%d TOK", tokens)
	}
	if tokens < 10_000 {
		k := float64(tokens) / 1_000.0
		formatted := strings.TrimSuffix(fmt.Sprintf("%.1f", k), ".0")
		return formatted + "K TOK"
	}
	if tokens < 999_500 {
		return fmt.Sprintf("%dK TOK", int(math.Round(float64(tokens)/1_000.0)))
	}
	m := float64(tokens) / 1_000_000.0
	formatted := strings.TrimSuffix(fmt.Sprintf("%.1f", m), ".0")
	return formatted + "M TOK"
}
