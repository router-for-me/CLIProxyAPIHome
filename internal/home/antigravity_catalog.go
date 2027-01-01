package home

import (
	"maps"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

// The SDK parses the catalog. Home also accepts legacy capability names and
// must distinguish an unusable response from an explicitly empty catalog.
func parseAntigravityModelCapabilityHints(body []byte) (antigravityModelCapabilityHints, bool) {
	catalog, ok := sdkgrant.ParseAntigravityModelCapabilityHints(body)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	hints := antigravityModelCapabilityHints{AntigravityModelCapabilityHints: catalog}
	if hints.ModelIDs != nil {
		maps.DeleteFunc(hints.UnavailableModelIDs, func(id string, _ struct{}) bool {
			return !validAntigravityCatalogID(id)
		})
		hasEntries := false
		ojson.GetBytes(body, "models").ForEach(func(key, model ojson.Result) bool {
			hasEntries = true
			id := sdkgrant.NormalizeAntigravityModelID(key.Str)
			if _, listed := hints.CatalogModels[id]; !listed || !model.IsObject() {
				return true
			}
			if visibility := model.Get("visibility"); visibility.Exists() && visibility.Type != ojson.Null && visibility.Type != ojson.String {
				hints.denyCatalogModel(id)
				return true
			}
			addLegacy := func(camel, snake string, set *map[string]struct{}) {
				if model.Get(snake).Type != ojson.True || model.Get(camel).Type != ojson.Null {
					return
				}
				if *set == nil {
					*set = make(map[string]struct{})
				}
				(*set)[id] = struct{}{}
			}
			addLegacy("supportsAdaptiveThinking", "supports_adaptive_thinking", &hints.AdaptiveThinkingModelIDs)
			addLegacy("supportsThoughtCirculation", "supports_thought_circulation", &hints.ThoughtCirculationModelIDs)
			addLegacy("supportsDeferredToolLoading", "supports_deferred_tool_loading", &hints.DeferredToolLoadingModelIDs)
			return true
		})
		if hasEntries && len(hints.CatalogModels) == 0 && len(hints.UnavailableModelIDs) == 0 {
			return antigravityModelCapabilityHints{}, false
		}
		// ModelIDs also includes untyped entries in standalone CPA. Only
		// catalog objects can authorize a model in Home's shared snapshot.
		for id := range hints.ModelIDs {
			if _, listed := hints.CatalogModels[id]; !listed {
				delete(hints.ModelIDs, id)
				delete(hints.AdaptiveThinkingModelIDs, id)
				delete(hints.ThoughtCirculationModelIDs, id)
				delete(hints.DeferredToolLoadingModelIDs, id)
				delete(hints.MidConversationDeveloperInstructionsModelIDs, id)
				delete(hints.ModelThinkingLevels, id)
			}
		}
		maps.DeleteFunc(hints.ModelEnums, func(id, _ string) bool {
			_, listed := hints.ModelIDs[sdkgrant.NormalizeAntigravityModelID(id)]
			return !listed
		})
	}
	if tiers := hints.TieredModelIDs; tiers != nil {
		invalid := func(id string) bool { return !validAntigravityCatalogID(id) }
		tiers.FlashLite = slices.DeleteFunc(tiers.FlashLite, invalid)
		tiers.Flash = slices.DeleteFunc(tiers.Flash, invalid)
		tiers.Pro = slices.DeleteFunc(tiers.Pro, invalid)
	}
	hints.filterDeniedCatalogModels()
	return hints, true
}

func validAntigravityCatalogID(id string) bool {
	return id != "" && strings.IndexFunc(id, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.')
	}) < 0
}

func isAntigravityBusinessAuth(auth *coreauth.Auth) bool {
	switch sdk.AntigravityAuthMode(auth.AntigravityCredential()) {
	case "business_agent_platform_paygo", "business_licensed_enterprise":
		return true
	default:
		return false
	}
}

func isAntigravityBusinessModel(id string) bool {
	switch id {
	case antigravityOrchestratorProModelID, antigravityOrchestratorProG1ModelID, antigravityOrchestratorWorkerModelID:
		return true
	default:
		return false
	}
}

func (h *antigravityModelCapabilityHints) removeBusinessCatalogModels() {
	for _, id := range []string{antigravityOrchestratorProModelID, antigravityOrchestratorProG1ModelID, antigravityOrchestratorWorkerModelID} {
		h.denyCatalogModel(id)
	}
	h.filterDeniedCatalogModels()
}

func (h *antigravityModelCapabilityHints) denyCatalogModel(id string) {
	if !validAntigravityCatalogID(id) {
		return
	}
	if h.UnavailableModelIDs == nil {
		h.UnavailableModelIDs = make(map[string]struct{})
	}
	h.UnavailableModelIDs[id] = struct{}{}
}

func (h *antigravityModelCapabilityHints) filterDeniedCatalogModels() {
	if len(h.UnavailableModelIDs) == 0 {
		return
	}
	blocked := func(id string) bool {
		_, denied := h.UnavailableModelIDs[sdkgrant.NormalizeAntigravityModelID(id)]
		return denied
	}
	for id := range h.UnavailableModelIDs {
		delete(h.ModelIDs, id)
		delete(h.CatalogModels, id)
		delete(h.WebSearchModelIDs, id)
		delete(h.AdaptiveThinkingModelIDs, id)
		delete(h.ThoughtCirculationModelIDs, id)
		delete(h.DeferredToolLoadingModelIDs, id)
		delete(h.MidConversationDeveloperInstructionsModelIDs, id)
		delete(h.ModelThinkingLevels, id)
		delete(h.AICodeExperiences, id)
		delete(h.AICodeExperiences, "models/"+id)
	}
	maps.DeleteFunc(h.ModelEnums, func(id, _ string) bool { return blocked(id) })
	maps.DeleteFunc(h.ThinkingWebSearch, func(id string, _ bool) bool { return blocked(id) })
	for group, levels := range h.ThinkingGroups {
		maps.DeleteFunc(levels, func(level string, _ int) bool { return blocked(group + "-" + level) })
		if len(levels) == 0 || blocked(group) {
			delete(h.ThinkingGroups, group)
		}
	}
	var deniedAliases []string
	for id, target := range h.DeprecatedModelReroutes {
		resolvedID, _, _ := h.ResolveDeprecatedModel(id)
		if blocked(id) || blocked(target) || blocked(resolvedID) {
			deniedAliases = append(deniedAliases, id)
		}
	}
	for _, id := range deniedAliases {
		delete(h.DeprecatedModelReroutes, id)
		delete(h.DeprecatedModelEnums, id)
	}
	if tiers := h.TieredModelIDs; tiers != nil {
		tiers.FlashLite = slices.DeleteFunc(tiers.FlashLite, blocked)
		tiers.Flash = slices.DeleteFunc(tiers.Flash, blocked)
		tiers.Pro = slices.DeleteFunc(tiers.Pro, blocked)
	}
}

// buildCatalog keeps Home's stricter descriptor and business grants separate
// from the SDK's shared model, deprecation and family publication rules.
func (h antigravityModelCapabilityHints) buildCatalog(static []*ModelInfo, opts publication.AntigravityOptions) ([]*ModelInfo, []*ModelInfo) {
	hints := h.AntigravityModelCapabilityHints.Clone()
	for id, entry := range hints.CatalogModels {
		// A bare enum can authorize a static model, not create a new public definition.
		if !isAntigravityBusinessModel(id) && entry.DisplayName == "" && entry.Description == "" && entry.InputTokenLimit == 0 &&
			entry.OutputTokenLimit == 0 && len(entry.InputModalities) == 0 && len(entry.OutputModalities) == 0 && len(entry.ThinkingLevels) == 0 {
			delete(hints.CatalogModels, id)
			continue
		}
		slices.Sort(entry.InputModalities)
		slices.Sort(entry.OutputModalities)
	}
	for _, id := range []string{antigravityOrchestratorProModelID, antigravityOrchestratorProG1ModelID, antigravityOrchestratorWorkerModelID} {
		if _, listed := hints.CatalogModels[id]; !opts.Business || !listed {
			delete(hints.ModelIDs, id)
			delete(hints.DeprecatedModelReroutes, id)
		}
	}
	base := make([]*metadata.ModelInfo, len(static))
	for i, model := range static {
		base[i] = model.SDKModel()
	}
	models, candidates := publication.BuildAntigravityCatalog(base, hints, opts)
	return homeCatalogModels(models), homeCatalogModels(candidates)
}

func homeCatalogModels(models []*metadata.ModelInfo) []*ModelInfo {
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		info := registry.ModelFromSDK(model)
		if model.SupportsWebSearch && (info.NativeCapabilities == nil || info.NativeCapabilities.WebSearch == nil) {
			if info.NativeCapabilities == nil {
				info.NativeCapabilities = &registry.NativeCapabilities{}
			}
			info.NativeCapabilities.WebSearch = new(true)
		}
		out = append(out, info)
	}
	return out
}

func validAntigravityCatalogKey(raw string) string {
	id := sdkgrant.NormalizeAntigravityModelID(raw)
	if !validAntigravityCatalogID(id) {
		return ""
	}
	return id
}

// projectAntigravityCatalogAliases preserves Home's distinction between a model
// published under its own ID and one advertised through a legacy name alias.
// The SDK already decodes both spellings into ModelID, so only the original
// response can tell which entries may override a shared alias.
func projectAntigravityCatalogAliases(cfg *sdkgrant.AICodeConfigResponse) {
	root := ojson.ParseBytes(cfg.RawBody)
	field := func(node ojson.Result, camel, snake string) ojson.Result {
		if v := node.Get(camel); v.Type != ojson.Null {
			return v
		}
		return node.Get(snake)
	}
	enabled := make(map[string]bool)
	aliases := make(map[*sdkgrant.AICodeConfigModel]bool)
	var disabledAliases []*sdkgrant.AICodeConfigModel
	denied := make(map[string]bool)
	prepare := func(m *sdkgrant.AICodeConfigModel, raw ojson.Result, disabled bool) {
		if visibility := raw.Get("visibility"); visibility.Type != ojson.Null && visibility.Type != ojson.String {
			m.Unavailable = true
		}
		if !isValidAntigravityAICodeClientModelEnumName(m.ClientModelEnumName) {
			m.ClientModelEnumName = ""
		}
		id := validAntigravityCatalogKey(m.ModelID)
		if id == "" || (strings.TrimSpace(field(raw, "modelId", "model_id").Str) == "" && field(raw, "modelName", "model_name").Str != "") {
			aliases[m] = true
			id = validAntigravityCatalogKey(strings.TrimPrefix(strings.TrimSpace(m.Name), "models/"))
			if id == "" {
				m.Name = strings.TrimSpace(field(raw, "modelName", "model_name").Str)
				id = validAntigravityCatalogKey(strings.TrimPrefix(m.Name, "models/"))
			}
		}
		m.ModelID = id
		if id == "" {
			m.Name = ""
			return
		}
		if disabled || m.Disabled || m.Unavailable {
			if aliases[m] {
				disabledAliases = append(disabledAliases, m)
			} else {
				denied[id] = true
			}
		} else if !aliases[m] {
			enabled[id] = true
		}
	}
	rawModels := field(root, "availableModels", "available_models").Array()
	for i := range cfg.AvailableModels {
		var raw ojson.Result
		if i < len(rawModels) {
			raw = rawModels[i]
		}
		prepare(&cfg.AvailableModels[i], raw, false)
	}
	rawExperiences := field(root, "availableExperiences", "available_experiences").Array()
	for i := range cfg.AvailableExperiences {
		exp := &cfg.AvailableExperiences[i]
		var raw ojson.Result
		if i < len(rawExperiences) {
			raw = rawExperiences[i].Get("model")
		}
		prepare(&exp.Model, raw, exp.Disabled)
		if !isValidAntigravityAICodeClientModelEnumName(exp.ClientModelEnumName) {
			// The SDK indexes trimmed enums, but Home only publishes exact proto names.
			if key := sdkgrant.NormalizeAntigravityModelID(exp.ClientModelEnumName); cfg.ModelToExperience[key] == exp.Name {
				delete(cfg.ModelToExperience, key)
			}
			exp.ClientModelEnumName = ""
		}
	}
	// Disabled aliases must not revoke an independently enabled exact ID.
	for _, m := range disabledAliases {
		if enabled[m.ModelID] {
			m.ModelID, m.Name = "", ""
		} else {
			denied[m.ModelID] = true
		}
	}
	disabledNames := make(map[string]bool)
	for _, exp := range cfg.AvailableExperiences {
		if exp.Disabled || exp.Model.Disabled || exp.Model.Unavailable || denied[exp.Model.ModelID] {
			if name := strings.TrimSpace(exp.Name); name != "" {
				disabledNames[name] = true
			}
		}
	}
	// Keep SDK-provided aliases, including base models and enum keys. Home
	// additionally publishes resource names and prioritizes explicit IDs.
	maps.DeleteFunc(cfg.ModelToExperience, func(key, name string) bool {
		id := strings.TrimPrefix(key, "models/")
		return !validAntigravityCatalogID(id) || denied[id] || disabledNames[name]
	})
	priorities := make(map[string]int)
	for i := range cfg.AvailableExperiences {
		exp := &cfg.AvailableExperiences[i]
		name := strings.TrimSpace(exp.Name)
		if disabledNames[name] {
			if !exp.Disabled && !exp.Model.Disabled && !exp.Model.Unavailable && !denied[exp.Model.ModelID] {
				exp.Model = sdkgrant.AICodeConfigModel{}
			}
			exp.Disabled = true
			continue
		}
		if name == "" {
			continue
		}
		add := func(key string, priority int) {
			if key != "" && !denied[strings.TrimPrefix(key, "models/")] && priority > priorities[key] {
				cfg.ModelToExperience[key], priorities[key] = name, priority
			}
		}
		if id := exp.Model.ModelID; id != "" && !aliases[&exp.Model] {
			add(id, 2)
			add("models/"+id, 2)
		}
		rawName := strings.TrimSpace(exp.Model.Name)
		if id := validAntigravityCatalogKey(strings.TrimPrefix(rawName, "models/")); id != "" {
			add(id, 1)
			if strings.HasPrefix(rawName, "models/") {
				add("models/"+id, 1)
			}
		}
	}
}
