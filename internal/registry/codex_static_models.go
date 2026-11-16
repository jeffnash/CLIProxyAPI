package registry

import (
	"strings"
	"sync"
)

const codex52Created = 1765440000
const codex53Created = 1770307200
const codex54Created = 1772668800
const codex55Created = 1776902400

func enrichCodexModels(models []*ModelInfo) []*ModelInfo {
	base := cloneModelInfos(models)
	base = appendMissingModelInfos(base, forkAdditionalCodexModels()...)
	return expandReasoningAliases(base)
}

// Codex tier indices for the enrichment cache below.
const (
	codexTierFree = iota
	codexTierTeam
	codexTierPlus
	codexTierPro
)

var codexTierRawAccessors = [4]func(*staticModelsJSON) []*ModelInfo{
	codexTierFree: func(c *staticModelsJSON) []*ModelInfo { return c.CodexFree },
	codexTierTeam: func(c *staticModelsJSON) []*ModelInfo { return c.CodexTeam },
	codexTierPlus: func(c *staticModelsJSON) []*ModelInfo { return c.CodexPlus },
	codexTierPro:  func(c *staticModelsJSON) []*ModelInfo { return c.CodexPro },
}

// codexTierCache memoizes the fully built Codex tier lists (fork models,
// reasoning-alias expansion, builtins) for the active models catalog.
// Building a tier is a pure function of the catalog, but the tier getters
// run on hot paths such as LookupStaticModelInfo, which the auth manager
// calls while rebuilding capabilities for every registered auth; rebuilding
// per call makes large auth pools quadratic. The catalog pointer changes
// whenever a refreshed catalog is loaded, which invalidates the cache.
var codexTierCache = struct {
	sync.Mutex
	catalog *staticModelsJSON
	byTier  [4][]*ModelInfo
}{}

// codexTierModels returns the shared built list for a tier. The slice is
// cached and must not be mutated; the public getters clone it, and
// LookupStaticModelInfo only reads it (cloning the one match it returns).
func codexTierModels(tier int) []*ModelInfo {
	codexTierCache.Lock()
	defer codexTierCache.Unlock()
	catalog := getModels()
	if codexTierCache.catalog != catalog {
		codexTierCache.catalog = catalog
		codexTierCache.byTier = [4][]*ModelInfo{}
	}
	if codexTierCache.byTier[tier] == nil {
		codexTierCache.byTier[tier] = WithCodexBuiltins(enrichCodexModels(codexTierRawAccessors[tier](catalog)))
	}
	return codexTierCache.byTier[tier]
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
