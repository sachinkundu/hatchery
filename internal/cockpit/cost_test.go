package cockpit

import (
	"math"
	"testing"

	"hatchery/internal/models"
	"hatchery/internal/trajectory"
)

func TestEstimateStepCostUSD(t *testing.T) {
	defaultCfg := models.DefaultConfig()
	usage := trajectory.TokenUsage{
		InputTokens:     100_000,
		OutputTokens:    20_000,
		ThinkingTokens:  10_000,
		CacheReadTokens: 200_000,
		TotalTokens:     130_000,
	}

	tests := []struct {
		name    string
		cfg     models.Config
		modelID string
		usage   trajectory.TokenUsage
		want    float64
	}{
		{
			name:    "gemini 4 carbon canonical",
			cfg:     defaultCfg,
			modelID: "ultra/gemini-4-carbon-high",
			usage:   usage,
			// (100k*1.25 + 20k*10.00 + 10k*10.00 + 200k*0.31) / 1M = 0.125 + 0.20 + 0.10 + 0.062 = 0.487
			want: 0.487,
		},
		{
			name:    "gemini 4 neon unqualified legacy ID",
			cfg:     defaultCfg,
			modelID: "gemini-4-neon-high",
			usage:   usage,
			// (100k*0.50 + 20k*3.00 + 10k*3.00 + 200k*0.125) / 1M = 0.05 + 0.06 + 0.03 + 0.025 = 0.165
			want: 0.165,
		},
		{
			name:    "claude opus 5.5",
			cfg:     defaultCfg,
			modelID: "ultra/claude-opus-5-5-high",
			usage:   usage,
			// (100k*15 + 20k*75 + 10k*75 + 200k*1.5) / 1M = 1.5 + 1.5 + 0.75 + 0.30 = 4.05
			want: 4.05,
		},
		{
			name:    "claude sonnet 5.5",
			cfg:     defaultCfg,
			modelID: "ultra/claude-sonnet-5-5-high",
			usage:   usage,
			// (100k*3 + 20k*15 + 10k*15 + 200k*0.30) / 1M = 0.30 + 0.30 + 0.15 + 0.06 = 0.81
			want: 0.81,
		},
		{
			name:    "melious glm-5.3 canonical",
			cfg:     defaultCfg,
			modelID: "melious/glm-5.3",
			usage:   usage,
			// (100k*1.08 + 20k*3.24 + 10k*3.24 + 200k*0.22) / 1M = 0.108 + 0.0648 + 0.0324 + 0.044 = 0.2492
			want: 0.2492,
		},
		{
			name:    "melious glm-5.3 bare slug",
			cfg:     defaultCfg,
			modelID: "glm-5.3",
			usage:   usage,
			want:    0.2492,
		},
		{
			name:    "melious glm-5.3-flash vision",
			cfg:     defaultCfg,
			modelID: "melious/glm-5.3-flash",
			usage:   usage,
			// (100k*0.11 + 20k*0.43 + 10k*0.43 + 200k*0.02) / 1M = 0.011 + 0.0086 + 0.0043 + 0.004 = 0.0279
			want: 0.0279,
		},
		{
			name:    "empty config falls back to DefaultConfig",
			cfg:     models.Config{},
			modelID: "melious/glm-5.3-flash",
			usage:   usage,
			want:    0.0279,
		},
		{
			name:    "unlisted model returns 0 safely",
			cfg:     defaultCfg,
			modelID: "melious/unknown-model",
			usage:   usage,
			want:    0,
		},
		{
			name:    "empty model returns 0 safely",
			cfg:     defaultCfg,
			modelID: "",
			usage:   usage,
			want:    0,
		},
		{
			name:    "negative tokens clamped to 0",
			cfg:     defaultCfg,
			modelID: "ultra/gemini-4-carbon-high",
			usage: trajectory.TokenUsage{
				InputTokens:     -50_000,
				OutputTokens:    10_000,
				ThinkingTokens:  -1_000,
				CacheReadTokens: -20_000,
			},
			// Only 10k output * $10 / 1M = 0.10
			want: 0.10,
		},
		{
			name: "custom catalog pricing respected",
			cfg: models.Config{
				Catalog: map[string]models.ModelSpec{
					"custom/test-model": {
						Pricing: models.PricingUSDPer1M{Input: 2.0, Output: 4.0, Thinking: 6.0, CacheRead: 0.5},
					},
				},
			},
			modelID: "custom/test-model",
			usage: trajectory.TokenUsage{
				InputTokens:     500_000,
				OutputTokens:    250_000,
				ThinkingTokens:  500_000,
				CacheReadTokens: 1_000_000,
			},
			// 1.0 + 1.0 + 3.0 + 0.5 = 5.5
			want: 5.5,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := EstimateStepCostUSD(tc.cfg, tc.modelID, tc.usage)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("EstimateStepCostUSD(%q) = %.9f, want %.9f", tc.modelID, got, tc.want)
			}
		})
	}
}

func TestSumStepCostsUSD(t *testing.T) {
	if got := SumStepCostsUSD(); got != 0 {
		t.Fatalf("SumStepCostsUSD() = %v, want 0", got)
	}
	got := SumStepCostsUSD(0.12, 0.2492, -0.5, math.NaN(), math.Inf(1), 0.0108)
	want := 0.38
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("SumStepCostsUSD = %.9f, want %.9f", got, want)
	}
}

func TestFormatTokensCompact(t *testing.T) {
	tests := []struct {
		tokens int
		want   string
	}{
		{tokens: -42, want: "0 TOK"},
		{tokens: 0, want: "0 TOK"},
		{tokens: 1, want: "1 TOK"},
		{tokens: 950, want: "950 TOK"},
		{tokens: 999, want: "999 TOK"},
		{tokens: 1_000, want: "1K TOK"},
		{tokens: 1_500, want: "1.5K TOK"},
		{tokens: 9_999, want: "10K TOK"},
		{tokens: 10_000, want: "10K TOK"},
		{tokens: 142_400, want: "142K TOK"},
		{tokens: 999_499, want: "999K TOK"},
		{tokens: 999_500, want: "1M TOK"},
		{tokens: 1_000_000, want: "1M TOK"},
		{tokens: 1_500_000, want: "1.5M TOK"},
		{tokens: 2_340_000, want: "2.3M TOK"},
	}

	for _, tc := range tests {
		if got := FormatTokensCompact(tc.tokens); got != tc.want {
			t.Errorf("FormatTokensCompact(%d) = %q, want %q", tc.tokens, got, tc.want)
		}
	}
}
