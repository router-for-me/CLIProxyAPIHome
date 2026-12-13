package home

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	cpaauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkpluginhost "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

const (
	homeConfigModelsMetadataKey = "home_config_models"
)

type ModelInfo = registry.ModelInfo

type modelPluginSource interface {
	ModelsForAuth(context.Context, *cpaauth.Auth) sdkpluginhost.AuthModelResult
	ModelsForProvider(string) []sdkpluginhost.ModelInfo
}

// modelInfosFromAuthMetadata derives model infos from auth metadata.
func modelInfosFromAuthMetadata(a *coreauth.Auth, key string) []*ModelInfo {
	// Normalize source data before building the derived payload.
	if a == nil || len(a.Metadata) == 0 {
		return nil
	}
	raw, ok := a.Metadata[key]
	if !ok || raw == nil {
		return nil
	}
	data, errMarshal := json.Marshal(raw)
	if errMarshal != nil {
		return nil
	}
	var items []map[string]any
	if errUnmarshal := json.Unmarshal(data, &items); errUnmarshal != nil {
		return nil
	}
	// An explicitly configured list can have no usable aliases. Keep that empty
	// result distinct from a missing list or a legacy snapshot of defaults.
	if items != nil && len(items) == 0 {
		return []*ModelInfo{}
	}
	_, _, openAICompat := openAICompatInfoFromAuth(a)
	var out []*ModelInfo
	for _, item := range items {
		if len(item) == 0 {
			continue
		}
		rawItem, errMarshalItem := json.Marshal(item)
		if errMarshalItem != nil {
			continue
		}
		var model ModelInfo
		if errUnmarshalItem := json.Unmarshal(rawItem, &model); errUnmarshalItem != nil {
			continue
		}
		if strings.TrimSpace(model.ID) == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(a.Provider), "codex") && modelconfig.IsImplicitCodexBuiltin(model.ID, item) {
			continue
		}
		if model.Object == "" {
			model.Object = "model"
		}
		if model.Created == 0 {
			model.Created = time.Now().Unix()
		}
		model.UserDefined = boolFromMetadataValue(item["user_defined"])
		model.ConfigDisplayName = strings.TrimSpace(stringFromMetadataValue(item["config_display_name"]))
		model.ForceMapping = boolFromMetadataValue(item["force_mapping"])
		// Recompute endpoint support even when an older credential snapshot contains a declaration.
		preset := registry.LookupStaticModelInfoByChannel(model.Name, a.Provider)
		model.SupportsDecisions = !openAICompat && preset != nil && preset.SupportsDecisions
		out = append(out, &model)
	}
	return out
}

// stringFromMetadataValue derives a string from metadata values.
func stringFromMetadataValue(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	default:
		return ""
	}
}

// boolFromMetadataValue derives bool from metadata value.
func boolFromMetadataValue(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(strings.TrimSpace(typed), "true") || strings.TrimSpace(typed) == "1"
	default:
		return false
	}
}

// openAICompatInfoFromAuth derives open ai compat info from auth.
func openAICompatInfoFromAuth(a *coreauth.Auth) (providerKey string, compatName string, ok bool) {
	if a == nil {
		return "", "", false
	}
	if len(a.Attributes) > 0 {
		providerKey = strings.TrimSpace(a.Attributes["provider_key"])
		compatName = strings.TrimSpace(a.Attributes["compat_name"])
		if compatName != "" {
			if providerKey == "" {
				providerKey = compatName
			}
			return config.OpenAICompatibleProviderKey(providerKey), compatName, true
		}
	}
	if strings.EqualFold(strings.TrimSpace(a.Provider), "openai-compatibility") {
		compatName = strings.TrimSpace(a.Label)
		return config.OpenAICompatibleProviderKey(compatName), compatName, true
	}
	return "", "", false
}

// registerResolvedModelsForAuth returns a register resolved models for auth.
func (r *Runtime) registerResolvedModelsForAuth(a *coreauth.Auth, providerKey string, models, candidates []*ModelInfo) {
	if r == nil || a == nil || a.ID == "" {
		return
	}
	registry.GetGlobalRegistry().RegisterClientWithCandidates(a.ID, providerKey, models, candidates)
	if r.coreManager != nil {
		modelIDs := make([]string, 0, len(models))
		for _, model := range models {
			if model != nil {
				modelIDs = append(modelIDs, model.ID)
			}
		}
		r.coreManager.SetModelAliasHints(a, modelIDs)
	}
}

// publishedModelsForRoute returns the preferred public route and an optional base
// route. Dispatch can use the base when a literal suffixed alias has a different upstream.
func publishedModelsForRoute(authID, route string) (preferred, fallback *ModelInfo) {
	reg := registry.GetGlobalRegistry()
	canonical := coreauth.CanonicalModelID(route)
	base := reg.GetModelInfoForClient(authID, canonical)
	// Namespaced sources use the base route selected by the scheduler.
	if exact := strings.TrimSpace(route); exact != canonical && (base == nil || base.SourceModelID == "") {
		if suffixed := reg.GetModelInfoForClient(authID, exact); suffixed != nil {
			return suffixed, base
		}
	}
	return base, nil
}

// SupportsDecisionsModel checks the credential's published route and the caller's model policy.
func (r *Runtime) SupportsDecisionsModel(auth *coreauth.Auth, model string, policy *coreauth.ModelAccess, now time.Time) bool {
	if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || !policy.Allows(auth.ID, model) {
		return false
	}
	info, _ := publishedModelsForRoute(auth.ID, model)
	return info != nil && info.SupportsDecisions && (!activeCopilotAccount(auth) || r.copilotDecisionsGranted(auth, info, now))
}

func (r *Runtime) decisionsAccounts(model string, policy *coreauth.ModelAccess) []*coreauth.Auth {
	if r == nil || r.coreManager == nil {
		return nil
	}
	now := time.Now()
	var accounts []*coreauth.Auth
	for _, auth := range r.coreManager.List() {
		if r.SupportsDecisionsModel(auth, model, policy, now) {
			accounts = append(accounts, auth)
		}
	}
	return accounts
}

func dispatchModelInfoForAuth(authID, upstreamModel, routeModel string) *DispatchModelInfo {
	modelRegistry := registry.GetGlobalRegistry()
	modelID := coreauth.CanonicalModelID(upstreamModel)
	candidates := []string{
		strings.TrimSpace(upstreamModel),
		strings.TrimSpace(routeModel),
		modelID,
		coreauth.CanonicalModelID(routeModel),
	}
	seen := make(map[string]struct{}, len(candidates))
	var selected *ModelInfo
	// OAuth aliases can override capabilities independently of their upstream.
	// API-key pools retain the upstream-first lookup below.
	route, fallback := publishedModelsForRoute(authID, routeModel)
	for _, info := range []*ModelInfo{route, fallback} {
		if info == nil {
			continue
		}
		if (info.SourceModelID != "" && strings.EqualFold(coreauth.CanonicalModelID(info.SourceModelID), modelID)) ||
			(info.MetadataModelID != "" && strings.EqualFold(coreauth.CanonicalModelID(info.MetadataModelID), modelID)) {
			selected = info
			break
		}
	}
	for _, candidate := range candidates {
		if selected != nil {
			break
		}
		key := strings.ToLower(strings.TrimSpace(candidate))
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if selected = modelRegistry.GetModelInfoForClient(authID, candidate); selected != nil {
			break
		}
	}
	if selected == nil {
		return nil
	}

	if modelID == "" {
		modelID = coreauth.CanonicalModelID(selected.ID)
	}
	return newDispatchModelInfo(modelID, selected)
}

func newDispatchModelInfo(modelID string, selected *ModelInfo) *DispatchModelInfo {
	return &DispatchModelInfo{
		ID:                         modelID,
		Type:                       selected.Type,
		InputTokenLimit:            selected.InputTokenLimit,
		OutputTokenLimit:           selected.OutputTokenLimit,
		ContextLength:              selected.ContextLength,
		MaxCompletionTokens:        selected.MaxCompletionTokens,
		Thinking:                   selected.Thinking,
		NativeCapabilities:         selected.NativeCapabilities,
		SupportsDecisions:          selected.SupportsDecisions && (selected.SourceModelID == "" || strings.EqualFold(coreauth.CanonicalModelID(selected.SourceModelID), modelID)),
		SupportConfigurationUpdate: selected.SupportConfigurationUpdate,
		UserDefined:                selected.UserDefined,
	}
}

// registerModelsForAuth (re)binds provider models in the global registry using the core auth ID as client identifier.
func (r *Runtime) registerModelsForAuth(a *coreauth.Auth) {
	if r == nil || a == nil || a.ID == "" {
		return
	}
	r.cancelStaleAntigravityProbes(a.ID)
	r.publishModelsForAuth(a, r.pluginHost)
}

// pruneStaleAuthModels releases obsolete model state and returns the credential that still owns the ID.
func (r *Runtime) pruneStaleAuthModels(authID string) *coreauth.Auth {
	r.copilotMu.Lock()
	current, _ := r.coreManager.GetByID(authID)
	if !activeCopilotAccount(current) {
		delete(r.copilotAccounts, authID)
		delete(r.copilotProbes, authID)
	}
	if current == nil {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	}
	r.copilotMu.Unlock()
	if current == nil || !strings.EqualFold(strings.TrimSpace(current.Provider), "antigravity") {
		clearAntigravityPendingGrantVerification(authID)
	}
	return current
}

// publishModelsForAuth resolves plugin models and applies the current account model policy.
func (r *Runtime) publishModelsForAuth(a *coreauth.Auth, plugins modelPluginSource) {
	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatProviderKey, compatDisplayName, compatDetected := openAICompatInfoFromAuth(a)
	if compatDetected {
		provider = "openai-compatibility"
	}

	if provider == "copilot" {
		r.registerCopilotModelsForAuth(a)
		return
	}
	if r.coreManager != nil {
		r.coreManager.SetModelAliasHints(a, nil)
	}
	if a.Disabled || a.Status == coreauth.StatusDisabled {
		registry.GetGlobalRegistry().UnregisterClient(a.ID)
		return
	}
	cfg := r.Config()
	unregisterLegacyModelClient(a)
	authKind, excluded := r.modelRegistrationAuthSettings(cfg, provider, a)
	configModels := modelInfosFromAuthMetadata(a, homeConfigModelsMetadataKey)
	if plugins != nil {
		expectedEpoch := registry.GetGlobalRegistry().ClientRegistrationEpoch(a.ID)
		result := plugins.ModelsForAuth(context.Background(), homeAuthToPluginAuth(a))
		if r.tryRegisterPluginModelsForAuth(a, provider, excluded, result, expectedEpoch) {
			return
		}
	}

	var models []*ModelInfo
	switch provider {
	case "gemini":
		models = registry.GetGeminiModels()
		if len(configModels) > 0 {
			models = configModels
		} else if entry := r.resolveConfigGeminiKey(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildGeminiConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "gemini-interactions":
		models = registry.GetGeminiModels()
		if len(configModels) > 0 {
			models = configModels
		} else if entry := r.resolveConfigInteractionsKey(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildGeminiConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "vertex":
		models = registry.GetGeminiVertexModels()
		if len(configModels) > 0 {
			models = configModels
		} else if entry := r.resolveConfigVertexCompatKey(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildVertexCompatConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "antigravity":
		expectedKey := r.antigravityCapabilityKey(a)
		hints, grantMismatch := r.cachedAntigravityHintsWithStatus(context.Background(), a)
		if hints.ModelIDs != nil {
			r.applyAntigravityModelHints(context.Background(), a, provider, hints, expectedKey)
			r.asyncProbeAntigravityCapabilities(context.Background(), a, provider)
			return
		}
		if grantMismatch {
			// Revoke stale old-grant models rather than keeping or re-registering them before the new grant's probe succeeds.
			registry.GetGlobalRegistry().UnregisterClient(a.ID)
			r.asyncProbeAntigravityCapabilities(context.Background(), a, provider)
			return
		}
		models = applyAntigravityFetchedModelCapabilities(registry.GetAntigravityModels(), hints)
	case "claude":
		models = registry.GetClaudeModels()
		if len(configModels) > 0 {
			models = configModels
		} else if entry := r.resolveConfigClaudeKey(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildClaudeConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "codex":
		if authKind == "apikey" {
			models = configModels
			if models == nil {
				entry := r.resolveConfigCodexKey(cfg, a)
				models = buildCodexConfigModels(entry)
				if entry != nil {
					excluded = entry.ExcludedModels
				}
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
	case "kimi", "kimi-ai":
		models = registry.GetKimiModels()
	case "xai":
		models = registry.GetXAIModels()
		if len(configModels) > 0 {
			models = configModels
		} else if entry := r.resolveConfigXAIKey(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildXAIConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "devin":
		models = registry.GetDevinModels()
		for _, model := range models {
			if model != nil {
				applyModelNamespace(model, provider, model.ID, model.ID)
			}
		}
	case "meta":
		models = registry.GetMetaModels()
		if len(configModels) > 0 {
			models = configModels
		} else if entry := r.resolveConfigMetaKey(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildMetaConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	default:
		if len(configModels) > 0 {
			providerKey := provider
			if compatDetected {
				providerKey = compatProviderKey
			}
			if providerKey == "" {
				providerKey = "openai-compatibility"
			}
			forcePrefix := cfg != nil && cfg.ForceModelPrefix
			r.registerResolvedModelsForAuth(a, providerKey, applyModelPrefixes(configModels, a.Prefix, forcePrefix), nil)
			return
		}
		if cfg != nil {
			providerKey := provider
			compatName := strings.TrimSpace(a.Provider)
			isCompatAuth := false
			if compatDetected {
				providerKey, compatName = compatProviderKey, compatDisplayName
				isCompatAuth = true
			} else if v := strings.TrimSpace(a.Attributes["provider_key"]); v != "" {
				providerKey = strings.ToLower(v)
				isCompatAuth = true
			}

			if !(a.AuthKind() == coreauth.AuthKindAPIKey && isFileBackedModelAuth(a)) {
				for i := range cfg.OpenAICompatibility {
					compat := &cfg.OpenAICompatibility[i]
					if compat.Disabled {
						continue
					}
					if strings.EqualFold(compat.Name, compatName) {
						isCompatAuth = true
						ms := make([]*ModelInfo, 0, len(compat.Models))
						for j := range compat.Models {
							m := compat.Models[j]
							modelID := m.Alias
							if modelID == "" {
								modelID = m.Name
							}
							thinking := modelconfig.NormalizeThinkingSupport(m.Thinking)
							if thinking == nil && !m.Image {
								thinking = &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
							}
							info := &ModelInfo{
								ID:          modelID,
								Object:      "model",
								Created:     time.Now().Unix(),
								OwnedBy:     compat.Name,
								Type:        "openai-compatibility",
								DisplayName: modelID,
								UserDefined: false,
								Thinking:    thinking,
							}
							modelconfig.ApplyConfiguredCapabilities(info, m)
							info.ConfigDisplayName = strings.TrimSpace(m.DisplayName)
							if info.ConfigDisplayName != "" {
								info.DisplayName = info.ConfigDisplayName
							}
							info.ForceMapping = m.ForceMapping
							info.Name = strings.TrimSpace(m.Name)
							info.SupportedInputModalities = append([]string(nil), m.InputModalities...)
							info.SupportedOutputModalities = append([]string(nil), m.OutputModalities...)
							if m.Image {
								info.Type = "openai-image"
							}
							ms = append(ms, info)
						}
						if len(ms) > 0 {
							if providerKey == "" {
								providerKey = "openai-compatibility"
							}
							r.registerResolvedModelsForAuth(a, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix), nil)
						} else {
							registry.GetGlobalRegistry().UnregisterClient(a.ID)
						}
						return
					}
				}
			}

			if isCompatAuth {
				registry.GetGlobalRegistry().UnregisterClient(a.ID)
				return
			}
		}
	}

	key := provider
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(a.Provider))
	}
	if plugins != nil {
		models = appendDistinctModels(models, pluginModelsToHomeModels(plugins.ModelsForProvider(key)))
	}
	models, candidates := applyOAuthModelConfig(cfg, provider, authKind, models, excluded)
	forcePrefix := cfg != nil && cfg.ForceModelPrefix
	r.registerResolvedModelsForAuth(a, key, applyModelPrefixes(models, a.Prefix, forcePrefix), candidates)
	if provider == "antigravity" {
		r.asyncProbeAntigravityCapabilities(context.Background(), a, key)
	}
}

// unregisterLegacyModelClient prevents an older client ID from double counting models.
func unregisterLegacyModelClient(a *coreauth.Auth) {
	if idGetter, ok := a.Runtime.(interface{ GetClientID() string }); ok {
		if id := idGetter.GetClientID(); id != "" && id != a.ID {
			registry.GetGlobalRegistry().UnregisterClient(id)
		}
	}
}

// modelRegistrationAuthSettings resolves the credential kind and effective exclusions.
func (r *Runtime) modelRegistrationAuthSettings(cfg *config.Config, provider string, a *coreauth.Auth) (string, []string) {
	authKind := a.AuthKind()
	excluded := r.oauthExcludedModels(cfg, provider, authKind)
	// The "excluded_models" attribute holds only the credential's own exclusions.
	// When present it takes priority over the global oauth-excluded-models config;
	// otherwise the current global config applies, so global changes take effect without rewriting credentials.
	if a.Attributes != nil {
		if val, ok := a.Attributes["excluded_models"]; ok && strings.TrimSpace(val) != "" {
			excluded = strings.Split(val, ",")
		}
	}
	return authKind, excluded
}

// oauthExcludedModels handles an oauth excluded models.
func (r *Runtime) oauthExcludedModels(cfg *config.Config, provider, authKind string) []string {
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

// resolveConfigClaudeKey resolves a config claude key.
func (r *Runtime) resolveConfigClaudeKey(cfg *config.Config, auth *coreauth.Auth) *config.ClaudeKey {
	// Normalize source data before building the derived payload.
	if auth == nil || cfg == nil || isFileBackedModelAuth(auth) {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range cfg.ClaudeKey {
		entry := &cfg.ClaudeKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && attrBase != "" {
			if strings.EqualFold(cfgKey, attrKey) && strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range cfg.ClaudeKey {
			entry := &cfg.ClaudeKey[i]
			if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
				return entry
			}
		}
	}
	return nil
}

// resolveConfigGeminiKey resolves a config gemini key.
func (r *Runtime) resolveConfigGeminiKey(cfg *config.Config, auth *coreauth.Auth) *config.GeminiKey {
	// Normalize source data before building the derived payload.
	if cfg == nil {
		return nil
	}
	return resolveConfigGeminiKeyEntry(auth, cfg.GeminiKey)
}

// resolveConfigInteractionsKey resolves a config native Interactions key.
func (r *Runtime) resolveConfigInteractionsKey(cfg *config.Config, auth *coreauth.Auth) *config.GeminiKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigGeminiKeyEntry(auth, cfg.InteractionsKey)
}

func resolveConfigGeminiKeyEntry(auth *coreauth.Auth, entries []config.GeminiKey) *config.GeminiKey {
	if auth == nil || isFileBackedModelAuth(auth) {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	matchesCredentials := func(entry config.GeminiKey) bool {
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && attrBase != "" {
			return strings.EqualFold(cfgKey, attrKey) && strings.EqualFold(cfgBase, attrBase)
		}
		if attrKey != "" {
			return strings.EqualFold(cfgKey, attrKey) && (cfgBase == "" || strings.EqualFold(cfgBase, attrBase))
		}
		return attrBase != "" && strings.EqualFold(cfgBase, attrBase)
	}
	if auth.Attributes != nil {
		index, errIndex := strconv.Atoi(strings.TrimSpace(auth.Attributes["config_index"]))
		if errIndex == nil && index >= 0 && index < len(entries) && matchesCredentials(entries[index]) {
			return &entries[index]
		}
	}
	for i := range entries {
		entry := entries[i]
		if matchesCredentials(entry) && strings.EqualFold(strings.TrimSpace(entry.Prefix), strings.TrimSpace(auth.Prefix)) && strings.EqualFold(strings.TrimSpace(entry.ProxyURL), strings.TrimSpace(auth.ProxyURL)) {
			return &entries[i]
		}
	}
	for i := range entries {
		if matchesCredentials(entries[i]) {
			return &entries[i]
		}
	}
	return nil
}

// resolveConfigVertexCompatKey resolves a config vertex compat key.
func (r *Runtime) resolveConfigVertexCompatKey(cfg *config.Config, auth *coreauth.Auth) *config.VertexCompatKey {
	// Normalize source data before building the derived payload.
	if auth == nil || cfg == nil || isFileBackedModelAuth(auth) {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range cfg.VertexCompatAPIKey {
		entry := &cfg.VertexCompatAPIKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range cfg.VertexCompatAPIKey {
			entry := &cfg.VertexCompatAPIKey[i]
			if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
				return entry
			}
		}
	}
	return nil
}

// resolveConfigCodexKey resolves a config codex key.
func (r *Runtime) resolveConfigCodexKey(cfg *config.Config, auth *coreauth.Auth) *config.CodexKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.CodexKey)
}

// resolveConfigXAIKey resolves a config xAI key.
func (r *Runtime) resolveConfigXAIKey(cfg *config.Config, auth *coreauth.Auth) *config.XAIKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.XAIKey)
}

// resolveConfigMetaKey resolves a config Meta key.
func (r *Runtime) resolveConfigMetaKey(cfg *config.Config, auth *coreauth.Auth) *config.MetaKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.MetaKey)
}

func isFileBackedModelAuth(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	if auth.Attributes != nil {
		source := strings.TrimSpace(auth.Attributes["source"])
		if strings.HasPrefix(source, "config:") {
			return false
		}
		if strings.TrimSpace(auth.Attributes["path"]) != "" || source != "" ||
			strings.EqualFold(strings.TrimSpace(auth.Attributes[coreauth.AttributePluginAuth]), "true") ||
			strings.TrimSpace(auth.Attributes["plugin_id"]) != "" {
			return true
		}
	}
	return strings.TrimSpace(auth.FileName) != ""
}

func resolveConfigCodexStyleKey(auth *coreauth.Auth, entries []config.CodexKey) *config.CodexKey {
	if auth == nil || isFileBackedModelAuth(auth) {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	for i := range entries {
		entry := &entries[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	return nil
}

// applyModelNamespace qualifies a provider catalog entry for public routing while
// keeping its canonical source and bare metadata key separate.
func applyModelNamespace(model *ModelInfo, provider, nativeID, routeID string) {
	if model == nil {
		return
	}
	prefix := provider + "/"
	model.ID = prefix + routeID
	model.SourceModelID = prefix + nativeID
	model.MetadataModelID = nativeID
}

func setCopilotModelDisplayName(model *ModelInfo, nativeID string) {
	if model == nil {
		return
	}
	displayName := strings.TrimSpace(model.DisplayName)
	if displayName == "" {
		displayName = nativeID
	}
	const suffix = " (Copilot)"
	model.DisplayName = strings.TrimSuffix(displayName, suffix) + suffix
}

// applyExcludedModels filters models matching any exclusion pattern.
func applyExcludedModels(models []*ModelInfo, excluded []string) []*ModelInfo {
	if len(models) == 0 || len(excluded) == 0 {
		return models
	}

	patterns := config.NormalizeExcludedModels(excluded)
	if len(patterns) == 0 {
		return models
	}

	filtered := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model != nil && !matchesExcludedModel(patterns, model.ID, model.SourceModelID) {
			filtered = append(filtered, model)
		}
	}
	return filtered
}

// matchesExcludedModel checks normalized exclusion patterns against both names of a route.
func matchesExcludedModel(patterns []string, publicID, sourceID string) bool {
	if len(patterns) == 0 {
		return false
	}
	publicID = strings.ToLower(strings.TrimSpace(publicID))
	sourceID = strings.ToLower(strings.TrimSpace(sourceID))
	for _, pattern := range patterns {
		if matchWildcard(pattern, publicID) || (sourceID != "" && sourceID != publicID && matchWildcard(pattern, sourceID)) {
			return true
		}
	}
	return false
}

// applyModelPrefixes applies credential prefixes to published models.
// When prefixes are optional, explicit published names take precedence over
// prefixed copies that would collide with them.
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
		clone := *model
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

// matchWildcard handles a match wildcard.
func matchWildcard(pattern, value string) bool {
	// Keep validation before state changes so failures leave existing data intact.
	if pattern == "" {
		return false
	}

	if !strings.Contains(pattern, "*") {
		return pattern == value
	}

	parts := strings.Split(pattern, "*")
	if prefix := parts[0]; prefix != "" {
		if !strings.HasPrefix(value, prefix) {
			return false
		}
		value = value[len(prefix):]
	}

	if suffix := parts[len(parts)-1]; suffix != "" {
		if !strings.HasSuffix(value, suffix) {
			return false
		}
		value = value[:len(value)-len(suffix)]
	}

	for i := 1; i < len(parts)-1; i++ {
		segment := parts[i]
		if segment == "" {
			continue
		}
		idx := strings.Index(value, segment)
		if idx < 0 {
			return false
		}
		value = value[idx+len(segment):]
	}

	return true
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
func buildConfigModels[T modelEntry](models []T, ownedBy, modelType string) []*ModelInfo {
	// Normalize source data before building the derived payload.
	if len(models) == 0 {
		return nil
	}
	now := time.Now().Unix()
	out := make([]*ModelInfo, 0, len(models))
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
		info := &ModelInfo{
			ID:                alias,
			Object:            "model",
			Created:           now,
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

// buildVertexCompatConfigModels builds a vertex compat config models.
func buildVertexCompatConfigModels(entry *config.VertexCompatKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "google", "vertex")
}

// buildGeminiConfigModels builds a gemini config models.
func buildGeminiConfigModels(entry *config.GeminiKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "google", "gemini")
}

// buildClaudeConfigModels builds a claude config models.
func buildClaudeConfigModels(entry *config.ClaudeKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "anthropic", "claude")
}

// buildXAIConfigModels builds xAI config models.
func buildXAIConfigModels(entry *config.XAIKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "xai", "xai")
}

// buildMetaConfigModels builds Meta config models.
func buildMetaConfigModels(entry *config.MetaKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "meta", "meta")
}

// buildCodexConfigModels selects the explicit list or the current Pro catalog for an API key.
func buildCodexConfigModels(entry *config.CodexKey) []*ModelInfo {
	if entry != nil && len(entry.Models) > 0 {
		return buildConfigModels(entry.Models, "openai", "openai")
	}
	models := registry.GetCodexProModels()
	for _, model := range models {
		if model != nil {
			model.SupportConfigurationUpdate = false
		}
	}
	return models
}

// rewriteModelInfoName rewrites a model info name.
func rewriteModelInfoName(name, oldID, newID string) string {
	// Normalize source data before building the derived payload.
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return name
	}
	oldID = strings.TrimSpace(oldID)
	newID = strings.TrimSpace(newID)
	if oldID == "" || newID == "" {
		return name
	}
	if strings.EqualFold(oldID, newID) {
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

// applyOAuthModelAlias applies an o auth model alias.
func applyOAuthModelAlias(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	// Resolve credential context before calling upstream OAuth services.
	if cfg == nil || len(models) == 0 {
		return models
	}
	channel := coreauth.OAuthModelAliasChannel(provider, authKind)
	if channel == "" || len(cfg.OAuthModelAlias) == 0 {
		return models
	}
	aliases := cfg.OAuthModelAlias[channel]
	if len(aliases) == 0 {
		return models
	}

	forward := make(map[string][]config.OAuthModelAlias, len(aliases))
	for _, configured := range aliases {
		name := strings.TrimSpace(configured.Name)
		alias := strings.TrimSpace(configured.Alias)
		if name == "" || alias == "" || strings.EqualFold(name, alias) {
			continue
		}
		entry := configured
		entry.Name = name
		entry.Alias = alias
		key := strings.ToLower(name)
		forward[key] = append(forward[key], entry)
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
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, model)
			continue
		}

		keepOriginal := false
		for _, entry := range entries {
			if entry.Fork {
				keepOriginal = true
				break
			}
		}
		if keepOriginal {
			if _, exists := seen[key]; !exists {
				seen[key] = struct{}{}
				out = append(out, model)
			}
		}

		addedAlias := false
		for _, entry := range entries {
			mappedID := entry.Alias
			if strings.EqualFold(mappedID, id) {
				continue
			}
			aliasKey := strings.ToLower(mappedID)
			if _, exists := seen[aliasKey]; exists {
				continue
			}
			seen[aliasKey] = struct{}{}
			clone := *model
			clone.ID = mappedID
			if clone.SourceModelID != "" && entry.ForceMapping {
				clone.ResponseModelAlias = mappedID
			}
			if clone.MetadataModelID == "" {
				clone.MetadataModelID = id
			}
			if displayName := strings.TrimSpace(entry.DisplayName); displayName != "" {
				clone.DisplayName = displayName
			}
			if clone.Name != "" {
				clone.Name = rewriteModelInfoName(clone.Name, id, mappedID)
			}
			out = append(out, &clone)
			addedAlias = true
		}

		if !keepOriginal && !addedAlias {
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, model)
		}
	}
	return out
}
