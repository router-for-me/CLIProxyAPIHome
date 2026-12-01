package home

import (
	"maps"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

type antigravityTieredModelIDs struct {
	FlashLite []string `json:"flashLite,omitempty"`
	Flash     []string `json:"flash,omitempty"`
	Pro       []string `json:"pro,omitempty"`
}

func (t antigravityTieredModelIDs) isEmpty() bool {
	return len(t.FlashLite) == 0 && len(t.Flash) == 0 && len(t.Pro) == 0
}

func (t antigravityTieredModelIDs) clone() antigravityTieredModelIDs {
	return antigravityTieredModelIDs{slices.Clone(t.FlashLite), slices.Clone(t.Flash), slices.Clone(t.Pro)}
}

func parseAntigravityTieredModelIDs(root ojson.Result) (antigravityTieredModelIDs, bool) {
	node := antigravityCatalogField(root, "tieredModelIds", "tiered_model_ids")
	if !node.Exists() || node.Type == ojson.Null {
		return antigravityTieredModelIDs{}, true
	}
	if !node.IsObject() {
		return antigravityTieredModelIDs{}, false
	}
	parse := func(list ojson.Result) ([]string, bool) {
		if !list.Exists() || list.Type == ojson.Null {
			return nil, true
		}
		if !list.IsArray() {
			return nil, false
		}
		items := list.Array()
		if len(items) > antigravityMaxCatalogModels {
			return nil, false
		}
		seen := make(map[string]struct{}, len(items))
		var ids []string
		for _, item := range items {
			if item.Type != ojson.String {
				return nil, false
			}
			id := normalizeAntigravityFetchedModelID(item.Str)
			if _, exists := seen[id]; !exists && validAntigravityCatalogID(id) {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
		return ids, true
	}
	lite, okLite := parse(antigravityCatalogField(node, "flashLite", "flash_lite"))
	flash, okFlash := parse(node.Get("flash"))
	pro, okPro := parse(node.Get("pro"))
	return antigravityTieredModelIDs{lite, flash, pro}, okLite && okFlash && okPro
}

func antigravityCatalogField(node ojson.Result, camel, snake string) ojson.Result {
	if field := node.Get(camel); field.Exists() && field.Type != ojson.Null {
		return field
	}
	return node.Get(snake)
}

func validAntigravityCatalogID(id string) bool {
	return id != "" && strings.IndexFunc(id, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.')
	}) < 0
}

func unavailableAntigravityCatalogModel(node ojson.Result) bool {
	for _, key := range []string{"disabled", "isInternal", "is_internal", "internal", "internalOnly", "internal_only"} {
		if v := node.Get(key); v.Exists() && v.Type != ojson.Null && v.Type != ojson.False {
			return true
		}
	}
	for _, key := range []string{"authorized", "available", "public", "isPublic", "is_public"} {
		if v := node.Get(key); v.Exists() && v.Type != ojson.Null && v.Type != ojson.True {
			return true
		}
	}
	if v := node.Get("visibility"); v.Exists() && v.Type != ojson.Null {
		switch strings.ToUpper(strings.TrimSpace(v.Str)) {
		case "PUBLIC", "AUTHORIZED":
			return false
		case "":
			return v.Type != ojson.String
		default:
			return true
		}
	}
	return false
}

func isAntigravityBusinessAuth(auth *coreauth.Auth) bool {
	switch extractAntigravityAuthMode(auth) {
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
	if h.unavailableModelIDs == nil {
		h.unavailableModelIDs = make(map[string]struct{})
	}
	h.unavailableModelIDs[id] = struct{}{}
}

func (h *antigravityModelCapabilityHints) filterDeniedCatalogModels() {
	if len(h.unavailableModelIDs) == 0 {
		return
	}
	blocked := func(id string) bool {
		_, denied := h.unavailableModelIDs[normalizeAntigravityFetchedModelID(id)]
		return denied
	}
	for id := range h.unavailableModelIDs {
		delete(h.ModelIDs, id)
		delete(h.catalogModels, id)
		delete(h.WebSearchModelIDs, id)
		delete(h.AdaptiveThinkingModelIDs, id)
		delete(h.ThoughtCirculationModelIDs, id)
		delete(h.DeferredToolLoadingModelIDs, id)
		delete(h.MidConversationDeveloperInstructionsModelIDs, id)
		delete(h.ModelThinkingLevels, id)
		delete(h.AICodeExperiences, id)
	}
	maps.DeleteFunc(h.modelEnums, func(id, _ string) bool { return blocked(id) })
	maps.DeleteFunc(h.thinkingWebSearch, func(id string, _ bool) bool { return blocked(id) })
	for group, levels := range h.thinkingGroups {
		maps.DeleteFunc(levels, func(level string, _ int) bool { return blocked(group + "-" + level) })
		if len(levels) == 0 || blocked(group) {
			delete(h.thinkingGroups, group)
		}
	}
	var deniedAliases []string
	for id, target := range h.DeprecatedModelReroutes {
		resolvedID, _, _ := h.resolveDeprecatedModel(id)
		if blocked(id) || blocked(target) || blocked(resolvedID) {
			deniedAliases = append(deniedAliases, id)
		}
	}
	for _, id := range deniedAliases {
		delete(h.DeprecatedModelReroutes, id)
		delete(h.DeprecatedModelEnums, id)
	}
	h.TieredModelIDs.FlashLite = slices.DeleteFunc(h.TieredModelIDs.FlashLite, blocked)
	h.TieredModelIDs.Flash = slices.DeleteFunc(h.TieredModelIDs.Flash, blocked)
	h.TieredModelIDs.Pro = slices.DeleteFunc(h.TieredModelIDs.Pro, blocked)
}

func antigravityCatalogText(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 4096 {
		return ""
	}
	return strings.Clone(value)
}

func antigravityCatalogLimit(node ojson.Result) int {
	limit, okLimit := parseAntigravityExactJSONInt64(node)
	if !okLimit || limit <= 0 || limit > 1<<31-1 {
		return 0
	}
	return int(limit)
}

func antigravityCatalogMIMETypes(mimes []string) []string {
	var out []string
	for _, mime := range mimes {
		kind, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mime)), "/")
		switch kind {
		case "image", "audio", "video", "text":
		case "application":
			if !strings.EqualFold(strings.TrimSpace(mime), "application/pdf") {
				continue
			}
			kind = "document"
		default:
			continue
		}
		if !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	slices.Sort(out)
	return out
}

func (h *antigravityModelCapabilityHints) addCatalogModel(id string, model ModelInfo) {
	// Keep legacy listing behavior for entries that carry no model description or limits.
	if !isAntigravityBusinessModel(id) && model.DisplayName == "" && model.Description == "" && model.ContextLength == 0 &&
		model.MaxCompletionTokens == 0 && len(model.SupportedInputModalities) == 0 && len(model.SupportedOutputModalities) == 0 && model.Thinking == nil {
		return
	}
	if prior := h.catalogModels[id]; prior != nil {
		if prior.DisplayName != "" {
			model.DisplayName = prior.DisplayName
		}
		if prior.Description != "" {
			model.Description = prior.Description
		}
		if prior.ContextLength > 0 {
			model.ContextLength = prior.ContextLength
		}
		if prior.MaxCompletionTokens > 0 {
			model.MaxCompletionTokens = prior.MaxCompletionTokens
		}
		if len(prior.SupportedInputModalities) > 0 {
			model.SupportedInputModalities = prior.SupportedInputModalities
		}
		if len(prior.SupportedOutputModalities) > 0 {
			model.SupportedOutputModalities = prior.SupportedOutputModalities
		}
		if prior.Thinking != nil {
			model.Thinking = prior.Thinking
		}
	}
	if h.catalogModels == nil {
		h.catalogModels = make(map[string]*ModelInfo)
	}
	h.catalogModels[id] = &model
}

func (h antigravityModelCapabilityHints) publicCatalogModels(business bool) []*ModelInfo {
	var models []*ModelInfo
	for _, id := range slices.Sorted(maps.Keys(h.catalogModels)) {
		if _, allowed := h.ModelIDs[id]; !allowed || (!business && isAntigravityBusinessModel(id)) {
			continue
		}
		model := cloneAntigravityModelInfo(h.catalogModels[id])
		model.ID, model.Name = id, id
		model.Object, model.OwnedBy, model.Type = "model", "antigravity", "antigravity"
		if model.DisplayName == "" {
			model.DisplayName = id
		}
		models = append(models, model)
	}
	return models
}

func (m antigravityAICodeConfigModel) catalogModel() ModelInfo {
	out := ModelInfo{DisplayName: m.DisplayName, Description: m.Description, ContextLength: max(0, m.InputTokenLimit), MaxCompletionTokens: max(0, m.OutputTokenLimit)}
	inputs := slices.Clone(m.AgySupportedMimeTypes)
	var outputs []string
	for _, feature := range m.SupportedFeatures {
		switch feature {
		case "IMAGE_INPUT":
			inputs = append(inputs, "image/*")
		case "AUDIO_INPUT":
			inputs = append(inputs, "audio/*")
		case "VIDEO_INPUT":
			inputs = append(inputs, "video/*")
		case "DOCUMENT_INPUT":
			inputs = append(inputs, "application/pdf")
		case "IMAGE_OUTPUT":
			outputs = append(outputs, "image/*")
		case "AUDIO_OUTPUT":
			outputs = append(outputs, "audio/*")
		}
	}
	out.SupportedInputModalities = antigravityCatalogMIMETypes(inputs)
	out.SupportedOutputModalities = antigravityCatalogMIMETypes(outputs)
	var levels []string
	for _, raw := range m.SupportedThinkingLevels {
		if level := normalizeAntigravityThinkingLevel(raw); level != "" && !slices.Contains(levels, level) {
			levels = append(levels, level)
		}
	}
	if len(levels) > 0 {
		out.Thinking = &registry.ThinkingSupport{Levels: levels}
	}
	return out
}

func (h *antigravityModelCapabilityHints) addV1InternalCatalogModel(id string, node ojson.Result) {
	var mimes []string
	antigravityCatalogField(node, "supportedMimeTypes", "supported_mime_types").ForEach(func(k, v ojson.Result) bool {
		if v.Type == ojson.True {
			mimes = append(mimes, k.Str)
		}
		return true
	})
	h.addCatalogModel(id, ModelInfo{
		DisplayName:              antigravityCatalogText(antigravityCatalogField(node, "displayName", "display_name").Str),
		Description:              antigravityCatalogText(node.Get("description").Str),
		ContextLength:            antigravityCatalogLimit(antigravityCatalogField(node, "maxTokens", "max_tokens")),
		MaxCompletionTokens:      antigravityCatalogLimit(antigravityCatalogField(node, "maxOutputTokens", "max_output_tokens")),
		SupportedInputModalities: antigravityCatalogMIMETypes(mimes),
	})
}

func validAntigravityCatalogKey(raw string) string {
	id := normalizeAntigravityFetchedModelID(raw)
	if !validAntigravityCatalogID(id) {
		return ""
	}
	return id
}

func (m antigravityAICodeConfigModel) exactCatalogID() string {
	if m.modelIDFromName {
		return ""
	}
	return validAntigravityCatalogKey(m.ModelID)
}

func (m antigravityAICodeConfigModel) catalogID() string {
	if exact := m.exactCatalogID(); exact != "" {
		return exact
	}
	return validAntigravityCatalogKey(strings.TrimPrefix(strings.TrimSpace(m.Name), "models/"))
}

func (exp antigravityAICodeExperience) catalogID() string {
	if exp.Model == nil {
		return ""
	}
	return exp.Model.catalogID()
}

func antigravityCatalogModelExcluded(id string, excluded []string) bool {
	for _, raw := range excluded {
		if pattern := strings.ToLower(strings.TrimSpace(raw)); pattern != "" && matchWildcard(pattern, id) {
			return true
		}
	}
	return false
}

func (cfg *antigravityAICodeConfigResponse) deniedModelIDs() map[string]struct{} {
	enabledExact := make(map[string]struct{})
	for _, m := range cfg.AvailableModels {
		if id := m.exactCatalogID(); !m.Disabled && id != "" {
			enabledExact[id] = struct{}{}
		}
	}
	for _, exp := range cfg.AvailableExperiences {
		if !exp.Disabled && exp.Model != nil && !exp.Model.Disabled {
			if id := exp.Model.exactCatalogID(); id != "" {
				enabledExact[id] = struct{}{}
			}
		}
	}
	var denied antigravityModelCapabilityHints
	deny := func(m antigravityAICodeConfigModel) {
		if id := m.exactCatalogID(); id != "" {
			denied.denyCatalogModel(id)
		} else if id := m.catalogID(); id != "" {
			if _, independent := enabledExact[id]; !independent {
				denied.denyCatalogModel(id)
			}
		}
	}
	for _, m := range cfg.AvailableModels {
		if m.Disabled {
			deny(m)
		}
	}
	for _, exp := range cfg.AvailableExperiences {
		if exp.Model != nil && (exp.Disabled || exp.Model.Disabled) {
			deny(*exp.Model)
		}
	}
	return denied.unavailableModelIDs
}

// antigravityExperienceMappings ranks each key across all experiences, not just
// within one entry. A disabled variant never gets to claim a shared alias.
func antigravityExperienceMappings(exps []antigravityAICodeExperience, denied map[string]struct{}) (map[string]string, map[string]struct{}) {
	disabledNames := make(map[string]struct{})
	for _, exp := range exps {
		if _, blocked := denied[exp.catalogID()]; exp.Disabled || blocked || (exp.Model != nil && exp.Model.Disabled) {
			if name := strings.TrimSpace(exp.Name); name != "" {
				disabledNames[name] = struct{}{}
			}
		}
	}
	mappings := make(map[string]string)
	priorities := make(map[string]int)
	for _, exp := range exps {
		name := strings.TrimSpace(exp.Name)
		if _, disabled := disabledNames[name]; disabled || name == "" {
			continue
		}
		add := func(key string, priority int) {
			_, blocked := denied[strings.TrimPrefix(key, "models/")]
			if key != "" && !blocked && priority > priorities[key] {
				mappings[key], priorities[key] = name, priority
			}
		}
		if m := exp.Model; m != nil {
			if id := m.exactCatalogID(); id != "" {
				add(id, 3)
				add("models/"+id, 3)
			}
			rawName := strings.TrimSpace(m.Name)
			if id := validAntigravityCatalogKey(strings.TrimPrefix(rawName, "models/")); id != "" {
				add(id, 2)
				if strings.HasPrefix(rawName, "models/") {
					add("models/"+id, 2)
				}
			}
			add(validAntigravityCatalogKey(m.BaseModelID), 1)
		}
		if isValidAntigravityAICodeClientModelEnumName(exp.ClientModelEnumName) {
			add(validAntigravityCatalogKey(exp.ClientModelEnumName), 1)
		}
	}
	return mappings, disabledNames
}
