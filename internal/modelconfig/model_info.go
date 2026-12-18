package modelconfig

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

// NormalizeThinkingSupport clones and normalizes configured reasoning levels and modes.
func NormalizeThinkingSupport(raw *registry.ThinkingSupport) *registry.ThinkingSupport {
	if raw == nil {
		return nil
	}
	normalized := *raw
	normalized.Levels = nil
	seen := make(map[string]struct{}, len(raw.Levels))
	for _, value := range raw.Levels {
		level := strings.ToLower(strings.TrimSpace(value))
		if level == "" {
			continue
		}
		switch level {
		case "none":
			normalized.ZeroAllowed = true
		case "auto":
			normalized.DynamicAllowed = true
		}
		if _, exists := seen[level]; exists {
			continue
		}
		seen[level] = struct{}{}
		normalized.Levels = append(normalized.Levels, level)
	}
	normalized.Modes = nil
	clear(seen)
	for _, value := range raw.Modes {
		mode := strings.ToLower(strings.TrimSpace(value))
		if _, exists := seen[mode]; mode != "" && !exists {
			seen[mode] = struct{}{}
			normalized.Modes = append(normalized.Modes, mode)
		}
	}
	return &normalized
}

// ApplyConfiguredCapabilities applies explicit overrides without changing legacy defaults.
func ApplyConfiguredCapabilities(info *registry.ModelInfo, model any) {
	channel := info.Type
	if channel == "openai" {
		channel = "codex"
	}
	preset := registry.LookupStaticModelInfoByChannel(info.Name, channel)
	info.SupportsDecisions = preset != nil && preset.SupportsDecisions
	if entry, ok := model.(config.CodexModel); ok && info.Type == "openai" {
		info.SupportConfigurationUpdate = entry.SupportConfigurationUpdate
	}
	if entry, ok := model.(interface {
		GetThinking() *registry.ThinkingSupport
	}); ok && entry.GetThinking() != nil {
		info.Thinking = NormalizeThinkingSupport(entry.GetThinking())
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
