package cliproxy

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	codebuddy "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codebuddy"
	grokauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/grok"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// registerModelsForAuth (re)binds provider models in the global registry using the core auth ID as client identifier.
func (s *Service) registerModelsForAuth(ctx context.Context, a *coreauth.Auth) bool {
	return s.registerModelsForAuthWithCache(ctx, a, nil)
}

// registerPassthruModelsForAuth registers a passthru route's routing name as
// a model ID so clients can request it directly; the executor forwards the
// upstream model to the remote API.
func (s *Service) registerPassthruModelsForAuth(a *coreauth.Auth) {
	routingName := strings.TrimSpace(a.Attributes["passthru_routing_name"])
	if routingName == "" {
		routingName = strings.TrimSpace(a.Attributes["passthru_model"])
	}
	if routingName == "" {
		return
	}
	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	if provider == "" {
		provider = "openai-compatibility"
	}
	// Parse context window and max tokens from attributes, use defaults if not set
	contextWindow := 128000
	maxTokens := 32000
	if v := strings.TrimSpace(a.Attributes["context_window"]); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			contextWindow = parsed
		}
	}
	if v := strings.TrimSpace(a.Attributes["max_tokens"]); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			maxTokens = parsed
		}
	}
	models := []*ModelInfo{{
		ID:                  routingName,
		Object:              "model",
		Created:             time.Now().Unix(),
		OwnedBy:             "passthru",
		Type:                provider,
		DisplayName:         routingName,
		ContextLength:       contextWindow,
		MaxCompletionTokens: maxTokens,
		UserDefined:         true,
	}}

	// Resolve model capabilities. Priority:
	// 1. Explicit model-override from passthru JSON → highest priority
	// 2. Static model definitions (by upstream model name) → fallback
	// 3. UserDefined=true → thinking config passed through to upstream without validation
	upstreamModel := strings.TrimSpace(a.Attributes["upstream_model"])
	if upstreamModel == "" {
		upstreamModel = strings.TrimSpace(a.Attributes["passthru_model"])
	}
	// Try static resolution first
	if upstreamModel != "" {
		if static := registry.LookupStaticModelInfo(upstreamModel); static != nil {
			if static.Thinking != nil {
				models[0].Thinking = static.Thinking
			}
			if static.MaxCompletionTokens > 0 && models[0].MaxCompletionTokens == 32000 {
				models[0].MaxCompletionTokens = static.MaxCompletionTokens
			}
			if static.ContextLength > 0 && models[0].ContextLength == 128000 {
				models[0].ContextLength = static.ContextLength
			}
		}
	}
	// Apply explicit model-override (overrides static resolution)
	if overrideJSON := strings.TrimSpace(a.Attributes["model_override"]); overrideJSON != "" {
		var override registry.ModelInfo
		if err := json.Unmarshal([]byte(overrideJSON), &override); err == nil {
			if override.Thinking != nil {
				models[0].Thinking = override.Thinking
			}
			if override.MaxCompletionTokens > 0 {
				models[0].MaxCompletionTokens = override.MaxCompletionTokens
			}
			if override.ContextLength > 0 {
				models[0].ContextLength = override.ContextLength
			}
		} else {
			short := overrideJSON
			if len(short) > 200 {
				short = short[:200] + "..."
			}
			log.Warnf("passthru %s: failed to parse model_override JSON: %v | override=%s", a.ID, err, short)
		}
	}
	GlobalModelRegistry().RegisterClient(a.ID, provider, models)
}

// registerModelsForAuthWithCache reports only whether the publication
// fence rejected this computation: false means a newer auth state
// superseded it mid-computation and a completion pass must reconcile the
// latest auth. True also covers paths that attempt no publication
// (cancellation, plugin errors, invalid input), so it never by itself
// proves that models were published.
func (s *Service) registerModelsForAuthWithCache(ctx context.Context, a *coreauth.Auth, compatCache *openAICompatibilityRegistrationCache) bool {
	return s.registerModelsForAuthWithConfigAndCache(ctx, s.currentConfig(), a, compatCache)
}

func (s *Service) registerModelsForAuthWithConfigAndCache(ctx context.Context, cfg *config.Config, a *coreauth.Auth, compatCache *openAICompatibilityRegistrationCache) bool {
	if a == nil || a.ID == "" {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return true
	}
	// Capture the publication fence before any runtime read or model
	// resolution: a registration superseded while it is being computed must
	// not overwrite or remove the newer registration when it finishes last.
	fence := newModelRegistrationFence(a, cfg)
	s.cancelStaleAntigravityProbes(a.ID)
	if a.Disabled {
		if s != nil && s.coreManager != nil {
			if current, ok := s.coreManager.GetByID(a.ID); ok && current != nil && !current.Disabled {
				return false
			}
		}
		return s.unregisterModelsForAuthFenced(a, fence)
	}
	if a.Attributes != nil {
		if v := strings.TrimSpace(a.Attributes["gemini_virtual_primary"]); strings.EqualFold(v, "true") {
			GlobalModelRegistry().UnregisterClient(a.ID)
			return true
		}
		// Handle passthru routes: register the routing name as a model ID.
		// This allows clients to request model: "zai-glm-4.7" which routes to the passthru
		// provider and forwards the upstream model (e.g., glm-4.7) to the remote API.
		if strings.EqualFold(strings.TrimSpace(a.Attributes["passthru"]), "true") {
			s.registerPassthruModelsForAuth(a)
			return true
		}
	}
	if s != nil && s.coreManager != nil {
		if current, ok := s.coreManager.GetByID(a.ID); !ok || current == nil || current.Disabled {
			return true
		}
	}
	authKind := a.AuthKind()
	// Unregister legacy client ID (if present) to avoid double counting
	if a.Runtime != nil {
		if idGetter, ok := a.Runtime.(interface{ GetClientID() string }); ok {
			if rid := idGetter.GetClientID(); rid != "" && rid != a.ID {
				GlobalModelRegistry().UnregisterClient(rid)
			}
		}
	}
	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatProviderKey, compatDisplayName, compatDetected := openAICompatInfoFromAuth(a)
	if compatDetected {
		provider = "openai-compatibility"
	}
	excluded := oauthExcludedModelsForConfig(cfg, provider, authKind)
	// The "excluded_models" attribute holds only the credential's own exclusions.
	// When present it takes priority over the global oauth-excluded-models config;
	// otherwise the current global config applies, so global changes take effect without rewriting credentials.
	if a.Attributes != nil {
		if val, ok := a.Attributes["excluded_models"]; ok && strings.TrimSpace(val) != "" {
			excluded = strings.Split(val, ",")
		}
	}
	if handled, published := s.tryRegisterPluginModelsForAuthWithConfigFenced(ctx, cfg, a, fence, provider, authKind, excluded); handled {
		return published
	}
	if ctx.Err() != nil {
		return true
	}
	published := true
	var models []*ModelInfo
	switch provider {
	case constant.Gemini:
		models = registry.GetGeminiModels()
		if entry := resolveConfigGeminiKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildGeminiConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case constant.GeminiInteractions:
		models = registry.GetGeminiModels()
		if entry := resolveConfigInteractionsKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildGeminiConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "vertex":
		// Vertex AI Gemini supports the same model identifiers as Gemini.
		models = registry.GetGeminiVertexModels()
		if entry := resolveConfigVertexCompatKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildVertexCompatConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		} else {
			models = appendVertexServiceAccountModels(cfg, a, models)
		}
	case "aistudio":
		models = registry.GetAIStudioModels()
	case "antigravity":
		if !(cfg != nil && cfg.Home.Enabled) {
			expectedRegEpoch := GlobalModelRegistry().ClientRegistrationEpoch(a.ID)
			expectedKey := s.antigravityCapabilityKey(a)
			hints := s.cachedAntigravityHints(a)
			if hints.ModelIDs != nil {
				// Publish known catalogs through the same fenced, state-preserving
				// path as refreshes. An expired catalog remains usable while HTTP
				// is pending, including its quota and suspension projections.
				s.applyAntigravityModelHints(ctx, a, provider, hints, expectedKey, a.RegistrationEpoch, expectedRegEpoch)
				s.asyncProbeAntigravityCapabilities(ctx, a, provider)
				return true
			}
		} else {
			models = registry.GetAntigravityModels()
		}
	case "claude":
		models = registry.GetClaudeModels()
		if entry := resolveConfigClaudeKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildClaudeConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "codex":
		if authKind == "apikey" {
			if entry := resolveConfigCodexKeyForConfig(cfg, a); entry != nil {
				models = buildCodexConfigModels(entry)
				excluded = entry.ExcludedModels
			}
			break
		}

		codexPlanType := ""
		if a.Attributes != nil {
			codexPlanType = strings.TrimSpace(a.Attributes["plan_type"])
		}
		switch strings.ToLower(codexPlanType) {
		case "pro":
			models = registry.GetCodexProModels()
		case "plus":
			models = registry.GetCodexPlusModels()
		case "team", "business", "go":
			models = registry.GetCodexTeamModels()
		case "free":
			models = registry.GetCodexFreeModels()
		default:
			models = registry.GetCodexProModels()
		}
		models = applyExcludedModels(models, excluded)
	case "qwen":
		models = registry.GetQwenModels()
		models = applyExcludedModels(models, excluded)
	case "iflow":
		models = registry.GetIFlowModels()
	case "kiro":
		models = registry.GetKiroModels()
		models = applyExcludedModels(models, excluded)
	case "grok":
		models = grokauth.GetGrokModels()
		models = applyExcludedModels(models, excluded)
	case "chutes":
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		models = executor.NewChutesExecutor(s.cfg).FetchModels(ctx, a, s.cfg)
		cancel()
		if len(models) == 0 {
			log.Warnf("chutes: using static fallback models for auth %s", a.ID)
			models = registry.GetChutesModels()
		}
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		models = registry.GetKimiModels()
		models = applyExcludedModels(models, excluded)
	case "codebuddy":
		// Pure snapshot registration: read the account's persisted catalog
		// with zero network requests. Invalid snapshots yield no models so
		// the tail below unregisters any stale entry.
		credentials, errCredentials := codebuddy.CredentialsFromMetadata(a.Metadata)
		var catalog codebuddy.Catalog
		if errCredentials == nil {
			catalog, errCredentials = codebuddy.CatalogFromMetadata(a.Metadata)
		}
		if errCredentials != nil {
			reason := "invalid credential"
			if strings.Contains(errCredentials.Error(), "catalog") {
				reason = "invalid catalog snapshot"
			}
			log.Warnf("codebuddy: skip model registration for auth %s: %s", a.ID, reason)
			models = nil
		} else {
			models = codebuddy.RegistryModels(credentials, catalog)
		}
		models = applyExcludedModels(models, excluded)
	case "xai":
		models = registry.GetXAIModels()
		if entry := resolveConfigXAIKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildXAIConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
		models = applyExcludedModels(models, excluded)
	case "cursor":
		models = registry.GetCursorModels()
		if entry := s.resolveConfigCursorKey(a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildCursorConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
		models = applyExcludedModels(models, excluded)
		log.Debugf("cursor: registerModelsForAuth provider=%s authID=%s models=%d excluded=%v", provider, a.ID, len(models), excluded)
	case "copilot", "devin":
		if provider == "copilot" {
			for _, route := range a.ActiveCopilotCatalog(time.Now()).Routes() {
				setCopilotModelDisplayName(route.Info, route.Info.ID)
				models = append(models, route.Info)
			}
		} else {
			models = registry.GetDevinModels()
		}
		for _, model := range models {
			if model != nil {
				applyModelNamespace(model, provider, model.ID, model.ID)
			}
		}
	case "meta":
		models = registry.GetMetaModels()
		if entry := resolveConfigMetaKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildMetaConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	default:
		if s.isManagedProvider(provider) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			models = executor.NewManagedProviderExecutor(provider, s.cfg).FetchModels(ctx, a, s.cfg)
			cancel()
			if len(models) == 0 {
				log.Warnf("%s: no dynamic or fallback managed-provider models for auth %s", provider, a.ID)
			}
			break
		}
		// Handle OpenAI-compatibility providers by name using config
		if cfg != nil {
			providerKey := provider
			compatName := strings.TrimSpace(a.Provider)
			isCompatAuth := false
			if compatDetected {
				if compatProviderKey != "" {
					providerKey = compatProviderKey
				}
				if compatDisplayName != "" {
					compatName = compatDisplayName
				}
				isCompatAuth = true
			}
			if strings.EqualFold(providerKey, "openai-compatibility") {
				isCompatAuth = true
				if a.Attributes != nil {
					if v := strings.TrimSpace(a.Attributes["compat_name"]); v != "" {
						compatName = v
					}
					if v := strings.TrimSpace(a.Attributes["provider_key"]); v != "" {
						providerKey = strings.ToLower(v)
						isCompatAuth = true
					}
				}
				if providerKey == "openai-compatibility" && compatName != "" {
					providerKey = strings.ToLower(compatName)
				}
			} else if a.Attributes != nil {
				if v := strings.TrimSpace(a.Attributes["compat_name"]); v != "" {
					compatName = v
					isCompatAuth = true
				}
				if v := strings.TrimSpace(a.Attributes["provider_key"]); v != "" {
					providerKey = strings.ToLower(v)
					isCompatAuth = true
				}
			}
			registerCompat := func(compat *config.OpenAICompatibility) bool {
				if compat == nil || compat.Disabled {
					return false
				}
				isCompatAuth = true
				ms := buildOpenAICompatibilityConfigModels(compat)
				if providerKey == "" {
					providerKey = "openai-compatibility"
				}
				if len(ms) > 0 {
					ms = s.appendPluginModels(providerKey, ms, nil)
					published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix))
				} else {
					ms = s.appendPluginModels(providerKey, nil, nil)
					if len(ms) > 0 {
						published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix))
					} else {
						published = s.unregisterModelsForAuthFenced(a, fence)
					}
				}
				return true
			}
			if compatCache != nil && compatCache.cfg == cfg {
				if cached, ok := compatCache.lookup(a, compatName); ok {
					isCompatAuth = true
					if providerKey == "" {
						providerKey = cached.providerKey
					}
					if providerKey == "" {
						providerKey = "openai-compatibility"
					}
					ms := cached.models
					if len(ms) > 0 {
						ms = s.appendPluginModels(providerKey, ms, nil)
						published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix))
					} else {
						ms = s.appendPluginModels(providerKey, nil, nil)
						if len(ms) > 0 {
							published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix))
						} else {
							published = s.unregisterModelsForAuthFenced(a, fence)
						}
					}
					return published
				}
			}
			if indexed := configEntryForAuthIndex(a, cfg.OpenAICompatibility); indexed != nil && openAICompatMatchesAuth(indexed.Name, indexed.BaseURL, compatName, a) && registerCompat(indexed) {
				return published
			}
			var attrBase string
			if a.Attributes != nil {
				attrBase = strings.TrimSpace(a.Attributes["base_url"])
			}
			if attrBase != "" {
				for i := range cfg.OpenAICompatibility {
					compat := &cfg.OpenAICompatibility[i]
					if openAICompatMatchesAuth(compat.Name, compat.BaseURL, compatName, a) && registerCompat(compat) {
						return published
					}
				}
			} else {
				for i := range cfg.OpenAICompatibility {
					compat := &cfg.OpenAICompatibility[i]
					if strings.EqualFold(strings.TrimSpace(compat.Name), strings.TrimSpace(compatName)) && registerCompat(compat) {
						return published
					}
				}
			}
			if isCompatAuth {
				models = s.appendPluginModels(providerKey, nil, nil)
				if len(models) > 0 {
					published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(models, a.Prefix, cfg.ForceModelPrefix))
				} else {
					// No matching provider found or models removed entirely; drop any prior registration.
					published = s.unregisterModelsForAuthFenced(a, fence)
				}
				return published
			}
		}
	}
	if ctx.Err() != nil {
		return true
	}
	key := provider
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(a.Provider))
	}
	staticModels := s.pluginModelsForProvider(key)
	if provider == "copilot" {
		// Copilot plugin routes share the account catalog's namespace and OAuth aliases.
		models = appendDistinctModels(models, s.copilotPublicPluginModels(a, staticModels))
		staticModels = nil
	}
	models = applyExcludedModels(models, excluded)
	models = applyOAuthModelAliasForAuth(cfg, provider, authKind, a.Attributes, models)
	if ctx.Err() != nil {
		return true
	}
	models = appendDistinctModels(models, applyExcludedModels(staticModels, excluded))
	if len(models) > 0 {
		models = applyOAuthSettingsForAuth(cfg, provider, authKind, models)
		published = s.registerResolvedModelsForAuthFenced(a, fence, key, applyModelPrefixes(models, a.Prefix, cfg != nil && cfg.ForceModelPrefix))
		if strings.EqualFold(strings.TrimSpace(a.Provider), "antigravity") {
			s.asyncProbeAntigravityCapabilities(ctx, a, key)
		}
		return published
	}

	published = s.unregisterModelsForAuthFenced(a, fence)
	if provider == "antigravity" {
		s.asyncProbeAntigravityCapabilities(ctx, a, key)
	}
	return published
}

// refreshModelRegistrationForAuth re-applies the latest model registration for
// one auth and reconciles any concurrent auth changes that race with the
// refresh. Callers are expected to pre-filter provider membership.
//
// Re-registration is deliberate: most providers start a fresh registry snapshot.
// Native Antigravity catalogs instead use fenced replacement to preserve quota
// and suspension state while account entitlement refreshes are pending.
func (s *Service) refreshModelRegistrationForAuth(current *coreauth.Auth) bool {
	return s.refreshModelRegistrationForAuthWithContext(context.Background(), current, nil)
}

func (s *Service) refreshModelRegistrationForAuthWithCache(current *coreauth.Auth, compatCache *openAICompatibilityRegistrationCache) bool {
	return s.refreshModelRegistrationForAuthWithContext(context.Background(), current, compatCache)
}

func (s *Service) refreshModelRegistrationForAuthWithContext(ctx context.Context, current *coreauth.Auth, compatCache *openAICompatibilityRegistrationCache) bool {
	if s == nil || s.coreManager == nil || current == nil || current.ID == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	if !current.Disabled {
		s.ensureExecutorsForAuthWithContext(ctx, current, false)
	}
	s.registerModelsForAuthWithCache(ctx, current, compatCache)
	s.reconcileRegisteredModelStates(ctx, current)
	if ctx.Err() != nil {
		return false
	}

	latest, ok := s.latestAuthForModelRegistration(current.ID)
	if !ok || latest.Disabled {
		if ok && latest != nil {
			// Conditional cleanup: only remove the registration that
			// still belongs to the disabled snapshot just observed. A
			// concurrent re-enable/re-register advances identity or
			// epoch and must not lose its newer publication.
			s.unregisterModelsForAuthFenced(latest, newModelRegistrationFence(latest, s.currentConfig()))
		}
		// If the auth is absent, applyCoreAuthRemoval owns unregistration;
		// a stale refresh must not delete a later re-registration.
		s.coreManager.RefreshSchedulerEntry(current.ID)
		return false
	}

	// Re-apply the latest auth snapshot so concurrent auth updates cannot leave
	// stale model registrations behind. This may duplicate registration work when
	// no auth fields changed, but keeps the refresh path simple and correct.
	s.ensureExecutorsForAuthWithContext(ctx, latest, false)
	s.registerModelsForAuthWithCache(ctx, latest, compatCache)
	if ctx.Err() != nil {
		return false
	}
	s.reconcileRegisteredModelStates(ctx, latest)
	s.coreManager.RefreshSchedulerEntry(current.ID)
	return true
}

// latestAuthForModelRegistration returns the latest auth snapshot regardless of
// provider membership. Callers use this after a registration attempt to restore
// whichever state currently owns the client ID in the global registry.
func (s *Service) latestAuthForModelRegistration(authID string) (*coreauth.Auth, bool) {
	if s == nil || s.coreManager == nil || authID == "" {
		return nil, false
	}
	auth, ok := s.coreManager.GetByID(authID)
	if !ok || auth == nil || auth.ID == "" {
		return nil, false
	}
	return auth, true
}

func configEntryForAuthIndex[T any](auth *coreauth.Auth, entries []T) *T {
	if auth == nil || auth.AuthSourceKind() != coreauth.AuthSourceConfig || auth.Attributes == nil {
		return nil
	}
	index, errIndex := strconv.Atoi(strings.TrimSpace(auth.Attributes[coreauth.AttributeConfigIndex]))
	if errIndex != nil || index < 0 || index >= len(entries) {
		return nil
	}
	return &entries[index]
}

func authHasConfigIndex(auth *coreauth.Auth) bool {
	if auth == nil || auth.AuthSourceKind() != coreauth.AuthSourceConfig || auth.Attributes == nil {
		return false
	}
	return strings.TrimSpace(auth.Attributes[coreauth.AttributeConfigIndex]) != ""
}

func authAPIKeyCredentials(auth *coreauth.Auth) (apiKey, baseURL string) {
	if auth == nil || auth.Attributes == nil {
		return "", ""
	}
	return strings.TrimSpace(auth.Attributes["api_key"]), strings.TrimSpace(auth.Attributes["base_url"])
}

func configBaseURLsEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	parsedA, errA := url.Parse(a)
	parsedB, errB := url.Parse(b)
	if errA != nil || errB != nil || parsedA.Scheme == "" || parsedB.Scheme == "" || parsedA.Host == "" || parsedB.Host == "" {
		return false
	}
	return strings.EqualFold(parsedA.Scheme, parsedB.Scheme) &&
		strings.EqualFold(parsedA.Host, parsedB.Host) &&
		parsedA.User.String() == parsedB.User.String() &&
		parsedA.EscapedPath() == parsedB.EscapedPath() &&
		parsedA.ForceQuery == parsedB.ForceQuery &&
		parsedA.RawQuery == parsedB.RawQuery &&
		parsedA.Fragment == parsedB.Fragment
}

func configAPIKeyMatchesConfigAuth(cfgKey, cfgBase, attrKey, attrBase string) bool {
	cfgKey = strings.TrimSpace(cfgKey)
	cfgBase = strings.TrimSpace(cfgBase)
	if attrKey == "" && attrBase == "" {
		return false
	}
	return cfgKey == attrKey && configBaseURLsEqual(cfgBase, attrBase)
}

func configAPIKeyMatchesLegacyAuth(cfgKey, cfgBase, attrKey, attrBase string) bool {
	cfgKey = strings.TrimSpace(cfgKey)
	cfgBase = strings.TrimSpace(cfgBase)
	if attrKey != "" && attrBase != "" {
		return cfgKey == attrKey && configBaseURLsEqual(cfgBase, attrBase)
	}
	if attrKey != "" {
		return cfgKey == attrKey && cfgBase == ""
	}
	return attrBase != "" && configBaseURLsEqual(cfgBase, attrBase)
}

func openAICompatMatchesAuth(entryName, entryBaseURL, expectedName string, auth *coreauth.Auth) bool {
	entryName = strings.TrimSpace(entryName)
	expectedName = strings.TrimSpace(expectedName)
	var attrBase string
	if auth != nil && auth.Attributes != nil {
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	nameMatches := false
	if entryName != "" && expectedName != "" {
		nameMatches = strings.EqualFold(entryName, expectedName)
	} else if entryName == "" && (expectedName == "" || strings.EqualFold(expectedName, "openai-compatibility")) {
		nameMatches = attrBase != ""
	}
	if !nameMatches {
		return false
	}
	if attrBase != "" {
		return configBaseURLsEqual(entryBaseURL, attrBase)
	}
	return true
}

func (s *Service) resolveConfigClaudeKey(auth *coreauth.Auth) *config.ClaudeKey {
	return resolveConfigClaudeKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigClaudeKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.ClaudeKey {
	if auth == nil || cfg == nil {
		return nil
	}
	attrKey, attrBase := authAPIKeyCredentials(auth)
	if authHasConfigIndex(auth) {
		if entry := configEntryForAuthIndex(auth, cfg.ClaudeKey); entry != nil && configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
		for i := range cfg.ClaudeKey {
			entry := &cfg.ClaudeKey[i]
			if configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
				return entry
			}
		}
		return nil
	}
	for i := range cfg.ClaudeKey {
		entry := &cfg.ClaudeKey[i]
		if configAPIKeyMatchesLegacyAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range cfg.ClaudeKey {
			entry := &cfg.ClaudeKey[i]
			if strings.TrimSpace(entry.APIKey) == attrKey {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) resolveConfigGeminiKey(auth *coreauth.Auth) *config.GeminiKey {
	return resolveConfigGeminiKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigGeminiKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.GeminiKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigGeminiKeyEntryForConfig(cfg, auth, cfg.GeminiKey)
}

func (s *Service) resolveConfigInteractionsKey(auth *coreauth.Auth) *config.GeminiKey {
	return resolveConfigInteractionsKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigInteractionsKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.GeminiKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigGeminiKeyEntryForConfig(cfg, auth, cfg.InteractionsKey)
}

func (s *Service) resolveConfigGeminiKeyEntry(auth *coreauth.Auth, entries []config.GeminiKey) *config.GeminiKey {
	return resolveConfigGeminiKeyEntryForConfig(s.currentConfig(), auth, entries)
}

func resolveConfigGeminiKeyEntryForConfig(cfg *config.Config, auth *coreauth.Auth, entries []config.GeminiKey) *config.GeminiKey {
	if auth == nil || cfg == nil {
		return nil
	}
	attrKey, attrBase := authAPIKeyCredentials(auth)
	if authHasConfigIndex(auth) {
		if entry := configEntryForAuthIndex(auth, entries); entry != nil && configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
		for i := range entries {
			entry := &entries[i]
			if configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
				return entry
			}
		}
		return nil
	}
	for i := range entries {
		entry := &entries[i]
		if configAPIKeyMatchesLegacyAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range entries {
			entry := &entries[i]
			if strings.TrimSpace(entry.APIKey) == attrKey && strings.TrimSpace(entry.BaseURL) == "" {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) resolveConfigVertexCompatKey(auth *coreauth.Auth) *config.VertexCompatKey {
	return resolveConfigVertexCompatKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigVertexCompatKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.VertexCompatKey {
	if auth == nil || cfg == nil {
		return nil
	}
	attrKey, attrBase := authAPIKeyCredentials(auth)
	if authHasConfigIndex(auth) {
		if entry := configEntryForAuthIndex(auth, cfg.VertexCompatAPIKey); entry != nil && configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
		for i := range cfg.VertexCompatAPIKey {
			entry := &cfg.VertexCompatAPIKey[i]
			if configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
				return entry
			}
		}
		return nil
	}
	for i := range cfg.VertexCompatAPIKey {
		entry := &cfg.VertexCompatAPIKey[i]
		if configAPIKeyMatchesLegacyAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range cfg.VertexCompatAPIKey {
			entry := &cfg.VertexCompatAPIKey[i]
			if strings.TrimSpace(entry.APIKey) == attrKey {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) resolveConfigCodexKey(auth *coreauth.Auth) *config.CodexKey {
	return resolveConfigCodexKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigCodexKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.CodexKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.CodexKey)
}

func (s *Service) resolveConfigXAIKey(auth *coreauth.Auth) *config.XAIKey {
	return resolveConfigXAIKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigXAIKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.XAIKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.XAIKey)
}

func (s *Service) resolveConfigMetaKey(auth *coreauth.Auth) *config.MetaKey {
	return resolveConfigMetaKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigMetaKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.MetaKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.MetaKey)
}

func resolveConfigCodexStyleKey(auth *coreauth.Auth, entries []config.CodexKey) *config.CodexKey {
	if auth == nil {
		return nil
	}
	attrKey, attrBase := authAPIKeyCredentials(auth)
	if authHasConfigIndex(auth) {
		if entry := configEntryForAuthIndex(auth, entries); entry != nil && configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
		for i := range entries {
			entry := &entries[i]
			if configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
				return entry
			}
		}
		return nil
	}
	for i := range entries {
		entry := &entries[i]
		if configAPIKeyMatchesLegacyAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range entries {
			entry := &entries[i]
			if strings.TrimSpace(entry.APIKey) == attrKey && strings.TrimSpace(entry.BaseURL) == "" {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) oauthExcludedModels(provider, authKind string) []string {
	return oauthExcludedModelsForConfig(s.currentConfig(), provider, authKind)
}

func oauthExcludedModelsForConfig(cfg *config.Config, provider, authKind string) []string {
	if cfg == nil {
		return nil
	}
	authKindKey := strings.ToLower(strings.TrimSpace(authKind))
	providerKey := strings.ToLower(strings.TrimSpace(provider))
	if authKindKey == "apikey" {
		return nil
	}
	return cfg.OAuthExcludedModels[providerKey]
}

func applyModelNamespace(model *ModelInfo, provider, nativeID, routeID string) {
	prefix := provider + "/"
	model.ID = prefix + routeID
	model.SourceModelID = prefix + nativeID
	model.MetadataModelID = nativeID
}

func setCopilotModelDisplayName(model *ModelInfo, nativeID string) {
	displayName := strings.TrimSpace(model.DisplayName)
	if displayName == "" {
		displayName = nativeID
	}
	const suffix = " (Copilot)"
	model.DisplayName = strings.TrimSuffix(displayName, suffix) + suffix
}

func (s *Service) copilotPluginExecutes() bool {
	if s.pluginHost == nil || s.coreManager == nil {
		return false
	}
	exec, _ := s.coreManager.Executor("copilot")
	return s.pluginHost.OwnsExecutor(exec)
}

func (s *Service) copilotPublicPluginModels(auth *coreauth.Auth, models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	var out []*ModelInfo
	catalog := auth.ActiveCopilotCatalog(time.Now())
	pluginExecutes := s.copilotPluginExecutes()
	for _, model := range models {
		if model == nil {
			continue
		}
		// Plugins can declare either a native ID or an already qualified route.
		// Keep exact route suffixes public, but use the base as the native ID.
		routeID := strings.TrimPrefix(strings.TrimSpace(model.ID), "copilot/")
		nativeID := strings.TrimSpace(thinking.ParseSuffix(routeID).ModelName)
		if nativeID == "" {
			continue
		}
		if _, available := catalog.Route(nativeID); pluginExecutes || available {
			clone := *model
			setCopilotModelDisplayName(&clone, nativeID)
			applyModelNamespace(&clone, "copilot", nativeID, routeID)
			out = append(out, &clone)
		}
	}
	return out
}

func applyExcludedModels(models []*ModelInfo, excluded []string) []*ModelInfo {
	if len(models) == 0 || len(excluded) == 0 {
		return models
	}

	patterns := make([]string, 0, len(excluded))
	for _, item := range excluded {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			patterns = append(patterns, strings.ToLower(trimmed))
		}
	}
	if len(patterns) == 0 {
		return models
	}

	filtered := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := strings.ToLower(strings.TrimSpace(model.ID))
		sourceID := strings.ToLower(strings.TrimSpace(model.SourceModelID))
		blocked := false
		for _, pattern := range patterns {
			if modelconfig.MatchExcludedModelPattern(pattern, modelID) || (sourceID != "" && sourceID != modelID && modelconfig.MatchExcludedModelPattern(pattern, sourceID)) {
				blocked = true
				break
			}
		}
		if !blocked {
			filtered = append(filtered, model)
		}
	}
	return filtered
}

func cloneModelInfoForCatalogRoute(model *ModelInfo) ModelInfo {
	clone := *model
	if model.NativeCapabilities != nil {
		capabilities := *model.NativeCapabilities
		if model.NativeCapabilities.WebSearch != nil {
			webSearch := *model.NativeCapabilities.WebSearch
			capabilities.WebSearch = &webSearch
		}
		clone.NativeCapabilities = &capabilities
	}
	return clone
}

func applyModelPrefixes(models []*ModelInfo, prefix string, forceModelPrefix bool) []*ModelInfo {
	trimmedPrefix := strings.TrimSpace(prefix)
	if trimmedPrefix == "" || len(models) == 0 {
		return models
	}

	// A published name can already contain the credential prefix. Preserve
	// that route when an optional prefixed copy would have the same name.
	explicitNames := make(map[string]struct{})
	if !forceModelPrefix {
		for _, model := range models {
			if model != nil && model.SourceModelID != "" {
				explicitNames[strings.TrimSpace(model.ID)] = struct{}{}
			}
		}
	}

	out := make([]*ModelInfo, 0, len(models)*2)
	seen := make(map[string]struct{}, len(models)*2)

	addModel := func(model *ModelInfo) {
		if model == nil {
			return
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		out = append(out, model)
	}

	for _, model := range models {
		if model == nil {
			continue
		}
		baseID := strings.TrimSpace(model.ID)
		if baseID == "" {
			continue
		}
		if !forceModelPrefix || trimmedPrefix == baseID {
			addModel(model)
		}
		prefixedID := trimmedPrefix + "/" + baseID
		if _, exists := explicitNames[prefixedID]; exists {
			continue
		}
		clone := cloneModelInfoForCatalogRoute(model)
		clone.ID = prefixedID
		if clone.MetadataModelID == "" {
			clone.MetadataModelID = baseID
		}
		if clone.Name != "" {
			clone.Name = rewriteModelInfoName(clone.Name, baseID, clone.ID)
		}
		addModel(&clone)
	}
	return out
}

type modelEntry interface {
	GetName() string
	GetAlias() string
	GetDisplayName() string
	GetThinking() *registry.ThinkingSupport
}

type modelMaxContextLengthEntry interface {
	GetMaxContextLength() int
}

type modelCompatEntry interface {
	GetIsCompat() bool
}

func buildConfiguredModelInfo(model modelEntry, ownedBy, modelType string, created int64, fallbackDisplayName string, userDefined bool) *ModelInfo {
	name := strings.TrimSpace(model.GetName())
	alias := strings.TrimSpace(model.GetAlias())
	if alias == "" {
		alias = name
	}
	if alias == "" {
		return nil
	}
	displayName := strings.TrimSpace(model.GetDisplayName())
	if displayName == "" {
		displayName = fallbackDisplayName
	}
	if displayName == "" {
		displayName = alias
	}
	metadataModelID := name
	if metadataModelID == "" {
		metadataModelID = alias
	}
	info := &ModelInfo{
		ID:              alias,
		MetadataModelID: metadataModelID,
		Object:          "model",
		Created:         created,
		OwnedBy:         ownedBy,
		Type:            modelType,
		DisplayName:     displayName,
		UserDefined:     userDefined,
	}
	if maxContextModel, okMaxContext := any(model).(modelMaxContextLengthEntry); okMaxContext {
		if maxContextLength := maxContextModel.GetMaxContextLength(); maxContextLength > 0 {
			info.ContextLength = maxContextLength
			info.MaxContextLength = maxContextLength
		}
	}
	if compatModel, okCompat := any(model).(modelCompatEntry); okCompat {
		info.IsCompat = compatModel.GetIsCompat()
	}
	return info
}

func buildOpenAICompatibilityConfigModels(compat *config.OpenAICompatibility) []*ModelInfo {
	if compat == nil || len(compat.Models) == 0 {
		return nil
	}
	now := time.Now().Unix()
	models := make([]*ModelInfo, 0, len(compat.Models))
	for i := range compat.Models {
		model := compat.Models[i]
		modelType := "openai-compatibility"
		if model.Image {
			modelType = registry.OpenAIImageModelType
		}
		info := buildConfiguredModelInfo(model, compat.Name, modelType, now, strings.TrimSpace(model.Alias), false)
		if info == nil {
			continue
		}
		thinkingSupport := model.Thinking
		if thinkingSupport == nil && !model.Image {
			thinkingSupport = &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
		}
		if model.Thinking != nil {
			info.ExplicitThinking = true
		}
		if len(model.InputModalities) > 0 {
			info.ExplicitInputModalities = true
		}
		info.Thinking = modelconfig.NormalizeThinkingSupport(thinkingSupport)
		info.SupportedInputModalities = normalizeCompatConfigModalities(model.InputModalities)
		info.SupportedOutputModalities = normalizeCompatConfigModalities(model.OutputModalities)
		models = append(models, info)
	}
	return models
}

func normalizeCompatConfigModalities(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		modality := strings.ToLower(strings.TrimSpace(item))
		if modality == "" {
			continue
		}
		if _, exists := seen[modality]; exists {
			continue
		}
		seen[modality] = struct{}{}
		out = append(out, modality)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildConfigModels[T modelEntry](models []T, ownedBy, modelType, metadataChannel string) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	now := time.Now().Unix()
	out := make([]*ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for i := range models {
		model := models[i]
		name := strings.TrimSpace(model.GetName())
		info := buildConfiguredModelInfo(model, ownedBy, modelType, now, name, true)
		if info == nil {
			continue
		}
		alias := info.ID
		key := strings.ToLower(alias)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if model.GetThinking() != nil {
			info.ExplicitThinking = true
		}
		if resolved := modelconfig.ResolveModelInfo(name, modelType, model.GetThinking()); resolved.Thinking != nil {
			info.Thinking = resolved.Thinking
		}
		if staticInfo := registry.LookupStaticModelInfoByChannel(name, metadataChannel); staticInfo != nil && staticInfo.NativeCapabilities != nil {
			info.NativeCapabilities = cloneModelInfoForCatalogRoute(staticInfo).NativeCapabilities
		}
		out = append(out, info)
	}
	return out
}

func buildVertexCompatConfigModels(entry *config.VertexCompatKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	models := buildConfigModels(entry.Models, "google", "vertex", "vertex")
	for _, info := range models {
		for _, configured := range entry.Models {
			name := strings.TrimSpace(configured.Name)
			id := strings.TrimSpace(configured.Alias)
			if id == "" {
				id = name
			}
			if !strings.EqualFold(info.ID, id) {
				continue
			}
			if publisher, model, ok := strings.Cut(helps.NormalizeVertexOpenAPIModel(name), "/"); ok && strings.TrimSpace(publisher) != "" && strings.TrimSpace(model) != "" && !strings.EqualFold(strings.TrimSpace(publisher), "google") {
				info.OwnedBy = strings.TrimSpace(publisher)
			}
			openAPI := helps.IsVertexOpenAPIModel(name)
			if configured.OpenAPI != nil {
				openAPI = *configured.OpenAPI
			} else if entry.OpenAPI != nil {
				openAPI = *entry.OpenAPI
			}
			if openAPI && info.Thinking == nil {
				info.Thinking = &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
			}
			break
		}
	}
	return models
}

func appendVertexServiceAccountModels(cfg *config.Config, a *coreauth.Auth, baseModels []*ModelInfo) []*ModelInfo {
	if a == nil {
		return baseModels
	}
	seen := make(map[string]struct{}, len(baseModels))
	for _, model := range baseModels {
		if model == nil {
			continue
		}
		if id := strings.ToLower(strings.TrimSpace(model.ID)); id != "" {
			seen[id] = struct{}{}
		}
	}

	var extraNames []string
	addName := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		extraNames = append(extraNames, trimmed)
	}

	if a.Attributes != nil {
		if raw := strings.TrimSpace(a.Attributes["openapi_models"]); raw != "" {
			for _, part := range strings.Split(raw, ",") {
				addName(part)
			}
		}
	}
	if a.Metadata != nil {
		for _, key := range []string{"openapi_models", "openapi-models", "models"} {
			raw, ok := a.Metadata[key]
			if !ok || raw == nil {
				continue
			}
			switch v := raw.(type) {
			case string:
				for _, part := range strings.Split(v, ",") {
					addName(part)
				}
			case []string:
				for _, item := range v {
					addName(item)
				}
			case []any:
				for _, item := range v {
					switch elem := item.(type) {
					case string:
						addName(elem)
					case map[string]any:
						if name, okName := elem["name"].(string); okName {
							addName(name)
						}
					}
				}
			}
		}
	}

	for _, aliasEntry := range oauthModelAliasesForAuth(cfg, "vertex", a.Attributes) {
		addName(aliasEntry.Name)
	}

	if len(extraNames) == 0 {
		return baseModels
	}

	now := time.Now().Unix()
	out := make([]*ModelInfo, 0, len(baseModels)+len(extraNames))
	out = append(out, baseModels...)
	for _, name := range extraNames {
		ownedBy := "google"
		if publisher, _, ok := strings.Cut(helps.NormalizeVertexOpenAPIModel(name), "/"); ok && strings.TrimSpace(publisher) != "" {
			ownedBy = strings.TrimSpace(publisher)
		}
		info := &ModelInfo{
			ID:              name,
			MetadataModelID: name,
			Object:          "model",
			Created:         now,
			OwnedBy:         ownedBy,
			Type:            "vertex",
			DisplayName:     name,
			UserDefined:     true,
			Thinking:        &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		}
		if resolved := modelconfig.ResolveModelInfo(name, "vertex", nil); resolved.Thinking != nil {
			info.Thinking = resolved.Thinking
		}
		out = append(out, info)
	}
	return out
}

func buildGeminiConfigModels(entry *config.GeminiKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "google", "gemini", "gemini")
}

func buildClaudeConfigModels(entry *config.ClaudeKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "anthropic", "claude", "claude")
}

func buildXAIConfigModels(entry *config.XAIKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "xai", "xai", "xai")
}

func buildMetaConfigModels(entry *config.MetaKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "meta", "meta", "meta")
}

func buildCodexConfigModels(entry *config.CodexKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	if len(entry.Models) == 0 {
		models := registry.GetCodexProModels()
		for _, model := range models {
			if model != nil {
				model.SupportConfigurationUpdate = false
			}
		}
		return models
	}

	models := buildConfigModels(entry.Models, "openai", "openai", "codex")
	configuredDisplayNames := make(map[string]string, len(entry.Models))
	configuredConfigurationUpdates := make(map[string]bool, len(entry.Models))
	seenConfiguredModels := make(map[string]struct{}, len(entry.Models))
	for i := range entry.Models {
		model := entry.Models[i]
		alias := strings.TrimSpace(model.Alias)
		if alias == "" {
			alias = strings.TrimSpace(model.Name)
		}
		if alias == "" {
			continue
		}
		key := strings.ToLower(alias)
		if _, exists := seenConfiguredModels[key]; exists {
			continue
		}
		seenConfiguredModels[key] = struct{}{}
		configuredConfigurationUpdates[key] = model.SupportConfigurationUpdate

		displayName := strings.TrimSpace(model.DisplayName)
		if displayName != "" {
			configuredDisplayNames[key] = displayName
		}
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		key := strings.ToLower(model.ID)
		if displayName, ok := configuredDisplayNames[key]; ok {
			model.DisplayName = displayName
		}
		model.SupportConfigurationUpdate = configuredConfigurationUpdates[key]
	}
	return models
}

func rewriteModelInfoName(name, oldID, newID string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return name
	}
	oldID = strings.TrimSpace(oldID)
	newID = strings.TrimSpace(newID)
	if oldID == "" || newID == "" {
		return name
	}
	if oldID == newID {
		return name
	}
	if strings.EqualFold(trimmed, oldID) {
		return newID
	}
	if strings.HasSuffix(trimmed, "/"+oldID) {
		prefix := strings.TrimSuffix(trimmed, oldID)
		return prefix + newID
	}
	if trimmed == "models/"+oldID {
		return "models/" + newID
	}
	return name
}

func applyOAuthModelAlias(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	return applyOAuthModelAliasForAuth(cfg, provider, authKind, nil, models)
}

func applyOAuthModelAliasForAuth(cfg *config.Config, provider, authKind string, attributes map[string]string, models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return models
	}
	channel := coreauth.OAuthModelAliasChannel(provider, authKind)
	if channel == "" {
		return models
	}
	aliases := oauthModelAliasesForAuth(cfg, channel, attributes)
	if len(aliases) == 0 {
		return models
	}
	return applyOAuthModelAliasEntries(aliases, models)
}

func oauthModelAliasesForAuth(cfg *config.Config, channel string, attributes map[string]string) []config.OAuthModelAlias {
	perAuthAliases := coreauth.OAuthModelAliasesFromAttributes(attributes)
	if cfg == nil || len(cfg.OAuthModelAlias) == 0 {
		return perAuthAliases
	}
	globalAliases := cfg.OAuthModelAlias[channel]
	if len(perAuthAliases) == 0 {
		return globalAliases
	}
	if len(globalAliases) == 0 {
		return perAuthAliases
	}
	out := make([]config.OAuthModelAlias, 0, len(perAuthAliases)+len(globalAliases))
	seenAlias := make(map[string]struct{}, len(perAuthAliases)+len(globalAliases))
	add := func(aliases []config.OAuthModelAlias) {
		for _, entry := range aliases {
			alias := strings.TrimSpace(entry.Alias)
			if alias == "" {
				continue
			}
			key := strings.ToLower(alias)
			if _, exists := seenAlias[key]; exists {
				continue
			}
			seenAlias[key] = struct{}{}
			out = append(out, entry)
		}
	}
	add(perAuthAliases)
	add(globalAliases)
	return out
}

func applyOAuthModelAliasEntries(aliases []config.OAuthModelAlias, models []*ModelInfo) []*ModelInfo {
	type aliasEntry struct {
		alias       string
		displayName string
		fork        bool
	}

	forward := make(map[string][]aliasEntry, len(aliases))
	for i := range aliases {
		name := strings.TrimSpace(aliases[i].Name)
		alias := strings.TrimSpace(aliases[i].Alias)
		if name == "" || alias == "" {
			continue
		}
		if name == alias {
			continue
		}
		key := strings.ToLower(name)
		forward[key] = append(forward[key], aliasEntry{
			alias:       alias,
			displayName: strings.TrimSpace(aliases[i].DisplayName),
			fork:        aliases[i].Fork,
		})
	}
	if len(forward) == 0 {
		return models
	}

	out := make([]*ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		entries := forward[key]
		if len(entries) == 0 {
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, model)
			continue
		}

		keepOriginal := false
		for _, entry := range entries {
			if entry.fork {
				keepOriginal = true
				break
			}
		}
		if keepOriginal {
			if _, exists := seen[id]; !exists {
				seen[id] = struct{}{}
				out = append(out, model)
			}
		}

		addedAlias := false
		for _, entry := range entries {
			mappedID := strings.TrimSpace(entry.alias)
			if mappedID == "" {
				continue
			}
			if mappedID == id {
				continue
			}
			if _, exists := seen[mappedID]; exists {
				continue
			}
			seen[mappedID] = struct{}{}
			clone := cloneModelInfoForCatalogRoute(model)
			clone.ID = mappedID
			clone.OAuthAlias = mappedID
			clone.OAuthAliasSource = id
			if clone.MetadataModelID == "" {
				clone.MetadataModelID = id
			}
			if entry.displayName != "" {
				clone.DisplayName = entry.displayName
			}
			if clone.Name != "" {
				clone.Name = rewriteModelInfoName(clone.Name, id, mappedID)
			}
			out = append(out, &clone)
			addedAlias = true
		}

		if !keepOriginal && !addedAlias {
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, model)
		}
	}
	return out
}

func buildCursorConfigModels(entry *config.CursorKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "cursor", "cursor", "cursor")
}

func (s *Service) resolveConfigCursorKey(auth *coreauth.Auth) *config.CursorKey {
	if auth == nil || s.cfg == nil || auth.Attributes == nil {
		return nil
	}
	attrKey := strings.TrimSpace(auth.Attributes["api_key"])
	if attrKey == "" {
		return nil
	}
	for i := range s.cfg.CursorKey {
		entry := &s.cfg.CursorKey[i]
		if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
			return entry
		}
	}
	return nil
}

// applyChutesModelPriority re-evaluates Chutes model visibility based on current registry state.
// Priority filtering applies only to non-prefixed model IDs; chutes- prefixed aliases are always retained.
func (s *Service) applyChutesModelPriority() {
	s.applyProviderModelPriority("chutes", registry.ChutesModelPrefix)
}

func (s *Service) applyManagedProviderModelPriorities() {
	s.applyChutesModelPriority()
	for _, provider := range s.managedProviders() {
		s.applyProviderModelPriority(config.ManagedProviderName(provider), config.ManagedProviderPrefix(provider))
	}
}

func (s *Service) applyProviderModelPriority(providerName, explicitPrefix string) {
	if s.coreManager == nil {
		return
	}
	reg := registry.GetGlobalRegistry()
	providerName = strings.ToLower(strings.TrimSpace(providerName))

	for _, a := range s.coreManager.List() {
		if strings.ToLower(strings.TrimSpace(a.Provider)) != providerName {
			continue
		}

		priority := "fallback"
		if a.Attributes != nil {
			if p := strings.TrimSpace(a.Attributes["priority"]); p != "" {
				priority = p
			}
		}

		if priority == "primary" {
			continue // Keep all models
		}

		models := reg.GetModelsForClient(a.ID)
		if len(models) == 0 {
			continue
		}

		filtered := make([]*registry.ModelInfo, 0, len(models))
		for _, m := range models {
			// Always retain provider-prefixed aliases (explicit routing handles).
			if isManagedProviderExplicitModelID(m.ID, explicitPrefix) {
				filtered = append(filtered, m)
				continue
			}

			// For non-prefixed IDs, check if other providers exist
			providers := reg.GetModelProviders(m.ID)
			hasOtherProvider := false
			for _, p := range providers {
				if p != providerName {
					hasOtherProvider = true
					break
				}
			}

			// fallback: hide if another provider has this model
			if !hasOtherProvider {
				filtered = append(filtered, m)
			}
		}

		// Always re-register (never unregister) to preserve explicit aliases.
		if len(filtered) != len(models) {
			log.Debugf("%s priority: filtered %d -> %d models for auth %s", providerName, len(models), len(filtered), a.ID)
			reg.RegisterClient(a.ID, providerName, filtered)
		}
	}
}

func isManagedProviderExplicitModelID(modelID, providerPrefix string) bool {
	modelID = strings.TrimSpace(modelID)
	providerPrefix = strings.TrimSpace(providerPrefix)
	if modelID == "" || providerPrefix == "" {
		return false
	}
	if strings.HasPrefix(modelID, providerPrefix) {
		return true
	}
	for _, protocolPrefix := range []string{
		registry.ManagedProviderAnthropicProtocolPrefix,
		registry.ManagedProviderOpenAIProtocolPrefix,
		registry.ManagedProviderOpenAIResponsesProtocolPrefix,
		registry.ManagedProviderOpenAICompletionsProtocolPrefix,
	} {
		if strings.HasPrefix(modelID, protocolPrefix+providerPrefix) {
			return true
		}
	}
	return false
}

func applyOAuthSettings(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	return applyOAuthSettingsForAuth(cfg, provider, authKind, models)
}

func applyOAuthSettingsForAuth(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return models
	}
	channel := coreauth.OAuthModelAliasChannel(provider, authKind)
	if channel == "" {
		return models
	}
	settings := oauthSettingsForAuth(cfg, channel)
	if len(settings) == 0 {
		return models
	}
	return applyOAuthSettingEntries(settings, models)
}

func oauthSettingsForAuth(cfg *config.Config, channel string) []config.OAuthModelSetting {
	if cfg == nil || len(cfg.OAuthSettings) == 0 {
		return nil
	}
	return cfg.OAuthSettings[channel]
}

func applyOAuthSettingEntries(settings []config.OAuthModelSetting, models []*ModelInfo) []*ModelInfo {
	if len(settings) == 0 || len(models) == 0 {
		return models
	}
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		setting := config.ResolveOAuthModelSetting(settings, model.ID, model.MetadataModelID, model.Name, model.SourceModelID)
		if setting != nil && setting.MaxContextLength > 0 {
			clone := *model
			clone.ContextLength = setting.MaxContextLength
			clone.MaxContextLength = setting.MaxContextLength
			out = append(out, &clone)
		} else {
			out = append(out, model)
		}
	}
	return out
}
