package home

import sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"

const (
	antigravityModelBaseURLDaily     = sdkgrant.AntigravityModelBaseURLDaily
	antigravityModelsPath            = sdkgrant.AntigravityModelsPath
	antigravityPersistedHintsMetaKey = sdkgrant.AntigravityPersistedHintsMetaKey
	antigravityProbeHTTP11           = true
)

type antigravityProbeStatus = sdkgrant.AntigravityProbeStatus

const (
	antigravityProbeStatusSuccess        = sdkgrant.AntigravityProbeStatusSuccess
	antigravityProbeStatusAuthError      = sdkgrant.AntigravityProbeStatusAuthError
	antigravityProbeStatusTransientError = sdkgrant.AntigravityProbeStatusTransientError
)

func buildPersistedAntigravityCapabilityHintsValue(project, endpoint string, hints antigravityModelCapabilityHints) map[string]any {
	value := sdkgrant.BuildPersistedAntigravityCapabilityHints(project, endpoint, hints.AntigravityModelCapabilityHints)
	if value != nil && hints.aicodeKVVersion > 0 && hints.hasAICodeMetadata() {
		value["aicode_kv_version"] = hints.aicodeKVVersion
	}
	return value
}

func parsePersistedAntigravityCapabilityHints(metadata map[string]any, expectedProject, expectedEndpoint string) (antigravityModelCapabilityHints, bool) {
	hints, ok := sdkgrant.ParsePersistedAntigravityCapabilityHints(metadata, expectedProject, expectedEndpoint)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	// A tier endpoint alone cannot restore a previously revoked license.
	if hints.AICodeUserTier == "" {
		hints.AICodeUserTierEndpoint = ""
	}
	out := antigravityModelCapabilityHints{AntigravityModelCapabilityHints: hints}
	if out.hasAICodeMetadata() {
		raw, _ := metadata[antigravityPersistedHintsMetaKey].(map[string]any)
		out.aicodeKVVersion = parsePersistedAntigravityInt64(raw["aicode_kv_version"])
	}
	return out, true
}
