package home

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

const antigravityRouteTestAlphaConfig = `{
    "agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"]}},
    "availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}]
}`

func TestAntigravityExplicitCatalogOnlyFallsBackWhenProtocolUnsupported(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		atLicenses bool
		wantStatus antigravityProbeStatus
		legacy     bool
	}{
		{name: "success", status: http.StatusOK, body: antigravityRouteTestAlphaConfig, wantStatus: antigravityProbeStatusSuccess},
		{name: "unsupported method", status: http.StatusMethodNotAllowed, wantStatus: antigravityProbeStatusSuccess, legacy: true},
		{name: "unsupported operation", status: http.StatusNotImplemented, wantStatus: antigravityProbeStatusSuccess, legacy: true},
		{name: "not found", status: http.StatusNotFound, wantStatus: antigravityProbeStatusTransientError},
		{name: "wrong error field type", status: http.StatusMethodNotAllowed, body: `{ "error": { "status": false } }`, wantStatus: antigravityProbeStatusTransientError},
		{name: "unauthenticated", status: http.StatusUnauthorized, wantStatus: antigravityProbeStatusAuthError},
		{name: "forbidden", status: http.StatusForbidden, wantStatus: antigravityProbeStatusAuthError},
		{name: "location denied", status: http.StatusForbidden, body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE"}]}}`, wantStatus: antigravityProbeStatusAuthError},
		{name: "scope denied", status: http.StatusForbidden, body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`, wantStatus: antigravityProbeStatusAuthError},
		{name: "quota denied", status: http.StatusTooManyRequests, wantStatus: antigravityProbeStatusAuthError},
		{name: "licenses denied", status: http.StatusForbidden, atLicenses: true, wantStatus: antigravityProbeStatusAuthError},
		{name: "wrong catalog field type", status: http.StatusOK, body: `{"availableExperiences":{}}`, wantStatus: antigravityProbeStatusTransientError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)
			var sawAlpha atomic.Bool
			var legacyCalls atomic.Int32
			legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				legacyCalls.Add(1)
				if !sawAlpha.Load() {
					t.Error("v1internal was called before fetchConfig")
				}
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-pro":{"model":"MODEL_GEMINI_3_PRO"}}}`)
			}))
			t.Cleanup(legacy.Close)
			alpha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == antigravityAICodeFetchConfigPath {
					sawAlpha.Store(true)
					if tc.atLicenses {
						_, _ = fmt.Fprint(w, antigravityRouteTestAlphaConfig)
						return
					}
				} else if r.URL.Path == antigravityAICodeFetchLicensesPath && !tc.atLicenses {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(alpha.Close)
			installAntigravityCatalogRouteTestTokenEndpoint(t)
			t.Setenv("AICODE_ENDPOINT_URL", alpha.URL)
			auth := antigravityCatalogRouteTestAuth(legacy.URL)
			const mode = config.AntigravityAICodeEndpointModeV1Alpha
			cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: mode}}
			rt := &Runtime{cfg: cfg}
			hints, status, suppress := rt.probeAntigravityModelCatalog(t.Context(), auth, cfg, mode, sdk.AntigravityEffectiveModelProbeBaseURLs(auth.AntigravityCredential()), "", "fixture-access", "fixture", "", "", "")
			if !sawAlpha.Load() || status != tc.wantStatus || (legacyCalls.Load() == 1) != tc.legacy || legacyCalls.Load() > 1 {
				t.Fatalf("unexpected protocol result: status=%v alpha=%v legacy=%d", status, sawAlpha.Load(), legacyCalls.Load())
			}
			if status == antigravityProbeStatusTransientError && (suppress || hints.ModelIDs != nil || hints.hasAICodeMetadata()) {
				t.Fatalf("a transient response attempted to publish or revoke a catalog: %+v, suppress=%v", hints, suppress)
			}
			if status == antigravityProbeStatusAuthError && (!suppress || len(hints.ModelIDs) != 0 || hints.hasAICodeMetadata()) {
				t.Fatalf("denial did not suppress publication: %+v", hints)
			}
			if status == antigravityProbeStatusSuccess {
				endpoint, id := alpha.URL, "gemini-3-flash"
				if tc.legacy {
					endpoint, id = legacy.URL, "gemini-3-pro"
				}
				if _, ok := hints.ModelIDs[id]; !ok || len(hints.ModelIDs) != 1 || hints.AICodeCatalogEndpoint != sdk.AntigravityAICodeEndpointFingerprint(endpoint) {
					t.Fatalf("value was not bound to the selected catalog: %+v", hints)
				}
			}
		})
	}
}

func installAntigravityCatalogRouteTestTokenEndpoint(t *testing.T) {
	t.Helper()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"fixture-aicode","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(token.Close)
	t.Cleanup(SetAntigravityAICodeTokenEndpointForTest(token.URL))
}

func antigravityCatalogRouteTestAuth(legacy string) *coreauth.Auth {
	return &coreauth.Auth{
		ID: "catalog-route-fixture", Provider: "antigravity", Status: coreauth.StatusActive, CreatedAt: time.Unix(1, 0),
		Attributes: map[string]string{"base_url": legacy},
		Metadata:   map[string]any{"access_token": "fixture-access", "refresh_token": "fixture-refresh", "project_id": "fixture-project"},
	}
}

func TestAntigravityCatalogDenialReplacesScopedSnapshot(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	now := time.Unix(2, 0)
	t.Cleanup(SetAntigravityNowFuncForTest(func() time.Time { return now }))
	installAntigravityCatalogRouteTestTokenEndpoint(t)
	var legacyCalls, failure atomic.Int32
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		legacyCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(legacy.Close)
	alpha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status := int(failure.Load()); status != 0 {
			w.WriteHeader(status)
			if status == http.StatusOK {
				_, _ = fmt.Fprint(w, `{"availableExperiences":{}}`)
			}
			return
		}
		if r.URL.Path == antigravityAICodeFetchLicensesPath {
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
			return
		}
		_, _ = fmt.Fprint(w, antigravityRouteTestAlphaConfig)
	}))
	t.Cleanup(alpha.Close)
	t.Setenv("AICODE_ENDPOINT_URL", alpha.URL)
	auth := antigravityCatalogRouteTestAuth(legacy.URL)
	const mode = config.AntigravityAICodeEndpointModeV1Alpha
	cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: mode}}
	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{full: map[string]*coreauth.Auth{auth.ID: auth}},
		kvStore:                       &runtimeKVTestAdapter{},
	}
	rt := &Runtime{cfg: cfg, clusterAdapter: adapter}
	_, initial := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if len(initial.ModelIDs) == 0 {
		t.Fatal("fixture must first publish a nonempty catalog")
	}
	scope := antigravityModelEnumScopeForMode(auth, mode)
	projectChanged := auth.Clone()
	projectChanged.Metadata["project_id"] = "other-project"
	if scope == antigravityModelEnumScopeForMode(projectChanged, mode) || scope == antigravityModelEnumScope(auth) {
		t.Fatal("catalog scope did not distinguish project and protocol")
	}
	downstream, errSanitize := SanitizeAuthForDownstream(auth, cfg)
	if errSanitize != nil || downstream.Attributes[antigravityModelEnumScopeAttribute] != scope {
		t.Fatalf("dispatch scope differs from publication scope: %v", errSanitize)
	}
	root := ojson.ParseBytes(adapter.raw)
	if root.Get("scope").Str != scope || root.Get("catalogEndpoint").Str != sdk.AntigravityAICodeEndpointFingerprint(alpha.URL) ||
		root.Get("routeFingerprint").Str != sdk.AntigravitySnapshotRouteFingerprintForMode(downstream.AntigravityCredential(), mode) {
		t.Fatalf("snapshot was not bound to the dispatched route: %s", root.Raw)
	}
	noScope := auth.Clone()
	noScope.Metadata["aicode_scope_granted"] = false
	if warm := rt.cachedAntigravityHints(noScope); warm.ModelIDs == nil || len(warm.ModelIDs) != 0 || warm.hasAICodeMetadata() {
		t.Fatalf("warm cache restored permissions after explicit scope denial: %+v", warm)
	}
	verified := bytes.Clone(adapter.raw)
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusOK, http.StatusNotFound, http.StatusMethodNotAllowed} {
		failure.Store(int32(status))
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, retained := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if retained.revision != initial.revision || !bytes.Equal(adapter.raw, verified) {
			t.Fatalf("HTTP %d replaced the verified scoped snapshot: hints=%+v, KV=%s", status, retained, adapter.raw)
		}
		wantLegacyCalls := int32(0)
		if status == http.StatusMethodNotAllowed {
			wantLegacyCalls = 1
		}
		if legacyCalls.Load() != wantLegacyCalls {
			t.Fatalf("HTTP %d: legacy calls=%d, want %d", status, legacyCalls.Load(), wantLegacyCalls)
		}
	}
	failure.Store(http.StatusForbidden)
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	_, blocked := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	root = ojson.ParseBytes(adapter.raw)
	if legacyCalls.Load() != 1 || blocked.ModelIDs == nil || len(blocked.ModelIDs) != 0 || !root.Get("models").IsObject() || len(root.Get("models").Map()) != 0 || root.Get("catalogDenied").Type != ojson.True {
		t.Fatalf("denial did not replace the scoped snapshot: %s", root.Raw)
	}
	resetAntigravityCapabilityCache()
	if restored := rt.cachedAntigravityHints(auth); restored.ModelIDs == nil || len(restored.ModelIDs) != 0 || restored.hasAICodeMetadata() {
		t.Fatalf("cold cache did not adopt the scoped denial: %+v", restored)
	}
	t.Setenv("AICODE_ENDPOINT_URL", "https://businessaicode.googleapis.com")
	if scope == antigravityModelEnumScopeForMode(auth, mode) {
		t.Fatal("a changed management origin reused the old scope")
	}
}

func TestAntigravitySnapshotOnlyPersistsCanonicalEndpointFingerprints(t *testing.T) {
	const endpoint = "https://aicode.googleapis.com"
	fp := sdk.AntigravityAICodeEndpointFingerprint(endpoint)
	for _, tc := range []struct {
		name, value, want string
	}{
		{"canonical", fp, fp},
		{"raw endpoint", endpoint, ""},
		{"userinfo", "https://user:password@aicode.googleapis.com", ""},
		{"truncated", fp[:len(fp)-1], ""},
		{"extra slash", fp + "/", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, ok := buildAntigravityModelEnumSnapshotPayload("scope", &antigravityModelEnumPublication{
				version: 1, catalogEndpoint: tc.value,
			})
			if !ok {
				t.Fatal("snapshot encoding failed")
			}
			got := ojson.GetBytes(payload, "catalogEndpoint")
			if got.Exists() != (tc.want != "") || got.Str != tc.want {
				t.Error("unexpected catalog endpoint in snapshot")
			}
		})
	}
}

func TestAntigravityExperienceMappingPrefersExactThenName(t *testing.T) {
	cfg, ok := parseAntigravityAICodeConfig([]byte(`{
        "availableExperiences":[
            {"name":"exp-variant","model":{"modelId":"gemini-variant","baseModelId":"gemini-base"}},
            {"name":"exp-other","model":{"modelId":"gemini-other","baseModelId":"gemini-named"}},
            {"name":"exp-name","model":{"modelId":"not a model id","name":"models/gemini-named"}},
            {"name":"exp-name-compat","model":{"model_name":"models/gemini-base"}},
            {"name":"exp-base","model":{"modelId":"gemini-base","name":"models/gemini-base"}},
            {"name":"exp-disabled","disabled":true,"model":{"modelId":"gemini-disabled","name":"models/gemini-base","baseModelId":"gemini-base"}}
        ]
    }`))
	if !ok {
		t.Fatal("invalid config fixture")
	}
	hints := mergeAntigravityAICodeConfigIntoHints(antigravityModelCapabilityHints{}, cfg, nil, false)
	for id, want := range map[string]string{
		"gemini-base": "exp-base", "models/gemini-base": "exp-base", "gemini-named": "exp-name", "gemini-disabled": "",
	} {
		if hints.AICodeExperiences[id] != want || cfg.ModelToExperience[id] != want {
			t.Errorf("mapping for %q = %q / %q; want %q", id, hints.AICodeExperiences[id], cfg.ModelToExperience[id], want)
		}
	}
	if _, enabled := hints.ModelIDs["gemini-named"]; !enabled {
		t.Error("invalid exact ID prevented the valid name from being used")
	}
}

func TestAntigravityExperienceAliasDenials(t *testing.T) {
	const enabled = `{"name":"exp-base","model":{"modelId":"gemini-base"},"surfaceConfig":{"clientModelEnumName":"MODEL_BASE"}}`
	const legacy = `{"name":"exp-base","model":{"model_name":"models/gemini-base"},"surfaceConfig":{"clientModelEnumName":"MODEL_BASE"}}`
	for _, tc := range []struct {
		name        string
		entries     string
		unavailable bool
		wantBase    bool
	}{
		{"disabled legacy name", `{"name":"exp-old","model":{"model_name":"models/gemini-base","enabled":false},"clientModelEnumName":"MODEL_OLD"},` + enabled, false, true},
		{"legacy name only", legacy, false, true},
		{"exact denial", legacy + `,{"name":"exp-old","disabled":true,"model":{"model_id":"gemini-base"}}`, false, false},
		{"disabled experience name", enabled + `,{"name":"exp-base","model":{"modelId":"gemini-old","disabled":true}}`, false, false},
		{"unavailable in baseline", enabled, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{
				"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-live","exp-base","exp-old"],"defaultExperience":"exp-base"}},
				"availableExperiences":[{"name":"exp-live","model":{"modelId":"gemini-live"},"surfaceConfig":{"clientModelEnumName":"MODEL_LIVE"}},` + tc.entries + `]
			}`
			cfg, ok := parseAntigravityAICodeConfig([]byte(body))
			if !ok || sdkgrant.ValidateAICodeConfigCatalog(cfg) != nil {
				t.Fatal("live experience must pass catalog validation")
			}
			var base antigravityModelCapabilityHints
			if tc.unavailable {
				base.denyCatalogModel("gemini-base")
			}
			out := mergeAntigravityAICodeConfigIntoHints(base, cfg, nil, true)
			if _, okBase := out.ModelIDs["gemini-base"]; okBase != tc.wantBase || (out.ModelEnums["gemini-base"] == "MODEL_BASE") != tc.wantBase {
				t.Errorf("model authorization = %v, enums = %v", okBase, out.ModelEnums)
			}
			wantName := ""
			if tc.wantBase {
				wantName = "exp-base"
			}
			for _, key := range []string{"gemini-base", "models/gemini-base", "model_base"} {
				if got := out.AICodeExperiences[key]; got != wantName {
					t.Errorf("mapping for %q = %q", key, got)
				}
			}
			if out.AICodeExperiences["model_old"] != "" || out.ModelEnums["gemini-live"] != "MODEL_LIVE" || out.AICodeSurfaceConfig.IsEmpty() {
				t.Fatalf("unexpected catalog: %+v", out)
			}
			group := out.AICodeSurfaceConfig.AgentExperiences
			if group == nil || !slices.Contains(group.ExperienceNames, "exp-live") ||
				slices.Contains(group.ExperienceNames, "exp-base") != tc.wantBase || group.DefaultExperience != wantName {
				t.Fatalf("agent experiences = %+v", group)
			}
			if tc.name == "disabled legacy name" && slices.Contains(group.ExperienceNames, "exp-old") {
				t.Fatal("disabled legacy name retained in agent experiences")
			}
		})
	}
}

func TestAntigravityCatalogPreservesSDKExperienceAliases(t *testing.T) {
	cfg, ok := sdkgrant.ParseAICodeConfig([]byte(antigravityRouteTestAlphaConfig))
	if !ok {
		t.Fatal("invalid config fixture")
	}
	// A newer SDK may provide additional aliases that Home does not know about.
	cfg.ModelToExperience["sdk-alias"] = "exp-flash"
	projectAntigravityCatalogAliases(cfg)
	out := mergeAntigravityAICodeConfigIntoHints(antigravityModelCapabilityHints{}, cfg, nil, true)
	if out.AICodeExperiences["sdk-alias"] != "exp-flash" || out.AICodeExperiences["models/gemini-3-flash"] != "exp-flash" {
		t.Errorf("SDK and Home aliases did not survive merge: %v", out.AICodeExperiences)
	}
}

func TestAntigravityCatalogRouteFiltersDeniedExperiences(t *testing.T) {
	installAntigravityCatalogRouteTestTokenEndpoint(t)
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-live":{"model":"MODEL_LIVE"},"gemini-off":{"enabled":false}}}`)
	}))
	t.Cleanup(legacy.Close)
	alpha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == antigravityAICodeFetchLicensesPath {
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{
			"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-live","exp-business","exp-off"]}},
			"availableExperiences":[
				{"name":"exp-live","model":{"modelId":"gemini-live"},"surfaceConfig":{"clientModelEnumName":"MODEL_LIVE"}},
				{"name":"exp-business","model":{"modelId":"gemini-pro-orchestrator"},"surfaceConfig":{"clientModelEnumName":"MODEL_ORCHESTRATOR"}},
				{"name":"exp-off","model":{"modelId":"gemini-off"},"surfaceConfig":{"clientModelEnumName":"MODEL_OFF"}}
			]
		}`)
	}))
	t.Cleanup(alpha.Close)
	t.Setenv("AICODE_ENDPOINT_URL", alpha.URL)
	t.Setenv("USE_AICODE", "")
	for _, tc := range []struct {
		name, mode, authMode string
		wantNames            []string
	}{
		{"consumer", config.AntigravityAICodeEndpointModeV1Alpha, "", []string{"exp-live", "exp-off"}},
		{"business", config.AntigravityAICodeEndpointModeV1Alpha, "business_licensed_enterprise", []string{"exp-live", "exp-business", "exp-off"}},
		{"auto with v1internal denials", config.AntigravityAICodeEndpointModeAuto, "", []string{"exp-live"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)
			auth := antigravityCatalogRouteTestAuth(legacy.URL)
			auth.Metadata["auth_mode"] = tc.authMode
			cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: tc.mode}}
			rt := &Runtime{cfg: cfg}
			out, status, _ := rt.probeAntigravityModelCatalog(t.Context(), auth, cfg, tc.mode, sdk.AntigravityEffectiveModelProbeBaseURLs(auth.AntigravityCredential()), "", "fixture-access", "fixture", "", "", "")
			if status != antigravityProbeStatusSuccess || out.AICodeSurfaceConfig.IsEmpty() || out.AICodeSurfaceConfig.AgentExperiences == nil {
				t.Fatalf("missing agent experiences, probe status = %v", status)
			}
			if names := out.AICodeSurfaceConfig.AgentExperiences.ExperienceNames; !slices.Equal(names, tc.wantNames) {
				t.Errorf("agent experiences = %v, want %v", names, tc.wantNames)
			}
			for key, name := range out.AICodeExperiences {
				if !slices.Contains(tc.wantNames, name) {
					t.Errorf("denied experience %q retained for %q", name, key)
				}
			}
		})
	}
}
