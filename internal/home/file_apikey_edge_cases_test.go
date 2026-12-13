package home

import (
	"context"
	"errors"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func TestHomeAntigravityAICodeSkipsAPIKeyCredential(t *testing.T) {
	rt, errRuntime := NewRuntime(&config.Config{AuthDir: t.TempDir()})
	if errRuntime != nil {
		t.Fatalf("NewRuntime() error = %v", errRuntime)
	}
	t.Cleanup(rt.Stop)
	apiKeyAuth := &coreauth.Auth{
		ID:       "ag-static-apikey",
		Index:    "ag-static-apikey",
		Provider: "antigravity",
		ProxyURL: "http://127.0.0.1:1",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindAPIKey,
			"path":      "/auths/ag-static.json",
			"source":    "/auths/ag-static.json",
		},
		Metadata: map[string]any{
			"type":          "antigravity",
			"auth_kind":     "apikey",
			"access_token":  "static-token",
			"refresh_token": "stray-refresh-token",
		},
	}
	if _, errReg := rt.CoreManager().Register(coreauth.WithSkipPersist(context.Background()), apiKeyAuth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	_, errTok := rt.MintAntigravityAICodeTokenWithForceRefresh(context.Background(), apiKeyAuth.ID, "", coreauth.AccessTokenSHA256(apiKeyAuth), false, "")
	if !errors.Is(errTok, ErrAntigravityAICodeScopeInsufficient) {
		t.Fatalf("AcquireAntigravityAICodeToken(apikey) error = %v, want ErrAntigravityAICodeScopeInsufficient", errTok)
	}

	_, _, _, outcome, _ := rt.probeAntigravityAICodeControlPlane(context.Background(), apiKeyAuth, rt.Config(), config.AntigravityAICodeEndpointModeAuto, "", "")
	if outcome != antigravityAICodeProbeSkipped {
		t.Fatalf("probeAntigravityAICodeControlPlane(apikey) outcome = %v, want skipped", outcome)
	}
}

func TestFileAPIKeyCatalogIgnoresConfiguredKeysWithSharedBaseURL(t *testing.T) {
	const endpoint = "https://shared.example/v1"
	cfg := &config.Config{
		CodexKey:  []config.CodexKey{{APIKey: "configured", BaseURL: endpoint, Models: []config.CodexModel{{Name: "config-only-model"}}}},
		ClaudeKey: []config.ClaudeKey{{APIKey: "configured", BaseURL: endpoint, Models: []config.ClaudeModel{{Name: "config-only-model"}}}},
	}
	rt := &Runtime{cfg: cfg}
	reg := registry.GetGlobalRegistry()
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			fileAuth := &coreauth.Auth{
				ID: t.Name(), Provider: provider, Status: coreauth.StatusActive,
				Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "path": "/auths/key.json", "base_url": endpoint},
				Metadata:   map[string]any{"type": provider, "auth_kind": "apikey", "access_token": "file-token"},
			}
			t.Cleanup(func() { reg.UnregisterClient(fileAuth.ID) })
			rt.publishModelsForAuth(fileAuth, nil)
			models := reg.GetModelsForClient(fileAuth.ID)
			if len(models) == 0 || reg.ClientSupportsModel(fileAuth.ID, "config-only-model") {
				t.Fatal("file API key must publish its default catalog without configured models")
			}
			if provider == "codex" {
				for _, model := range models {
					if model.SupportConfigurationUpdate {
						t.Fatalf("Codex API-key catalog inherited OAuth capabilities for %q", model.ID)
					}
				}
			}
			fileAuth.Attributes["source"] = "config:" + provider + "[0]"
			rt.publishModelsForAuth(fileAuth, nil)
			if !reg.ClientSupportsModel(fileAuth.ID, "config-only-model") {
				t.Fatal("configured credential lost its configured models")
			}
		})
	}
}

func TestHomeAntigravityAuthKindAndRefreshTokenRespectEffectiveAPIKey(t *testing.T) {
	pluginSetupAPIKey := &coreauth.Auth{
		ID:         "ag-plugin-setup.json",
		Provider:   "antigravity",
		Attributes: map[string]string{"auth_kind": "setup_token"},
		Metadata: map[string]any{
			"type":          "antigravity",
			"auth_kind":     "apikey",
			"access_token":  "sk-static-1",
			"refresh_token": "rt-legacy-ignored",
		},
	}
	if got := pluginSetupAPIKey.AuthKind(); got != coreauth.AuthKindAPIKey {
		t.Fatalf("AuthKind(setup_token attr + apikey meta) = %q, want %q", got, coreauth.AuthKindAPIKey)
	}
	if got := extractAntigravityRefreshToken(pluginSetupAPIKey); got != "" {
		t.Fatalf("extractAntigravityRefreshToken(apikey auth) = %q, want empty", got)
	}

	attrOnlyAG := &coreauth.Auth{
		ID:       "ag-attr-only-home.json",
		Provider: "antigravity",
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindAPIKey,
			"api_key":   "sk-home-ag-attr",
		},
		Metadata: map[string]any{"type": "antigravity"},
	}
	if got := extractAccessToken(attrOnlyAG); got != "sk-home-ag-attr" {
		t.Fatalf("extractAccessToken(attr-only api_key) = %q, want sk-home-ag-attr", got)
	}
}

func TestHomeFileBackedPluginAuthDoesNotRegisterConfigOpenAICompatModels(t *testing.T) {
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name:    "home-shared-compat-9043",
				BaseURL: "https://config.example/v1",
				Models:  []config.OpenAICompatibilityModel{{Name: "upstream", Alias: "home-compat-alias-9043"}},
			},
		},
	}
	rt, errRt := NewRuntime(cfg)
	if errRt != nil {
		t.Fatalf("NewRuntime(): %v", errRt)
	}
	t.Cleanup(rt.Stop)
	fileAuth := &coreauth.Auth{
		ID:       "home-file-compat-9043.json",
		FileName: "home-file-compat-9043.json",
		Provider: "home-shared-compat-9043",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind":   coreauth.AuthKindAPIKey,
			"path":        "/auths/home-file-compat-9043.json",
			"compat_name": "home-shared-compat-9043",
		},
	}
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(fileAuth.ID)
	})
	rt.registerModelsForAuth(fileAuth)
	if models := registry.GetGlobalRegistry().GetModelsForClient(fileAuth.ID); len(models) != 0 {
		t.Fatalf("Home file-backed plugin auth registered config OpenAICompatibility models: got %d models, want 0", len(models))
	}

	// Existing plugin OAuth auths referencing a configured OpenAI-compatible provider must keep registering its models.
	pluginOAuthCompat := &coreauth.Auth{
		ID:       "home-plugin-oauth-compat-9043.json",
		FileName: "home-plugin-oauth-compat-9043.json",
		Provider: "plugin-provider",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind":    coreauth.AuthKindOAuth,
			"path":         "/auths/home-plugin-oauth-compat-9043.json",
			"compat_name":  "home-shared-compat-9043",
			"provider_key": "home-shared-compat-9043",
		},
		Metadata: map[string]any{
			"access_token":  "oauth-tok",
			"refresh_token": "oauth-rt",
		},
	}
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(pluginOAuthCompat.ID)
	})
	rt.registerModelsForAuth(pluginOAuthCompat)
	if models := registry.GetGlobalRegistry().GetModelsForClient(pluginOAuthCompat.ID); len(models) != 1 || models[0].ID != "home-compat-alias-9043" {
		t.Fatalf("Home plugin OAuth compat auth lost configured models: got %+v, want [home-compat-alias-9043]", models)
	}
}
