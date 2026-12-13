package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
)

type pluginAPIKeyImportParser struct{}

func (pluginAPIKeyImportParser) ParseAuth(_ context.Context, _ pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	return &coreauth.Auth{
		Provider:   "acme",
		Attributes: map[string]string{"api_key": "sk-imported-plugin-key"},
		Metadata:   map[string]any{"type": "acme"},
	}, true, nil
}

type builtInProviderPluginParser struct {
	provider string
}

func (p builtInProviderPluginParser) ParseAuth(_ context.Context, _ pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	return &coreauth.Auth{
		Provider: p.provider,
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindOAuth,
		},
		Metadata: map[string]any{
			"type":         p.provider,
			"auth_kind":    "apikey",
			"access_token": "plugin-oauth-tok",
		},
	}, true, nil
}

func TestRecordToAuthReconcilesLegacyNativeAPIKeyAuthKind(t *testing.T) {
	const uuid = "22222222-2222-4222-8222-222222222222"

	makeRecord := func(auth *coreauth.Auth) *AuthRecord {
		t.Helper()
		auth.ID = uuid
		auth.Index = uuid
		raw, errMarshal := json.Marshal(auth)
		if errMarshal != nil {
			t.Fatalf("json.Marshal() error = %v", errMarshal)
		}
		return &AuthRecord{
			UUID:     uuid,
			ID:       uuid,
			Index:    uuid,
			Provider: auth.Provider,
			AuthJSON: raw,
		}
	}

	t.Run("heals legacy native kimi apikey clobbered to oauth", func(t *testing.T) {
		rec := makeRecord(&coreauth.Auth{
			Provider: "kimi",
			Attributes: map[string]string{
				"auth_kind": coreauth.AuthKindOAuth,
				"path":      "/auths/kimi-static.json",
				"source":    "/auths/kimi-static.json",
			},
			Metadata: map[string]any{
				"type":         "kimi",
				"auth_kind":    "apikey",
				"access_token": "static-token",
				"proxy-url":    "http://legacy-oauth.invalid",
			},
		})
		auth, errRec := RecordToAuth(rec)
		if errRec != nil {
			t.Fatalf("RecordToAuth() error = %v", errRec)
		}
		if auth.ProxyURL != "" {
			t.Fatal("restored OAuth routing metadata on a legacy API key")
		}
		if got := auth.Attributes["auth_kind"]; got != coreauth.AuthKindAPIKey {
			t.Fatalf("Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindAPIKey)
		}
		if got := auth.AuthKind(); got != coreauth.AuthKindAPIKey {
			t.Fatalf("AuthKind() = %q, want %q", got, coreauth.AuthKindAPIKey)
		}
	})

	t.Run("heals legacy native kimi apikey and clears OAuth refresh dispatch block without losing real errors or disabled state", func(t *testing.T) {
		blockedRec := makeRecord(&coreauth.Auth{
			Provider:              "kimi",
			Status:                coreauth.StatusError,
			Unavailable:           true,
			RuntimeRefreshBlocked: true,
			NextRefreshAfter:      time.Now().UTC().Add(time.Hour),
			LastError:             &coreauth.Error{Code: "refresh_temporarily_unavailable", Message: "oauth refresh failed"},
			LastRefreshError:      &coreauth.Error{Code: "refresh_temporarily_unavailable", Message: "oauth refresh failed"},
			Attributes: map[string]string{
				"auth_kind": coreauth.AuthKindOAuth,
				"path":      "/auths/kimi-blocked.json",
				"source":    "/auths/kimi-blocked.json",
			},
			Metadata: map[string]any{
				"type":         "kimi",
				"auth_kind":    "apikey",
				"access_token": "static-token",
			},
		})
		healed, errRec := RecordToAuth(blockedRec)
		if errRec != nil {
			t.Fatalf("RecordToAuth() error = %v", errRec)
		}
		if coreauth.RefreshBlocksDispatch(healed) || healed.Unavailable || healed.RuntimeRefreshBlocked {
			t.Fatalf("healed legacy apikey still refresh-blocked: unavailable=%t runtimeBlocked=%t lastErr=%+v", healed.Unavailable, healed.RuntimeRefreshBlocked, healed.LastError)
		}

		disabledRec := makeRecord(&coreauth.Auth{
			Provider:              "kimi",
			Status:                coreauth.StatusDisabled,
			Disabled:              true,
			Unavailable:           true,
			RuntimeRefreshBlocked: true,
			LastError:             &coreauth.Error{Code: "refresh_temporarily_unavailable", Message: "oauth refresh failed"},
			Attributes: map[string]string{
				"auth_kind": coreauth.AuthKindOAuth,
				"path":      "/auths/kimi-disabled.json",
				"source":    "/auths/kimi-disabled.json",
			},
			Metadata: map[string]any{
				"type":         "kimi",
				"auth_kind":    "apikey",
				"access_token": "static-token",
			},
		})
		disabledHealed, errDis := RecordToAuth(disabledRec)
		if errDis != nil {
			t.Fatalf("RecordToAuth(disabled) error = %v", errDis)
		}
		if !disabledHealed.Disabled || disabledHealed.Status != coreauth.StatusDisabled {
			t.Fatalf("manual disabled state lost during legacy heal: disabled=%t status=%v", disabledHealed.Disabled, disabledHealed.Status)
		}
	})

	t.Run("ImportLocalState uses configured PluginAuthParser for auth files", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := dir + "/config.yaml"
		authDir := dir + "/auths"
		if errMk := os.MkdirAll(authDir, 0o700); errMk != nil {
			t.Fatalf("MkdirAll() error = %v", errMk)
		}
		writeFile(t, cfgPath, "auth-dir: "+authDir+"\n")
		writeFile(t, authDir+"/acme.json", `{"type":"acme"}`)
		repo := NewRepository(openImportTestSQLite(t))
		_, errImport := ImportLocalState(context.Background(), ImportOptions{
			ConfigPath:       cfgPath,
			AuthDir:          authDir,
			Repository:       repo,
			PluginAuthParser: pluginAPIKeyImportParser{},
		})
		if errImport != nil {
			t.Fatalf("ImportLocalState() error = %v", errImport)
		}
		auths, errList := repo.ListAuths(context.Background())
		if errList != nil || len(auths) != 1 {
			t.Fatalf("ListAuths() count=%d err=%v", len(auths), errList)
		}
		if got := auths[0].AuthKind(); got != coreauth.AuthKindAPIKey {
			t.Fatalf("imported plugin auth kind = %q, want %q", got, coreauth.AuthKindAPIKey)
		}
	})

	t.Run("preserves intentional plugin oauth override", func(t *testing.T) {
		rec := makeRecord(&coreauth.Auth{
			Provider: "acme",
			Attributes: map[string]string{
				"auth_kind": coreauth.AuthKindOAuth,
				"path":      "/auths/acme.json",
				"source":    "/auths/acme.json",
			},
			Metadata: map[string]any{
				"type":         "acme",
				"auth_kind":    "apikey",
				"access_token": "plugin-token",
			},
		})
		auth, errRec := RecordToAuth(rec)
		if errRec != nil {
			t.Fatalf("RecordToAuth() error = %v", errRec)
		}
		if got := auth.Attributes["auth_kind"]; got != coreauth.AuthKindOAuth {
			t.Fatalf("plugin Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindOAuth)
		}
	})

	t.Run("preserves intentional plugin oauth override even for built-in provider name across DB round-trip", func(t *testing.T) {
		synthAuths, errSynth := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
			Config:           &config.Config{},
			Now:              time.Now().UTC(),
			PluginAuthParser: builtInProviderPluginParser{provider: "kimi"},
		}, "/auths/kimi-plugin.json", []byte(`{"type":"kimi","auth_kind":"apikey"}`))
		if errSynth != nil || len(synthAuths) != 1 {
			t.Fatalf("SynthesizeAuthFile() count=%d err=%v", len(synthAuths), errSynth)
		}
		rec := makeRecord(synthAuths[0])
		loaded, errRec := RecordToAuth(rec)
		if errRec != nil {
			t.Fatalf("RecordToAuth() error = %v", errRec)
		}
		if got := loaded.Attributes["auth_kind"]; got != coreauth.AuthKindOAuth {
			t.Fatalf("plugin built-in provider Attributes[auth_kind] after DB round-trip = %q, want %q", got, coreauth.AuthKindOAuth)
		}
		qLoaded, errQuota := quotaAuthFromRecord(rec)
		if errQuota != nil {
			t.Fatalf("quotaAuthFromRecord() error = %v", errQuota)
		}
		if got := quotaCredentialType(qLoaded); got != "oauth" {
			t.Fatalf("plugin built-in provider quotaCredentialType = %q, want oauth", got)
		}
	})

	t.Run("preserves codex use_siwc oauth classification", func(t *testing.T) {
		rec := makeRecord(&coreauth.Auth{
			Provider: "codex",
			Attributes: map[string]string{
				"auth_kind": coreauth.AuthKindOAuth,
				"path":      "/auths/codex-siwc.json",
				"source":    "/auths/codex-siwc.json",
			},
			Metadata: map[string]any{
				"type":         "codex",
				"auth_kind":    "apikey",
				"use_siwc":     true,
				"access_token": "outer-token",
			},
		})
		auth, errRec := RecordToAuth(rec)
		if errRec != nil {
			t.Fatalf("RecordToAuth() error = %v", errRec)
		}
		if got := auth.Attributes["auth_kind"]; got != coreauth.AuthKindOAuth {
			t.Fatalf("codex SIWC Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindOAuth)
		}
		if got := auth.AuthKind(); got != coreauth.AuthKindOAuth {
			t.Fatalf("codex SIWC AuthKind() = %q, want %q", got, coreauth.AuthKindOAuth)
		}
	})

	t.Run("quotaAuthFromRecord and quotaCredentialType heal legacy kimi apikey and honor codex SIWC only for codex", func(t *testing.T) {
		legacyRec := makeRecord(&coreauth.Auth{
			Provider: "kimi",
			Attributes: map[string]string{
				"auth_kind": coreauth.AuthKindOAuth,
				"path":      "/auths/kimi-static.json",
				"source":    "/auths/kimi-static.json",
			},
			Metadata: map[string]any{
				"type":         "kimi",
				"auth_kind":    "apikey",
				"access_token": "static-token",
			},
		})
		qAuth, errQuota := quotaAuthFromRecord(legacyRec)
		if errQuota != nil {
			t.Fatalf("quotaAuthFromRecord(legacy) error = %v", errQuota)
		}
		if got := quotaCredentialType(qAuth); got != "provider_api_key" {
			t.Fatalf("quotaCredentialType(legacy kimi apikey) = %q, want provider_api_key", got)
		}

		codexSIWCRec := makeRecord(&coreauth.Auth{
			Provider: "codex",
			Attributes: map[string]string{
				"auth_kind": coreauth.AuthKindAPIKey,
			},
			Metadata: map[string]any{
				"type":      "codex",
				"auth_kind": "apikey",
				"use_siwc":  true,
			},
		})
		codexQuotaAuth, errCodex := quotaAuthFromRecord(codexSIWCRec)
		if errCodex != nil {
			t.Fatalf("quotaAuthFromRecord(codex SIWC) error = %v", errCodex)
		}
		if got := quotaCredentialType(codexQuotaAuth); got != "oauth" {
			t.Fatalf("quotaCredentialType(codex SIWC) = %q, want oauth", got)
		}

		nonCodexSIWCRec := makeRecord(&coreauth.Auth{
			Provider: "kimi",
			Attributes: map[string]string{
				"auth_kind": coreauth.AuthKindAPIKey,
			},
			Metadata: map[string]any{
				"type":      "kimi",
				"auth_kind": "apikey",
				"use_siwc":  true,
			},
		})
		nonCodexQuotaAuth, errNonCodex := quotaAuthFromRecord(nonCodexSIWCRec)
		if errNonCodex != nil {
			t.Fatalf("quotaAuthFromRecord(non-codex SIWC) error = %v", errNonCodex)
		}
		if got := quotaCredentialType(nonCodexQuotaAuth); got != "provider_api_key" {
			t.Fatalf("quotaCredentialType(non-codex use_siwc apikey) = %q, want provider_api_key", got)
		}
	})

	t.Run("ImportLocalState rejects multi-auth plugin file in cluster mode without modifying DB", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := dir + "/config.yaml"
		authDir := dir + "/auths"
		if errMk := os.MkdirAll(authDir, 0o700); errMk != nil {
			t.Fatalf("MkdirAll() error = %v", errMk)
		}
		const existingUUID = "88888888-9999-4aaa-8bbb-cccccccccccc"
		writeFile(t, cfgPath, "auth-dir: "+authDir+"\n")
		writeFile(t, authDir+"/acme-multi.json", `{"type":"acme","uuid":"`+existingUUID+`"}`)
		repo := NewRepository(openImportTestSQLite(t))
		if _, errSeed := repo.UpsertAuth(context.Background(), &coreauth.Auth{
			ID:         existingUUID,
			Index:      existingUUID,
			Provider:   "kimi",
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "path": "/other/kimi.json", "source": "/other/kimi.json"},
			Metadata:   map[string]any{"type": "kimi", "uuid": existingUUID, "auth_kind": "apikey"},
		}, "upsert"); errSeed != nil {
			t.Fatalf("UpsertAuth(existing) error = %v", errSeed)
		}
		_, errImport := ImportLocalState(context.Background(), ImportOptions{
			ConfigPath:       cfgPath,
			AuthDir:          authDir,
			Repository:       repo,
			PluginAuthParser: multiPluginAPIKeyImportParser{},
		})
		if errImport == nil {
			t.Fatal("ImportLocalState(multi-auth plugin) = nil, want explicit error in cluster mode")
		}
		auths, errList := repo.ListAuths(context.Background())
		if errList != nil || len(auths) != 1 || auths[0].ID != existingUUID {
			t.Fatalf("existing auth altered after rejected multi-auth import: count=%d err=%v auths=%+v", len(auths), errList, auths)
		}
	})

	t.Run("ImportLocalState invokes PluginAuthParserFactory when plugins are enabled and cleans up", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := dir + "/config.yaml"
		authDir := filepath.Join(dir, "auths")
		if errMk := os.MkdirAll(authDir, 0o700); errMk != nil {
			t.Fatalf("MkdirAll() error = %v", errMk)
		}
		writeFile(t, cfgPath, "auth-dir: "+authDir+"\nplugins:\n  enabled: true\n")
		writeFile(t, authDir+"/acme.json", `{"type":"acme"}`)
		repo := NewRepository(openImportTestSQLite(t))
		factoryCalled := false
		cleanupCalled := false
		_, errImport := ImportLocalState(context.Background(), ImportOptions{
			ConfigPath: cfgPath,
			AuthDir:    authDir,
			Repository: repo,
			PluginAuthParserFactory: func(_ context.Context, cfg *config.Config, gotAuthDir string) (synthesizer.PluginAuthParser, func()) {
				factoryCalled = true
				if cfg == nil || !cfg.Plugins.Enabled || gotAuthDir != authDir {
					t.Errorf("plugin parser factory enabled=%t authDir=%q, want true and %q", cfg != nil && cfg.Plugins.Enabled, gotAuthDir, authDir)
				}
				return pluginAPIKeyImportParser{}, func() {
					cleanupCalled = true
				}
			},
		})
		if errImport != nil {
			t.Fatalf("ImportLocalState(factory) error = %v", errImport)
		}
		if !factoryCalled || !cleanupCalled {
			t.Fatalf("factoryCalled=%t cleanupCalled=%t, want true/true", factoryCalled, cleanupCalled)
		}
		auths, errList := repo.ListAuths(context.Background())
		if errList != nil || len(auths) != 1 || auths[0].AuthKind() != coreauth.AuthKindAPIKey {
			t.Fatalf("ListAuths() = %+v err=%v, want 1 apikey auth", auths, errList)
		}
	})
}

type multiPluginAPIKeyImportParser struct{}

func (multiPluginAPIKeyImportParser) ParseAuth(context.Context, pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	return nil, false, nil
}

func (multiPluginAPIKeyImportParser) ParseAuths(_ context.Context, req pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
	if req.Provider != "acme" {
		return nil, false, nil
	}
	return []*coreauth.Auth{
		{
			ID:         "acme-multi.json#a",
			Provider:   "acme",
			Label:      "acct-a",
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "api_key": "sk-a"},
			Metadata:   map[string]any{"type": "acme", "account": "a"},
		},
		{
			ID:         "acme-multi.json#b",
			Provider:   "acme",
			Label:      "acct-b",
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "api_key": "sk-b"},
			Metadata:   map[string]any{"type": "acme", "account": "b"},
		},
	}, true, nil
}

func TestFinalizeRefreshLeaseDiscardsStaleOAuthRefreshAfterSwitchToAPIKey(t *testing.T) {
	cases := []struct {
		name       string
		refreshed  func(*coreauth.Auth) *coreauth.Auth
		errRefresh error
	}{
		{
			name: "stale oauth refresh success does not overwrite token",
			refreshed: func(leased *coreauth.Auth) *coreauth.Auth {
				next := leased.Clone()
				next.Metadata["access_token"] = "stale-rotated-oauth-token"
				return next
			},
			errRefresh: nil,
		},
		{
			name: "stale oauth refresh failure does not disable or record refresh error",
			refreshed: func(leased *coreauth.Auth) *coreauth.Auth {
				next := leased.Clone()
				next.Disabled = true
				next.Unavailable = true
				next.Status = coreauth.StatusDisabled
				next.LastError = &coreauth.Error{Code: "authentication_error", Message: "invalid_grant", HTTPStatus: 401}
				next.LastRefreshError = next.LastError
				return next
			},
			errRefresh: &coreauth.Error{Code: "authentication_error", Message: "invalid_grant", HTTPStatus: 401},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := NewRepository(openImportTestSQLite(t))
			ctx := context.Background()
			now := time.Now().UTC()
			const (
				authUUID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
				leaseID  = "lease-in-flight"
			)

			beforeClaim := &coreauth.Auth{
				ID:       authUUID,
				Index:    authUUID,
				Provider: "kimi",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"auth_kind": coreauth.AuthKindOAuth,
					"path":      "/auths/kimi.json",
					"source":    "/auths/kimi.json",
				},
				Metadata: map[string]any{
					"type":          "kimi",
					"access_token":  "unchanged-static-token",
					"refresh_token": "old-rt",
				},
			}
			leased := beforeClaim.Clone()
			leased.Attributes[refreshLeaseAttribute] = leaseID
			leased.NextRefreshAfter = now.Add(refreshLeaseDuration)

			switched := leased.Clone()
			switched.Attributes["auth_kind"] = coreauth.AuthKindAPIKey
			switched.Metadata["auth_kind"] = coreauth.AuthKindAPIKey
			if _, errUpsert := repo.UpsertAuth(ctx, switched, "upsert"); errUpsert != nil {
				t.Fatalf("UpsertAuth() error = %v", errUpsert)
			}

			ctrl := &RefreshController{repo: repo}
			finalized, finalizedLease, superseded, disabledTarget, errFinalize := ctrl.finalizeRefreshLease(
				ctx, authUUID, leaseID, leased, beforeClaim, tc.refreshed(leased), tc.errRefresh,
			)
			if errFinalize != nil {
				t.Fatalf("finalizeRefreshLease() error = %v", errFinalize)
			}
			if !finalizedLease || !superseded || disabledTarget {
				t.Fatalf("finalizeRefreshLease() = (lease=%t superseded=%t disabled=%t), want (true, true, false)", finalizedLease, superseded, disabledTarget)
			}
			if finalized == nil || finalized.AuthKind() != coreauth.AuthKindAPIKey {
				t.Fatalf("finalized AuthKind() = %v, want apikey", finalized)
			}
			if tok, _ := finalized.Metadata["access_token"].(string); tok != "unchanged-static-token" {
				t.Fatalf("finalized access_token = %q, want unchanged-static-token", tok)
			}
			if finalized.Disabled || finalized.Status == coreauth.StatusDisabled || finalized.LastRefreshError != nil {
				t.Fatalf("finalized unexpectedly disabled/errored: disabled=%t status=%v err=%v", finalized.Disabled, finalized.Status, finalized.LastRefreshError)
			}
			if !finalized.NextRefreshAfter.IsZero() {
				t.Fatalf("finalized NextRefreshAfter = %v, want zero", finalized.NextRefreshAfter)
			}
		})
	}
}

type failingPluginImportParser struct{}

func (failingPluginImportParser) ParseAuth(context.Context, pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	return nil, true, errors.New("plugin parse failure")
}

func TestImportLocalStatePluginErrorFailsWithoutNativeFallback(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	authDir := dir + "/auths"
	if errMk := os.MkdirAll(authDir, 0o700); errMk != nil {
		t.Fatalf("MkdirAll() error = %v", errMk)
	}
	writeFile(t, cfgPath, "auth-dir: "+authDir+"\n")
	writeFile(t, authDir+"/acme.json", `{"type":"acme","access_token":"tok"}`)
	repo := NewRepository(openImportTestSQLite(t))

	_, errImport := ImportLocalState(context.Background(), ImportOptions{
		ConfigPath:       cfgPath,
		AuthDir:          authDir,
		Repository:       repo,
		PluginAuthParser: failingPluginImportParser{},
	})
	if errImport == nil {
		t.Fatal("ImportLocalState(plugin parse error) = nil, want error without native oauth fallback")
	}
	auths, errList := repo.ListAuths(context.Background())
	if errList != nil || len(auths) != 0 {
		t.Fatalf("ListAuths() = %d err=%v, want 0", len(auths), errList)
	}
}

func TestListAuthIndexAndMinimalAuthPreserveCodexSIWC(t *testing.T) {
	repo := NewRepository(openImportTestSQLite(t))
	ctx := context.Background()
	const id = "99999999-aaaa-4bbb-8ccc-dddddddddddd"

	codexSIWC := &coreauth.Auth{
		ID:       id,
		Index:    id,
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindAPIKey,
			"path":      "/auths/codex-siwc.json",
			"source":    "/auths/codex-siwc.json",
		},
		Metadata: map[string]any{
			"type":         "codex",
			"auth_kind":    "apikey",
			"use_siwc":     true,
			"access_token": "outer-tok",
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, codexSIWC, "upsert"); errUpsert != nil {
		t.Fatalf("UpsertAuth() error = %v", errUpsert)
	}

	indices, errIdx := repo.ListAuthIndex(ctx)
	if errIdx != nil || len(indices) != 1 {
		t.Fatalf("ListAuthIndex() len=%d err=%v", len(indices), errIdx)
	}
	minimal := authFromIndex(indices[0])
	if got := minimal.AuthKind(); got != coreauth.AuthKindOAuth {
		t.Fatalf("ListAuthIndex -> authFromIndex AuthKind() = %q, want %q", got, coreauth.AuthKindOAuth)
	}

	incIdx := authIndexFromRecord(nil, codexSIWC)
	incMinimal := authFromIndex(incIdx)
	if got := incMinimal.AuthKind(); got != coreauth.AuthKindOAuth {
		t.Fatalf("authIndexFromRecord -> authFromIndex AuthKind() = %q, want %q", got, coreauth.AuthKindOAuth)
	}

	// Custom plugin Attributes[auth_kind]=setup_token with Metadata[auth_kind]=apikey must keep AuthKind()==apikey in minimal index.
	pluginCustom := &coreauth.Auth{
		ID:       "aaaaaaaa-1111-4222-8333-444444444444",
		Index:    "aaaaaaaa-1111-4222-8333-444444444444",
		Provider: "acme",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": "setup_token",
			"path":      "/auths/acme.json",
			"source":    "/auths/acme.json",
		},
		Metadata: map[string]any{
			"type":         "acme",
			"auth_kind":    "apikey",
			"access_token": "sk-plugin",
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, pluginCustom, "upsert"); errUpsert != nil {
		t.Fatalf("UpsertAuth(pluginCustom) error = %v", errUpsert)
	}
	incPlugin := authFromIndex(authIndexFromRecord(nil, pluginCustom))
	if got := incPlugin.AuthKind(); got != coreauth.AuthKindAPIKey {
		t.Fatalf("minimal plugin auth AuthKind() = %q, want %q (attrs=%v meta=%v)", got, coreauth.AuthKindAPIKey, incPlugin.Attributes, incPlugin.Metadata)
	}
	if got := incPlugin.Attributes["auth_kind"]; got != "setup_token" {
		t.Fatalf("minimal plugin auth lost custom Attributes[auth_kind] = %q, want setup_token", got)
	}
}

type rawKeyPluginImportParser struct{}

func (rawKeyPluginImportParser) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	if req.Provider != "acme" {
		return nil, false, nil
	}
	var payload map[string]any
	if errUnmarshal := json.Unmarshal(req.RawJSON, &payload); errUnmarshal != nil {
		return nil, true, errUnmarshal
	}
	key, _ := payload["key"].(string)
	if key == "" {
		return nil, true, errors.New("missing key field")
	}
	return &coreauth.Auth{
		Provider:   "acme",
		Attributes: map[string]string{"api_key": key},
		Metadata:   map[string]any{"type": "acme"},
	}, true, nil
}

func TestImportExportReimportPluginPreservesRawFieldsAndAuthKind(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.yaml"
	authDir := dir + "/auths"
	if errMk := os.MkdirAll(authDir, 0o700); errMk != nil {
		t.Fatalf("MkdirAll() error = %v", errMk)
	}
	writeFile(t, cfgPath, "auth-dir: "+authDir+"\n")
	writeFile(t, authDir+"/acme-key.json", `{"type":"acme","key":"sk-raw-secret-roundtrip"}`)

	repo1 := NewRepository(openImportTestSQLite(t))
	if _, errImp := ImportLocalState(context.Background(), ImportOptions{
		ConfigPath:       cfgPath,
		AuthDir:          authDir,
		Repository:       repo1,
		PluginAuthParser: rawKeyPluginImportParser{},
	}); errImp != nil {
		t.Fatalf("ImportLocalState(1) error = %v", errImp)
	}

	exportDir := t.TempDir()
	if _, errExp := ExportLocalState(context.Background(), ExportOptions{
		OutputDir:   exportDir,
		AuthDirName: "auths",
		Repository:  repo1,
	}); errExp != nil {
		t.Fatalf("ExportLocalState() error = %v", errExp)
	}

	repo2 := NewRepository(openImportTestSQLite(t))
	if _, errImp2 := ImportLocalState(context.Background(), ImportOptions{
		ConfigPath:       exportDir + "/config.yaml",
		AuthDir:          exportDir + "/auths",
		Repository:       repo2,
		PluginAuthParser: rawKeyPluginImportParser{},
	}); errImp2 != nil {
		t.Fatalf("ImportLocalState(reimport after export) error = %v (raw key field lost on export)", errImp2)
	}
	reimported, errList := repo2.ListAuths(context.Background())
	if errList != nil || len(reimported) != 1 || reimported[0].Attributes["api_key"] != "sk-raw-secret-roundtrip" {
		t.Fatalf("reimported plugin auth = %+v err=%v", reimported, errList)
	}
}

func TestPluginAuthWithCompatNameIsNotOpenAICompatConfigAuth(t *testing.T) {
	pluginCompat := &coreauth.Auth{
		ID:       "12345678-1234-4123-8123-1234567890ab",
		Provider: "acme",
		Attributes: map[string]string{
			coreauth.AttributePluginAuth: "true",
			"auth_kind":                  coreauth.AuthKindAPIKey,
			"compat_name":                "acme-compat",
			"api_key":                    "sk-plugin-compat",
			"base_url":                   "https://acme.example/v1",
			"path":                       "/auths/acme.json",
			"source":                     "/auths/acme.json",
		},
		Metadata: map[string]any{"type": "acme", "auth_kind": "apikey"},
	}
	if got := CredentialConfigKey(pluginCompat); got != "" {
		t.Fatalf("plugin file matched config key %q", got)
	}

	pluginCompat.Attributes["source"] = "config:legacy"
	if got := CredentialConfigKey(pluginCompat); got != "" {
		t.Fatalf("exported a plugin-owned credential under config key %q", got)
	}

	pluginSetupAttrKey := &coreauth.Auth{
		ID:       "codex-plugin-setup-attr-key",
		Provider: "codex",
		Attributes: map[string]string{
			"auth_kind": "setup_token",
			"api_key":   "sk-plugin-key",
		},
		Metadata: map[string]any{"type": "codex"},
	}
	if got := quotaCredentialType(pluginSetupAttrKey); got != "provider_api_key" {
		t.Fatalf("quotaCredentialType(setup_token + Attributes[api_key] + Metadata[type]) = %q, want provider_api_key", got)
	}
}
