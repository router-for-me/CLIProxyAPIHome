package get

import (
	"context"
	"fmt"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/dispatch"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/pop/dynamic"
)

func TestCodexModesInCatalogAndDispatch(t *testing.T) {
	rt, repo := newGetTestRuntime(t)
	t.Cleanup(rt.Stop)
	ctx := t.Context()
	for _, plan := range []string{"free", "plus", "team", "pro"} {
		id := "codex-" + plan
		auth := &coreauth.Auth{
			ID: id, Index: id, Provider: "codex", Status: coreauth.StatusActive,
			Attributes: map[string]string{"auth_kind": "oauth", "plan_type": plan},
		}
		if _, errUpsert := repo.UpsertAuth(ctx, auth, "test"); errUpsert != nil {
			t.Fatal(errUpsert)
		}
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatal(errReload)
	}
	if _, errKey := repo.CreateAPIKey(ctx, cluster.APIKeyEntryUpdate{APIKey: "modes-test"}); errKey != nil {
		t.Fatal(errKey)
	}
	handlers := dispatch.NewRegistry()
	Register(handlers)
	dynamic.Register(handlers)
	env := dispatch.Env{Runtime: rt, ConnectionLifetime: cluster.ConnectionLifetime{Controlled: true}}
	catalog := handlers.Execute(ctx, env, []string{"GET", `{"type":"models","headers":{"x-api-key":"modes-test"}}`})
	for _, tc := range []struct{ tier, model, modes string }{
		{"codex-free", "gpt-5.6-terra", ""},
		{"codex-plus", "gpt-5.6-terra", `["ultra"]`},
		{"codex-plus", "gpt-6.2-astra", `["ultra"]`},
		{"codex-plus", "gpt-6.3-astra", `["ultra","persistent"]`},
		{"codex-team", "gpt-6.3-astra", `["ultra","persistent"]`},
		{"codex-pro", "gpt-6.3-astra", `["ultra","persistent"]`},
	} {
		t.Run(tc.tier+"/"+tc.model, func(t *testing.T) {
			listed := ojson.GetBytes(catalog.BulkString, tc.tier+`.#(id=="`+tc.model+`").thinking`)
			if !listed.Get("levels").IsArray() || listed.Get("modes").Raw != tc.modes {
				t.Fatalf("catalog thinking = %s, want modes %q", listed.Raw, tc.modes)
			}
			request := fmt.Sprintf(`{"type":"auth","model":%q,"pinned_auth_id":%q,"headers":{"x-api-key":"modes-test"}}`, tc.model, tc.tier)
			reply := handlers.Execute(ctx, env, []string{"RPOP", request})
			if got := ojson.GetBytes(reply.BulkString, "model_info.thinking"); got.Raw != listed.Raw {
				t.Fatalf("dispatch thinking = %s, want %s; error = %s", got.Raw, listed.Raw, ojson.GetBytes(reply.BulkString, "error").Raw)
			}
		})
	}
}

func TestBuildModelsJSONReservesErrorEnvelope(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	const id = "acp/team/test"
	payload, errBuild := buildModelsJSON(dispatch.Env{Runtime: rt}, nil, map[string]home.LocalExecutorRoute{
		id: {Plugin: "error", Model: registry.ModelInfo{ID: id, Providers: []string{"error"}}},
	}, false)
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	if ojson.Get(payload, "error").Exists() || ojson.Get(payload, "Error.0.id").String() != id ||
		ojson.Get(payload, "Error.0.providers.0").String() != "error" {
		t.Fatalf("invalid provider section: %s", payload)
	}
}

func TestBuildModelsJSONClaudeToolSearchCapability(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	webSearch := true
	shared := &registry.ModelInfo{ID: "m-official", NativeCapabilities: &registry.NativeCapabilities{WebSearch: &webSearch}}
	register := func(id, provider string, attrs map[string]string, models ...*registry.ModelInfo) {
		t.Helper()
		auth := &coreauth.Auth{ID: id, Provider: provider, Status: coreauth.StatusActive, Attributes: attrs}
		if _, errRegister := rt.CoreManager().Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", id, errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(id, provider, models)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	register("ts-official", "claude", map[string]string{"api_key": "a"},
		shared, &registry.ModelInfo{ID: "m-mixed"}, &registry.ModelInfo{ID: "claude-opus-4-1-20250805"})
	register("ts-gateway", "claude", map[string]string{"api_key": "b", "base_url": "https://gateway.example.com"},
		&registry.ModelInfo{ID: "m-mixed"})
	register("ts-forced", "claude", map[string]string{"api_key": "c", "base_url": "https://gateway.example.com", "native_tool_search": "true"},
		&registry.ModelInfo{ID: "m-forced"})
	register("ts-codex", "codex", map[string]string{"api_key": "d", "plan_type": "pro"},
		&registry.ModelInfo{ID: "m-codex"})

	payload, errBuild := buildModelsJSON(dispatch.Env{Runtime: rt}, nil, nil, false)
	if errBuild != nil {
		t.Fatalf("buildModelsJSON: %v", errBuild)
	}
	for model, want := range map[string]bool{
		"m-official":               true,
		"m-mixed":                  false,
		"m-forced":                 true,
		"claude-opus-4-1-20250805": false,
	} {
		capability := ojson.Get(payload, `claude.#(id=="`+model+`").native_capabilities.tool_search`)
		if !capability.Exists() || capability.Bool() != want {
			t.Errorf("%s tool_search = %s, want %v", model, capability.Raw, want)
		}
	}
	if got := ojson.Get(payload, `claude.#(id=="m-official").native_capabilities.web_search`); !got.Bool() {
		t.Errorf("m-official lost web_search: %s", ojson.Get(payload, `claude.#(id=="m-official")`).Raw)
	}
	if got := ojson.Get(payload, `codex-pro.#(id=="m-codex").native_capabilities.tool_search`); got.Exists() {
		t.Errorf("non-Claude route carries tool_search: %s", got.Raw)
	}
	if shared.NativeCapabilities.ToolSearch != nil {
		t.Fatal("buildModelsJSON mutated the registered model")
	}
	for _, info := range registry.GetGlobalRegistry().GetModelsForClient("ts-official") {
		if info.NativeCapabilities != nil && info.NativeCapabilities.ToolSearch != nil {
			t.Fatalf("registry model %s gained tool_search", info.ID)
		}
	}
}

func TestBuildModelsJSONRequiresDecisionsRoute(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	var model registry.ModelInfo
	const metadata = `{"id":"shared","supports_decisions":true,"native_capabilities":{"decisions":true,"web_search":true}}`
	if errUnmarshal := json.Unmarshal([]byte(metadata), &model); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	routes := map[string]home.LocalExecutorRoute{
		model.ID: {Plugin: "plugin", Model: model},
	}
	for _, include := range []bool{false, true} {
		payload, errBuild := buildModelsJSON(dispatch.Env{Runtime: rt}, nil, routes, include)
		if errBuild != nil {
			t.Fatal(errBuild)
		}
		entry := ojson.Get(payload, "plugin.0")
		if entry.Get("supports_decisions").Exists() || entry.Get("native_capabilities.decisions").Exists() || !entry.Get("native_capabilities.web_search").Bool() {
			t.Errorf("includeDecisions=%t: unexpected capabilities: %s", include, payload)
		}
	}
}

func TestDecisionsCatalogUsesPermittedCredentials(t *testing.T) {
	rt, repo := newGetTestRuntime(t)
	const alias = "shared-alias"
	for _, id := range []string{"chat-only", "dual"} {
		auth := &coreauth.Auth{ID: id, Provider: "partner", Status: coreauth.StatusActive}
		if _, errRegister := rt.CoreManager().Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "partner", []*registry.ModelInfo{{ID: alias, SupportsDecisions: id == "dual"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	other := &coreauth.Auth{ID: "other", Provider: "other", Status: coreauth.StatusActive}
	if _, errRegister := rt.CoreManager().Register(t.Context(), other); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(other.ID, other.Provider, []*registry.ModelInfo{{ID: alias + "(high)"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(other.ID) })
	if _, err := repo.CreateAPIKey(t.Context(), cluster.APIKeyEntryUpdate{APIKey: "catalog-test-key"}); err != nil {
		t.Fatal(err)
	}
	reply := handleDefault(t.Context(), dispatch.Env{Runtime: rt}, []string{"GET", `{"type":"models","query":{"key":"catalog-test-key","client_version":"pi"}}`})
	entry := ojson.GetBytes(reply.BulkString, "partner.0")
	if entry.Get("id").String() != alias || entry.Get("supports_decisions").Type != ojson.True || entry.Get("native_capabilities").Exists() {
		t.Fatalf("pi catalog omitted the eligible route: %s", reply.BulkString)
	}
	for _, tc := range []struct {
		authIDs  []string
		pi, want bool
	}{
		{nil, true, true},
		{[]string{"chat-only"}, true, false},
		{[]string{"dual"}, true, true},
		{nil, false, false},
	} {
		payload, err := buildModelsJSON(dispatch.Env{Runtime: rt}, coreauth.NewModelAccess(tc.authIDs, nil, nil), nil, tc.pi)
		entry := ojson.Get(payload, "partner.0")
		flag := entry.Get("supports_decisions")
		if err != nil || entry.Get("id").String() != alias || flag.Exists() != tc.want || flag.Bool() != tc.want {
			t.Errorf("catalog for %+v: %s, %v", tc, payload, err)
		}
		if tc.authIDs == nil {
			suffixed := ojson.Get(payload, "other.0")
			if !suffixed.Exists() || suffixed.Get("supports_decisions").Exists() != tc.want {
				t.Errorf("capability for the routable suffixed alias: %s", suffixed.Raw)
			}
		}
	}
	for _, tc := range []struct {
		authID, model string
		want          bool
	}{{"dual", alias, true}, {"chat-only", alias, false}, {other.ID, alias + "(high)", false}} {
		info := registry.GetGlobalRegistry().GetModelInfoForClient(tc.authID, tc.model)
		if info == nil || info.SupportsDecisions != tc.want {
			t.Errorf("registry after catalog requests for %s/%s: %+v, want supports_decisions = %t", tc.authID, tc.model, info, tc.want)
		}
	}
}

func TestPrivateModelCatalogScope(t *testing.T) {
	rt, errRuntime := home.NewRuntime(&config.Config{})
	if errRuntime != nil {
		t.Fatal(errRuntime)
	}
	t.Cleanup(rt.Stop)
	owner := uint(7)
	const id = "catalog-private"
	auth := &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, OwnerUserID: &owner, Attributes: map[string]string{"plan_type": "plus"}}
	if _, errRegister := rt.CoreManager().Register(t.Context(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "account-model"}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	for _, tc := range []struct {
		name   string
		policy *coreauth.ModelAccess
		want   bool
	}{
		{"unscoped", nil, false},
		{"other key", coreauth.NewModelAccess([]string{"another"}, nil, nil), false},
		{"dedicated", coreauth.NewModelAccess([]string{id}, nil, nil), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, errBuild := buildModelsJSON(dispatch.Env{Runtime: rt}, tc.policy, nil, false)
			if errBuild != nil {
				t.Fatal(errBuild)
			}
			if got := ojson.Get(payload, `codex-plus.#(id=="account-model")`).Exists(); got != tc.want {
				t.Fatalf("private model visible = %v, want %v", got, tc.want)
			}
		})
	}
}
