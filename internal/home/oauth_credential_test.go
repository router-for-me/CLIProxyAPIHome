package home

import (
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
)

func TestOAuthFileAliasesReachCatalogAndDispatch(t *testing.T) {
	for _, provider := range []string{"codex", "custom-oauth"} {
		t.Run(provider, func(t *testing.T) {
			input := []byte(`{"type":"` + provider + `","access_token":"access","proxy-url":"https://proxy.example.test","weight":7,"headers":{"X-Test":"ok"},"model-aliases":[{"name":"actual","alias":"visible","force-mapping":true,"display-name":"Local"}]}`)
			auths, err := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{Now: time.Now()}, provider+".json", input)
			if err != nil || len(auths) != 1 {
				t.Fatalf("synthesis count %d, err=%v", len(auths), err)
			}
			a := auths[0]
			if a.ProxyURL != "https://proxy.example.test" || a.Attributes["weight"] != "7" || a.Attributes["header:X-Test"] != "ok" {
				t.Fatal("lost SDK file metadata")
			}
			cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{provider: {{Name: "global", Alias: "visible"}}}}
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetOAuthModelAlias(cfg.OAuthModelAlias)
			base := []*ModelInfo{{ID: "actual", Name: "models/actual"}, {ID: "global"}}
			models, candidates := applyOAuthModelConfig(cfg, provider, a.AuthKind(), base, nil, a)
			if len(models) != 2 || models[0].ID != "visible" || models[0].DisplayName != "Local" || models[0].Name != "models/visible" || models[1].ID != "global" || base[0].ID != "actual" {
				t.Fatalf("wrong alias publication: %+v", models)
			}
			if got := manager.ResolveExecutionModel(a, "visible(high)"); got != "actual(high)" {
				t.Fatalf("execution = %q", got)
			}
			key := a.Clone()
			key.Attributes["auth_kind"] = coreauth.AuthKindAPIKey
			if got := manager.ResolveExecutionModel(key, "visible(high)"); got != "visible(high)" {
				t.Fatalf("OAuth mapping applied to API key: %q", got)
			}
			keyModels, _ := applyOAuthModelConfig(cfg, provider, key.AuthKind(), base, nil, key)
			if keyModels[0].ID != "actual" {
				t.Fatal("OAuth publication applied to API key")
			}
			if _, errReg := manager.Register(t.Context(), a); errReg != nil {
				t.Fatal(errReg)
			}
			rt := &Runtime{cfg: cfg, coreManager: manager}
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
			rt.registerResolvedModelsForAuth(a, provider, models, candidates)
			manager.RefreshSchedulerEntry(a.ID)
			decision, errDispatch := manager.Dispatch(t.Context(), []string{provider}, "visible(high)", coreauth.Options{})
			if errDispatch != nil || decision == nil || decision.UpstreamModel != "actual(high)" || !decision.ForceMapping || decision.OriginalAlias != "visible" {
				t.Fatalf("wrong force-mapping dispatch for %s, err=%v", provider, errDispatch)
			}
		})
	}
}

func TestVertexOAuthFileEndpointPrecedesGlobalAlias(t *testing.T) {
	enabled := true
	cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"vertex": {{Name: "global", Alias: "visible", OpenAPI: &enabled}}}}
	for _, override := range []string{"", `,"openapi":false`} {
		raw := []byte(`{"type":"vertex","access_token":"access","openapi-location":"global","model_aliases":[{"name":"local","alias":"visible","display-name":"internal"` + override + `}]}`)
		auths, err := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{Now: time.Now()}, "vertex.json", raw)
		if err != nil || len(auths) != 1 {
			t.Fatalf("synthesis count %d, err=%v", len(auths), err)
		}
		out, err := SanitizeAuthForDownstream(auths[0], cfg)
		if err != nil {
			t.Fatal(err)
		}
		rules := out.Attributes["vertex_model_openapi"]
		if out.Attributes["openapi_location"] != "global" || strings.Contains(rules, "global") || strings.Contains(rules, "internal") || (override == "") != (rules == "") || (override != "" && !strings.Contains(rules, `"openapi":false`)) {
			t.Fatalf("unexpected routing rules %q", rules)
		}
	}
}
