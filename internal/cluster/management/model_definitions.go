package management

import (
	"iter"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

// GetAuthFileModels returns an auth file models.
func (h *Handler) GetAuthFileModels(c *gin.Context) {
	h.getCredentialModels(c, false)
}

// GetCredentialModelsV8 includes the IDs accepted by credential exclusion rules.
func (h *Handler) GetCredentialModelsV8(c *gin.Context) {
	h.getCredentialModels(c, true)
}

func (h *Handler) getCredentialModels(c *gin.Context, includeCandidates bool) {
	// Normalize source data before building the derived payload.
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}

	ctx, cancel := h.requestContext(c)
	defer cancel()
	auths, errAuths := h.repo.ListAuths(ctx)
	if errAuths != nil {
		respondError(c, http.StatusInternalServerError, "auth_load_failed", errAuths)
		return
	}

	authID := ""
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if auth.ID == name || auth.Index == name || authFileDisplayName(auth) == name || authFileName(auth) == name {
			authID = auth.ID
			break
		}
		if strings.TrimSuffix(name, ".json") == auth.ID {
			authID = auth.ID
			break
		}
	}
	if authID == "" {
		authID = name
	}

	if includeCandidates {
		h.runtime.PruneCopilotModels()
	}
	models := registry.GetGlobalRegistry().GetModelsForClient(authID)
	response := gin.H{"models": credentialModelEntries(models)}
	if includeCandidates {
		candidates := registry.GetGlobalRegistry().GetModelCandidatesForClient(authID)
		response["exclusion_models"] = nil
		if candidates != nil {
			response["exclusion_models"] = credentialModelEntries(candidates)
		}
	}
	c.JSON(http.StatusOK, response)
}

func credentialModelEntries(models []*registry.ModelInfo) []gin.H {
	result := make([]gin.H, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		entry := gin.H{"id": model.ID}
		if model.DisplayName != "" {
			entry["display_name"] = model.DisplayName
		}
		if model.Type != "" {
			entry["type"] = model.Type
		}
		if model.OwnedBy != "" {
			entry["owned_by"] = model.OwnedBy
		}
		result = append(result, entry)
	}
	return result
}

// GetModels returns static or currently available model definitions.
func (h *Handler) GetModels(c *gin.Context) {
	h.getModels(c, false)
}

// GetModelsV8 includes billing identities for available routes and namespaced static models.
func (h *Handler) GetModelsV8(c *gin.Context) {
	h.getModels(c, true)
}

func (h *Handler) getModels(c *gin.Context, includeBillingModels bool) {
	scope := strings.ToLower(strings.TrimSpace(firstNonEmptyQuery(c, "scope", "source", "mode", "type")))
	if scope == "" {
		scope = "available"
	}

	switch scope {
	case "available", "active", "current":
		if includeBillingModels {
			h.runtime.PruneCopilotModels()
			routes, _, errRoutes := h.runtime.LocalExecutorRoutes(c.Request.Context(), "")
			if errRoutes != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "ACP model catalog unavailable"})
				return
			}
			c.JSON(http.StatusOK, gin.H{"scope": "available", "models": h.availableBillingModelDefinitions(routes)})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"scope":  "available",
			"models": registry.GetGlobalRegistry().GetAvailableModelDefinitions(),
		})
	case "static", "all-static", "definitions":
		channel := strings.TrimSpace(firstNonEmptyQuery(c, "channel", "provider"))
		if channel == "" {
			groups := registry.GetAllStaticModelDefinitions()
			models := make(gin.H, len(groups))
			for name, definitions := range groups {
				models[name] = staticModelResponse(name, definitions, includeBillingModels)
			}
			c.JSON(http.StatusOK, gin.H{
				"scope":  "static",
				"models": models,
			})
			return
		}
		models := registry.GetStaticModelDefinitionsByChannel(channel)
		if models == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unknown channel", "channel": channel})
			return
		}
		channel = strings.ToLower(channel)
		c.JSON(http.StatusOK, gin.H{
			"scope":   "static",
			"channel": channel,
			"models":  staticModelResponse(channel, models, includeBillingModels),
		})
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid scope", "scope": scope})
	}
}

// GetStaticModelDefinitions returns a static model definitions.
func (h *Handler) GetStaticModelDefinitions(c *gin.Context) {
	channel := strings.TrimSpace(c.Param("channel"))
	if channel == "" {
		channel = strings.TrimSpace(c.Query("channel"))
	}
	if channel == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "channel is required"})
		return
	}

	normalizedChannel := strings.ToLower(channel)
	models := registry.GetStaticModelDefinitionsByChannel(normalizedChannel)
	fromStatic := models != nil
	var candidates []*registry.ModelInfo
	if normalizedChannel == "antigravity" {
		candidates = registry.GetGlobalRegistry().GetModelCandidatesByProvider("antigravity")
	} else {
		candidates = registry.GetGlobalRegistry().GetChannelModelCandidatesByProvider(normalizedChannel)
	}
	if !fromStatic && h != nil && h.runtime != nil {
		if pluginModels := h.runtime.PluginModelsForProvider(normalizedChannel); len(pluginModels) > 0 {
			models = pluginModels
		}
	}
	if !fromStatic && len(models) == 0 && len(candidates) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown channel", "channel": channel})
		return
	}
	for _, model := range models {
		if model != nil {
			model.ID = catalogRouteModelID(normalizedChannel, model.ID)
			if !fromStatic && len(model.Providers) == 0 {
				model.Providers = []string{normalizedChannel}
			}
		}
	}
	if len(candidates) > 0 {
		models = mergeModelDefinitionCandidates(normalizedChannel, models, candidates)
	}

	c.JSON(http.StatusOK, gin.H{
		"channel": normalizedChannel,
		"models":  models,
	})
}

func mergeModelDefinitionCandidates(provider string, base, candidates []*registry.ModelInfo) []*registry.ModelInfo {
	if len(candidates) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base)+len(candidates))
	for _, model := range base {
		if model == nil {
			continue
		}
		if key := strings.ToLower(strings.TrimSpace(model.ID)); key != "" {
			seen[key] = struct{}{}
		}
	}
	merged := append([]*registry.ModelInfo(nil), base...)
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		id := strings.TrimSpace(candidate.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		candidate.ID = id
		if len(candidate.Providers) == 0 && provider != "" {
			candidate.Providers = []string{provider}
		}
		merged = append(merged, candidate)
	}
	return merged
}

func catalogRouteModelID(channel, id string) string {
	if channel != "copilot" && channel != "devin" {
		return id
	}
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, channel+"/") {
		return id
	}
	return channel + "/" + id
}

// Billing identities are resolved per credential, because one public alias may
// refer to different upstream models even within the same provider.
type billingModelTarget struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type billingModelDefinition struct {
	*registry.ModelInfo
	BillingModels []billingModelTarget `json:"billing_models"`
	RouteSource   string               `json:"route_source,omitempty"`
}

func staticModelResponse(channel string, models []*registry.ModelInfo, includeBillingModels bool) any {
	if !includeBillingModels || (channel != "copilot" && channel != "devin") || len(models) == 0 {
		return models
	}
	definitions := make([]billingModelDefinition, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		id := catalogRouteModelID(channel, model.ID)
		definitions = append(definitions, billingModelDefinition{
			ModelInfo:     model,
			BillingModels: []billingModelTarget{{Provider: channel, Model: id}},
		})
	}
	return definitions
}

type billingModelRoute struct {
	ID              string
	Target          billingModelTarget
	PublishedSource bool
}

func (h *Handler) availableBillingRoutes(models []*registry.ModelInfo) iter.Seq[billingModelRoute] {
	return func(yield func(billingModelRoute) bool) {
		if h == nil || h.runtime == nil || h.runtime.CoreManager() == nil || len(models) == 0 {
			return
		}
		available := make(map[string]struct{}, len(models))
		for _, model := range models {
			available[model.ID] = struct{}{}
		}
		modelRegistry := registry.GetGlobalRegistry()
		manager := h.runtime.CoreManager()
		for _, auth := range manager.List() {
			if auth == nil || auth.Disabled {
				continue
			}
			provider, routes := modelRegistry.GetClientModelRoutes(auth.ID)
			if provider == "" {
				continue
			}
			for _, route := range routes {
				if _, ok := available[route]; !ok {
					continue
				}
				model, publishedSource := manager.ResolveBillingModel(auth, route)
				if model == "" {
					continue
				}
				if !yield(billingModelRoute{
					ID:              route,
					Target:          billingModelTarget{Provider: provider, Model: model},
					PublishedSource: publishedSource,
				}) {
					return
				}
			}
		}
	}
}

func (h *Handler) availableBillingModelDefinitions(routes map[string]home.LocalExecutorRoute) []billingModelDefinition {
	models := registry.GetGlobalRegistry().GetAvailableModelDefinitions()
	targets := make(map[string]map[billingModelTarget]struct{}, len(models))
	for route := range h.availableBillingRoutes(models) {
		if targets[route.ID] == nil {
			targets[route.ID] = make(map[billingModelTarget]struct{})
		}
		targets[route.ID][route.Target] = struct{}{}
	}
	out := make([]billingModelDefinition, 0, len(models))
	for _, model := range models {
		items := make([]billingModelTarget, 0, len(targets[model.ID]))
		for target := range targets[model.ID] {
			items = append(items, target)
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].Provider != items[j].Provider {
				return items[i].Provider < items[j].Provider
			}
			return items[i].Model < items[j].Model
		})
		out = append(out, billingModelDefinition{ModelInfo: model, BillingModels: items, RouteSource: "credential"})
	}
	for _, route := range routes {
		out = append(out, billingModelDefinition{
			ModelInfo:     &route.Model,
			BillingModels: []billingModelTarget{{Provider: route.Plugin, Model: route.Model.SourceModelID}},
			RouteSource:   "acp",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
