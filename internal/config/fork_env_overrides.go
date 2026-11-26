package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
)

// applyEnvOverrides applies the fork's environment-variable overrides (mostly
// used by Railway deployments) on top of the parsed YAML configuration. It runs
// only for runtime loads, never for upload preparation, so env-sourced values
// are not written back to the config file. Sanitizers run afterwards.
func (cfg *Config) applyEnvOverrides(optional bool) error {
	// Outbound proxy priority:
	// 1) OUTBOUND_PROXY_URL (explicit project env var)
	// 2) HTTPS_PROXY / HTTP_PROXY (only if YAML proxy-url is unset)
	// 3) YAML proxy-url
	if env := strings.TrimSpace(os.Getenv("OUTBOUND_PROXY_URL")); env != "" {
		cfg.ProxyURL = env
	} else if strings.TrimSpace(cfg.ProxyURL) == "" {
		if env := strings.TrimSpace(os.Getenv("HTTPS_PROXY")); env != "" {
			cfg.ProxyURL = env
		} else if env := strings.TrimSpace(os.Getenv("HTTP_PROXY")); env != "" {
			cfg.ProxyURL = env
		}
	}

	// OUTBOUND_PROXY_SERVICES is a comma-separated allowlist of service names
	// that should use the global outbound proxy. Empty/unset applies to all.
	if env := strings.TrimSpace(os.Getenv("OUTBOUND_PROXY_SERVICES")); env != "" {
		cfg.ProxyServices = cfg.ProxyServices[:0]
		for _, p := range strings.Split(env, ",") {
			if v := strings.TrimSpace(p); v != "" {
				cfg.ProxyServices = append(cfg.ProxyServices, strings.ToLower(v))
			}
		}
	}

	// STREAMING_KEEPALIVE_SECONDS sets how often the server emits SSE heartbeats.
	if env := strings.TrimSpace(os.Getenv("STREAMING_KEEPALIVE_SECONDS")); env != "" {
		if seconds, errParse := strconv.Atoi(env); errParse == nil && seconds > 0 {
			cfg.Streaming.KeepAliveSeconds = seconds
		}
	}

	// VERBOSE_LOGGING enables debug-level logging and request/response capture.
	if env := strings.TrimSpace(os.Getenv("VERBOSE_LOGGING")); env != "" {
		switch strings.ToLower(env) {
		case "true", "1", "yes", "y", "on":
			cfg.Debug = true
			cfg.RequestLog = true
		}
	}

	// STREAMING_DISABLE_PROXY_BUFFERING adds X-Accel-Buffering: no to SSE responses.
	if env := strings.TrimSpace(os.Getenv("STREAMING_DISABLE_PROXY_BUFFERING")); env != "" {
		switch strings.ToLower(env) {
		case "true", "1", "yes", "y", "on":
			cfg.Streaming.DisableProxyBuffering = true
		default:
			cfg.Streaming.DisableProxyBuffering = false
		}
	}

	// PASSTHRU_MODELS_JSON: JSON array matching []PassthruRoute.
	if env := strings.TrimSpace(os.Getenv("PASSTHRU_MODELS_JSON")); env != "" {
		var routes []PassthruRoute
		if errUnmarshal := json.Unmarshal([]byte(env), &routes); errUnmarshal != nil {
			if !optional {
				return fmt.Errorf("failed to parse PASSTHRU_MODELS_JSON: %w", errUnmarshal)
			}
		} else {
			cfg.Passthru = mergePassthruRoutes(cfg.Passthru, routes)
		}
	}
	for _, route := range cfg.Passthru {
		for _, protocol := range route.Protocols {
			switch protocol {
			case "claude", "openai", "responses":
			default:
				return fmt.Errorf("unsupported passthru protocol %q for %s", protocol, route.Model)
			}
		}
	}

	// Chutes configuration.
	if env := strings.TrimSpace(os.Getenv("CHUTES_API_KEY")); env != "" {
		cfg.Chutes.APIKey = env
	}
	if env := strings.TrimSpace(os.Getenv("CHUTES_BASE_URL")); env != "" {
		cfg.Chutes.BaseURL = env
	}
	if env := strings.TrimSpace(os.Getenv("CHUTES_MODELS")); env != "" {
		cfg.Chutes.Models = splitAndTrim(env)
	}
	if env := strings.TrimSpace(os.Getenv("CHUTES_MODELS_EXCLUDE")); env != "" {
		cfg.Chutes.ModelsExclude = splitAndTrim(env)
	}
	if env := strings.TrimSpace(os.Getenv("CHUTES_PRIORITY")); env != "" {
		cfg.Chutes.Priority = strings.ToLower(env)
	}
	if env := strings.TrimSpace(os.Getenv("CHUTES_TEE_PREFERENCE")); env != "" {
		cfg.Chutes.TEEPreference = strings.ToLower(env)
	}
	if env := strings.TrimSpace(os.Getenv("CHUTES_PROXY_URL")); env != "" {
		cfg.Chutes.ProxyURL = env
	}
	if env := strings.TrimSpace(os.Getenv("CHUTES_MAX_RETRIES")); env != "" {
		if parsed, errParse := strconv.Atoi(env); errParse == nil {
			if parsed < 0 {
				parsed = 0
			}
			cfg.Chutes.MaxRetries = parsed
		}
	}
	if env := strings.TrimSpace(os.Getenv("CHUTES_RETRY_BACKOFF")); env != "" {
		cfg.Chutes.RetryBackoff = env
	}

	// Generic managed providers. Env wins by provider name.
	if env := strings.TrimSpace(os.Getenv("MANAGED_PROVIDERS_JSON")); env != "" {
		var providers []ManagedProviderConfig
		if errUnmarshal := json.Unmarshal([]byte(env), &providers); errUnmarshal != nil {
			if !optional {
				return fmt.Errorf("failed to parse MANAGED_PROVIDERS_JSON: %w", errUnmarshal)
			}
		} else {
			cfg.ManagedProviders = MergeManagedProviders(cfg.ManagedProviders, providers)
		}
	}

	if env := strings.TrimSpace(os.Getenv("SECRET_DLP_DEFAULT_PROVIDER_POLICY")); env != "" {
		cfg.SecretDLP.DefaultProviderPolicy = strings.ToLower(env)
	}
	if env := strings.TrimSpace(os.Getenv("SECRET_DLP_PROVIDER_OVERRIDES")); env != "" {
		cfg.SecretDLP.ProviderOverrides = mergeStringMap(cfg.SecretDLP.ProviderOverrides, parseKeyValueList(env))
	}

	// Cursor API key. Must run before SanitizeCursorKeys.
	if env := strings.TrimSpace(os.Getenv("CURSOR_API_KEY")); env != "" {
		found := false
		for i := range cfg.CursorKey {
			if strings.TrimSpace(cfg.CursorKey[i].APIKey) != "" {
				found = true
				break
			}
		}
		if !found {
			cfg.CursorKey = append(cfg.CursorKey, CursorKey{APIKey: env})
		}
	}

	// OAUTH_PROXY_POOL: "provider1=url1,url2;provider2=url3". Env entries are
	// merged into YAML oauth-proxy-pool values; env wins on key collision.
	if env := strings.TrimSpace(os.Getenv("OAUTH_PROXY_POOL")); env != "" {
		if cfg.OAuthProxyPool == nil {
			cfg.OAuthProxyPool = make(map[string]string)
		}
		for _, pair := range strings.Split(env, ";") {
			pair = strings.TrimSpace(pair)
			eqIdx := strings.Index(pair, "=")
			if eqIdx < 0 {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(pair[:eqIdx]))
			val := strings.TrimSpace(pair[eqIdx+1:])
			if key != "" && val != "" {
				cfg.OAuthProxyPool[key] = val
			}
		}
	}
	return nil
}

// sanitizeForkStartupConfig normalizes fork-only configuration sections. It is
// part of the shared sanitize pipeline so runtime loads and byte parses agree.
func (cfg *Config) sanitizeForkStartupConfig() {
	for i := range cfg.Passthru {
		cfg.Passthru[i].Headers = NormalizeHeaders(cfg.Passthru[i].Headers)
	}
	cfg.OAuthProxyPool = NormalizeOAuthProxyPool(cfg.OAuthProxyPool)
	cfg.ManagedProviders = NormalizeManagedProviders(cfg.ManagedProviders)
	cfg.SecretDLP.DefaultProviderPolicy = strings.ToLower(strings.TrimSpace(cfg.SecretDLP.DefaultProviderPolicy))
	cfg.SecretDLP.ProviderOverrides = normalizeStringMap(cfg.SecretDLP.ProviderOverrides)
}

// ParseRuntimeConfigBytes parses data exactly as a runtime load would see it,
// including environment overrides and retry-policy validation, without
// touching any file. Management saves use it so a document that the next
// reload would reject is refused before it replaces the saved config.
func ParseRuntimeConfigBytes(data []byte) (*Config, error) {
	parsed, err := validateStartupConfig(data, false)
	if err != nil {
		return nil, err
	}
	if errHash := parsed.hashManagementSecret(); errHash != nil {
		return nil, errHash
	}
	if errEnv := parsed.cfg.applyEnvOverrides(false); errEnv != nil {
		return nil, errEnv
	}
	parsed.cfg.sanitizeStartupConfig()
	if errRetry := parsed.cfg.loadRetryPolicies(); errRetry != nil {
		return nil, errRetry
	}
	return parsed.cfg, nil
}
