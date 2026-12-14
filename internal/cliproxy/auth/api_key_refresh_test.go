package auth

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

type apiKeyCountingRoundTripper struct {
	calls *atomic.Int32
}

func (rt apiKeyCountingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	return nil, errors.New("unexpected upstream OAuth refresh request")
}

type apiKeyCountingRTProvider struct {
	rt http.RoundTripper
}

func (p apiKeyCountingRTProvider) RoundTripperFor(*Auth) http.RoundTripper {
	return p.rt
}

func TestAPIKeyCredentialSkipsBuiltInAndScheduledRefresh(t *testing.T) {
	now := time.Now().UTC()
	manager := NewManager(nil, nil, nil)
	apiKeyAuth := &Auth{
		ID:         "kimi-static.json",
		Provider:   "kimi",
		Status:     StatusActive,
		Attributes: map[string]string{"auth_kind": AuthKindAPIKey},
		Metadata: map[string]any{
			"type":          "kimi",
			"auth_kind":     "apikey",
			"access_token":  "static-token",
			"refresh_token": "should-not-trigger-refresh",
			"expired":       now.Add(-time.Hour).Format(time.RFC3339),
		},
	}

	if reason := grants.BuiltInRefreshReason(apiKeyAuth.policyCredential()); reason != "api_key_credential" {
		t.Fatalf("BuiltInRefreshReason(apiKeyAuth) = %q, want %q", reason, "api_key_credential")
	}
	if manager.shouldRefresh(apiKeyAuth, now) {
		t.Fatal("manager.shouldRefresh() = true for apikey credential, want false")
	}
	if next, ok := manager.nextRefreshCheckAt(now, apiKeyAuth, time.Minute); ok || !next.IsZero() {
		t.Fatalf("nextRefreshCheckAt() = (%v, %t), want (zero, false)", next, ok)
	}
}

func TestAPIKeyCredentialNeverExecutesUpstreamOAuthExchange(t *testing.T) {
	var calls atomic.Int32
	rt := apiKeyCountingRoundTripper{calls: &calls}

	manager := NewManager(nil, nil, nil)
	manager.SetRoundTripperProvider(apiKeyCountingRTProvider{rt: rt})

	apiKeyAuth := &Auth{
		ID:         "copilot-static-key",
		Index:      "copilot-static-key",
		Provider:   "copilot",
		Status:     StatusActive,
		Attributes: map[string]string{"auth_kind": AuthKindAPIKey},
		Metadata: map[string]any{
			"type":          "copilot",
			"auth_kind":     "apikey",
			"access_token":  "static-token",
			"refresh_token": "ghu_should_never_exchange",
		},
	}
	if _, errReg := manager.Register(WithSkipPersist(context.Background()), apiKeyAuth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	if _, errRefresh := manager.RefreshNow(context.Background(), apiKeyAuth.ID); errRefresh == nil {
		t.Fatal("RefreshNow(apikey) succeeded, want unsupported refresh error")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("RefreshNow(apikey) executed %d upstream OAuth calls, want 0", got)
	}

	if _, errRefresh := manager.RefreshAuthCredential(context.Background(), apiKeyAuth.Clone()); errRefresh == nil {
		t.Fatal("RefreshAuthCredential(apikey) succeeded, want unsupported refresh error")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("RefreshAuthCredential(apikey) executed %d upstream OAuth calls, want 0", got)
	}

	if _, errDirect := refreshCredential(context.Background(), nil, apiKeyAuth.Clone(), rt); errDirect != nil {
		t.Fatalf("refreshCredential(apikey) error = %v, want nil no-op", errDirect)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("refreshCredential(apikey) executed %d upstream OAuth calls, want 0", got)
	}
}

func TestCodexUseSIWCOverridesAPIKeyClassification(t *testing.T) {
	siwcAuth := &Auth{
		ID:         "codex-siwc.json",
		Provider:   "codex",
		Status:     StatusActive,
		Attributes: map[string]string{"auth_kind": AuthKindAPIKey},
		Metadata: map[string]any{
			"type":          "codex",
			"auth_kind":     "apikey",
			"use_siwc":      true,
			"refresh_token": "siwc-refresh",
		},
	}
	if got := siwcAuth.AuthKind(); got != AuthKindOAuth {
		t.Fatalf("AuthKind() = %q, want %q", got, AuthKindOAuth)
	}
	if reason := grants.BuiltInRefreshReason(siwcAuth.policyCredential()); reason != "" {
		t.Fatalf("BuiltInRefreshReason(siwcAuth) = %q, want %q", reason, "")
	}

	nonCodexSIWC := &Auth{
		ID:         "kimi-use-siwc.json",
		Provider:   "kimi",
		Status:     StatusActive,
		Attributes: map[string]string{"auth_kind": AuthKindAPIKey},
		Metadata: map[string]any{
			"type":          "kimi",
			"auth_kind":     "apikey",
			"use_siwc":      true,
			"refresh_token": "stray-refresh",
		},
	}
	if IsCodexUseSIWC(nonCodexSIWC) {
		t.Fatal("IsCodexUseSIWC(kimi) = true, want false")
	}
	if got := nonCodexSIWC.AuthKind(); got != AuthKindAPIKey {
		t.Fatalf("non-Codex use_siwc AuthKind() = %q, want %q", got, AuthKindAPIKey)
	}
	if reason := grants.BuiltInRefreshReason(nonCodexSIWC.policyCredential()); reason != "api_key_credential" {
		t.Fatalf("BuiltInRefreshReason(nonCodexSIWC) = %q, want %q", reason, "api_key_credential")
	}
}

func TestFileCredentialsDoNotInheritConfiguredAliases(t *testing.T) {
	const endpoint = "https://shared.example/v1"
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		CodexKey:  []internalconfig.CodexKey{{APIKey: "configured", BaseURL: endpoint, Models: []internalconfig.CodexModel{{Name: "upstream", Alias: "public"}}}},
		ClaudeKey: []internalconfig.ClaudeKey{{APIKey: "configured", BaseURL: endpoint, Models: []internalconfig.ClaudeModel{{Name: "upstream", Alias: "public"}}}},
		XAIKey:    []internalconfig.XAIKey{{APIKey: "configured", BaseURL: endpoint, Models: []internalconfig.XAIModel{{Name: "upstream", Alias: "public"}}}},
		OpenAICompatibility: []internalconfig.OpenAICompatibility{{
			Name: "shared-compat", BaseURL: endpoint,
			Models: []internalconfig.OpenAICompatibilityModel{{Name: "upstream", Alias: "public"}},
		}},
	})
	for _, tc := range []struct {
		provider string
		fileName string
		path     string
		plugin   bool
	}{
		{provider: "codex", path: "/auths/codex.json"},
		{provider: "claude", fileName: "claude.json"},
		{provider: "xai", path: "/auths/xai.json"},
		{provider: "shared-compat", fileName: "compat.json"},
		{provider: "shared-compat", plugin: true},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			a := &Auth{
				ID: t.Name(), Provider: tc.provider, FileName: tc.fileName,
				Attributes: map[string]string{"auth_kind": AuthKindAPIKey, "base_url": endpoint, "path": tc.path},
			}
			if tc.provider == "shared-compat" {
				a.Attributes["compat_name"] = tc.provider
				a.Attributes["provider_key"] = tc.provider
			}
			if tc.plugin {
				a.Attributes[AttributePluginAuth] = "true"
			}
			if got := manager.ResolveExecutionModel(a, "public"); got != "public" {
				t.Fatalf("file credential resolved configured alias to %q", got)
			}
			a.Attributes["source"] = "config:" + tc.provider + "[0]"
			if got := manager.ResolveExecutionModel(a, "public"); got != "upstream" {
				t.Fatalf("configured credential resolved alias to %q, want upstream", got)
			}
		})
	}
}

type blockingHomePluginRefresher struct {
	started chan struct{}
	release chan struct{}
	fn      func(*Auth) (*Auth, bool, error)
}

func (r *blockingHomePluginRefresher) RefreshAuth(_ context.Context, auth *Auth) (*Auth, bool, error) {
	close(r.started)
	<-r.release
	return r.fn(auth)
}

func TestManagerRefreshDiscardsInFlightOAuthRefreshAfterSwitchToAPIKey(t *testing.T) {
	refresher := &blockingHomePluginRefresher{
		started: make(chan struct{}),
		release: make(chan struct{}),
		fn: func(a *Auth) (*Auth, bool, error) {
			next := a.Clone()
			next.Metadata["access_token"] = "stale-rotated-oauth-token"
			return next, true, nil
		},
	}
	m := NewManager(nil, nil, nil)
	m.SetPluginAuthRefresher(refresher)

	initial := &Auth{
		ID:       "plugin-switch-id",
		Index:    "plugin-switch-id",
		Provider: "acme",
		Status:   StatusActive,
		Attributes: map[string]string{
			"auth_kind": AuthKindOAuth,
			"path":      "/auths/acme.json",
			"source":    "/auths/acme.json",
		},
		Metadata: map[string]any{
			"type":         "acme",
			"access_token": "unchanged-static-token",
		},
	}
	if _, errReg := m.Register(WithSkipPersist(context.Background()), initial); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	done := make(chan error, 1)
	go func() {
		_, errRefresh := m.RefreshNow(context.Background(), initial.ID)
		done <- errRefresh
	}()

	<-refresher.started

	switched, ok := m.GetByID(initial.ID)
	if !ok || switched == nil {
		t.Fatal("GetByID() missing auth")
	}
	switched.Attributes["auth_kind"] = AuthKindAPIKey
	switched.Metadata["auth_kind"] = AuthKindAPIKey
	if _, errUpd := m.Update(WithSkipPersist(context.Background()), switched); errUpd != nil {
		t.Fatalf("Update() error = %v", errUpd)
	}

	close(refresher.release)
	<-done

	got, ok := m.GetByID(initial.ID)
	if !ok || got == nil {
		t.Fatal("GetByID() missing auth after refresh")
	}
	if got.AuthKind() != AuthKindAPIKey {
		t.Fatalf("AuthKind() = %q, want %q", got.AuthKind(), AuthKindAPIKey)
	}
	if tok, _ := got.Metadata["access_token"].(string); tok != "unchanged-static-token" {
		t.Fatalf("access_token = %q, want unchanged-static-token", tok)
	}
}

func TestDisabledOAuthRefreshFailureSwitchedToAPIKeyAndReenabledCanDispatch(t *testing.T) {
	now := time.Now().UTC()
	refreshErr := &Error{
		Code:       "authentication_error",
		Message:    "refresh token expired",
		HTTPStatus: 401,
	}
	auth := &Auth{
		ID:                    "disabled-oauth-failed",
		Provider:              "kimi",
		Disabled:              true,
		Status:                StatusDisabled,
		Unavailable:           true,
		RuntimeRefreshBlocked: true,
		LastError:             refreshErr,
		LastRefreshError:      refreshErr,
		NextRefreshAfter:      now.Add(time.Hour),
		Attributes: map[string]string{
			"auth_kind": AuthKindAPIKey,
			"path":      "/auths/kimi.json",
			"source":    "/auths/kimi.json",
		},
		Metadata: map[string]any{
			"type":         "kimi",
			"auth_kind":    "apikey",
			"access_token": "static-tok",
		},
	}

	ClearAPIKeyRefreshBlock(auth, now)
	if !auth.Disabled || auth.Status != StatusDisabled {
		t.Fatalf("ClearAPIKeyRefreshBlock lost manual Disabled state: disabled=%t status=%v", auth.Disabled, auth.Status)
	}

	// Simulate re-enabling the credential via management status toggle.
	auth.Disabled = false
	auth.Status = StatusActive
	if RefreshBlocksDispatch(auth) {
		t.Fatalf("re-enabled apikey auth still blocked by stale OAuth refresh error: unavailable=%t lastErr=%v", auth.Unavailable, auth.LastError)
	}
	if auth.Unavailable || auth.LastError != nil {
		t.Fatalf("re-enabled apikey auth retained stale OAuth failure state: unavailable=%t lastErr=%v", auth.Unavailable, auth.LastError)
	}
}

func TestModelAliasChannelUsesEffectiveAuthKindForPluginSetupTokenAPIKey(t *testing.T) {
	pluginAPIKey := &Auth{
		ID:       "codex-plugin-setup-apikey",
		Provider: "codex",
		Attributes: map[string]string{
			"auth_kind": "setup_token",
		},
		Metadata: map[string]any{
			"type":         "codex",
			"auth_kind":    "apikey",
			"access_token": "sk-plugin",
		},
	}
	manager := NewManager(nil, nil, nil)
	manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"codex": {{Name: "upstream-oauth", Alias: "public"}},
	})
	if got := manager.ResolveExecutionModel(pluginAPIKey, "public"); got != "public" {
		t.Fatalf("plugin API key inherited OAuth alias %q", got)
	}
	pluginAPIKey.Metadata["auth_kind"] = AuthKindOAuth
	if got := manager.ResolveExecutionModel(pluginAPIKey, "public"); got != "upstream-oauth" {
		t.Fatalf("plugin OAuth credential resolved alias to %q, want upstream-oauth", got)
	}
}

func TestHomeBackgroundRefreshAuthDoesNotClobberConcurrentSwitchToAPIKey(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failErr error
	}{
		{name: "refresh_success"},
		{name: "refresh_failure", failErr: errors.New("upstream oauth rejected")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mgr := NewManager(nil, nil, nil)
			oauthAuth := &Auth{
				ID:       "bg-switch-" + tc.name + ".json",
				Provider: "codex",
				Status:   StatusActive,
				Attributes: map[string]string{
					"auth_kind": AuthKindOAuth,
					"path":      "/auths/bg-switch.json",
				},
				Metadata: map[string]any{
					"type":          "codex",
					"auth_kind":     "oauth",
					"access_token":  "old-oauth",
					"refresh_token": "rt-old",
					"expired":       time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
				},
			}
			if _, errReg := mgr.Register(ctx, oauthAuth); errReg != nil {
				t.Fatalf("Register(): %v", errReg)
			}
			refresherCalled := false
			mgr.pluginRefresher = homeFuncPluginRefresher(func(ctx context.Context, a *Auth) (*Auth, bool, error) {
				refresherCalled = true
				switched := a.Clone()
				switched.Attributes["auth_kind"] = AuthKindAPIKey
				switched.Metadata["auth_kind"] = AuthKindAPIKey
				switched.Metadata["access_token"] = "static-api-key"
				if _, errUpd := mgr.Update(ctx, switched); errUpd != nil {
					t.Errorf("concurrent switch Update(): %v", errUpd)
				}
				if tc.failErr != nil {
					return nil, true, tc.failErr
				}
				refreshed := a.Clone()
				refreshed.Metadata["access_token"] = "stale-refreshed-oauth"
				return refreshed, true, nil
			})

			_ = mgr.refreshAuth(ctx, oauthAuth.ID)
			if !refresherCalled {
				t.Fatal("expected background refreshAuth to invoke plugin refresher")
			}

			got, ok := mgr.GetByID(oauthAuth.ID)
			if !ok || got == nil {
				t.Fatalf("GetByID() missing auth")
			}
			if got.AuthKind() != AuthKindAPIKey {
				t.Fatalf("background refreshAuth clobbered AuthKind() = %q, want apikey", got.AuthKind())
			}
			if got.Metadata["access_token"] != "static-api-key" {
				t.Fatalf("background refreshAuth clobbered access_token = %v, want static-api-key", got.Metadata["access_token"])
			}
			if got.Status == StatusError || got.LastError != nil {
				t.Fatalf("background refreshAuth wrote stale OAuth failure onto apikey auth: status=%q err=%v", got.Status, got.LastError)
			}
		})
	}
}

type homeFuncPluginRefresher func(ctx context.Context, auth *Auth) (*Auth, bool, error)

func (f homeFuncPluginRefresher) RefreshAuth(ctx context.Context, auth *Auth) (*Auth, bool, error) {
	return f(ctx, auth)
}
