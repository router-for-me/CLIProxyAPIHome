package home

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func TestParseAntigravityDeprecatedModelReroutesAndPersistenceRoundTrip(t *testing.T) {
	body := []byte(`{
		"models": {
			"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M400"},
			"gemini-4-hydrogen-high": {"model": "MODEL_PLACEHOLDER_M401"}
		},
		"webSearchModelIds": ["gemini-4-carbon-high"],
		"deprecatedModelIds": {
			"gemini-3.8-flash": {"newModelId": "gemini-4-hydrogen-high", "newModelEnum": "MODEL_PLACEHOLDER_M401"},
			"gemini-3.5-flash": {"newModelId": "gemini-3.8-flash"},
			"self-loop": {"newModelId": "self-loop"},
			"cycle-a": {"newModelId": "cycle-b"},
			"cycle-b": {"newModelId": "cycle-a"}
		}
	}`)

	hints, ok := parseAntigravityModelCapabilityHints(body)
	if !ok {
		t.Fatal("parseAntigravityModelCapabilityHints() ok = false, want true")
	}

	// Verify deprecated reroute resolution (direct, transitive, self-loop, cycle).
	newID, newEnum, resolved := hints.resolveDeprecatedModel("GEMINI-3.8-FLASH")
	if !resolved || newID != "gemini-4-hydrogen-high" || newEnum != "MODEL_PLACEHOLDER_M401" {
		t.Fatalf("resolveDeprecatedModel(gemini-3.8-flash) = (%q, %q, %v), want (gemini-4-hydrogen-high, MODEL_PLACEHOLDER_M401, true)", newID, newEnum, resolved)
	}
	chainID, chainEnum, chainOK := hints.resolveDeprecatedModel("gemini-3.5-flash")
	if !chainOK || chainID != "gemini-4-hydrogen-high" || chainEnum != "MODEL_PLACEHOLDER_M401" {
		t.Fatalf("resolveDeprecatedModel(gemini-3.5-flash) = (%q, %q, %v), want (gemini-4-hydrogen-high, MODEL_PLACEHOLDER_M401, true)", chainID, chainEnum, chainOK)
	}
	if _, _, okSelf := hints.resolveDeprecatedModel("self-loop"); okSelf {
		t.Fatal("self-loop resolved, want false")
	}
	if _, _, okCycle := hints.resolveDeprecatedModel("cycle-a"); okCycle {
		t.Fatal("cycle-a resolved, want false")
	}

	// Verify clone preserves deprecated reroutes and enums independently.
	cloned := hints.clone()
	cloned.DeprecatedModelReroutes["gemini-3.8-flash"] = "mutated"
	if hints.DeprecatedModelReroutes["gemini-3.8-flash"] != "gemini-4-hydrogen-high" {
		t.Fatal("clone() aliased DeprecatedModelReroutes map")
	}

	// Verify persistence round-trip preserves deprecated reroutes and enums.
	persisted := buildPersistedAntigravityCapabilityHintsValue("proj-1", "https://daily-cloudcode-pa.googleapis.com", hints)
	restored, okRestore := parsePersistedAntigravityCapabilityHints(map[string]any{
		antigravityPersistedHintsMetaKey: persisted,
	}, "proj-1", "https://daily-cloudcode-pa.googleapis.com")
	if !okRestore {
		t.Fatal("parsePersistedAntigravityCapabilityHints() ok = false")
	}
	rID, rEnum, rOK := restored.resolveDeprecatedModel("gemini-3.8-flash")
	if !rOK || rID != "gemini-4-hydrogen-high" || rEnum != "MODEL_PLACEHOLDER_M401" {
		t.Fatalf("restored resolveDeprecatedModel = (%q, %q, %v), want (gemini-4-hydrogen-high, MODEL_PLACEHOLDER_M401, true)", rID, rEnum, rOK)
	}
}

func TestAntigravityOrchestratorRequiresBusinessAndExactCatalogID(t *testing.T) {
	hints, ok := parseAntigravityModelCapabilityHints([]byte(`{
		"models": {
			"gemini-4-carbon-high": {"model":"MODEL_PLACEHOLDER_M400"},
			"gemini-4-hydrogen-high": {"model":"MODEL_PLACEHOLDER_M401","description":"Catalog target"},
			"gemini-pro-orchestrator": {"model":"MODEL_PLACEHOLDER_M667", "description":"Authorized business model"}
		},
		"deprecatedModelIds": {
			"gemini-3.8-flash": {"newModelId":"gemini-4-hydrogen-high"},
			"gemini-missing-target": {"newModelId":"nonexistent-model"}
		}
	}`))
	if !ok {
		t.Fatal("invalid fixture catalog")
	}
	rt := &Runtime{cfg: &config.Config{}}
	auth := &coreauth.Auth{ID: "ag-catalog", Provider: "antigravity", Status: coreauth.StatusActive}
	for _, mode := range []string{"", "business_agent_platform_paygo", "business_licensed_enterprise"} {
		auth.Metadata = map[string]any{"auth_mode": mode}
		byID := make(map[string]*ModelInfo)
		for _, model := range rt.antigravityModelsForHints(auth, hints) {
			byID[model.ID] = model
		}
		orchestrator := byID[antigravityOrchestratorProModelID]
		if (orchestrator != nil) != (mode != "") || (orchestrator != nil && orchestrator.Description != "Authorized business model") {
			t.Errorf("mode %q: unexpected orchestrator descriptor: %+v", mode, orchestrator)
		}
		if byID[antigravityOrchestratorProG1ModelID] != nil || byID[antigravityOrchestratorWorkerModelID] != nil || byID["gemini-missing-target"] != nil {
			t.Errorf("mode %q: model absent from the catalog was synthesized", mode)
		}
		if alias := byID["gemini-3.8-flash"]; alias == nil || alias.SourceModelID != "gemini-4-hydrogen-high" {
			t.Errorf("mode %q: authorized deprecated alias = %+v", mode, alias)
		}
	}
}

func TestAntigravityDeprecatedCandidatesSurviveExclusion(t *testing.T) {
	hints, ok := parseAntigravityModelCapabilityHints([]byte(`{
		"models": {
			"gemini-4-hydrogen-high": {"model":"MODEL_PLACEHOLDER_M401","description":"Catalog target"}
		},
		"deprecatedModelIds": {
			"gemini-3.8-flash": {"newModelId":"gemini-4-hydrogen-high"}
		}
	}`))
	if !ok {
		t.Fatal("invalid fixture catalog")
	}
	for _, excludedPattern := range []string{"gemini-3.8-flash", "gemini-4-hydrogen-high"} {
		t.Run("exclude_"+excludedPattern, func(t *testing.T) {
			cfg := &config.Config{
				OAuthExcludedModels: map[string][]string{
					"antigravity": {excludedPattern},
				},
			}
			rt := &Runtime{cfg: cfg}
			auth := &coreauth.Auth{ID: "ag-dep-excl", Provider: "antigravity", Status: coreauth.StatusActive}
			models, candidates := rt.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, cfg)
			for _, m := range models {
				if m.ID == "gemini-3.8-flash" {
					t.Fatalf("excluded deprecated alias unexpectedly present in routable models: %+v", models)
				}
			}
			foundCandidate := false
			for _, c := range candidates {
				if c.ID == "gemini-3.8-flash" {
					foundCandidate = true
					break
				}
			}
			if !foundCandidate {
				t.Fatalf("deprecated alias gemini-3.8-flash missing from pre-exclusion candidates: %+v", candidates)
			}
		})
	}
}

func TestAntigravityModelEnumPublicationIncludesAuthorizedCatalogCapabilities(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{
			"models": {
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M400"},
				"gemini-4-hydrogen-high": {"model":"MODEL_PLACEHOLDER_M401", "supportsAdaptiveThinking":true, "supportsThoughtCirculation":true, "supportsDeferredToolLoading":true},
				"gemini-pro-orchestrator": {"model":"MODEL_PLACEHOLDER_M667"},
				"gemini-flash-worker-agy": {"model":"MODEL_PLACEHOLDER_M669", "disabled":true, "supportsAdaptiveThinking":true}
			},
			"tiered_model_ids": {"flash_lite":["gemini-4-hydrogen-high"], "flash":["gemini-4-carbon-high","gemini-flash-worker-agy"], "pro":["gemini-pro-orchestrator"]},
			"deprecatedModelIds": {
				"gemini-3.8-flash": {"newModelId": "gemini-4-hydrogen-high", "newModelEnum": "MODEL_PLACEHOLDER_M401"}
			}
		}`)
	}))
	t.Cleanup(srv.Close)

	const id = "enum-deprecation-pub"
	full := &coreauth.Auth{
		ID:         id,
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		CreatedAt:  time.Unix(200, 0),
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata:   map[string]any{"access_token": "tok", "refresh_token": "ref", "auth_mode": "business_licensed_enterprise"},
	}
	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: full.Clone()},
			full:    map[string]*coreauth.Auth{id: full},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRuntime := NewRuntime(&config.Config{})
	if errRuntime != nil {
		t.Fatal(errRuntime)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
	rt.WaitAntigravityProbes()
	if len(adapter.raw) == 0 {
		t.Fatal("expected KV enum snapshot to be published")
	}
	if got := ojson.GetBytes(adapter.raw, "models.gemini-pro-orchestrator").String(); got != "MODEL_PLACEHOLDER_M667" {
		t.Fatalf("KV models.gemini-pro-orchestrator = %q, want %q (raw=%s)", got, "MODEL_PLACEHOLDER_M667", adapter.raw)
	}
	root := ojson.ParseBytes(adapter.raw)
	if root.Get("models.gemini-flash-worker-agy").Exists() {
		t.Fatal("disabled model was published")
	}
	for _, field := range []string{"adaptiveThinkingModelIds", "thoughtCirculationModelIds", "deferredToolLoadingModelIds", "tieredModelIds.flashLite"} {
		items := root.Get(field).Array()
		if len(items) != 1 || items[0].Str != "gemini-4-hydrogen-high" {
			t.Errorf("%s = %s, want only the enabled model", field, root.Get(field).Raw)
		}
	}
	if items := root.Get("tieredModelIds.flash").Array(); len(items) != 1 || items[0].Str != "gemini-4-carbon-high" {
		t.Errorf("disabled model was not removed from tier: %s", root.Get("tieredModelIds.flash").Raw)
	}
	if root.Get("tieredModelIds.pro.0").Str != antigravityOrchestratorProModelID || root.Get("scope").Str != antigravityModelEnumScope(full) {
		t.Errorf("incorrect scoped catalog: %s", root.Raw)
	}
	consumer := full.Clone()
	delete(consumer.Metadata, "auth_mode")
	if antigravityModelEnumScope(consumer) == root.Get("scope").Str {
		t.Fatal("consumer can address business snapshot")
	}
	if got := ojson.GetBytes(adapter.raw, `deprecatedReroutes.gemini-3\.8-flash`).String(); got != "gemini-4-hydrogen-high" {
		t.Fatalf("KV deprecatedReroutes = %q, want gemini-4-hydrogen-high (raw=%s)", got, adapter.raw)
	}
	if got := ojson.GetBytes(adapter.raw, `deprecatedEnums.gemini-3\.8-flash`).String(); got != "MODEL_PLACEHOLDER_M401" {
		t.Fatalf("KV deprecatedEnums = %q, want MODEL_PLACEHOLDER_M401 (raw=%s)", got, adapter.raw)
	}
}

func TestAntigravityHub2390VersionAndChangelist(t *testing.T) {
	if antigravityHubFallbackVersion != "2.39.0" {
		t.Fatalf("antigravityHubFallbackVersion = %q, want 2.39.0", antigravityHubFallbackVersion)
	}
	if got := antigravityHubChangelists["2.39.0"]; got != "1038497264" {
		t.Fatalf("antigravityHubChangelists[2.39.0] = %q, want 1038497264", got)
	}
	if got := antigravityHubChangelists["2.38.0"]; got != "1035709027" {
		t.Fatalf("antigravityHubChangelists[2.38.0] = %q, want historical 1035709027 preserved", got)
	}
	if got := antigravityHubChangelists["2.37.0"]; got != "1033035865" {
		t.Fatalf("antigravityHubChangelists[2.37.0] = %q, want historical 1033035865 preserved", got)
	}
	if got := antigravityHubChangelists["2.36.0"]; got != "1031268331" {
		t.Fatalf("antigravityHubChangelists[2.36.0] = %q, want historical 1031268331 preserved", got)
	}
	if got := antigravityHubChangelists["2.35.2"]; got != "1029311855" {
		t.Fatalf("antigravityHubChangelists[2.35.2] = %q, want historical 1029311855 preserved", got)
	}
	ua := AntigravityRequestUserAgent("")
	if !strings.Contains(ua, "antigravity/hub/2.39.0") || !strings.Contains(ua, "cl=1038497264") {
		t.Fatalf("AntigravityRequestUserAgent(empty) = %q, want Hub 2.39.0 with cl=1038497264", ua)
	}
}

func TestAntigravityModelDetailsField48AndThinkingLevelMax(t *testing.T) {
	body := []byte(`{
		"models": {
			"claude-opus-5-5-max": {
				"model": "MODEL_CLAUDE_OPUS_5_5_MAX",
				"supportsMidConversationDeveloperInstructions": true,
				"thinkingLevel": 6
			},
			"gemini-4-neon-max": {
				"model": "MODEL_GEMINI_4_NEON_HIGH",
				"supports_mid_conversation_developer_instructions": true,
				"thinking_level": "THINKING_LEVEL_MAX"
			},
			"gemini-4-neon-xhigh": {
				"model": "MODEL_GEMINI_4_NEON_XHIGH",
				"thinkingLevel": 7
			},
			"gemini-3-flash": {
				"model": "MODEL_GEMINI_3_FLASH",
				"supportsMidConversationDeveloperInstructions": false,
				"thinkingLevel": "HIGH"
			}
		}
	}`)

	hints, ok := parseAntigravityModelCapabilityHints(body)
	if !ok {
		t.Fatal("parseAntigravityModelCapabilityHints() ok = false, want true")
	}
	if _, exists := hints.MidConversationDeveloperInstructionsModelIDs["claude-opus-5-5-max"]; !exists {
		t.Fatalf("MidConversationDeveloperInstructionsModelIDs missing camelCase model: %+v", hints.MidConversationDeveloperInstructionsModelIDs)
	}
	if _, exists := hints.MidConversationDeveloperInstructionsModelIDs["gemini-4-neon-max"]; !exists {
		t.Fatalf("MidConversationDeveloperInstructionsModelIDs missing snake_case model: %+v", hints.MidConversationDeveloperInstructionsModelIDs)
	}
	if _, exists := hints.MidConversationDeveloperInstructionsModelIDs["gemini-3-flash"]; exists {
		t.Fatalf("MidConversationDeveloperInstructionsModelIDs should not include false model: %+v", hints.MidConversationDeveloperInstructionsModelIDs)
	}
	if got := hints.ModelThinkingLevels["claude-opus-5-5-max"]; got != "max" {
		t.Fatalf("ModelThinkingLevels[claude-opus-5-5-max] = %q, want max (THINKING_LEVEL_MAX=6)", got)
	}
	if got := hints.ModelThinkingLevels["gemini-4-neon-max"]; got != "max" {
		t.Fatalf("ModelThinkingLevels[gemini-4-neon-max] = %q, want max (THINKING_LEVEL_MAX)", got)
	}
	if got := hints.ModelThinkingLevels["gemini-4-neon-xhigh"]; got != "xhigh" {
		t.Fatalf("ModelThinkingLevels[gemini-4-neon-xhigh] = %q, want xhigh (enum 7)", got)
	}
	if got := hints.ModelThinkingLevels["gemini-3-flash"]; got != "high" {
		t.Fatalf("ModelThinkingLevels[gemini-3-flash] = %q, want high", got)
	}

	// Verify clone independence.
	cloned := hints.clone()
	cloned.MidConversationDeveloperInstructionsModelIDs["mutated"] = struct{}{}
	cloned.ModelThinkingLevels["claude-opus-5-5-max"] = "low"
	if _, leaked := hints.MidConversationDeveloperInstructionsModelIDs["mutated"]; leaked {
		t.Fatal("clone() aliased MidConversationDeveloperInstructionsModelIDs")
	}
	if hints.ModelThinkingLevels["claude-opus-5-5-max"] != "max" {
		t.Fatal("clone() aliased ModelThinkingLevels")
	}

	// Verify persistence round-trip preserves field 48 and thinking levels.
	persisted := buildPersistedAntigravityCapabilityHintsValue("proj-1", "https://daily-cloudcode-pa.googleapis.com", hints)
	restored, okRestore := parsePersistedAntigravityCapabilityHints(map[string]any{
		antigravityPersistedHintsMetaKey: persisted,
	}, "proj-1", "https://daily-cloudcode-pa.googleapis.com")
	if !okRestore {
		t.Fatal("parsePersistedAntigravityCapabilityHints() ok = false")
	}
	if _, exists := restored.MidConversationDeveloperInstructionsModelIDs["claude-opus-5-5-max"]; !exists {
		t.Fatalf("restored MidConversationDeveloperInstructionsModelIDs missing claude-opus-5-5-max: %+v", restored.MidConversationDeveloperInstructionsModelIDs)
	}
	if got := restored.ModelThinkingLevels["claude-opus-5-5-max"]; got != "max" {
		t.Fatalf("restored ModelThinkingLevels[claude-opus-5-5-max] = %q, want max", got)
	}

	// Verify v1alpha fetchConfig also parses field 48 (camelCase and snake_case) and merges it into hints.
	cfg, okCfg := parseAntigravityAICodeConfig([]byte(`{
		"availableModels": [
			{"modelId": "claude-opus-5-5-max", "supportsMidConversationDeveloperInstructions": true},
			{"model_id": "gemini-4-neon-max", "supports_mid_conversation_developer_instructions": true}
		]
	}`))
	if !okCfg || cfg == nil || len(cfg.AvailableModels) != 2 {
		t.Fatalf("parseAntigravityAICodeConfig(field 48) = (%+v, %v), want 2 models", cfg, okCfg)
	}
	if !cfg.AvailableModels[0].SupportsMidConversationDeveloperInstructions || !cfg.AvailableModels[1].SupportsMidConversationDeveloperInstructions {
		t.Fatalf("AvailableModels field 48 not parsed: %+v", cfg.AvailableModels)
	}
	merged := mergeAntigravityAICodeConfigIntoHints(antigravityModelCapabilityHints{}, cfg, nil, true)
	if _, okM1 := merged.MidConversationDeveloperInstructionsModelIDs["claude-opus-5-5-max"]; !okM1 {
		t.Fatalf("merged MidConversationDeveloperInstructionsModelIDs missing claude-opus-5-5-max: %+v", merged.MidConversationDeveloperInstructionsModelIDs)
	}
	if _, okM2 := merged.MidConversationDeveloperInstructionsModelIDs["gemini-4-neon-max"]; !okM2 {
		t.Fatalf("merged MidConversationDeveloperInstructionsModelIDs missing gemini-4-neon-max: %+v", merged.MidConversationDeveloperInstructionsModelIDs)
	}

	// Finding 8: Verify ModelDetails field 48 & modelThinkingLevels persist into the actual published KV snapshot
	// and round-trip cleanly, while keeping independent AICode thinking enum 6 -> XHIGH unchanged.
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "0")

	kvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(kvSrv.Close)

	id := "ag-kv-field48-max"
	full := &coreauth.Auth{
		ID:         id,
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": kvSrv.URL},
		Metadata: map[string]any{
			"access_token": "tok-kv-f48",
			"project_id":   "proj-kv-f48",
		},
	}
	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: full.Clone()},
			full:    map[string]*coreauth.Auth{id: full.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
	rt.WaitAntigravityProbes()

	if len(adapter.raw) == 0 {
		t.Fatal("expected published KV snapshot")
	}
	kvMidConv, kvLevels := parseAntigravityKVModelCapabilityExtensions(ojson.ParseBytes(adapter.raw))
	if _, ok := kvMidConv["claude-opus-5-5-max"]; !ok {
		t.Fatalf("KV snapshot missing field 48 claude-opus-5-5-max: raw=%s parsed=%+v", adapter.raw, kvMidConv)
	}
	if _, ok := kvMidConv["gemini-4-neon-max"]; !ok {
		t.Fatalf("KV snapshot missing field 48 gemini-4-neon-max: raw=%s parsed=%+v", adapter.raw, kvMidConv)
	}
	if got := kvLevels["claude-opus-5-5-max"]; got != "max" {
		t.Fatalf("KV snapshot modelThinkingLevels[claude-opus-5-5-max] = %q, want max (raw=%s)", got, adapter.raw)
	}
	if got := kvLevels["gemini-4-neon-xhigh"]; got != "xhigh" {
		t.Fatalf("KV snapshot modelThinkingLevels[gemini-4-neon-xhigh] = %q, want xhigh (raw=%s)", got, adapter.raw)
	}
	if got := canonicalizeAntigravityAICodeThinkingLevelEnum(6); got != "XHIGH" {
		t.Fatalf("canonicalizeAntigravityAICodeThinkingLevelEnum(6) = %q, want XHIGH", got)
	}
}
