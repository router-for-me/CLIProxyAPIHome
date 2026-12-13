package auth

import (
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

const homeConfigModelsMetadataKey = "home_config_models"

type dispatchModelResolution struct {
	Model           string
	Key             string
	ForceMapping    bool
	OriginalAlias   string
	PublishedSource bool
}

// configuredModelAliases adapts Home's provider records to the SDK's execution lookup.
func configuredModelAliases(cfg *internalconfig.Config, auth *sdk.Auth) []sdk.ModelAliasEntry {
	if cfg == nil || auth == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "gemini":
		if entry := sdk.ResolveAPIKeyConfig(cfg.GeminiKey, auth); entry != nil {
			return sdk.ModelAliasEntries(entry.Models)
		}
	case "gemini-interactions":
		if entry := sdk.ResolveAPIKeyConfig(cfg.InteractionsKey, auth); entry != nil {
			return sdk.ModelAliasEntries(entry.Models)
		}
	case "claude":
		if entry := sdk.ResolveAPIKeyConfig(cfg.ClaudeKey, auth); entry != nil {
			return sdk.ModelAliasEntries(entry.Models)
		}
	case "codex":
		if entry := sdk.ResolveAPIKeyConfig(cfg.CodexKey, auth); entry != nil {
			return sdk.ModelAliasEntries(entry.Models)
		}
	case "xai":
		if entry := sdk.ResolveAPIKeyConfig(cfg.XAIKey, auth); entry != nil {
			return sdk.ModelAliasEntries(entry.Models)
		}
	case "meta":
		if entry := sdk.ResolveAPIKeyConfig(cfg.MetaKey, auth); entry != nil {
			return sdk.ModelAliasEntries(entry.Models)
		}
	case "vertex":
		if entry := sdk.ResolveAPIKeyConfig(cfg.VertexCompatAPIKey, auth); entry != nil {
			return sdk.ModelAliasEntries(entry.Models)
		}
	default:
		compatName := strings.TrimSpace(auth.Attributes["compat_name"])
		if compatName != "" || strings.EqualFold(strings.TrimSpace(auth.Provider), "openai-compatibility") {
			if entry := sdk.ResolveOpenAICompatConfig(cfg.OpenAICompatibility, auth, auth.Attributes["provider_key"], compatName); entry != nil {
				return sdk.ModelAliasEntries(entry.Models)
			}
		}
	}
	return nil
}

// ResolveExecutionModel returns the dispatch target or an empty string when a
// published credential does not grant access to the route.
func (m *Manager) ResolveExecutionModel(auth *Auth, routeModel string) string {
	return m.resolveDispatchModel(auth, routeModel).Model
}

// ResolveBillingModel returns the canonical execution ID and whether dispatch
// resolved it from a source recorded on the published route.
func (m *Manager) ResolveBillingModel(auth *Auth, routeModel string) (model string, publishedSource bool) {
	resolved := m.resolveDispatchModel(auth, routeModel)
	return resolved.Key, resolved.PublishedSource
}

func modelQuotaResetAt(s *ModelState) *time.Time { return &s.QuotaResetAt }

func credentialModelKeys(auth *Auth, model, route string) sdk.CredentialModelKeys {
	if auth == nil {
		return sdk.ResolveCredentialModelKeys("", model, route, nil, sdkModelState)
	}
	return sdk.ResolveCredentialModelKeys(auth.Provider, model, route, auth.ModelStates, sdkModelState)
}

func publishedModelStateKey(auth *Auth, model string) string {
	return credentialModelKeys(auth, model, "").Current
}

func migratePublishedModelState(auth *Auth, model string) bool {
	if auth == nil {
		return false
	}
	var changed bool
	auth.CredentialCooldowns, changed = sdk.ConsolidateCredentialModelState(credentialModelKeys(auth, model, ""), auth.ModelStates, auth.CredentialCooldowns, modelQuotaResetAt)
	return changed
}

// publishedResultModelKey normalizes bare native execution models reported by
// older nodes to the published canonical source key when known from the
// credential's published routes or existing canonical state.
func publishedResultModelKey(reg *registry.ModelRegistry, auth *Auth, model string) string {
	if auth == nil || !sdk.UsesPublishedCredentialModels(auth.Provider) {
		return canonicalModelKey(model)
	}
	var routes []*registry.ModelInfo
	if reg != nil && auth.ID != "" {
		routes = reg.GetModelsForClient(auth.ID)
	}
	return sdk.PublishedFeedbackModel(auth.Provider, model, auth.ModelStates, routes, func(info *registry.ModelInfo) (string, string) { return info.SourceModelID, info.MetadataModelID })
}

// resolveDispatchModel resolves the auth-specific upstream model used for execution and runtime state.
func (m *Manager) resolveDispatchModel(auth *Auth, routeModel string) dispatchModelResolution {
	if auth != nil && sdk.UsesPublishedCredentialModels(auth.Provider) {
		route, _ := registry.GetGlobalRegistry().PublishedModelsForRoute(auth.ID, routeModel)
		if route == nil {
			return dispatchModelResolution{}
		}
		copilot := strings.EqualFold(strings.TrimSpace(auth.Provider), "copilot")
		sourceID := sdk.PublishedCredentialSource(route.SourceModelID, route.MetadataModelID, copilot)
		if sourceID != "" {
			return dispatchModelResolution{
				Model:           sdk.PublishedExecutionModel(sourceID, route.OAuthAliasSource, routeModel),
				Key:             canonicalModelKey(sourceID),
				ForceMapping:    route.ResponseModelAlias != "",
				OriginalAlias:   route.ResponseModelAlias,
				PublishedSource: true,
			}
		}
		if copilot {
			return dispatchModelResolution{}
		}
	}
	view := auth.policyCredential()
	requestedModel := sdk.RewriteModelForAuth(routeModel, view)
	table, _ := m.oauthModelAlias.Load().(*sdk.OAuthModelAliasTable)
	alias := table.Resolve(view, requestedModel)
	if alias.UpstreamModel != "" {
		requestedModel = alias.UpstreamModel
	}
	// Keyless compatibility groups can also carry configured aliases.
	if auth.AllowsConfigLookup() && (view.AuthKind() == sdk.AuthKindAPIKey || (view.AuthSourceKind() == sdk.AuthSourceConfig && strings.TrimSpace(view.Attributes["compat_name"]) != "")) {
		cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
		configured := sdk.ResolveConfiguredModel(requestedModel, configuredModelAliases(cfg, view))
		if configured.UpstreamModel == "" {
			// Restored cluster records may have no matching local configuration.
			configured = sdk.ResolveConfiguredModel(requestedModel, modelAliasEntriesFromMetadata(auth.Metadata[homeConfigModelsMetadataKey]))
		}
		if configured.UpstreamModel != "" {
			requestedModel = configured.UpstreamModel
			if configured.ForceMapping && !alias.ForceMapping {
				alias = configured
			}
		}
	}
	resolved := strings.TrimSpace(requestedModel)
	if resolved == "" {
		resolved = strings.TrimSpace(routeModel)
	}
	if !alias.ForceMapping {
		alias.OriginalAlias = ""
	}
	return dispatchModelResolution{
		Model:         resolved,
		Key:           canonicalModelKey(resolved),
		ForceMapping:  alias.ForceMapping,
		OriginalAlias: alias.OriginalAlias,
	}
}

type metadataModelAliasEntry struct {
	name         string
	alias        string
	forceMapping bool
}

// GetName returns the upstream model name.
func (m metadataModelAliasEntry) GetName() string { return m.name }

// GetAlias returns the client-visible model alias.
func (m metadataModelAliasEntry) GetAlias() string { return m.alias }

// GetForceMapping returns whether response model fields should be rewritten.
func (m metadataModelAliasEntry) GetForceMapping() bool { return m.forceMapping }

// modelAliasEntriesFromMetadata converts Home model metadata into alias entries.
func modelAliasEntriesFromMetadata(raw any) []sdk.ModelAliasEntry {
	// Publication can reuse decoded aliases without changing stored metadata.
	if entries, ok := raw.([]sdk.ModelAliasEntry); ok {
		return entries
	}
	if raw == nil {
		return nil
	}
	data, errMarshal := json.Marshal(raw)
	if errMarshal != nil || len(data) == 0 || string(data) == "null" {
		return nil
	}
	var items []map[string]any
	if errUnmarshal := json.Unmarshal(data, &items); errUnmarshal != nil {
		return nil
	}
	out := make([]sdk.ModelAliasEntry, 0, len(items))
	for _, item := range items {
		alias := strings.TrimSpace(metadataString(item["id"]))
		name := strings.TrimSpace(metadataString(item["name"]))
		if name == "" && metadataBool(item["user_defined"]) {
			// Older configured models stored the upstream name in display_name.
			name = strings.TrimSpace(metadataString(item["display_name"]))
		}
		if alias == "" || name == "" {
			continue
		}
		out = append(out, metadataModelAliasEntry{
			name:         name,
			alias:        alias,
			forceMapping: metadataBool(item["force_mapping"]),
		})
	}
	return out
}

// metadataString derives a string from metadata values.
func metadataString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	default:
		return ""
	}
}

// metadataBool derives a bool from metadata values.
func metadataBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(strings.TrimSpace(typed), "true") || strings.TrimSpace(typed) == "1"
	default:
		return false
	}
}

func isPublishedSourceModelKey(auth *Auth, resolvedModel string) bool {
	if auth == nil || !sdk.UsesPublishedCredentialModels(auth.Provider) {
		return false
	}
	prefix := strings.ToLower(strings.TrimSpace(auth.Provider)) + "/"
	return strings.HasPrefix(canonicalModelKey(resolvedModel), prefix)
}

func publishedNativeSourceModelKey(auth *Auth, model string) (string, bool) {
	if !isPublishedSourceModelKey(auth, model) {
		return "", false
	}
	canonical := canonicalModelKey(model)
	prefix := strings.ToLower(strings.TrimSpace(auth.Provider)) + "/"
	native, qualified := strings.CutPrefix(canonical, prefix)
	if !qualified || native == "" {
		return "", false
	}
	return native, true
}
