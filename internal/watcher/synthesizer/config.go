package synthesizer

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	kiroauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/diff"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// ConfigSynthesizer generates Auth entries from configuration API keys.
// It handles Gemini, Interactions, Claude, Codex, xAI, OpenAI-compat, and Vertex-compat providers.
type ConfigSynthesizer struct{}

// NewConfigSynthesizer creates a new ConfigSynthesizer instance.
func NewConfigSynthesizer() *ConfigSynthesizer {
	return &ConfigSynthesizer{}
}

// authProxyConnectionPool converts a per-credential pool override from config into
// the SDK representation carried on the auth record. Values are copied so the auth
// snapshot never aliases a live config field.
func authProxyConnectionPool(pool *config.ProxyConnectionPoolConfig) *coreauth.ProxyConnectionPoolOverride {
	if pool == nil {
		return nil
	}
	out := &coreauth.ProxyConnectionPoolOverride{IdleConnTimeout: pool.IdleConnTimeout}
	if pool.Enabled != nil {
		enabled := *pool.Enabled
		out.Enabled = &enabled
	}
	if pool.MaxIdleConnsPerHost != nil {
		maxIdle := *pool.MaxIdleConnsPerHost
		out.MaxIdleConnsPerHost = &maxIdle
	}
	// A block without fields is still the opt-in: it asks for the pool defaults. It
	// must therefore stay non-nil, or an operator writing `connection-pool: {}` (or
	// inheriting an empty group block) would silently get no pooling at all.
	return out
}

// openAICompatConnectionPool resolves the pool override for one OpenAI-compatible
// key: the per-key block wins field by field, so a key that overrides only one value
// keeps inheriting the provider-group default for the rest.
// OpenAICompatConnectionPool resolves the effective connection-pool config for an OpenAI-compatible entry.
func OpenAICompatConnectionPool(compat *config.OpenAICompatibility, entry *config.OpenAICompatibilityAPIKey) *config.ProxyConnectionPoolConfig {
	return openAICompatConnectionPool(compat, entry)
}

func openAICompatConnectionPool(compat *config.OpenAICompatibility, entry *config.OpenAICompatibilityAPIKey) *config.ProxyConnectionPoolConfig {
	var group *config.ProxyConnectionPoolConfig
	if compat != nil {
		group = compat.ConnectionPool
	}
	if entry == nil || entry.ConnectionPool == nil {
		return group
	}
	merged := *entry.ConnectionPool
	if group != nil {
		if merged.Enabled == nil {
			merged.Enabled = group.Enabled
		}
		if strings.TrimSpace(merged.IdleConnTimeout) == "" {
			merged.IdleConnTimeout = group.IdleConnTimeout
		}
		if merged.MaxIdleConnsPerHost == nil {
			merged.MaxIdleConnsPerHost = group.MaxIdleConnsPerHost
		}
	}
	return &merged
}

func addWeightToAttrs(weight *int, attrs map[string]string) {
	if weight == nil {
		return
	}
	normalized := *weight
	if normalized <= 0 {
		normalized = 0
	}
	attrs[coreauth.AttributeWeight] = strconv.Itoa(normalized)
}

// Synthesize generates Auth entries from config API keys.
func (s *ConfigSynthesizer) Synthesize(ctx *SynthesisContext) ([]*coreauth.Auth, error) {
	out := make([]*coreauth.Auth, 0, 32)
	if ctx == nil || ctx.Config == nil {
		return out, nil
	}
	if errValidate := ctx.Config.ValidateCredentialWeights(); errValidate != nil {
		return nil, fmt.Errorf("synthesize config API key auths: %w", errValidate)
	}

	// Gemini API Keys
	out = append(out, s.synthesizeGeminiKeys(ctx)...)
	// Native Interactions API Keys
	out = append(out, s.synthesizeInteractionsKeys(ctx)...)
	// Claude API Keys
	out = append(out, s.synthesizeClaudeKeys(ctx)...)
	// Codex API Keys
	out = append(out, s.synthesizeCodexKeys(ctx)...)
	// xAI API Keys
	out = append(out, s.synthesizeXAIKeys(ctx)...)
	// Kiro (AWS CodeWhisperer)
	out = append(out, s.synthesizeKiroKeys(ctx)...)
	// Meta API Keys
	out = append(out, s.synthesizeMetaKeys(ctx)...)
	// OpenAI-compat
	out = append(out, s.synthesizeOpenAICompat(ctx)...)
	// Vertex-compat
	out = append(out, s.synthesizeVertexCompat(ctx)...)
	// Chutes API keys
	out = append(out, s.synthesizeChutesKeys(ctx)...)
	// Managed provider API keys
	out = append(out, s.synthesizeManagedProviderKeys(ctx)...)
	// Cursor API keys
	out = append(out, s.synthesizeCursorKeys(ctx)...)
	// Passthru routes
	out = append(out, s.synthesizePassthru(ctx)...)

	return out, nil
}

func (s *ConfigSynthesizer) synthesizePassthru(ctx *SynthesisContext) []*coreauth.Auth {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]*coreauth.Auth, 0, len(cfg.Passthru))
	for i := range cfg.Passthru {
		r := cfg.Passthru[i]
		model := strings.TrimSpace(r.Model)
		if model == "" {
			continue
		}
		routingModel := strings.TrimSpace(r.ModelRoutingName)
		if routingModel == "" {
			routingModel = model
		}
		protocol := strings.ToLower(strings.TrimSpace(r.Protocol))
		if protocol == "" {
			protocol = "openai"
		}
		base := strings.TrimSpace(r.BaseURL)
		if base == "" {
			continue
		}
		if len(r.Protocols) > 0 {
			protocol = "passthru-native"
		}
		proxyURL := strings.TrimSpace(r.ProxyURL)
		upstreamModel := strings.TrimSpace(r.UpstreamModel)

		// Collect all unique API keys for fallback support
		// APIKey (single) comes first, then APIKeys array elements
		apiKeys := make([]string, 0)
		seenKeys := make(map[string]bool)

		singleKey := strings.TrimSpace(r.APIKey)
		if singleKey != "" {
			apiKeys = append(apiKeys, singleKey)
			seenKeys[singleKey] = true
		}
		for _, key := range r.APIKeys {
			trimmedKey := strings.TrimSpace(key)
			if trimmedKey != "" && !seenKeys[trimmedKey] {
				apiKeys = append(apiKeys, trimmedKey)
				seenKeys[trimmedKey] = true
			}
		}

		// If no API keys provided, create a single auth entry with no api_key
		if len(apiKeys) == 0 {
			apiKeys = append(apiKeys, "")
		}

		// Create one Auth entry per API key for fallback support
		for keyIndex, apiKey := range apiKeys {
			idKind := fmt.Sprintf("passthru:%s", protocol)
			// Include key index in ID generation to ensure unique IDs per key
			id, token := idGen.Next(idKind, routingModel, base, upstreamModel, proxyURL, fmt.Sprintf("key:%d", keyIndex))
			attrs := map[string]string{
				"source":                fmt.Sprintf("config:passthru[%s]", token),
				"base_url":              base,
				"passthru":              "true",
				"passthru_model":        model,
				"passthru_routing_name": routingModel,
				"passthru_key_index":    fmt.Sprintf("%d", keyIndex),
				"passthru_total_keys":   fmt.Sprintf("%d", len(apiKeys)),
			}
			if len(r.Protocols) > 0 {
				attrs["native_protocols"] = strings.Join(r.Protocols, ",")
			}
			if apiKey != "" {
				attrs["api_key"] = apiKey
			}
			// Ensure upstream_model is set so executors know which model to send upstream.
			// Priority: explicit UpstreamModel > Model (when routing name differs) > unset
			if upstreamModel != "" {
				attrs["upstream_model"] = upstreamModel
			} else if routingModel != model {
				// When routing name differs from model, use the original model as upstream
				attrs["upstream_model"] = model
			}
			// Add context window and max tokens for /v1/models metadata
			if r.ContextWindow > 0 {
				attrs["context_window"] = fmt.Sprintf("%d", r.ContextWindow)
			}
			if r.MaxTokens > 0 {
				attrs["max_tokens"] = fmt.Sprintf("%d", r.MaxTokens)
			}
			// Store model override as JSON for model registration to apply
			if r.ModelOverride != nil {
				if overrideJSON, err := json.Marshal(r.ModelOverride); err == nil {
					attrs["model_override"] = string(overrideJSON)
				}
			}
			if r.PreserveReasoningContent {
				attrs["preserve_reasoning_content"] = "true"
			}
			if r.TruncateTools {
				attrs["truncate_tools"] = "true"
			}
			if r.SupportsDeveloperRole != nil {
				attrs["supports_developer_role"] = strconv.FormatBool(*r.SupportsDeveloperRole)
			}
			addConfigHeadersToAttrs(r.Headers, attrs)

			providerName := protocol
			// Map protocol to existing executor provider identifiers.
			// - openai -> openai compat executor
			// - claude -> claude executor
			// - codex -> codex executor
			switch protocol {
			case "openai", "openai-chat", "openai_compat", "openai-compat", "openai-compatibility":
				providerName = "openai-compatibility"
				attrs["provider_key"] = "openai-compatibility"
			case "passthru-native":
				providerName = "passthru-native"
			case "claude":
				providerName = "claude"
			case "codex", "responses":
				providerName = "codex"
			default:
				// Unknown protocol: default to openai-compatible executor.
				providerName = "openai-compatibility"
				attrs["provider_key"] = "openai-compatibility"
			}

			a := &coreauth.Auth{
				ID:         id,
				Provider:   providerName,
				Label:      fmt.Sprintf("passthru:%s", routingModel),
				Prefix:     "",
				Status:     coreauth.StatusActive,
				ProxyURL:   proxyURL,
				Attributes: attrs,
				CreatedAt:  now,
				UpdatedAt:  now,
			}
			// Populate auth Metadata from rate-limit config so the conductor's
			// per-auth override system (RequestRetryOverride, DisableCoolingOverride) applies.
			if a.Metadata == nil {
				a.Metadata = make(map[string]any)
			}

			// Apply lenient settings first (they become defaults if RateLimit not set)
			if r.Lenient {
				if a.Metadata["disable_model_suspend"] == nil {
					a.Metadata["disable_model_suspend"] = true
				}
				if a.Metadata["disable_provider_suspend"] == nil {
					a.Metadata["disable_provider_suspend"] = true
				}
			}

			// Apply explicit RateLimit settings (override lenient defaults)
			if r.RateLimit != nil {
				if r.RateLimit.RequestRetry != nil {
					a.Metadata["request_retry"] = *r.RateLimit.RequestRetry
				}
				if r.RateLimit.DisableCooling != nil {
					a.Metadata["disable_cooling"] = *r.RateLimit.DisableCooling
				}
				if r.RateLimit.DisableModelSuspend != nil {
					a.Metadata["disable_model_suspend"] = *r.RateLimit.DisableModelSuspend
				}
				if r.RateLimit.DisableProviderSuspend != nil {
					a.Metadata["disable_provider_suspend"] = *r.RateLimit.DisableProviderSuspend
				}
			}
			ApplyAuthExcludedModelsMeta(a, nil, "passthru")
			out = append(out, a)
		}
	}
	return out
}

// synthesizeChutesKeys creates Auth entries for Chutes API keys.
func (s *ConfigSynthesizer) synthesizeChutesKeys(ctx *SynthesisContext) []*coreauth.Auth {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	key := strings.TrimSpace(cfg.Chutes.APIKey)
	if key == "" {
		return nil
	}

	base := strings.TrimSpace(cfg.Chutes.BaseURL)
	if base == "" {
		base = "https://llm.chutes.ai/v1"
	}
	proxyURL := strings.TrimSpace(cfg.Chutes.ProxyURL)

	id, token := idGen.Next("chutes:apikey", key, base)
	attrs := map[string]string{
		"source":   fmt.Sprintf("config:chutes[%s]", token),
		"api_key":  key,
		"base_url": base,
	}
	// Store priority and TEE preference for executor access
	if cfg.Chutes.Priority != "" {
		attrs["priority"] = cfg.Chutes.Priority
	}
	if cfg.Chutes.TEEPreference != "" {
		attrs["tee_preference"] = cfg.Chutes.TEEPreference
	}

	a := &coreauth.Auth{
		ID:         id,
		Provider:   "chutes",
		Label:      "chutes-apikey",
		Status:     coreauth.StatusActive,
		ProxyURL:   proxyURL,
		Attributes: attrs,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	return []*coreauth.Auth{a}
}

// synthesizeManagedProviderKeys creates Auth entries for generic managed providers.
func (s *ConfigSynthesizer) synthesizeManagedProviderKeys(ctx *SynthesisContext) []*coreauth.Auth {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	providers := config.NormalizeManagedProviders(cfg.ManagedProviders)
	out := make([]*coreauth.Auth, 0, len(providers))
	for _, provider := range providers {
		name := config.ManagedProviderName(provider)
		if name == "" {
			continue
		}
		key := strings.TrimSpace(provider.APIKey)
		if key == "" && provider.APIKeyEnv != "" {
			key = strings.TrimSpace(os.Getenv(provider.APIKeyEnv))
		}
		if key == "" {
			continue
		}
		base := strings.TrimSpace(provider.BaseURL)
		claudeBase := firstManagedProviderNonEmpty(provider.ClaudeBaseURL, provider.AnthropicBaseURL)
		openAIBase := strings.TrimSpace(provider.OpenAIBaseURL)
		proxyURL := strings.TrimSpace(provider.ProxyURL)

		id, token := idGen.Next("managed-provider:"+name+":apikey", key, base, claudeBase, openAIBase)
		attrs := map[string]string{
			"source":   fmt.Sprintf("config:managed-providers.%s[%s]", name, token),
			"api_key":  key,
			"provider": name,
			"prefix":   config.ManagedProviderPrefix(provider),
			"label":    name,
		}
		if base != "" {
			attrs["base_url"] = base
		}
		if claudeBase != "" {
			attrs["claude_base_url"] = claudeBase
		}
		if openAIBase != "" {
			attrs["openai_base_url"] = openAIBase
		}
		if provider.ClaudeMessagesPath != "" {
			attrs["claude_messages_path"] = provider.ClaudeMessagesPath
		}
		if provider.AnthropicMessagesPath != "" {
			attrs["anthropic_messages_path"] = provider.AnthropicMessagesPath
		}
		if provider.OpenAIChatPath != "" {
			attrs["openai_chat_path"] = provider.OpenAIChatPath
		}
		if provider.OpenAIResponsesPath != "" {
			attrs["openai_responses_path"] = provider.OpenAIResponsesPath
		}
		if provider.ModelDiscovery.Path != "" {
			attrs["models_path"] = provider.ModelDiscovery.Path
		}
		if provider.TransportMode != "" {
			attrs["transport_mode"] = provider.TransportMode
		}
		if provider.DefaultTransport != "" {
			attrs["default_transport"] = provider.DefaultTransport
		}
		if provider.SupportsDeveloperRole != nil {
			attrs["supports_developer_role"] = strconv.FormatBool(*provider.SupportsDeveloperRole)
		}
		if provider.Priority != "" {
			attrs["priority"] = provider.Priority
		}
		if provider.SecretRedaction != "" {
			attrs["secret_redaction"] = provider.SecretRedaction
		}
		if provider.RetryBackoff != "" {
			attrs["retry_backoff"] = provider.RetryBackoff
		}
		if provider.MaxRetries != nil {
			attrs["max_retries"] = strconv.Itoa(*provider.MaxRetries)
		}
		if provider.QuotaCooldownMaxSeconds != nil {
			attrs["quota_cooldown_max_seconds"] = strconv.Itoa(*provider.QuotaCooldownMaxSeconds)
		}
		addStringListAttr(attrs, "models_json", provider.Models)
		addStringListAttr(attrs, "models_exclude_json", provider.ModelsExclude)
		addStringListAttr(attrs, "fallback_models_json", provider.FallbackModels)
		addConfigHeadersToAttrs(provider.Headers, attrs)

		a := &coreauth.Auth{
			ID:         id,
			Provider:   name,
			Label:      name + "-apikey",
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		out = append(out, a)
	}
	return out
}

func firstManagedProviderNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func addStringListAttr(attrs map[string]string, key string, values []string) {
	if len(values) == 0 {
		return
	}
	data, err := json.Marshal(values)
	if err != nil {
		return
	}
	attrs[key] = string(data)
}

// synthesizeGeminiKeys creates Auth entries for Gemini API keys.
func (s *ConfigSynthesizer) synthesizeGeminiKeys(ctx *SynthesisContext) []*coreauth.Auth {
	return s.synthesizeGeminiKeyEntries(ctx, ctx.Config.GeminiKey, "gemini:apikey", "gemini", "gemini-apikey", constant.Gemini)
}

// synthesizeInteractionsKeys creates Auth entries for native Interactions API keys.
func (s *ConfigSynthesizer) synthesizeInteractionsKeys(ctx *SynthesisContext) []*coreauth.Auth {
	return s.synthesizeGeminiKeyEntries(ctx, ctx.Config.InteractionsKey, "gemini-interactions:apikey", "interactions", "interactions-apikey", constant.GeminiInteractions)
}

func (s *ConfigSynthesizer) synthesizeGeminiKeyEntries(ctx *SynthesisContext, entries []config.GeminiKey, idKind, sourceName, label, provider string) []*coreauth.Auth {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]*coreauth.Auth, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		key := strings.TrimSpace(entry.APIKey)
		base := strings.TrimSpace(entry.BaseURL)
		if key == "" && base == "" {
			continue
		}
		prefix := strings.TrimSpace(entry.Prefix)
		proxyURL := strings.TrimSpace(entry.ProxyURL)
		idParts := []string{key, base, proxyURL, prefix, config.FormatSortedHeaders(entry.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(entry.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(idKind, idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:%s[%s]", sourceName, token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		addRequestRetryToMetadata(entry.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(entry.RequestScopedErrors, metadata)
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		addWeightToAttrs(entry.Weight, attrs)
		if base != "" {
			attrs["base_url"] = base
		}
		if hash := diff.ComputeGeminiModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   provider,
			Label:      label,
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(entry.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, a)
	}
	return out
}

// synthesizeClaudeKeys creates Auth entries for Claude API keys.
func (s *ConfigSynthesizer) synthesizeClaudeKeys(ctx *SynthesisContext) []*coreauth.Auth {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]*coreauth.Auth, 0, len(cfg.ClaudeKey))
	for i := range cfg.ClaudeKey {
		ck := cfg.ClaudeKey[i]
		key := strings.TrimSpace(ck.APIKey)
		base := strings.TrimSpace(ck.BaseURL)
		if key == "" && base == "" {
			continue
		}
		prefix := strings.TrimSpace(ck.Prefix)
		proxyURL := strings.TrimSpace(ck.ProxyURL)
		idParts := []string{key, base, proxyURL, prefix, config.FormatSortedHeaders(ck.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(ck.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next("claude:apikey", idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:claude[%s]", token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if ck.DisableCooling != nil {
			metadata["disable_cooling"] = *ck.DisableCooling
		}
		addRequestRetryToMetadata(ck.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(ck.RequestScopedErrors, metadata)
		if ck.Priority != 0 {
			attrs["priority"] = strconv.Itoa(ck.Priority)
		}
		addWeightToAttrs(ck.Weight, attrs)
		if base != "" {
			attrs["base_url"] = base
		}
		if ck.RebuildMidSystemMessage {
			attrs["rebuild_mid_system_message"] = "true"
		}
		if ck.NativeToolSearch {
			attrs["native_tool_search"] = "true"
		}
		if profile := strings.ToLower(strings.TrimSpace(ck.FingerprintProfile)); profile != "" {
			attrs["fingerprint_profile"] = profile
		}
		if hash := diff.ComputeClaudeModelsHash(ck.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(ck.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "claude",
			Label:      "claude-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(ck.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, ck.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, a)
	}
	return out
}

// synthesizeCodexKeys creates Auth entries for Codex API keys.
func (s *ConfigSynthesizer) synthesizeCodexKeys(ctx *SynthesisContext) []*coreauth.Auth {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.CodexKey, "codex")
}

// synthesizeXAIKeys creates Auth entries for xAI API keys.
func (s *ConfigSynthesizer) synthesizeXAIKeys(ctx *SynthesisContext) []*coreauth.Auth {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.XAIKey, "xai")
}

// synthesizeMetaKeys creates Auth entries for Meta API keys.
func (s *ConfigSynthesizer) synthesizeMetaKeys(ctx *SynthesisContext) []*coreauth.Auth {
	return s.synthesizeCodexStyleKeys(ctx, ctx.Config.MetaKey, "meta")
}

func (s *ConfigSynthesizer) synthesizeCodexStyleKeys(ctx *SynthesisContext, entries []config.CodexKey, provider string) []*coreauth.Auth {
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]*coreauth.Auth, 0, len(entries))
	for i := range entries {
		entry := entries[i]
		key := strings.TrimSpace(entry.APIKey)
		baseURL := strings.TrimSpace(entry.BaseURL)
		if key == "" && baseURL == "" {
			continue
		}
		prefix := strings.TrimSpace(entry.Prefix)
		proxyURL := strings.TrimSpace(entry.ProxyURL)
		idParts := []string{key, baseURL, proxyURL, prefix, config.FormatSortedHeaders(entry.Headers)}
		if poolID := config.FormatConnectionPoolDedupID(entry.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(provider+":apikey", idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:%s[%s]", provider, token),
			"config_index": strconv.Itoa(i),
		}
		if key != "" {
			attrs["api_key"] = key
		}
		metadata := map[string]any{}
		if entry.DisableCooling != nil {
			metadata["disable_cooling"] = *entry.DisableCooling
		}
		addRequestRetryToMetadata(entry.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(entry.RequestScopedErrors, metadata)
		if entry.Priority != 0 {
			attrs["priority"] = strconv.Itoa(entry.Priority)
		}
		addWeightToAttrs(entry.Weight, attrs)
		if baseURL != "" {
			attrs["base_url"] = baseURL
		}
		if entry.Websockets {
			attrs["websockets"] = "true"
		}
		if provider == "codex" && entry.AlphaSearch {
			attrs[coreauth.AttributeCodexAlphaSearch] = "true"
		}
		if provider == "codex" && entry.DisableCodexCloaking != nil {
			attrs[coreauth.AttributeCodexDisableCloaking] = strconv.FormatBool(*entry.DisableCodexCloaking)
		}
		if hash := diff.ComputeCodexModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID:                  id,
			Provider:            provider,
			Label:               provider + "-apikey",
			Prefix:              prefix,
			Status:              coreauth.StatusActive,
			ProxyURL:            strings.TrimSpace(entry.ProxyURL),
			Attributes:          attrs,
			Metadata:            metadata,
			CreatedAt:           now,
			UpdatedAt:           now,
			ProxyConnectionPool: authProxyConnectionPool(entry.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, a)
	}
	return out
}

// synthesizeOpenAICompat creates Auth entries for OpenAI-compatible providers.
func (s *ConfigSynthesizer) synthesizeOpenAICompat(ctx *SynthesisContext) []*coreauth.Auth {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]*coreauth.Auth, 0)
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if compat.Disabled {
			continue
		}
		prefix := strings.TrimSpace(compat.Prefix)
		providerName := strings.ToLower(strings.TrimSpace(compat.Name))
		if providerName == "" {
			providerName = "openai-compatibility"
		}
		internalProviderKey := util.OpenAICompatibleProviderKey(providerName)
		base := strings.TrimSpace(compat.BaseURL)
		disableCooling := compat.DisableCooling

		// Handle new APIKeyEntries format (preferred)
		createdEntries := 0
		for j := range compat.APIKeyEntries {
			entry := &compat.APIKeyEntries[j]
			key := strings.TrimSpace(entry.APIKey)
			proxyURL := strings.TrimSpace(entry.ProxyURL)
			effectivePool := openAICompatConnectionPool(compat, entry)
			idKind := fmt.Sprintf("openai-compatibility:%s", providerName)
			idParts := []string{key, base, proxyURL}
			if poolID := config.FormatConnectionPoolDedupID(effectivePool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next(idKind, idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", providerName, token),
				"base_url":     base,
				"compat_name":  compat.Name,
				"provider_key": internalProviderKey,
				"config_index": strconv.Itoa(i),
			}
			metadata := map[string]any{}
			if disableCooling != nil {
				metadata["disable_cooling"] = *disableCooling
			}
			addRequestRetryToMetadata(compat.RequestRetry, metadata)
			addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
			if compat.Priority != 0 {
				attrs["priority"] = strconv.Itoa(compat.Priority)
			}
			addWeightToAttrs(entry.Weight, attrs)
			if key != "" {
				attrs["api_key"] = key
			}
			if hash := diff.ComputeOpenAICompatModelsHash(compat.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(compat.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            internalProviderKey,
				Label:               compat.Name,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				ProxyURL:            proxyURL,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(openAICompatConnectionPool(compat, entry)),
			}
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, a)
			createdEntries++
		}
		// Fallback: create entry without API key if no APIKeyEntries
		if createdEntries == 0 {
			effectivePool := openAICompatConnectionPool(compat, nil)
			idKind := fmt.Sprintf("openai-compatibility:%s", providerName)
			idParts := []string{base}
			if poolID := config.FormatConnectionPoolDedupID(effectivePool); poolID != "" {
				idParts = append(idParts, poolID)
			}
			id, token := idGen.Next(idKind, idParts...)
			attrs := map[string]string{
				"source":       fmt.Sprintf("config:%s[%s]", providerName, token),
				"base_url":     base,
				"compat_name":  compat.Name,
				"provider_key": internalProviderKey,
				"config_index": strconv.Itoa(i),
			}
			metadata := map[string]any{}
			if disableCooling != nil {
				metadata["disable_cooling"] = *disableCooling
			}
			addRequestRetryToMetadata(compat.RequestRetry, metadata)
			addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
			if compat.Priority != 0 {
				attrs["priority"] = strconv.Itoa(compat.Priority)
			}
			if hash := diff.ComputeOpenAICompatModelsHash(compat.Models); hash != "" {
				attrs["models_hash"] = hash
			}
			addConfigHeadersToAttrs(compat.Headers, attrs)
			a := &coreauth.Auth{
				ID:                  id,
				Provider:            internalProviderKey,
				Label:               compat.Name,
				Prefix:              prefix,
				Status:              coreauth.StatusActive,
				Attributes:          attrs,
				Metadata:            metadata,
				CreatedAt:           now,
				UpdatedAt:           now,
				ProxyConnectionPool: authProxyConnectionPool(openAICompatConnectionPool(compat, nil)),
			}
			if len(a.Metadata) == 0 {
				a.Metadata = nil
			}
			out = append(out, a)
		}
	}
	return out
}

// synthesizeVertexCompat creates Auth entries for Vertex-compatible providers.
func (s *ConfigSynthesizer) synthesizeVertexCompat(ctx *SynthesisContext) []*coreauth.Auth {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	out := make([]*coreauth.Auth, 0, len(cfg.VertexCompatAPIKey))
	for i := range cfg.VertexCompatAPIKey {
		compat := &cfg.VertexCompatAPIKey[i]
		providerName := "vertex"
		base := strings.TrimSpace(compat.BaseURL)

		key := strings.TrimSpace(compat.APIKey)
		prefix := strings.TrimSpace(compat.Prefix)
		proxyURL := strings.TrimSpace(compat.ProxyURL)
		idKind := "vertex:apikey"
		idParts := []string{key, base, proxyURL}
		if poolID := config.FormatConnectionPoolDedupID(compat.ConnectionPool); poolID != "" {
			idParts = append(idParts, poolID)
		}
		id, token := idGen.Next(idKind, idParts...)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:vertex-apikey[%s]", token),
			"base_url":     base,
			"provider_key": providerName,
			"config_index": strconv.Itoa(i),
		}
		if compat.Priority != 0 {
			attrs["priority"] = strconv.Itoa(compat.Priority)
		}
		addWeightToAttrs(compat.Weight, attrs)
		if key != "" {
			attrs["api_key"] = key
		}
		if hash := diff.ComputeVertexCompatModelsHash(compat.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		if compat.OpenAPI != nil {
			attrs["openapi"] = strconv.FormatBool(*compat.OpenAPI)
		}
		if loc := strings.TrimSpace(compat.OpenAPILocation); loc != "" {
			attrs["openapi_location"] = loc
		}
		if compat.Interactions != nil && *compat.Interactions {
			attrs["interactions"] = "true"
		}
		addConfigHeadersToAttrs(compat.Headers, attrs)
		metadata := map[string]any{}
		if compat.DisableCooling != nil {
			metadata["disable_cooling"] = *compat.DisableCooling
		}
		addRequestRetryToMetadata(compat.RequestRetry, metadata)
		addRequestScopedErrorsToMetadata(compat.RequestScopedErrors, metadata)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   providerName,
			Label:      "vertex-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			Metadata:   metadata,
			CreatedAt:  now,
			UpdatedAt:  now,

			ProxyConnectionPool: authProxyConnectionPool(compat.ConnectionPool),
		}
		ApplyAuthExcludedModelsMeta(a, compat.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, a)
	}
	return out
}

// synthesizeKiroKeys creates Auth entries for Kiro (AWS CodeWhisperer) tokens.
func (s *ConfigSynthesizer) synthesizeKiroKeys(ctx *SynthesisContext) []*coreauth.Auth {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	if len(cfg.KiroKey) == 0 {
		return nil
	}

	out := make([]*coreauth.Auth, 0, len(cfg.KiroKey))
	kAuth := kiroauth.NewKiroAuth(cfg)

	for i := range cfg.KiroKey {
		kk := cfg.KiroKey[i]
		var accessToken, profileArn, refreshToken string

		// Try to load from token file first
		if kk.TokenFile != "" && kAuth != nil {
			tokenData, err := kAuth.LoadTokenFromFile(kk.TokenFile)
			if err != nil {
				log.Warnf("failed to load kiro token file %s: %v", kk.TokenFile, err)
			} else {
				accessToken = tokenData.AccessToken
				profileArn = tokenData.ProfileArn
				refreshToken = tokenData.RefreshToken
			}
		}

		// Override with direct config values if provided
		if kk.AccessToken != "" {
			accessToken = kk.AccessToken
		}
		if kk.ProfileArn != "" {
			profileArn = kk.ProfileArn
		}
		if kk.RefreshToken != "" {
			refreshToken = kk.RefreshToken
		}

		if accessToken == "" {
			log.Warnf("kiro config[%d] missing access_token, skipping", i)
			continue
		}

		// profileArn is optional for AWS Builder ID users
		id, token := idGen.Next("kiro:token", accessToken, profileArn)
		attrs := map[string]string{
			"source":       fmt.Sprintf("config:kiro[%s]", token),
			"access_token": accessToken,
		}
		if profileArn != "" {
			attrs["profile_arn"] = profileArn
		}
		if kk.Region != "" {
			attrs["region"] = kk.Region
		}
		if kk.AgentTaskType != "" {
			attrs["agent_task_type"] = kk.AgentTaskType
		}
		if kk.PreferredEndpoint != "" {
			attrs["preferred_endpoint"] = kk.PreferredEndpoint
		} else if cfg.KiroPreferredEndpoint != "" {
			// Apply global default if not overridden by specific key
			attrs["preferred_endpoint"] = cfg.KiroPreferredEndpoint
		}
		if refreshToken != "" {
			attrs["refresh_token"] = refreshToken
		}
		proxyURL := strings.TrimSpace(kk.ProxyURL)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "kiro",
			Label:      "kiro-token",
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			CreatedAt:  now,
			UpdatedAt:  now,
		}

		if refreshToken != "" {
			if a.Metadata == nil {
				a.Metadata = make(map[string]any)
			}
			a.Metadata["refresh_token"] = refreshToken
		}

		out = append(out, a)
	}
	return out
}

// synthesizeCursorKeys creates Auth entries for Cursor Composer API keys.
func (s *ConfigSynthesizer) synthesizeCursorKeys(ctx *SynthesisContext) []*coreauth.Auth {
	cfg := ctx.Config
	now := ctx.Now
	idGen := ctx.IDGenerator

	log.Debugf("synthesizeCursorKeys: CursorKey count = %d", len(cfg.CursorKey))

	out := make([]*coreauth.Auth, 0, len(cfg.CursorKey))
	for i := range cfg.CursorKey {
		entry := cfg.CursorKey[i]
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		prefix := strings.TrimSpace(entry.Prefix)
		proxyURL := strings.TrimSpace(entry.ProxyURL)
		id, token := idGen.Next("cursor:apikey", key, "")
		attrs := map[string]string{
			"source":  fmt.Sprintf("config:cursor[%s]", token),
			"api_key": key,
		}
		if entry.ChatEndpoint != "" {
			attrs["chat_endpoint"] = strings.TrimSpace(entry.ChatEndpoint)
		}
		if entry.BackendBaseURL != "" {
			attrs["backend_base_url"] = strings.TrimSpace(entry.BackendBaseURL)
		}
		if entry.ComposerBridgeURL != "" {
			attrs["composer_client_tools_bridge_url"] = strings.TrimSpace(entry.ComposerBridgeURL)
		}
		if entry.ComposerBridgeToken != "" {
			attrs["composer_client_tools_bridge_token"] = strings.TrimSpace(entry.ComposerBridgeToken)
		}
		if len(entry.ToolAliases) > 0 {
			if b, errJSON := json.Marshal(entry.ToolAliases); errJSON == nil {
				attrs["tool_aliases"] = string(b)
			}
		}
		// Cursor model aliases (cursor-api-key[].models): record a hash so a config change re-registers
		// /v1/models, and a client-facing alias -> upstream-name map the executor uses to route requests.
		if hash := diff.ComputeCursorModelsHash(entry.Models); hash != "" {
			attrs["models_hash"] = hash
		}
		if len(entry.Models) > 0 {
			aliasMap := make(map[string]string, len(entry.Models))
			for _, m := range entry.Models {
				alias := strings.TrimSpace(m.Alias)
				name := strings.TrimSpace(m.Name)
				if alias != "" && name != "" && !strings.EqualFold(alias, name) {
					aliasMap[alias] = name
				}
			}
			if len(aliasMap) > 0 {
				if b, errJSON := json.Marshal(aliasMap); errJSON == nil {
					attrs["model_aliases"] = string(b)
				}
			}
		}
		addConfigHeadersToAttrs(entry.Headers, attrs)
		a := &coreauth.Auth{
			ID:         id,
			Provider:   "cursor",
			Label:      "cursor-apikey",
			Prefix:     prefix,
			Status:     coreauth.StatusActive,
			ProxyURL:   proxyURL,
			Attributes: attrs,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		ApplyAuthExcludedModelsMeta(a, entry.ExcludedModels, "apikey")
		if len(a.Metadata) == 0 {
			a.Metadata = nil
		}
		out = append(out, a)
	}
	return out
}
