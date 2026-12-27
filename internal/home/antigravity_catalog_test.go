package home

import (
	"slices"
	"testing"

	"github.com/MoeForge/moego/ojson"
	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
)

func TestAntigravityCatalogMergeKeepsAuthorizedDescriptors(t *testing.T) {
	base, ok := parseAntigravityModelCapabilityHints([]byte(`{
		"models": {
			"gemini-3-flash": {"model":"MODEL_GEMINI_3_FLASH","description":"Published description","maxTokens":32768,"supportedMimeTypes":{"application/pdf":true,"image/png":true}},
			"gemini-disabled": {"model":"MODEL_DISABLED"},
			"gemini-internal": {"visibility":"INTERNAL"},
			"gemini-no-description": {}
		},
		"deprecatedModelIds": {"gemini-legacy":{"newModelId":"gemini-disabled"},"gemini-older":{"newModelId":"gemini-legacy"}},
		"tieredModelIds": {"flash":["gemini-3-flash","gemini-disabled","gemini-internal"]}
	}`))
	if !ok {
		t.Fatal("invalid v1internal fixture")
	}
	cfg, ok := parseAntigravityAICodeConfig([]byte(`{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"]}},"availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash","description":"Other description"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}},{"name":"exp-disabled","model":{"modelId":"gemini-disabled","description":"Do not publish"}}],"availableModels":[{"modelId":"gemini-disabled","disabled":true},{"modelId":"gemini-fixture","description":"Fresh v1alpha description","outputTokenLimit":8192}]}`))
	if !ok || sdkgrant.ValidateAICodeConfigCatalog(cfg) != nil {
		t.Fatal("invalid v1alpha fixture")
	}
	hints := mergeAntigravityAICodeConfigIntoHints(base, cfg, nil, false)
	for _, id := range []string{"gemini-disabled", "gemini-internal", "gemini-unlisted"} {
		_, listed := hints.CatalogModels[id]
		if _, exists := hints.ModelIDs[id]; exists || listed || hints.ModelEnums[id] != "" {
			t.Errorf("unavailable model %q was retained", id)
		}
	}
	if got := hints.TieredModelIDs.Flash; !slices.Equal(got, []string{"gemini-3-flash"}) {
		t.Errorf("flash tier = %v", got)
	}
	if hints.AICodeExperiences["gemini-disabled"] != "" || hints.DeprecatedModelReroutes["gemini-legacy"] != "" || hints.DeprecatedModelReroutes["gemini-older"] != "" {
		t.Error("a denied model was retained by an indirect mapping")
	}
	models, _ := hints.buildCatalog(nil, publication.AntigravityOptions{})
	if len(models) != 2 || models[0].ID != "gemini-3-flash" || models[1].ID != "gemini-fixture" {
		t.Fatalf("unexpected public catalog: %+v", models)
	}
	if models[0].Description != "Published description" || models[0].ContextLength != 32768 || !slices.Equal(models[0].SupportedInputModalities, []string{"document", "image"}) {
		t.Errorf("v1internal descriptor = %+v", models[0])
	}
	if models[1].Description != "Fresh v1alpha description" || models[1].MaxCompletionTokens != 8192 {
		t.Errorf("v1alpha descriptor = %+v", models[1])
	}
	if _, exists := base.ModelIDs["gemini-disabled"]; !exists {
		t.Fatal("merge mutated the v1internal baseline")
	}
}

func TestAntigravityEmptyAICodeCatalogDoesNotReplaceExistingModels(t *testing.T) {
	base := antigravityModelCapabilityHints{AntigravityModelCapabilityHints: sdkgrant.AntigravityModelCapabilityHints{ModelIDs: map[string]struct{}{"gemini-3-flash": {}}}}
	cfg, ok := parseAntigravityAICodeConfig([]byte(`{"availableModels":[],"availableExperiences":[]}`))
	if !ok || sdkgrant.ValidateAICodeConfigCatalog(cfg) == nil {
		t.Fatal("empty config passed catalog authorization gates")
	}
	merged := mergeAntigravityAICodeConfigIntoHints(base, cfg, nil, true)
	if _, exists := merged.ModelIDs["gemini-3-flash"]; !exists {
		t.Fatal("empty lists cleared a verified catalog")
	}
	legacy, ok := buildAntigravityModelEnumSnapshotPayload("scope", &antigravityModelEnumPublication{version: 1, models: map[string]string{"gemini-3-flash": "MODEL_GEMINI_3_FLASH"}})
	root := ojson.ParseBytes(legacy)
	if !ok || !root.Get("models").IsObject() || root.Get("tieredModelIds").Exists() || root.Get("adaptiveThinkingModelIds").Exists() {
		t.Fatalf("legacy payload is not backward compatible: %s", legacy)
	}
}
