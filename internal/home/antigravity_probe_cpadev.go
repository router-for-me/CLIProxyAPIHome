//go:build cpadev

package home

import (
	cpasdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	agauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
)

const (
	antigravityModelBaseURLDaily     = cpasdkauth.AntigravityModelBaseURLDaily
	antigravityModelsPath            = cpasdkauth.AntigravityModelsPath
	antigravityPersistedHintsMetaKey = cpasdkauth.AntigravityPersistedHintsMetaKey
	antigravityProbeHTTP11           = true
)

type antigravityProbeStatus = cpasdkauth.AntigravityProbeStatus

const (
	antigravityProbeStatusSuccess        = cpasdkauth.AntigravityProbeStatusSuccess
	antigravityProbeStatusAuthError      = cpasdkauth.AntigravityProbeStatusAuthError
	antigravityProbeStatusTransientError = cpasdkauth.AntigravityProbeStatusTransientError
)

func buildPersistedAntigravityCapabilityHintsValue(project, endpoint string, hints antigravityModelCapabilityHints) map[string]any {
	value := cpasdkauth.BuildPersistedAntigravityCapabilityHints(project, endpoint, cpasdkauth.AntigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
	})
	appendPersistedAntigravityDeprecatedHints(value, hints)
	return value
}

func parsePersistedAntigravityCapabilityHints(metadata map[string]any, expectedProject, expectedEndpoint string) (antigravityModelCapabilityHints, bool) {
	hints, ok := cpasdkauth.ParsePersistedAntigravityCapabilityHints(metadata, expectedProject, expectedEndpoint)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	out := antigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
	}
	if metadata != nil {
		if rawMap, okMap := metadata[antigravityPersistedHintsMetaKey].(map[string]any); okMap {
			populatePersistedAntigravityExtendedHints(rawMap, &out)
		}
	}
	return out, true
}

func normalizeAntigravityFetchedModelID(modelID string) string {
	return cpasdkauth.NormalizeAntigravityModelID(modelID)
}

func defaultAntigravityModelUserAgent(configured string) string {
	return agauth.RequestUserAgent(configured)
}
