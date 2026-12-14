package management

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func TestOAuthModelAliasPatchRebuildsDispatchRoutes(t *testing.T) {
	models := registry.GetClaudeModels()
	if len(models) < 3 {
		t.Fatal("need three Claude models")
	}
	first, second, fallback := models[0].ID, models[1].ID, models[2].ID
	cfg := &config.Config{AuthDir: t.TempDir(), OAuthModelAlias: map[string][]config.OAuthModelAlias{
		"claude": {{Name: fallback, Alias: "test-route"}},
	}}
	rt, errRuntime := home.NewRuntime(cfg)
	if errRuntime != nil {
		t.Fatal(errRuntime)
	}
	h, engine, closeRepo := newAPIKeyManagementTestServerWithRuntime(t, rt)
	t.Cleanup(closeRepo)
	t.Cleanup(rt.Stop)
	rt.SetClusterAdapter(cluster.NewRuntimeAdapter(h.repo, "alias-test"))
	engine.POST("/credentials", h.UploadAuthFile)
	engine.PATCH("/credentials/fields", h.PatchAuthFileFields)
	const id = "04ef6d22-7d2c-46e3-9275-df33a4d6d284"
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	for _, tc := range []struct {
		method, path, body, want string
	}{
		{"POST", "/credentials", fmt.Sprintf(`{"type":"claude","uuid":"%s","access_token":"fixture","model_aliases":[{"name":"%s","alias":"test-route","force-mapping":true}]}`, id, first), first},
		{"PATCH", "/credentials/fields", fmt.Sprintf(`{"id":"%s","model-aliases":[{"name":"%s","alias":"test-route"}]}`, id, second), second},
		{"PATCH", "/credentials/fields", fmt.Sprintf(`{"id":"%s","model_aliases":[]}`, id), fallback},
		{"PATCH", "/credentials/fields", fmt.Sprintf(`{"id":"%s","model_aliases":[{"name":"%s","alias":"test-route"}]}`, id, first), first},
		{"PATCH", "/credentials/fields", fmt.Sprintf(`{"id":"%s","model_aliases":null}`, id), fallback},
	} {
		res := performRawAPIKeyManagementRequest(t, engine, tc.method, tc.path, tc.body, nil)
		if res.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body = %s", tc.method, res.Code, res.Body.String())
		}
		for _, reload := range []bool{false, true} {
			if reload {
				if err := rt.ReloadAuths(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			decision, errDispatch := rt.DispatchForAPIKey(t.Context(), "test-route", nil, "")
			if errDispatch != nil || decision == nil || decision.AuthID != id {
				t.Fatalf("dispatch failed after %s, reload=%t, error=%v", tc.method, reload, errDispatch)
			}
			if decision.Model != tc.want {
				t.Errorf("%s reload=%t dispatched to %q, want %q", tc.method, reload, decision.Model, tc.want)
			}
		}
	}
}

func TestOAuthModelAliasWritesRejectInvalidFields(t *testing.T) {
	h, engine, cleanup := newAPIKeyManagementRuntimeTestServer(t)
	t.Cleanup(cleanup)
	t.Cleanup(h.runtime.Stop)
	engine.POST("/credentials", h.UploadAuthFile)
	engine.PATCH("/credentials/fields", h.PatchAuthFileFields)
	const id = "57bff84d-cb1d-4a64-9f23-e2e619d304eb"
	seedOAuthAuth(t, h.repo, id)
	_, before, errGet := h.repo.GetAuth(t.Context(), id)
	if errGet != nil {
		t.Fatal(errGet)
	}
	for _, field := range []string{
		`"model_aliases":{"name":"actual","alias":"public"}`,
		`"model-aliases":[{"name":"actual","alias":"public","force-mapping":"true"}]`,
		`"model_aliases":[{"name":"actual","alias":"public"},null]`,
	} {
		for _, tc := range []struct{ method, path, body string }{
			{"POST", "/credentials", `{"type":"codex","uuid":"` + id + `",` + field + `}`},
			{"PATCH", "/credentials/fields", `{"id":"` + id + `","note":"changed",` + field + `}`},
		} {
			res := performRawAPIKeyManagementRequest(t, engine, tc.method, tc.path, tc.body, nil)
			if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "model_aliases") {
				t.Errorf("%s %s status = %d body = %s", tc.method, field, res.Code, res.Body.String())
			}
		}
	}
	res := performRawAPIKeyManagementRequest(t, engine, http.MethodPatch, "/credentials/fields", `{"id":"`+id+`","model-aliases.0.name":"bad"}`, nil)
	if res.Code != http.StatusBadRequest {
		t.Errorf("nested alias PATCH status = %d", res.Code)
	}
	_, after, errAfter := h.repo.GetAuth(t.Context(), id)
	if errAfter != nil || after.Version != before.Version || !bytes.Equal(after.AuthJSON, before.AuthJSON) {
		t.Fatalf("rejected request changed the stored credential, read error = %v", errAfter)
	}
}
