package synthesizer

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/synthesis"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	appconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

const homeConfigModelsMetadataKey = "home_config_models"

// ConfigSynthesizer generates Auth entries from configuration API keys.
// It handles Gemini, Interactions, Claude, Codex, xAI, Meta, OpenAI-compat, and Vertex-compat providers.
type ConfigSynthesizer struct{}

// NewConfigSynthesizer creates a new ConfigSynthesizer instance.
func NewConfigSynthesizer() *ConfigSynthesizer {
	return &ConfigSynthesizer{}
}

// Synthesize generates runtime credentials with the CPA server's synthesizer.
// Home adds persistent IDs, editable source trees and published model metadata.
func (s *ConfigSynthesizer) Synthesize(ctx *SynthesisContext) ([]*coreauth.Auth, error) {
	if ctx == nil || ctx.Config == nil {
		return nil, nil
	}
	cfg, shared, err := ctx.Config.CredentialsForSynthesis()
	if err != nil {
		return nil, err
	}
	ids := ctx.IDGenerator
	if ids == nil {
		ids = NewStableIDGenerator()
	}
	rows, errBuild := synthesis.ConfigCredentials(shared, ctx.Now, configIDs{ids})
	if errBuild != nil {
		return nil, errBuild
	}
	out := make([]*coreauth.Auth, 0, len(rows))
	for _, row := range rows {
		view, i := row.Auth, row.Index
		a := &coreauth.Auth{
			ID: view.ID, Provider: view.Provider, Label: view.Label, Prefix: view.Prefix,
			ProxyURL: view.ProxyURL, ProxyConnectionPool: view.ProxyConnectionPool,
			Status: coreauth.Status(view.Status), Attributes: view.Attributes, Metadata: view.Metadata,
			CreatedAt: view.CreatedAt, UpdatedAt: view.UpdatedAt,
		}
		if a.Metadata == nil {
			a.Metadata = make(map[string]any)
		}
		var id string
		var source any
		var models []*registry.ModelInfo
		switch row.Family {
		case "gemini", "gemini-interactions":
			entries := cfg.GeminiKey
			if view.Provider == "gemini-interactions" {
				entries = cfg.InteractionsKey
			}
			entry := &entries[i]
			id, source = entry.ID, entry
			models = buildConfigModels(entry.Models, "google", "gemini", ctx.Now)
		case "claude":
			entry := &cfg.ClaudeKey[i]
			id, source = entry.ID, entry
			models = buildConfigModels(entry.Models, "anthropic", "claude", ctx.Now)
		case "codex", "xai", "meta":
			entries, owner := cfg.CodexKey, "openai"
			if view.Provider == "xai" {
				entries, owner = cfg.XAIKey, "xai"
			}
			if view.Provider == "meta" {
				entries, owner = cfg.MetaKey, "meta"
			}
			entry := &entries[i]
			id, source = entry.ID, entry
			models = buildConfigModels(entry.Models, owner, owner, ctx.Now)
			if view.Provider == "codex" && len(entry.Models) != 0 && len(models) == 0 {
				// An explicitly configured but empty catalog must not restore built-in aliases.
				a.Metadata[homeConfigModelsMetadataKey] = []map[string]any{}
			}
		case "vertex":
			entry := &cfg.VertexCompatAPIKey[i]
			id, source = entry.ID, entry
			models = buildConfigModels(entry.Models, "google", "vertex", ctx.Now)
			modelconfig.ApplyVertexCapabilities(models, entry)
		case "openai-compatibility":
			group := &cfg.OpenAICompatibility[i]
			id, source = group.ID, group
			if row.KeyIndex >= 0 {
				if errOptions := addV8CredentialOptions(a.Provider, group, a.Attributes, a.Metadata); errOptions != nil {
					return nil, errOptions
				}
				key := &group.APIKeyEntries[row.KeyIndex]
				id, source = key.ID, key
			}
			models = buildOpenAICompatibilityModels(group.Models, group.Name, ctx.Now)
		default:
			return nil, fmt.Errorf("unsupported SDK credential family %q", row.Family)
		}
		if errOptions := addV8CredentialOptions(a.Provider, source, a.Attributes, a.Metadata); errOptions != nil {
			return nil, errOptions
		}
		addConfigModelsToMetadata(a.Metadata, models)
		applyProviderCredentialID(ctx, a, id)
		out = append(out, a)
	}
	return out, nil
}

// configIDs retains the pre-SDK source hashes used to reconcile database UUIDs.
// New CPA connection-pool fields do not change the identity of an existing row.
type configIDs struct{ *StableIDGenerator }

func (g configIDs) Next(kind string, parts ...string) (string, string) {
	switch kind {
	case "gemini:apikey", "gemini-interactions:apikey":
		parts = parts[:min(5, len(parts))]
	case "claude:apikey", "codex:apikey", "xai:apikey", "meta:apikey":
		parts = parts[:min(2, len(parts))]
	case "vertex:apikey":
		parts = parts[:min(3, len(parts))]
	default:
		if strings.HasPrefix(kind, "openai-compatibility:") {
			if len(parts) == 2 {
				parts = parts[:1]
			} else if len(parts) > 3 {
				parts = parts[:3]
			}
		}
	}
	return g.StableIDGenerator.Next(kind, parts...)
}

// LegacyGeminiConfigSource returns the source used before Gemini routing fields became part of credential identity.
func LegacyGeminiConfigSource(auth *coreauth.Auth) string {
	if auth == nil || auth.Provider != "gemini" || auth.Attributes == nil {
		return ""
	}
	if !strings.HasPrefix(strings.TrimSpace(auth.Attributes["source"]), "config:gemini[") {
		return ""
	}
	key := strings.TrimSpace(auth.Attributes["api_key"])
	if key == "" {
		return ""
	}
	_, token := NewStableIDGenerator().Next("gemini:apikey", key, strings.TrimSpace(auth.Attributes["base_url"]))
	return fmt.Sprintf("config:gemini[%s]", token)
}

// GeminiConfigSource derives the current source from a stored Gemini credential identity.
func GeminiConfigSource(auth *coreauth.Auth) string {
	if auth == nil || auth.Provider != "gemini" || auth.Attributes == nil {
		return ""
	}
	key := strings.TrimSpace(auth.Attributes["api_key"])
	base := strings.TrimSpace(auth.Attributes["base_url"])
	if key == "" && base == "" {
		return ""
	}
	headers := make(map[string]string)
	for name, value := range auth.Attributes {
		if strings.HasPrefix(name, "header:") {
			headers[strings.TrimPrefix(name, "header:")] = value
		}
	}
	_, token := NewStableIDGenerator().Next(
		"gemini:apikey",
		key,
		base,
		strings.TrimSpace(auth.ProxyURL),
		strings.TrimSpace(auth.Prefix),
		sdkconfig.FormatSortedHeaders(headers),
	)
	return fmt.Sprintf("config:gemini[%s]", token)
}

type modelEntry interface {
	GetName() string
	GetAlias() string
}

type displayNameModelEntry interface {
	GetDisplayName() string
}

type forceMappingModelEntry interface {
	GetForceMapping() bool
}

// buildConfigModels builds a config models.
func buildConfigModels[T modelEntry](models []T, ownedBy, modelType string, now time.Time) []*registry.ModelInfo {
	// Normalize source data before building the derived payload.
	if len(models) == 0 {
		return nil
	}
	created := now.Unix()
	if created == 0 {
		created = time.Now().Unix()
	}
	out := make([]*registry.ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for i := range models {
		model := models[i]
		name := strings.TrimSpace(model.GetName())
		alias := strings.TrimSpace(model.GetAlias())
		if alias == "" {
			alias = name
		}
		if alias == "" {
			continue
		}
		key := strings.ToLower(alias)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		configuredDisplay := ""
		if displayEntry, okDisplay := any(model).(displayNameModelEntry); okDisplay {
			configuredDisplay = strings.TrimSpace(displayEntry.GetDisplayName())
		}
		display := configuredDisplay
		if display == "" {
			display = name
		}
		if display == "" {
			display = alias
		}
		forceMapping := false
		if forceEntry, okForce := any(model).(forceMappingModelEntry); okForce {
			forceMapping = forceEntry.GetForceMapping()
		}
		info := &registry.ModelInfo{
			ID:                alias,
			Object:            "model",
			Created:           created,
			OwnedBy:           ownedBy,
			Type:              modelType,
			DisplayName:       display,
			Name:              name,
			UserDefined:       true,
			ConfigDisplayName: configuredDisplay,
			ForceMapping:      forceMapping,
		}
		if name != "" {
			if upstream := registry.LookupStaticModelInfo(name); upstream != nil && upstream.Thinking != nil {
				info.Thinking = upstream.Thinking
			}
		}
		modelconfig.ApplyConfiguredCapabilities(info, model)
		out = append(out, info)
	}
	return out
}

// buildOpenAICompatibilityModels builds an open ai compatibility models.
func buildOpenAICompatibilityModels(models []appconfig.OpenAICompatibilityModel, compatName string, now time.Time) []*registry.ModelInfo {
	// Normalize source data before building the derived payload.
	if len(models) == 0 {
		return nil
	}
	created := now.Unix()
	if created == 0 {
		created = time.Now().Unix()
	}
	out := make([]*registry.ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for i := range models {
		model := models[i]
		modelID := strings.TrimSpace(model.Alias)
		if modelID == "" {
			modelID = strings.TrimSpace(model.Name)
		}
		if modelID == "" {
			continue
		}
		key := strings.ToLower(modelID)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		thinking := metadata.NormalizeThinkingSupport(model.Thinking)
		if thinking == nil && !model.Image {
			thinking = &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
		}
		info := &registry.ModelInfo{
			ID:          modelID,
			Name:        strings.TrimSpace(model.Name),
			Object:      "model",
			Created:     created,
			OwnedBy:     compatName,
			Type:        "openai-compatibility",
			DisplayName: modelID,
			UserDefined: true,
			Thinking:    thinking,
		}
		modelconfig.ApplyConfiguredCapabilities(info, model)
		info.ConfigDisplayName = strings.TrimSpace(model.DisplayName)
		if info.ConfigDisplayName != "" {
			info.DisplayName = info.ConfigDisplayName
		}
		info.ForceMapping = model.ForceMapping
		info.Name = strings.TrimSpace(model.Name)
		info.SupportedInputModalities = append([]string(nil), model.InputModalities...)
		info.SupportedOutputModalities = append([]string(nil), model.OutputModalities...)
		if model.Image {
			info.Type = "openai-image"
		}
		out = append(out, info)
	}
	return out
}

// addConfigModelsToMetadata converts add config models to metadata.
func addConfigModelsToMetadata(metadata map[string]any, models []*registry.ModelInfo) {
	if metadata == nil || len(models) == 0 {
		return
	}
	payload := modelInfoMetadataPayload(models)
	if len(payload) == 0 {
		return
	}
	metadata[homeConfigModelsMetadataKey] = payload
}

// modelInfoMetadataPayload handles a model info metadata payload.
func modelInfoMetadataPayload(models []*registry.ModelInfo) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, model := range models {
		if model == nil || strings.TrimSpace(model.ID) == "" {
			continue
		}
		raw, errMarshal := json.Marshal(model)
		if errMarshal != nil {
			continue
		}
		var item map[string]any
		if errUnmarshal := json.Unmarshal(raw, &item); errUnmarshal != nil {
			continue
		}
		item["user_defined"] = model.UserDefined
		if displayName := strings.TrimSpace(model.ConfigDisplayName); displayName != "" {
			item["config_display_name"] = displayName
		}
		if model.ForceMapping {
			item["force_mapping"] = true
		}
		out = append(out, item)
	}
	return out
}
