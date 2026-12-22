package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublicModelCatalog_QwenUsesAlibabaCloudDisplayProvider(t *testing.T) {
	models := PublicModelCatalogModelsForWebChat()
	var qwenPlus *PublicModelCatalogModel
	for idx := range models {
		if models[idx].Provider == "qwen" && models[idx].ModelName == "qwen3.5-plus" {
			qwenPlus = &models[idx]
			break
		}
	}

	require.NotNil(t, qwenPlus)
	require.Equal(t, "qwen", qwenPlus.Provider)
	require.Equal(t, "Alibaba Cloud", qwenPlus.ProviderName)

	providers := PublicModelCatalogProviders(models)
	var qwenProvider *PublicModelCatalogProvider
	for idx := range providers {
		if providers[idx].Key == "qwen" {
			qwenProvider = &providers[idx]
			break
		}
	}

	require.NotNil(t, qwenProvider)
	require.Equal(t, "Alibaba Cloud", qwenProvider.Name)
	require.Greater(t, qwenProvider.ModelCount, 0)
}

func TestPublicModelCatalog_IncludesClaudeSonnet5(t *testing.T) {
	models := PublicModelCatalogModelsForWebChat()
	var sonnet5 *PublicModelCatalogModel
	for idx := range models {
		if models[idx].Provider == "anthropic" && models[idx].ModelName == "claude-sonnet-5" {
			sonnet5 = &models[idx]
			break
		}
	}

	require.NotNil(t, sonnet5)
	require.Equal(t, "Claude Sonnet 5", sonnet5.DisplayName)
	require.Equal(t, "confirmed", sonnet5.PriceStatus)
	require.Equal(t, "confirmed", sonnet5.ReleaseStatus)
	require.Equal(t, "2026-06-30", sonnet5.ReleasedAt)
	require.Equal(t, 1_000_000, sonnet5.ContextWindow)
	require.Equal(t, sourceAnthropic, sonnet5.SourceURL)
	require.Equal(t, contextSourceAnthropic, sonnet5.ContextSourceURL)
	require.NotNil(t, sonnet5.Pricing.InputPerMillion)
	require.NotNil(t, sonnet5.Pricing.OutputPerMillion)
	require.NotNil(t, sonnet5.Pricing.CacheReadPerMillion)
	require.Equal(t, 2.0, *sonnet5.Pricing.InputPerMillion)
	require.Equal(t, 10.0, *sonnet5.Pricing.OutputPerMillion)
	require.Equal(t, 0.2, *sonnet5.Pricing.CacheReadPerMillion)
}

func TestPublicModelCatalog_IncludesClaude5ModelsInReleaseOrder(t *testing.T) {
	type expectation struct {
		displayName      string
		releasedAt       string
		input            float64
		cacheRead        float64
		cacheWrite5m     float64
		cacheWrite1h     float64
		output           float64
		sourceURL        string
		contextSourceURL string
	}

	expected := map[string]expectation{
		"claude-fable-5-1": {
			displayName:      "Claude Fable 5.1",
			releasedAt:       "2026-09-01",
			input:            10,
			cacheRead:        0.25,
			cacheWrite5m:     12.5,
			cacheWrite1h:     20,
			output:           50,
			sourceURL:        "https://platform.claude.com/docs/en/models/fable-5-1/overview",
			contextSourceURL: "https://platform.claude.com/docs/en/models/fable-5-1/overview",
		},
		"claude-opus-5": {
			displayName:      "Claude Opus 5",
			releasedAt:       "2026-07-24",
			input:            5,
			cacheRead:        0.5,
			output:           25,
			sourceURL:        "https://www.anthropic.com/news/claude-opus-5",
			contextSourceURL: "https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-opus-5.html",
		},
		"claude-fable-5": {
			displayName:      "Claude Fable 5",
			releasedAt:       "2026-06-09",
			input:            10,
			cacheRead:        1,
			cacheWrite5m:     12.5,
			cacheWrite1h:     20,
			output:           50,
			sourceURL:        "https://www.anthropic.com/news/claude-fable-5-mythos-5",
			contextSourceURL: "https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-fable-5.html",
		},
	}

	models := PublicModelCatalogModelsForWebChat()
	found := make(map[string]struct{}, len(expected))
	anthropicModelNames := make([]string, 0)
	for idx := range models {
		model := &models[idx]
		if model.Provider != "anthropic" {
			continue
		}
		anthropicModelNames = append(anthropicModelNames, model.ModelName)
		want, ok := expected[model.ModelName]
		if !ok {
			continue
		}

		found[model.ModelName] = struct{}{}
		require.Equal(t, "Anthropic", model.ProviderName)
		require.Equal(t, want.displayName, model.DisplayName)
		require.Equal(t, []string{"text"}, model.Modalities)
		require.ElementsMatch(t, []string{"chat", "reasoning", "vision input", "tool use", "prompt caching"}, model.Features)
		require.Equal(t, want.releasedAt, model.ReleasedAt)
		require.Equal(t, "confirmed", model.ReleaseStatus)
		require.Equal(t, "2026-12-22", model.UpdatedAt)
		require.Equal(t, 1_000_000, model.ContextWindow)
		require.Equal(t, want.sourceURL, model.SourceURL)
		require.Equal(t, want.contextSourceURL, model.ContextSourceURL)
		require.Equal(t, "confirmed", model.PriceStatus)
		require.NotNil(t, model.Pricing.InputPerMillion)
		require.NotNil(t, model.Pricing.CacheReadPerMillion)
		require.NotNil(t, model.Pricing.OutputPerMillion)
		require.Equal(t, want.input, *model.Pricing.InputPerMillion)
		require.Equal(t, want.cacheRead, *model.Pricing.CacheReadPerMillion)
		require.Equal(t, want.output, *model.Pricing.OutputPerMillion)
		if want.cacheWrite5m > 0 || want.cacheWrite1h > 0 {
			priceLines := make(map[string]PublicModelCatalogPriceLine, len(model.Pricing.PriceLines))
			for _, line := range model.Pricing.PriceLines {
				priceLines[line.Label] = line
			}
			require.Equal(t, PublicModelCatalogPriceLine{Label: "5m cache write", Amount: want.cacheWrite5m, Unit: "1M tokens"}, priceLines["5m cache write"])
			require.Equal(t, PublicModelCatalogPriceLine{Label: "1h cache write", Amount: want.cacheWrite1h, Unit: "1M tokens"}, priceLines["1h cache write"])
		}
	}

	require.Len(t, found, len(expected))
	require.GreaterOrEqual(t, len(anthropicModelNames), 7)
	require.Equal(t, []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-1", "claude-opus-5"}, anthropicModelNames[:7])
}

func TestPublicModelCatalog_IncludesGPT56VariantsInReleaseOrder(t *testing.T) {
	type expectation struct {
		displayName string
		input       float64
		cacheRead   float64
		output      float64
	}

	expected := map[string]expectation{
		"gpt-5.6-sol":   {displayName: "GPT-5.6 Sol", input: 4, cacheRead: 0.4, output: 20},
		"gpt-5.6-terra": {displayName: "GPT-5.6 Terra", input: 2.5, cacheRead: 0.25, output: 15},
		"gpt-5.6-luna":  {displayName: "GPT-5.6 Luna", input: 1, cacheRead: 0.1, output: 6},
	}

	models := PublicModelCatalogModelsForWebChat()
	found := make(map[string]struct{}, len(expected))
	relevantOpenAIModelNames := make([]string, 0, len(expected)+1)
	for idx := range models {
		model := &models[idx]
		if model.Provider != "openai" {
			continue
		}
		want, ok := expected[model.ModelName]
		if ok || model.ModelName == "gpt-5.5" {
			relevantOpenAIModelNames = append(relevantOpenAIModelNames, model.ModelName)
		}
		if !ok {
			continue
		}

		found[model.ModelName] = struct{}{}
		require.Equal(t, "OpenAI", model.ProviderName)
		require.Equal(t, want.displayName, model.DisplayName)
		require.Equal(t, []string{"text"}, model.Modalities)
		require.ElementsMatch(t, []string{"chat", "reasoning", "vision input", "tool use", "prompt caching"}, model.Features)
		require.Equal(t, "2026-07-09", model.ReleasedAt)
		require.Equal(t, "confirmed", model.ReleaseStatus)
		require.Equal(t, "2026-12-22", model.UpdatedAt)
		require.Equal(t, 1_050_000, model.ContextWindow)
		require.Equal(t, sourceOpenAI, model.SourceURL)
		require.Equal(t, contextSourceOpenAI, model.ContextSourceURL)
		require.Equal(t, "confirmed", model.PriceStatus)
		require.NotNil(t, model.Pricing.InputPerMillion)
		require.NotNil(t, model.Pricing.CacheReadPerMillion)
		require.NotNil(t, model.Pricing.OutputPerMillion)
		require.Equal(t, want.input, *model.Pricing.InputPerMillion)
		require.Equal(t, want.cacheRead, *model.Pricing.CacheReadPerMillion)
		require.Equal(t, want.output, *model.Pricing.OutputPerMillion)
	}

	require.Len(t, found, len(expected))
	require.Equal(t, []string{"gpt-5.6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.5"}, relevantOpenAIModelNames)
}

func TestPublicModelCatalog_IncludesGPT6AstraWithOfficialPricing(t *testing.T) {
	models := PublicModelCatalogModelsForWebChat()
	var astra *PublicModelCatalogModel
	openAIModelNames := make([]string, 0)
	for idx := range models {
		if models[idx].Provider != "openai" {
			continue
		}
		openAIModelNames = append(openAIModelNames, models[idx].ModelName)
		if models[idx].ModelName == "gpt-6-astra" {
			astra = &models[idx]
		}
	}

	require.NotNil(t, astra)
	require.Equal(t, "OpenAI", astra.ProviderName)
	require.Equal(t, "GPT-6 Astra", astra.DisplayName)
	require.Equal(t, []string{"text"}, astra.Modalities)
	require.ElementsMatch(t, []string{"chat", "reasoning", "vision input", "tool use", "prompt caching"}, astra.Features)
	require.Equal(t, "2026-09-05", astra.ReleasedAt)
	require.Equal(t, "confirmed", astra.ReleaseStatus)
	require.Equal(t, "2026-12-22", astra.UpdatedAt)
	require.Equal(t, 1_050_000, astra.ContextWindow)
	require.Equal(t, "https://developers.openai.com/api/docs/models/gpt-6-astra", astra.SourceURL)
	require.Equal(t, astra.SourceURL, astra.ContextSourceURL)
	require.Equal(t, "confirmed", astra.PriceStatus)
	require.NotNil(t, astra.Pricing.InputPerMillion)
	require.NotNil(t, astra.Pricing.CacheReadPerMillion)
	require.NotNil(t, astra.Pricing.OutputPerMillion)
	require.Equal(t, 10.0, *astra.Pricing.InputPerMillion)
	require.Equal(t, 1.0, *astra.Pricing.CacheReadPerMillion)
	require.Equal(t, 50.0, *astra.Pricing.OutputPerMillion)
	require.Equal(t, []PublicModelCatalogPriceLine{{Label: "cache write", Amount: 12.5, Unit: "1M tokens"}}, astra.Pricing.PriceLines)
	require.GreaterOrEqual(t, len(openAIModelNames), 3)
	require.Equal(t, "gpt-6.3-astra", openAIModelNames[0])
	require.ElementsMatch(t, []string{"gpt-6.2-sol", "gpt-6.2-astra"}, openAIModelNames[1:3])
}

// These are public API model IDs, not upstream-specific aliases or reasoning variants.
func TestPublicModelCatalog_Fall2026ModelMetadata(t *testing.T) {
	models := make(map[string]PublicModelCatalogModel)
	for _, model := range PublicModelCatalogModelsForWebChat() {
		require.NotContains(t, models, model.ModelName)
		models[model.ModelName] = model
	}
	for _, tt := range []struct {
		name, releasedAt         string
		context                  int
		input, output, cacheRead float64
	}{
		{"claude-opus-5-5", "2026-09-22", 1_000_000, 4, 20, 0.2},
		{"claude-sonnet-5-5", "2026-09-28", 1_000_000, 2, 10, 0.1},
		{"claude-haiku-5-5", "2026-10-07", 1_000_000, 0.1, 0.5, 0.01},
		{"gpt-6.1-sol", "2026-09-29", 1_050_000, 2, 10, 0.1},
		{"gpt-6-sol", "2026-09-22", 1_050_000, 2, 10, 0.2},
		{"gpt-6-luna", "2026-09-22", 1_050_000, 0.1, 0.5, 0.01},
		{"gpt-image-2.5-flare", "2026-09-08", 0, 5, 30, 1.25},
		{"gpt-image-2.5-sunburst", "2026-09-08", 0, 5, 30, 1.25},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model, ok := models[tt.name]
			require.True(t, ok, "missing base model %s", tt.name)
			require.Equal(t, tt.releasedAt, model.ReleasedAt)
			require.Equal(t, "2026-12-22", model.UpdatedAt)
			require.Equal(t, "confirmed", model.ReleaseStatus)
			require.Equal(t, "confirmed", model.PriceStatus)
			require.Equal(t, tt.context, model.ContextWindow)
			require.Equal(t, &tt.input, model.Pricing.InputPerMillion)
			require.Equal(t, &tt.output, model.Pricing.OutputPerMillion)
			require.Equal(t, &tt.cacheRead, model.Pricing.CacheReadPerMillion)
			require.NotEmpty(t, model.SourceURL)
			if tt.context > 0 {
				require.NotEmpty(t, model.ContextSourceURL)
				require.Equal(t, []string{"text"}, model.Modalities)
			} else {
				require.Empty(t, model.ContextSourceURL, "do not guess image context limits")
				require.Equal(t, []string{"image"}, model.Modalities)
				require.Contains(t, model.Features, "image editing")
				lines := model.Pricing.PriceLines
				require.Contains(t, lines, priceLine("image input", 8, "1M tokens"))
				require.Contains(t, lines, priceLine("cached image input", 2, "1M tokens"))
				require.Contains(t, model.Pricing.Note, "image output")
			}
		})
	}

	haiku := models["claude-haiku-5-5"].Pricing
	require.Contains(t, haiku.Note, "100,000 input tokens")
	require.Contains(t, haiku.Note, "entire request")
	require.Contains(t, haiku.PriceLines, priceLine(">100K input", 0.5, "1M tokens"))
	require.Contains(t, haiku.PriceLines, priceLine(">100K output", 2.5, "1M tokens"))
	require.Contains(t, haiku.PriceLines, priceLine(">100K cache read", 0.05, "1M tokens"))
	for _, name := range []string{"gpt-6.1-sol", "gpt-6-sol", "gpt-6-luna"} {
		pricing := models[name].Pricing
		require.Contains(t, pricing.Note, "272,000 input tokens")
		require.Contains(t, pricing.Note, "entire request")
		require.Contains(t, pricing.PriceLines, priceLine(">272K input", 2**pricing.InputPerMillion, "1M tokens"))
		require.Contains(t, pricing.PriceLines, priceLine(">272K output", 1.5**pricing.OutputPerMillion, "1M tokens"))
		require.Contains(t, pricing.PriceLines, priceLine(">272K cache read", 2**pricing.CacheReadPerMillion, "1M tokens"))
	}
}

func TestPublicModelCatalog_GPT62(t *testing.T) {
	models := PublicModelCatalogModelsForWebChat()
	for _, tc := range []struct {
		id                          string
		input, output, cache, write float64
	}{{"gpt-6.2-sol", 2, 10, .1, 2.5}, {"gpt-6.2-astra", 8, 40, .4, 10}} {
		count := 0
		for _, model := range models {
			if model.ModelName != tc.id {
				continue
			}
			count++
			require.Equal(t, 1050000, model.ContextWindow)
			require.Equal(t, "https://developers.openai.com/api/docs/models/"+tc.id, model.ContextSourceURL)
			require.Equal(t, "https://developers.openai.com/api/docs/pricing", model.SourceURL)
			require.Equal(t, tc.input, *model.Pricing.InputPerMillion)
			require.Equal(t, tc.output, *model.Pricing.OutputPerMillion)
			require.Equal(t, tc.cache, *model.Pricing.CacheReadPerMillion)
			require.Contains(t, model.Pricing.PriceLines, priceLine("cache write", tc.write, "1M tokens"))
			require.Contains(t, model.Pricing.Note, "Fast 2x")
			require.Contains(t, model.Pricing.Note, "Ultra Fast 6x")
			require.Equal(t, "2026-12-22", model.UpdatedAt)
		}
		require.Equal(t, 1, count, tc.id)
	}
	for _, model := range models {
		if strings.HasPrefix(model.ModelName, "gpt-6.2-") {
			require.Contains(t, []string{"gpt-6.2-sol", "gpt-6.2-astra"}, model.ModelName)
		}
	}
}

func TestPublicModelCatalog_GPT63(t *testing.T) {
	count := 0
	for _, m := range PublicModelCatalogModelsForWebChat() {
		if !strings.HasPrefix(m.ModelName, "gpt-6.3-") {
			continue
		}
		count++
		require.Equal(t, "gpt-6.3-astra", m.ModelName)
		require.Equal(t, 1050000, m.ContextWindow)
		require.Equal(t, "https://developers.openai.com/api/docs/models/gpt-6.3-astra", m.ContextSourceURL)
		require.Equal(t, "https://developers.openai.com/api/docs/pricing", m.SourceURL)
		require.Equal(t, 8.0, *m.Pricing.InputPerMillion)
		require.Equal(t, 40.0, *m.Pricing.OutputPerMillion)
		require.Equal(t, 0.4, *m.Pricing.CacheReadPerMillion)
		require.Contains(t, m.Pricing.PriceLines, priceLine("30m cache write", 10, "1M tokens"))
		require.Contains(t, m.Pricing.PriceLines, priceLine("12h cache write", 20, "1M tokens"))
		require.Contains(t, m.Pricing.Note, "Fast 2x")
		require.NotContains(t, m.Pricing.Note, "Ultra Fast")
		require.NotContains(t, m.Pricing.Note, "exempt")
	}
	require.Equal(t, 1, count)
}

func TestPublicModelCatalog_DecemberWebChatPricing(t *testing.T) {
	models := map[string]PublicModelCatalogModel{}
	for _, model := range PublicModelCatalogModelsForWebChat() {
		models[model.ModelName] = model
	}
	for _, tt := range []struct {
		model                string
		input, output, cache float64
	}{
		{"claude-opus-5-6", 4, 20, 0.2}, {"claude-sonnet-5-6", 2, 10, 0.1},
		{"glm-5.4", 1.4, 4.4, 0.26}, {"glm-5.3-flashx", 0.37, 1.25, 0.075},
		{"glm-4.5v", 0.6, 1.8, 0.11}, {"glm-4.6v", 0.3, 0.9, 0.05},
		{"glm-4.6v-flash", 0, 0, 0}, {"glm-4.6v-flashx", 0.04, 0.4, 0.004},
		{"kimi-k3.1-pro", 2, 10, 0.2}, {"kimi-k3", 3, 15, 0.3}, {"kimi-k2.7-code", 0.95, 4, 0.19},
		{"Kimi-k2.6", 0.95, 4, 0.16},
		{"MiniMax-M4", 0.8, 3.1, 0.05},
	} {
		t.Run(tt.model, func(t *testing.T) {
			m, ok := models[tt.model]
			require.True(t, ok)
			require.Equal(t, tt.input, *m.Pricing.InputPerMillion)
			require.Equal(t, tt.output, *m.Pricing.OutputPerMillion)
			require.Equal(t, tt.cache, *m.Pricing.CacheReadPerMillion)
			if m.Provider == "anthropic" {
				require.Equal(t, 1_000_000, m.ContextWindow)
				require.Contains(t, m.Features, "vision input")
				caps, err := NewWebChatCatalogCapabilityResolver(DefaultWebChatCatalogModels()).ResolveWebChatCapability(m.Provider, m.ModelName)
				require.NoError(t, err)
				require.True(t, caps.SupportsThinking)
				require.True(t, caps.SupportsImageInput)
				require.False(t, caps.SupportsImageGeneration)
			}
		})
	}
	for _, alias := range []string{"k3.1-pro", "kimi-k3.1-pro-highspeed", "MiniMax-M4-Highspeed", "claude-opus-5-6-high"} {
		require.NotContains(t, models, alias)
	}
}
