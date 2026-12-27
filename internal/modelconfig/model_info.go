package modelconfig

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"

	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

// ApplyCatalogCapabilities enriches both synthesized models and older DB snapshots.
func ApplyCatalogCapabilities(info *registry.ModelInfo, channel string) {
	view := info.SDKModel()
	metadata.ApplyConfiguredCapabilities(view, info.Name, channel, func(name, provider string) *metadata.ModelInfo {
		return registry.LookupStaticModelInfoByChannel(name, provider).SDKModel()
	})
	info.SupportsDecisions = view.SupportsDecisions
	info.NativeCapabilities = view.NativeCapabilities
	info.SupportedGenerationMethods = view.SupportedGenerationMethods
	info.SupportedInputModalities = view.SupportedInputModalities
	info.SupportedOutputModalities = view.SupportedOutputModalities
}

// ApplyVertexCapabilities projects just the publisher and reasoning controls,
// preserving Home's display names and response mappings.
func ApplyVertexCapabilities(models []*registry.ModelInfo, entry *config.VertexCompatKey) {
	if len(models) == 0 || entry == nil {
		return
	}
	key := &sdkconfig.VertexCompatKey{OpenAPI: entry.OpenAPI}
	for _, model := range entry.Models {
		key.Models = append(key.Models, sdkconfig.VertexCompatModel{Name: model.Name, Alias: model.Alias, OpenAPI: model.OpenAPI})
	}
	views := make([]*metadata.ModelInfo, len(models))
	for i, model := range models {
		views[i] = model.SDKModel()
	}
	publication.ApplyVertexCapabilities(views, key)
	for i, view := range views {
		if view != nil {
			models[i].OwnedBy, models[i].Thinking = view.OwnedBy, view.Thinking
		}
	}
}

// ApplyConfiguredCapabilities applies explicit overrides without changing legacy defaults.
func ApplyConfiguredCapabilities(info *registry.ModelInfo, model any) {
	channel := info.Type
	if channel == "openai" {
		channel = "codex"
	}
	ApplyCatalogCapabilities(info, channel)
	if entry, ok := model.(config.CodexModel); ok && info.Type == "openai" {
		info.SupportConfigurationUpdate = entry.SupportConfigurationUpdate
	}
	if entry, ok := model.(interface {
		GetThinking() *registry.ThinkingSupport
	}); ok && entry.GetThinking() != nil {
		info.Thinking = metadata.NormalizeThinkingSupport(entry.GetThinking())
		info.UserDefined = false
	}
	if entry, ok := model.(interface{ GetMaxContextLength() int }); ok && entry.GetMaxContextLength() > 0 {
		info.ContextLength = entry.GetMaxContextLength()
	}
}

// IsImplicitCodexBuiltin identifies image defaults injected into older credential snapshots.
// An explicit thinking override also clears user_defined, but retains its configured thinking.
func IsImplicitCodexBuiltin(id string, item map[string]any) bool {
	if !registry.IsCodexBuiltinModelID(id) || item["thinking"] != nil {
		return false
	}
	if name, _ := item["name"].(string); strings.TrimSpace(name) != "" {
		return false
	}
	userDefined, err := strconv.ParseBool(strings.TrimSpace(fmt.Sprint(item["user_defined"])))
	return err == nil && !userDefined
}
