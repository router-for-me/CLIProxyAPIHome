package synthesizer

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

func TestSynthesizeAuthFileUsesPluginMultiAuthParser(t *testing.T) {
	now := time.Date(2026, time.June, 24, 12, 0, 0, 0, time.UTC)
	authDir := t.TempDir()
	fullPath := filepath.Join(authDir, "acme.json")
	parser := multiAuthParser{
		t: t,
		parseAuths: func(_ context.Context, req pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
			if req.Provider != "acme" || req.Path != fullPath || req.FileName != "acme.json" || len(req.RawJSON) == 0 {
				t.Fatalf("request = %+v, want file context", req)
			}
			return []*coreauth.Auth{
				{ID: "acme-a", Provider: "acme", Label: "A"},
				{ID: "acme-b", Provider: "acme", Label: "B"},
			}, true, nil
		},
	}

	auths, errSynthesize := SynthesizeAuthFile(&SynthesisContext{
		Config:           &config.Config{},
		AuthDir:          authDir,
		Now:              now,
		PluginAuthParser: parser,
	}, fullPath, []byte(`{"type":"acme","excluded_models":["skip-me"]}`))
	if errSynthesize != nil {
		t.Fatalf("SynthesizeAuthFile() error = %v", errSynthesize)
	}

	if len(auths) != 2 {
		t.Fatalf("len(auths) = %d, want 2", len(auths))
	}
	for index, auth := range auths {
		if auth == nil {
			t.Fatalf("auths[%d] = nil", index)
		}
		if !auth.CreatedAt.Equal(now) || !auth.UpdatedAt.Equal(now) {
			t.Fatalf("auths[%d] timestamps = %s/%s, want %s", index, auth.CreatedAt, auth.UpdatedAt, now)
		}
		if auth.Attributes["path"] != fullPath || auth.Attributes["source"] != fullPath {
			t.Fatalf("auths[%d] path/source attrs = %+v, want %s", index, auth.Attributes, fullPath)
		}
		if auth.Attributes["excluded_models"] != "skip-me" || auth.Attributes["auth_kind"] != "oauth" {
			t.Fatalf("auths[%d] excluded attrs = %+v, want skip-me oauth", index, auth.Attributes)
		}
	}
	if auths[0].ID != "acme-a" || auths[1].ID != "acme-b" {
		t.Fatalf("auth ids = %q/%q, want acme-a/acme-b", auths[0].ID, auths[1].ID)
	}
}

type multiAuthParser struct {
	t          *testing.T
	parseAuths func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error)
}

func (p multiAuthParser) ParseAuth(ctx context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	p.t.Helper()
	p.t.Fatalf("ParseAuth(%+v) called, want ParseAuths", req)
	return nil, false, nil
}

func (p multiAuthParser) ParseAuths(ctx context.Context, req pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
	p.t.Helper()
	return p.parseAuths(ctx, req)
}

func TestKimiAICredentialProvider(t *testing.T) {
	for _, tc := range []struct{ raw, provider string }{
		{`{"type":"kimi","access_token":"fixture"}`, "kimi"},
		{`{"type":"kimi-ai","access_token":"fixture"}`, "kimi-ai"},
		{`{"type":"kimi","domain":"kimi.ai","access_token":"fixture"}`, "kimi-ai"},
		{`{"type":"kimi","base_url":"https://api.kimi.ai/coding","access_token":"fixture"}`, "kimi-ai"},
	} {
		auths, errSynthesize := SynthesizeAuthFile(&SynthesisContext{}, "kimi-fixture.json", []byte(tc.raw))
		if errSynthesize != nil || len(auths) != 1 || auths[0].Provider != tc.provider {
			t.Fatalf("provider for %s = %+v, error = %v", tc.raw, auths, errSynthesize)
		}
	}
}

func TestSynthesizeAuthFilePreservesExplicitAuthKind(t *testing.T) {
	for _, tc := range []struct {
		name     string
		raw      string
		wantKind string
	}{
		{name: "kimi explicit apikey", raw: `{"type":"kimi","auth_kind":"apikey","access_token":"static"}`, wantKind: coreauth.AuthKindAPIKey},
		{name: "copilot explicit apikey", raw: `{"type":"copilot","auth_kind":"apikey","access_token":"static"}`, wantKind: coreauth.AuthKindAPIKey},
		{name: "codex explicit api_key alias", raw: `{"type":"codex","auth_kind":"api_key","access_token":"static"}`, wantKind: coreauth.AuthKindAPIKey},
		{name: "codex use_siwc overrides explicit apikey", raw: `{"type":"codex","auth_kind":"apikey","use_siwc":true,"access_token":"oauth-tok"}`, wantKind: coreauth.AuthKindOAuth},
		{name: "kimi default oauth", raw: `{"type":"kimi","access_token":"oauth-tok"}`, wantKind: coreauth.AuthKindOAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auths, errSynthesize := SynthesizeAuthFile(&SynthesisContext{Config: &config.Config{}, Now: time.Now()}, "cred.json", []byte(tc.raw))
			if errSynthesize != nil || len(auths) != 1 {
				t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynthesize)
			}
			if got := auths[0].AuthKind(); got != tc.wantKind {
				t.Errorf("AuthKind() = %q, want %q", got, tc.wantKind)
			}
			if got := auths[0].Attributes["auth_kind"]; got != tc.wantKind {
				t.Errorf("Attributes[auth_kind] = %q, want %q", got, tc.wantKind)
			}
		})
	}
}

func TestSynthesizeAuthFilePluginPreservesCredentialKind(t *testing.T) {
	parser := multiAuthParser{
		t: t,
		parseAuths: func(_ context.Context, _ pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
			return []*coreauth.Auth{
				{ID: "plugin-apikey", Provider: "acme", Attributes: map[string]string{"api_key": "sk-plugin"}},
				{ID: "plugin-setup", Provider: "acme", Attributes: map[string]string{"auth_kind": "setup_token"}, Metadata: map[string]any{"access_token": "tok"}},
				{ID: "plugin-default", Provider: "acme"},
			}, true, nil
		},
	}
	auths, errSynthesize := SynthesizeAuthFile(&SynthesisContext{
		Config:           &config.Config{},
		Now:              time.Now(),
		PluginAuthParser: parser,
	}, "acme.json", []byte(`{"type":"acme"}`))
	if errSynthesize != nil || len(auths) != 3 {
		t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynthesize)
	}
	if auths[0].AuthKind() != coreauth.AuthKindAPIKey || auths[0].Attributes["auth_kind"] != coreauth.AuthKindAPIKey {
		t.Errorf("plugin apikey = (kind=%q attr=%q), want apikey/apikey", auths[0].AuthKind(), auths[0].Attributes["auth_kind"])
	}
	if auths[1].Attributes["auth_kind"] != "setup_token" {
		t.Errorf("plugin setup_token attr = %q, want setup_token", auths[1].Attributes["auth_kind"])
	}
	if auths[2].AuthKind() != coreauth.AuthKindOAuth || auths[2].Attributes["auth_kind"] != coreauth.AuthKindOAuth {
		t.Errorf("plugin default = (kind=%q attr=%q), want oauth/oauth", auths[2].AuthKind(), auths[2].Attributes["auth_kind"])
	}
}

func TestSyncOAuthExcludedModelsAttributesPreservesAuthKind(t *testing.T) {
	apiKeyAuth := &coreauth.Auth{
		ID:         "kimi-static.json",
		Provider:   "kimi",
		Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
		Metadata:   map[string]any{"type": "kimi", "auth_kind": "apikey", "excluded_models": []string{"m-1"}},
	}
	if errSync := SyncOAuthExcludedModelsAttributes(apiKeyAuth); errSync != nil {
		t.Fatalf("SyncOAuthExcludedModelsAttributes() error = %v", errSync)
	}
	if got := apiKeyAuth.Attributes["auth_kind"]; got != coreauth.AuthKindAPIKey {
		t.Fatalf("auth_kind = %q, want %q", got, coreauth.AuthKindAPIKey)
	}
	if got := apiKeyAuth.Attributes["excluded_models"]; got != "m-1" {
		t.Fatalf("excluded_models = %q, want m-1", got)
	}

	legacyNative := &coreauth.Auth{
		ID:       "legacy-kimi.json",
		Provider: "kimi",
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindOAuth,
			"path":      "/auths/legacy-kimi.json",
			"source":    "/auths/legacy-kimi.json",
		},
		Metadata: map[string]any{
			"type":            "kimi",
			"auth_kind":       "apikey",
			"excluded_models": []string{"m-2"},
		},
	}
	if errSync := SyncOAuthExcludedModelsAttributes(legacyNative); errSync != nil {
		t.Fatalf("SyncOAuthExcludedModelsAttributes(legacy) error = %v", errSync)
	}
	if got := legacyNative.Attributes["auth_kind"]; got != coreauth.AuthKindAPIKey {
		t.Fatalf("legacy auth_kind = %q, want %q", got, coreauth.AuthKindAPIKey)
	}
}

func TestSynthesizeAuthFilePluginClusterModeDisabledAndMultiAuthRejection(t *testing.T) {
	fileUUID := "11111111-2222-4333-8444-555555555555"

	t.Run("single-auth plugin file in cluster mode honors disabled=true and cluster UUID", func(t *testing.T) {
		parser := multiAuthParser{
			t: t,
			parseAuths: func(_ context.Context, _ pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{
					{
						ID:         "acme.json",
						Provider:   "acme",
						Label:      "single",
						Status:     coreauth.StatusActive,
						Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "api_key": "sk-1"},
						Metadata:   map[string]any{"type": "acme"},
					},
				}, true, nil
			},
		}
		sctx := &SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			ClusterMode:      true,
			PluginAuthParser: parser,
			UUIDForAuth:      func(*coreauth.Auth) string { return fileUUID },
		}
		auths, errSynth := SynthesizeAuthFile(sctx, fileUUID+".json", []byte(`{"type":"acme","disabled":true}`))
		if errSynth != nil || len(auths) != 1 {
			t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynth)
		}
		auth := auths[0]
		if auth.ID != fileUUID || auth.Index != fileUUID || auth.Attributes["cluster_uuid"] != fileUUID {
			t.Fatalf("cluster UUID mismatch: id=%q index=%q cluster_uuid=%q", auth.ID, auth.Index, auth.Attributes["cluster_uuid"])
		}
		if !auth.Disabled || auth.Status != coreauth.StatusDisabled {
			t.Fatalf("ignored top-level disabled=true: disabled=%t status=%v", auth.Disabled, auth.Status)
		}
		if disabledMeta, _ := auth.Metadata["disabled"].(bool); !disabledMeta {
			t.Fatalf("Metadata[disabled] = %v, want true", auth.Metadata["disabled"])
		}
	})

	t.Run("multi-auth plugin file is explicitly rejected in cluster mode", func(t *testing.T) {
		parser := multiAuthParser{
			t: t,
			parseAuths: func(_ context.Context, _ pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{
					{ID: "acme.json#first", Provider: "acme", Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey}},
					{ID: "acme.json#second", Provider: "acme", Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey}},
				}, true, nil
			},
		}
		sctx := &SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			ClusterMode:      true,
			PluginAuthParser: parser,
			UUIDForAuth:      func(*coreauth.Auth) string { return fileUUID },
		}
		auths, errSynth := SynthesizeAuthFile(sctx, fileUUID+".json", []byte(`{"type":"acme"}`))
		if errSynth == nil {
			t.Fatalf("SynthesizeAuthFile(cluster multi-auth) = %d auths with nil error, want explicit error", len(auths))
		}
		if len(auths) != 0 {
			t.Fatalf("SynthesizeAuthFile(cluster multi-auth) returned %d auths, want 0", len(auths))
		}
	})
}

func TestSynthesizeAuthFilePluginErrorNoNativeFallbackAndInheritsMetadata(t *testing.T) {
	t.Run("plugin parse error does not silently fall back to native oauth", func(t *testing.T) {
		parser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return nil, true, errors.New("corrupt plugin credential")
			},
		}
		auths, errSynth := SynthesizeAuthFile(&SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: parser,
		}, "/auths/acme.json", []byte(`{"type":"acme","access_token":"tok"}`))
		if errSynth == nil {
			t.Fatalf("SynthesizeAuthFile(plugin error) error = nil (auths=%d), want error without native fallback", len(auths))
		}
		if len(auths) != 0 {
			t.Fatalf("SynthesizeAuthFile(plugin error) returned %d auths, want 0", len(auths))
		}
	})

	t.Run("plugin branch inherits file proxy_url, prefix, priority, note, using_api without overriding explicit plugin values", func(t *testing.T) {
		parser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{
					{
						ID:         "acme.json#inherited",
						Provider:   "acme",
						Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "api_key": "sk-1"},
					},
					{
						ID:         "acme.json#explicit",
						Provider:   "acme",
						ProxyURL:   "http://plugin-proxy:9090",
						Prefix:     "pluginpref",
						Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "api_key": "sk-2", "priority": "9", "note": "plugin-note", "using_api": "false"},
					},
				}, true, nil
			},
		}
		raw := []byte(`{"type":"acme","proxy_url":"http://file-proxy:8080","prefix":"/filepref/","priority":5,"note":"file-note","using_api":true}`)
		auths, errSynth := SynthesizeAuthFile(&SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: parser,
		}, "/auths/acme.json", raw)
		if errSynth != nil || len(auths) != 2 {
			t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynth)
		}
		if auths[0].ProxyURL != "http://file-proxy:8080" || auths[0].Prefix != "filepref" ||
			auths[0].Attributes["priority"] != "5" || auths[0].Attributes["note"] != "file-note" || auths[0].Attributes["using_api"] != "true" {
			t.Fatalf("auth[0] failed to inherit file settings: proxy=%q prefix=%q attrs=%v", auths[0].ProxyURL, auths[0].Prefix, auths[0].Attributes)
		}
		if auths[1].ProxyURL != "http://plugin-proxy:9090" || auths[1].Prefix != "pluginpref" ||
			auths[1].Attributes["priority"] != "9" || auths[1].Attributes["note"] != "plugin-note" || auths[1].Attributes["using_api"] != "false" {
			t.Fatalf("auth[1] explicit plugin settings overwritten: proxy=%q prefix=%q attrs=%v", auths[1].ProxyURL, auths[1].Prefix, auths[1].Attributes)
		}
	})
}

func TestSynthesizeAuthFilePluginBlankAuthKindAndCodexSIWCPreservation(t *testing.T) {
	for _, tc := range []struct {
		name string
		meta map[string]any
	}{
		{name: "empty string", meta: map[string]any{"type": "acme", "auth_kind": "", "access_token": "tok"}},
		{name: "whitespace string", meta: map[string]any{"type": "acme", "auth_kind": "   ", "access_token": "tok"}},
		{name: "nil value", meta: map[string]any{"type": "acme", "auth_kind": nil, "access_token": "tok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parser := multiAuthParser{
				t: t,
				parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
					return []*coreauth.Auth{{ID: "acme.json", Provider: "acme", Metadata: tc.meta}}, true, nil
				},
			}
			auths, errSynth := SynthesizeAuthFile(&SynthesisContext{
				Config:           &config.Config{},
				Now:              time.Now().UTC(),
				PluginAuthParser: parser,
			}, "/auths/acme.json", []byte(`{"type":"acme","auth_kind":"apikey","access_token":"tok"}`))
			if errSynth != nil || len(auths) != 1 {
				t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynth)
			}
			if auths[0].AuthKind() != coreauth.AuthKindAPIKey || auths[0].Attributes["auth_kind"] != coreauth.AuthKindAPIKey {
				t.Fatalf("blank/nil plugin Metadata[auth_kind] dropped raw apikey: kind=%q attr=%q meta=%v", auths[0].AuthKind(), auths[0].Attributes["auth_kind"], auths[0].Metadata)
			}
		})
	}

	t.Run("codex plugin omitting use_siwc and auth_kind preserves raw auth_kind deterministically", func(t *testing.T) {
		parser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{{ID: "codex.json", Provider: "codex", Metadata: map[string]any{"type": "codex", "access_token": "tok"}}}, true, nil
			},
		}
		raw := []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":true,"access_token":"tok"}`)
		for range 20 {
			auths, errSynth := SynthesizeAuthFile(&SynthesisContext{
				Config:           &config.Config{},
				Now:              time.Now().UTC(),
				PluginAuthParser: parser,
			}, "/auths/codex.json", raw)
			if errSynth != nil || len(auths) != 1 {
				t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynth)
			}
			if auths[0].AuthKind() != coreauth.AuthKindOAuth {
				t.Fatalf("AuthKind() with use_siwc=true = %q, want oauth", auths[0].AuthKind())
			}
			if got, _ := auths[0].Metadata["auth_kind"].(string); got != coreauth.AuthKindAPIKey {
				t.Fatalf("underlying raw Metadata[auth_kind] lost under SIWC: got %q, want apikey", got)
			}
		}
	})

	t.Run("codex plugin returning auth_kind=apikey only in Attributes preserves underlying apikey when SIWC turned off", func(t *testing.T) {
		parser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{{
					ID:         "codex.json",
					Provider:   "codex",
					Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
					Metadata:   map[string]any{"type": "codex", "access_token": "static"},
				}}, true, nil
			},
		}
		raw := []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":true,"access_token":"static"}`)
		auths, errSynth := SynthesizeAuthFile(&SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: parser,
		}, "/auths/codex.json", raw)
		if errSynth != nil || len(auths) != 1 {
			t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(auths), errSynth)
		}
		if auths[0].AuthKind() != coreauth.AuthKindOAuth {
			t.Fatalf("AuthKind() with SIWC = %q, want oauth", auths[0].AuthKind())
		}
		auths[0].Metadata["use_siwc"] = false
		delete(auths[0].Attributes, "auth_kind")
		if got := auths[0].AuthKind(); got != coreauth.AuthKindAPIKey {
			t.Fatalf("AuthKind() after turning off SIWC = %q, want apikey (meta=%v)", got, auths[0].Metadata)
		}
	})

	t.Run("explicit file auth_kind=oauth wins over plugin Attributes[api_key] and Attributes[use_siwc]=false wins over file true", func(t *testing.T) {
		oauthParser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{{
					ID:         "acme-oauth.json",
					Provider:   "acme",
					Attributes: map[string]string{"api_key": "sk-minted"},
					Metadata:   map[string]any{"type": "acme", "refresh_token": "rt-1"},
				}}, true, nil
			},
		}
		auths, errSynth := SynthesizeAuthFile(&SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: oauthParser,
		}, "/auths/acme-oauth.json", []byte(`{"type":"acme","auth_kind":"oauth"}`))
		if errSynth != nil || len(auths) != 1 || auths[0].AuthKind() != coreauth.AuthKindOAuth {
			t.Fatalf("explicit file auth_kind=oauth lost: count=%d err=%v kind=%v", len(auths), errSynth, auths)
		}

		siwcFalseParser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{{
					ID:         "codex-siwc-false.json",
					Provider:   "codex",
					Attributes: map[string]string{"use_siwc": "false"},
					Metadata:   map[string]any{"type": "codex", "access_token": "static"},
				}}, true, nil
			},
		}
		codexAuths, errCodex := SynthesizeAuthFile(&SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: siwcFalseParser,
		}, "/auths/codex-siwc-false.json", []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":true}`))
		if errCodex != nil || len(codexAuths) != 1 || coreauth.IsCodexUseSIWC(codexAuths[0]) || codexAuths[0].AuthKind() != coreauth.AuthKindAPIKey {
			t.Fatalf("Attributes[use_siwc]=false overridden by raw file true: count=%d err=%v siwc=%t kind=%q", len(codexAuths), errCodex, coreauth.IsCodexUseSIWC(codexAuths[0]), codexAuths[0].AuthKind())
		}

		setupParser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{{
					ID:         "acme-setup.json",
					Provider:   "acme",
					Attributes: map[string]string{"auth_kind": "setup_token"},
					Metadata:   map[string]any{"type": "acme", "access_token": "tok-1"},
				}}, true, nil
			},
		}
		setupAuths, errSetup := SynthesizeAuthFile(&SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: setupParser,
		}, "/auths/acme-setup.json", []byte(`{"type":"acme","auth_kind":"apikey"}`))
		if errSetup != nil || len(setupAuths) != 1 || setupAuths[0].AuthKind() != coreauth.AuthKindAPIKey || setupAuths[0].Attributes["auth_kind"] != "setup_token" {
			t.Fatalf("custom setup_token blocked file auth_kind=apikey: count=%d err=%v kind=%q attr=%q", len(setupAuths), errSetup, setupAuths[0].AuthKind(), setupAuths[0].Attributes["auth_kind"])
		}

		attrOnlyParser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{{
					ID:         "acme-attr-save.json",
					Provider:   "acme",
					Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
					Metadata:   map[string]any{"type": "acme"},
				}}, true, nil
			},
		}
		attrAuths, errAttr := SynthesizeAuthFile(&SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: attrOnlyParser,
		}, "/auths/acme-attr-save.json", []byte(`{"type":"acme","auth_kind":"apikey"}`))
		if errAttr != nil || len(attrAuths) != 1 {
			t.Fatalf("SynthesizeAuthFile(attr-only apikey) failed: count=%d err=%v", len(attrAuths), errAttr)
		}
		if gotMeta, _ := attrAuths[0].Metadata["auth_kind"].(string); gotMeta != "apikey" {
			t.Fatalf("raw file auth_kind dropped from Metadata for Home export: got %q, want apikey", gotMeta)
		}

		multiCodexParser := multiAuthParser{
			t: t,
			parseAuths: func(context.Context, pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				return []*coreauth.Auth{
					{ID: "codex-multi#0", Provider: "codex", Metadata: map[string]any{"type": "codex", "access_token": "tok-0"}},
					{ID: "codex-multi#1", Provider: "codex", Metadata: map[string]any{"type": "codex", "access_token": "tok-1"}},
				}, true, nil
			},
		}
		multiCodexAuths, errMultiCodex := SynthesizeAuthFile(&SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: multiCodexParser,
		}, "/auths/codex-multi.json", []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":true}`))
		if errMultiCodex != nil || len(multiCodexAuths) != 2 {
			t.Fatalf("SynthesizeAuthFile(multi codex SIWC): count=%d err=%v", len(multiCodexAuths), errMultiCodex)
		}
		for i, a := range multiCodexAuths {
			if !coreauth.IsCodexUseSIWC(a) || a.AuthKind() != coreauth.AuthKindOAuth {
				t.Fatalf("multi codex[%d] did not inherit file use_siwc=true: siwc=%t kind=%q", i, coreauth.IsCodexUseSIWC(a), a.AuthKind())
			}
		}
	})
}

func TestGeminiOAuthFileUsesPluginAndKeepsAliasDefaults(t *testing.T) {
	for _, kind := range []string{"gemini", "gemini-cli"} {
		t.Run(kind, func(t *testing.T) {
			body := []byte(`{"type":"` + kind + `","model-aliases":[{"name":"actual","alias":"public"}]}`)
			if auths, err := SynthesizeAuthFile(&SynthesisContext{}, "file.json", body); err != nil || len(auths) != 0 {
				t.Fatalf("created a credential without a required plugin: count=%d err=%v", len(auths), err)
			}
			parser := multiAuthParser{t: t, parseAuths: func(_ context.Context, req pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
				if req.Provider != "gemini-cli" {
					t.Fatalf("plugin provider = %q", req.Provider)
				}
				return []*coreauth.Auth{{ID: "plugin", Provider: req.Provider, Attributes: map[string]string{"model_aliases": `[{"name":"default","alias":"public"}]`}}}, true, nil
			}}
			auths, err := SynthesizeAuthFile(&SynthesisContext{PluginAuthParser: parser}, "file.json", body)
			if err != nil || len(auths) != 1 {
				t.Fatalf("count=%d err=%v", len(auths), err)
			}
			attrs := auths[0].Attributes
			local, defaults := sdk.OAuthModelAliasesFromAttributes(attrs), sdk.PluginOAuthModelAliasesFromAttributes(attrs)
			if len(local) != 1 || local[0].Name != "actual" || len(defaults) != 1 || defaults[0].Name != "default" {
				t.Fatal("credential alias did not override the preserved plugin default")
			}
		})
	}
}
