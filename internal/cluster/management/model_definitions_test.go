package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func TestCredentialModelsV8ExclusionCandidates(t *testing.T) {
	auth := &coreauth.Auth{ID: t.Name(), Index: t.Name(), FileName: "candidate.json", Provider: "claude"}
	handler, _ := newCooldownManagementHandler(t, auth)
	modelRegistry := registry.GetGlobalRegistry()
	t.Cleanup(func() { modelRegistry.UnregisterClient(auth.ID) })
	modelRegistry.RegisterClientWithCandidates(auth.ID, "claude",
		[]*registry.ModelInfo{{ID: "team/alias"}},
		[]*registry.ModelInfo{{ID: "source-model"}, {ID: "excluded-model"}},
	)
	engine := gin.New()
	engine.GET("/v8/management/credentials/models", handler.GetCredentialModelsV8)
	engine.GET("/v0/management/auth-files/models", handler.GetAuthFileModels)
	read := func(path string) map[string]json.RawMessage {
		t.Helper()
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path+"?name="+auth.ID, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status=%d, body=%s", recorder.Code, recorder.Body.String())
		}
		var body map[string]json.RawMessage
		if errDecode := json.Unmarshal(recorder.Body.Bytes(), &body); errDecode != nil {
			t.Fatal(errDecode)
		}
		return body
	}
	v8 := read("/v8/management/credentials/models")
	if string(v8["models"]) != `[{"id":"team/alias"}]` || string(v8["exclusion_models"]) != `[{"id":"source-model"},{"id":"excluded-model"}]` {
		t.Fatalf("unexpected v8 model catalog: %s", v8)
	}
	if _, exists := read("/v0/management/auth-files/models")["exclusion_models"]; exists {
		t.Fatal("v0 unexpectedly exposes exclusion candidates")
	}
	modelRegistry.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "plugin-model"}})
	if got := string(read("/v8/management/credentials/models")["exclusion_models"]); got != "null" {
		t.Fatalf("missing candidate snapshot must be null, got %s", got)
	}
	modelRegistry.RegisterClientWithCandidates(auth.ID, "claude", nil, []*registry.ModelInfo{})
	if got := string(read("/v8/management/credentials/models")["exclusion_models"]); got != "[]" {
		t.Fatalf("known empty catalog must be [], got %s", got)
	}
}

func TestGetStaticModelDefinitionsNamespacesCopilotAndDevin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := NewHandler(nil, nil, "", 0)
	engine := gin.New()
	engine.GET("/v8/management/routing/model-definitions/:channel", handler.GetStaticModelDefinitions)
	engine.GET("/v8/management/models", handler.GetModelsV8)

	fetchModels := func(path string, dest any) {
		t.Helper()
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, recorder.Code, recorder.Body.String())
		}
		body := struct {
			Models any `json:"models"`
		}{Models: dest}
		if errDecode := json.Unmarshal(recorder.Body.Bytes(), &body); errDecode != nil {
			t.Fatalf("decode %s: %v", path, errDecode)
		}
	}

	var grouped map[string][]billingModelDefinition
	fetchModels("/v8/management/models?scope=static", &grouped)
	for _, tc := range []struct {
		query, channel string
	}{
		{"Copilot", "copilot"},
		{"Devin", "devin"},
	} {
		prefix := tc.channel + "/"
		var routingDefs []registry.ModelInfo
		var staticCatalog []billingModelDefinition
		fetchModels("/v8/management/routing/model-definitions/"+tc.query, &routingDefs)
		fetchModels("/v8/management/models?scope=static&channel="+tc.query, &staticCatalog)
		if len(routingDefs) == 0 || len(routingDefs) != len(staticCatalog) || len(grouped[tc.channel]) != len(staticCatalog) {
			t.Fatalf("%s lengths: routing=%d static=%d grouped=%d", tc.channel, len(routingDefs), len(staticCatalog), len(grouped[tc.channel]))
		}
		for i := range routingDefs {
			if strings.HasPrefix(staticCatalog[i].ID, prefix) {
				t.Fatalf("%s scope=static unexpectedly prefixed: %q", tc.channel, staticCatalog[i].ID)
			}
			if want := prefix + staticCatalog[i].ID; routingDefs[i].ID != want {
				t.Fatalf("%s routing model[%d] = %q, want %q", tc.channel, i, routingDefs[i].ID, want)
			}
			want := billingModelTarget{Provider: tc.channel, Model: routingDefs[i].ID}
			for _, model := range []billingModelDefinition{staticCatalog[i], grouped[tc.channel][i]} {
				if model.ID != staticCatalog[i].ID || len(model.BillingModels) != 1 || model.BillingModels[0] != want {
					t.Fatalf("%s static model %q has billing targets %v, want %v", tc.channel, model.ID, model.BillingModels, want)
				}
			}
		}
	}

	var claudeDefs []registry.ModelInfo
	fetchModels("/v8/management/routing/model-definitions/claude", &claudeDefs)
	if len(claudeDefs) == 0 || strings.HasPrefix(claudeDefs[0].ID, "claude/") {
		t.Fatal("expected a native Claude catalog ID")
	}
}

func TestGetStaticModelDefinitionsIncludesDynamicCandidates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := NewHandler(nil, nil, "", 0)
	engine := gin.New()
	engine.GET("/v8/management/routing/model-definitions/:channel", handler.GetStaticModelDefinitions)

	modelRegistry := registry.GetGlobalRegistry()
	const (
		agAuthID      = "issue-8839-home-ag"
		claudeAuthID  = "issue-8839-home-claude-apikey"
		copilotAuthID = "issue-8839-home-copilot"
	)
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(agAuthID)
		modelRegistry.UnregisterClient(claudeAuthID)
		modelRegistry.UnregisterClient(copilotAuthID)
	})

	fetch := func(channel string) map[string]registry.ModelInfo {
		t.Helper()
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v8/management/routing/model-definitions/"+channel, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", channel, recorder.Code, recorder.Body.String())
		}
		var body struct {
			Models []registry.ModelInfo `json:"models"`
		}
		if errDecode := json.Unmarshal(recorder.Body.Bytes(), &body); errDecode != nil {
			t.Fatalf("decode %s: %v", channel, errDecode)
		}
		byID := make(map[string]registry.ModelInfo, len(body.Models))
		for _, m := range body.Models {
			if _, dup := byID[m.ID]; dup {
				t.Fatalf("channel %s returned duplicate model ID %q", channel, m.ID)
			}
			byID[m.ID] = m
		}
		return byID
	}

	// Active Antigravity credential with dynamically discovered models (even when routed list is empty via wildcard exclusion).
	modelRegistry.RegisterClientWithCandidates(agAuthID, "antigravity", nil, []*registry.ModelInfo{
		{ID: "gemini-4-hydrogen-xhigh", DisplayName: "Upstream Override Should Not Clobber Static"},
		{ID: "gemini-4-hydrogen-low", DisplayName: "Gemini 4 Hydrogen (Low)", Type: "antigravity", OwnedBy: "antigravity"},
		{ID: "gemini-4-hydrogen-sonar", DisplayName: "Gemini 4 Hydrogen Sonar", Type: "antigravity", OwnedBy: "antigravity"},
	})

	agModels := fetch("antigravity")
	for _, id := range []string{"gemini-4-hydrogen-low", "gemini-4-hydrogen-sonar"} {
		info, ok := agModels[id]
		if !ok {
			t.Fatalf("antigravity model-definitions missing dynamic candidate %q", id)
		}
		if len(info.Providers) != 1 || info.Providers[0] != "antigravity" {
			t.Fatalf("dynamic candidate %q providers = %v, want [antigravity]", id, info.Providers)
		}
	}
	if got := agModels["gemini-4-hydrogen-xhigh"].DisplayName; got != "Gemini 4 Hydrogen" {
		t.Fatalf("static display_name clobbered: got %q, want %q", got, "Gemini 4 Hydrogen")
	}

	// Non-Antigravity channels must not mix per-credential API-key aliases or unpruned Copilot snapshots into static definitions.
	modelRegistry.RegisterClientWithCandidates(claudeAuthID, "claude", nil, []*registry.ModelInfo{
		{ID: "private-apikey-alias", DisplayName: "Private API Key Alias"},
	})
	claudeModels := fetch("claude")
	if _, exists := claudeModels["private-apikey-alias"]; exists {
		t.Fatal("claude model-definitions unexpectedly exposed per-credential candidate private-apikey-alias")
	}

	modelRegistry.RegisterClientWithCandidates(copilotAuthID, "copilot", nil, []*registry.ModelInfo{
		{ID: "copilot/expired-fusion-tier", DisplayName: "Expired Fusion Tier"},
	})
	copilotModels := fetch("copilot")
	if _, exists := copilotModels["copilot/expired-fusion-tier"]; exists {
		t.Fatal("copilot model-definitions unexpectedly exposed unpruned candidate copilot/expired-fusion-tier")
	}

	// Unregistering cleans up dynamic candidates.
	modelRegistry.UnregisterClient(agAuthID)
	agAfterUnreg := fetch("antigravity")
	if _, exists := agAfterUnreg["gemini-4-hydrogen-low"]; exists {
		t.Fatal("antigravity model-definitions retained candidate after UnregisterClient")
	}
}
