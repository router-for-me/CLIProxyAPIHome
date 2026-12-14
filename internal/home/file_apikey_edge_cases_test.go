package home

import (
	"context"
	"errors"
	"reflect"
	"testing"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
	if sdk.AntigravityRefreshGrant(pluginSetupAPIKey.AntigravityCredential()) != "" {
		t.Fatal("API-key credential retained an OAuth refresh grant")
	}

	for _, tc := range []struct {
		name       string
		attributes map[string]string
		metadata   map[string]any
	}{
		{"attribute only", map[string]string{"auth_kind": "apikey", "api_key": "key"}, map[string]any{"type": "antigravity"}},
		{"legacy bundle", map[string]string{"auth_kind": "apikey"}, map[string]any{"Token": map[string]string{"apiKey": " key ", "refresh_token": "stale"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{ID: "ag-static", Provider: "antigravity", Attributes: tc.attributes, Metadata: tc.metadata}
			if extractAccessToken(auth) != "key" || sdk.AntigravityRefreshGrant(auth.AntigravityCredential()) != "" {
				t.Fatal("incorrect catalog credential for a static API key")
			}
			dispatched, err := SanitizeAuthForDownstream(auth, nil)
			if err != nil {
				t.Fatal(err)
			}
			if dispatched.Metadata["access_token"] != nil || coreauth.AccessTokenSHA256(auth) != "" {
				t.Fatal("an API key became an OAuth access token")
			}
			view := &sdk.Auth{Provider: dispatched.Provider, Attributes: dispatched.Attributes, Metadata: dispatched.Metadata}
			if sdk.AntigravityAccessToken(view) != "key" || sdk.AntigravityRefreshGrant(view) != "" {
				t.Fatal("CPA cannot use the dispatched static credential")
			}
		})
	}
}

func TestHomeAntigravityCredentialFields(t *testing.T) {
	for _, tc := range []struct {
		name            string
		attributes      map[string]string
		metadata        map[string]any
		access, refresh string
	}{
		{
			name: "SDK aliases and bytes precede nested fields",
			metadata: map[string]any{
				"accessToken": []byte(" access "), "refreshToken": []byte(" grant "),
				"token": map[string]any{"access_token": "stale", "refresh_token": "stale"},
			},
			access: "access", refresh: "grant",
		},
		{
			name:     "standard nested SDK aliases",
			metadata: map[string]any{"token": map[string]any{"accessToken": []byte("access"), "refreshToken": "grant"}},
			access:   "access", refresh: "grant",
		},
		{
			name:     "legacy string map",
			metadata: map[string]any{"token": map[string]string{"access_token": " access ", "refreshToken": " grant "}},
			access:   "access", refresh: "grant",
		},
		{
			name:     "legacy capitalized container",
			metadata: map[string]any{"Token": map[string]any{"accessToken": "access", "refresh_token": []byte("grant")}},
			access:   "access", refresh: "grant",
		},
		{
			name: "prefer lowercase container per field",
			metadata: map[string]any{
				"token": map[string]any{"accessToken": "access", "refresh_token": " "},
				"Token": map[string]string{"access_token": "stale", "refresh_token": "grant"},
			},
			access: "access", refresh: "grant",
		},
		{
			name:       "API key ignores stale refresh grant",
			attributes: map[string]string{"auth_kind": "setup_token", "api_key": " key "},
			metadata:   map[string]any{"auth_kind": "apikey", "Token": map[string]string{"refreshToken": "stale"}},
			access:     "key",
		},
		{
			name:       "legacy access before API key fallback",
			attributes: map[string]string{"auth_kind": "apikey", "api_key": "key"},
			metadata:   map[string]any{"Token": map[string]string{"access_token": "access", "refresh_token": "stale"}},
			access:     "access",
		},
		{
			name:       "OAuth does not use API key fallback",
			attributes: map[string]string{"auth_kind": "oauth", "api_key": "key"},
			metadata:   map[string]any{"token": map[string]any{"access_token": 42}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{Provider: "antigravity", Attributes: tc.attributes, Metadata: tc.metadata}
			before := sdk.CloneMetadata(auth.Metadata)
			if extractAccessToken(auth) != tc.access {
				t.Error("unexpected access token")
			}
			credential := auth.AntigravityCredential()
			if sdk.AntigravityRefreshGrant(credential) != tc.refresh {
				t.Error("unexpected refresh grant")
			}
			if sdk.AntigravityAuthGrantFingerprint(credential) != sdk.AntigravityCredentialGrantFingerprint(tc.refresh, tc.access) {
				t.Error("grant fingerprint differs from CPA")
			}
			if !reflect.DeepEqual(auth.Metadata, before) {
				t.Error("reading a credential changed its metadata")
			}
		})
	}
}

func TestCopilotAccessTokenKeepsHomeFieldPrecedence(t *testing.T) {
	auth := &coreauth.Auth{Provider: "copilot", Metadata: map[string]any{
		"accessToken": "unrelated", "Token": map[string]string{"access_token": " copilot "},
	}}
	if extractAccessToken(auth) != "copilot" {
		t.Fatal("Copilot dispatch no longer uses its original access token")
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
