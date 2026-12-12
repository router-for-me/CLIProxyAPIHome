package config

import (
	"encoding/json"
	"strings"

	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"gopkg.in/yaml.v3"
)

// VertexCompatKey represents the configuration for Vertex AI-compatible API keys.
// This supports third-party services that use Vertex AI-style endpoint paths
// (/publishers/google/models/{model}:streamGenerateContent) but authenticate
// with simple API keys instead of Google Cloud service account credentials.
//
// Example services: zenmux.ai and similar Vertex-compatible providers.
type VertexCompatKey struct {
	CredentialConfig `yaml:",inline" json:"-"`
	// ID is the immutable credential identity.
	ID string `yaml:"id,omitempty" json:"id,omitempty"`
	// UUID is accepted for backward-compatible input and normalized to ID.
	UUID string `yaml:"uuid,omitempty" json:"uuid,omitempty"`
	// APIKey is the authentication key for accessing the Vertex-compatible API.
	// Maps to the x-goog-api-key header.
	APIKey string `yaml:"api-key" json:"api-key"`

	// Priority controls selection preference when multiple credentials match.
	// Higher values are preferred; defaults to 0.
	Priority int `yaml:"priority,omitempty" json:"priority,omitempty"`

	// Prefix optionally namespaces model aliases for this credential (e.g., "teamA/vertex-pro").
	Prefix string `yaml:"prefix,omitempty" json:"prefix,omitempty"`

	// BaseURL optionally overrides the Vertex-compatible API endpoint.
	// The executor will append "/v1/publishers/google/models/{model}:action" to this.
	// When empty, requests fall back to the default Vertex API base URL.
	BaseURL string `yaml:"base-url,omitempty" json:"base-url,omitempty"`

	// ProxyURL optionally overrides the global proxy for this API key.
	ProxyURL string `yaml:"proxy-url,omitempty" json:"proxy-url,omitempty"`

	// Headers optionally adds extra HTTP headers for requests sent with this key.
	// Commonly used for cookies, user-agent, and other authentication headers.
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`

	// Models defines the model configurations including aliases for routing.
	Models []VertexCompatModel `yaml:"models,omitempty" json:"models,omitempty"`

	// ExcludedModels lists model IDs that should be excluded for this provider.
	ExcludedModels []string `yaml:"excluded-models,omitempty" json:"excluded-models,omitempty"`

	// DisableCooling overrides the global cooling policy for this credential when set.
	// True disables request-error and quota cooldowns; false explicitly enables them.
	DisableCooling *bool `yaml:"disable-cooling,omitempty" json:"disable-cooling,omitempty"`

	// RequestRetry optionally overrides the global number of additional retry rounds.
	// Nil or a negative value inherits the global setting; zero disables additional rounds.
	RequestRetry *int `yaml:"request-retry,omitempty" json:"request-retry,omitempty"`

	// Settings shared with CPA V8.
	Weight *int `yaml:"weight,omitempty" json:"weight,omitempty"`
}

// GetAPIKey returns an api key.
func (k VertexCompatKey) GetAPIKey() string { return k.APIKey }

// GetBaseURL returns a base url.
func (k VertexCompatKey) GetBaseURL() string { return k.BaseURL }

// GetPrefix returns a model prefix.
func (k VertexCompatKey) GetPrefix() string { return k.Prefix }

// GetProxyURL returns a proxy url.
func (k VertexCompatKey) GetProxyURL() string { return k.ProxyURL }

// VertexCompatModel defines the complete Vertex-compatible model configuration shared with CPA.
type VertexCompatModel struct {
	// Name is the actual model name used by the external provider.
	Name string `yaml:"name" json:"name"`

	// Alias is the model name alias that clients will use to reference this model.
	Alias string `yaml:"alias" json:"alias"`

	// Settings shared with CPA V8.
	DisplayName      string                    `yaml:"display-name,omitempty" json:"display-name,omitempty"`
	MaxContextLength int                       `yaml:"max-context-length,omitempty" json:"max-context-length,omitempty"`
	ForceMapping     bool                      `yaml:"force-mapping,omitempty" json:"force-mapping,omitempty"`
	OpenAPI          *bool                     `yaml:"openapi,omitempty" json:"openapi,omitempty"`
	Thinking         *registry.ThinkingSupport `yaml:"thinking,omitempty" json:"thinking,omitempty"`
}

// GetName returns a name.
func (m VertexCompatModel) GetName() string { return m.Name }

// GetAlias returns an alias.
func (m VertexCompatModel) GetAlias() string { return m.Alias }

// GetDisplayName returns a display name.
func (m VertexCompatModel) GetDisplayName() string { return m.DisplayName }

// GetMaxContextLength returns the configured context window override.
func (m VertexCompatModel) GetMaxContextLength() int { return m.MaxContextLength }

// GetForceMapping returns whether response model fields should be rewritten.
func (m VertexCompatModel) GetForceMapping() bool { return m.ForceMapping }

// GetThinking returns configured reasoning capabilities.
func (m VertexCompatModel) GetThinking() *registry.ThinkingSupport { return m.Thinking }

// SanitizeVertexCompatKeys deduplicates and normalizes Vertex-compatible API key credentials.
func (cfg *Config) SanitizeVertexCompatKeys() {
	if cfg == nil {
		return
	}

	seen := make(map[string]struct{}, len(cfg.VertexCompatAPIKey))
	out := cfg.VertexCompatAPIKey[:0]
	for i := range cfg.VertexCompatAPIKey {
		entry := cfg.VertexCompatAPIKey[i]
		entry.APIKey = strings.TrimSpace(entry.APIKey)
		if entry.APIKey == "" {
			continue
		}
		entry.Prefix = normalizeModelPrefix(entry.Prefix)
		entry.BaseURL = strings.TrimSpace(entry.BaseURL)
		entry.ProxyURL = strings.TrimSpace(entry.ProxyURL)
		entry.Headers = NormalizeHeaders(entry.Headers)
		entry.ExcludedModels = NormalizeExcludedModels(entry.ExcludedModels)

		// Sanitize models: remove entries without valid alias
		sanitizedModels := make([]VertexCompatModel, 0, len(entry.Models))
		for _, model := range entry.Models {
			model.Alias = strings.TrimSpace(model.Alias)
			model.Name = strings.TrimSpace(model.Name)
			if model.Alias != "" && model.Name != "" {
				sanitizedModels = append(sanitizedModels, model)
			}
		}
		entry.Models = sanitizedModels

		// Retain distinct model and execution options even for the same endpoint.
		raw, _ := yaml.Marshal(entry)
		var options map[string]any
		_ = yaml.Unmarshal(raw, &options)
		delete(options, "id")
		delete(options, "uuid")
		encoded, _ := json.Marshal(options)
		uniqueKey := entry.APIKey + "|" + entry.BaseURL + "\x00" + string(encoded)
		if _, exists := seen[uniqueKey]; exists {
			continue
		}
		seen[uniqueKey] = struct{}{}
		out = append(out, entry)
	}
	cfg.VertexCompatAPIKey = out
}
