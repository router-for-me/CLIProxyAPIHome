package config

import (
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials"
)

// HomeCredentialConfigMetadataKey is private persistence data, never a CPA payload.
const HomeCredentialConfigMetadataKey = "home_config"

// HomeCredentialGroupMetadataKey records the V8 editing scope on its owning auth.
const HomeCredentialGroupMetadataKey = "home_v8_group"

// These fields are stored authoritatively on auth records, not in CPA options.
var HomeCredentialFields = [...]string{"id", "uuid", "api-key", "base-url", "proxy-url", "prefix", "priority", "headers", "excluded-models", "disable-cooling", "request-retry", "name", "disabled"}

// CredentialConfig retains the complete credential subtree, including models and
// cloak settings. Credential fields project Home scheduling policy, while model
// definitions retain the complete model configuration shared with CPA.
type CredentialConfig struct {
	RawConfig  map[string]any `yaml:"-" json:"-"`
	GroupScope map[string]any `yaml:"-" json:"-"`
}

func (c *CredentialConfig) SetConfigTree(tree map[string]any) { c.RawConfig = tree }

func (c CredentialConfig) V8GroupScope() map[string]any { return c.GroupScope }

// CredentialUsesDefaultBaseURL distinguishes omitted endpoints from explicit
// overrides, even when both originally resolved to the same URL. Older grouped
// rows also retain this information in their source group. Flat legacy rows
// without a source marker must keep their persisted endpoint.
func CredentialUsesDefaultBaseURL(metadata map[string]any) bool {
	tree, _ := metadata[HomeCredentialConfigMetadataKey].(map[string]any)
	if value, present := tree["base-url"]; present {
		return value == ""
	}
	scope, _ := metadata[HomeCredentialGroupMetadataKey].(map[string]any)
	group, _ := scope["group"].(map[string]any)
	base, _ := group["base-url"].(string)
	return group != nil && strings.TrimSpace(base) == ""
}

// CredentialExecutionOptions resolves the SDK schema and effective settings for
// both Home admission and CPA execution. Compatibility names can overlap built-in providers.
func CredentialExecutionOptions(provider string, attrs map[string]string, metadata map[string]any) (string, map[string]any, error) {
	if attrs["compat_name"] != "" {
		provider = "openai-compatibility"
	}
	tree, _ := metadata[HomeCredentialConfigMetadataKey].(map[string]any)
	stored := metadata["credential_options"]
	if tree == nil && stored == nil {
		return provider, nil, nil
	}
	options, err := credentials.ExecutionOptionsFromConfig(provider, tree, stored)
	if err != nil {
		return "", nil, fmt.Errorf("project credential execution options: %w", err)
	}
	return provider, options, nil
}

func (c GeminiKey) MarshalYAML() (any, error) {
	if c.RawConfig != nil {
		return c.RawConfig, nil
	}
	type plain GeminiKey
	return plain(c), nil
}

func (c VertexCompatKey) MarshalYAML() (any, error) {
	if c.RawConfig != nil {
		return c.RawConfig, nil
	}
	type plain VertexCompatKey
	return plain(c), nil
}

func (c CodexKey) MarshalYAML() (any, error) {
	if c.RawConfig != nil {
		return c.RawConfig, nil
	}
	type plain CodexKey
	return plain(c), nil
}

func (c ClaudeKey) MarshalYAML() (any, error) {
	if c.RawConfig != nil {
		return c.RawConfig, nil
	}
	type plain ClaudeKey
	return plain(c), nil
}

func (c OpenAICompatibilityAPIKey) MarshalYAML() (any, error) {
	if c.RawConfig != nil {
		return c.RawConfig, nil
	}
	type plain OpenAICompatibilityAPIKey
	return plain(c), nil
}

func (c OpenAICompatibility) MarshalYAML() (any, error) {
	if c.RawConfig == nil {
		type plain OpenAICompatibility
		return plain(c), nil
	}
	tree := make(map[string]any, len(c.RawConfig)+1)
	for key, value := range c.RawConfig {
		tree[key] = value
	}
	// Each stored auth owns only its own nested key; export assembles the group.
	if len(c.APIKeyEntries) > 0 {
		tree["api-key-entries"] = c.APIKeyEntries
	} else {
		delete(tree, "api-key-entries")
	}
	return tree, nil
}
