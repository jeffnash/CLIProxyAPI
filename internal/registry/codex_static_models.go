package registry

import (
	"strings"
	"sync"
)

const codex52Created = 1765440000
const codex53Created = 1770307200
const codex54Created = 1772668800
const codex55Created = 1776902400

// enrichedCodexTiers holds the built Codex tier lists for one loaded static
// catalog. Enrichment (fork extras + alias expansion + built-ins) is a pure
// function of the parsed catalog, which is immutable until the updater swaps
// it for a new one, so the result is memoized per catalog generation.
// LookupStaticModelInfo calls the tier getters on every lookup; without this
// cache each lookup re-clones and re-expands all four tiers.
var enrichedCodexTiers struct {
	mu    sync.Mutex
	src   *staticModelsJSON
	tiers [4][]*ModelInfo
}

// codexTierMasters returns the enriched tier lists for the currently loaded
// catalog. The returned slices are shared masters: callers must not mutate
// them (clone before handing entries out).
func codexTierMasters() [4][]*ModelInfo {
	data := getModels()
	enrichedCodexTiers.mu.Lock()
	defer enrichedCodexTiers.mu.Unlock()
	if enrichedCodexTiers.src != data {
		enrichedCodexTiers.tiers = [4][]*ModelInfo{
			WithCodexBuiltins(enrichCodexModels(data.CodexFree)),
			WithCodexBuiltins(enrichCodexModels(data.CodexTeam)),
			WithCodexBuiltins(enrichCodexModels(data.CodexPlus)),
			WithCodexBuiltins(enrichCodexModels(data.CodexPro)),
		}
		enrichedCodexTiers.src = data
	}
	return enrichedCodexTiers.tiers
}

// cachedCodexTierModels returns a fresh clone of the enriched tier list
// (0=free, 1=team, 2=plus, 3=pro) for the currently loaded catalog.
func cachedCodexTierModels(tier int) []*ModelInfo {
	return cloneModelInfos(codexTierMasters()[tier])
}

func enrichCodexModels(models []*ModelInfo) []*ModelInfo {
	base := cloneModelInfos(models)
	base = appendMissingModelInfos(base, forkAdditionalCodexModels()...)
	return expandReasoningAliases(base)
}

// GetOpenAIModels preserves the fork's legacy helper used by Codex alias tests.
func GetOpenAIModels() []*ModelInfo {
	return GetCodexProModels()
}

func forkAdditionalCodexModels() []*ModelInfo {
	return []*ModelInfo{
		{
			ID:                  "gpt-5.2",
			Object:              "model",
			Created:             codex52Created,
			OwnedBy:             "openai",
			Type:                "openai",
			DisplayName:         "GPT 5.2",
			Version:             "gpt-5.2",
			Description:         "Stable version of GPT 5.2",
			ContextLength:       400000,
			MaxCompletionTokens: 128000,
			SupportedParameters: []string{"tools"},
			Thinking: &ThinkingSupport{
				Levels: []string{"none", "low", "medium", "high", "xhigh"},
			},
		},
		{
			ID:                  "gpt-5.3-codex",
			Object:              "model",
			Created:             codex53Created,
			OwnedBy:             "openai",
			Type:                "openai",
			DisplayName:         "GPT 5.3 Codex",
			Version:             "gpt-5.3",
			Description:         "Stable version of GPT 5.3 Codex, The best model for coding and agentic tasks across domains.",
			ContextLength:       400000,
			MaxCompletionTokens: 128000,
			SupportedParameters: []string{"tools"},
			Thinking: &ThinkingSupport{
				Levels: []string{"low", "medium", "high", "xhigh"},
			},
		},
		{
			ID:                  "gpt-5.4-mini",
			Object:              "model",
			Created:             codex54Created,
			OwnedBy:             "openai",
			Type:                "openai",
			DisplayName:         "GPT 5.4 Mini",
			Version:             "gpt-5.4-mini",
			Description:         "Smaller GPT 5.4 model for faster coding and agentic tasks.",
			ContextLength:       400000,
			MaxCompletionTokens: 128000,
			SupportedParameters: []string{"tools"},
			Thinking: &ThinkingSupport{
				Levels: []string{"low", "medium", "high", "xhigh"},
			},
		},
		{
			ID:                  "gpt-5.4-nano",
			Object:              "model",
			Created:             codex54Created,
			OwnedBy:             "openai",
			Type:                "openai",
			DisplayName:         "GPT 5.4 Nano",
			Version:             "gpt-5.4-nano",
			Description:         "Lightweight GPT 5.4 model for low-latency coding and agentic tasks.",
			ContextLength:       400000,
			MaxCompletionTokens: 128000,
			SupportedParameters: []string{"tools"},
			Thinking: &ThinkingSupport{
				Levels: []string{"low", "medium", "high", "xhigh"},
			},
		},
		{
			ID:                  "gpt-5.5",
			Object:              "model",
			Created:             codex55Created,
			OwnedBy:             "openai",
			Type:                "openai",
			DisplayName:         "GPT 5.5",
			Version:             "gpt-5.5",
			Description:         "Frontier model for complex coding, research, and real-world work.",
			ContextLength:       272000,
			MaxCompletionTokens: 128000,
			SupportedParameters: []string{"tools"},
			Thinking: &ThinkingSupport{
				Levels: []string{"low", "medium", "high", "xhigh"},
			},
		},
	}
}

func appendMissingModelInfos(dst []*ModelInfo, extras ...*ModelInfo) []*ModelInfo {
	seen := make(map[string]struct{}, len(dst))
	for _, model := range dst {
		if model == nil {
			continue
		}
		seen[strings.ToLower(strings.TrimSpace(model.ID))] = struct{}{}
	}
	for _, model := range extras {
		if model == nil {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(model.ID))
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		dst = append(dst, cloneModelInfo(model))
	}
	return dst
}
