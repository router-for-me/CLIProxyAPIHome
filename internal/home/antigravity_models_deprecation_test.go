package home

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestSynthesizeAntigravityOrchestratorModelsAndDeprecatedAliases(t *testing.T) {
	t.Run("synthesizes orchestrator models and publishes deprecated aliases when targets exist", func(t *testing.T) {
		body := []byte(`{
			"models": {
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M400"},
				"gemini-4-hydrogen-high": {"model": "MODEL_PLACEHOLDER_M401"}
			},
			"webSearchModelIds": ["gemini-4-carbon-high"],
			"deprecatedModelIds": {
				"gemini-3.8-flash": {"newModelId": "gemini-4-hydrogen-high", "newModelEnum": "MODEL_PLACEHOLDER_M401"},
				"gemini-missing-target": {"newModelId": "nonexistent-model"}
			}
		}`)
		hints, ok := parseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("parseAntigravityModelCapabilityHints() ok = false")
		}
		for _, wantModel := range []struct {
			id   string
			enum string
		}{
			{id: antigravityOrchestratorProModelID, enum: antigravityOrchestratorProModelEnum},
			{id: antigravityOrchestratorProG1ModelID, enum: antigravityOrchestratorProModelEnum},
			{id: antigravityOrchestratorWorkerModelID, enum: antigravityOrchestratorWorkerModelEnum},
		} {
			if _, exists := hints.ModelIDs[wantModel.id]; !exists {
				t.Fatalf("hints.ModelIDs missing synthesized orchestrator model %q: %v", wantModel.id, hints.ModelIDs)
			}
			if gotEnum := hints.modelEnums[wantModel.id]; gotEnum != wantModel.enum {
				t.Fatalf("hints.modelEnums[%q] = %q, want %q", wantModel.id, gotEnum, wantModel.enum)
			}
		}
		if _, hasWS := hints.WebSearchModelIDs[antigravityOrchestratorProModelID]; !hasWS {
			t.Fatalf("orchestrator pro did not inherit web search capability from base model: %v", hints.WebSearchModelIDs)
		}

		rt := &Runtime{cfg: &config.Config{}}
		auth := &coreauth.Auth{ID: "ag-synth", Provider: "antigravity", Status: coreauth.StatusActive}
		models, _ := rt.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, &config.Config{})
		byID := make(map[string]*ModelInfo, len(models))
		for _, m := range models {
			byID[m.ID] = m
		}
		for _, id := range []string{
			antigravityOrchestratorProModelID,
			antigravityOrchestratorProG1ModelID,
			antigravityOrchestratorWorkerModelID,
			"gemini-3.8-flash",
		} {
			if byID[id] == nil {
				t.Fatalf("published models missing %q", id)
			}
		}
		if byID["gemini-missing-target"] != nil {
			t.Fatal("deprecated alias whose target is absent should not be published")
		}
		if byID["gemini-3.8-flash"].SourceModelID != "gemini-4-hydrogen-high" {
			t.Fatalf("deprecated alias SourceModelID = %q, want gemini-4-hydrogen-high", byID["gemini-3.8-flash"].SourceModelID)
		}
		proCaps := byID[antigravityOrchestratorProModelID].NativeCapabilities
		if proCaps == nil || proCaps.WebSearch == nil || !*proCaps.WebSearch {
			t.Fatalf("orchestrator pro NativeCapabilities.WebSearch = %+v, want true", proCaps)
		}
	})

	t.Run("does not synthesize orchestrator models when base models are absent", func(t *testing.T) {
		body := []byte(`{"models":{"claude-sonnet-4-5":{"model":"MODEL_CLAUDE"}}}`)
		hints, ok := parseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("parseAntigravityModelCapabilityHints() ok = false")
		}
		for _, synthID := range []string{
			antigravityOrchestratorProModelID,
			antigravityOrchestratorProG1ModelID,
			antigravityOrchestratorWorkerModelID,
		} {
			if _, exists := hints.ModelIDs[synthID]; exists {
				t.Fatalf("synthesized %q without base model", synthID)
			}
		}
	})
}

func TestAntigravityModelEnumPublicationIncludesDeprecatedAndOrchestrator(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{
			"models": {
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M400"},
				"gemini-4-hydrogen-high": {"model": "MODEL_PLACEHOLDER_M401"}
			},
			"deprecatedModelIds": {
				"gemini-3.8-flash": {"newModelId": "gemini-4-hydrogen-high", "newModelEnum": "MODEL_PLACEHOLDER_M401"}
			}
		}`)
	}))
	t.Cleanup(srv.Close)

	const id = "enum-deprecation-pub"
	full := &coreauth.Auth{
		ID:        id,
		Provider:  "antigravity",
		Status:    coreauth.StatusActive,
		CreatedAt: time.Unix(200, 0),
		Metadata:  map[string]any{"access_token": "tok", "refresh_token": "ref", "base_url": srv.URL},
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
	if got := ojson.GetBytes(adapter.raw, "models.gemini-pro-orchestrator").String(); got != antigravityOrchestratorProModelEnum {
		t.Fatalf("KV models.gemini-pro-orchestrator = %q, want %q (raw=%s)", got, antigravityOrchestratorProModelEnum, adapter.raw)
	}
	if got := ojson.GetBytes(adapter.raw, "models.gemini-flash-worker-agy").String(); got != antigravityOrchestratorWorkerModelEnum {
		t.Fatalf("KV models.gemini-flash-worker-agy = %q, want %q", got, antigravityOrchestratorWorkerModelEnum)
	}
	if got := ojson.GetBytes(adapter.raw, `deprecatedReroutes.gemini-3\.8-flash`).String(); got != "gemini-4-hydrogen-high" {
		t.Fatalf("KV deprecatedReroutes = %q, want gemini-4-hydrogen-high (raw=%s)", got, adapter.raw)
	}
	if got := ojson.GetBytes(adapter.raw, `deprecatedEnums.gemini-3\.8-flash`).String(); got != "MODEL_PLACEHOLDER_M401" {
		t.Fatalf("KV deprecatedEnums = %q, want MODEL_PLACEHOLDER_M401 (raw=%s)", got, adapter.raw)
	}
}
