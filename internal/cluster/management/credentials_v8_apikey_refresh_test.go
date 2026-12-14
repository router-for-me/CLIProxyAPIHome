package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	appconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
)

type mgmtRefreshCountingRT struct {
	calls *atomic.Int32
}

func (rt mgmtRefreshCountingRT) RoundTrip(*http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	return nil, errors.New("unexpected upstream OAuth refresh request")
}

type mgmtRefreshCountingRTProvider struct {
	rt http.RoundTripper
}

func (p mgmtRefreshCountingRTProvider) RoundTripperFor(*coreauth.Auth) http.RoundTripper {
	return p.rt
}

func TestV8RefreshAuthFilesSkipsAPIKeyWithoutUpstreamExchange(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)

	rt, errRuntime := home.NewRuntime(&appconfig.Config{AuthDir: t.TempDir()})
	if errRuntime != nil {
		t.Fatalf("home.NewRuntime() error = %v", errRuntime)
	}
	var upstreamCalls atomic.Int32
	rt.CoreManager().SetRoundTripperProvider(mgmtRefreshCountingRTProvider{
		rt: mgmtRefreshCountingRT{calls: &upstreamCalls},
	})

	now := time.Now().UTC()
	apiKeyAuth := &coreauth.Auth{
		ID:       "11111111-1111-4111-8111-111111111111",
		Index:    "11111111-1111-4111-8111-111111111111",
		Provider: "copilot",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindAPIKey,
			"path":      "/auths/copilot-static.json",
			"source":    "/auths/copilot-static.json",
		},
		Metadata: map[string]any{
			"type":          "copilot",
			"auth_kind":     "apikey",
			"filename":      "copilot-static.json",
			"access_token":  "static-token",
			"refresh_token": "ghu_should_never_exchange",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if _, errUpsert := repo.UpsertAuth(context.Background(), apiKeyAuth, "seed"); errUpsert != nil {
		t.Fatalf("UpsertAuth() error = %v", errUpsert)
	}
	if _, errReg := rt.CoreManager().Register(coreauth.WithSkipPersist(context.Background()), apiKeyAuth.Clone()); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	h := NewHandler(repo, rt, "127.0.0.1", 0)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST("/v8/management/credentials/refresh", h.RefreshAuthFiles)

	// Bulk refresh must skip explicit API-key file credentials cleanly with zero upstream calls.
	bulkRec := httptest.NewRecorder()
	engine.ServeHTTP(bulkRec, httptest.NewRequest(http.MethodPost, "/v8/management/credentials/refresh?all=true", nil))
	if bulkRec.Code != http.StatusOK {
		t.Fatalf("bulk refresh status = %d body = %s", bulkRec.Code, bulkRec.Body.String())
	}
	var bulkBody struct {
		OK      bool             `json:"ok"`
		Results []map[string]any `json:"results"`
	}
	if errDecode := json.Unmarshal(bulkRec.Body.Bytes(), &bulkBody); errDecode != nil {
		t.Fatalf("decode bulk refresh response: %v", errDecode)
	}
	if len(bulkBody.Results) != 0 {
		t.Fatalf("bulk refresh results = %+v, want empty (apikey skipped)", bulkBody.Results)
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("bulk refresh made %d upstream OAuth calls, want 0", got)
	}

	// Single-credential refresh must reject without triggering upstream OAuth exchange.
	singleRec := httptest.NewRecorder()
	engine.ServeHTTP(singleRec, httptest.NewRequest(http.MethodPost, "/v8/management/credentials/refresh?auth_index="+apiKeyAuth.ID, nil))
	if singleRec.Code != http.StatusInternalServerError {
		t.Fatalf("single refresh status = %d body = %s, want 500", singleRec.Code, singleRec.Body.String())
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("single refresh made %d upstream OAuth calls, want 0", got)
	}
}

func TestOAuthFieldPatchSyncsAuthKindAndUseSIWC(t *testing.T) {
	auth := &coreauth.Auth{
		ID:         "kimi-toggle",
		Provider:   "kimi",
		Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
		Metadata:   map[string]any{"type": "kimi", "auth_kind": "apikey", "access_token": "tok"},
	}
	if _, errPatch := applyOAuthFieldPatch(auth, map[string]json.RawMessage{"auth_kind": json.RawMessage("\"oauth\"")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(apikey->oauth) error = %v", errPatch)
	}
	if got := auth.Attributes["auth_kind"]; got != coreauth.AuthKindOAuth {
		t.Fatalf("apikey->oauth Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindOAuth)
	}

	auth.Unavailable = true
	auth.RuntimeRefreshBlocked = true
	auth.Status = coreauth.StatusError
	auth.LastError = &coreauth.Error{Code: "refresh_temporarily_unavailable", Message: "oauth refresh failed"}
	if _, errPatch := applyOAuthFieldPatch(auth, map[string]json.RawMessage{"auth_kind": json.RawMessage("\"api-key\"")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(oauth->api-key) error = %v", errPatch)
	}
	if got := auth.Attributes["auth_kind"]; got != coreauth.AuthKindAPIKey {
		t.Fatalf("oauth->api-key Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindAPIKey)
	}
	if coreauth.RefreshBlocksDispatch(auth) || auth.Unavailable || auth.RuntimeRefreshBlocked {
		t.Fatalf("oauth->api-key switch retained refresh dispatch block: unavailable=%t runtimeBlocked=%t", auth.Unavailable, auth.RuntimeRefreshBlocked)
	}

	if _, errPatch := applyOAuthFieldPatch(auth, map[string]json.RawMessage{"auth_kind": json.RawMessage("null")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(delete auth_kind) error = %v", errPatch)
	}
	if got := auth.Attributes["auth_kind"]; got != coreauth.AuthKindOAuth {
		t.Fatalf("delete auth_kind Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindOAuth)
	}

	codexAuth := &coreauth.Auth{
		ID:         "codex-siwc",
		Provider:   "codex",
		Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
		Metadata:   map[string]any{"type": "codex", "auth_kind": "apikey"},
	}
	if _, errPatch := applyOAuthFieldPatch(codexAuth, map[string]json.RawMessage{"use_siwc": json.RawMessage("true")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(use_siwc=true) error = %v", errPatch)
	}
	if got := codexAuth.Attributes["auth_kind"]; got != coreauth.AuthKindOAuth {
		t.Fatalf("codex use_siwc=true Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindOAuth)
	}
	if _, errPatch := applyOAuthFieldPatch(codexAuth, map[string]json.RawMessage{"use_siwc": json.RawMessage("false")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(use_siwc=false) error = %v", errPatch)
	}
	if got := codexAuth.Attributes["auth_kind"]; got != coreauth.AuthKindAPIKey {
		t.Fatalf("codex use_siwc=false Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindAPIKey)
	}

	pluginSetup := &coreauth.Auth{
		ID:         "acme-setup",
		Provider:   "acme",
		Attributes: map[string]string{"auth_kind": "setup_token"},
		Metadata:   map[string]any{"type": "acme"},
	}
	if _, errPatch := applyOAuthFieldPatch(pluginSetup, map[string]json.RawMessage{"use_siwc": json.RawMessage("true")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(non-codex use_siwc) error = %v", errPatch)
	}
	if got := pluginSetup.Attributes["auth_kind"]; got != "setup_token" {
		t.Fatalf("non-Codex plugin setup_token lost on use_siwc patch: got %q, want setup_token", got)
	}

	for _, tc := range []struct {
		name   string
		fields map[string]json.RawMessage
	}{
		{name: "boolean", fields: map[string]json.RawMessage{"auth_kind": json.RawMessage("false")}},
		{name: "number", fields: map[string]json.RawMessage{"auth_kind": json.RawMessage("123")}},
		{name: "nested", fields: map[string]json.RawMessage{"auth_kind.sub": json.RawMessage(`"apikey"`)}},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			target := &coreauth.Auth{
				ID:         "kimi-static",
				Provider:   "kimi",
				Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
				Metadata:   map[string]any{"type": "kimi", "auth_kind": "apikey", "access_token": "tok", "refresh_token": "ref"},
			}
			if _, errPatch := applyOAuthFieldPatch(target, tc.fields); errPatch == nil {
				t.Fatalf("applyOAuthFieldPatch(%s) succeeded, want validation error", tc.name)
			}
			if got := target.Attributes["auth_kind"]; got != coreauth.AuthKindAPIKey {
				t.Fatalf("invalid patch mutated Attributes[auth_kind] = %q, want %q", got, coreauth.AuthKindAPIKey)
			}
		})
	}
}

func TestOAuthFieldPatchPreservesIndependentDispatchFailures(t *testing.T) {
	until := time.Now().UTC().Add(time.Hour)
	for _, tc := range []struct {
		name           string
		quota          coreauth.QuotaState
		executionError *coreauth.Error
		wantStatus     int
	}{
		{name: "active quota", quota: coreauth.QuotaState{Exceeded: true, Scope: "credential", NextRecoverAt: until}, wantStatus: http.StatusTooManyRequests},
		{name: "upstream failure", executionError: &coreauth.Error{Code: "upstream_error", HTTPStatus: http.StatusBadGateway}, wantStatus: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refreshErr := &coreauth.Error{Code: "refresh_temporarily_unavailable", Message: "refresh failed"}
			a := &coreauth.Auth{
				ID: t.Name(), Provider: "kimi", Status: coreauth.StatusError, Unavailable: true, RuntimeRefreshBlocked: true,
				Attributes: map[string]string{"auth_kind": coreauth.AuthKindOAuth}, Metadata: map[string]any{"type": "kimi"},
				LastError: refreshErr, LastRefreshError: refreshErr, NextRefreshAfter: until, NextRetryAfter: until, Quota: tc.quota,
			}
			if tc.executionError != nil {
				a.LastError = tc.executionError
			}
			if _, errPatch := applyOAuthFieldPatch(a, map[string]json.RawMessage{"auth_kind": json.RawMessage("\"apikey\"")}); errPatch != nil {
				t.Fatal(errPatch)
			}
			if a.AuthKind() != coreauth.AuthKindAPIKey || a.RuntimeRefreshBlocked || a.LastRefreshError != nil || !a.NextRefreshAfter.IsZero() {
				t.Fatal("API key retained the OAuth refresh failure")
			}
			if !a.Unavailable || a.Status != coreauth.StatusError || !a.NextRetryAfter.Equal(until) ||
				a.LastError == nil || a.LastError.HTTPStatus != tc.wantStatus || a.Quota != tc.quota {
				t.Fatal("switching kind cleared the independent dispatch failure")
			}
		})
	}
}

func TestGetAPIKeyUsageExcludesFileBackedPluginAPIKeys(t *testing.T) {
	const pluginSecret = "sk-home-plugin-file-secret"
	rt, errRuntime := home.NewRuntime(&appconfig.Config{AuthDir: t.TempDir()})
	if errRuntime != nil {
		t.Fatalf("home.NewRuntime() error = %v", errRuntime)
	}
	t.Cleanup(rt.Stop)
	manager := rt.CoreManager()
	for _, tc := range []struct {
		id, fileName string
		attrs        map[string]string
	}{
		{"plugin-file", "", map[string]string{"path": "/auths/acme.json", "source": "/auths/acme.json"}},
		{"source-only", "", map[string]string{"source": "/auths/acme.json"}},
		{"file-only", "acme.json", map[string]string{}},
		{"plugin-only", "", map[string]string{coreauth.AttributePluginAuth: "true"}},
		{"plugin-owned", "", map[string]string{"plugin_owned": "true"}},
		{"legacy-plugin-config", "", map[string]string{coreauth.AttributePluginAuth: "true", "source": "config:legacy"}},
		{"owned-plugin-config", "", map[string]string{"plugin_owned": "true", "source": "config:legacy"}},
	} {
		tc.attrs["auth_kind"], tc.attrs["api_key"], tc.attrs["compat_name"] = coreauth.AuthKindAPIKey, pluginSecret, "acme"
		a := &coreauth.Auth{
			ID: tc.id, Index: tc.id, FileName: tc.fileName, Provider: "acme",
			Attributes: tc.attrs, Metadata: map[string]any{"type": "acme"},
		}
		if key := cluster.CredentialConfigKey(a); key != "" {
			t.Errorf("%s matched config key %q", tc.id, key)
		}
		if _, errReg := manager.Register(coreauth.WithSkipPersist(t.Context()), a); errReg != nil {
			t.Fatalf("Register(%s) error = %v", tc.id, errReg)
		}
	}
	if _, errReg := manager.Register(coreauth.WithSkipPersist(context.Background()), &coreauth.Auth{
		ID:       "config-xai-auth",
		Index:    "config-xai-auth",
		Provider: "xai",
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindAPIKey,
			"api_key":   "sk-config-home-visible",
			"source":    "config:xai",
			"base_url":  "https://api.x.ai/v1",
		},
	}); errReg != nil {
		t.Fatalf("Register(config) error = %v", errReg)
	}

	h := NewHandler(nil, rt, "127.0.0.1", 0)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/v8/management/observability/usage/api-keys", h.GetAPIKeyUsage)

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/observability/usage/api-keys", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); strings.Contains(body, pluginSecret) {
		t.Fatal("GET /observability/usage/api-keys leaked a plugin API key")
	} else if !strings.Contains(body, "https://api.x.ai/v1|sk-config-home-visible") {
		t.Fatal("GET /observability/usage/api-keys missing config API key entry")
	}
}

type mgmtMultiPluginParser struct {
	authsFn func(pluginapi.AuthParseRequest) []*coreauth.Auth
}

func (p mgmtMultiPluginParser) ParseAuth(context.Context, pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	return nil, false, nil
}

func (p mgmtMultiPluginParser) ParseAuths(_ context.Context, req pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
	if req.Provider != "acme" {
		return nil, false, nil
	}
	return p.authsFn(req), true, nil
}

func TestStoreOAuthPayloadPluginDisabledAndRejectsMultiAuthInClusterMode(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)

	rt, errRuntime := home.NewRuntime(&appconfig.Config{AuthDir: t.TempDir()})
	if errRuntime != nil {
		t.Fatalf("home.NewRuntime() error = %v", errRuntime)
	}
	t.Cleanup(rt.Stop)

	handler := NewHandler(repo, rt, "127.0.0.1", 8327)
	count := 1
	handler.pluginAuthParser = mgmtMultiPluginParser{
		authsFn: func(pluginapi.AuthParseRequest) []*coreauth.Auth {
			out := []*coreauth.Auth{
				{
					ID:         "acme.json#a",
					Provider:   "acme",
					Label:      "acct-a",
					Status:     coreauth.StatusActive,
					Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "api_key": "sk-a"},
					Metadata:   map[string]any{"type": "acme", "account": "a"},
				},
			}
			if count > 1 {
				out = append(out, &coreauth.Auth{
					ID:         "acme.json#b",
					Provider:   "acme",
					Label:      "acct-b",
					Status:     coreauth.StatusActive,
					Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey, "api_key": "sk-b"},
					Metadata:   map[string]any{"type": "acme", "account": "b"},
				})
			}
			return out
		},
	}

	const fileUUID = "22222222-3333-4444-8555-666666666666"
	rawDisabled := []byte(`{"type":"acme","uuid":"` + fileUUID + `","disabled":true}`)
	if _, errStore := handler.storeOAuthPayloadWithContext(context.Background(), rawDisabled, "acme.json"); errStore != nil {
		t.Fatalf("storeOAuthPayloadWithContext(single plugin auth, disabled) error = %v", errStore)
	}

	listed, errList := repo.ListAuths(context.Background())
	if errList != nil || len(listed) != 1 {
		t.Fatalf("ListAuths() count=%d err=%v, want 1", len(listed), errList)
	}
	if listed[0].AuthKind() != coreauth.AuthKindAPIKey || !listed[0].Disabled || listed[0].Status != coreauth.StatusDisabled {
		t.Fatalf("single plugin auth state mismatch: kind=%q disabled=%t status=%v", listed[0].AuthKind(), listed[0].Disabled, listed[0].Status)
	}

	// Multi-auth plugin file must be explicitly rejected in cluster mode without deleting existing credentials.
	count = 2
	if _, errStore := handler.storeOAuthPayloadWithContext(context.Background(), []byte(`{"type":"acme","uuid":"`+fileUUID+`"}`), "acme.json"); errStore == nil {
		t.Fatal("storeOAuthPayloadWithContext(multi-auth plugin) = nil, want explicit error")
	}
	listedAfter, errListAfter := repo.ListAuths(context.Background())
	if errListAfter != nil || len(listedAfter) != 1 || listedAfter[0].ID != fileUUID {
		t.Fatalf("existing credential altered after rejected multi-auth upload: count=%d err=%v", len(listedAfter), errListAfter)
	}
}

func TestHomeCodexAttrOnlyAPIKeySurvivesUseSIWCToggleRoundTrip(t *testing.T) {
	codexAuth := &coreauth.Auth{
		ID:         "codex-plugin.json",
		Provider:   "codex",
		Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
		Metadata:   map[string]any{"type": "codex", "access_token": "static-token"},
	}
	if _, errPatch := applyOAuthFieldPatch(codexAuth, map[string]json.RawMessage{"use_siwc": json.RawMessage("true")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(use_siwc=true): %v", errPatch)
	}
	if codexAuth.AuthKind() != coreauth.AuthKindOAuth || codexAuth.Attributes["auth_kind"] != coreauth.AuthKindOAuth {
		t.Fatalf("after enabling use_siwc = (kind=%q attr=%q), want (oauth, oauth)", codexAuth.AuthKind(), codexAuth.Attributes["auth_kind"])
	}
	if _, errPatch := applyOAuthFieldPatch(codexAuth, map[string]json.RawMessage{"use_siwc": json.RawMessage("false")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(use_siwc=false): %v", errPatch)
	}
	if codexAuth.AuthKind() != coreauth.AuthKindAPIKey || codexAuth.Attributes["auth_kind"] != coreauth.AuthKindAPIKey {
		t.Fatalf("after disabling use_siwc = (kind=%q attr=%q), want (apikey, apikey)", codexAuth.AuthKind(), codexAuth.Attributes["auth_kind"])
	}

	// Simultaneous auth_kind:null + use_siwc:true must not resurrect cleared apikey when SIWC is later turned off.
	clearedCodex := &coreauth.Auth{
		ID:         "codex-clear-siwc.json",
		Provider:   "codex",
		Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
		Metadata:   map[string]any{"type": "codex", "access_token": "tok", "auth_kind": "apikey"},
	}
	if _, errPatch := applyOAuthFieldPatch(clearedCodex, map[string]json.RawMessage{"auth_kind": json.RawMessage("null"), "use_siwc": json.RawMessage("true")}); errPatch != nil {
		t.Fatal(errPatch)
	}
	if _, errPatch := applyOAuthFieldPatch(clearedCodex, map[string]json.RawMessage{"use_siwc": json.RawMessage("false")}); errPatch != nil {
		t.Fatal(errPatch)
	}
	if clearedCodex.AuthKind() != coreauth.AuthKindOAuth {
		t.Fatalf("cleared auth_kind resurrected apikey after SIWC off: kind=%q meta=%v", clearedCodex.AuthKind(), clearedCodex.Metadata)
	}

	// Direct use_siwc:false on attr-only apikey plugin auth must keep apikey.
	noopOffCodex := &coreauth.Auth{
		ID:         "codex-noop-off.json",
		Provider:   "codex",
		Attributes: map[string]string{"auth_kind": coreauth.AuthKindAPIKey},
		Metadata:   map[string]any{"type": "codex", "access_token": "tok", "use_siwc": false},
	}
	if _, errPatch := applyOAuthFieldPatch(noopOffCodex, map[string]json.RawMessage{"use_siwc": json.RawMessage("false")}); errPatch != nil {
		t.Fatal(errPatch)
	}
	if noopOffCodex.AuthKind() != coreauth.AuthKindAPIKey || noopOffCodex.Attributes["auth_kind"] != coreauth.AuthKindAPIKey {
		t.Fatalf("use_siwc=false wiped attr-only apikey: kind=%q attr=%q", noopOffCodex.AuthKind(), noopOffCodex.Attributes["auth_kind"])
	}

	// Plugin Attributes[auth_kind]=oauth overriding Metadata[auth_kind]=apikey must survive use_siwc=false and true->false round-trip.
	pluginOAuthOverMetaAPIKey := &coreauth.Auth{
		ID:         "codex-plugin-oauth.json",
		Provider:   "codex",
		Attributes: map[string]string{"auth_kind": coreauth.AuthKindOAuth},
		Metadata:   map[string]any{"type": "codex", "auth_kind": "apikey", "access_token": "tok"},
	}
	if _, errPatch := applyOAuthFieldPatch(pluginOAuthOverMetaAPIKey, map[string]json.RawMessage{"use_siwc": json.RawMessage("false")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(use_siwc=false): %v", errPatch)
	}
	if pluginOAuthOverMetaAPIKey.AuthKind() != coreauth.AuthKindOAuth || pluginOAuthOverMetaAPIKey.Attributes["auth_kind"] != coreauth.AuthKindOAuth {
		t.Fatalf("use_siwc=false clobbered plugin oauth: kind=%q attr=%q", pluginOAuthOverMetaAPIKey.AuthKind(), pluginOAuthOverMetaAPIKey.Attributes["auth_kind"])
	}
	if _, errPatch := applyOAuthFieldPatch(pluginOAuthOverMetaAPIKey, map[string]json.RawMessage{"use_siwc": json.RawMessage("true")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(use_siwc=true): %v", errPatch)
	}
	if _, errPatch := applyOAuthFieldPatch(pluginOAuthOverMetaAPIKey, map[string]json.RawMessage{"use_siwc": json.RawMessage("false")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(use_siwc=false roundtrip): %v", errPatch)
	}
	if pluginOAuthOverMetaAPIKey.AuthKind() != coreauth.AuthKindOAuth || pluginOAuthOverMetaAPIKey.Attributes["auth_kind"] != coreauth.AuthKindOAuth {
		t.Fatalf("use_siwc true->false clobbered plugin oauth: kind=%q attr=%q", pluginOAuthOverMetaAPIKey.AuthKind(), pluginOAuthOverMetaAPIKey.Attributes["auth_kind"])
	}

	// Initial synthesis with use_siwc=true + plugin Attributes[auth_kind]=oauth over file auth_kind=apikey:
	// turning SIWC off later must restore plugin oauth.
	synthesized, errSynth := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
		Config: &appconfig.Config{},
		Now:    time.Now().UTC(),
		PluginAuthParser: stubSinglePluginParser(func() *coreauth.Auth {
			return &coreauth.Auth{
				ID:         "codex-initial-siwc-oauth.json",
				Provider:   "codex",
				Attributes: map[string]string{"auth_kind": coreauth.AuthKindOAuth},
				Metadata:   map[string]any{"type": "codex", "auth_kind": "apikey", "use_siwc": true, "access_token": "tok"},
			}
		}),
	}, "/auths/codex-initial-siwc-oauth.json", []byte(`{"type":"codex","auth_kind":"apikey","use_siwc":true,"access_token":"tok"}`))
	if errSynth != nil || len(synthesized) != 1 {
		t.Fatalf("SynthesizeAuthFile(initial SIWC): count=%d err=%v", len(synthesized), errSynth)
	}
	if _, errPatch := applyOAuthFieldPatch(synthesized[0], map[string]json.RawMessage{"use_siwc": json.RawMessage("false")}); errPatch != nil {
		t.Fatalf("applyOAuthFieldPatch(initial SIWC off): %v", errPatch)
	}
	if synthesized[0].AuthKind() != coreauth.AuthKindOAuth || synthesized[0].Attributes["auth_kind"] != coreauth.AuthKindOAuth {
		t.Fatalf("initial SIWC off clobbered plugin oauth: kind=%q attr=%q", synthesized[0].AuthKind(), synthesized[0].Attributes["auth_kind"])
	}
}

func TestIsOAuthPayloadAuthDoesNotMatchForeignUUIDViaAttribute(t *testing.T) {
	other := &coreauth.Auth{
		ID:         "aaaaaaaa-bbbb-4ccc-8ddd-111111111111",
		Provider:   "acme",
		Attributes: map[string]string{"oauth_file_uuid": "22222222-3333-4444-8555-666666666666"},
	}
	if isOAuthPayloadAuth(other, "22222222-3333-4444-8555-666666666666") {
		t.Fatal("isOAuthPayloadAuth() matched foreign auth via unverified oauth_file_uuid attribute")
	}
}

type stubSinglePluginParser func() *coreauth.Auth

func (f stubSinglePluginParser) ParseAuth(context.Context, pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	return f(), true, nil
}
