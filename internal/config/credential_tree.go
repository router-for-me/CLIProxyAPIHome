package config

import (
	"fmt"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials"
	cpaconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"gopkg.in/yaml.v3"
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

// SDK credential types define the CPA wire contract; Home does not mirror it.
func newSDKCredential(entry any) (any, error) {
	var sdk any
	switch entry.(type) {
	case GeminiKey, *GeminiKey:
		sdk = &cpaconfig.GeminiKey{}
	case VertexCompatKey, *VertexCompatKey:
		sdk = &cpaconfig.VertexCompatKey{}
	case CodexKey, *CodexKey:
		sdk = &cpaconfig.CodexKey{}
	case ClaudeKey, *ClaudeKey:
		sdk = &cpaconfig.ClaudeKey{}
	case OpenAICompatibility, *OpenAICompatibility:
		sdk = &cpaconfig.OpenAICompatibility{}
	case OpenAICompatibilityAPIKey, *OpenAICompatibilityAPIKey:
		sdk = &cpaconfig.OpenAICompatibilityAPIKey{}
	default:
		return nil, fmt.Errorf("unsupported credential configuration %T", entry)
	}
	return sdk, nil
}

// CredentialConfigFromOptions upgrades older records that only retained the CPA
// JSON projection. New records always export their original credential tree.
// Seed the SDK view with recoverable auth fields before applying retained options.
func CredentialConfigFromOptions(entry, options any) (map[string]any, error) {
	sdk, errSDK := newSDKCredential(entry)
	if errSDK != nil {
		return nil, errSDK
	}
	base, errBase := json.Marshal(entry)
	if errBase != nil {
		return nil, fmt.Errorf("encode legacy credential fields: %w", errBase)
	}
	if errDecode := json.Unmarshal(base, sdk); errDecode != nil {
		return nil, fmt.Errorf("decode legacy credential fields: %w", errDecode)
	}
	data, errMarshal := json.Marshal(options)
	if errMarshal != nil {
		return nil, errMarshal
	}
	if errDecode := json.Unmarshal(data, sdk); errDecode != nil {
		return nil, errDecode
	}
	encoded, errEncode := yaml.Marshal(sdk)
	if errEncode != nil {
		return nil, errEncode
	}
	var tree map[string]any
	if errDecode := yaml.Unmarshal(encoded, &tree); errDecode != nil {
		return nil, errDecode
	}
	return tree, nil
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
