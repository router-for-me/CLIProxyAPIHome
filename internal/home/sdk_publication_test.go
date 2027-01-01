package home

import (
	"slices"
	"testing"

	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

func TestSDKVertexConfigCapabilities(t *testing.T) {
	models := buildVertexCompatConfigModels(&config.VertexCompatKey{OpenAPI: new(true), Models: []config.VertexCompatModel{
		{Name: "vendor/example", Alias: "alias", DisplayName: "custom", ForceMapping: true},
		{Name: "vendor/disabled", OpenAPI: new(false)},
	}})
	if len(models) != 2 || models[0].OwnedBy != "vendor" || models[0].DisplayName != "custom" || !models[0].ForceMapping ||
		models[0].Thinking == nil || !slices.Equal(models[0].Thinking.Levels, []string{"low", "medium", "high"}) || models[1].Thinking != nil {
		t.Fatalf("incorrect Vertex defaults or model overrides: %+v", models)
	}
}

func TestSDKAntigravityCatalogHonorsAliasAndCandidateScope(t *testing.T) {
	const family = "gemini-4-neon"
	cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"antigravity": {{Name: "fixture", Alias: family}}}}
	r := &Runtime{cfg: cfg}
	auth := &coreauth.Auth{ID: "ag-publication", Provider: "antigravity", Status: coreauth.StatusActive}
	hints := antigravityModelCapabilityHints{AntigravityModelCapabilityHints: sdkgrant.AntigravityModelCapabilityHints{
		ModelIDs:            map[string]struct{}{"fixture": {}, family + "-high": {}, family + "-low": {}},
		CatalogModels:       map[string]sdkgrant.AntigravityCatalogModel{"fixture": {DisplayName: "test"}, family + "-high": {DisplayName: "test high"}, family + "-low": {DisplayName: "test low"}},
		ModelThinkingLevels: map[string]string{family + "-high": "high", family + "-low": "low"},
	}}
	models, candidates := r.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, cfg)
	count := 0
	for _, m := range models {
		if m.ID == family {
			count++
			if m.OAuthAliasSource != "fixture" {
				t.Fatal("synthetic family shadowed explicit alias")
			}
		}
	}
	if count != 1 || !slices.ContainsFunc(candidates, func(m *ModelInfo) bool { return m.ID == family && m.OAuthAliasSource == "" }) {
		t.Fatal("expected one aliased public route and a separate native family candidate")
	}
}
