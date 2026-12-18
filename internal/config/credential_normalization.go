package config

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"gopkg.in/yaml.v3"
)

// NormalizeCredentials keeps the database identity and editing scope attached to
// each input while applying CPA's provider-specific defaults and validation.
func (cfg *Config) NormalizeCredentials() error {
	_, err := cfg.projectCredentials(false)
	return err
}

// CredentialsForSynthesis builds aligned Home and SDK views without editing a
// live config. Direct callers can also supply the server's programmatic keys.
func (cfg Config) CredentialsForSynthesis() (*Config, *sdkconfig.Config, error) {
	shared, err := cfg.projectCredentials(true)
	if err != nil {
		return nil, nil, err
	}
	return &cfg, shared, nil
}

func (cfg *Config) projectCredentials(synthesis bool) (*sdkconfig.Config, error) {
	var shared sdkconfig.Config
	// Programmatic Codex and xAI keys may delegate endpoint selection to the executor.
	direct := func(provider string) func(CodexKey, *sdkconfig.CodexKey) bool {
		if !synthesis {
			return nil
		}
		return func(source CodexKey, key *sdkconfig.CodexKey) bool {
			if source.RawConfig != nil || strings.TrimSpace(source.BaseURL) != "" || strings.TrimSpace(source.APIKey) == "" {
				return false
			}
			key.NormalizeProviderFields(provider)
			return true
		}
	}
	if err := projectKeys(&cfg.GeminiKey, &shared.GeminiKey, shared.SanitizeGeminiKeys, true, nil); err != nil {
		return nil, err
	}
	if err := projectKeys(&cfg.InteractionsKey, &shared.InteractionsKey, shared.SanitizeInteractionsKeys, true, nil); err != nil {
		return nil, err
	}
	if err := projectKeys(&cfg.VertexCompatAPIKey, &shared.VertexCompatAPIKey, shared.SanitizeVertexCompatKeys, true, nil); err != nil {
		return nil, err
	}
	if err := projectKeys(&cfg.CodexKey, &shared.CodexKey, shared.SanitizeCodexKeys, false, direct("codex")); err != nil {
		return nil, err
	}
	if err := projectKeys(&cfg.XAIKey, &shared.XAIKey, shared.SanitizeXAIKeys, false, direct("xai")); err != nil {
		return nil, err
	}
	if err := projectKeys(&cfg.MetaKey, &shared.MetaKey, shared.SanitizeMetaKeys, false, nil); err != nil {
		return nil, err
	}
	if err := projectKeys(&cfg.ClaudeKey, &shared.ClaudeKey, shared.SanitizeClaudeKeys, false, nil); err != nil {
		return nil, err
	}
	if err := projectKeys(&cfg.OpenAICompatibility, &shared.OpenAICompatibility, shared.SanitizeOpenAICompatibility, false, nil); err != nil {
		return nil, err
	}
	if err := shared.ValidateCredentialWeights(); err != nil {
		return nil, err
	}
	return &shared, nil
}

// The server normally deduplicates a complete file by endpoint. Home can
// store multiple routes to that endpoint with different execution options.
// Normalize one row at a time so a filtered key never shifts another UUID.
func projectKeys[H, S any](source *[]H, target *[]S, sanitize func(), deduplicate bool, direct func(H, *S) bool) error {
	if len(*source) == 0 {
		return nil
	}
	var node yaml.Node
	if err := node.Encode(*source); err != nil {
		return fmt.Errorf("encode provider credentials: %w", err)
	}
	var entries []S
	if err := node.Decode(&entries); err != nil {
		return fmt.Errorf("decode provider credentials: %w", err)
	}
	seen := make(map[string]struct{})
	home := make([]H, 0, len(entries))
	sdk := make([]S, 0, len(entries))
	for i, entry := range entries {
		original := (*source)[i]
		*target = []S{entry}
		sanitize()
		if len(*target) == 0 {
			if direct == nil || !direct(original, &entry) {
				continue
			}
		} else {
			entry = (*target)[0]
		}
		data, err := json.Marshal(entry)
		if err != nil {
			return fmt.Errorf("encode normalized provider credential: %w", err)
		}
		if deduplicate {
			if _, exists := seen[string(data)]; exists {
				continue
			}
			seen[string(data)] = struct{}{}
		}
		var normalized H
		if errDecode := json.Unmarshal(data, &normalized); errDecode != nil {
			return fmt.Errorf("decode normalized provider credential: %w", errDecode)
		}
		switch row := any(&normalized).(type) {
		case *GeminiKey:
			old := any(original).(GeminiKey)
			row.ID, row.UUID, row.CredentialConfig = old.ID, old.UUID, old.CredentialConfig
		case *VertexCompatKey:
			old := any(original).(VertexCompatKey)
			row.ID, row.UUID, row.CredentialConfig = old.ID, old.UUID, old.CredentialConfig
		case *CodexKey:
			old := any(original).(CodexKey)
			row.ID, row.UUID, row.CredentialConfig = old.ID, old.UUID, old.CredentialConfig
			// Preserve an omitted default for programmatic input too.
			if old.RawConfig == nil && strings.TrimSpace(old.BaseURL) == "" && row.BaseURL != "" {
				if errSource := node.Content[i].Decode(&row.RawConfig); errSource != nil {
					return fmt.Errorf("retain provider defaults: %w", errSource)
				}
			}
		case *ClaudeKey:
			old := any(original).(ClaudeKey)
			row.ID, row.UUID, row.CredentialConfig = old.ID, old.UUID, old.CredentialConfig
		case *OpenAICompatibility:
			old := any(original).(OpenAICompatibility)
			row.ID, row.UUID, row.CredentialConfig = old.ID, old.UUID, old.CredentialConfig
			if len(row.APIKeyEntries) != len(old.APIKeyEntries) {
				return fmt.Errorf("compatibility key count changed during normalization")
			}
			for j := range row.APIKeyEntries {
				key, prev := &row.APIKeyEntries[j], &old.APIKeyEntries[j]
				key.ID, key.UUID, key.CredentialConfig = prev.ID, prev.UUID, prev.CredentialConfig
			}
		default:
			return fmt.Errorf("unsupported provider credential %T", original)
		}
		home = append(home, normalized)
		sdk = append(sdk, entry)
	}
	*source, *target = home, sdk
	return nil
}
