package home

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	moegojson "github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	agauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

type customNonTransportRoundTripper struct {
	called atomic.Int32
}

func (c *customNonTransportRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	c.called.Add(1)
	return nil, fmt.Errorf("custom roundtripper should not be used")
}

func TestAntigravityDefaultBuildHTTP11NoALPNAndNoRedirectClient(t *testing.T) {
	if !antigravityProbeHTTP11 {
		t.Fatal("antigravityProbeHTTP11 = false in default build, want true")
	}

	protoCh := make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		if r.TLS != nil {
			protoCh <- r.Proto + "/" + r.TLS.NegotiatedProtocol
		} else {
			protoCh <- r.Proto + "/plain"
		}
		_, _ = fmt.Fprint(w, `{"models":{}}`)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	origDefault := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = origDefault })

	baseTransport, ok := srv.Client().Transport.(*http.Transport)
	if !ok || baseTransport == nil {
		t.Fatal("expected *http.Transport from httptest server")
	}
	baseClone := baseTransport.Clone()
	if baseClone.TLSClientConfig != nil {
		baseClone.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}
	}
	http.DefaultTransport = baseClone

	client, cleanup, errClient := newAntigravityProbeHTTPClient("")
	if errClient != nil {
		t.Fatalf("newAntigravityProbeHTTPClient() error = %v", errClient)
	}
	defer cleanup()

	probeTransport, okTransport := client.Transport.(*http.Transport)
	if !okTransport || probeTransport == nil {
		t.Fatalf("client.Transport = %T, want non-nil *http.Transport", client.Transport)
	}
	if probeTransport == baseClone {
		t.Fatal("probe transport aliased http.DefaultTransport")
	}
	if baseClone.TLSClientConfig != nil && len(baseClone.TLSClientConfig.NextProtos) != 2 {
		t.Fatalf("shared http.DefaultTransport TLSClientConfig.NextProtos mutated: %v", baseClone.TLSClientConfig.NextProtos)
	}

	req, errReq := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/ok", nil)
	if errReq != nil {
		t.Fatal(errReq)
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		t.Fatalf("client.Do(/ok) error = %v", errDo)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatalf("close body error = %v", errClose)
	}
	if gotProto := <-protoCh; gotProto != "HTTP/1.1/" {
		t.Fatalf("negotiated protocol = %q, want HTTP/1.1/ (no ALPN)", gotProto)
	}

	// Verify no-redirect behavior (CheckRedirect returns http.ErrUseLastResponse).
	redirReq, errRedirReq := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/redirect", nil)
	if errRedirReq != nil {
		t.Fatal(errRedirReq)
	}
	redirResp, errRedir := client.Do(redirReq)
	if errRedir != nil {
		t.Fatalf("client.Do(/redirect) error = %v", errRedir)
	}
	if errClose := redirResp.Body.Close(); errClose != nil {
		t.Fatalf("close redirect body error = %v", errClose)
	}
	if redirResp.StatusCode != http.StatusFound {
		t.Fatalf("redirect status = %d, want 302 (no follow)", redirResp.StatusCode)
	}

	// Verify non-*http.Transport http.DefaultTransport never yields Transport: nil.
	customRT := &customNonTransportRoundTripper{}
	http.DefaultTransport = customRT
	isolatedClient, isolatedCleanup, errIsolated := newAntigravityProbeHTTPClient("")
	if errIsolated != nil {
		t.Fatalf("newAntigravityProbeHTTPClient() with custom DefaultTransport error = %v", errIsolated)
	}
	defer isolatedCleanup()
	if _, okIso := isolatedClient.Transport.(*http.Transport); !okIso || isolatedClient.Transport == nil {
		t.Fatalf("isolatedClient.Transport = %T, want non-nil *http.Transport", isolatedClient.Transport)
	}
}

func TestResolveAntigravityAICodeModeAndV1InternalZeroV1AlphaCalls(t *testing.T) {
	t.Run("USE_AICODE env precedence over config", func(t *testing.T) {
		t.Setenv("USE_AICODE", "true")
		if got := resolveAntigravityAICodeMode(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}); got != config.AntigravityAICodeEndpointModeV1Alpha {
			t.Fatalf("USE_AICODE=true mode = %q, want %q", got, config.AntigravityAICodeEndpointModeV1Alpha)
		}

		t.Setenv("USE_AICODE", "false")
		if got := resolveAntigravityAICodeMode(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}); got != config.AntigravityAICodeEndpointModeV1Internal {
			t.Fatalf("USE_AICODE=false mode = %q, want %q", got, config.AntigravityAICodeEndpointModeV1Internal)
		}

		t.Setenv("USE_AICODE", "")
		if got := resolveAntigravityAICodeMode(&config.Config{}); got != config.AntigravityAICodeEndpointModeV1Internal {
			t.Fatalf("default mode = %q, want %q", got, config.AntigravityAICodeEndpointModeV1Internal)
		}
		if got := resolveAntigravityAICodeMode(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: "auto"},
		}); got != config.AntigravityAICodeEndpointModeAuto {
			t.Fatalf("config auto mode = %q, want auto", got)
		}
		if got := resolveAntigravityAICodeMode(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: "v1alpha"},
		}); got != config.AntigravityAICodeEndpointModeV1Alpha {
			t.Fatalf("config v1alpha mode = %q, want v1alpha", got)
		}
	})

	t.Run("v1internal mode makes zero v1alpha network calls", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		var v1internalCalls, tokenCalls, aicodeCalls atomic.Int32
		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v1internalCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			http.Error(w, "unexpected token call", http.StatusInternalServerError)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			aicodeCalls.Add(1)
			http.Error(w, "unexpected aicode call", http.StatusInternalServerError)
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		rt := &Runtime{
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			},
		}
		auth := &coreauth.Auth{
			ID:         "ag-v1internal-only",
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  time.Unix(100, 0),
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-full",
				"refresh_token": "ref-full",
				"project_id":    "proj-1",
			},
		}

		_, hints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if _, ok := hints.ModelIDs["gemini-3-flash"]; !ok {
			t.Fatalf("expected gemini-3-flash from v1internal, got %#v", hints.ModelIDs)
		}
		if v1internalCalls.Load() != 1 {
			t.Fatalf("v1internal calls = %d, want 1", v1internalCalls.Load())
		}
		if tokenCalls.Load() != 0 || aicodeCalls.Load() != 0 {
			t.Fatalf("v1internal mode made unexpected v1alpha calls: token=%d aicode=%d", tokenCalls.Load(), aicodeCalls.Load())
		}
	})
}

func TestAntigravityGoogleInBandRPCErrorParsingAndMapping(t *testing.T) {
	tests := []struct {
		name           string
		body           string
		wantFound      bool
		wantCode       int
		wantStatus     string
		wantScope      bool
		wantMappedHTTP int
	}{
		{
			name:           "object envelope canonical code 7 PERMISSION_DENIED with scope reason",
			body:           `{"error":{"code":7,"status":"PERMISSION_DENIED","message":"insufficient scopes","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			wantFound:      true,
			wantCode:       7,
			wantStatus:     "PERMISSION_DENIED",
			wantScope:      true,
			wantMappedHTTP: http.StatusForbidden,
		},
		{
			name:           "array-wrapped envelope canonical code 16 UNAUTHENTICATED",
			body:           `[{"error":{"code":16,"status":"UNAUTHENTICATED","message":"invalid token"}}]`,
			wantFound:      true,
			wantCode:       16,
			wantStatus:     "UNAUTHENTICATED",
			wantScope:      false,
			wantMappedHTTP: http.StatusUnauthorized,
		},
		{
			name:           "explicit HTTP error code preserved",
			body:           `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}`,
			wantFound:      true,
			wantCode:       429,
			wantStatus:     "RESOURCE_EXHAUSTED",
			wantScope:      false,
			wantMappedHTTP: http.StatusTooManyRequests,
		},
		{
			name:           "only scope reason present falls back to 403",
			body:           `[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
			wantFound:      true,
			wantCode:       0,
			wantStatus:     "",
			wantScope:      true,
			wantMappedHTTP: http.StatusForbidden,
		},
		{
			name:           "oauth string invalid_scope",
			body:           `{"error":"invalid_scope"}`,
			wantFound:      true,
			wantCode:       http.StatusBadRequest,
			wantStatus:     "INVALID_SCOPE",
			wantScope:      true,
			wantMappedHTTP: http.StatusBadRequest,
		},
		{
			name:      "empty error object ignored",
			body:      `{"error":{}}`,
			wantFound: false,
		},
		{
			name:      "normal catalog response ignored",
			body:      `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`,
			wantFound: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, found := parseAntigravityGoogleRPCError([]byte(tc.body))
			if found != tc.wantFound {
				t.Fatalf("parseAntigravityGoogleRPCError() found = %v, want %v", found, tc.wantFound)
			}
			if !found {
				return
			}
			if got.Code != tc.wantCode || got.Status != tc.wantStatus || got.IsScopeInsufficient != tc.wantScope {
				t.Fatalf("got %+v, want code=%d status=%q scope=%v", got, tc.wantCode, tc.wantStatus, tc.wantScope)
			}
			if mapped := mapAntigravityGoogleRPCErrorToHTTPCode(got.Code, got.Status, got.IsScopeInsufficient); mapped != tc.wantMappedHTTP {
				t.Fatalf("mapped HTTP code = %d, want %d", mapped, tc.wantMappedHTTP)
			}
		})
	}

	// Verify HTTP 200 in-band RPC error is detected by v1internal:fetchAvailableModels probe.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `[{"error":{"code":16,"status":"UNAUTHENTICATED","message":"expired"}}]`)
	}))
	t.Cleanup(srv.Close)
	rt := &Runtime{}
	_, status := rt.probeAntigravityModelCapabilityHints(t.Context(), &coreauth.Auth{}, []string{srv.URL}, "", "tok", "ua")
	if status != antigravityProbeStatusAuthError {
		t.Fatalf("v1internal HTTP 200 in-band UNAUTHENTICATED status = %v, want AuthError", status)
	}
}

func TestAntigravityAICodeErrorInfoDomainDoesNotEraseDenial(t *testing.T) {
	const (
		location = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","domain":"aicode.googleapis.com","metadata":{"detected_location":"canonical"}}`
		scope    = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"other.googleapis.com"}`
		tos      = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"other.googleapis.com"}`
	)
	for _, details := range []string{scope + "," + location, location + "," + scope} {
		body := []byte(`{"error":{"details":[` + details + `]}}`)
		got, ok := parseAntigravityGoogleRPCError(body)
		if !ok || got.IsScopeInsufficient || !got.IsLocationNotEligible || got.DetectedLocation != "canonical" {
			t.Fatalf("canonical location not preferred: %+v", got)
		}
	}
	body := []byte(`[{"error":{"details":[` + location + `]}},{"response":{"error":{"details":[` + tos + `]}}}]`)
	got, ok := parseAntigravityGoogleRPCError(body)
	if !ok || !got.HasStrictDenial || got.StrictDenialReason != "TOS_VIOLATION" || got.IsScopeInsufficient || got.IsLocationNotEligible || got.DetectedLocation != "" {
		t.Fatalf("canonical location masked denial: %+v", got)
	}
}

func TestAntigravityAICodeHostExclusionNormalization(t *testing.T) {
	if !isAntigravityAICodeHost("https://aicode.googleapis.com") ||
		!isAntigravityAICodeHost("https://businessaicode.googleapis.com:443/") ||
		!isAntigravityAICodeHost("https://preprod-aicode.sandbox.googleapis.com.") ||
		!isAntigravityAICodeHost("https://staging-aicode.sandbox.googleapis.com") {
		t.Fatal("expected known Google AICode hosts to match")
	}

	// IPv4-mapped IPv6 and leading-zero port canonicalization.
	if !matchesAntigravityAICodeTargetHost("https://[::ffff:127.0.0.1]:08443", "https://127.0.0.1:8443") {
		t.Fatal("expected IPv4-mapped IPv6 + leading-zero port to match custom AICode target")
	}
	if matchesAntigravityAICodeTargetHost("https://127.0.0.1:9443", "https://127.0.0.1:8443") {
		t.Fatal("different loopback ports must not match")
	}

	// IDNA / Punycode + trailing dot normalization.
	if !matchesAntigravityAICodeTargetHost("https://bücher.example.com.", "https://xn--bcher-kva.example.com") {
		t.Fatal("expected IDNA Unicode host and Punycode host to match")
	}

	// Filtering strips known AICode hosts and custom AICode target, falling back to daily CCPA URL when all excluded.
	filtered := filterAntigravityNonAICodeBaseURLs(
		[]string{
			"https://aicode.googleapis.com",
			"https://[::ffff:127.0.0.1]:08443",
			"https://daily-ccpa.example.com",
		},
		"https://127.0.0.1:8443",
		antigravityModelBaseURLDaily,
	)
	if len(filtered) != 1 || filtered[0] != "https://daily-ccpa.example.com" {
		t.Fatalf("filtered URLs = %v, want [https://daily-ccpa.example.com]", filtered)
	}

	allExcluded := filterAntigravityNonAICodeBaseURLs(
		[]string{"https://aicode.googleapis.com", "https://127.0.0.1:8443"},
		"https://127.0.0.1:8443",
		antigravityModelBaseURLDaily,
	)
	if len(allExcluded) != 1 || allExcluded[0] != antigravityModelBaseURLDaily {
		t.Fatalf("fallback URLs = %v, want [%s]", allExcluded, antigravityModelBaseURLDaily)
	}
}

func TestAntigravityV1AlphaFullProbeCapabilitiesKVSchemaAndPersistence(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	now := time.Unix(1_750_000_000, 0).UTC()
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var (
		mu              sync.Mutex
		tokenScope      string
		tokenClientID   string
		gotQuotaHeader  string
		configCalls     atomic.Int32
		licenseCalls    atomic.Int32
		tokenCalls      atomic.Int32
		v1internalCalls atomic.Int32
		licensesBody    atomic.Value
	)
	licensesBody.Store(`{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Ultra"}]}`)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v1internalCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok-v1internal" {
			http.Error(w, "wrong token for v1internal", http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, `{
			"models": {
				"gemini-3-pro": {
					"model": "MODEL_GEMINI_3_PRO",
					"supportsAdaptiveThinking": true,
					"supportsThoughtCirculation": true
				},
				"legacy-only": {"model": "MODEL_LEGACY", "supportsAdaptiveThinking": true}
			},
			"webSearchModelIds": ["gemini-3-pro"]
		}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		if errForm := r.ParseForm(); errForm != nil {
			http.Error(w, errForm.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		tokenScope = r.Form.Get("scope")
		tokenClientID = r.Form.Get("client_id")
		mu.Unlock()
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode-downscoped","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-aicode-downscoped" {
			http.Error(w, "wrong downscoped token", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		gotQuotaHeader = r.Header.Get("X-Goog-User-Project")
		mu.Unlock()
		switch r.URL.Path {
		case antigravityAICodeFetchConfigPath:
			configCalls.Add(1)
			_, _ = fmt.Fprint(w, `{
				"experimentConfig": {
					"experimentFlags": [
						{"name": "use-aicode-jetski-endpoint", "boolValue": true},
						{"name": "use-aicode-fetch-licenses", "boolValue": true},
						{"name": "use-aicode-preprod-endpoint", "boolValue": false}
					]
				},
				"availableExperiences": [
					{
						"name": "exp-agent-main",
						"model": {
							"modelId": "gemini-3-pro",
							"supportsAdaptiveThinking": true,
							"supportsThoughtCirculation": true,
							"supportsDeferredToolLoading": true,
							"supportedFeatures": ["SEARCH_AS_A_TOOL"]
						},
						"surfaceConfig": {
							"clientModelEnumName": "MODEL_GEMINI_3_PRO",
							"disabled": false
						}
					},
					{
						"name": "exp-disabled-surface",
						"model": {"modelId": "disabled-model-1"},
						"surfaceConfig": {"disabled": true}
					},
					{
						"name": "exp-disabled-model",
						"model": {"modelId": "disabled-model-2", "disabled": true},
						"surfaceConfig": {"disabled": false}
					}
				],
				"availableModels": [
					{
						"modelId": "gemini-3-flash",
						"supportsAdaptiveThinking": true,
						"supportsThoughtCirculation": false,
						"supportsDeferredToolLoading": true
					}
				],
				"agySurfaceConfig": {
					"imageGenerationExperiences": {"experienceNames": [" exp-img ", "", "exp-disabled-surface"], "defaultExperience": " exp-img "},
					"commitMessageExperiences": {"experienceNames": ["exp-commit"], "defaultExperience": "exp-commit"},
					"webSearchExperiences": {"experienceNames": ["exp-search"], "defaultExperience": "exp-search"},
					"agentExperiences": {"experienceNames": ["exp-agent-main", "exp-disabled-model"], "defaultExperience": "exp-agent-main"},
					"tieredFlashLiteExperiences": {"experienceNames": ["exp-lite"], "defaultExperience": "exp-lite"},
					"tieredFlashExperiences": {"experienceNames": ["exp-flash"], "defaultExperience": "exp-flash"},
					"tieredProExperiences": {"experienceNames": ["exp-pro"], "defaultExperience": "exp-pro"},
					"audioTranscriptionExperiences": {"experienceNames": ["exp-audio"], "defaultExperience": "exp-disabled-surface"}
				}
			}`)
		case antigravityAICodeFetchLicensesPath:
			licenseCalls.Add(1)
			_, _ = fmt.Fprint(w, licensesBody.Load().(string))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(aicodeSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

	const id = "ag-v1alpha-full"
	full := &coreauth.Auth{
		ID:        id,
		Provider:  "antigravity",
		Status:    coreauth.StatusActive,
		CreatedAt: time.Unix(300, 0),
		Attributes: map[string]string{
			"base_urls":     aicodeSrv.URL + "," + v1internalSrv.URL,
			"quota_project": "projects/my-quota-proj",
		},
		Metadata: map[string]any{
			"access_token":  "tok-v1internal",
			"refresh_token": "ref-secret-1",
			"project_id":    "proj-1",
		},
	}
	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: full.Clone()},
			full:    map[string]*coreauth.Auth{id: full.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
	rt.WaitAntigravityProbes()

	if v1internalCalls.Load() != 1 || tokenCalls.Load() != 1 || configCalls.Load() != 1 || licenseCalls.Load() != 1 {
		t.Fatalf("calls v1internal=%d token=%d config=%d licenses=%d, want 1,1,1,1",
			v1internalCalls.Load(), tokenCalls.Load(), configCalls.Load(), licenseCalls.Load())
	}
	mu.Lock()
	gotScope, gotCID, gotQP := tokenScope, tokenClientID, gotQuotaHeader
	mu.Unlock()
	if gotScope != agauth.AICodeScope || gotCID != sdkgrant.AntigravityAICodeGrantForm("").Get("client_id") {
		t.Fatalf("token exchange scope=%q client_id=%q, want %q / %q", gotScope, gotCID, agauth.AICodeScope, sdkgrant.AntigravityAICodeGrantForm("").Get("client_id"))
	}
	if gotQP != "my-quota-proj" {
		t.Fatalf("X-Goog-User-Project = %q, want my-quota-proj", gotQP)
	}

	// Verify exact CPA KV JSON schema keys and normalized values.
	if len(adapter.raw) == 0 {
		t.Fatal("expected KV snapshot to be written")
	}
	root := ojson.ParseBytes(adapter.raw)
	if got := root.Get("aicodeExperiences.gemini-3-pro").String(); got != "exp-agent-main" {
		t.Fatalf("KV aicodeExperiences.gemini-3-pro = %q, want exp-agent-main (raw=%s)", got, adapter.raw)
	}
	if root.Get("aicodeExperiences.disabled-model-1").Exists() || root.Get("aicodeExperiences.disabled-model-2").Exists() {
		t.Fatalf("disabled experiences leaked into KV: %s", adapter.raw)
	}
	if got := root.Get("aicodeUserTier").String(); got != "g1-ultra-tier" {
		t.Fatalf("KV aicodeUserTier = %q, want g1-ultra-tier", got)
	}
	wantEndpointFP := antigravityAICodeEndpointFingerprint(aicodeSrv.URL)
	if got := root.Get("aicodeUserTierEndpoint").String(); got != wantEndpointFP || !strings.HasPrefix(got, "sha256:") {
		t.Fatalf("KV aicodeUserTierEndpoint = %q, want %q", got, wantEndpointFP)
	}
	if strings.Contains(string(adapter.raw), aicodeSrv.URL) {
		t.Fatalf("KV snapshot leaked raw AICode endpoint URL: %s", adapter.raw)
	}
	if root.Get("aicodeFlagsLoaded").Type != ojson.True {
		t.Fatalf("KV aicodeFlagsLoaded != true: %s", adapter.raw)
	}
	if root.Get("aicodeExperimentFlags.use-aicode-jetski-endpoint").Type != ojson.True {
		t.Fatalf("KV flag use-aicode-jetski-endpoint != true: %s", adapter.raw)
	}
	if root.Get("aicodeExperimentFlags.use-aicode-preprod-endpoint").Type != ojson.False {
		t.Fatalf("KV flag use-aicode-preprod-endpoint != false: %s", adapter.raw)
	}
	wantRouteFP := antigravitySnapshotRouteFingerprintForMode(full, config.AntigravityAICodeEndpointModeAuto)
	if got := root.Get("routeFingerprint").String(); got != wantRouteFP {
		t.Fatalf("KV routeFingerprint = %q, want %q", got, wantRouteFP)
	}

	// Verify all 8 proto camelCase surface config groups and disabled filtering.
	sc := root.Get("aicodeSurfaceConfig")
	for _, key := range []string{
		"imageGenerationExperiences",
		"commitMessageExperiences",
		"webSearchExperiences",
		"agentExperiences",
		"tieredFlashLiteExperiences",
		"tieredFlashExperiences",
		"tieredProExperiences",
		"audioTranscriptionExperiences",
	} {
		if !sc.Get(key).IsObject() {
			t.Fatalf("KV aicodeSurfaceConfig missing %q: %s", key, sc.Raw)
		}
	}
	imgNames := sc.Get("imageGenerationExperiences.experienceNames").Array()
	if len(imgNames) != 1 || imgNames[0].String() != "exp-img" {
		t.Fatalf("imageGenerationExperiences.experienceNames = %s, want [\"exp-img\"]", sc.Get("imageGenerationExperiences").Raw)
	}
	if sc.Get("audioTranscriptionExperiences.defaultExperience").Exists() {
		t.Fatalf("disabled defaultExperience was not filtered out: %s", sc.Get("audioTranscriptionExperiences").Raw)
	}

	// Verify ModelDetails capabilities and persistence round-trip + backward compatibility.
	cached := rt.cachedAntigravityHints(full)
	if _, leaked := cached.ModelIDs["legacy-only"]; leaked || root.Get("models.legacy-only").Exists() {
		t.Fatal("v1internal-only model leaked into the selected v1alpha catalog")
	}
	if _, leaked := cached.AdaptiveThinkingModelIDs["legacy-only"]; leaked {
		t.Fatal("v1internal-only capability leaked into the selected v1alpha catalog")
	}
	if _, ok := cached.AdaptiveThinkingModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("missing AdaptiveThinkingModelIDs[gemini-3-pro]: %+v", cached.AdaptiveThinkingModelIDs)
	}
	if _, ok := cached.AdaptiveThinkingModelIDs["gemini-3-flash"]; !ok {
		t.Fatalf("missing AdaptiveThinkingModelIDs[gemini-3-flash]: %+v", cached.AdaptiveThinkingModelIDs)
	}
	if _, ok := cached.ThoughtCirculationModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("missing ThoughtCirculationModelIDs[gemini-3-pro]: %+v", cached.ThoughtCirculationModelIDs)
	}
	if _, ok := cached.DeferredToolLoadingModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("missing DeferredToolLoadingModelIDs[gemini-3-pro]: %+v", cached.DeferredToolLoadingModelIDs)
	}
	if _, ok := cached.DeferredToolLoadingModelIDs["gemini-3-flash"]; !ok {
		t.Fatalf("missing DeferredToolLoadingModelIDs[gemini-3-flash]: %+v", cached.DeferredToolLoadingModelIDs)
	}

	// Verify defensive clone on hints.
	cloned := cached.clone()
	cloned.AdaptiveThinkingModelIDs["mutated"] = struct{}{}
	cloned.AICodeExperimentFlags["mutated"] = true
	if _, leaked := cached.AdaptiveThinkingModelIDs["mutated"]; leaked {
		t.Fatal("hints.clone() aliased AdaptiveThinkingModelIDs")
	}
	if cached.AICodeExperimentFlags["mutated"] {
		t.Fatal("hints.clone() aliased AICodeExperimentFlags")
	}

	// Verify persisted metadata round-trip and backward compatibility with old persisted JSON.
	adapter.mu.Lock()
	persistedMeta := maps.Clone(adapter.full[id].Metadata)
	adapter.mu.Unlock()
	restored, okRestored := parsePersistedAntigravityCapabilityHints(persistedMeta, "proj-1", v1internalSrv.URL)
	if !okRestored {
		t.Fatal("parsePersistedAntigravityCapabilityHints() returned false")
	}
	if _, ok := restored.DeferredToolLoadingModelIDs["gemini-3-flash"]; !ok || !restored.AICodeFlagsLoaded || restored.AICodeUserTier != "g1-ultra-tier" {
		t.Fatalf("restored hints missing extended fields: %+v", restored)
	}
	legacyMeta := map[string]any{
		antigravityPersistedHintsMetaKey: map[string]any{
			"project_id":           "proj-1",
			"endpoint":             v1internalSrv.URL,
			"model_ids":            []any{"gemini-3-flash"},
			"web_search_model_ids": []any{"gemini-3-flash"},
		},
	}
	legacyHints, okLegacy := parsePersistedAntigravityCapabilityHints(legacyMeta, "proj-1", v1internalSrv.URL)
	if !okLegacy || len(legacyHints.ModelIDs) != 1 {
		t.Fatalf("legacy persisted hints failed backward-compat parse: ok=%v hints=%+v", okLegacy, legacyHints)
	}

	// An empty license response fails validation and must not replace a verified snapshot.
	licensesBody.Store(`{"licenses":[]}`)
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	_, refreshed := rt.fetchAntigravityModelCapabilityHints(t.Context(), full)
	if refreshed.revision != cached.revision || refreshed.AICodeUserTier != "g1-ultra-tier" || refreshed.AICodeUserTierEndpoint != wantEndpointFP || !refreshed.AICodeFlagsLoaded {
		t.Fatalf("empty licenses replaced the verified catalog: %+v", refreshed)
	}
	if licenseCalls.Load() != 2 {
		t.Fatalf("expected second fetchLicenses call, got %d", licenseCalls.Load())
	}
	// A valid non-empty userTier updates aicodeUserTier cleanly.
	licensesBody.Store(`{"licenses":[{"userTier":"free-tier"}]}`)
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	_, updated := rt.fetchAntigravityModelCapabilityHints(t.Context(), full)
	if updated.AICodeUserTier != "free-tier" {
		t.Fatalf("valid fetchLicenses did not update userTier: tier=%q ep=%q", updated.AICodeUserTier, updated.AICodeUserTierEndpoint)
	}
	if licenseCalls.Load() != 3 {
		t.Fatalf("expected third fetchLicenses call, got %d", licenseCalls.Load())
	}
}

func TestAntigravityV1AlphaFetchLicensesGatingInAutoVsV1Alpha(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	var licenseCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case antigravityAICodeFetchConfigPath:
			_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-fetch-licenses","boolValue":false}]},"availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"],"defaultExperience":"exp-flash"}}}`)
		case antigravityAICodeFetchLicensesPath:
			licenseCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(aicodeSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

	auth := &coreauth.Auth{
		ID:         "ag-license-gate",
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": v1internalSrv.URL},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
		},
	}

	// auto mode with use-aicode-fetch-licenses=false must NOT call fetchLicenses.
	rtAuto := &Runtime{
		cfg: &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		},
	}
	_, hintsAuto := rtAuto.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if !hintsAuto.AICodeFlagsLoaded || licenseCalls.Load() != 0 {
		t.Fatalf("auto mode with flag=false: loaded=%v licenseCalls=%d, want true / 0", hintsAuto.AICodeFlagsLoaded, licenseCalls.Load())
	}

	// v1alpha mode MUST call fetchLicenses even when flag=false.
	rtV1Alpha := &Runtime{
		cfg: &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		},
	}
	_, hintsV1Alpha := rtV1Alpha.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if hintsV1Alpha.AICodeUserTier != "g1-pro-tier" || licenseCalls.Load() != 1 {
		t.Fatalf("v1alpha mode: tier=%q licenseCalls=%d, want g1-pro-tier / 1", hintsV1Alpha.AICodeUserTier, licenseCalls.Load())
	}
}

func TestAntigravityV1AlphaProdPreprodConsistencyAndTierProvenanceIsolation(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	now := time.Unix(1_760_000_000, 0).UTC()
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var (
		prodPreprodFlag     atomic.Bool
		preprodFlagResponse atomic.Int32 // 0=true, 1=false(contradictory), 2=503
		preprodLicFail      atomic.Bool
		prodLicenseCalls    atomic.Int32
		preprodLicenseCalls atomic.Int32
	)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-pro":{"model":"MODEL_PRO"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	prodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case antigravityAICodeFetchConfigPath:
			_, _ = fmt.Fprintf(w, `{
				"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":%t},{"name":"use-aicode-jetski-endpoint","boolValue":true}]},
				"availableExperiences":[{"name":"exp-prod","model":{"modelId":"gemini-3-pro"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_PRO"}}],
				"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-prod"],"defaultExperience":"exp-prod"}}
			}`, prodPreprodFlag.Load())
		case antigravityAICodeFetchLicensesPath:
			prodLicenseCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"prod-tier"}]}`)
		}
	}))
	t.Cleanup(prodSrv.Close)

	preprodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case antigravityAICodeFetchConfigPath:
			switch preprodFlagResponse.Load() {
			case 1:
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":false}]}}`)
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				_, _ = fmt.Fprint(w, `{
					"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-jetski-endpoint","boolValue":false}]},
					"availableExperiences":[{"name":"exp-preprod","model":{"modelId":"gemini-3-pro"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_PRO"}}],
					"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-preprod"],"defaultExperience":"exp-preprod"}}
				}`)
			}
		case antigravityAICodeFetchLicensesPath:
			preprodLicenseCalls.Add(1)
			if preprodLicFail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"preprod-tier"}]}`)
		}
	}))
	t.Cleanup(preprodSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	origProdEP := antigravityAICodeProdEndpoint
	origPreprodEP := antigravityAICodePreprodEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	antigravityAICodeProdEndpoint = prodSrv.URL
	antigravityAICodePreprodEndpoint = preprodSrv.URL
	t.Cleanup(func() {
		antigravityAICodeTokenEndpoint = origTokenEP
		antigravityAICodeProdEndpoint = origProdEP
		antigravityAICodePreprodEndpoint = origPreprodEP
	})

	rt := &Runtime{
		cfg: &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		},
	}
	auth := &coreauth.Auth{
		ID:         "ag-preprod-test",
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": v1internalSrv.URL},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
		},
	}

	// Step 1: Prod returns preprod=false -> adopts prod config and prod-tier.
	prodPreprodFlag.Store(false)
	_, h1 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h1.AICodeExperiences["gemini-3-pro"] != "exp-prod" || h1.AICodeUserTier != "prod-tier" || prodLicenseCalls.Load() != 1 || preprodLicenseCalls.Load() != 0 {
		t.Fatalf("step 1 prod hints = %+v (prodLic=%d preprodLic=%d)", h1, prodLicenseCalls.Load(), preprodLicenseCalls.Load())
	}

	// Step 2: Prod returns preprod=true, preprod returns contradictory preprod=false -> treated as transient, preserves prior prod snapshot!
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	prodPreprodFlag.Store(true)
	preprodFlagResponse.Store(1)
	_, h2 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h2.AICodeExperiences["gemini-3-pro"] != "exp-prod" || h2.AICodeUserTier != "prod-tier" || preprodLicenseCalls.Load() != 0 {
		t.Fatalf("step 2 contradictory preprod should preserve prior snapshot, got %+v (preprodLic=%d)", h2, preprodLicenseCalls.Load())
	}

	// Step 2b: Prod returns preprod=true, preprod returns 503 -> also treated as transient and preserves prior prod snapshot!
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	preprodFlagResponse.Store(2)
	_, h2b := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h2b.AICodeExperiences["gemini-3-pro"] != "exp-prod" || h2b.AICodeUserTier != "prod-tier" || preprodLicenseCalls.Load() != 0 {
		t.Fatalf("step 2b preprod 503 should preserve prior snapshot, got %+v (preprodLic=%d)", h2b, preprodLicenseCalls.Load())
	}

	// Step 3: Preprod confirms preprod=true, but preprod fetchLicenses fails transiently ->
	// MUST adopt preprod config AND MUST NOT reuse prod's userTier across endpoints (provenance isolation)!
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	preprodFlagResponse.Store(0)
	preprodLicFail.Store(true)
	_, h3 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h3.AICodeExperiences["gemini-3-pro"] != "exp-preprod" || h3.AICodeUserTier != "" || preprodLicenseCalls.Load() != 1 {
		t.Fatalf("step 3 preprod provenance isolation failed: exp=%q tier=%q preprodLic=%d", h3.AICodeExperiences["gemini-3-pro"], h3.AICodeUserTier, preprodLicenseCalls.Load())
	}

	// Step 4: Preprod fetchLicenses succeeds -> sets preprod-tier; then transient failure preserves preprod-tier (same endpoint).
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	preprodLicFail.Store(false)
	_, h4 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h4.AICodeUserTier != "preprod-tier" || h4.AICodeUserTierEndpoint != antigravityAICodeEndpointFingerprint(preprodSrv.URL) {
		t.Fatalf("step 4 preprod tier = %q ep = %q", h4.AICodeUserTier, h4.AICodeUserTierEndpoint)
	}
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	preprodLicFail.Store(true)
	_, h5 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h5.AICodeUserTier != "preprod-tier" {
		t.Fatalf("step 5 same-endpoint transient fetchLicenses failure did not preserve preprod-tier: %+v", h5)
	}

	// Verify endpoint fingerprint strips userinfo before hashing and never exposes raw credentials.
	fpWithUserinfo := antigravityAICodeEndpointFingerprint("https://alice:topsecret@aicode.googleapis.com/")
	fpClean := antigravityAICodeEndpointFingerprint("https://aicode.googleapis.com")
	if fpWithUserinfo != fpClean || !strings.HasPrefix(fpWithUserinfo, "sha256:") || strings.Contains(fpWithUserinfo, "topsecret") {
		t.Fatalf("endpoint fingerprint did not strip userinfo: with=%q clean=%q", fpWithUserinfo, fpClean)
	}
}

func TestAntigravityV1AlphaScopeCooldownAuthoritativeEmptyAndKVSizeCap(t *testing.T) {
	t.Run("scope insufficient stops publication throughout the cooldown", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Unix(1_770_000_000, 0).UTC()
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var (
			scopeFailMode atomic.Int32 // 0=ok, 1=fetchConfig HTTP 200 in-band scope error, 2=token invalid_scope
			tokenCalls    atomic.Int32
			configCalls   atomic.Int32
		)
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			if scopeFailMode.Load() == 2 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":"invalid_scope"}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":60,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			configCalls.Add(1)
			if scopeFailMode.Load() == 1 {
				// Return HTTP 200 in-band RPC scope error to verify end-to-end wiring.
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, `[{"error":{"code":7,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`)
				return
			}
			_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},"availableExperiences":[{"name":"exp-cached","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-cached"],"defaultExperience":"exp-cached"}}}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		rt := &Runtime{
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
			},
		}
		auth := &coreauth.Auth{
			ID:         "ag-scope-cooldown",
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-1",
				"refresh_token": "ref-1",
			},
		}

		// Initial success caches AICode metadata.
		_, h1 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if !h1.AICodeFlagsLoaded || h1.AICodeExperiences["gemini-3-flash"] != "exp-cached" {
			t.Fatalf("initial hints missing AICode metadata: %+v", h1)
		}
		if tokenCalls.Load() != 1 || configCalls.Load() != 1 {
			t.Fatalf("step 1 expected 1 token and 1 config call, got %d / %d", tokenCalls.Load(), configCalls.Load())
		}

		// Expire both capability cache and downscoped token; next call gets HTTP 200 in-band RPC scope error -> exact 1h cooldown and no catalog publication.
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		scopeFailMode.Store(1)
		_, h2 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if len(h2.ModelIDs) != 0 || h2.hasAICodeMetadata() {
			t.Fatalf("scope cooldown restored catalog permissions: %+v", h2)
		}
		if tokenCalls.Load() != 2 || configCalls.Load() != 2 {
			t.Fatalf("step 2 expected 2 token and 2 config calls, got %d / %d", tokenCalls.Load(), configCalls.Load())
		}

		// Force capability cache expiry while still inside the 1h scope cooldown window (30m later): zero additional token/config calls and no restored permissions.
		now = now.Add(30 * time.Minute)
		antigravityCapabilityMu.Lock()
		for k, e := range antigravityCapabilityCache {
			e.expiresAt = time.Time{}
			antigravityCapabilityCache[k] = e
		}
		antigravityCapabilityMu.Unlock()
		_, h3 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if tokenCalls.Load() != 2 || configCalls.Load() != 2 {
			t.Fatalf("cooldown bypassed: tokenCalls=%d/2 configCalls=%d/2", tokenCalls.Load(), configCalls.Load())
		}
		if len(h3.ModelIDs) != 0 || h3.hasAICodeMetadata() {
			t.Fatalf("during cooldown catalog permissions were restored: %+v", h3)
		}

		// Advance past the 1h cooldown and capability cache TTL: retries and succeeds.
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		scopeFailMode.Store(0)
		_, h4 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if tokenCalls.Load() != 3 || configCalls.Load() != 3 || !h4.AICodeFlagsLoaded {
			t.Fatalf("after 1h cooldown did not retry: tokenCalls=%d want 3, configCalls=%d want 3", tokenCalls.Load(), configCalls.Load())
		}
	})

	t.Run("TOS violation skip and no refresh token skip", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		var tokenCalls, aicodeCalls, v1internalCalls atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			aicodeCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(aicodeSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v1internalCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		rt := &Runtime{
			cfg: &config.Config{
				Antigravity: config.AntigravityConfig{
					AICodeEndpointMode:        config.AntigravityAICodeEndpointModeV1Alpha,
					SkipRefreshOnTOSViolation: true,
				},
			},
		}

		noRefresh := &coreauth.Auth{
			ID:         "ag-no-refresh",
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata:   map[string]any{"access_token": "tok-1"},
		}
		_, hNoRef := rt.fetchAntigravityModelCapabilityHints(t.Context(), noRefresh)
		if len(hNoRef.ModelIDs) != 0 || hNoRef.hasAICodeMetadata() {
			t.Fatalf("explicit v1alpha published a catalog without a refresh grant: %+v", hNoRef)
		}

		tosAuth := &coreauth.Auth{
			ID:         "ag-tos-violation",
			Provider:   "antigravity",
			Disabled:   false,
			Status:     coreauth.StatusError,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-2",
				"refresh_token": "ref-2",
				"tos_violation": true,
			},
		}
		if !skipAntigravityAICodeProbeForTOS(tosAuth, rt.cfg) {
			t.Fatalf("expected skipAntigravityAICodeProbeForTOS to return true for TOS-violated auth")
		}
		_, hTOS := rt.fetchAntigravityModelCapabilityHints(t.Context(), tosAuth)
		if len(hTOS.ModelIDs) != 0 || hTOS.hasAICodeMetadata() || v1internalCalls.Load() != 0 {
			t.Fatalf("explicit v1alpha published or probed v1internal after denial: %+v, calls=%d", hTOS, v1internalCalls.Load())
		}

		// An access-token-only credential can still use an intentionally selected v1internal route.
		legacy := &Runtime{cfg: &config.Config{Antigravity: config.AntigravityConfig{
			AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal,
		}}}
		_, hLegacy := legacy.fetchAntigravityModelCapabilityHints(t.Context(), noRefresh)
		if _, ok := hLegacy.ModelIDs["gemini-3-flash"]; !ok || v1internalCalls.Load() != 1 || hLegacy.hasAICodeMetadata() {
			t.Fatalf("direct v1internal did not return its catalog: %+v, calls=%d", hLegacy, v1internalCalls.Load())
		}
		if tokenCalls.Load() != 0 || aicodeCalls.Load() != 0 {
			t.Fatalf("expected zero v1alpha token/config calls for no-refresh and TOS-violation credentials, got %d / %d", tokenCalls.Load(), aicodeCalls.Load())
		}
	})

	t.Run("authoritative empty or all-disabled v1alpha catalog revokes stale models", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Unix(1_780_000_000, 0).UTC()
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var v1internalDown, allDisabled atomic.Bool
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if v1internalDown.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == antigravityAICodeFetchLicensesPath {
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
				return
			}
			if allDisabled.Load() {
				_, _ = fmt.Fprint(w, `{
					"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-dis","exp-replacement"]}},
					"availableExperiences":[
						{"name":"exp-dis","model":{"modelId":"gemini-3-flash","disabled":true},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH","disabled":true}},
						{"name":"exp-replacement","model":{"modelId":"gemini-3.1-flash-lite"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_1_FLASH_LITE"}}
					]
				}`)
				return
			}
			_, _ = fmt.Fprint(w, `{
				"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-ok"]}},
				"availableExperiences":[{"name":"exp-ok","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}]
			}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-auth-empty"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  time.Unix(400, 0),
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-1",
				"refresh_token": "ref-1",
			},
		}
		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rt, errRT := NewRuntime(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		})
		if errRT != nil {
			t.Fatal(errRT)
		}
		rt.SetClusterAdapter(adapter)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

		rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rt.WaitAntigravityProbes()
		if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) == 0 {
			t.Fatal("expected initial models to be registered")
		}

		// Now v1internal fails and v1alpha disables gemini-3-flash while replacing with gemini-3.1-flash-lite -> stale gemini-3-flash is revoked.
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		v1internalDown.Store(true)
		allDisabled.Store(true)
		rt.probeAndRegisterAntigravityModels(t.Context(), full, "antigravity")

		if registry.GetGlobalRegistry().ClientSupportsModel(id, "gemini-3-flash") {
			t.Fatalf("expected disabled stale gemini-3-flash to be revoked")
		}
		if !registry.GetGlobalRegistry().ClientSupportsModel(id, "gemini-3.1-flash-lite") {
			t.Fatalf("expected replacement gemini-3.1-flash-lite to be registered")
		}
		if !ojson.GetBytes(adapter.raw, "models").IsObject() {
			t.Fatalf("expected KV models to be JSON object, got %s", adapter.raw)
		}
	})

	t.Run("oversized KV snapshot above 2 MiB is rejected without clobbering prior valid snapshot", func(t *testing.T) {
		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
		}
		rt := &Runtime{cfg: &config.Config{}, clusterAdapter: adapter}
		const (
			authID = "ag-kv-cap"
			scope  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		)
		okFirst := rt.storeAntigravityModelEnums(t.Context(), authID, scope, &antigravityModelEnumPublication{
			version: 1,
			models:  map[string]string{"gemini-3-flash": "MODEL_FLASH"},
		})
		if !okFirst || adapter.writes != 1 {
			t.Fatalf("initial KV write failed: ok=%v writes=%d", okFirst, adapter.writes)
		}
		prevRaw := append([]byte(nil), adapter.raw...)

		hugeModels := make(map[string]string, 12000)
		val := strings.Repeat("M", 200)
		for i := range 12000 {
			hugeModels[fmt.Sprintf("model-%06d", i)] = val
		}
		okHuge := rt.storeAntigravityModelEnums(t.Context(), authID, scope, &antigravityModelEnumPublication{
			version: 2,
			models:  hugeModels,
		})
		if okHuge {
			t.Fatal("oversized (> 2 MiB) KV snapshot should have been rejected")
		}
		if adapter.writes != 1 || string(adapter.raw) != string(prevRaw) {
			t.Fatalf("oversized write clobbered prior KV snapshot: writes=%d", adapter.writes)
		}
	})
}

func TestRuntimeLookupAntigravityAICodeFlags(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{
			"experimentConfig": {
				"experimentFlags": [
					{"name": "use-aicode-jetski-endpoint", "boolValue": true},
					{"name": "use-aicode-fetch-licenses", "boolValue": false}
				]
			},
			"availableExperiences": [{"name": "exp-flash", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_GEMINI_3_FLASH"}}],
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-flash"], "defaultExperience": "exp-flash"}}
		}`)
	}))
	t.Cleanup(aicodeSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

	const id = "ag-flags-lookup"
	full := &coreauth.Auth{
		ID:        id,
		Provider:  "antigravity",
		Status:    coreauth.StatusActive,
		CreatedAt: time.Unix(500, 0),
		Attributes: map[string]string{"base_url": v1internalSrv.URL,
			"quota_project": "proj-a",
		},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
		},
	}
	minimal := full.Clone()
	minimal.RuntimeProjection = true
	delete(minimal.Metadata, "access_token")
	delete(minimal.Metadata, "refresh_token")

	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: minimal.Clone()},
			full:    map[string]*coreauth.Auth{id: full.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	// Before probe: unloaded.
	if flags, loaded := rt.LookupAntigravityAICodeFlags(t.Context(), full); loaded || flags != nil {
		t.Fatalf("before probe: flags=%v loaded=%v, want nil/false", flags, loaded)
	}

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), minimal.Clone())
	rt.WaitAntigravityProbes()

	// Matching credential/route returns defensive cloned flags + loaded=true.
	flags, loaded := rt.LookupAntigravityAICodeFlags(t.Context(), full)
	if !loaded || !flags["use-aicode-jetski-endpoint"] || flags["use-aicode-fetch-licenses"] {
		t.Fatalf("LookupAntigravityAICodeFlags() = (%v, %v), want jetski=true fetchLicenses=false loaded=true", flags, loaded)
	}
	flags["use-aicode-jetski-endpoint"] = false
	flags2, loaded2 := rt.LookupAntigravityAICodeFlags(t.Context(), full)
	if !loaded2 || !flags2["use-aicode-jetski-endpoint"] {
		t.Fatalf("returned flags map was not defensively cloned: %v", flags2)
	}

	// Minimal RuntimeProjection hydrates full credential via clusterAdapter and succeeds.
	minFlags, minLoaded := rt.LookupAntigravityAICodeFlags(t.Context(), minimal)
	if !minLoaded || !minFlags["use-aicode-jetski-endpoint"] {
		t.Fatalf("minimal projection lookup failed: (%v, %v)", minFlags, minLoaded)
	}

	// Cold in-memory cache falls back cleanly to verified KV snapshot!
	resetAntigravityCapabilityCache()
	kvFlags, kvLoaded := rt.LookupAntigravityAICodeFlags(t.Context(), full)
	if !kvLoaded || !kvFlags["use-aicode-jetski-endpoint"] {
		t.Fatalf("KV fallback lookup failed: (%v, %v)", kvFlags, kvLoaded)
	}
	wantKey := fmt.Sprintf("%s%x:%s", antigravityModelEnumKeyPrefix, sha256.Sum256([]byte(id)), antigravityModelEnumScopeForMode(full, config.AntigravityAICodeEndpointModeAuto))
	if adapter.key != wantKey {
		t.Fatalf("KV key = %q, want %q", adapter.key, wantKey)
	}

	// Mismatched credential grant (different refresh_token) returns (nil, false).
	diffGrant := full.Clone()
	diffGrant.Metadata["refresh_token"] = "ref-other"
	if gotFlags, gotLoaded := rt.LookupAntigravityAICodeFlags(t.Context(), diffGrant); gotLoaded || gotFlags != nil {
		t.Fatalf("mismatched grant lookup = (%v, %v), want nil/false", gotFlags, gotLoaded)
	}

	// Mismatched quota_project (route change) returns (nil, false).
	diffRoute := full.Clone()
	diffRoute.Attributes["quota_project"] = "proj-b"
	if gotFlags, gotLoaded := rt.LookupAntigravityAICodeFlags(t.Context(), diffRoute); gotLoaded || gotFlags != nil {
		t.Fatalf("mismatched quota_project lookup = (%v, %v), want nil/false", gotFlags, gotLoaded)
	}

	// Disabled credential returns (nil, false).
	disabled := full.Clone()
	disabled.Disabled = true
	if gotFlags, gotLoaded := rt.LookupAntigravityAICodeFlags(t.Context(), disabled); gotLoaded || gotFlags != nil {
		t.Fatalf("disabled credential lookup = (%v, %v), want nil/false", gotFlags, gotLoaded)
	}

	// Mode switched to v1internal (route mismatch) returns (nil, false).
	rt.cfgMu.Lock()
	rt.cfg.Antigravity.AICodeEndpointMode = config.AntigravityAICodeEndpointModeV1Internal
	rt.cfgMu.Unlock()
	if gotFlags, gotLoaded := rt.LookupAntigravityAICodeFlags(t.Context(), full); gotLoaded || gotFlags != nil {
		t.Fatalf("v1internal mode lookup = (%v, %v), want nil/false", gotFlags, gotLoaded)
	}
}

func TestAntigravityPersistedHintsRoundTripIncludesExtendedFields(t *testing.T) {
	endpoint := "https://daily-cloudcode-pa.googleapis.com"
	project := "proj-roundtrip"
	in := antigravityModelCapabilityHints{
		ModelIDs:                    map[string]struct{}{"gemini-3-pro": {}, "gemini-3-flash": {}},
		WebSearchModelIDs:           map[string]struct{}{"gemini-3-pro": {}},
		DeprecatedModelReroutes:     map[string]string{"gemini-2.5-pro": "gemini-3-pro"},
		DeprecatedModelEnums:        map[string]string{"gemini-2.5-pro": "MODEL_PRO"},
		AdaptiveThinkingModelIDs:    map[string]struct{}{"gemini-3-pro": {}},
		ThoughtCirculationModelIDs:  map[string]struct{}{"gemini-3-pro": {}},
		DeferredToolLoadingModelIDs: map[string]struct{}{"gemini-3-flash": {}},
		AICodeExperiences:           map[string]string{"gemini-3-pro": "exp-pro"},
		AICodeSurfaceConfig: &antigravityAICodeSurfaceConfig{
			AgentExperiences: &antigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-pro"},
				DefaultExperience: "exp-pro",
			},
		},
		AICodeUserTier:         "pro-tier",
		AICodeUserTierEndpoint: "https://aicode.googleapis.com",
		AICodeExperimentFlags:  map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
		AICodeFlagsLoaded:      true,
		aicodeKVVersion:        7,
		routeFingerprint:       "route-fp-1",
		grantFingerprint:       "grant-fp-1",
	}

	val := buildPersistedAntigravityCapabilityHintsValue(project, endpoint, in)
	if val == nil {
		t.Fatal("buildPersistedAntigravityCapabilityHintsValue returned nil")
	}
	parsed, ok := parsePersistedAntigravityCapabilityHints(map[string]any{
		antigravityPersistedHintsMetaKey: val,
	}, project, endpoint)
	if !ok {
		t.Fatal("parsePersistedAntigravityCapabilityHints returned ok=false")
	}
	if parsed.aicodeKVVersion != 7 {
		t.Fatalf("parsed.aicodeKVVersion = %d, want 7", parsed.aicodeKVVersion)
	}
	// Verify JSON round-trip (float64 numbers from unmarshaling into map[string]any).
	rawJSON, errMarshal := moegojson.Marshal(val)
	if errMarshal != nil {
		t.Fatalf("marshal persisted hints failed: %v", errMarshal)
	}
	var decodedVal map[string]any
	if errUnmarshal := moegojson.Unmarshal(rawJSON, &decodedVal); errUnmarshal != nil {
		t.Fatalf("unmarshal persisted hints failed: %v", errUnmarshal)
	}
	parsedJSON, okJSON := parsePersistedAntigravityCapabilityHints(map[string]any{
		antigravityPersistedHintsMetaKey: decodedVal,
	}, project, endpoint)
	if !okJSON || parsedJSON.aicodeKVVersion != 7 {
		t.Fatalf("JSON round-trip aicodeKVVersion = (%d, ok=%v), want (7, true)", parsedJSON.aicodeKVVersion, okJSON)
	}
	if _, okM := parsed.ModelIDs["gemini-3-pro"]; !okM {
		t.Fatalf("missing gemini-3-pro in ModelIDs: %v", parsed.ModelIDs)
	}
	if _, okA := parsed.AdaptiveThinkingModelIDs["gemini-3-pro"]; !okA {
		t.Fatalf("missing AdaptiveThinkingModelIDs: %v", parsed.AdaptiveThinkingModelIDs)
	}
	if _, okT := parsed.ThoughtCirculationModelIDs["gemini-3-pro"]; !okT {
		t.Fatalf("missing ThoughtCirculationModelIDs: %v", parsed.ThoughtCirculationModelIDs)
	}
	if _, okD := parsed.DeferredToolLoadingModelIDs["gemini-3-flash"]; !okD {
		t.Fatalf("missing DeferredToolLoadingModelIDs: %v", parsed.DeferredToolLoadingModelIDs)
	}
	if parsed.DeprecatedModelReroutes["gemini-2.5-pro"] != "gemini-3-pro" ||
		parsed.DeprecatedModelEnums["gemini-2.5-pro"] != "MODEL_PRO" {
		t.Fatalf("deprecated hints did not round-trip: reroutes=%v enums=%v", parsed.DeprecatedModelReroutes, parsed.DeprecatedModelEnums)
	}
	if parsed.AICodeExperiences["gemini-3-pro"] != "exp-pro" ||
		parsed.AICodeSurfaceConfig == nil ||
		parsed.AICodeSurfaceConfig.AgentExperiences == nil ||
		parsed.AICodeSurfaceConfig.AgentExperiences.DefaultExperience != "exp-pro" ||
		parsed.AICodeUserTier != "pro-tier" ||
		parsed.AICodeUserTierEndpoint != antigravityAICodeEndpointFingerprint("https://aicode.googleapis.com") ||
		!parsed.AICodeExperimentFlags[antigravityAICodeFlagUseJetskiEndpoint] ||
		!parsed.AICodeFlagsLoaded ||
		parsed.routeFingerprint != "route-fp-1" ||
		parsed.grantFingerprint != "grant-fp-1" {
		t.Fatalf("extended AICode fields did not round-trip cleanly: %+v", parsed)
	}
}

func TestSanitizeAuthForDownstreamStripsTopLevelAndNestedRefreshTokens(t *testing.T) {
	auth := &coreauth.Auth{
		ID:       "ag-sanitize-refresh-camel",
		Index:    "ag-sanitize-refresh-camel",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"refresh_token": "attr-secret-snake",
			"refreshToken":  "attr-secret-camel",
			"quota_project": "proj-keep",
		},
		Metadata: map[string]any{
			"access_token":  "at-keep",
			"refresh_token": "meta-secret-snake",
			"refreshToken":  "meta-secret-camel",
			"token": map[string]any{
				"access_token":  "nested-at-1",
				"refresh_token": "nested-any-snake",
				"refreshToken":  "nested-any-camel",
			},
			"Token": map[string]string{
				"access_token":  "nested-at-2",
				"refresh_token": "nested-str-snake",
				"refreshToken":  "nested-str-camel",
			},
		},
	}

	sanitized, errSanitize := SanitizeAuthForDownstream(auth, nil)
	if errSanitize != nil {
		t.Fatalf("SanitizeAuthForDownstream error = %v", errSanitize)
	}
	if sanitized.Metadata["access_token"] != "at-keep" {
		t.Fatalf("access_token = %v, want at-keep", sanitized.Metadata["access_token"])
	}
	if auth.Metadata["refreshToken"] != "meta-secret-camel" || auth.Attributes["refreshToken"] != "attr-secret-camel" {
		t.Fatal("SanitizeAuthForDownstream mutated input auth")
	}

	sanitizedJSON, errMarshal := moegojson.Marshal(sanitized)
	if errMarshal != nil {
		t.Fatalf("marshal sanitized auth error = %v", errMarshal)
	}
	dispatchPayload, errPayload := BuildRefreshPayload(auth, nil)
	if errPayload != nil {
		t.Fatalf("BuildRefreshPayload error = %v", errPayload)
	}

	forbidden := []string{
		"refresh_token",
		"refreshToken",
		"attr-secret-snake",
		"attr-secret-camel",
		"meta-secret-snake",
		"meta-secret-camel",
		"nested-any-snake",
		"nested-any-camel",
		"nested-str-snake",
		"nested-str-camel",
	}
	for _, payloadName := range []struct {
		name string
		raw  string
	}{
		{name: "sanitizedJSON", raw: string(sanitizedJSON)},
		{name: "dispatchPayload", raw: string(dispatchPayload)},
	} {
		for _, needle := range forbidden {
			if strings.Contains(payloadName.raw, needle) {
				t.Fatalf("%s leaked %q: %s", payloadName.name, needle, payloadName.raw)
			}
		}
		if !strings.Contains(payloadName.raw, "at-keep") {
			t.Fatalf("%s missing preserved access_token: %s", payloadName.name, payloadName.raw)
		}
	}
}

func TestAntigravityRouteFingerprintMatchesCPAQuotaPrecedenceAfterSanitize(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	// Exact literal replica of CPA internal/auth/antigravity/auth.go NormalizeQuotaProjectID
	// (strips at most one leading "projects/" without rejecting embedded "/").
	cpaNormalizeQuotaProjectID := func(raw string) string {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
			return ""
		}
		if len(trimmed) >= len("projects/") && strings.EqualFold(trimmed[:len("projects/")], "projects/") {
			trimmed = strings.TrimSpace(trimmed[len("projects/"):])
		}
		if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
			return ""
		}
		return trimmed
	}

	// Replica of CPA sdk/cliproxy/auth/antigravity_model_enums.go ResolveAntigravityAICodeQuotaProject
	// checking the exact 6-field order without skipping non-empty invalid values so this test also
	// verifies SanitizeAuthForDownstream deletes every invalid legacy/canonical quota project value.
	cpaQuotaForSnapshot := func(a *coreauth.Auth) string {
		if a != nil {
			if a.Attributes != nil {
				if qp := strings.TrimSpace(a.Attributes["quota_project"]); qp != "" {
					return cpaNormalizeQuotaProjectID(qp)
				}
			}
			if a.Metadata != nil {
				for _, key := range []string{"quota_project", "project_id", "quotaProject", "projectId", "project"} {
					if raw, ok := a.Metadata[key].(string); ok {
						if val := strings.TrimSpace(raw); val != "" {
							return cpaNormalizeQuotaProjectID(val)
						}
					}
				}
			}
		}
		return ""
	}
	cpaRouteFP := func(a *coreauth.Auth, mode string) string {
		if mode == config.AntigravityAICodeEndpointModeV1Internal {
			sum := sha256.Sum256([]byte(fmt.Sprintf("mode=%q", mode)))
			return fmt.Sprintf("%x", sum)
		}
		explicitBase, explicit := resolveAntigravityExplicitAICodeBaseURL(a)
		quota := cpaQuotaForSnapshot(a)
		sum := sha256.Sum256([]byte(fmt.Sprintf("mode=%q|base=%q|explicit=%t|quota=%q", mode, explicitBase, explicit, quota)))
		return fmt.Sprintf("%x", sum)
	}

	cases := []struct {
		name      string
		attrs     map[string]string
		meta      map[string]any
		wantQuota string
	}{
		{
			name:      "metadata quotaProject only resolves identically across Home and CPA",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quotaProject": "proj-legacy"},
			wantQuota: "proj-legacy",
		},
		{
			name:      "metadata projectId only resolves identically across Home and CPA",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "projectId": "my-project"},
			wantQuota: "my-project",
		},
		{
			name:      "metadata project resolves while attribute project_id is ignored",
			attrs:     map[string]string{"project_id": "attr-proj"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project": "legacy-proj"},
			wantQuota: "legacy-proj",
		},
		{
			name:      "attribute project_id alone does not populate quota project",
			attrs:     map[string]string{"project_id": "attr-proj"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref"},
			wantQuota: "",
		},
		{
			name:      "invalid metadata quotaProject dropped on sanitize and falls back to projectId",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quotaProject": "projects/projects/p", "projectId": "projects/proj-id"},
			wantQuota: "proj-id",
		},
		{
			name:      "invalid metadata quotaProject crlf and projectId space dropped on sanitize and fall back to project",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quotaProject": "proj\r\n", "projectId": "projects/ proj", "project": "proj-final"},
			wantQuota: "proj-final",
		},
		{
			name:      "metadata project_id is normalized",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project_id": "projects/my-proj", "projectId": "other"},
			wantQuota: "my-proj",
		},
		{
			name:      "metadata quota_project takes precedence over project_id",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "projects/qp-meta", "project_id": "my-proj"},
			wantQuota: "qp-meta",
		},
		{
			name:      "attribute quota_project takes precedence over metadata quota_project",
			attrs:     map[string]string{"quota_project": "projects/qp-attr"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "qp-meta", "project_id": "my-proj"},
			wantQuota: "qp-attr",
		},
		{
			name:      "attribute quota_project prefix-only stripped so CPA falls back to metadata quota_project",
			attrs:     map[string]string{"quota_project": "projects/"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "proj-a", "project_id": "my-proj"},
			wantQuota: "proj-a",
		},
		{
			name:      "attribute quota_project prefix-only skips invalid value and falls back to project_id",
			attrs:     map[string]string{"quota_project": "projects/"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project_id": "my-proj"},
			wantQuota: "my-proj",
		},
		{
			name:      "metadata quota_project prefix-only stripped so CPA falls back to project_id",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "projects/", "project_id": "my-proj"},
			wantQuota: "my-proj",
		},
		{
			name:      "invalid attribute quota_project with no fallback resolves empty",
			attrs:     map[string]string{"quota_project": "projects/"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref"},
			wantQuota: "",
		},
		{
			name:      "nested projects/projects attribute quota_project rejected standalone",
			attrs:     map[string]string{"quota_project": "projects/projects/proj-a"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref"},
			wantQuota: "",
		},
		{
			name:      "nested projects/projects attribute quota_project falls back to project_id",
			attrs:     map[string]string{"quota_project": "projects/projects/proj-a"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project_id": "proj-fallback"},
			wantQuota: "proj-fallback",
		},
		{
			name:      "nested projects/projects metadata quota_project rejected standalone",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "projects/projects/proj-a"},
			wantQuota: "",
		},
		{
			name:      "nested projects/projects metadata quota_project falls back to project_id",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "projects/projects/proj-a", "project_id": "proj-fallback"},
			wantQuota: "proj-fallback",
		},
		{
			name:      "attribute quota_project with whitespace or control chars dropped",
			attrs:     map[string]string{"quota_project": "projects/proj a"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "proj\x00bad", "project_id": "proj-fallback"},
			wantQuota: "proj-fallback",
		},
		{
			name:      "invalid metadata project_id nested projects/projects dropped standalone",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project_id": "projects/projects/proj-a"},
			wantQuota: "",
		},
		{
			name:      "invalid metadata project_id prefix-only dropped standalone",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project_id": "projects/"},
			wantQuota: "",
		},
		{
			name:      "invalid metadata project_id trailing crlf dropped standalone",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project_id": "proj-a\r\n"},
			wantQuota: "",
		},
		{
			name:      "invalid metadata project_id space after projects prefix dropped standalone",
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project_id": "projects/ proj-a"},
			wantQuota: "",
		},
		{
			name:      "attribute quota_project trailing crlf falls back to metadata quota_project",
			attrs:     map[string]string{"quota_project": "proj-a\r\n"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "qp-meta", "project_id": "proj-fallback"},
			wantQuota: "qp-meta",
		},
		{
			name:      "attribute quota_project space after projects prefix falls back to project_id",
			attrs:     map[string]string{"quota_project": "projects/ proj-a"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "project_id": "proj-fallback"},
			wantQuota: "proj-fallback",
		},
		{
			name:      "metadata quota_project trailing crlf and space after prefix fall back to project_id",
			attrs:     map[string]string{"quota_project": "projects/ proj-a"},
			meta:      map[string]any{"access_token": "tok", "refresh_token": "ref", "quota_project": "proj-a\r\n", "project_id": "proj-fallback"},
			wantQuota: "proj-fallback",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{
				ID:         "ag-fp-" + tc.name,
				Provider:   "antigravity",
				Status:     coreauth.StatusActive,
				Attributes: maps.Clone(tc.attrs),
				Metadata:   maps.Clone(tc.meta),
			}
			sanitized, errSan := SanitizeAuthForDownstream(auth, nil)
			if errSan != nil {
				t.Fatalf("SanitizeAuthForDownstream error = %v", errSan)
			}
			if got := resolveAntigravityAICodeQuotaProject(auth); got != tc.wantQuota {
				t.Fatalf("resolveAntigravityAICodeQuotaProject(auth) = %q, want %q", got, tc.wantQuota)
			}
			if gotCPA := cpaQuotaForSnapshot(sanitized); gotCPA != tc.wantQuota {
				t.Fatalf("cpaQuotaForSnapshot(sanitized) = %q, want %q", gotCPA, tc.wantQuota)
			}
			for _, mode := range []string{
				config.AntigravityAICodeEndpointModeV1Internal,
				config.AntigravityAICodeEndpointModeAuto,
				config.AntigravityAICodeEndpointModeV1Alpha,
			} {
				homeFP := antigravitySnapshotRouteFingerprintForMode(auth, mode)
				homeSanitizedFP := antigravitySnapshotRouteFingerprintForMode(sanitized, mode)
				wantCPAFP := cpaRouteFP(sanitized, mode)
				if homeFP != wantCPAFP || homeSanitizedFP != wantCPAFP {
					t.Fatalf("mode=%s routeFingerprint mismatch: home=%q sanitized=%q cpa=%q", mode, homeFP, homeSanitizedFP, wantCPAFP)
				}
			}
		})
	}

	// End-to-end KV publication check for a credential carrying Metadata["projectId"] without quota_project/project_id.
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
	}))
	t.Cleanup(tokenSrv.Close)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)
	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
	}))
	t.Cleanup(aicodeSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

	full := &coreauth.Auth{
		ID:         "ag-fp-projectid-kv",
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": v1internalSrv.URL},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"projectId":     "my-project",
		},
	}
	sanitized, errSan := SanitizeAuthForDownstream(full, nil)
	if errSan != nil {
		t.Fatalf("SanitizeAuthForDownstream error = %v", errSan)
	}
	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{full.ID: sanitized.Clone()},
			full:    map[string]*coreauth.Auth{full.ID: full.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(full.ID) })

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
	rt.WaitAntigravityProbes()

	publishedFP := ojson.GetBytes(adapter.raw, "routeFingerprint").Str
	wantCPAFP := cpaRouteFP(sanitized, config.AntigravityAICodeEndpointModeAuto)
	if publishedFP == "" || publishedFP != wantCPAFP {
		t.Fatalf("published KV routeFingerprint = %q, want CPA sanitized routeFingerprint %q", publishedFP, wantCPAFP)
	}
}

func TestAntigravityClusterModeEvictsStaleCacheEntryOnGrantSwapAndProbeFailure(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var failProbe atomic.Bool
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failProbe.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-pro":{"model":"MODEL_PRO"},"gemini-grant1-exclusive":{"model":"MODEL_G1"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	const id = "ag-cluster-grant-swap"
	grant1 := &coreauth.Auth{
		ID:                        id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
			"access_token":  "tok-grant-1",
			"refresh_token": "ref-grant-1",
			"project_id":    "proj-shared",
		},
	}
	grant2 := &coreauth.Auth{
		ID:                        id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
			"access_token":  "tok-grant-2",
			"refresh_token": "ref-grant-2",
			"project_id":    "proj-shared",
		},
	}

	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: grant1.Clone()},
			full:    map[string]*coreauth.Auth{id: grant1.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	if rt.antigravityCapabilityKey(grant1) != rt.antigravityCapabilityKey(grant2) {
		t.Fatalf("expected cluster mode to share cache key across same ID/version grants: %q vs %q",
			rt.antigravityCapabilityKey(grant1), rt.antigravityCapabilityKey(grant2))
	}

	// Step 1: Grant 1 succeeds and populates the shared cache key.
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), grant1.Clone())
	rt.WaitAntigravityProbes()
	key1, h1 := rt.fetchAntigravityModelCapabilityHints(t.Context(), grant1)
	if _, ok := h1.ModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("step 1 expected gemini-3-pro for grant 1, got %+v", h1)
	}

	// Step 2: Swap grant on the same auth ID & CredentialIdentityVersion while upstream fails.
	failProbe.Store(true)
	adapter.mu.Lock()
	adapter.minimal[id] = grant2.Clone()
	adapter.full[id] = grant2.Clone()
	adapter.mu.Unlock()
	registry.GetGlobalRegistry().UnregisterClient(id)
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), grant2.Clone())
	rt.WaitAntigravityProbes()

	_, h2 := rt.fetchAntigravityModelCapabilityHints(t.Context(), grant2)
	if h2.ModelIDs != nil {
		t.Fatalf("grant 2 failed probe leaked grant 1 ModelIDs: %+v", h2.ModelIDs)
	}
	if cached2 := rt.cachedAntigravityHints(grant2); cached2.ModelIDs != nil {
		t.Fatalf("cachedAntigravityHints(grant2) leaked grant 1 ModelIDs: %+v", cached2.ModelIDs)
	}
	for _, m := range registry.GetGlobalRegistry().GetModelsForClient(id) {
		if m != nil && m.ID == "gemini-grant1-exclusive" {
			t.Fatalf("grant 1 exclusive model %q was re-registered for grant 2", m.ID)
		}
	}
	antigravityCapabilityMu.RLock()
	leftover := antigravityCapabilityCache[key1]
	antigravityCapabilityMu.RUnlock()
	if leftover.hints.grantFingerprint == antigravityAuthGrantFingerprint(grant1) && leftover.hints.ModelIDs != nil {
		t.Fatalf("stale grant 1 cache entry was not evicted from shared cache: %+v", leftover.hints)
	}
}

func TestAntigravityV1AlphaMalformedJSONTypesRejectedWithoutClearingPriorState(t *testing.T) {
	// Direct parser validation for repeated / object proto fields and non-object array elements.
	for _, tc := range []struct {
		name    string
		payload string
		wantOK  bool
	}{
		{name: "licenses object rejected", payload: `{"licenses":{}}`, wantOK: false},
		{name: "licenses string rejected", payload: `{"licenses":"pro"}`, wantOK: false},
		{name: "licenses bool element rejected", payload: `{"licenses":[false]}`, wantOK: false},
		{name: "licenses number element rejected", payload: `{"licenses":[123]}`, wantOK: false},
		{name: "licenses null element rejected", payload: `{"licenses":[null]}`, wantOK: false},
		{name: "licenses array element rejected", payload: `{"licenses":[[]]}`, wantOK: false},
		{name: "licenses empty array accepted", payload: `{"licenses":[]}`, wantOK: true},
		{name: "licenses null accepted", payload: `{"licenses":null}`, wantOK: true},
		{name: "licenses absent accepted", payload: `{}`, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := parseAntigravityAICodeLicenses([]byte(tc.payload))
			if ok != tc.wantOK {
				t.Fatalf("parseAntigravityAICodeLicenses(%s) ok = %v, want %v", tc.payload, ok, tc.wantOK)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		payload string
		wantOK  bool
	}{
		{name: "availableModels object rejected", payload: `{"availableModels":{}}`, wantOK: false},
		{name: "availableModels non-object element rejected", payload: `{"availableModels":[false]}`, wantOK: false},
		{name: "availableExperiences object rejected", payload: `{"availableExperiences":{}}`, wantOK: false},
		{name: "availableExperiences non-object element rejected", payload: `{"availableExperiences":[false]}`, wantOK: false},
		{name: "experimentFlags object rejected", payload: `{"experimentConfig":{"experimentFlags":{}}}`, wantOK: false},
		{name: "experimentFlags non-object element rejected", payload: `{"experimentConfig":{"experimentFlags":[false]}}`, wantOK: false},
		{name: "experimentConfig scalar rejected", payload: `{"experimentConfig":"bad"}`, wantOK: false},
		{name: "agySurfaceConfig array rejected", payload: `{"agySurfaceConfig":[]}`, wantOK: false},
		{name: "explicit empty arrays accepted", payload: `{"availableModels":[],"availableExperiences":[],"experimentConfig":{"experimentFlags":[]}}`, wantOK: true},
		{name: "null fields accepted", payload: `{"availableModels":null,"availableExperiences":null,"experimentConfig":null,"agySurfaceConfig":null}`, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := parseAntigravityAICodeConfig([]byte(tc.payload))
			if ok != tc.wantOK {
				t.Fatalf("parseAntigravityAICodeConfig(%s) ok = %v, want %v", tc.payload, ok, tc.wantOK)
			}
		})
	}

	// End-to-end probe regression verifying malformed payloads preserve prior tier/catalog while explicit [] clears/revokes.
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var (
		v1internalDown atomic.Bool
		configMode     atomic.Int32 // 0=ok, 1=malformed availableModels:{}, 2=malformed availableExperiences:{}, 3=explicit empty [], 4=availableModels:[false], 5=availableExperiences:[false]
		licenseMode    atomic.Int32 // 0=ok pro-tier, 1=malformed licenses:{}, 2=explicit empty licenses:[], 3=licenses:[false]
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":36000,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v1internalDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-pro":{"model":"MODEL_PRO"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)
	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case antigravityAICodeFetchConfigPath:
			switch configMode.Load() {
			case 1:
				_, _ = fmt.Fprint(w, `{"availableModels":{}}`)
			case 2:
				_, _ = fmt.Fprint(w, `{"availableExperiences":{}}`)
			case 3:
				_, _ = fmt.Fprint(w, `{"availableModels":[],"availableExperiences":[],"experimentConfig":{"experimentFlags":[]}}`)
			case 4:
				_, _ = fmt.Fprint(w, `{"availableModels":[false]}`)
			case 5:
				_, _ = fmt.Fprint(w, `{"availableExperiences":[false]}`)
			default:
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},"availableExperiences":[{"name":"exp-pro","model":{"modelId":"gemini-3-pro"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_PRO"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-pro"],"defaultExperience":"exp-pro"}}}`)
			}
		case antigravityAICodeFetchLicensesPath:
			switch licenseMode.Load() {
			case 1:
				_, _ = fmt.Fprint(w, `{"licenses":{}}`)
			case 2:
				_, _ = fmt.Fprint(w, `{"licenses":[]}`)
			case 3:
				_, _ = fmt.Fprint(w, `{"licenses":[false]}`)
			default:
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"pro-tier"}]}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(aicodeSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

	rt := &Runtime{
		cfg: &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		},
	}
	auth := &coreauth.Auth{
		ID:         "ag-malformed-json-types",
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": v1internalSrv.URL},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
		},
	}

	// Step 1: Healthy initial probe populates gemini-3-pro and pro-tier.
	_, h1 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if _, ok := h1.ModelIDs["gemini-3-pro"]; !ok || h1.AICodeUserTier != "pro-tier" {
		t.Fatalf("step 1 got %+v, want gemini-3-pro and pro-tier", h1)
	}

	// Step 2a: Malformed {"licenses":{}} must preserve verified same-endpoint pro-tier.
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	licenseMode.Store(1)
	_, h2 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h2.revision != h1.revision || h2.AICodeUserTier != "pro-tier" {
		t.Fatalf("step 2a malformed licenses:{} replaced the verified snapshot: %+v", h2)
	}

	// Step 2b: Malformed {"licenses":[false]} must preserve verified same-endpoint pro-tier.
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	licenseMode.Store(3)
	_, h2b := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h2b.revision != h1.revision || h2b.AICodeUserTier != "pro-tier" {
		t.Fatalf("step 2b malformed licenses:[false] replaced the verified snapshot: %+v", h2b)
	}

	// Step 3: Empty licenses fail the userTier gate without replacing the verified snapshot.
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	licenseMode.Store(2)
	_, h3 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h3.revision != h2b.revision || h3.AICodeUserTier != "pro-tier" || h3.AICodeUserTierEndpoint != h1.AICodeUserTierEndpoint {
		t.Fatalf("step 3 empty licenses:[] replaced the verified snapshot: %+v", h3)
	}

	// Step 4: v1internal down + malformed {"availableModels":{}} and {"availableExperiences":{}} must preserve cached gemini-3-pro.
	v1internalDown.Store(true)
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	configMode.Store(1)
	_, h4a := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if _, ok := h4a.ModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("step 4a malformed availableModels:{} revoked cached gemini-3-pro: %+v", h4a)
	}

	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	configMode.Store(2)
	_, h4b := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if _, ok := h4b.ModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("step 4b malformed availableExperiences:{} revoked cached gemini-3-pro: %+v", h4b)
	}

	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	configMode.Store(4)
	_, h4c := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if _, ok := h4c.ModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("step 4c malformed availableModels:[false] revoked cached gemini-3-pro: %+v", h4c)
	}

	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	configMode.Store(5)
	_, h4d := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if _, ok := h4d.ModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("step 4d malformed availableExperiences:[false] revoked cached gemini-3-pro: %+v", h4d)
	}

	// Step 5: Hub 2.36.0 fetchConfig requires non-empty agySurfaceConfig & availableExperiences (4 catalog gates),
	// so empty arrays [] fail validation and preserve cached gemini-3-pro rather than wiping models.
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	configMode.Store(3)
	_, h5 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if _, ok := h5.ModelIDs["gemini-3-pro"]; !ok {
		t.Fatalf("step 5 empty fetchConfig failing 4 catalog gates unexpectedly wiped cached gemini-3-pro: %#v", h5.ModelIDs)
	}
}

func TestAntigravityAICodeConflictingDuplicateBoolFlagsRejectedAndConsistent(t *testing.T) {
	// Conflicting duplicate bool values must be rejected by parseAntigravityAICodeConfig.
	conflictingPayloads := []string{
		`{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":false},{"name":"use-aicode-preprod-endpoint","boolValue":true}]}}`,
		`{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":false},{"name":"use-aicode-preprod-endpoint","stringValue":"true"}]}}`,
	}
	for _, payload := range conflictingPayloads {
		if cfg, ok := parseAntigravityAICodeConfig([]byte(payload)); ok || cfg != nil {
			t.Fatalf("expected conflicting duplicate flags to be rejected: payload=%s cfg=%+v", payload, cfg)
		}
	}

	// Agreeing duplicate bool values are accepted and consistent across boolFlag and experimentBoolFlags.
	agreeing := `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","stringValue":"true"}]}}`
	cfgAgree, okAgree := parseAntigravityAICodeConfig([]byte(agreeing))
	if !okAgree || cfgAgree == nil {
		t.Fatal("expected agreeing duplicate bool flags to parse cleanly")
	}
	if v, ok := cfgAgree.boolFlag(antigravityAICodeFlagUsePreprodEndpoint); !ok || !v {
		t.Fatalf("boolFlag = (%v, %v), want (true, true)", v, ok)
	}
	if flags := cfgAgree.experimentBoolFlags(); !flags[antigravityAICodeFlagUsePreprodEndpoint] {
		t.Fatalf("experimentBoolFlags = %v, want true", flags)
	}

	// Even on a manually constructed response struct, boolFlag and experimentBoolFlags never diverge.
	falseVal, trueVal := false, true
	manualConflict := &antigravityAICodeConfigResponse{
		ExperimentFlags: []antigravityAICodeExperimentFlag{
			{Name: antigravityAICodeFlagUsePreprodEndpoint, BoolValue: &falseVal},
			{Name: antigravityAICodeFlagUsePreprodEndpoint, BoolValue: &trueVal},
		},
	}
	_, okManual := manualConflict.boolFlag(antigravityAICodeFlagUsePreprodEndpoint)
	manualFlags := manualConflict.experimentBoolFlags()
	if okManual || len(manualFlags) != 0 {
		t.Fatalf("manual conflicting struct diverged: okManual=%v flags=%v, want false / empty", okManual, manualFlags)
	}

	// End-to-end probe: prod returns duplicate conflicting use-aicode-preprod-endpoint [false, true];
	// preprod must NOT be probed and snapshot must NOT publish use-aicode-preprod-endpoint=true.
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var prodCalls, preprodCalls, v1internalCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v1internalCalls.Add(1)
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)
	prodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prodCalls.Add(1)
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":false},{"name":"use-aicode-preprod-endpoint","boolValue":true}]}}`)
	}))
	t.Cleanup(prodSrv.Close)
	preprodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		preprodCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(preprodSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	origProdEP := antigravityAICodeProdEndpoint
	origPreprodEP := antigravityAICodePreprodEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	antigravityAICodeProdEndpoint = prodSrv.URL
	antigravityAICodePreprodEndpoint = preprodSrv.URL
	t.Cleanup(func() {
		antigravityAICodeTokenEndpoint = origTokenEP
		antigravityAICodeProdEndpoint = origProdEP
		antigravityAICodePreprodEndpoint = origPreprodEP
	})

	rt := &Runtime{
		cfg: &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		},
	}
	auth := &coreauth.Auth{
		ID:         "ag-dup-flags",
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": v1internalSrv.URL},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
		},
	}
	_, hints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if prodCalls.Load() != 1 || preprodCalls.Load() != 0 {
		t.Fatalf("conflicting duplicate flags: prod calls=%d, preprod calls=%d, want 1, 0", prodCalls.Load(), preprodCalls.Load())
	}
	if hints.AICodeFlagsLoaded || hints.AICodeExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] {
		t.Fatalf("conflicting duplicate flags must not publish preprod=true or loaded=true: %+v", hints)
	}
	if len(hints.ModelIDs) != 0 || v1internalCalls.Load() != 0 {
		t.Fatalf("conflicting flags triggered v1internal fallback: %+v, calls=%d", hints, v1internalCalls.Load())
	}
	legacy := &Runtime{cfg: &config.Config{Antigravity: config.AntigravityConfig{
		AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal,
	}}}
	_, hints = legacy.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if _, ok := hints.ModelIDs["gemini-3-flash"]; !ok || hints.hasAICodeMetadata() || v1internalCalls.Load() != 1 || prodCalls.Load() != 1 {
		t.Fatalf("direct v1internal did not return its own catalog: %+v, legacy=%d, prod=%d", hints, v1internalCalls.Load(), prodCalls.Load())
	}
}

func TestAntigravityQuotaProjectSkipsLocalSentinels(t *testing.T) {
	for _, project := range []string{"outside-of-project", "default-cli-project", "agy-sobi-project"} {
		for _, raw := range []string{project, " Projects/" + strings.ToUpper(project) + " "} {
			auth := &coreauth.Auth{Attributes: map[string]string{"quota_project": raw}, Metadata: map[string]any{"project_id": "real-project"}}
			if got := normalizeAntigravityQuotaProjectID(raw); got != "" {
				t.Errorf("normalized %q to %q, want empty", raw, got)
			}
			if got := resolveAntigravityAICodeQuotaProject(auth); got != "real-project" {
				t.Errorf("quota project for %q = %q, want real-project", raw, got)
			}
		}
	}
}

func TestAntigravityInvalidQuotaProjectAttrFallsBackConsistentlyForProbeAndLookup(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	var gotQuotaHeader atomic.Value
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)
	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuotaHeader.Store(r.Header.Get("X-Goog-User-Project"))
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
	}))
	t.Cleanup(aicodeSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

	const id = "ag-invalid-quota-attr"
	authProjA := &coreauth.Auth{
		ID:        id,
		Index:     id,
		Provider:  "antigravity",
		Status:    coreauth.StatusActive,
		CreatedAt: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		Attributes: map[string]string{"base_url": v1internalSrv.URL,
			"quota_project": "projects/",
		},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"quota_project": "proj-a",
		},
	}
	authProjB := authProjA.Clone()
	authProjB.Metadata["quota_project"] = "proj-b"

	fpA := antigravitySnapshotRouteFingerprintForMode(authProjA, config.AntigravityAICodeEndpointModeAuto)
	fpB := antigravitySnapshotRouteFingerprintForMode(authProjB, config.AntigravityAICodeEndpointModeAuto)
	if fpA == fpB {
		t.Fatalf("routeFingerprint did not change when Metadata[quota_project] changed under invalid Attributes[quota_project]=projects/: %q", fpA)
	}

	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: authProjA.Clone()},
			full:    map[string]*coreauth.Auth{id: authProjA.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), authProjA.Clone())
	rt.WaitAntigravityProbes()

	if headerVal, _ := gotQuotaHeader.Load().(string); headerVal != "proj-a" {
		t.Fatalf("X-Goog-User-Project header = %q, want proj-a", headerVal)
	}

	// Simulate cold node lookup from shared KV only.
	resetAntigravityCapabilityCache()
	flagsA, loadedA := rt.LookupAntigravityAICodeFlags(t.Context(), authProjA)
	if !loadedA || !flagsA[antigravityAICodeFlagUseJetskiEndpoint] {
		t.Fatalf("cold LookupAntigravityAICodeFlags(proj-a) = (%v, %v), want (true, true)", flagsA, loadedA)
	}
	flagsB, loadedB := rt.LookupAntigravityAICodeFlags(t.Context(), authProjB)
	if loadedB || flagsB != nil {
		t.Fatalf("cold LookupAntigravityAICodeFlags(proj-b) leaked proj-a flags: (%v, %v)", flagsB, loadedB)
	}
}

func TestAntigravityTokenlessProjectionGrantSwapRevokesOldModelsOnProbeFailure(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var failProbe atomic.Bool
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failProbe.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	const id = "ag-tokenless-projection-swap"
	makeProjection := func(full *coreauth.Auth) *coreauth.Auth {
		p := &coreauth.Auth{
			ID:                        full.ID,
			Index:                     full.ID,
			Provider:                  full.Provider,
			Status:                    full.Status,
			CredentialIdentityVersion: full.CredentialIdentityVersion,
			RuntimeProjection:         true,
			Attributes:                map[string]string{"base_url": full.Attributes["base_url"]}, Metadata: map[string]any{
				"project_id": full.Metadata["project_id"],
			},
		}
		if rawHints, ok := full.Metadata[antigravityPersistedHintsMetaKey]; ok && rawHints != nil {
			p.Metadata[antigravityPersistedHintsMetaKey] = rawHints
		}
		return p
	}

	grant1 := &coreauth.Auth{
		ID:                        id,
		Index:                     id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
			"access_token":  "tok-grant-1",
			"refresh_token": "ref-grant-1",
			"project_id":    "proj-1",
		},
	}
	grant2 := &coreauth.Auth{
		ID:                        id,
		Index:                     id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
			"access_token":  "tok-grant-2",
			"refresh_token": "ref-grant-2",
			"project_id":    "proj-1",
		},
	}
	proj1 := makeProjection(grant1)

	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: proj1.Clone()},
			full:    map[string]*coreauth.Auth{id: grant1.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	// Step 1: Register tokenless projection for Grant 1; probe succeeds and registers Grant 1 models.
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), proj1.Clone())
	rt.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) == 0 {
		t.Fatal("step 1 expected Grant 1 models to be registered")
	}

	// Copy Grant 1 persisted capability hints onto Grant 2's projection to mirror a DB secret swap.
	adapter.mu.Lock()
	if savedHints := adapter.full[id].Metadata[antigravityPersistedHintsMetaKey]; savedHints != nil {
		grant2.Metadata[antigravityPersistedHintsMetaKey] = savedHints
	}
	proj2 := makeProjection(grant2)
	adapter.minimal[id] = proj2.Clone()
	adapter.full[id] = grant2.Clone()
	adapter.mu.Unlock()

	// Step 2: Upstream starts failing; apply tokenless projection for Grant 2 -> old Grant 1 models MUST be revoked!
	failProbe.Store(true)
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), proj2.Clone())
	rt.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
		t.Fatalf("step 2 (models.go sync + async fail) left old Grant 1 models registered: %d models", len(got))
	}

	// Step 3: Also verify direct probeAndRegisterAntigravityModels path revokes old registered models when grant swaps and probe fails.
	failProbe.Store(false)
	adapter.mu.Lock()
	adapter.minimal[id] = proj1.Clone()
	adapter.full[id] = grant1.Clone()
	adapter.mu.Unlock()
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), proj1.Clone())
	rt.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) == 0 {
		t.Fatal("step 3 setup expected Grant 1 models to be registered")
	}

	failProbe.Store(true)
	adapter.mu.Lock()
	adapter.minimal[id] = proj2.Clone()
	adapter.full[id] = grant2.Clone()
	adapter.mu.Unlock()
	rt.probeAndRegisterAntigravityModels(t.Context(), proj2.Clone(), "antigravity")
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
		t.Fatalf("step 3 (direct probeAndRegisterAntigravityModels fail) left old Grant 1 models registered: %d models", len(got))
	}
}

func TestAntigravityTokenlessFullAuthFailsClosedAgainstCachedGrant(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	const id = "ag-tokenless-full-auth"
	fullWithGrant := &coreauth.Auth{
		ID:                        id,
		Index:                     id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		RuntimeProjection:         false,
		Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
			"access_token":  "tok-full-grant-1",
			"refresh_token": "ref-full-grant-1",
			"project_id":    "proj-tokenless",
		},
	}

	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: fullWithGrant.Clone()},
			full:    map[string]*coreauth.Auth{id: fullWithGrant.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), fullWithGrant.Clone())
	rt.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) == 0 {
		t.Fatal("setup expected grant 1 models to be registered")
	}

	cacheKey := rt.antigravityCapabilityKey(fullWithGrant)
	antigravityCapabilityMu.RLock()
	seeded := antigravityCapabilityCache[cacheKey]
	antigravityCapabilityMu.RUnlock()
	if seeded.hints.grantFingerprint == "" || seeded.hints.modelEnumScope == "" {
		t.Fatalf("setup expected non-empty cached grantFingerprint/modelEnumScope, got %+v", seeded.hints)
	}

	// Clear both refresh_token and access_token on a non-projection full auth in the store.
	clearedFull := fullWithGrant.Clone()
	clearedFull.RuntimeProjection = false
	clearedFull.Metadata["access_token"] = ""
	clearedFull.Metadata["refresh_token"] = ""
	clearedProj := &coreauth.Auth{
		ID:                        id,
		Index:                     id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		RuntimeProjection:         true,
		Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
			"project_id": "proj-tokenless",
		},
	}
	adapter.mu.Lock()
	adapter.minimal[id] = clearedProj.Clone()
	adapter.full[id] = clearedFull.Clone()
	adapter.mu.Unlock()

	// Both a direct non-projection tokenless full auth and a RuntimeProjection hydrated to
	// a tokenless full auth from the store must fail closed and refuse cached grant models.
	hints, mismatched := rt.cachedAntigravityHintsWithStatus(t.Context(), clearedFull)
	if !mismatched || hints.ModelIDs != nil {
		t.Fatalf("tokenless full auth reused cached grant entry: hints=%+v mismatched=%v, want empty/true", hints, mismatched)
	}
	hintsProj, mismatchedProj := rt.cachedAntigravityHintsWithStatus(t.Context(), clearedProj)
	if !mismatchedProj || hintsProj.ModelIDs != nil {
		t.Fatalf("projection hydrated to tokenless full auth reused cached grant entry: hints=%+v mismatched=%v, want empty/true", hintsProj, mismatchedProj)
	}

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), clearedFull.Clone())
	rt.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
		t.Fatalf("tokenless full auth left old models registered: %d models", len(got))
	}

	// Verify standalone (non-cluster) runtime also fails closed for a non-projection tokenless
	// auth whenever the matched cache entry carries either grantFingerprint or modelEnumScope.
	rtStandalone, errStandalone := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
	})
	if errStandalone != nil {
		t.Fatal(errStandalone)
	}
	const standaloneID = "ag-tokenless-standalone-full-auth"
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(standaloneID) })
	standaloneCleared := &coreauth.Auth{
		ID:                standaloneID,
		Index:             standaloneID,
		Provider:          "antigravity",
		Status:            coreauth.StatusActive,
		RuntimeProjection: false,
		Attributes:        map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
			"access_token":  "",
			"refresh_token": "",
			"project_id":    "proj-tokenless",
		},
	}
	standaloneKey := rtStandalone.antigravityCapabilityKey(standaloneCleared)
	for _, tc := range []struct {
		name  string
		hints antigravityModelCapabilityHints
	}{
		{
			name: "grantFingerprint only",
			hints: antigravityModelCapabilityHints{
				ModelIDs:         map[string]struct{}{"gemini-3-flash": {}},
				grantFingerprint: "refresh:deadbeef",
			},
		},
		{
			name: "modelEnumScope only",
			hints: antigravityModelCapabilityHints{
				ModelIDs:       map[string]struct{}{"gemini-3-flash": {}},
				modelEnumScope: "scope-deadbeef",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			antigravityCapabilityMu.Lock()
			antigravityCapabilityCache[standaloneKey] = antigravityCapabilityCacheEntry{hints: tc.hints}
			antigravityCapabilityMu.Unlock()
			t.Cleanup(func() {
				antigravityCapabilityMu.Lock()
				delete(antigravityCapabilityCache, standaloneKey)
				antigravityCapabilityMu.Unlock()
			})
			if hintsStandalone, mismatchStandalone := rtStandalone.cachedAntigravityHintsWithStatus(t.Context(), standaloneCleared); !mismatchStandalone || hintsStandalone.ModelIDs != nil {
				t.Fatalf("standalone tokenless full auth (%s) reused cached entry: hints=%+v mismatched=%v, want empty/true", tc.name, hintsStandalone, mismatchStandalone)
			}
		})
	}
}

func TestAntigravityPendingGrantVerificationPersistsAcrossReloadsAndClearsOnProbeOrRemove(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var clockMu sync.Mutex
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var phase atomic.Int32 // 0 = grant1 200, 1 = 503, 2 = grant2 200
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch phase.Load() {
		case 0:
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = fmt.Fprint(w, `{"models":{"claude-sonnet-4-6":{"model":"MODEL_CLAUDE"}}}`)
		}
	}))
	t.Cleanup(v1internalSrv.Close)

	const id = "ag-pending-grant-persist"
	makeProjection := func(full *coreauth.Auth) *coreauth.Auth {
		p := &coreauth.Auth{
			ID:                        full.ID,
			Index:                     full.ID,
			Provider:                  full.Provider,
			Status:                    full.Status,
			CredentialIdentityVersion: full.CredentialIdentityVersion,
			RuntimeProjection:         true,
			Attributes:                map[string]string{"base_url": full.Attributes["base_url"]}, Metadata: map[string]any{
				"project_id": full.Metadata["project_id"],
			},
		}
		if rawHints, ok := full.Metadata[antigravityPersistedHintsMetaKey]; ok && rawHints != nil {
			p.Metadata[antigravityPersistedHintsMetaKey] = rawHints
		}
		return p
	}

	grant1 := &coreauth.Auth{
		ID:                        id,
		Index:                     id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
			"access_token":  "tok-grant-1",
			"refresh_token": "ref-grant-1",
			"project_id":    "proj-pending",
		},
	}
	grant2 := grant1.Clone()
	grant2.Metadata["access_token"] = "tok-grant-2"
	grant2.Metadata["refresh_token"] = "ref-grant-2"

	proj1 := makeProjection(grant1)
	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{id: proj1.Clone()},
			full:    map[string]*coreauth.Auth{id: grant1.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	// Step 1: Grant 1 succeeds and registers gemini-3-flash.
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), proj1.Clone())
	rt.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 1 || got[0].ID != "gemini-3-flash" {
		t.Fatalf("step 1 models = %#v, want [gemini-3-flash]", got)
	}

	// Step 2: Swap to Grant 2 while upstream returns 503. Both 1st and 2nd reloads must keep models revoked.
	adapter.mu.Lock()
	if savedHints := adapter.full[id].Metadata[antigravityPersistedHintsMetaKey]; savedHints != nil {
		grant2.Metadata[antigravityPersistedHintsMetaKey] = savedHints
	}
	proj2 := makeProjection(grant2)
	adapter.minimal[id] = proj2.Clone()
	adapter.full[id] = grant2.Clone()
	adapter.mu.Unlock()

	phase.Store(1)
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), proj2.Clone())
	rt.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
		t.Fatalf("after 1st reload under 503 expected 0 models, got %d", len(got))
	}

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), proj2.Clone())
	rt.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
		t.Fatalf("after 2nd reload under 503 expected 0 models (no static fallback), got %d", len(got))
	}

	// Step 3: Advance clock past retry backoff with identical tokens; upstream recovers with Grant 2 models.
	clockMu.Lock()
	now = now.Add(2 * time.Minute)
	clockMu.Unlock()
	phase.Store(2)
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), proj2.Clone())
	rt.WaitAntigravityProbes()
	gotAfterRecovery := registry.GetGlobalRegistry().GetModelsForClient(id)
	if len(gotAfterRecovery) != 1 || gotAfterRecovery[0].ID != "claude-sonnet-4-6" {
		t.Fatalf("after recovery expected [claude-sonnet-4-6], got %#v", gotAfterRecovery)
	}
	antigravityCapabilityMu.RLock()
	_, stillPending := antigravityPendingGrantVerification[id]
	antigravityCapabilityMu.RUnlock()
	if stillPending {
		t.Fatal("expected pending grant verification to clear after Grant 2 probe succeeded")
	}

	// Step 4: Verify auth removal clears pending grant verification state.
	grant3 := grant2.Clone()
	grant3.Metadata["access_token"] = "tok-grant-3"
	grant3.Metadata["refresh_token"] = "ref-grant-3"
	proj3 := makeProjection(grant3)
	adapter.mu.Lock()
	adapter.minimal[id] = proj3.Clone()
	adapter.full[id] = grant3.Clone()
	adapter.mu.Unlock()
	phase.Store(1)
	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), proj3.Clone())
	rt.WaitAntigravityProbes()
	antigravityCapabilityMu.RLock()
	_, pendingBeforeRemove := antigravityPendingGrantVerification[id]
	antigravityCapabilityMu.RUnlock()
	if !pendingBeforeRemove {
		t.Fatal("expected pending grant verification to be set for Grant 3 after 503")
	}
	rt.applyCoreAuthRemove(coreauth.WithSkipPersist(t.Context()), id)
	antigravityCapabilityMu.RLock()
	_, pendingAfterRemove := antigravityPendingGrantVerification[id]
	antigravityCapabilityMu.RUnlock()
	if pendingAfterRemove {
		t.Fatal("expected pending grant verification to clear after auth removal")
	}
}

func TestAntigravityPersistedGrantMismatchFailsClosedAcrossColdStartAndDisableReenable(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var clockMu sync.Mutex
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var phase atomic.Int32 // 0 = grantA 200, 1 = 503, 2 = grantB 200
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch phase.Load() {
		case 0:
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = fmt.Fprint(w, `{"models":{"claude-sonnet-4-6":{"model":"MODEL_CLAUDE"}}}`)
		}
	}))
	t.Cleanup(v1internalSrv.Close)

	makeProjection := func(full *coreauth.Auth) *coreauth.Auth {
		p := &coreauth.Auth{
			ID:                        full.ID,
			Index:                     full.ID,
			Provider:                  full.Provider,
			Status:                    full.Status,
			Disabled:                  full.Disabled,
			CredentialIdentityVersion: full.CredentialIdentityVersion,
			RuntimeProjection:         true,
			Attributes:                map[string]string{"base_url": full.Attributes["base_url"]}, Metadata: map[string]any{
				"project_id": full.Metadata["project_id"],
			},
		}
		if rawHints, ok := full.Metadata[antigravityPersistedHintsMetaKey]; ok && rawHints != nil {
			p.Metadata[antigravityPersistedHintsMetaKey] = rawHints
		}
		return p
	}

	t.Run("cold start with persisted grant A hints and active grant B returning 503 stays empty until 200", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		phase.Store(0)

		const id = "ag-cold-start-grant-mismatch"
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

		grantA := &coreauth.Auth{
			ID:                        id,
			Index:                     id,
			Provider:                  "antigravity",
			Status:                    coreauth.StatusActive,
			CredentialIdentityVersion: 1,
			Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
				"access_token":  "tok-cold-grant-a",
				"refresh_token": "ref-cold-grant-a",
				"project_id":    "proj-cold",
			},
		}
		projA := makeProjection(grantA)
		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: projA.Clone()},
				full:    map[string]*coreauth.Auth{id: grantA.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rtWarm, errWarm := NewRuntime(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		})
		if errWarm != nil {
			t.Fatal(errWarm)
		}
		rtWarm.SetClusterAdapter(adapter)

		// Seed Grant A persisted hints in DB.
		rtWarm.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), projA.Clone())
		rtWarm.WaitAntigravityProbes()
		adapter.mu.Lock()
		savedHints := adapter.full[id].Metadata[antigravityPersistedHintsMetaKey]
		adapter.mu.Unlock()
		if savedHints == nil {
			t.Fatal("expected Grant A persisted capability hints in store")
		}

		// Swap DB auth to Grant B while retaining Grant A's persisted hints.
		grantB := grantA.Clone()
		grantB.Metadata["access_token"] = "tok-cold-grant-b"
		grantB.Metadata["refresh_token"] = "ref-cold-grant-b"
		grantB.Metadata[antigravityPersistedHintsMetaKey] = savedHints
		projB := makeProjection(grantB)
		adapter.mu.Lock()
		adapter.minimal[id] = projB.Clone()
		adapter.full[id] = grantB.Clone()
		adapter.mu.Unlock()

		// Simulate a completely cold node: clear all in-memory caches and registry, and build a fresh Runtime.
		resetAntigravityCapabilityCache()
		registry.GetGlobalRegistry().UnregisterClient(id)
		rtCold, errCold := NewRuntime(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		})
		if errCold != nil {
			t.Fatal(errCold)
		}
		rtCold.SetClusterAdapter(adapter)

		phase.Store(1)
		rtCold.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), projB.Clone())
		rtCold.WaitAntigravityProbes()
		if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
			t.Fatalf("cold start under 503 registered %d models (static or stale grant A); want 0", len(got))
		}
		antigravityCapabilityMu.RLock()
		pendingFP, hasPending := antigravityPendingGrantVerification[id]
		antigravityCapabilityMu.RUnlock()
		wantGrantBFP := antigravityAuthGrantFingerprint(grantB)
		if !hasPending || pendingFP != wantGrantBFP {
			t.Fatalf("pending grant verification = (%q, %v), want (%q, true)", pendingFP, hasPending, wantGrantBFP)
		}

		// Another reload while Grant B still returns 503 must remain empty.
		rtCold.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), projB.Clone())
		rtCold.WaitAntigravityProbes()
		if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
			t.Fatalf("2nd cold-node reload under 503 registered %d models; want 0", len(got))
		}

		// Once Grant B recovers with 200 after retry backoff, its models are registered and pending clears.
		clockMu.Lock()
		now = now.Add(2 * time.Minute)
		clockMu.Unlock()
		phase.Store(2)
		rtCold.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), projB.Clone())
		rtCold.WaitAntigravityProbes()
		gotRecovered := registry.GetGlobalRegistry().GetModelsForClient(id)
		if len(gotRecovered) != 1 || gotRecovered[0].ID != "claude-sonnet-4-6" {
			t.Fatalf("after Grant B recovery expected [claude-sonnet-4-6], got %#v", gotRecovered)
		}
		antigravityCapabilityMu.RLock()
		_, stillPending := antigravityPendingGrantVerification[id]
		antigravityCapabilityMu.RUnlock()
		if stillPending {
			t.Fatal("expected pending grant verification to clear after Grant B succeeded")
		}
	})

	t.Run("disable then re-enable while grant B still returns 503 stays empty until 200", func(t *testing.T) {
		for _, withPersistedHints := range []bool{true, false} {
			name := "without_persisted_hints"
			if withPersistedHints {
				name = "with_persisted_hints"
			}
			t.Run(name, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				phase.Store(0)

				id := "ag-disable-reenable-" + name
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

				grantA := &coreauth.Auth{
					ID:                        id,
					Index:                     id,
					Provider:                  "antigravity",
					Status:                    coreauth.StatusActive,
					CredentialIdentityVersion: 1,
					Attributes:                map[string]string{"base_url": v1internalSrv.URL}, Metadata: map[string]any{
						"access_token":  "tok-dr-grant-a-" + name,
						"refresh_token": "ref-dr-grant-a-" + name,
						"project_id":    "proj-dr",
					},
				}
				projA := makeProjection(grantA)
				adapter := &antigravityEnumTestAdapter{
					fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
						minimal: map[string]*coreauth.Auth{id: projA.Clone()},
						full:    map[string]*coreauth.Auth{id: grantA.Clone()},
					},
					kvStore: &runtimeKVTestAdapter{},
				}
				rt, errRT := NewRuntime(&config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
				})
				if errRT != nil {
					t.Fatal(errRT)
				}
				rt.SetClusterAdapter(adapter)

				// Step 1: Grant A succeeds.
				rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), projA.Clone())
				rt.WaitAntigravityProbes()
				if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 1 || got[0].ID != "gemini-3-flash" {
					t.Fatalf("step 1 models = %#v, want [gemini-3-flash]", got)
				}

				// Step 2: Swap to Grant B while upstream returns 503.
				grantB := grantA.Clone()
				grantB.Metadata["access_token"] = "tok-dr-grant-b-" + name
				grantB.Metadata["refresh_token"] = "ref-dr-grant-b-" + name
				adapter.mu.Lock()
				if withPersistedHints {
					if savedHints := adapter.full[id].Metadata[antigravityPersistedHintsMetaKey]; savedHints != nil {
						grantB.Metadata[antigravityPersistedHintsMetaKey] = savedHints
					}
				} else {
					delete(grantB.Metadata, antigravityPersistedHintsMetaKey)
				}
				projB := makeProjection(grantB)
				adapter.minimal[id] = projB.Clone()
				adapter.full[id] = grantB.Clone()
				adapter.mu.Unlock()

				phase.Store(1)
				rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), projB.Clone())
				rt.WaitAntigravityProbes()
				if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
					t.Fatalf("after grant swap under 503 expected 0 models, got %d", len(got))
				}

				// Step 3: Disable the auth; pending grant verification must remain intact.
				disabledFull := grantB.Clone()
				disabledFull.Disabled = true
				disabledFull.Status = coreauth.StatusDisabled
				disabledProj := makeProjection(disabledFull)
				adapter.mu.Lock()
				adapter.minimal[id] = disabledProj.Clone()
				adapter.full[id] = disabledFull.Clone()
				adapter.mu.Unlock()

				rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), disabledProj.Clone())
				rt.WaitAntigravityProbes()
				if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
					t.Fatalf("while disabled expected 0 models, got %d", len(got))
				}
				antigravityCapabilityMu.RLock()
				_, pendingWhileDisabled := antigravityPendingGrantVerification[id]
				antigravityCapabilityMu.RUnlock()
				if !pendingWhileDisabled {
					t.Fatal("expected pending grant verification to survive disable")
				}

				// Step 4: Re-enable while Grant B still returns 503 -> registry must stay empty.
				adapter.mu.Lock()
				adapter.minimal[id] = projB.Clone()
				adapter.full[id] = grantB.Clone()
				adapter.mu.Unlock()

				rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), projB.Clone())
				rt.WaitAntigravityProbes()
				if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
					t.Fatalf("after re-enable under 503 expected 0 models (no static fallback), got %d", len(got))
				}

				// Step 5: Advance clock past retry backoff; Grant B returns 200 and registers its models.
				clockMu.Lock()
				now = now.Add(2 * time.Minute)
				clockMu.Unlock()
				phase.Store(2)
				rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), projB.Clone())
				rt.WaitAntigravityProbes()
				gotRecovered := registry.GetGlobalRegistry().GetModelsForClient(id)
				if len(gotRecovered) != 1 || gotRecovered[0].ID != "claude-sonnet-4-6" {
					t.Fatalf("after Grant B recovery expected [claude-sonnet-4-6], got %#v", gotRecovered)
				}
				antigravityCapabilityMu.RLock()
				_, stillPending := antigravityPendingGrantVerification[id]
				antigravityCapabilityMu.RUnlock()
				if stillPending {
					t.Fatal("expected pending grant verification to clear after Grant B succeeded")
				}
			})
		}
	})
}

func TestAntigravityNestedQuotaProjectPrefixRejectedIdempotentlyAndMatchesCPA(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	// Verify strict idempotence f(f(x)) == f(x) across valid, nested, whitespace, and control-char inputs.
	idempotenceInputs := []struct {
		raw  string
		want string
	}{
		{raw: "proj-a", want: "proj-a"},
		{raw: "projects/proj-a", want: "proj-a"},
		{raw: "PROJECTS/proj-a", want: "proj-a"},
		{raw: "  projects/proj-a  ", want: "proj-a"},
		{raw: "projects/", want: ""},
		{raw: "projects/projects/proj-a", want: ""},
		{raw: "PROJECTS/projects/proj-a", want: ""},
		{raw: "projects/a/b", want: ""},
		{raw: "a/b", want: ""},
		{raw: "projects/proj a", want: ""},
		{raw: "projects/ proj-a", want: ""},
		{raw: "  projects/ proj-a  ", want: ""},
		{raw: "projects/proj\ta", want: ""},
		{raw: "projects/proj\x00a", want: ""},
		{raw: "projects/\r\nproj-a", want: ""},
		{raw: "proj-a\r\n", want: ""},
		{raw: "\r\nproj-a", want: ""},
		{raw: "proj-a\n", want: ""},
		{raw: "projects/proj-a\r\n", want: ""},
		{raw: "\tproj-a\t", want: ""},
	}
	for _, tc := range idempotenceInputs {
		first := normalizeAntigravityQuotaProjectID(tc.raw)
		second := normalizeAntigravityQuotaProjectID(first)
		if first != tc.want {
			t.Fatalf("normalizeAntigravityQuotaProjectID(%q) = %q, want %q", tc.raw, first, tc.want)
		}
		if second != first {
			t.Fatalf("normalizeAntigravityQuotaProjectID not idempotent for %q: f=%q f(f)=%q", tc.raw, first, second)
		}
	}

	// Exact literal replica of CPA internal/auth/antigravity/auth.go NormalizeQuotaProjectID
	// and sdk/cliproxy/auth/antigravity_model_enums.go ResolveAntigravityAICodeQuotaProject.
	cpaNormalizeQuotaProjectID := func(raw string) string {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
			return ""
		}
		if len(trimmed) >= len("projects/") && strings.EqualFold(trimmed[:len("projects/")], "projects/") {
			trimmed = strings.TrimSpace(trimmed[len("projects/"):])
		}
		if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
			return ""
		}
		return trimmed
	}
	cpaQuotaForSnapshot := func(a *coreauth.Auth) string {
		if a != nil {
			if a.Attributes != nil {
				if qp := strings.TrimSpace(a.Attributes["quota_project"]); qp != "" {
					return cpaNormalizeQuotaProjectID(qp)
				}
			}
			if a.Metadata != nil {
				for _, key := range []string{"quota_project", "project_id", "quotaProject", "projectId", "project"} {
					if raw, ok := a.Metadata[key].(string); ok {
						if val := strings.TrimSpace(raw); val != "" {
							return cpaNormalizeQuotaProjectID(val)
						}
					}
				}
			}
		}
		return ""
	}
	cpaRouteFP := func(a *coreauth.Auth, mode string) string {
		explicitBase, explicit := resolveAntigravityExplicitAICodeBaseURL(a)
		quota := cpaQuotaForSnapshot(a)
		sum := sha256.Sum256([]byte(fmt.Sprintf("mode=%q|base=%q|explicit=%t|quota=%q", mode, explicitBase, explicit, quota)))
		return fmt.Sprintf("%x", sum)
	}

	cases := []struct {
		name                 string
		attrs                map[string]string
		meta                 map[string]any
		wantHeader           string
		wantSanitizedAttrQP  string
		wantSanitizedMetaQP  string
		wantSanitizedMetaPID string
	}{
		{
			name:       "attributes_standalone",
			attrs:      map[string]string{"quota_project": "projects/projects/proj-a"},
			meta:       map[string]any{"access_token": "tok-1", "refresh_token": "ref-1"},
			wantHeader: "",
		},
		{
			name:                 "attributes_with_project_id_fallback",
			attrs:                map[string]string{"quota_project": "projects/projects/proj-a"},
			meta:                 map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "project_id": "proj-fallback"},
			wantHeader:           "proj-fallback",
			wantSanitizedMetaPID: "proj-fallback",
		},
		{
			name:       "metadata_standalone",
			meta:       map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "quota_project": "projects/projects/proj-a"},
			wantHeader: "",
		},
		{
			name:                 "metadata_with_project_id_fallback",
			meta:                 map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "quota_project": "projects/projects/proj-a", "project_id": "proj-fallback"},
			wantHeader:           "proj-fallback",
			wantSanitizedMetaPID: "proj-fallback",
		},
		{
			name:       "metadata_project_id_nested_projects_standalone",
			meta:       map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "project_id": "projects/projects/proj-a"},
			wantHeader: "",
		},
		{
			name:       "metadata_project_id_prefix_only_standalone",
			meta:       map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "project_id": "projects/"},
			wantHeader: "",
		},
		{
			name:       "metadata_project_id_trailing_crlf_standalone",
			meta:       map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "project_id": "proj-a\r\n"},
			wantHeader: "",
		},
		{
			name:       "metadata_project_id_space_after_prefix_standalone",
			meta:       map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "project_id": "projects/ proj-a"},
			wantHeader: "",
		},
		{
			name:                 "metadata_project_id_prefixed_valid_preserved",
			meta:                 map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "project_id": "projects/proj-a"},
			wantHeader:           "proj-a",
			wantSanitizedMetaPID: "projects/proj-a",
		},
		{
			name:                 "attributes_trailing_crlf_falls_back_to_metadata_quota_project",
			attrs:                map[string]string{"quota_project": "proj-a\r\n"},
			meta:                 map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "quota_project": "qp-meta", "project_id": "proj-fallback"},
			wantHeader:           "qp-meta",
			wantSanitizedMetaQP:  "qp-meta",
			wantSanitizedMetaPID: "proj-fallback",
		},
		{
			name:                 "attributes_space_after_prefix_falls_back_to_project_id",
			attrs:                map[string]string{"quota_project": "projects/ proj-a"},
			meta:                 map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "project_id": "proj-fallback"},
			wantHeader:           "proj-fallback",
			wantSanitizedMetaPID: "proj-fallback",
		},
		{
			name:                 "metadata_quota_project_trailing_crlf_and_space_after_prefix_fall_back_to_project_id",
			attrs:                map[string]string{"quota_project": "projects/ proj-a"},
			meta:                 map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "quota_project": "proj-a\r\n", "project_id": "proj-fallback"},
			wantHeader:           "proj-fallback",
			wantSanitizedMetaPID: "proj-fallback",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()

			var gotHeader atomic.Value
			var headerPresent atomic.Bool
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
			}))
			t.Cleanup(tokenSrv.Close)
			v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
			}))
			t.Cleanup(v1internalSrv.Close)
			aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if vals, ok := r.Header["X-Goog-User-Project"]; ok && len(vals) > 0 {
					headerPresent.Store(true)
					gotHeader.Store(vals[0])
				} else {
					headerPresent.Store(false)
					gotHeader.Store("")
				}
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},"availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"]}}}`)
			}))
			t.Cleanup(aicodeSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
			t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

			meta := maps.Clone(tc.meta)
			attrs := maps.Clone(tc.attrs)
			if attrs == nil {
				attrs = make(map[string]string)
			}
			attrs["base_url"] = v1internalSrv.URL
			auth := &coreauth.Auth{
				ID:         "ag-nested-qp-" + tc.name,
				Index:      "ag-nested-qp-" + tc.name,
				Provider:   "antigravity",
				Status:     coreauth.StatusActive,
				CreatedAt:  time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC),
				Attributes: attrs,
				Metadata:   meta,
			}
			sanitized, errSan := SanitizeAuthForDownstream(auth, nil)
			if errSan != nil {
				t.Fatalf("SanitizeAuthForDownstream error = %v", errSan)
			}
			if tc.wantSanitizedAttrQP == "" {
				if _, exists := sanitized.Attributes["quota_project"]; exists {
					t.Fatalf("sanitized Attributes[quota_project] was not dropped: %q", sanitized.Attributes["quota_project"])
				}
			} else if got := sanitized.Attributes["quota_project"]; got != tc.wantSanitizedAttrQP {
				t.Fatalf("sanitized Attributes[quota_project] = %q, want %q", got, tc.wantSanitizedAttrQP)
			}
			if tc.wantSanitizedMetaQP == "" {
				if _, exists := sanitized.Metadata["quota_project"]; exists {
					t.Fatalf("sanitized Metadata[quota_project] was not dropped: %#v", sanitized.Metadata["quota_project"])
				}
			} else if got, _ := sanitized.Metadata["quota_project"].(string); got != tc.wantSanitizedMetaQP {
				t.Fatalf("sanitized Metadata[quota_project] = %q, want %q", got, tc.wantSanitizedMetaQP)
			}
			if tc.wantSanitizedMetaPID == "" {
				if _, exists := sanitized.Metadata["project_id"]; exists {
					t.Fatalf("sanitized Metadata[project_id] was not dropped: %#v", sanitized.Metadata["project_id"])
				}
			} else if got, _ := sanitized.Metadata["project_id"].(string); got != tc.wantSanitizedMetaPID {
				t.Fatalf("sanitized Metadata[project_id] = %q, want %q", got, tc.wantSanitizedMetaPID)
			}

			adapter := &antigravityEnumTestAdapter{
				fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
					minimal: map[string]*coreauth.Auth{auth.ID: sanitized.Clone()},
					full:    map[string]*coreauth.Auth{auth.ID: auth.Clone()},
				},
				kvStore: &runtimeKVTestAdapter{},
			}
			rt, errRT := NewRuntime(&config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
			})
			if errRT != nil {
				t.Fatal(errRT)
			}
			rt.SetClusterAdapter(adapter)
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

			rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), auth.Clone())
			rt.WaitAntigravityProbes()

			gotHeaderStr, _ := gotHeader.Load().(string)
			if tc.wantHeader == "" {
				if headerPresent.Load() || gotHeaderStr != "" {
					t.Fatalf("X-Goog-User-Project header = (%q, present=%v), want absent", gotHeaderStr, headerPresent.Load())
				}
			} else if !headerPresent.Load() || gotHeaderStr != tc.wantHeader {
				t.Fatalf("X-Goog-User-Project header = (%q, present=%v), want %q", gotHeaderStr, headerPresent.Load(), tc.wantHeader)
			}

			publishedFP := ojson.GetBytes(adapter.raw, "routeFingerprint").Str
			homeFP := antigravitySnapshotRouteFingerprintForMode(auth, config.AntigravityAICodeEndpointModeAuto)
			cpaFP := cpaRouteFP(sanitized, config.AntigravityAICodeEndpointModeAuto)
			if publishedFP == "" || publishedFP != homeFP || publishedFP != cpaFP {
				t.Fatalf("routeFingerprint mismatch: published=%q home=%q cpa=%q", publishedFP, homeFP, cpaFP)
			}
			if tc.wantSanitizedMetaPID != "" {
				adapter.mu.Lock()
				persistedMeta := maps.Clone(adapter.full[auth.ID].Metadata)
				adapter.mu.Unlock()
				if _, okParsed := parsePersistedAntigravityCapabilityHints(persistedMeta, antigravityProjectID(sanitized), v1internalSrv.URL); !okParsed {
					t.Fatalf("persisted capability hints did not match sanitized project_id %q (hints=%#v)", antigravityProjectID(sanitized), persistedMeta[antigravityPersistedHintsMetaKey])
				}
			}
		})
	}
}

func TestRuntimeMintAntigravityAICodeToken(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	var tokenCalls atomic.Int32
	var tokenMode atomic.Int32 // 0=ok, 1=invalid_scope, 2=transient_503
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		switch tokenMode.Load() {
		case 1:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_scope","error_description":"missing auth/aicode"}`)
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":"temporarily_unavailable"}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-minted-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}
	}))
	t.Cleanup(tokenSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	now := time.Date(2026, 7, 11, 8, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	t.Run("cluster_projection_resolves_full_auth_reuses_warm_ttl_and_skips_kv", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		tokenCalls.Store(0)
		tokenMode.Store(0)

		fullAuth := &coreauth.Auth{
			ID:       "ag-cluster-mint-1",
			Index:    "ag-cluster-mint-1",
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "cluster-secret-ref",
			},
		}
		projection, errSan := SanitizeAuthForDownstream(fullAuth, nil)
		if errSan != nil {
			t.Fatalf("SanitizeAuthForDownstream() error = %v", errSan)
		}
		projection.RuntimeProjection = true
		if projection.Metadata["refresh_token"] != nil {
			t.Fatal("sanitized projection must not contain refresh_token")
		}

		kvStore := &runtimeKVTestAdapter{enabled: true}
		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{fullAuth.ID: projection.Clone()},
				full:    map[string]*coreauth.Auth{fullAuth.ID: fullAuth.Clone()},
			},
			kvStore: kvStore,
		}
		rt, errRT := NewRuntime(&config.Config{})
		if errRT != nil {
			t.Fatal(errRT)
		}
		rt.SetClusterAdapter(adapter)
		t.Cleanup(func() {
			rt.Stop()
			registry.GetGlobalRegistry().UnregisterClient(fullAuth.ID)
		})
		if _, errReg := rt.CoreManager().Register(coreauth.WithSkipPersist(t.Context()), projection.Clone()); errReg != nil {
			t.Fatalf("Register(projection) error = %v", errReg)
		}

		grantScope, _ := projection.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey].(string)
		accessHash := coreauth.AccessTokenSHA256(projection)

		// Empty binding (both grant_scope and access_token_sha256 empty) MUST reject immediately.
		if resEmpty, errEmpty := rt.MintAntigravityAICodeToken(t.Context(), projection.EnsureIndex(), "", ""); !errors.Is(errEmpty, ErrAntigravityAICodeAuthMismatch) || resEmpty != (AntigravityAICodeTokenResult{}) {
			t.Fatalf("MintAntigravityAICodeToken(empty binding) = (%+v, %v), want zero result + ErrAntigravityAICodeAuthMismatch", resEmpty, errEmpty)
		}
		if tokenCalls.Load() != 0 {
			t.Fatalf("tokenCalls after empty binding rejection = %d, want 0", tokenCalls.Load())
		}

		res1, errMint1 := rt.MintAntigravityAICodeToken(t.Context(), projection.EnsureIndex(), grantScope, accessHash)
		if errMint1 != nil {
			t.Fatalf("MintAntigravityAICodeToken(1) error = %v", errMint1)
		}
		if res1.AccessToken != "aicode-minted-tok" || res1.ExpiresIn != 3600 || res1.VerifiedGrantScope != grantScope || res1.VerifiedAccessTokenSHA256 != "" {
			t.Fatalf("MintAntigravityAICodeToken(1) = %+v, want (aicode-minted-tok, 3600, grant=%q, hash=%q)", res1, grantScope, "")
		}
		if tokenCalls.Load() != 1 {
			t.Fatalf("tokenCalls = %d, want 1", tokenCalls.Load())
		}

		// Advance clock 15 minutes and verify warm cache reuse returns exact remaining TTL and verified grant.
		now = now.Add(15 * time.Minute)
		res2, errMint2 := rt.MintAntigravityAICodeToken(t.Context(), projection.EnsureIndex(), grantScope, accessHash)
		if errMint2 != nil {
			t.Fatalf("MintAntigravityAICodeToken(2) error = %v", errMint2)
		}
		if res2.AccessToken != "aicode-minted-tok" || res2.ExpiresIn != 2700 || res2.VerifiedGrantScope != grantScope || res2.VerifiedAccessTokenSHA256 != "" {
			t.Fatalf("MintAntigravityAICodeToken(2) = %+v, want (aicode-minted-tok, 2700, grant=%q, hash=%q)", res2, grantScope, "")
		}
		if tokenCalls.Load() != 1 {
			t.Fatalf("tokenCalls after warm hit = %d, want 1", tokenCalls.Load())
		}

		// Hash-only binding echoes verified_access_token_sha256 without verified_grant_scope.
		resHash, errMintHash := rt.MintAntigravityAICodeToken(t.Context(), projection.EnsureIndex(), "", accessHash)
		if errMintHash != nil {
			t.Fatalf("MintAntigravityAICodeToken(hash-only) error = %v", errMintHash)
		}
		if resHash.AccessToken != "aicode-minted-tok" || resHash.ExpiresIn != 2700 || resHash.VerifiedGrantScope != "" || resHash.VerifiedAccessTokenSHA256 != accessHash {
			t.Fatalf("MintAntigravityAICodeToken(hash-only) = %+v, want (aicode-minted-tok, 2700, grant=%q, hash=%q)", resHash, "", accessHash)
		}
		kvStore.mu.Lock()
		kvCalls := append([]string(nil), kvStore.calls...)
		kvStore.mu.Unlock()
		if len(kvCalls) != 0 {
			t.Fatalf("MintAntigravityAICodeToken unexpectedly touched KV: %v", kvCalls)
		}
	})

	t.Run("standalone_guards_tos_no_refresh_invalid_scope_transient_and_not_found", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		tokenCalls.Store(0)
		tokenMode.Store(0)

		rt, errRT := NewRuntime(&config.Config{
			Antigravity: config.AntigravityConfig{
				SkipRefreshOnTOSViolation: true,
			},
		})
		if errRT != nil {
			t.Fatal(errRT)
		}
		t.Cleanup(rt.Stop)

		register := func(a *coreauth.Auth) *coreauth.Auth {
			t.Helper()
			reg, errReg := rt.CoreManager().Register(coreauth.WithSkipPersist(t.Context()), a)
			if errReg != nil {
				t.Fatalf("Register(%s) error = %v", a.ID, errReg)
			}
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
			return reg
		}

		activeAG := register(&coreauth.Auth{
			ID:       "ag-standalone-active",
			Index:    "idx-ag-active",
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "tok", "refresh_token": "ref-standalone-1"},
		})
		noRefreshAG := register(&coreauth.Auth{
			ID:       "ag-standalone-noref",
			Index:    "idx-ag-noref",
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "tok"},
		})
		tosAG := register(&coreauth.Auth{
			ID:       "ag-standalone-tos",
			Index:    "idx-ag-tos",
			Provider: "antigravity",
			Status:   coreauth.StatusError,
			Metadata: map[string]any{
				"access_token":    "tok",
				"refresh_token":   "ref-tos-1",
				"disabled_reason": "TOS_VIOLATION",
			},
		})
		disabledAG := register(&coreauth.Auth{
			ID:       "ag-standalone-disabled",
			Index:    "idx-ag-disabled",
			Provider: "antigravity",
			Status:   coreauth.StatusDisabled,
			Disabled: true,
			Metadata: map[string]any{"access_token": "tok", "refresh_token": "ref-disabled"},
		})
		otherProvider := register(&coreauth.Auth{
			ID:       "gemini-standalone",
			Index:    "idx-gemini",
			Provider: "gemini",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "tok", "refresh_token": "ref-gemini"},
		})
		noAccessAG := register(&coreauth.Auth{
			ID:       "ag-standalone-noaccess",
			Index:    "idx-ag-noaccess",
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"refresh_token": "ref-standalone-noaccess"},
		})

		activeGrant := coreauth.AntigravitySignatureGrantIdentity(activeAG)
		activeHash := coreauth.AccessTokenSHA256(activeAG)
		noRefHash := coreauth.AccessTokenSHA256(noRefreshAG)
		tosGrant := coreauth.AntigravitySignatureGrantIdentity(tosAG)

		// Empty binding on an active credential MUST immediately reject with ErrAntigravityAICodeAuthMismatch.
		if resUnbound, errUnbound := rt.MintAntigravityAICodeToken(t.Context(), activeAG.Index, "", ""); !errors.Is(errUnbound, ErrAntigravityAICodeAuthMismatch) || resUnbound != (AntigravityAICodeTokenResult{}) {
			t.Fatalf("MintAntigravityAICodeToken(unbound) = (%+v, %v), want ErrAntigravityAICodeAuthMismatch", resUnbound, errUnbound)
		}

		// Observed access_token_sha256 against a credential with NO access_token MUST reject with ErrAntigravityAICodeAuthMismatch.
		if resNoAccess, errNoAccess := rt.MintAntigravityAICodeToken(t.Context(), noAccessAG.Index, "", activeHash); !errors.Is(errNoAccess, ErrAntigravityAICodeAuthMismatch) || resNoAccess != (AntigravityAICodeTokenResult{}) {
			t.Fatalf("MintAntigravityAICodeToken(noAccess + hash) = (%+v, %v), want ErrAntigravityAICodeAuthMismatch", resNoAccess, errNoAccess)
		}

		// Missing, disabled, and non-antigravity credentials return ErrAntigravityAICodeAuthNotFound.
		for _, idx := range []string{"", "idx-missing", disabledAG.Index, otherProvider.Index} {
			if _, errNotFound := rt.MintAntigravityAICodeToken(t.Context(), idx, activeGrant, ""); !errors.Is(errNotFound, ErrAntigravityAICodeAuthNotFound) {
				t.Fatalf("MintAntigravityAICodeToken(%q) err = %v, want ErrAntigravityAICodeAuthNotFound", idx, errNotFound)
			}
		}

		// Missing refresh_token returns ErrAntigravityAICodeScopeInsufficient without hitting OAuth.
		if _, errNoRef := rt.MintAntigravityAICodeToken(t.Context(), noRefreshAG.Index, "", noRefHash); !errors.Is(errNoRef, ErrAntigravityAICodeScopeInsufficient) {
			t.Fatalf("MintAntigravityAICodeToken(noRefresh) err = %v, want ErrAntigravityAICodeScopeInsufficient", errNoRef)
		}

		// TOS_VIOLATION with skip-refresh-on-tos-violation skips OAuth and does NOT map to scope_insufficient or auth_mismatch.
		if _, errTOS := rt.MintAntigravityAICodeToken(t.Context(), tosAG.Index, tosGrant, ""); errTOS == nil || errors.Is(errTOS, ErrAntigravityAICodeScopeInsufficient) || errors.Is(errTOS, ErrAntigravityAICodeAuthNotFound) || errors.Is(errTOS, ErrAntigravityAICodeAuthMismatch) {
			t.Fatalf("MintAntigravityAICodeToken(TOS) err = %v, want non-scope transient skip error", errTOS)
		}
		if tokenCalls.Load() != 0 {
			t.Fatalf("tokenCalls after guard rejections = %d, want 0", tokenCalls.Load())
		}

		// Transient 503 returns non-scope error without setting scope cooldown.
		tokenMode.Store(2)
		if _, err503 := rt.MintAntigravityAICodeToken(t.Context(), activeAG.Index, activeGrant, ""); err503 == nil || errors.Is(err503, ErrAntigravityAICodeScopeInsufficient) || errors.Is(err503, ErrAntigravityAICodeAuthNotFound) || errors.Is(err503, ErrAntigravityAICodeAuthMismatch) {
			t.Fatalf("MintAntigravityAICodeToken(503) err = %v, want transient error", err503)
		}
		tokenMode.Store(0)
		if resOK, errOK := rt.MintAntigravityAICodeToken(t.Context(), activeAG.Index, activeGrant, ""); errOK != nil || resOK.AccessToken != "aicode-minted-tok" || resOK.ExpiresIn != 3600 || resOK.VerifiedGrantScope != activeGrant || resOK.VerifiedAccessTokenSHA256 != "" {
			t.Fatalf("MintAntigravityAICodeToken(after 503) = (%+v, %v), want success with verified grant", resOK, errOK)
		}

		// invalid_scope returns ErrAntigravityAICodeScopeInsufficient and activates cooldown.
		resetAntigravityAICodeProbeCaches()
		tokenCalls.Store(0)
		tokenMode.Store(1)
		if _, errScope1 := rt.MintAntigravityAICodeToken(t.Context(), activeAG.Index, activeGrant, ""); !errors.Is(errScope1, ErrAntigravityAICodeScopeInsufficient) {
			t.Fatalf("MintAntigravityAICodeToken(invalid_scope) err = %v, want ErrAntigravityAICodeScopeInsufficient", errScope1)
		}
		tokenMode.Store(0)
		if _, errScope2 := rt.MintAntigravityAICodeToken(t.Context(), activeAG.Index, activeGrant, ""); !errors.Is(errScope2, ErrAntigravityAICodeScopeInsufficient) {
			t.Fatalf("MintAntigravityAICodeToken(cooldown) err = %v, want ErrAntigravityAICodeScopeInsufficient", errScope2)
		}
		if tokenCalls.Load() != 1 {
			t.Fatalf("tokenCalls during cooldown = %d, want 1", tokenCalls.Load())
		}
	})

	t.Run("grant_identity_mismatch_never_mints_replacement_credential", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		tokenCalls.Store(0)
		tokenMode.Store(0)

		var mintedRefreshTokens []string
		var mu sync.Mutex
		strictSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rtVal := r.FormValue("refresh_token")
			mu.Lock()
			mintedRefreshTokens = append(mintedRefreshTokens, rtVal)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-for-%s","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, rtVal)
		}))
		t.Cleanup(strictSrv.Close)

		prevEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = strictSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = prevEP })

		credA := &coreauth.Auth{
			ID:       "ag-slot-swap-1",
			Index:    "ag-slot-swap-1",
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "broad-a",
				"refresh_token": "ref-a",
			},
		}
		dispatchedA, errSanA := SanitizeAuthForDownstream(credA, nil)
		if errSanA != nil {
			t.Fatalf("SanitizeAuthForDownstream(credA) error = %v", errSanA)
		}
		grantScopeA, _ := dispatchedA.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey].(string)
		accessHashA := coreauth.AccessTokenSHA256(dispatchedA)
		if grantScopeA == "" || accessHashA == "" {
			t.Fatalf("dispatchedA missing identity: grant=%q hash=%q", grantScopeA, accessHashA)
		}

		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{credA.ID: dispatchedA.Clone()},
				full:    map[string]*coreauth.Auth{credA.ID: credA.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{enabled: true},
		}
		rt, errRT := NewRuntime(&config.Config{})
		if errRT != nil {
			t.Fatal(errRT)
		}
		rt.SetClusterAdapter(adapter)
		t.Cleanup(func() {
			rt.Stop()
			registry.GetGlobalRegistry().UnregisterClient(credA.ID)
		})
		projA := dispatchedA.Clone()
		projA.RuntimeProjection = true
		if _, errReg := rt.CoreManager().Register(coreauth.WithSkipPersist(t.Context()), projA); errReg != nil {
			t.Fatalf("Register(projA) error = %v", errReg)
		}

		// Valid grant scope mints Credential A and echoes verified_grant_scope.
		resA, errMintA := rt.MintAntigravityAICodeToken(t.Context(), dispatchedA.EnsureIndex(), grantScopeA, accessHashA)
		if errMintA != nil || resA.AccessToken != "tok-for-ref-a" || resA.ExpiresIn != 3600 || resA.VerifiedGrantScope != grantScopeA || resA.VerifiedAccessTokenSHA256 != "" {
			t.Fatalf("MintAntigravityAICodeToken(credA) = (%+v, %v), want (tok-for-ref-a, 3600, grant=%q)", resA, errMintA, grantScopeA)
		}

		// Routine access_token rotation on the same Credential A still matches grantScopeA.
		rotatedA := credA.Clone()
		rotatedA.Metadata["access_token"] = "broad-a-rotated"
		adapter.mu.Lock()
		adapter.full[credA.ID] = rotatedA
		adapter.mu.Unlock()
		resARotated, errMintRot := rt.MintAntigravityAICodeToken(t.Context(), dispatchedA.EnsureIndex(), grantScopeA, accessHashA)
		if errMintRot != nil || resARotated.AccessToken != "tok-for-ref-a" || resARotated.VerifiedGrantScope != grantScopeA || resARotated.VerifiedAccessTokenSHA256 != "" {
			t.Fatalf("MintAntigravityAICodeToken(rotated credA) = (%+v, %v), want tok-for-ref-a with verified grant", resARotated, errMintRot)
		}

		// Replace same auth_index with Credential B (different account).
		credB := &coreauth.Auth{
			ID:       credA.ID,
			Index:    credA.Index,
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "broad-b",
				"refresh_token": "ref-b",
			},
		}
		adapter.mu.Lock()
		adapter.full[credA.ID] = credB.Clone()
		adapter.mu.Unlock()

		// Stale grantScopeA MUST return ErrAntigravityAICodeAuthMismatch without minting ref-b.
		if resMismatch, errMismatch := rt.MintAntigravityAICodeToken(t.Context(), dispatchedA.EnsureIndex(), grantScopeA, accessHashA); !errors.Is(errMismatch, ErrAntigravityAICodeAuthMismatch) || resMismatch != (AntigravityAICodeTokenResult{}) {
			t.Fatalf("MintAntigravityAICodeToken(stale grantScopeA) = (%+v, %v), want ErrAntigravityAICodeAuthMismatch", resMismatch, errMismatch)
		}
		// Fallback check: empty grant_scope + stale access_token_sha256 MUST also return ErrAntigravityAICodeAuthMismatch.
		if resHashMismatch, errHashMismatch := rt.MintAntigravityAICodeToken(t.Context(), dispatchedA.EnsureIndex(), "", accessHashA); !errors.Is(errHashMismatch, ErrAntigravityAICodeAuthMismatch) || resHashMismatch != (AntigravityAICodeTokenResult{}) {
			t.Fatalf("MintAntigravityAICodeToken(stale accessHashA) = (%+v, %v), want ErrAntigravityAICodeAuthMismatch", resHashMismatch, errHashMismatch)
		}
		// Empty binding MUST also return ErrAntigravityAICodeAuthMismatch without minting ref-b.
		if resEmpty, errEmpty := rt.MintAntigravityAICodeToken(t.Context(), dispatchedA.EnsureIndex(), "", ""); !errors.Is(errEmpty, ErrAntigravityAICodeAuthMismatch) || resEmpty != (AntigravityAICodeTokenResult{}) {
			t.Fatalf("MintAntigravityAICodeToken(empty binding) = (%+v, %v), want ErrAntigravityAICodeAuthMismatch", resEmpty, errEmpty)
		}
		// Replacement credential without access_token MUST reject observed access_token_sha256.
		credBNoAccess := credB.Clone()
		delete(credBNoAccess.Metadata, "access_token")
		adapter.mu.Lock()
		adapter.full[credA.ID] = credBNoAccess
		adapter.mu.Unlock()
		if resNoAccess, errNoAccess := rt.MintAntigravityAICodeToken(t.Context(), dispatchedA.EnsureIndex(), "", accessHashA); !errors.Is(errNoAccess, ErrAntigravityAICodeAuthMismatch) || resNoAccess != (AntigravityAICodeTokenResult{}) {
			t.Fatalf("MintAntigravityAICodeToken(replacement without access_token) = (%+v, %v), want ErrAntigravityAICodeAuthMismatch", resNoAccess, errNoAccess)
		}
		mu.Lock()
		mintedSnapshot := slices.Clone(mintedRefreshTokens)
		mu.Unlock()
		if slices.Contains(mintedSnapshot, "ref-b") {
			t.Fatalf("Credential B refresh_token was minted for Credential A stale request: %v", mintedSnapshot)
		}
	})
}

func TestAntigravityModelProbeRejectsInsecureCustomAICodeBaseURL(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("AICODE_ENDPOINT_URL", "")

	unsafeAuth := &coreauth.Auth{
		ID:       "ag-http-business-aicode",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "ref-http-business",
			"base_url":      "http://businessaicode.googleapis.com",
		},
	}

	// Plaintext http://businessaicode.googleapis.com MUST remain excluded from v1internal CCPA probes.
	v1internalURLs := effectiveAntigravityV1InternalBaseURLs(unsafeAuth)
	if len(v1internalURLs) != 1 || v1internalURLs[0] != strings.TrimRight(antigravityModelDefaultBaseURL, "/") {
		t.Fatalf("effectiveAntigravityV1InternalBaseURLs(http businessaicode) = %v, want [%s]", v1internalURLs, antigravityModelDefaultBaseURL)
	}

	// Plaintext http://businessaicode.googleapis.com MUST be rejected as an AICode Bearer target
	// and fall back to the default HTTPS endpoint.
	if explicitBase, explicit := resolveAntigravityExplicitAICodeBaseURL(unsafeAuth); explicit || explicitBase != "" {
		t.Fatalf("resolveAntigravityExplicitAICodeBaseURL(http businessaicode) = (%q, %v), want (\"\", false)", explicitBase, explicit)
	}
	probeBase, hasExplicit := resolveAntigravityAICodeProbeBaseURL(unsafeAuth)
	if hasExplicit || probeBase != antigravityAICodeDefaultProdEndpoint {
		t.Fatalf("resolveAntigravityAICodeProbeBaseURL(http businessaicode) = (%q, %v), want (%q, false)", probeBase, hasExplicit, antigravityAICodeDefaultProdEndpoint)
	}

	// Verify validator accepts only clean HTTPS trusted Google AICode hosts and rejects unsafe URLs.
	validCases := map[string]string{
		"https://aicode.googleapis.com":                 "https://aicode.googleapis.com",
		"https://businessaicode.googleapis.com:443/":    "https://businessaicode.googleapis.com",
		"HTTPS://Preprod-AICode.Sandbox.GoogleAPIs.com": "https://preprod-aicode.sandbox.googleapis.com",
	}
	for raw, want := range validCases {
		got, ok := validateAntigravityCustomAICodeBaseURL(raw)
		if !ok || got != want {
			t.Fatalf("validateAntigravityCustomAICodeBaseURL(%q) = (%q, %v), want (%q, true)", raw, got, ok, want)
		}
	}
	invalidCases := []string{
		"http://businessaicode.googleapis.com",
		"https://businessaicode.googleapis.com.",
		"https://businessaicode.googleapis.com:8443",
		"https://user:pass@businessaicode.googleapis.com",
		"https://businessaicode.googleapis.com/v1alpha",
		"https://businessaicode.googleapis.com?foo=bar",
		"https://businessaicode.googleapis.com#frag",
		"https://evil.example.com",
	}
	for _, raw := range invalidCases {
		if got, ok := validateAntigravityCustomAICodeBaseURL(raw); ok || got != "" {
			t.Fatalf("validateAntigravityCustomAICodeBaseURL(%q) = (%q, %v), want (\"\", false)", raw, got, ok)
		}
	}

	// End-to-end probe: insecure credential base_url falls back to default prod endpoint (not plaintext HTTP).
	var defaultProdHits atomic.Int32
	var seenAuthHeader atomic.Value
	defaultProdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defaultProdHits.Add(1)
		seenAuthHeader.Store(r.Header.Get("Authorization"))
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
	}))
	t.Cleanup(defaultProdSrv.Close)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-safe-fallback","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	origProdEP := antigravityAICodeProdEndpoint
	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeProdEndpoint = defaultProdSrv.URL
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() {
		antigravityAICodeProdEndpoint = origProdEP
		antigravityAICodeTokenEndpoint = origTokenEP
	})

	rt := &Runtime{}
	cfgResp, _, resolvedEP, outcome, _ := rt.probeAntigravityAICodeControlPlane(
		context.Background(),
		unsafeAuth,
		&config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto}},
		config.AntigravityAICodeEndpointModeAuto,
		"",
		"antigravity/test",
	)
	if outcome != antigravityAICodeProbeSuccess || cfgResp == nil {
		t.Fatalf("probeAntigravityAICodeControlPlane outcome = %v, cfgResp = %#v, want success via default prod fallback", outcome, cfgResp)
	}
	if resolvedEP != defaultProdSrv.URL {
		t.Fatalf("resolvedEP = %q, want default fallback %q", resolvedEP, defaultProdSrv.URL)
	}
	if defaultProdHits.Load() != 1 || seenAuthHeader.Load() != "Bearer tok-safe-fallback" {
		t.Fatalf("default prod fallback hits=%d auth=%v, want 1 / Bearer tok-safe-fallback", defaultProdHits.Load(), seenAuthHeader.Load())
	}

	// Explicit AICODE_ENDPOINT_URL operator/test override continues to take precedence.
	t.Setenv("AICODE_ENDPOINT_URL", "http://127.0.0.1:18080/")
	envBase, envExplicit := resolveAntigravityExplicitAICodeBaseURL(unsafeAuth)
	if !envExplicit || envBase != "http://127.0.0.1:18080" {
		t.Fatalf("resolveAntigravityExplicitAICodeBaseURL(AICODE_ENDPOINT_URL) = (%q, %v), want (http://127.0.0.1:18080, true)", envBase, envExplicit)
	}
}

func TestParseAntigravityAICodeConfigRejectsWrongTypedNestedFields(t *testing.T) {
	wrongTypedCases := []struct {
		name    string
		payload string
	}{
		{name: "experience_model_number", payload: `{"availableExperiences":[{"name":"x","model":42}]}`},
		{name: "experience_disabled_string", payload: `{"availableExperiences":[{"name":"x","disabled":"yes"}]}`},
		{name: "experience_name_number", payload: `{"availableExperiences":[{"name":123}]}`},
		{name: "experience_clientModelEnumName_bool", payload: `{"availableExperiences":[{"name":"x","clientModelEnumName":true}]}`},
		{name: "experience_surfaceConfig_string", payload: `{"availableExperiences":[{"name":"x","surfaceConfig":"bad"}]}`},
		{name: "experience_surfaceConfig_disabled_string", payload: `{"availableExperiences":[{"name":"x","surfaceConfig":{"disabled":"yes"}}]}`},
		{name: "experience_surfaceConfig_enum_number", payload: `{"availableExperiences":[{"name":"x","surfaceConfig":{"clientModelEnumName":42}}]}`},
		{name: "experience_model_disabled_number", payload: `{"availableExperiences":[{"name":"x","model":{"modelId":"m","disabled":1}}]}`},
		{name: "availableModels_disabled_number", payload: `{"availableModels":[{"modelName":"m","disabled":123}]}`},
		{name: "availableModels_modelName_number", payload: `{"availableModels":[{"modelName":99}]}`},
		{name: "availableModels_clientModelEnumName_bool", payload: `{"availableModels":[{"modelId":"m","clientModelEnumName":true}]}`},
		{name: "availableModels_supportedFeatures_string", payload: `{"availableModels":[{"modelId":"m","supportedFeatures":"SEARCH_AS_A_TOOL"}]}`},
		{name: "availableModels_supportsAdaptiveThinking_string", payload: `{"availableModels":[{"modelId":"m","supportsAdaptiveThinking":"true"}]}`},
	}
	for _, tc := range wrongTypedCases {
		t.Run(tc.name, func(t *testing.T) {
			if cfg, ok := parseAntigravityAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
				t.Fatalf("parseAntigravityAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
			}
		})
	}

	// Absent/null fields, valid empty catalogs, and all-disabled catalogs remain accepted.
	validCases := []struct {
		name    string
		payload string
	}{
		{name: "empty_lists", payload: `{"availableExperiences":[],"availableModels":[]}`},
		{name: "null_nested_fields", payload: `{"availableExperiences":[{"name":null,"model":null,"disabled":null,"surfaceConfig":null,"clientModelEnumName":null}],"availableModels":[{"modelId":"gemini-3-flash","disabled":null,"supportedFeatures":null}]}`},
		{name: "all_disabled_catalog", payload: `{"availableExperiences":[{"name":"exp-1","disabled":true,"model":{"modelId":"gemini-3-flash"}}],"availableModels":[{"modelId":"gemini-3-pro","disabled":true}]}`},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			cfg, ok := parseAntigravityAICodeConfig([]byte(tc.payload))
			if !ok || cfg == nil {
				t.Fatalf("parseAntigravityAICodeConfig(%s) = (%+v, %v), want valid non-nil config", tc.payload, cfg, ok)
			}
		})
	}

	// Top-level experience disabled=true must disable the experience even when surfaceConfig is absent.
	disabledCfg, okDisabled := parseAntigravityAICodeConfig([]byte(`{"availableExperiences":[{"name":"exp-off","disabled":true,"clientModelEnumName":"MODEL_OFF","model":{"modelId":"gemini-off"}}]}`))
	if !okDisabled || disabledCfg == nil || len(disabledCfg.AvailableExperiences) != 1 || !disabledCfg.AvailableExperiences[0].Disabled || len(disabledCfg.ModelToExperience) != 0 {
		t.Fatalf("top-level disabled experience parsed unexpectedly: cfg=%+v ok=%v", disabledCfg, okDisabled)
	}
}

func TestAntigravityModelProbeCustomAICodeBaseURLCandidateScanAndControlChars(t *testing.T) {
	t.Setenv("AICODE_ENDPOINT_URL", "")

	// Control characters and non-ASCII whitespace MUST be rejected before trimming.
	for _, raw := range []string{
		"https://businessaicode.googleapis.com\r\n",
		"https://businessaicode.googleapis.com\n",
		"\thttps://businessaicode.googleapis.com",
		"\u00a0https://businessaicode.googleapis.com",
		"https://businessaicode.googleapis.com\u00a0",
	} {
		if got, ok := validateAntigravityCustomAICodeBaseURL(raw); ok || got != "" {
			t.Fatalf("validateAntigravityCustomAICodeBaseURL(%q) = (%q, %v), want (\"\", false)", raw, got, ok)
		}
	}
	// Outer ASCII spaces around a valid URL remain accepted.
	if got, ok := validateAntigravityCustomAICodeBaseURL("  https://businessaicode.googleapis.com/  "); !ok || got != "https://businessaicode.googleapis.com" {
		t.Fatalf("validateAntigravityCustomAICodeBaseURL(ascii spaces) = (%q, %v), want (https://businessaicode.googleapis.com, true)", got, ok)
	}

	// Neither an invalid management origin nor a credential metadata origin is usable.
	fallbackAuth := &coreauth.Auth{
		ID:         "ag-base-url-scan-1",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
	}
	if got, ok := resolveAntigravityExplicitAICodeBaseURL(fallbackAuth); ok || got != "" {
		t.Fatalf("credential origin was treated as trusted: (%q, %v)", got, ok)
	}
	v1internalURLs := effectiveAntigravityV1InternalBaseURLs(fallbackAuth)
	if len(v1internalURLs) != 1 || v1internalURLs[0] != strings.TrimRight(antigravityModelDefaultBaseURL, "/") {
		t.Fatalf("effectiveAntigravityV1InternalBaseURLs(http attr + https meta) = %v, want [%s]", v1internalURLs, antigravityModelDefaultBaseURL)
	}

	// Raw trailing CRLF in Metadata["base_url"] MUST be rejected (not trimmed away before validation).
	crlfAuth := &coreauth.Auth{
		ID:       "ag-base-url-crlf",
		Provider: "antigravity",
		Metadata: map[string]any{"base_url": "https://businessaicode.googleapis.com\r\n"},
	}
	if got, ok := resolveAntigravityExplicitAICodeBaseURL(crlfAuth); ok || got != "" {
		t.Fatalf("resolveAntigravityExplicitAICodeBaseURL(crlf) = (%q, %v), want (\"\", false)", got, ok)
	}

	// Continue scanning management origins, without considering credential metadata.
	multiSlotAuth := &coreauth.Auth{
		ID:       "ag-base-url-multislot",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":  "https://businessaicode.googleapis.com\r\n",
			"base_urls": "http://aicode.googleapis.com,https://preprod-aicode.sandbox.googleapis.com/",
		},
		Metadata: map[string]any{
			"base_url":  "http://businessaicode.googleapis.com",
			"baseUrl":   "https://aicode.googleapis.com\n",
			"base_urls": []any{"http://businessaicode.googleapis.com", "https://preprod-aicode.sandbox.googleapis.com/"},
		},
	}
	if got, ok := resolveAntigravityExplicitAICodeBaseURL(multiSlotAuth); !ok || got != "https://preprod-aicode.sandbox.googleapis.com" {
		t.Fatalf("resolveAntigravityExplicitAICodeBaseURL(multi-slot) = (%q, %v), want (https://preprod-aicode.sandbox.googleapis.com, true)", got, ok)
	}
}

func TestAntigravityModelProbeLegacyQuotaProjectAliasParity(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	var gotHeader atomic.Value
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-legacy-qp","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)
	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader.Store(r.Header.Get("X-Goog-User-Project"))
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},"availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"]}}}`)
	}))
	t.Cleanup(aicodeSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

	// Credential with ONLY Metadata["quotaProject"] = "proj-legacy" must resolve to "proj-legacy"
	// identically across Home model probe (header + routeFingerprint), SanitizeAuthForDownstream, and CPA.
	auth := &coreauth.Auth{
		ID:         "ag-only-quotaProject-legacy",
		Index:      "ag-only-quotaProject-legacy",
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": v1internalSrv.URL},
		Metadata: map[string]any{
			"access_token":  "tok-legacy",
			"refresh_token": "ref-legacy",
			"quotaProject":  "proj-legacy",
		},
	}
	if got := resolveAntigravityAICodeQuotaProject(auth); got != "proj-legacy" {
		t.Fatalf("resolveAntigravityAICodeQuotaProject(only quotaProject) = %q, want proj-legacy", got)
	}
	sanitized, errSan := SanitizeAuthForDownstream(auth, nil)
	if errSan != nil {
		t.Fatalf("SanitizeAuthForDownstream() error = %v", errSan)
	}
	if gotMeta, _ := sanitized.Metadata["quotaProject"].(string); gotMeta != "proj-legacy" {
		t.Fatalf("sanitized Metadata[quotaProject] = %q, want proj-legacy", gotMeta)
	}
	homeFP := antigravitySnapshotRouteFingerprintForMode(auth, config.AntigravityAICodeEndpointModeAuto)
	sanitizedFP := antigravitySnapshotRouteFingerprintForMode(sanitized, config.AntigravityAICodeEndpointModeAuto)
	if homeFP == "" || homeFP != sanitizedFP {
		t.Fatalf("routeFingerprint mismatch: home=%q sanitized=%q", homeFP, sanitizedFP)
	}

	adapter := &antigravityEnumTestAdapter{
		fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
			minimal: map[string]*coreauth.Auth{auth.ID: sanitized.Clone()},
			full:    map[string]*coreauth.Auth{auth.ID: auth.Clone()},
		},
		kvStore: &runtimeKVTestAdapter{},
	}
	rt, errRT := NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	})
	if errRT != nil {
		t.Fatal(errRT)
	}
	rt.SetClusterAdapter(adapter)
	t.Cleanup(func() {
		rt.Stop()
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), auth.Clone())
	rt.WaitAntigravityProbes()

	if gotHdr, _ := gotHeader.Load().(string); gotHdr != "proj-legacy" {
		t.Fatalf("X-Goog-User-Project header = %q, want proj-legacy", gotHdr)
	}
	publishedFP := ojson.GetBytes(adapter.raw, "routeFingerprint").Str
	wantCPASum := sha256.Sum256([]byte(fmt.Sprintf("mode=%q|base=%q|explicit=%t|quota=%q", config.AntigravityAICodeEndpointModeAuto, strings.TrimRight(aicodeSrv.URL, "/"), true, "proj-legacy")))
	wantCPAFP := fmt.Sprintf("%x", wantCPASum)
	if publishedFP != homeFP || publishedFP != wantCPAFP {
		t.Fatalf("published routeFingerprint = %q, home = %q, want CPA %q", publishedFP, homeFP, wantCPAFP)
	}
}

func TestParseAntigravityAICodeConfigProtoJSONEnumsAndRepeatedArrayElementValidation(t *testing.T) {
	t.Run("accepts_numeric_and_string_protojson_enums_and_valid_lists", func(t *testing.T) {
		payload := `{
			"experimentConfig": {
				"enabledExperimentIds": [101, "202"],
				"experimentFlags": [
					{"name": "list-flag", "int32ListValue": {"values": [1, 2]}, "int64ListValue": {"values": ["3", 4]}, "stringListValue": {"values": ["a", "b"]}}
				]
			},
			"availableModels": [
				{
					"modelId": "gemini-numeric-enums",
					"modelProvider": 1,
					"supportedThinkingLevels": [2, "HIGH", 6],
					"supportedFeatures": [5, "THINKING", 99],
					"agySupportedMimeTypes": ["image/png", "application/pdf"]
				},
				{
					"modelId": "claude-numeric-provider",
					"modelProvider": 2,
					"supportedThinkingLevels": [],
					"supportedFeatures": [],
					"agySupportedMimeTypes": []
				},
				{
					"modelId": "unknown-numeric-provider",
					"modelProvider": 99
				},
				{
					"modelId": "string-provider",
					"modelProvider": "MODEL_PROVIDER_GOOGLE"
				}
			],
			"agySurfaceConfig": {
				"agentExperiences": {"experienceNames": [], "defaultExperience": ""}
			}
		}`
		cfg, ok := parseAntigravityAICodeConfig([]byte(payload))
		if !ok || cfg == nil {
			t.Fatalf("parseAntigravityAICodeConfig(valid numeric enums) = (%+v, %v), want valid", cfg, ok)
		}
		if len(cfg.AvailableModels) != 4 {
			t.Fatalf("len(AvailableModels) = %d, want 4", len(cfg.AvailableModels))
		}
		m0 := cfg.AvailableModels[0]
		if m0.ModelProvider != "GOOGLE" {
			t.Fatalf("m0.ModelProvider = %q, want GOOGLE", m0.ModelProvider)
		}
		if len(m0.SupportedThinkingLevels) != 3 || m0.SupportedThinkingLevels[0] != "LOW" || m0.SupportedThinkingLevels[1] != "HIGH" || m0.SupportedThinkingLevels[2] != "XHIGH" {
			t.Fatalf("m0.SupportedThinkingLevels = %v, want [LOW HIGH XHIGH]", m0.SupportedThinkingLevels)
		}
		if len(m0.SupportedFeatures) != 3 || m0.SupportedFeatures[0] != "SEARCH_AS_A_TOOL" || m0.SupportedFeatures[1] != "THINKING" || m0.SupportedFeatures[2] != "99" {
			t.Fatalf("m0.SupportedFeatures = %v, want [SEARCH_AS_A_TOOL THINKING 99]", m0.SupportedFeatures)
		}
		if len(m0.AgySupportedMimeTypes) != 2 || m0.AgySupportedMimeTypes[0] != "image/png" || m0.AgySupportedMimeTypes[1] != "application/pdf" {
			t.Fatalf("m0.AgySupportedMimeTypes = %v, want [image/png application/pdf]", m0.AgySupportedMimeTypes)
		}
		if cfg.AvailableModels[1].ModelProvider != "ANTHROPIC" {
			t.Fatalf("m1.ModelProvider = %q, want ANTHROPIC", cfg.AvailableModels[1].ModelProvider)
		}
		if cfg.AvailableModels[2].ModelProvider != "99" {
			t.Fatalf("m2.ModelProvider = %q, want 99", cfg.AvailableModels[2].ModelProvider)
		}
		if cfg.AvailableModels[3].ModelProvider != "MODEL_PROVIDER_GOOGLE" {
			t.Fatalf("m3.ModelProvider = %q, want MODEL_PROVIDER_GOOGLE", cfg.AvailableModels[3].ModelProvider)
		}
		if len(cfg.EnabledExperimentIDs) != 2 || cfg.EnabledExperimentIDs[0] != 101 || cfg.EnabledExperimentIDs[1] != 202 {
			t.Fatalf("EnabledExperimentIDs = %v, want [101 202]", cfg.EnabledExperimentIDs)
		}
		if len(cfg.ExperimentFlags) != 1 || len(cfg.ExperimentFlags[0].Int32ListValue) != 2 || len(cfg.ExperimentFlags[0].Int64ListValue) != 2 || len(cfg.ExperimentFlags[0].StringListValue) != 2 {
			t.Fatalf("ExperimentFlags list values parsed unexpectedly: %+v", cfg.ExperimentFlags)
		}
		hints := mergeAntigravityAICodeConfigIntoHints(antigravityModelCapabilityHints{}, cfg, nil, false)
		if _, hasSearch := hints.WebSearchModelIDs["gemini-numeric-enums"]; !hasSearch {
			t.Fatalf("numeric supportedFeatures [5] should populate WebSearchModelIDs: %+v", hints.WebSearchModelIDs)
		}
	})

	t.Run("rejects_invalid_modelProvider_and_invalid_repeated_array_elements", func(t *testing.T) {
		invalidCases := []struct {
			name    string
			payload string
		}{
			{name: "modelProvider_bool", payload: `{"availableModels":[{"modelId":"m","modelProvider":true}]}`},
			{name: "modelProvider_object", payload: `{"availableModels":[{"modelId":"m","modelProvider":{}}]}`},
			{name: "modelProvider_array", payload: `{"availableModels":[{"modelId":"m","modelProvider":[]}]}`},
			{name: "modelProvider_fractional", payload: `{"availableModels":[{"modelId":"m","modelProvider":1.5}]}`},
			{name: "modelProvider_int32_overflow", payload: `{"availableModels":[{"modelId":"m","modelProvider":999999999999}]}`},
			{name: "agySupportedMimeTypes_object_elem", payload: `{"availableModels":[{"agySupportedMimeTypes":[{}]}]}`},
			{name: "agySupportedMimeTypes_number_elem", payload: `{"availableModels":[{"agySupportedMimeTypes":[42]}]}`},
			{name: "agySupportedMimeTypes_null_elem", payload: `{"availableModels":[{"agySupportedMimeTypes":[null]}]}`},
			{name: "agySupportedMimeTypes_bool_elem", payload: `{"availableModels":[{"agySupportedMimeTypes":[true]}]}`},
			{name: "experience_model_agySupportedMimeTypes_number_elem", payload: `{"availableExperiences":[{"name":"exp","model":{"modelId":"m","agySupportedMimeTypes":[42]}}]}`},
			{name: "supportedThinkingLevels_object_elem", payload: `{"availableModels":[{"supportedThinkingLevels":[{}]}]}`},
			{name: "supportedThinkingLevels_bool_elem", payload: `{"availableModels":[{"supportedThinkingLevels":[true]}]}`},
			{name: "supportedThinkingLevels_null_elem", payload: `{"availableModels":[{"supportedThinkingLevels":[null]}]}`},
			{name: "supportedThinkingLevels_fractional_elem", payload: `{"availableModels":[{"supportedThinkingLevels":[1.5]}]}`},
			{name: "supportedThinkingLevels_int32_overflow", payload: `{"availableModels":[{"supportedThinkingLevels":[999999999999]}]}`},
			{name: "supportedFeatures_object_elem", payload: `{"availableModels":[{"supportedFeatures":[{}]}]}`},
			{name: "supportedFeatures_bool_elem", payload: `{"availableModels":[{"supportedFeatures":[true]}]}`},
			{name: "supportedFeatures_null_elem", payload: `{"availableModels":[{"supportedFeatures":[null]}]}`},
			{name: "supportedFeatures_fractional_elem", payload: `{"availableModels":[{"supportedFeatures":[1.5]}]}`},
			{name: "supportedFeatures_int32_overflow", payload: `{"availableModels":[{"supportedFeatures":[999999999999]}]}`},
			{name: "enabledExperimentIds_not_array", payload: `{"experimentConfig":{"enabledExperimentIds":"bad"}}`},
			{name: "enabledExperimentIds_object_elem", payload: `{"experimentConfig":{"enabledExperimentIds":[{}]}}`},
			{name: "enabledExperimentIds_bool_elem", payload: `{"experimentConfig":{"enabledExperimentIds":[true]}}`},
			{name: "enabledExperimentIds_null_elem", payload: `{"experimentConfig":{"enabledExperimentIds":[null]}}`},
			{name: "enabledExperimentIds_fractional_elem", payload: `{"experimentConfig":{"enabledExperimentIds":[1.5]}}`},
			{name: "enabledExperimentIds_non_numeric_string_elem", payload: `{"experimentConfig":{"enabledExperimentIds":["bad"]}}`},
			{name: "enabledExperimentIds_int32_overflow", payload: `{"experimentConfig":{"enabledExperimentIds":[999999999999]}}`},
			{name: "flag_name_number", payload: `{"experimentConfig":{"experimentFlags":[{"name":123}]}}`},
			{name: "flag_stringListValue_number_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":{"values":[42]}}}]}`},
			{name: "flag_stringListValue_object_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":{"values":[{}]}}]}}`},
			{name: "flag_stringListValue_null_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":{"values":[null]}}]}}`},
			{name: "flag_stringListValue_bool_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":{"values":[true]}}]}}`},
			{name: "flag_stringListValue_not_object", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":"bad"}]}}`},
			{name: "flag_int32ListValue_fractional_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","int32ListValue":{"values":[1.5]}}]}}`},
			{name: "flag_int32ListValue_int32_overflow", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","int32ListValue":{"values":[999999999999]}}]}}`},
			{name: "flag_int64ListValue_object_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","int64ListValue":{"values":[{}]}}]}}`},
			{name: "surfaceConfig_agent_experienceNames_object_elem", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":[{}]}}}`},
			{name: "surfaceConfig_agent_experienceNames_number_elem", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":[42]}}}`},
			{name: "surfaceConfig_agent_experienceNames_null_elem", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":[null]}}}`},
			{name: "surfaceConfig_agent_experienceNames_bool_elem", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":[true]}}}`},
			{name: "surfaceConfig_agent_experienceNames_not_array", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":"bad"}}}`},
			{name: "surfaceConfig_agent_defaultExperience_number", payload: `{"agySurfaceConfig":{"agentExperiences":{"defaultExperience":42}}}`},
			{name: "surfaceConfig_group_not_object", payload: `{"agySurfaceConfig":{"webSearchExperiences":42}}`},
			{name: "surfaceConfig_snake_experience_names_number_elem", payload: `{"agy_surface_config":{"web_search_experiences":{"experience_names":[42]}}}`},
			{name: "surfaceConfig_camel_and_malformed_snake_sibling", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["ok"]}},"agy_surface_config":{"agent_experiences":{"experience_names":[42]}}}`},
		}
		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				if cfg, ok := parseAntigravityAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
					t.Fatalf("parseAntigravityAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
				}
			})
		}
	})
}

func TestParseAntigravityAICodeConfigSnakeCaseAndCamelCaseParity(t *testing.T) {
	t.Run("rejects malformed snake_case and mixed camelCase/snake_case fields identically", func(t *testing.T) {
		invalidPayloads := []struct {
			name    string
			payload string
		}{
			{name: "snake_available_models_bad_mime_elem", payload: `{"available_models":[{"agy_supported_mime_types":[{}]}]}`},
			{name: "camel_availableModels_snake_bad_mime_elem", payload: `{"availableModels":[{"agy_supported_mime_types":[{}]}]}`},
			{name: "snake_bad_mime_hiding_behind_valid_camel", payload: `{"availableModels":[{"agySupportedMimeTypes":["image/png"],"agy_supported_mime_types":[{}]}]}`},
			{name: "snake_available_models_hiding_behind_valid_camel", payload: `{"availableModels":[{"modelId":"m1"}],"available_models":[{"agy_supported_mime_types":[{}]}]}`},
			{name: "snake_model_provider_bool", payload: `{"available_models":[{"model_name":"m1","model_provider":true}]}`},
			{name: "snake_model_name_number", payload: `{"available_models":[{"model_name":99}]}`},
			{name: "snake_model_id_number", payload: `{"available_models":[{"model_id":99}]}`},
			{name: "snake_client_model_enum_name_bool", payload: `{"available_models":[{"model_name":"m1","client_model_enum_name":true}]}`},
			{name: "snake_display_name_number", payload: `{"available_models":[{"model_name":"m1","display_name":42}]}`},
			{name: "snake_base_model_id_bool", payload: `{"available_models":[{"model_name":"m1","base_model_id":true}]}`},
			{name: "snake_supported_features_fractional", payload: `{"available_models":[{"model_name":"m1","supported_features":[1.5]}]}`},
			{name: "snake_supported_thinking_levels_object", payload: `{"available_models":[{"model_name":"m1","supported_thinking_levels":[{}]}]}`},
			{name: "snake_supports_adaptive_thinking_string", payload: `{"available_models":[{"model_name":"m1","supports_adaptive_thinking":"yes"}]}`},
			{name: "snake_supports_thought_circulation_number", payload: `{"available_models":[{"model_name":"m1","supports_thought_circulation":1}]}`},
			{name: "snake_supports_deferred_tool_loading_array", payload: `{"available_models":[{"model_name":"m1","supports_deferred_tool_loading":[]}]}`},
			{name: "snake_input_token_limit_fractional_hiding_behind_camel", payload: `{"availableModels":[{"modelId":"m1","inputTokenLimit":100,"input_token_limit":1.5}]}`},
			{name: "snake_output_token_limit_object", payload: `{"available_models":[{"model_name":"m1","output_token_limit":{}}]}`},
			{name: "snake_available_experiences_not_array", payload: `{"available_experiences":{}}`},
			{name: "snake_experience_surface_config_not_object", payload: `{"available_experiences":[{"name":"e","surface_config":"bad"}]}`},
			{name: "snake_experience_surface_config_hiding_behind_valid_camel", payload: `{"availableExperiences":[{"name":"e","surfaceConfig":{"disabled":false},"surface_config":"bad"}]}`},
			{name: "snake_experience_client_model_enum_name_number", payload: `{"available_experiences":[{"name":"e","client_model_enum_name":123}]}`},
			{name: "snake_experiment_config_not_object", payload: `{"experiment_config":[]}`},
			{name: "snake_experiment_config_hiding_behind_valid_camel", payload: `{"experimentConfig":{"enabledExperimentIds":[1]},"experiment_config":[]}`},
			{name: "snake_enabled_experiment_ids_fractional", payload: `{"experiment_config":{"enabled_experiment_ids":[1.5]}}`},
			{name: "snake_experiment_flags_not_array", payload: `{"experiment_config":{"experiment_flags":{}}}`},
			{name: "snake_flag_bool_value_object", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","bool_value":{}}]}}`},
			{name: "snake_flag_bool_value_hiding_behind_valid_camel", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","boolValue":true,"bool_value":{}}]}}`},
			{name: "snake_flag_int_value_fractional", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int_value":1.5}]}}`},
			{name: "snake_flag_int32_value_overflow", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int32_value":999999999999}]}}`},
			{name: "snake_flag_int64_value_object", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int64_value":{}}]}}`},
			{name: "snake_flag_float_value_object", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","float_value":{}}]}}`},
			{name: "snake_flag_string_value_number", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","string_value":42}]}}`},
			{name: "snake_flag_int32_list_value_fractional", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int32_list_value":{"values":[1.5]}}]}}`},
			{name: "snake_flag_int64_list_value_object", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int64_list_value":{"values":[{}]}}]}}`},
			{name: "snake_flag_string_list_value_number", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","string_list_value":{"values":[42]}}]}}`},
		}
		for _, tc := range invalidPayloads {
			t.Run(tc.name, func(t *testing.T) {
				if cfg, ok := parseAntigravityAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
					t.Fatalf("parseAntigravityAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
				}
			})
		}
	})

	t.Run("snake_case available_models with model_name populates WebSearchModelIDs identically to camelCase", func(t *testing.T) {
		snakePayload := `{"available_models":[{"model_name":"m1","model_provider":1,"supported_features":[5],"agy_supported_mime_types":["image/png"]}]}`
		camelPayload := `{"availableModels":[{"modelName":"m1","modelProvider":1,"supportedFeatures":[5],"agySupportedMimeTypes":["image/png"]}]}`
		prefixedPayload := `{"available_models":[{"model_name":"models/m1","model_provider":1,"supported_features":[5],"agy_supported_mime_types":["image/png"]}]}`

		for _, tc := range []struct {
			name    string
			payload string
		}{
			{name: "snake_case", payload: snakePayload},
			{name: "camelCase", payload: camelPayload},
			{name: "snake_case_models_prefix", payload: prefixedPayload},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg, ok := parseAntigravityAICodeConfig([]byte(tc.payload))
				if !ok || cfg == nil {
					t.Fatalf("parseAntigravityAICodeConfig(%s) = (%+v, %v), want valid", tc.name, cfg, ok)
				}
				if len(cfg.AvailableModels) != 1 {
					t.Fatalf("len(AvailableModels) = %d, want 1", len(cfg.AvailableModels))
				}
				m := cfg.AvailableModels[0]
				if m.ModelID != "m1" || m.ModelProvider != "GOOGLE" {
					t.Fatalf("model = %+v, want ModelID=m1 ModelProvider=GOOGLE", m)
				}
				if len(m.SupportedFeatures) != 1 || m.SupportedFeatures[0] != "SEARCH_AS_A_TOOL" {
					t.Fatalf("SupportedFeatures = %v, want [SEARCH_AS_A_TOOL]", m.SupportedFeatures)
				}
				if len(m.AgySupportedMimeTypes) != 1 || m.AgySupportedMimeTypes[0] != "image/png" {
					t.Fatalf("AgySupportedMimeTypes = %v, want [image/png]", m.AgySupportedMimeTypes)
				}

				hints := mergeAntigravityAICodeConfigIntoHints(antigravityModelCapabilityHints{}, cfg, nil, true)
				if _, hasModel := hints.ModelIDs["m1"]; !hasModel {
					t.Fatalf("ModelIDs missing m1: %+v", hints.ModelIDs)
				}
				if _, hasSearch := hints.WebSearchModelIDs["m1"]; !hasSearch {
					t.Fatalf("WebSearchModelIDs missing m1: %+v", hints.WebSearchModelIDs)
				}
			})
		}
	})

	t.Run("full snake_case config fields match camelCase behavior", func(t *testing.T) {
		snakePayload := `{
			"experiment_config": {
				"enabled_experiment_ids": [101, "202"],
				"experiment_flags": [
					{"name": "use-aicode-jetski-endpoint", "bool_value": true},
					{"name": "flag-int", "int_value": 11},
					{"name": "flag-int32", "int32_value": 22},
					{"name": "flag-int64", "int64_value": "33"},
					{"name": "flag-float", "float_value": 2.5},
					{"name": "flag-str", "string_value": "hello"},
					{"name": "flag-lists", "int32_list_value": {"values": [1, 2]}, "int64_list_value": {"values": ["3", 4]}, "string_list_value": {"values": ["x", "y"]}}
				]
			},
			"available_experiences": [
				{
					"name": "exp-snake",
					"client_model_enum_name": "MODEL_GEMINI_3_FLASH",
					"surface_config": {"client_model_enum_name": "MODEL_GEMINI_3_PRO", "disabled": false},
					"model": {
						"model_id": "m-exp",
						"model_provider": 1,
						"supported_thinking_levels": [2, 4],
						"supported_features": [5],
						"supports_adaptive_thinking": true,
						"supports_thought_circulation": true,
						"supports_deferred_tool_loading": true
					}
				}
			],
			"agy_surface_config": {
				"agent_experiences": {
					"default_experience": "exp-snake",
					"experience_names": ["exp-snake"]
				}
			}
		}`
		cfg, ok := parseAntigravityAICodeConfig([]byte(snakePayload))
		if !ok || cfg == nil {
			t.Fatalf("parseAntigravityAICodeConfig(full snake_case) = (%+v, %v), want valid", cfg, ok)
		}
		if len(cfg.EnabledExperimentIDs) != 2 || cfg.EnabledExperimentIDs[0] != 101 || cfg.EnabledExperimentIDs[1] != 202 {
			t.Fatalf("EnabledExperimentIDs = %v, want [101 202]", cfg.EnabledExperimentIDs)
		}
		if val, found := cfg.boolFlag("use-aicode-jetski-endpoint"); !found || !val {
			t.Fatalf("boolFlag(use-aicode-jetski-endpoint) = (%v, %v), want (true, true)", val, found)
		}
		if len(cfg.ExperimentFlags) != 7 {
			t.Fatalf("len(ExperimentFlags) = %d, want 7", len(cfg.ExperimentFlags))
		}
		if cfg.ExperimentFlags[1].IntValue == nil || *cfg.ExperimentFlags[1].IntValue != 11 {
			t.Fatalf("int_value = %v, want 11", cfg.ExperimentFlags[1].IntValue)
		}
		if cfg.ExperimentFlags[2].IntValue == nil || *cfg.ExperimentFlags[2].IntValue != 22 {
			t.Fatalf("int32_value = %v, want 22", cfg.ExperimentFlags[2].IntValue)
		}
		if cfg.ExperimentFlags[3].IntValue == nil || *cfg.ExperimentFlags[3].IntValue != 33 {
			t.Fatalf("int64_value = %v, want 33", cfg.ExperimentFlags[3].IntValue)
		}
		if cfg.ExperimentFlags[4].FloatValue == nil || *cfg.ExperimentFlags[4].FloatValue != 2.5 {
			t.Fatalf("float_value = %v, want 2.5", cfg.ExperimentFlags[4].FloatValue)
		}
		if cfg.ExperimentFlags[5].StringValue == nil || *cfg.ExperimentFlags[5].StringValue != "hello" {
			t.Fatalf("string_value = %v, want hello", cfg.ExperimentFlags[5].StringValue)
		}
		if len(cfg.ExperimentFlags[6].Int32ListValue) != 2 || len(cfg.ExperimentFlags[6].Int64ListValue) != 2 || len(cfg.ExperimentFlags[6].StringListValue) != 2 {
			t.Fatalf("list flag = %+v, want 2 elements in each list", cfg.ExperimentFlags[6])
		}
		if cfg.SurfaceConfig == nil || cfg.SurfaceConfig.AgentExperiences == nil || cfg.SurfaceConfig.AgentExperiences.DefaultExperience != "exp-snake" {
			t.Fatalf("SurfaceConfig = %+v, want AgentExperiences.DefaultExperience=exp-snake", cfg.SurfaceConfig)
		}
		hints := mergeAntigravityAICodeConfigIntoHints(antigravityModelCapabilityHints{}, cfg, nil, true)
		if hints.AICodeExperiences["m-exp"] != "exp-snake" {
			t.Fatalf("AICodeExperiences = %+v, want m-exp->exp-snake", hints.AICodeExperiences)
		}
		if hints.modelEnums["m-exp"] != "MODEL_GEMINI_3_PRO" {
			t.Fatalf("modelEnums = %+v, want m-exp->MODEL_GEMINI_3_PRO", hints.modelEnums)
		}
		if _, okSearch := hints.WebSearchModelIDs["m-exp"]; !okSearch {
			t.Fatalf("WebSearchModelIDs missing m-exp: %+v", hints.WebSearchModelIDs)
		}
		if _, okAdaptive := hints.AdaptiveThinkingModelIDs["m-exp"]; !okAdaptive {
			t.Fatalf("AdaptiveThinkingModelIDs missing m-exp: %+v", hints.AdaptiveThinkingModelIDs)
		}
		if _, okCirc := hints.ThoughtCirculationModelIDs["m-exp"]; !okCirc {
			t.Fatalf("ThoughtCirculationModelIDs missing m-exp: %+v", hints.ThoughtCirculationModelIDs)
		}
		if _, okDef := hints.DeferredToolLoadingModelIDs["m-exp"]; !okDef {
			t.Fatalf("DeferredToolLoadingModelIDs missing m-exp: %+v", hints.DeferredToolLoadingModelIDs)
		}
	})

	t.Run("enforces int32 bounds for inputTokenLimit and outputTokenLimit across camelCase and snake_case", func(t *testing.T) {
		maxInt32 := int64(math.MaxInt32)
		overflowInt32 := maxInt32 + 1

		for _, tc := range []struct {
			name    string
			payload string
		}{
			{
				name:    "camelCase_max_int32",
				payload: fmt.Sprintf(`{"availableModels":[{"modelId":"m1","inputTokenLimit":%d,"outputTokenLimit":%d}]}`, maxInt32, maxInt32),
			},
			{
				name:    "snake_case_max_int32",
				payload: fmt.Sprintf(`{"available_models":[{"model_id":"m1","input_token_limit":%d,"output_token_limit":%d}]}`, maxInt32, maxInt32),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg, ok := parseAntigravityAICodeConfig([]byte(tc.payload))
				if !ok || cfg == nil || len(cfg.AvailableModels) != 1 {
					t.Fatalf("parseAntigravityAICodeConfig(%s) = (%+v, %v), want 1 valid model", tc.payload, cfg, ok)
				}
				m := cfg.AvailableModels[0]
				if m.InputTokenLimit != math.MaxInt32 || m.OutputTokenLimit != math.MaxInt32 {
					t.Fatalf("token limits = (%d, %d), want (%d, %d)", m.InputTokenLimit, m.OutputTokenLimit, math.MaxInt32, math.MaxInt32)
				}
			})
		}

		for _, tc := range []struct {
			name    string
			payload string
		}{
			{
				name:    "camelCase_inputTokenLimit_overflow",
				payload: fmt.Sprintf(`{"availableModels":[{"modelId":"m1","inputTokenLimit":%d}]}`, overflowInt32),
			},
			{
				name:    "snake_case_input_token_limit_overflow",
				payload: fmt.Sprintf(`{"available_models":[{"model_id":"m1","input_token_limit":%d}]}`, overflowInt32),
			},
			{
				name:    "camelCase_outputTokenLimit_overflow",
				payload: fmt.Sprintf(`{"availableModels":[{"modelId":"m1","outputTokenLimit":%d}]}`, overflowInt32),
			},
			{
				name:    "snake_case_output_token_limit_overflow",
				payload: fmt.Sprintf(`{"available_models":[{"model_id":"m1","output_token_limit":%d}]}`, overflowInt32),
			},
			{
				name:    "snake_input_token_limit_overflow_hiding_behind_valid_camel",
				payload: fmt.Sprintf(`{"availableModels":[{"modelId":"m1","inputTokenLimit":%d,"input_token_limit":%d}]}`, maxInt32, overflowInt32),
			},
			{
				name:    "snake_output_token_limit_overflow_hiding_behind_valid_camel",
				payload: fmt.Sprintf(`{"availableModels":[{"modelId":"m1","outputTokenLimit":%d,"output_token_limit":%d}]}`, maxInt32, overflowInt32),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if cfg, ok := parseAntigravityAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
					t.Fatalf("parseAntigravityAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
				}
			})
		}
	})
}

func TestAntigravityAICodeStrictSingleScopeAndExact1hCooldown(t *testing.T) {
	if antigravityAICodeScopeCooldown != time.Hour {
		t.Fatalf("antigravityAICodeScopeCooldown = %v, want 1h (3600s)", antigravityAICodeScopeCooldown)
	}

	cases := []struct {
		name      string
		body      string
		malformed bool
	}{
		{name: "missing_scope", body: `{"access_token":"tok-1","expires_in":3600}`},
		{name: "empty_scope", body: `{"access_token":"tok-1","expires_in":3600,"scope":""}`},
		{name: "non_string_scope", malformed: true, body: `{"access_token":"tok-1","expires_in":3600,"scope":123}`},
		{name: "wrong_scope", body: `{"access_token":"tok-1","expires_in":3600,"scope":"https://www.googleapis.com/auth/cloud-platform"}`},
		{name: "multi_scope", body: `{"access_token":"tok-1","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode https://www.googleapis.com/auth/cloud-platform"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)
			t.Setenv("USE_AICODE", "")

			now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return now }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var tokenCalls atomic.Int32
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tokenCalls.Add(1)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(tokenSrv.Close)

			v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
			}))
			t.Cleanup(v1internalSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
			t.Setenv("AICODE_ENDPOINT_URL", "https://aicode.googleapis.com")

			auth := &coreauth.Auth{
				ID:         "ag-strict-scope-" + tc.name,
				Provider:   "antigravity",
				Status:     coreauth.StatusActive,
				Attributes: map[string]string{"base_url": v1internalSrv.URL},
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "ref-" + tc.name,
				},
			}
			credKey := antigravityAICodeProbeCredentialKey(auth, "ref-"+tc.name)
			// Pre-populate a stale cached token to verify scope mismatch evicts it.
			storeAntigravityAICodeToken(credKey, "stale-tok", now.Add(time.Minute), now)

			rt := &Runtime{
				cfg: &config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				},
			}
			_, hints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
			if len(hints.ModelIDs) != 0 || hints.hasAICodeMetadata() {
				t.Fatalf("scope denial must not publish a catalog: %+v", hints)
			}
			if tokenCalls.Load() != 1 {
				t.Fatalf("tokenCalls = %d, want 1", tokenCalls.Load())
			}
			if _, _, stillCached := cachedAntigravityAICodeToken(credKey, now); stillCached {
				t.Fatal("cached AICode token was not evicted on strict scope gate failure")
			}
			if tc.malformed {
				if isAntigravityAICodeScopeCooldown(credKey, now) {
					t.Fatal("a malformed grant created a scope-denial cooldown")
				}
				return
			}
			// Verify exact 1h (3600s) cooldown boundary.
			if !isAntigravityAICodeScopeCooldown(credKey, now.Add(59*time.Minute+59*time.Second)) {
				t.Fatal("expected cooldown still active at 59m59s")
			}
			if isAntigravityAICodeScopeCooldown(credKey, now.Add(time.Hour)) {
				t.Fatal("expected cooldown expired at exact 1h (3600s)")
			}
		})
	}
}

func TestRuntimeMintAntigravityAICodeTokenForceRefreshAndScope(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	var tokenCalls atomic.Int32
	var mintedSeq atomic.Int32
	var returnSameToken atomic.Bool
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		tok := fmt.Sprintf("aicode-tok-v%d", mintedSeq.Add(1))
		if returnSameToken.Load() {
			tok = "aicode-tok-v2"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"scope":%q}`, tok, agauth.AICodeScope)
	}))
	t.Cleanup(tokenSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	rt, errRT := NewRuntime(&config.Config{})
	if errRT != nil {
		t.Fatal(errRT)
	}
	t.Cleanup(rt.Stop)

	auth := &coreauth.Auth{
		ID:        "ag-force-refresh-1",
		Index:     "ag-force-refresh-1",
		Provider:  "antigravity",
		Status:    coreauth.StatusActive,
		CreatedAt: now,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "ref-force-1",
		},
	}
	if _, errReg := rt.CoreManager().Register(coreauth.WithSkipPersist(t.Context()), auth.Clone()); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	dispatched, errSan := SanitizeAuthForDownstream(auth, nil)
	if errSan != nil {
		t.Fatalf("SanitizeAuthForDownstream() error = %v", errSan)
	}
	grantScope, _ := dispatched.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey].(string)
	hashHex := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

	// 1. Pre-warm cache with T1 and assert Scope is emitted.
	res1, err1 := rt.MintAntigravityAICodeTokenWithForceRefresh(t.Context(), auth.Index, grantScope, "", false, "")
	if err1 != nil || res1.AccessToken != "aicode-tok-v1" || res1.Scope != agauth.AICodeScope {
		t.Fatalf("mint 1 = (%+v, %v), want T1 with exact scope %q", res1, err1, agauth.AICodeScope)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls = %d, want 1", tokenCalls.Load())
	}

	// 2. force_refresh=true with matching sha256(T1) evicts T1 and mints T2.
	res2, err2 := rt.MintAntigravityAICodeTokenWithForceRefresh(t.Context(), auth.Index, grantScope, "", true, hashHex("aicode-tok-v1"))
	if err2 != nil || res2.AccessToken != "aicode-tok-v2" || res2.Scope != agauth.AICodeScope {
		t.Fatalf("mint 2 (matching force_refresh) = (%+v, %v), want T2 with exact scope", res2, err2)
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("tokenCalls = %d, want 2", tokenCalls.Load())
	}

	// 3. Stale force_refresh=true with sha256(T1) MUST NOT evict fresh T2 or hit /token.
	res3, err3 := rt.MintAntigravityAICodeTokenWithForceRefresh(t.Context(), auth.Index, grantScope, "", true, hashHex("aicode-tok-v1"))
	if err3 != nil || res3.AccessToken != "aicode-tok-v2" || res3.Scope != agauth.AICodeScope {
		t.Fatalf("mint 3 (stale force_refresh) = (%+v, %v), want cached T2", res3, err3)
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("stale force_refresh hit /token unexpectedly: tokenCalls = %d, want 2", tokenCalls.Load())
	}

	// 3b. force_refresh=true with empty or malformed fingerprint MUST NOT evict valid cached T2.
	for _, badFP := range []string{"", "   ", "not-a-sha256", strings.Repeat("z", 64)} {
		resBad, errBad := rt.MintAntigravityAICodeTokenWithForceRefresh(t.Context(), auth.Index, grantScope, "", true, badFP)
		if errBad != nil || resBad.AccessToken != "aicode-tok-v2" || tokenCalls.Load() != 2 {
			t.Fatalf("force_refresh with invalid fingerprint %q = (%+v, %v) calls=%d, want cached T2 with 2 calls", badFP, resBad, errBad, tokenCalls.Load())
		}
	}

	// 4. If upstream returns the SAME rejected token T2 on force_refresh, do NOT cache it AND return a non-scope error (NOT 200 success).
	returnSameToken.Store(true)
	res4, err4 := rt.MintAntigravityAICodeTokenWithForceRefresh(t.Context(), auth.Index, grantScope, "", true, hashHex("aicode-tok-v2"))
	if err4 == nil || errors.Is(err4, ErrAntigravityAICodeScopeInsufficient) || res4.AccessToken != "" {
		t.Fatalf("mint 4 (upstream repeated T2) = (%+v, %v), want non-scope error and empty token", res4, err4)
	}
	if tokenCalls.Load() != 3 {
		t.Fatalf("tokenCalls = %d, want 3", tokenCalls.Load())
	}
	returnSameToken.Store(false)
	// Next normal call must NOT reuse the uncached rejected T2; it must mint fresh token.
	res5, err5 := rt.MintAntigravityAICodeTokenWithForceRefresh(t.Context(), auth.Index, grantScope, "", false, "")
	if err5 != nil || res5.AccessToken == "aicode-tok-v2" || tokenCalls.Load() != 4 {
		t.Fatalf("mint 5 after uncached rejected token = (%+v, %v), calls=%d, want fresh token and 4 calls", res5, err5, tokenCalls.Load())
	}
}

func TestAntigravityAICodeFourTierErrorPrecedenceAndFallbacks(t *testing.T) {
	// Tier 1: Strict structured ErrorInfo denials ALWAYS stop strictly — even when message quotes
	// ACCESS_TOKEN_SCOPE_INSUFFICIENT or co-occurs with LOCATION_NOT_ELIGIBLE in either order.
	strictReasons := []string{
		"TOS_VIOLATION",
		"ACCOUNT_SUSPENDED",
		"USER_DISABLED",
		"PROJECT_DISABLED",
		"AI_POLICY_REQUIRED",
		"VALIDATION_REQUIRED",
		"MONETIZATION_DENIED",
		"USER_SPEND_CAP_EXCEEDED",
		"USER_SPEND_CAP_EXHAUSTED",
		"PREPAID_BALANCE_EXHAUSTED",
		"PREPAID_BALANCE_EXCEEDED",
		"PROJECT_SPEND_CAP_EXCEEDED",
		"PROJECT_SPEND_CAP_EXHAUSTED",
		"INSUFFICIENT_G1_CREDITS_BALANCE",
		"INSUFFICIENT_CREDITS",
		"CREDITS_EXHAUSTED",
		"FREE_TIER_LIMIT_EXCEEDED",
		"FREE_TIER_LIMIT_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
		"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
		"BILLING_DISABLED",
		"CONSUMER_INVALID",
		"SERVICE_DISABLED",
		"API_KEY_INVALID",
	}
	for _, reason := range strictReasons {
		for _, locFirst := range []bool{false, true} {
			var details string
			if locFirst {
				details = fmt.Sprintf(`[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q}]`, reason)
			} else {
				details = fmt.Sprintf(`[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]`, reason)
			}
			body := []byte(fmt.Sprintf(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":%s}}`, details))
			rpcErr, hasRPC := parseAntigravityGoogleRPCError(body)
			if !hasRPC || !rpcErr.HasStrictDenial {
				t.Fatalf("reason=%s locFirst=%v: parseAntigravityGoogleRPCError() = (%+v, %v), want HasStrictDenial=true", reason, locFirst, rpcErr, hasRPC)
			}
			if rpcErr.IsScopeInsufficient || rpcErr.IsLocationNotEligible {
				t.Fatalf("reason=%s locFirst=%v: strict denial downgraded to scope=%v location=%v", reason, locFirst, rpcErr.IsScopeInsufficient, rpcErr.IsLocationNotEligible)
			}
			status := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcErr, hasRPC, body)
			if status != antigravityAICodeHTTPStatusStrictDenial {
				t.Fatalf("reason=%s locFirst=%v: status = %v, want StrictDenial", reason, locFirst, status)
			}
			// HTTP 429 carrying a strict/hard-billing denial reason must stay StrictDenial (never degrade to RateLimited).
			status429 := classifyAntigravityAICodeProbeStatus(http.StatusTooManyRequests, rpcErr, hasRPC, body)
			if status429 != antigravityAICodeHTTPStatusStrictDenial {
				t.Fatalf("reason=%s HTTP 429: status = %v, want StrictDenial (never RateLimited)", reason, status429)
			}
		}
	}

	// Tier 3 & Tier 4 classification checks.
	locBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
	locRPC, okLoc := parseAntigravityGoogleRPCError(locBody)
	if !okLoc || !locRPC.IsLocationNotEligible || locRPC.DetectedLocation != "CN" {
		t.Fatalf("LOCATION_NOT_ELIGIBLE parse = (%+v, %v), want IsLocationNotEligible=true DetectedLocation=CN", locRPC, okLoc)
	}
	if got := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, locRPC, okLoc, locBody); got != antigravityAICodeHTTPStatusLocationNotEligible {
		t.Fatalf("LOCATION_NOT_ELIGIBLE status = %v, want LocationNotEligible", got)
	}

	zeroErrInfoBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied by backend"}}`)
	zeroRPC, okZero := parseAntigravityGoogleRPCError(zeroErrInfoBody)
	if !okZero || zeroRPC.HasErrorInfo {
		t.Fatalf("zero-ErrorInfo parse = (%+v, %v), want ok=true HasErrorInfo=false", zeroRPC, okZero)
	}
	if got := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, zeroRPC, okZero, zeroErrInfoBody); got != antigravityAICodeHTTPStatusBackendPermissionDenied {
		t.Fatalf("zero-ErrorInfo 403 PERMISSION_DENIED status = %v, want BackendPermissionDenied", got)
	}

	// Reject bare 403 {"error":{"code":403}} and message-only 403 from Tier 4 fallback.
	for _, rejectBody := range []string{
		`{"error":{"code":403}}`,
		`{"error":{"code":403,"message":"denied"}}`,
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNKNOWN_POLICY_DENIAL"}]}}`,
	} {
		rpcErr, hasRPC := parseAntigravityGoogleRPCError([]byte(rejectBody))
		if got := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcErr, hasRPC, []byte(rejectBody)); got != antigravityAICodeHTTPStatusForbidden {
			t.Fatalf("rejectBody=%s classified as %v, want Forbidden (NOT BackendPermissionDenied)", rejectBody, got)
		}
	}

	// All permission denials clear stale catalog permissions without fallback.
	for _, tc := range []struct {
		name    string
		errBody string
	}{
		{
			name:    "location_not_eligible_clears_permissions",
			errBody: string(locBody),
		},
		{
			name:    "zero_errorinfo_403_clears_permissions",
			errBody: string(zeroErrInfoBody),
		},
		{
			name:    "tos_violation_stops_strictly_no_fallback",
			errBody: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)
			t.Setenv("USE_AICODE", "")

			now := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return now }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var phase atomic.Int32 // 0=healthy v1alpha, 1=error body
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `{"access_token":"tok-aicode","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
			}))
			t.Cleanup(tokenSrv.Close)

			v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
			}))
			t.Cleanup(v1internalSrv.Close)

			aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if phase.Load() == 1 {
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(w, tc.errBody)
					return
				}
				switch r.URL.Path {
				case antigravityAICodeFetchConfigPath:
					_, _ = fmt.Fprint(w, `{
						"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},
						"availableExperiences":[{"name":"exp-agent","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],
						"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-agent"],"defaultExperience":"exp-agent"}}
					}`)
				case antigravityAICodeFetchLicensesPath:
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
				}
			}))
			t.Cleanup(aicodeSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
			t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

			rt := &Runtime{
				cfg: &config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
				},
			}
			auth := &coreauth.Auth{
				ID:         "ag-tier-" + tc.name,
				Provider:   "antigravity",
				Status:     coreauth.StatusActive,
				Attributes: map[string]string{"base_url": v1internalSrv.URL},
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "ref-" + tc.name,
				},
			}

			// Phase 0: populate AICode metadata.
			_, h0 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
			if !h0.AICodeFlagsLoaded || !h0.AICodeExperimentFlags["use-aicode-jetski-endpoint"] {
				t.Fatalf("phase 0 expected loaded AICode flags, got %+v", h0)
			}

			// Phase 1: trigger error.
			phase.Store(1)
			now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
			_, status1, _ := rt.probeAntigravityModelCatalog(
				t.Context(),
				auth,
				rt.cfg,
				config.AntigravityAICodeEndpointModeAuto,
				[]string{v1internalSrv.URL},
				"",
				"broad-tok",
				resolveAntigravityModelUserAgent(auth),
				rt.antigravityCapabilityKey(auth),
				antigravityCapabilityRouteFingerprintWithAICode(auth, "", resolveAntigravityModelUserAgent(auth), config.AntigravityAICodeEndpointModeAuto),
				antigravitySnapshotRouteFingerprintForMode(auth, config.AntigravityAICodeEndpointModeAuto),
			)
			if status1 != antigravityProbeStatusAuthError {
				t.Fatalf("phase 1 denial status = %v, want AuthError", status1)
			}
			_, h1 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
			if len(h1.ModelIDs) != 0 || h1.hasAICodeMetadata() {
				t.Fatalf("phase 1 did not clear stale permissions: %+v", h1)
			}
			if flags, loaded := rt.LookupAntigravityAICodeFlags(t.Context(), auth); loaded || len(flags) > 0 {
				t.Fatalf("LookupAntigravityAICodeFlags() = (%v, %v), want (nil, false)", flags, loaded)
			}
		})
	}
}

func TestAntigravityFetchConfigFourCatalogGatesAndFetchLicensesRequiredUserTier(t *testing.T) {
	// 1. fetchLicenses requires non-empty string userTier (reject boolean false / empty).
	for _, tc := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "valid_userTier", body: `{"licenses":[{"userTier":"g1-pro-tier"}]}`, wantErr: false},
		{name: "empty_licenses", body: `{"licenses":[]}`, wantErr: true},
		{name: "missing_userTier", body: `{"licenses":[{}]}`, wantErr: true},
		{name: "empty_userTier", body: `{"licenses":[{"userTier":"   "}]}`, wantErr: true},
		{name: "boolean_false_userTier", body: `{"licenses":[{"userTier":false}]}`, wantErr: true},
	} {
		t.Run("fetchLicenses_"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			lic, status, errLic := fetchAntigravityAICodeLicenses(t.Context(), srv.URL, "", "tok", "", "ua")
			if tc.wantErr {
				if errLic == nil || status == antigravityAICodeHTTPStatusSuccess {
					t.Fatalf("fetchAntigravityAICodeLicenses(%s) = (%+v, %v, %v), want error", tc.body, lic, status, errLic)
				}
			} else {
				if errLic != nil || status != antigravityAICodeHTTPStatusSuccess || lic == nil || lic.primaryUserTier() != "g1-pro-tier" {
					t.Fatalf("fetchAntigravityAICodeLicenses(%s) = (%+v, %v, %v), want g1-pro-tier", tc.body, lic, status, errLic)
				}
			}
		})
	}

	// 2. fetchConfig 4 catalog gates.
	gateCases := []struct {
		name    string
		payload string
		wantOK  bool
	}{
		{
			name: "valid_passes_all_4_gates",
			payload: `{
				"availableExperiences":[{"name":"exp-1","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],
				"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-1"],"defaultExperience":"exp-1"}}
			}`,
			wantOK: true,
		},
		{
			name:    "gate1_missing_agySurfaceConfig",
			payload: `{"availableExperiences":[{"name":"exp-1","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}]}`,
			wantOK:  false,
		},
		{
			name:    "gate2_empty_availableExperiences",
			payload: `{"availableExperiences":[],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-1"]}}}`,
			wantOK:  false,
		},
		{
			name:    "gate3_no_experience_with_surfaceConfig",
			payload: `{"availableExperiences":[{"name":"exp-1","model":{"modelId":"gemini-3-flash"},"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-1"]}}}`,
			wantOK:  false,
		},
		{
			name:    "gate4_new_enum_in_authorized_experience",
			payload: `{"availableExperiences":[{"name":"exp-1","model":{"modelId":"gemini-x"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M000"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-1"]}}}`,
			wantOK:  true,
		},
		{
			name:    "gate4_whitespace_padded_enum_rejected",
			payload: `{"availableExperiences":[{"name":"exp-1","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":" MODEL_GEMINI_3_FLASH "}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-1"]}}}`,
			wantOK:  false,
		},
		{
			name:    "gate4_lowercase_enum_rejected",
			payload: `{"availableExperiences":[{"name":"exp-1","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"model_gemini_3_flash"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-1"]}}}`,
			wantOK:  false,
		},
		{
			name:    "gate4_all_agent_experiences_disabled",
			payload: `{"availableExperiences":[{"name":"exp-1","disabled":true,"model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-1"]}}}`,
			wantOK:  false,
		},
	}
	for _, tc := range gateCases {
		t.Run("fetchConfig_"+tc.name, func(t *testing.T) {
			cfg, ok := parseAntigravityAICodeConfig([]byte(tc.payload))
			if !ok || cfg == nil {
				t.Fatalf("parseAntigravityAICodeConfig(%s) failed unexpectedly", tc.name)
			}
			errGate := validateAntigravityAICodeConfigCatalog(cfg)
			if tc.wantOK && errGate != nil {
				t.Fatalf("validateAntigravityAICodeConfigCatalog(%s) error = %v, want nil", tc.name, errGate)
			}
			if !tc.wantOK && errGate == nil {
				t.Fatalf("validateAntigravityAICodeConfigCatalog(%s) = nil, want gate failure error", tc.name)
			}
		})
	}

	// 3. X-Goog-User-Project omission rules.
	for _, tc := range []struct {
		name     string
		authMode string
		url      string
		wantOmit bool
	}{
		{name: "paygo_always_omits_aicode", authMode: "business_agent_platform_paygo", url: "https://aicode.googleapis.com/v1alpha:fetchConfig", wantOmit: true},
		{name: "paygo_always_omits_proxy", authMode: "business_agent_platform_paygo", url: "http://127.0.0.1:8080/v1alpha:fetchConfig", wantOmit: true},
		{name: "enterprise_keeps_businessaicode", authMode: "business_licensed_enterprise", url: "https://businessaicode.googleapis.com/v1alpha:fetchConfig", wantOmit: false},
		{name: "enterprise_omits_cloudcode_pa", authMode: "business_licensed_enterprise", url: "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels", wantOmit: true},
		{name: "enterprise_omits_consumer_aicode", authMode: "business_licensed_enterprise", url: "https://aicode.googleapis.com/v1alpha:fetchConfig", wantOmit: true},
		{name: "consumer_keeps_aicode", authMode: "", url: "https://aicode.googleapis.com/v1alpha:fetchConfig", wantOmit: false},
		{name: "consumer_omits_businessaicode", authMode: "", url: "https://businessaicode.googleapis.com/v1alpha:fetchConfig", wantOmit: true},
		{name: "consumer_omits_cloudcode_pa", authMode: "", url: "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels", wantOmit: true},
		{name: "consumer_omits_rep_googleapis", authMode: "", url: "https://us-central1.rep.googleapis.com/v1alpha:fetchConfig", wantOmit: true},
		{name: "consumer_omits_aiplatform", authMode: "", url: "https://aiplatform.googleapis.com/v1alpha:fetchConfig", wantOmit: true},
		{name: "consumer_keeps_non_google_proxy", authMode: "", url: "http://127.0.0.1:12345/v1alpha:fetchConfig", wantOmit: false},
	} {
		t.Run("userProjectOmit_"+tc.name, func(t *testing.T) {
			if got := shouldOmitAntigravityUserProjectHeader(tc.authMode, tc.url); got != tc.wantOmit {
				t.Fatalf("shouldOmitAntigravityUserProjectHeader(%q, %q) = %v, want %v", tc.authMode, tc.url, got, tc.wantOmit)
			}
		})
	}
}

func TestAntigravityReviewFindingsHomeRegressions(t *testing.T) {
	t.Run("Finding 1: pinned in-flight guard discards token when cooldown arms mid-flight", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)

		now := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		started := make(chan struct{})
		release := make(chan struct{})
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"late-token","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

		auth := &coreauth.Auth{ID: "ag-inflight-1", Provider: "antigravity"}
		credKey := antigravityAICodeProbeCredentialKey(auth, "ref-inflight-1")

		type resTuple struct {
			tok    string
			status antigravityAICodeHTTPStatus
			err    error
		}
		doneCh := make(chan resTuple, 1)
		go func() {
			tok, _, st, errTok := ensureAntigravityAICodeAccessToken(t.Context(), credKey, "ref-inflight-1", "")
			doneCh <- resTuple{tok: tok, status: st, err: errTok}
		}()

		<-started
		// Another caller triggers scope cooldown while /token is still in flight.
		markAntigravityAICodeScopeInsufficient(credKey, now.Add(5*time.Second))
		close(release)

		res := <-doneCh
		if res.err == nil || res.status != antigravityAICodeHTTPStatusScopeInsufficient || res.tok != "" {
			t.Fatalf("in-flight exchange after concurrent cooldown = (%q, %v, %v), want ScopeInsufficient with empty token", res.tok, res.status, res.err)
		}
		if _, _, cached := cachedAntigravityAICodeToken(credKey, now.Add(6*time.Second)); cached {
			t.Fatal("late token must NOT be cached after concurrent cooldown activation")
		}
	})

	t.Run("Finding 2: concurrent ForceRefresh waiters evaluate per-waiter rejected_aicode_token_sha256 independently", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)

		now := time.Date(2026, 11, 29, 14, 10, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		inFlight := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		var nextToken atomic.Value
		nextToken.Store("tok-same")
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				close(inFlight)
				<-release
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"scope":%q}`, nextToken.Load().(string), agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

		hashHex := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
		credKey := antigravityAICodeProbeCredentialKey(&coreauth.Auth{ID: "ag-waiters"}, "ref-waiters")

		joined := make(chan struct{}, 3)
		joinHook := func(k string) {
			if k == credKey {
				select {
				case joined <- struct{}{}:
				default:
				}
			}
		}
		antigravityAICodeTokenWaiterJoinedHook.Store(&joinHook)
		t.Cleanup(func() { antigravityAICodeTokenWaiterJoinedHook.Store(nil) })

		type out struct {
			tok    string
			status antigravityAICodeHTTPStatus
			err    error
		}
		normalCh := make(chan out, 1)
		rejectSameCh := make(chan out, 1)
		rejectOtherCh := make(chan out, 1)

		go func() {
			tok, _, st, err := ensureAntigravityAICodeAccessTokenWithForceRefresh(t.Context(), credKey, "ref-waiters", "", false, "")
			normalCh <- out{tok: tok, status: st, err: err}
		}()
		<-inFlight
		<-joined // Leader registered on singleflight.
		go func() {
			tok, _, st, err := ensureAntigravityAICodeAccessTokenWithForceRefresh(t.Context(), credKey, "ref-waiters", "", true, hashHex("tok-same"))
			rejectSameCh <- out{tok: tok, status: st, err: err}
		}()
		go func() {
			tok, _, st, err := ensureAntigravityAICodeAccessTokenWithForceRefresh(t.Context(), credKey, "ref-waiters", "", true, hashHex("tok-different"))
			rejectOtherCh <- out{tok: tok, status: st, err: err}
		}()
		// Deterministically wait for BOTH concurrent waiters to join the same singleflight
		// before releasing the upstream /token response.
		<-joined
		<-joined
		close(release)

		rNormal := <-normalCh
		rRejectSame := <-rejectSameCh
		rRejectOther := <-rejectOtherCh
		if calls.Load() != 1 {
			t.Fatalf("concurrent waiters shared flight calls = %d, want 1", calls.Load())
		}
		if rNormal.err != nil || rNormal.tok != "tok-same" {
			t.Fatalf("normal waiter = %+v, want tok-same", rNormal)
		}
		if rRejectOther.err != nil || rRejectOther.tok != "tok-same" {
			t.Fatalf("other-fingerprint waiter = %+v, want tok-same", rRejectOther)
		}
		if rRejectSame.err == nil || rRejectSame.status == antigravityAICodeHTTPStatusScopeInsufficient || rRejectSame.tok != "" {
			t.Fatalf("same-fingerprint waiter = %+v, want non-scope transient error and empty token", rRejectSame)
		}
		if _, _, stillCached := cachedAntigravityAICodeToken(credKey, now); stillCached {
			t.Fatal("rejected tok-same must be evicted from cache")
		}

		// Subsequent independent request MUST re-mint from /token rather than reusing evicted tok-same.
		antigravityAICodeTokenWaiterJoinedHook.Store(nil)
		nextToken.Store("tok-fresh-2")
		tokFresh, _, stFresh, errFresh := ensureAntigravityAICodeAccessTokenWithForceRefresh(t.Context(), credKey, "ref-waiters", "", false, "")
		if errFresh != nil || stFresh != antigravityAICodeHTTPStatusSuccess || tokFresh != "tok-fresh-2" {
			t.Fatalf("subsequent independent request = (%q, %v, %v), want tok-fresh-2", tokFresh, stFresh, errFresh)
		}
		if calls.Load() != 2 {
			t.Fatalf("after subsequent independent request calls = %d, want 2", calls.Load())
		}
	})

	t.Run("Finding 3: LOCATION_NOT_ELIGIBLE revokes the catalog even when v1internal is unavailable", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 29, 14, 20, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-loc503","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)
		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)
		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 1 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		id := "ag-loc-503-kv"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "ref-loc-503",
			},
		}
		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rt, errRT := NewRuntime(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		})
		if errRT != nil {
			t.Fatal(errRT)
		}
		rt.SetClusterAdapter(adapter)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

		// Phase 0: healthy probe populates KV with models + AICode flags + userTier.
		rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rt.WaitAntigravityProbes()
		if !ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Bool() || ojson.GetBytes(adapter.raw, "aicodeUserTier").String() != "g1-ultra-tier" {
			t.Fatalf("phase 0 KV snapshot missing AICode metadata: %s", adapter.raw)
		}
		v0 := ojson.GetBytes(adapter.raw, "version").Int()

		persistedBefore, errFullBefore := adapter.GetFullAuth(t.Context(), id)
		if errFullBefore != nil || persistedBefore == nil {
			t.Fatalf("GetFullAuth before phase 1 failed: %v", errFullBefore)
		}
		if parsedBefore, okBefore := parsePersistedAntigravityCapabilityHints(persistedBefore.Metadata, antigravityProjectID(persistedBefore), v1internalSrv.URL); !okBefore || !parsedBefore.AICodeFlagsLoaded || parsedBefore.AICodeUserTier != "g1-ultra-tier" {
			t.Fatalf("phase 0 persisted credential metadata missing AICode hints: ok=%v hints=%+v", okBefore, parsedBefore)
		}
		staleAuthCopy := persistedBefore.Clone()

		// Phase 1: fetchConfig returns LOCATION_NOT_ELIGIBLE while v1internal returns 503,
		// AND the initial KV strip fails with a CAS conflict.
		// - In-memory hints MUST strip AICode fields and increment revision so credential
		//   metadata persistence strips aicode* fields too.
		// - Pending KV-strip retry flag MUST prevent reading back old AICode flags from KV
		//   or persisted metadata while pending.
		adapter.conflictOnce = true
		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		cacheKey1, h1 := rt.fetchAntigravityModelCapabilityHints(t.Context(), persistedBefore)
		rt.WaitAntigravityProbes()
		if h1.AICodeFlagsLoaded || h1.AICodeUserTier != "" || len(h1.AICodeExperimentFlags) > 0 {
			t.Fatalf("phase 1 in-memory hints still contain stale AICode metadata: %+v", h1)
		}

		// Persisted credential metadata MUST already be updated with stripped AICode hints.
		persistedAfter1, errFullAfter1 := adapter.GetFullAuth(t.Context(), id)
		if errFullAfter1 != nil || persistedAfter1 == nil {
			t.Fatalf("GetFullAuth after phase 1 failed: %v", errFullAfter1)
		}
		parsedAfter1, okAfter1 := parsePersistedAntigravityCapabilityHints(persistedAfter1.Metadata, antigravityProjectID(persistedAfter1), v1internalSrv.URL)
		if !okAfter1 {
			t.Fatalf("phase 1 persisted credential metadata missing v1internal model hints: %+v", persistedAfter1.Metadata)
		}
		if parsedAfter1.AICodeFlagsLoaded || parsedAfter1.AICodeUserTier != "" || len(parsedAfter1.AICodeExperimentFlags) > 0 || len(parsedAfter1.AICodeExperiences) > 0 || parsedAfter1.AICodeSurfaceConfig != nil {
			t.Fatalf("phase 1 persisted credential metadata retained stale AICode hints: %+v", parsedAfter1)
		}
		if len(parsedAfter1.ModelIDs) != 0 {
			t.Fatalf("phase 1 persisted stale model permissions: %+v", parsedAfter1)
		}

		// KV strip failed on CAS conflict, so KV still has stale fields for now, but
		// pending KV strip MUST block inheriting old AICode flags/metadata.
		if !ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Bool() {
			t.Fatalf("expected initial CAS conflict to leave KV unstripped until retry: %s", adapter.raw)
		}
		if flagsPending, loadedPending := rt.LookupAntigravityAICodeFlags(t.Context(), staleAuthCopy); loadedPending || len(flagsPending) > 0 {
			t.Fatalf("pending KV strip leaked stale flags via LookupAntigravityAICodeFlags: (%v, %v)", flagsPending, loadedPending)
		}
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(persistedAfter1, "", resolveAntigravityModelUserAgent(persistedAfter1), config.AntigravityAICodeEndpointModeAuto)
		snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(persistedAfter1, config.AntigravityAICodeEndpointModeAuto)
		if prevMeta, okPrev := rt.lookupVerifiedPriorAICodeMetadata(t.Context(), staleAuthCopy, cacheKey1, routeFP, snapshotRouteFP); okPrev || !prevMeta.isEmpty() {
			t.Fatalf("pending KV strip inherited stale AICode metadata: ok=%v meta=%+v", okPrev, prevMeta)
		}

		// Phase 2: subsequent probe/scan cycle retries the pending KV strip and succeeds,
		// advancing KV version, stripping all AICode fields, and retaining v1internal models.
		_, _ = rt.fetchAntigravityModelCapabilityHints(t.Context(), persistedAfter1)
		rt.WaitAntigravityProbes()
		v1 := ojson.GetBytes(adapter.raw, "version").Int()
		if v1 <= v0 {
			t.Fatalf("phase 2 KV snapshot version did not advance after retry (%d <= %d)", v1, v0)
		}
		if ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Exists() || ojson.GetBytes(adapter.raw, "aicodeUserTier").Exists() || ojson.GetBytes(adapter.raw, "aicodeExperimentFlags").Exists() {
			t.Fatalf("phase 2 KV snapshot retained stale AICode metadata after retry: %s", adapter.raw)
		}
		if got := ojson.GetBytes(adapter.raw, "models"); !got.IsObject() || len(got.Map()) != 0 {
			t.Fatalf("KV snapshot retained revoked permissions: %s", adapter.raw)
		}

		// Phase 3: simulate cold restart (empty in-memory cache).
		// (a) Even with a stale auth copy carrying old persisted metadata, lookupVerifiedPriorAICodeMetadata
		//     MUST NOT skip the stripped KV snapshot to resurrect old flags.
		resetAntigravityCapabilityCache()
		if prevMeta, okPrev := rt.lookupVerifiedPriorAICodeMetadata(t.Context(), staleAuthCopy, cacheKey1, routeFP, snapshotRouteFP); okPrev || !prevMeta.isEmpty() {
			t.Fatalf("cold recovery skipped stripped KV and resurrected stale metadata: ok=%v meta=%+v", okPrev, prevMeta)
		}
		// (b) Even if KV later expires/empties, persisted credential metadata was stripped at phase 1
		//     so old flags are NEVER resurrected.
		adapter.key = ""
		adapter.raw = nil
		if flagsCold, loadedCold := rt.LookupAntigravityAICodeFlags(t.Context(), persistedAfter1); loadedCold || len(flagsCold) > 0 {
			t.Fatalf("cold recovery after KV expiry resurrected stale flags: (%v, %v)", flagsCold, loadedCold)
		}
		if prevMeta, okPrev := rt.lookupVerifiedPriorAICodeMetadata(t.Context(), persistedAfter1, cacheKey1, routeFP, snapshotRouteFP); okPrev || !prevMeta.isEmpty() {
			t.Fatalf("cold recovery after KV expiry resurrected stale AICode metadata: ok=%v meta=%+v", okPrev, prevMeta)
		}
	})

	t.Run("Finding 5: strict 06 §19.3 rejects HTTP 200 in-band PERMISSION_DENIED and allows HTTP 403 non-ErrorInfo detail with reason", func(t *testing.T) {
		inBandBody := []byte(`{"error":{"code":7,"status":"PERMISSION_DENIED","message":"denied"}}`)
		rpcInBand, okInBand := parseAntigravityGoogleRPCError(inBandBody)
		if !okInBand {
			t.Fatal("expected in-band RPC error to parse")
		}
		if got := classifyAntigravityAICodeProbeStatus(http.StatusOK, rpcInBand, okInBand, inBandBody); got == antigravityAICodeHTTPStatusBackendPermissionDenied {
			t.Fatalf("HTTP 200 in-band PERMISSION_DENIED wrongly classified as BackendPermissionDenied (%v)", got)
		}

		debugInfoBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"backend_acl"}]}}`)
		rpcDebug, okDebug := parseAntigravityGoogleRPCError(debugInfoBody)
		if !okDebug || rpcDebug.HasErrorInfo {
			t.Fatalf("DebugInfo detail wrongly treated as ErrorInfo: %+v", rpcDebug)
		}
		if got := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcDebug, okDebug, debugInfoBody); got != antigravityAICodeHTTPStatusBackendPermissionDenied {
			t.Fatalf("HTTP 403 with DebugInfo classified as %v, want BackendPermissionDenied", got)
		}

		// String {"error":"PERMISSION_DENIED"} lacks an explicit JSON object error.status string field
		// and MUST NOT trigger clean §19.3 fallback.
		strErrBody := []byte(`{"error":"PERMISSION_DENIED"}`)
		rpcStr, okStr := parseAntigravityGoogleRPCError(strErrBody)
		if !okStr || rpcStr.HasExplicitStatusField {
			t.Fatalf("string error body parsed as (%+v, %v), want ok=true HasExplicitStatusField=false", rpcStr, okStr)
		}
		if got := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcStr, okStr, strErrBody); got == antigravityAICodeHTTPStatusBackendPermissionDenied {
			t.Fatalf("HTTP 403 with string error body wrongly classified as BackendPermissionDenied (%v)", got)
		}

		nonStrStatusBody := []byte(`{"error":{"code":403,"status":123}}`)
		rpcNonStr, okNonStr := parseAntigravityGoogleRPCError(nonStrStatusBody)
		if !okNonStr || rpcNonStr.HasExplicitStatusField {
			t.Fatalf("non-string status parsed as (%+v, %v), want HasExplicitStatusField=false", rpcNonStr, okNonStr)
		}
		if got := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcNonStr, okNonStr, nonStrStatusBody); got == antigravityAICodeHTTPStatusBackendPermissionDenied {
			t.Fatalf("HTTP 403 with non-string status wrongly classified as BackendPermissionDenied (%v)", got)
		}

		// Round-3 Finding 4: §19.3 zero-ErrorInfo HTTP 403 fallback requires exact raw
		// string "PERMISSION_DENIED" with no whitespace trimming and no case folding.
		for _, rawStatus := range []string{" permission_denied ", "permission_denied", " PERMISSION_DENIED "} {
			body := []byte(fmt.Sprintf(`{"error":{"code":403,"status":%q,"message":"denied"}}`, rawStatus))
			rpcErr, okRPC := parseAntigravityGoogleRPCError(body)
			if !okRPC || rpcErr.RawStatusField != rawStatus {
				t.Fatalf("rawStatus=%q parsed as (%+v, %v), want ok=true RawStatusField=%q", rawStatus, rpcErr, okRPC, rawStatus)
			}
			if got := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcErr, okRPC, body); got == antigravityAICodeHTTPStatusBackendPermissionDenied {
				t.Fatalf("HTTP 403 with non-exact status %q wrongly triggered BackendPermissionDenied (%v)", rawStatus, got)
			}
		}
	})

	t.Run("Finding 4 (Round 2): home cached AICode token rejected when cooldown generation advances", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)

		now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
		credKey := antigravityAICodeProbeCredentialKey(&coreauth.Auth{ID: "ag-home-gen"}, "ref-home-gen")
		gen0 := agauth.DefaultAICodeCooldown().Generation(credKey)
		storeAntigravityAICodeTokenWithGeneration(credKey, "pre-cooldown-home-tok", now.Add(2*time.Hour), now, gen0)

		// Simulate cooldown advancing generation, then manually re-inserting the stale
		// pre-cooldown generation entry to verify cache-read generation validation independently
		// of the eviction hook.
		agauth.DefaultAICodeCooldown().MarkScopeMissing(credKey, now)
		storeAntigravityAICodeTokenWithGeneration(credKey, "pre-cooldown-home-tok", now.Add(2*time.Hour), now, gen0)

		afterCooldown := now.Add(61 * time.Minute)
		if tok, _, ok := cachedAntigravityAICodeToken(credKey, afterCooldown); ok || tok != "" {
			t.Fatalf("cachedAntigravityAICodeToken returned stale pre-cooldown token %q after generation bump", tok)
		}
		storeAntigravityAICodeTokenWithGeneration(credKey, "pre-cooldown-home-tok", now.Add(2*time.Hour), now, gen0)
		if tok, _, ok := evictAntigravityAICodeTokenIfMatches(credKey, "", afterCooldown); ok || tok != "" {
			t.Fatalf("evictAntigravityAICodeTokenIfMatches returned stale pre-cooldown token %q after generation bump", tok)
		}
	})

	t.Run("Finding 9: fetchLicenses invalid/false userTier preserves the verified v1alpha catalog", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 29, 14, 30, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var badLicense atomic.Bool
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-lic-fb","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)
		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-pro":{"model":"MODEL_GEMINI_3_PRO"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)
		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				if badLicense.Load() {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":false}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		rt := &Runtime{cfg: &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto}}}
		auth := &coreauth.Auth{
			ID:         "ag-lic-bad-tier",
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "ref-lic-bad-tier",
			},
		}
		_, h0 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if h0.AICodeUserTier != "g1-pro-tier" {
			t.Fatalf("phase 0 tier = %q, want g1-pro-tier", h0.AICodeUserTier)
		}
		badLicense.Store(true)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, h1 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if _, okModel := h1.ModelIDs["gemini-3-flash"]; !okModel || len(h1.ModelIDs) != 1 {
			t.Fatalf("invalid fetchLicenses replaced the selected v1alpha catalog: %+v", h1)
		}
		if h1.revision != h0.revision || h1.AICodeUserTier != h0.AICodeUserTier || !h1.AICodeFlagsLoaded {
			t.Fatalf("invalid fetchLicenses userTier=false changed verified metadata: %+v", h1)
		}
	})

	t.Run("Finding 10: mixed fetchConfig publishes only well-formed proto enums without TrimSpace", func(t *testing.T) {
		mixedPayload := `{
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-valid", "exp-placeholder", "exp-padded"]}},
			"availableExperiences": [
				{"name": "exp-valid", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_GEMINI_3_FLASH"}},
				{"name": "exp-placeholder", "model": {"modelId": "gemini-placeholder"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER-M000"}},
				{"name": "exp-padded", "model": {"modelId": "gemini-padded"}, "surfaceConfig": {"clientModelEnumName": " MODEL_PLACEHOLDER_M18 "}}
			]
		}`
		cfg, ok := parseAntigravityAICodeConfig([]byte(mixedPayload))
		if !ok || cfg == nil {
			t.Fatal("parseAntigravityAICodeConfig(mixed) failed")
		}
		if errGate := validateAntigravityAICodeConfigCatalog(cfg); errGate != nil {
			t.Fatalf("validateAntigravityAICodeConfigCatalog(mixed) error = %v, want nil (valid enum satisfies Gate 4)", errGate)
		}
		hints := mergeAntigravityAICodeConfigIntoHints(antigravityModelCapabilityHints{}, cfg, nil, true)
		if got := hints.modelEnums["gemini-3-flash"]; got != "MODEL_GEMINI_3_FLASH" {
			t.Fatalf("valid enum missing: modelEnums=%+v", hints.modelEnums)
		}
		if _, leaked := hints.modelEnums["gemini-placeholder"]; leaked {
			t.Fatalf("MODEL_PLACEHOLDER-M000 leaked into modelEnums: %+v", hints.modelEnums)
		}
		if _, leaked := hints.modelEnums["gemini-padded"]; leaked {
			t.Fatalf("whitespace-padded enum leaked into modelEnums: %+v", hints.modelEnums)
		}
		if len(hints.modelEnums) != 1 {
			t.Fatalf("len(modelEnums) = %d (%+v), want 1", len(hints.modelEnums), hints.modelEnums)
		}
		// Valid non-enum model IDs and well-formed enum aliases stay intact in aicodeExperiences,
		// while malformed/whitespace-padded enums MUST NOT produce aliases in aicodeExperiences either.
		if got := hints.AICodeExperiences["gemini-3-flash"]; got != "exp-valid" {
			t.Fatalf("aicodeExperiences[gemini-3-flash] = %q, want exp-valid (%+v)", got, hints.AICodeExperiences)
		}
		if got := hints.AICodeExperiences["model_gemini_3_flash"]; got != "exp-valid" {
			t.Fatalf("aicodeExperiences[model_gemini_3_flash] = %q, want exp-valid (%+v)", got, hints.AICodeExperiences)
		}
		if got := hints.AICodeExperiences["gemini-padded"]; got != "exp-padded" {
			t.Fatalf("standalone non-enum model ID lost in aicodeExperiences: %+v", hints.AICodeExperiences)
		}
		if got := hints.AICodeExperiences["gemini-placeholder"]; got != "exp-placeholder" {
			t.Fatalf("standalone non-enum model ID lost in aicodeExperiences: %+v", hints.AICodeExperiences)
		}
		for _, forbidden := range []string{"model_placeholder_m18", "MODEL_PLACEHOLDER_M18", "model_placeholder-m000", "MODEL_PLACEHOLDER-M000"} {
			if _, leaked := hints.AICodeExperiences[forbidden]; leaked {
				t.Fatalf("invalid/padded enum %q leaked into aicodeExperiences: %+v", forbidden, hints.AICodeExperiences)
			}
			if _, leaked := hints.modelEnums[forbidden]; leaked {
				t.Fatalf("invalid/padded enum %q leaked into modelEnums: %+v", forbidden, hints.modelEnums)
			}
		}
	})

	t.Run("Finding 11: X-Goog-User-Project handles trailing DNS dot and unified authMode precedence", func(t *testing.T) {
		if !shouldOmitAntigravityUserProjectHeader("", "https://businessaicode.googleapis.com./v1alpha:fetchConfig") {
			t.Fatal("consumer mode must omit X-Goog-User-Project for trailing-dot businessaicode.googleapis.com.")
		}
		if shouldOmitAntigravityUserProjectHeader("business_licensed_enterprise", "https://businessaicode.googleapis.com./v1alpha:fetchConfig") {
			t.Fatal("enterprise mode must keep X-Goog-User-Project for trailing-dot businessaicode.googleapis.com.")
		}
		if shouldOmitAntigravityUserProjectHeader("", "https://custom-proxy.example.com/v1alpha:fetchConfig") {
			t.Fatal("consumer mode must keep X-Goog-User-Project for custom proxy")
		}
		auth := &coreauth.Auth{
			Attributes: map[string]string{"auth_mode": "business_licensed_enterprise"},
			Metadata:   map[string]any{"auth_mode": "business_agent_platform_paygo"},
		}
		if got := extractAntigravityAuthMode(auth); got != "business_licensed_enterprise" {
			t.Fatalf("extractAntigravityAuthMode attribute precedence = %q, want business_licensed_enterprise", got)
		}
	})

	t.Run("Finding 1 (Round 3): cold-start hydration from stale persisted hints consults stripped KV and preserves v1internal models", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32 // 0 = healthy, 1 = LOCATION_NOT_ELIGIBLE + v1internal 503, 2 = both 503
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-cold-kv","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() >= 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch phase.Load() {
			case 1:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":false},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-r3-cold-hydration-kv-strip"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "ref-r3-cold-kv-strip",
			},
		}
		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rt, errRT := NewRuntime(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		})
		if errRT != nil {
			t.Fatal(errRT)
		}
		rt.SetClusterAdapter(adapter)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

		// Phase 0: populate KV and persisted hints with AICode flags + v1internal model.
		rt.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rt.WaitAntigravityProbes()
		staleAuthCopy, errFull := adapter.GetFullAuth(t.Context(), id)
		if errFull != nil || staleAuthCopy == nil {
			t.Fatalf("GetFullAuth failed: %v", errFull)
		}
		staleAuthCopy = staleAuthCopy.Clone()
		if parsed, okParsed := parsePersistedAntigravityCapabilityHints(staleAuthCopy.Metadata, antigravityProjectID(staleAuthCopy), v1internalSrv.URL); !okParsed || !parsed.AICodeFlagsLoaded || !parsed.AICodeExperimentFlags[antigravityAICodeFlagUseJetskiEndpoint] {
			t.Fatalf("expected stale credential copy to contain persisted AICode flags: ok=%v hints=%+v", okParsed, parsed)
		}

		// Phase 1: strip KV for the route via LOCATION_NOT_ELIGIBLE + v1internal 503.
		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, _ = rt.fetchAntigravityModelCapabilityHints(t.Context(), staleAuthCopy)
		rt.WaitAntigravityProbes()
		if ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Exists() || ojson.GetBytes(adapter.raw, "aicodeExperimentFlags").Exists() || ojson.GetBytes(adapter.raw, "aicodeUserTier").Exists() {
			t.Fatalf("expected stripped KV snapshot after phase 1, got: %s", adapter.raw)
		}
		if got := ojson.GetBytes(adapter.raw, "models"); !got.IsObject() || len(got.Map()) != 0 {
			t.Fatalf("KV snapshot retained revoked permissions: %s", adapter.raw)
		}

		// Phase 2: cold start with empty memory cache and an older credential copy holding
		// stale aicode* persisted metadata while upstream is unavailable (503).
		phase.Store(2)
		resetAntigravityCapabilityCache()
		registry.GetGlobalRegistry().UnregisterClient(id)
		adapter.minimal[id] = staleAuthCopy.Clone()
		adapter.full[id] = staleAuthCopy.Clone()

		rtCold, errCold := NewRuntime(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		})
		if errCold != nil {
			t.Fatal(errCold)
		}
		rtCold.SetClusterAdapter(adapter)

		// Hydrate via model registration path from the stale credential copy.
		rtCold.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), staleAuthCopy.Clone())
		rtCold.WaitAntigravityProbes()

		// LookupAntigravityAICodeFlags MUST return (nil, false) instead of stale persisted flags.
		if flags, loaded := rtCold.LookupAntigravityAICodeFlags(t.Context(), staleAuthCopy); loaded || len(flags) > 0 {
			t.Fatalf("cold-start LookupAntigravityAICodeFlags leaked stale flags after KV strip: (%v, %v)", flags, loaded)
		}

		// In-memory cache entry MUST mark aicodeMetadataRevoked=true and strip AICode fields.
		coldKey := rtCold.antigravityCapabilityKey(staleAuthCopy)
		antigravityCapabilityMu.RLock()
		coldEntry := antigravityCapabilityCache[coldKey]
		antigravityCapabilityMu.RUnlock()
		if !coldEntry.aicodeMetadataRevoked || coldEntry.hints.hasAICodeMetadata() {
			t.Fatalf("cold-start in-memory entry did not strip/revoke stale AICode metadata: revoked=%v hints=%+v", coldEntry.aicodeMetadataRevoked, coldEntry.hints)
		}

		if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
			t.Fatalf("cold start registered revoked models: %+v", got)
		}

		// Also verify lookupVerifiedPriorAICodeMetadata does not resurrect stale flags.
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(staleAuthCopy, "", resolveAntigravityModelUserAgent(staleAuthCopy), config.AntigravityAICodeEndpointModeAuto)
		snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(staleAuthCopy, config.AntigravityAICodeEndpointModeAuto)
		if priorMeta, okPrior := rtCold.lookupVerifiedPriorAICodeMetadata(t.Context(), staleAuthCopy, coldKey, routeFP, snapshotRouteFP); okPrior || !priorMeta.isEmpty() {
			t.Fatalf("cold-start lookupVerifiedPriorAICodeMetadata resurrected stale metadata: ok=%v meta=%+v", okPrior, priorMeta)
		}

		// Persisted credential metadata MUST have been updated with stripped hints during
		// cold-start hydration so a subsequent KV expiration + restart never resurrects
		// stale AICode flags even while upstream remains 503.
		persistedAfterCold, errFullCold := adapter.GetFullAuth(t.Context(), id)
		if errFullCold != nil || persistedAfterCold == nil {
			t.Fatalf("GetFullAuth after cold start failed: %v", errFullCold)
		}
		parsedAfterCold, okParsedCold := parsePersistedAntigravityCapabilityHints(persistedAfterCold.Metadata, antigravityProjectID(persistedAfterCold), v1internalSrv.URL)
		if !okParsedCold {
			t.Fatalf("cold-start stripped persistence lost v1internal model hints: %+v", persistedAfterCold.Metadata)
		}
		if parsedAfterCold.hasAICodeMetadata() {
			t.Fatalf("cold-start hydration failed to persist stripped AICode hints back to storage: %+v", parsedAfterCold)
		}
		if len(parsedAfterCold.ModelIDs) != 0 {
			t.Fatalf("cold-start persistence restored revoked models: %+v", parsedAfterCold.ModelIDs)
		}

		// Simulate KV expiration + second cold start while upstream stays 503:
		// stripped flags MUST NEVER resurrect from storage.
		strippedRaw := append([]byte(nil), adapter.raw...)
		strippedKey := adapter.key
		adapter.key = ""
		adapter.raw = nil
		resetAntigravityCapabilityCache()
		registry.GetGlobalRegistry().UnregisterClient(id)

		rtCold2, errCold2 := NewRuntime(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		})
		if errCold2 != nil {
			t.Fatal(errCold2)
		}
		rtCold2.SetClusterAdapter(adapter)
		rtCold2.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), persistedAfterCold.Clone())
		rtCold2.WaitAntigravityProbes()

		if flags2, loaded2 := rtCold2.LookupAntigravityAICodeFlags(t.Context(), persistedAfterCold); loaded2 || len(flags2) > 0 {
			t.Fatalf("second cold start after KV expiry resurrected stale flags: (%v, %v)", flags2, loaded2)
		}
		coldKey2 := rtCold2.antigravityCapabilityKey(persistedAfterCold)
		if prior2, okPrior2 := rtCold2.lookupVerifiedPriorAICodeMetadata(t.Context(), persistedAfterCold, coldKey2, routeFP, snapshotRouteFP); okPrior2 || !prior2.isEmpty() {
			t.Fatalf("second cold start after KV expiry resurrected stale prior metadata: ok=%v meta=%+v", okPrior2, prior2)
		}
		if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
			t.Fatalf("second cold start restored revoked models: %+v", got)
		}

		// Also verify: if a cold node hydrated from stale persisted hints BEFORE KV was
		// stripped (hydratedFromPersisted=true), a subsequent KV strip by another node
		// still takes precedence in LookupAntigravityAICodeFlags and lookupVerifiedPriorAICodeMetadata.
		resetAntigravityCapabilityCache()
		adapter.key = ""
		adapter.raw = nil
		hydratedHints, _ := rtCold.cachedAntigravityHintsWithStatus(t.Context(), staleAuthCopy)
		if !hydratedHints.AICodeFlagsLoaded {
			t.Fatalf("expected persisted hydration when KV is empty to load hints: %+v", hydratedHints)
		}
		adapter.key = strippedKey
		adapter.raw = strippedRaw
		if flagsAfterStrip, loadedAfterStrip := rtCold.LookupAntigravityAICodeFlags(t.Context(), staleAuthCopy); loadedAfterStrip || len(flagsAfterStrip) > 0 {
			t.Fatalf("persisted-hydrated cache leaked stale flags after KV strip: (%v, %v)", flagsAfterStrip, loadedAfterStrip)
		}
		if priorAfterStrip, okPriorAfterStrip := rtCold.lookupVerifiedPriorAICodeMetadata(t.Context(), staleAuthCopy, coldKey, routeFP, snapshotRouteFP); okPriorAfterStrip || !priorAfterStrip.isEmpty() {
			t.Fatalf("persisted-hydrated cache resurrected stale metadata after KV strip: ok=%v meta=%+v", okPriorAfterStrip, priorAfterStrip)
		}
		rtCold.WaitAntigravityProbes()
	})

	t.Run("Finding 2 (Round 3): unversioned stale revocation (publishVersion==0) never retroactively mints higher KV version over Node B publish", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 13, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		nodeAStarted := make(chan struct{})
		releaseNodeA := make(chan struct{})
		var nodeAStartedOnce sync.Once
		var releaseNodeAOnce sync.Once
		unblockNodeA := func() {
			releaseNodeAOnce.Do(func() { close(releaseNodeA) })
		}
		var aicodeDeny atomic.Bool

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r3-f2","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer tok-node-a" {
				nodeAStartedOnce.Do(func() { close(nodeAStarted) })
				select {
				case <-releaseNodeA:
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if aicodeDeny.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)
		// Registered AFTER all httptest.Server.Close cleanups so LIFO unblocks
		// active handlers before any server Close waits for them.
		t.Cleanup(unblockNodeA)

		const id = "ag-r3-unversioned-strip"
		authA := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-node-a",
				"refresh_token": "ref-r3-f2-shared",
			},
		}
		authB := authA.Clone()
		authB.ProxyURL = "direct"
		authB.Metadata["access_token"] = "tok-node-b"

		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
			failReserve:                   true,
		}
		// Pre-seed sequence counter to 1 so Node B's reservation mints v2.
		adapter.version.Store(1)

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		nodeA := &Runtime{cfg: cfg, clusterAdapter: adapter}
		nodeB := &Runtime{cfg: cfg, clusterAdapter: adapter}

		// 1. Node A fails to reserve a version (publishVersion==0) and blocks in upstream probe.
		nodeADone := make(chan struct{})
		go func() {
			defer close(nodeADone)
			nodeA.fetchAntigravityModelCapabilityHints(t.Context(), authA)
		}()
		t.Cleanup(func() {
			unblockNodeA()
			<-nodeADone
		})
		<-nodeAStarted

		// 2. Node B reserves v2 and publishes valid AICode flags to KV.
		adapter.failReserve = false
		_, hB := nodeB.fetchAntigravityModelCapabilityHints(t.Context(), authB)
		if !hB.AICodeFlagsLoaded || !hB.AICodeExperimentFlags[antigravityAICodeFlagUseJetskiEndpoint] {
			t.Fatalf("Node B probe did not load AICode flags: %+v", hB)
		}
		if gotVer := ojson.GetBytes(adapter.raw, "version").Int(); gotVer != 2 {
			t.Fatalf("Node B KV version = %d, want 2 (%s)", gotVer, adapter.raw)
		}
		if !ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Bool() || ojson.GetBytes(adapter.raw, "aicodeUserTier").String() != "g1-ultra-tier" {
			t.Fatalf("Node B KV snapshot missing valid AICode metadata: %s", adapter.raw)
		}

		// 3. Release Node A's older probe -> receives LOCATION_NOT_ELIGIBLE + v1internal 503.
		// Node A holds publishVersion==0 and MUST NOT retroactively reserve v3 or strip Node B's v2!
		aicodeDeny.Store(true)
		unblockNodeA()
		<-nodeADone

		if adapter.version.Load() != 2 {
			t.Fatalf("unversioned stale revocation retroactively bumped KV sequence to %d, want 2", adapter.version.Load())
		}
		if gotVer := ojson.GetBytes(adapter.raw, "version").Int(); gotVer != 2 {
			t.Fatalf("KV snapshot version = %d, want 2 (%s)", gotVer, adapter.raw)
		}
		if !ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Bool() ||
			!ojson.GetBytes(adapter.raw, "aicodeExperimentFlags.use-aicode-jetski-endpoint").Bool() ||
			ojson.GetBytes(adapter.raw, "aicodeUserTier").String() != "g1-ultra-tier" {
			t.Fatalf("unversioned stale revocation stripped Node B valid v2 KV flags: %s", adapter.raw)
		}
		if adapter.writes != 1 {
			t.Fatalf("KV writes = %d, want 1 (only Node B publish)", adapter.writes)
		}

		// Direct unversioned call MUST return an error without touching KV or sequence.
		scope := antigravityModelEnumScopeForMode(authA, config.AntigravityAICodeEndpointModeAuto)
		snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(authA, config.AntigravityAICodeEndpointModeAuto)
		if errStrip := nodeA.stripAntigravityKVAICodeMetadata(t.Context(), id, scope, 0, snapshotRouteFP, nil); errStrip == nil {
			t.Fatal("stripAntigravityKVAICodeMetadata(version=0) returned nil error, want retryable error")
		}
		if adapter.version.Load() != 2 || !ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Bool() {
			t.Fatalf("direct version=0 strip mutated KV/version: seq=%d raw=%s", adapter.version.Load(), adapter.raw)
		}

		// Cold Node C reading KV MUST still observe Node B's valid flags.
		resetAntigravityCapabilityCache()
		nodeC := &Runtime{cfg: cfg, clusterAdapter: adapter}
		if flagsC, loadedC := nodeC.LookupAntigravityAICodeFlags(t.Context(), authB); !loadedC || !flagsC[antigravityAICodeFlagUseJetskiEndpoint] {
			t.Fatalf("cold Node C LookupAntigravityAICodeFlags = (%v, %v), want jetski=true loaded=true", flagsC, loadedC)
		}
	})

	t.Run("Finding 3 (Round 3): revocation on empty KV writes CAS tombstone at v2 so older in-flight v1 publish is rejected and Node 1 reconciles", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		probe1Started := make(chan struct{})
		releaseProbe1 := make(chan struct{})
		var probe1StartedOnce sync.Once
		var releaseProbe1Once sync.Once
		unblockProbe1 := func() {
			releaseProbe1Once.Do(func() { close(releaseProbe1) })
		}
		var aicodeDeny atomic.Bool

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r3-f3","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer tok-probe-1" {
				probe1StartedOnce.Do(func() { close(probe1Started) })
				select {
				case <-releaseProbe1:
				case <-r.Context().Done():
				}
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
				return
			}
			// Probe 2 hits v1internal 503 so it takes the stripAntigravityKVAICodeMetadata path on empty KV.
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if aicodeDeny.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)
		// Registered AFTER all httptest.Server.Close cleanups so LIFO unblocks
		// active handlers before any server Close waits for them.
		t.Cleanup(unblockProbe1)

		const id = "ag-r3-empty-kv-tombstone"
		auth1 := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-probe-1",
				"refresh_token": "ref-r3-f3-shared",
			},
		}
		auth2 := auth1.Clone()
		auth2.ProxyURL = "direct"
		auth2.Metadata["access_token"] = "tok-probe-2"

		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: auth1.Clone()},
				full:    map[string]*coreauth.Auth{id: auth1.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		node1 := &Runtime{cfg: cfg, clusterAdapter: adapter}
		node2 := &Runtime{cfg: cfg, clusterAdapter: adapter}

		// 1. Probe 1 reserves v1 and pauses before writing KV (KV is still empty).
		var (
			probe1Key   string
			probe1Hints antigravityModelCapabilityHints
		)
		probe1Done := make(chan struct{})
		go func() {
			defer close(probe1Done)
			probe1Key, probe1Hints = node1.fetchAntigravityModelCapabilityHints(t.Context(), auth1)
		}()
		t.Cleanup(func() {
			unblockProbe1()
			<-probe1Done
		})
		<-probe1Started
		if adapter.version.Load() != 1 || adapter.key != "" || len(adapter.raw) != 0 {
			t.Fatalf("expected Probe 1 to reserve v1 with empty KV, got seq=%d key=%q raw=%s", adapter.version.Load(), adapter.key, adapter.raw)
		}

		// 2. Probe 2 reserves v2, gets LOCATION_NOT_ELIGIBLE + v1internal 503 on empty KV,
		// and MUST persist a CAS revocation tombstone at v2.
		aicodeDeny.Store(true)
		node2.fetchAntigravityModelCapabilityHints(t.Context(), auth2)
		if adapter.version.Load() != 2 {
			t.Fatalf("expected Probe 2 to reserve v2, got seq=%d", adapter.version.Load())
		}
		if adapter.key == "" || len(adapter.raw) == 0 {
			t.Fatal("Probe 2 revocation on empty KV failed to persist CAS tombstone snapshot")
		}
		if gotVer := ojson.GetBytes(adapter.raw, "version").Int(); gotVer != 2 {
			t.Fatalf("tombstone KV version = %d, want 2 (%s)", gotVer, adapter.raw)
		}
		wantRouteFP := antigravitySnapshotRouteFingerprintForMode(auth2, config.AntigravityAICodeEndpointModeAuto)
		if gotFP := ojson.GetBytes(adapter.raw, "routeFingerprint").String(); gotFP != wantRouteFP {
			t.Fatalf("tombstone routeFingerprint = %q, want %q (%s)", gotFP, wantRouteFP, adapter.raw)
		}
		if !ojson.GetBytes(adapter.raw, "models").IsObject() {
			t.Fatalf("tombstone models must be a JSON object: %s", adapter.raw)
		}
		if ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Exists() || ojson.GetBytes(adapter.raw, "aicodeExperimentFlags").Exists() || ojson.GetBytes(adapter.raw, "aicodeUserTier").Exists() {
			t.Fatalf("tombstone snapshot unexpectedly contains AICode fields: %s", adapter.raw)
		}

		// 3. Release Probe 1 with stale healthy v1 flags -> CAS publish MUST be rejected,
		// Node 1's local in-memory cache MUST reconcile with the winning v2 tombstone,
		// and stale v1 hints MUST NOT be persisted!
		aicodeDeny.Store(false)
		unblockProbe1()
		<-probe1Done

		if adapter.writes != 1 {
			t.Fatalf("Probe 1 stale v1 publish overwrote v2 tombstone: writes=%d raw=%s", adapter.writes, adapter.raw)
		}
		if gotVer := ojson.GetBytes(adapter.raw, "version").Int(); gotVer != 2 {
			t.Fatalf("KV version after Probe 1 = %d, want 2 (%s)", gotVer, adapter.raw)
		}
		if ojson.GetBytes(adapter.raw, "aicodeFlagsLoaded").Exists() || ojson.GetBytes(adapter.raw, "aicodeExperimentFlags").Exists() || ojson.GetBytes(adapter.raw, "aicodeUserTier").Exists() {
			t.Fatalf("Probe 1 stale v1 flags leaked into KV over v2 tombstone: %s", adapter.raw)
		}

		// Returned hints from Node 1 MUST already be stripped of the revoked v1 AICode flags.
		if probe1Hints.hasAICodeMetadata() {
			t.Fatalf("Node 1 returned revoked v1 AICode metadata after v2 supersession: %+v", probe1Hints)
		}

		// Node 1's LookupAntigravityAICodeFlags MUST return (nil, false), NOT the revoked v1 flags.
		if flags1, loaded1 := node1.LookupAntigravityAICodeFlags(t.Context(), auth1); loaded1 || len(flags1) > 0 {
			t.Fatalf("Node 1 LookupAntigravityAICodeFlags served revoked v1 flags after v2 supersession: (%v, %v)", flags1, loaded1)
		}
		routeFP1 := antigravityCapabilityRouteFingerprintWithAICode(auth1, "", resolveAntigravityModelUserAgent(auth1), config.AntigravityAICodeEndpointModeAuto)
		if prior1, okPrior1 := node1.lookupVerifiedPriorAICodeMetadata(t.Context(), auth1, probe1Key, routeFP1, wantRouteFP); okPrior1 || !prior1.isEmpty() {
			t.Fatalf("Node 1 lookupVerifiedPriorAICodeMetadata served revoked v1 metadata: ok=%v meta=%+v", okPrior1, prior1)
		}

		// Attempting hint persistence on Node 1 after v2 supersession MUST NOT persist stale v1 hints.
		node1.queueAntigravityHintPersistence(t.Context(), auth1, probe1Key, v1internalSrv.URL, probe1Hints)
		node1.WaitAntigravityProbes()
		if adapter.mutates != 0 {
			t.Fatalf("Node 1 persisted stale v1 hints after v2 supersession: mutates=%d", adapter.mutates)
		}
		storedAuth, errStored := adapter.GetFullAuth(t.Context(), id)
		if errStored != nil || storedAuth == nil {
			t.Fatalf("GetFullAuth failed: %v", errStored)
		}
		if storedHints, okStored := parsePersistedAntigravityCapabilityHints(storedAuth.Metadata, antigravityProjectID(storedAuth), v1internalSrv.URL); okStored && storedHints.hasAICodeMetadata() {
			t.Fatalf("stale v1 AICode hints persisted into credential storage: %+v", storedHints)
		}

		// Cold Node 3 reading KV MUST see stripped state (nil, false).
		resetAntigravityCapabilityCache()
		node3 := &Runtime{cfg: cfg, clusterAdapter: adapter}
		if flags3, loaded3 := node3.LookupAntigravityAICodeFlags(t.Context(), auth1); loaded3 || len(flags3) > 0 {
			t.Fatalf("cold Node 3 LookupAntigravityAICodeFlags = (%v, %v), want (nil, false)", flags3, loaded3)
		}
	})

	t.Run("Finding 2 (Round 4): superseded v1 publish adopts newer valid v2 AICode flags from KV without persisting stale v1", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 14, 30, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		probe1Started := make(chan struct{})
		releaseProbe1 := make(chan struct{})
		var probe1StartedOnce sync.Once
		var releaseProbe1Once sync.Once
		unblockProbe1 := func() {
			releaseProbe1Once.Do(func() { close(releaseProbe1) })
		}
		var aicodePhase atomic.Int32 // 0 = v1 stale flags, 1 = v2 newer valid flags

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r4-f2","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer tok-v1" {
				probe1StartedOnce.Do(func() { close(probe1Started) })
				select {
				case <-releaseProbe1:
				case <-r.Context().Done():
				}
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				if aicodePhase.Load() == 0 {
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":false},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				if aicodePhase.Load() == 0 {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-standard-tier"}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)
		t.Cleanup(unblockProbe1)

		const id = "ag-r4-v1-superseded-by-valid-v2"
		auth1 := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-v1",
				"refresh_token": "ref-r4-f2-shared",
			},
		}
		auth2 := auth1.Clone()
		auth2.ProxyURL = "direct"
		auth2.Metadata["access_token"] = "tok-v2"

		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: auth1.Clone()},
				full:    map[string]*coreauth.Auth{id: auth1.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		node1 := &Runtime{cfg: cfg, clusterAdapter: adapter}
		node2 := &Runtime{cfg: cfg, clusterAdapter: adapter}

		// 1. Probe 1 reserves v1 and blocks in v1internal before fetching v1 AICode flags.
		var (
			probe1Key   string
			probe1Hints antigravityModelCapabilityHints
		)
		probe1Done := make(chan struct{})
		go func() {
			defer close(probe1Done)
			probe1Key, probe1Hints = node1.fetchAntigravityModelCapabilityHints(t.Context(), auth1)
		}()
		t.Cleanup(func() {
			unblockProbe1()
			<-probe1Done
		})
		<-probe1Started

		// 2. Probe 2 reserves v2 and publishes newer valid AICode flags (jetski=true, ultra tier).
		aicodePhase.Store(1)
		_, h2 := node2.fetchAntigravityModelCapabilityHints(t.Context(), auth2)
		if !h2.AICodeFlagsLoaded || !h2.AICodeExperimentFlags[antigravityAICodeFlagUseJetskiEndpoint] || h2.AICodeUserTier != "g1-ultra-tier" {
			t.Fatalf("Node 2 v2 probe did not load expected flags/tier: %+v", h2)
		}

		// 3. Release Probe 1 with stale v1 flags (jetski=false, standard tier) -> superseded by v2.
		aicodePhase.Store(0)
		unblockProbe1()
		<-probe1Done

		if !probe1Hints.AICodeFlagsLoaded || !probe1Hints.AICodeExperimentFlags[antigravityAICodeFlagUseJetskiEndpoint] || probe1Hints.AICodeUserTier != "g1-ultra-tier" {
			t.Fatalf("Node 1 did not adopt winning v2 AICode metadata on supersession: %+v", probe1Hints)
		}
		if flags1, loaded1 := node1.LookupAntigravityAICodeFlags(t.Context(), auth1); !loaded1 || !flags1[antigravityAICodeFlagUseJetskiEndpoint] {
			t.Fatalf("Node 1 LookupAntigravityAICodeFlags = (%v, %v), want winning v2 jetski=true loaded=true", flags1, loaded1)
		}
		node1.queueAntigravityHintPersistence(t.Context(), auth1, probe1Key, v1internalSrv.URL, probe1Hints)
		node1.WaitAntigravityProbes()
		if adapter.mutates != 0 {
			t.Fatalf("Node 1 persisted stale v1 hints after v2 supersession: mutates=%d", adapter.mutates)
		}
	})

	t.Run("Finding 3 (Round 4): newer same-route KV snapshot at v3 supersedes KV-hydrated revocation at v2", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32 // 0 = healthy v1, 1 = revoke v2, 2 = upstream 503 for Node 1 cold start, 3 = Node 2 fresh valid v3
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r4-f3","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 1 || phase.Load() == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch phase.Load() {
			case 1:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				if phase.Load() == 3 {
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":false},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				if phase.Load() == 3 {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-fresh-v3-tier"}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-old-v1-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-r4-kv-v3-supersedes-v2"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-broad",
				"refresh_token": "ref-r4-f3-shared",
			},
		}
		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		rtSeed, errSeed := NewRuntime(cfg)
		if errSeed != nil {
			t.Fatal(errSeed)
		}
		rtSeed.SetClusterAdapter(adapter)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

		// Phase 0: populate KV v1 + persisted hints with old flags.
		rtSeed.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rtSeed.WaitAntigravityProbes()
		staleCopy, errStale := adapter.GetFullAuth(t.Context(), id)
		if errStale != nil || staleCopy == nil {
			t.Fatalf("GetFullAuth failed: %v", errStale)
		}
		staleCopy = staleCopy.Clone()

		// Phase 1: strip KV to v2 via LOCATION_NOT_ELIGIBLE + v1internal 503.
		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, _ = rtSeed.fetchAntigravityModelCapabilityHints(t.Context(), staleCopy)
		rtSeed.WaitAntigravityProbes()
		if gotVer := ojson.GetBytes(adapter.raw, "version").Int(); gotVer != 2 {
			t.Fatalf("expected stripped KV at v2, got %d (%s)", gotVer, adapter.raw)
		}
		strippedV2Raw := append([]byte(nil), adapter.raw...)
		strippedV2Key := adapter.key

		// Phase 2: Node 1 cold-starts from stale persisted copy while KV holds stripped v2.
		phase.Store(2)
		resetAntigravityCapabilityCache()
		registry.GetGlobalRegistry().UnregisterClient(id)
		adapter.minimal[id] = staleCopy.Clone()
		adapter.full[id] = staleCopy.Clone()
		node1, errNode1 := NewRuntime(cfg)
		if errNode1 != nil {
			t.Fatal(errNode1)
		}
		node1.SetClusterAdapter(adapter)
		node1.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), staleCopy.Clone())
		node1.WaitAntigravityProbes()

		// Confirm Node 1 hydrated the v2 KV revocation.
		if flagsV2, loadedV2 := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); loadedV2 || len(flagsV2) > 0 {
			t.Fatalf("Node 1 should return (nil, false) under stripped KV v2, got (%v, %v)", flagsV2, loadedV2)
		}
		node1Key := node1.antigravityCapabilityKey(staleCopy)
		antigravityCapabilityMu.RLock()
		node1EntryBefore := antigravityCapabilityCache[node1Key]
		antigravityCapabilityMu.RUnlock()
		if !node1EntryBefore.aicodeMetadataRevoked || !node1EntryBefore.revokedFromKV || node1EntryBefore.revokedKVVersion != 2 {
			t.Fatalf("Node 1 cold-start entry did not record KV-hydrated v2 revocation: revoked=%v fromKV=%v kvVer=%d",
				node1EntryBefore.aicodeMetadataRevoked, node1EntryBefore.revokedFromKV, node1EntryBefore.revokedKVVersion)
		}

		// Phase 3: Node 2 publishes fresh valid AICode flags for the SAME route at a higher KV version.
		phase.Store(3)
		node2Auth := staleCopy.Clone()
		node2Auth.ProxyURL = "direct"
		node2 := &Runtime{cfg: cfg, clusterAdapter: adapter}
		_, h3 := node2.fetchAntigravityModelCapabilityHints(t.Context(), node2Auth)
		if !h3.AICodeFlagsLoaded || !h3.AICodeExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] || h3.AICodeUserTier != "g1-fresh-v3-tier" {
			t.Fatalf("Node 2 fresh probe did not load fresh flags/tier: %+v", h3)
		}
		vFresh := ojson.GetBytes(adapter.raw, "version").Int()
		if vFresh <= 2 {
			t.Fatalf("expected KV version > 2 after Node 2 fresh publish, got %d (%s)", vFresh, adapter.raw)
		}

		// Node 1's LookupAntigravityAICodeFlags MUST observe the fresh higher-version flags and refresh memory.
		flagsV3, loadedV3 := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy)
		if !loadedV3 || !flagsV3[antigravityAICodeFlagUseJetskiEndpoint] || !flagsV3[antigravityAICodeFlagUsePreprodEndpoint] {
			t.Fatalf("Node 1 LookupAntigravityAICodeFlags did not observe fresh v%d flags: (%v, %v)", vFresh, flagsV3, loadedV3)
		}
		antigravityCapabilityMu.RLock()
		node1EntryAfter := antigravityCapabilityCache[node1Key]
		antigravityCapabilityMu.RUnlock()
		if node1EntryAfter.aicodeMetadataRevoked || !node1EntryAfter.hints.AICodeFlagsLoaded || !node1EntryAfter.hints.AICodeExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] {
			t.Fatalf("Node 1 in-memory cache was not refreshed from v%d KV snapshot: revoked=%v hints=%+v", vFresh, node1EntryAfter.aicodeMetadataRevoked, node1EntryAfter.hints)
		}

		// Also verify lookupVerifiedPriorAICodeMetadata independently observes the higher-version
		// KV snapshot after a cold v2 hydration.
		vFreshRaw := append([]byte(nil), adapter.raw...)
		vFreshKey := adapter.key
		resetAntigravityCapabilityCache()
		adapter.key = strippedV2Key
		adapter.raw = strippedV2Raw
		_, _ = node1.cachedAntigravityHintsWithStatus(t.Context(), staleCopy)
		node1.WaitAntigravityProbes()
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(staleCopy, "", resolveAntigravityModelUserAgent(staleCopy), config.AntigravityAICodeEndpointModeAuto)
		snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(staleCopy, config.AntigravityAICodeEndpointModeAuto)
		if priorV2, okPriorV2 := node1.lookupVerifiedPriorAICodeMetadata(t.Context(), staleCopy, node1Key, routeFP, snapshotRouteFP); okPriorV2 || !priorV2.isEmpty() {
			t.Fatalf("Node 1 lookupVerifiedPriorAICodeMetadata under v2 returned (%+v, %v), want empty", priorV2, okPriorV2)
		}
		adapter.key = vFreshKey
		adapter.raw = vFreshRaw
		priorV3, okPriorV3 := node1.lookupVerifiedPriorAICodeMetadata(t.Context(), staleCopy, node1Key, routeFP, snapshotRouteFP)
		if !okPriorV3 || !priorV3.FlagsLoaded || priorV3.UserTier != "g1-fresh-v3-tier" || !priorV3.ExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] {
			t.Fatalf("Node 1 lookupVerifiedPriorAICodeMetadata did not observe fresh v%d metadata: ok=%v meta=%+v", vFresh, okPriorV3, priorV3)
		}

		// Verify a local uncommitted pendingAICodeKVStrip STILL short-circuits before KV.
		antigravityCapabilityMu.Lock()
		pendingEntry := antigravityCapabilityCache[node1Key]
		pendingEntry.pendingAICodeKVStrip = &antigravityAICodeKVStripPending{
			scope:            antigravityModelEnumScopeForMode(staleCopy, config.AntigravityAICodeEndpointModeAuto),
			routeFingerprint: snapshotRouteFP,
			version:          vFresh + 1,
		}
		antigravityCapabilityCache[node1Key] = pendingEntry
		antigravityCapabilityMu.Unlock()
		if flagsPending, loadedPending := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); loadedPending || len(flagsPending) > 0 {
			t.Fatalf("local uncommitted pendingAICodeKVStrip failed to short-circuit before KV: (%v, %v)", flagsPending, loadedPending)
		}
		if priorPending, okPriorPending := node1.lookupVerifiedPriorAICodeMetadata(t.Context(), staleCopy, node1Key, routeFP, snapshotRouteFP); okPriorPending || !priorPending.isEmpty() {
			t.Fatalf("local uncommitted pendingAICodeKVStrip leaked KV metadata via lookupVerifiedPriorAICodeMetadata: ok=%v meta=%+v", okPriorPending, priorPending)
		}
		antigravityCapabilityMu.Lock()
		pendingEntry = antigravityCapabilityCache[node1Key]
		pendingEntry.pendingAICodeKVStrip = nil
		antigravityCapabilityCache[node1Key] = pendingEntry
		antigravityCapabilityMu.Unlock()

		// And if another node later strips KV again at an even higher version, Node 1 MUST drop back to (nil, false).
		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, _ = node2.fetchAntigravityModelCapabilityHints(t.Context(), node2Auth)
		if gotVer := ojson.GetBytes(adapter.raw, "version").Int(); gotVer <= vFresh {
			t.Fatalf("expected stripped KV version > %d, got %d (%s)", vFresh, gotVer, adapter.raw)
		}
		if flagsAfterRevoke, loadedAfterRevoke := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); loadedAfterRevoke || len(flagsAfterRevoke) > 0 {
			t.Fatalf("Node 1 LookupAntigravityAICodeFlags did not observe subsequent revocation: (%v, %v)", flagsAfterRevoke, loadedAfterRevoke)
		}
		node1.WaitAntigravityProbes()
	})

	t.Run("Finding 1 (Round 4 Final): CAS conflict re-reads winning v2 revocation, retries lower version, and blocks unconfirmed transient AICode persistence", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r4-final-f1","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-r4-final-cas-conflict"
		auth := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-cas-v1",
				"refresh_token": "ref-r4-final-f1",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		scope := antigravityModelEnumScopeForMode(auth, config.AntigravityAICodeEndpointModeAuto)
		kvKey := antigravityModelEnumKVKey(id, scope)
		wantRouteFP := antigravitySnapshotRouteFingerprintForMode(auth, config.AntigravityAICodeEndpointModeAuto)
		v2RevocationRaw := []byte(fmt.Sprintf(`{"scope":%q,"version":2,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"routeFingerprint":%q}`, scope, wantRouteFP))

		// Part A1: direct storeAntigravityModelEnumsWithResult with v2 revocation injected
		// strictly between v1's KVGet and v1's KVCompareAndSwap.
		baseDirect := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: auth.Clone()},
				full:    map[string]*coreauth.Auth{id: auth.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		var injectedDirect atomic.Bool
		directAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: baseDirect,
			onKVCAS: func(_ context.Context, key string, _ []byte, _ bool, _ []byte, _ time.Duration, base func() (bool, error)) (bool, error) {
				if injectedDirect.CompareAndSwap(false, true) {
					baseDirect.kvMu.Lock()
					baseDirect.key = key
					baseDirect.raw = append([]byte(nil), v2RevocationRaw...)
					baseDirect.kvMu.Unlock()
				}
				return base()
			},
		}
		rtDirect := &Runtime{cfg: cfg, clusterAdapter: directAdapter}
		directRes := rtDirect.storeAntigravityModelEnumsWithResult(t.Context(), id, scope, &antigravityModelEnumPublication{
			version:               1,
			models:                map[string]string{"gemini-3-flash": "MODEL_GEMINI_3_FLASH"},
			aicodeUserTier:        "g1-ultra-tier",
			aicodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
			aicodeFlagsLoaded:     true,
			routeFingerprint:      wantRouteFP,
		})
		if !directRes.completed || !directRes.superseded || directRes.winningVersion != 2 || !directRes.hasWinningSnapshot || !directRes.winningMeta.isEmpty() {
			t.Fatalf("CAS conflict v1 publish result = %+v, want completed=true superseded=true winningVersion=2 empty winningMeta", directRes)
		}
		if baseDirect.writes != 0 {
			t.Fatalf("v1 publish unexpectedly succeeded on CAS over injected v2 revocation: writes=%d", baseDirect.writes)
		}

		// Part A2: full refresh path (fetch + publish + persistence) with v2 revocation
		// injected between v1's KVGet and v1's KVCompareAndSwap -> returns stripped hints
		// and performs 0 stale credential writes.
		baseEndToEnd := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: auth.Clone()},
				full:    map[string]*coreauth.Auth{id: auth.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		var injectedE2E atomic.Bool
		e2eAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: baseEndToEnd,
			onKVCAS: func(_ context.Context, key string, _ []byte, _ bool, _ []byte, _ time.Duration, base func() (bool, error)) (bool, error) {
				if injectedE2E.CompareAndSwap(false, true) {
					baseEndToEnd.kvMu.Lock()
					baseEndToEnd.key = key
					baseEndToEnd.raw = append([]byte(nil), v2RevocationRaw...)
					baseEndToEnd.kvMu.Unlock()
				}
				return base()
			},
		}
		rtE2E := &Runtime{cfg: cfg, clusterAdapter: e2eAdapter}
		t.Cleanup(func() {
			rtE2E.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})

		probeKey, probeHints := rtE2E.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if probeHints.hasAICodeMetadata() {
			t.Fatalf("v1 fetch returned revoked AICode hints after CAS conflict with v2 revocation: %+v", probeHints)
		}
		rtE2E.queueAntigravityHintPersistence(t.Context(), auth, probeKey, v1internalSrv.URL, probeHints)
		rtE2E.WaitAntigravityProbes()
		if baseEndToEnd.mutates != 0 {
			t.Fatalf("v1 performed %d credential writes after CAS conflict with v2 revocation, want 0", baseEndToEnd.mutates)
		}
		if flags, loaded := rtE2E.LookupAntigravityAICodeFlags(t.Context(), auth); loaded || len(flags) > 0 {
			t.Fatalf("LookupAntigravityAICodeFlags after v2 CAS conflict = (%v, %v), want (nil, false)", flags, loaded)
		}
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(auth, "", resolveAntigravityModelUserAgent(auth), config.AntigravityAICodeEndpointModeAuto)
		if prior, okPrior := rtE2E.lookupVerifiedPriorAICodeMetadata(t.Context(), auth, probeKey, routeFP, wantRouteFP); okPrior || !prior.isEmpty() {
			t.Fatalf("lookupVerifiedPriorAICodeMetadata after v2 CAS conflict = (%+v, %v), want empty/false", prior, okPrior)
		}
		antigravityCapabilityMu.RLock()
		e2eEntry := antigravityCapabilityCache[probeKey]
		antigravityCapabilityMu.RUnlock()
		if !e2eEntry.aicodeMetadataRevoked || !e2eEntry.revokedFromKV || e2eEntry.revokedKVVersion != 2 || e2eEntry.pendingEnum != nil {
			t.Fatalf("cache entry did not reconcile v2 CAS revocation: revoked=%v fromKV=%v kvVer=%d pendingEnum=%v",
				e2eEntry.aicodeMetadataRevoked, e2eEntry.revokedFromKV, e2eEntry.revokedKVVersion, e2eEntry.pendingEnum)
		}

		// Part B: lower-version (v1) commits between v2's KVGet and v2's KVCompareAndSwap ->
		// v2 re-reads KV, sees 1 < 2, retries CAS, and succeeds.
		baseRetry := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
		}
		var injectedLower atomic.Bool
		retryAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: baseRetry,
			onKVCAS: func(_ context.Context, key string, _ []byte, _ bool, _ []byte, _ time.Duration, base func() (bool, error)) (bool, error) {
				if injectedLower.CompareAndSwap(false, true) {
					baseRetry.kvMu.Lock()
					baseRetry.key = key
					baseRetry.raw = []byte(fmt.Sprintf(`{"scope":%q,"version":1,"models":{"gemini-3-flash":"MODEL_OLD"}}`, scope))
					baseRetry.kvMu.Unlock()
				}
				return base()
			},
		}
		rtRetry := &Runtime{cfg: cfg, clusterAdapter: retryAdapter}
		retryRes := rtRetry.storeAntigravityModelEnumsWithResult(t.Context(), id, scope, &antigravityModelEnumPublication{
			version:               2,
			models:                map[string]string{"gemini-3-flash": "MODEL_NEW"},
			aicodeUserTier:        "g1-ultra-tier",
			aicodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
			aicodeFlagsLoaded:     true,
			routeFingerprint:      wantRouteFP,
		})
		if !retryRes.completed || retryRes.superseded {
			t.Fatalf("v2 CAS retry over lower v1 returned %+v, want completed=true superseded=false", retryRes)
		}
		if baseRetry.writes != 1 || ojson.GetBytes(baseRetry.raw, "version").Int() != 2 || ojson.GetBytes(baseRetry.raw, "models.gemini-3-flash").String() != "MODEL_NEW" {
			t.Fatalf("v2 CAS retry did not commit v2 snapshot: writes=%d raw=%s", baseRetry.writes, baseRetry.raw)
		}

		// Part C: transient KV failure (!completed && !superseded) must NOT persist
		// unconfirmed AICode hints or treat them as finalized, and must finalize on recovery.
		resetAntigravityCapabilityCache()
		baseTransient := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: auth.Clone()},
				full:    map[string]*coreauth.Auth{id: auth.Clone()},
			},
			kvStore:   &runtimeKVTestAdapter{},
			failWrite: true,
		}
		rtTransient, errTransient := NewRuntime(cfg)
		if errTransient != nil {
			t.Fatal(errTransient)
		}
		rtTransient.SetClusterAdapter(baseTransient)
		t.Cleanup(func() {
			rtTransient.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})

		rtTransient.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), auth.Clone())
		rtTransient.WaitAntigravityProbes()
		if baseTransient.mutates != 0 {
			t.Fatalf("transient KV failure persisted unconfirmed AICode hints: mutates=%d", baseTransient.mutates)
		}
		if flags, loaded := rtTransient.LookupAntigravityAICodeFlags(t.Context(), auth); loaded || len(flags) > 0 {
			t.Fatalf("transient KV failure exposed unconfirmed AICode flags: (%v, %v)", flags, loaded)
		}
		transientKey := rtTransient.antigravityCapabilityKey(auth)
		if prior, okPrior := rtTransient.lookupVerifiedPriorAICodeMetadata(t.Context(), auth, transientKey, routeFP, wantRouteFP); okPrior || !prior.isEmpty() {
			t.Fatalf("transient KV failure exposed unconfirmed prior AICode metadata: (%+v, %v)", prior, okPrior)
		}
		_, retryFailHints := rtTransient.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if retryFailHints.hasAICodeMetadata() {
			t.Fatalf("cached fetch during transient KV failure returned unconfirmed AICode metadata: %+v", retryFailHints)
		}

		// Once KV recovers, next scan confirms KV publication and persists AICode hints.
		baseTransient.kvMu.Lock()
		baseTransient.failWrite = false
		baseTransient.kvMu.Unlock()
		rtTransient.refreshAntigravityModels(t.Context())
		rtTransient.WaitAntigravityProbes()
		if baseTransient.key != kvKey || !ojson.GetBytes(baseTransient.raw, "aicodeFlagsLoaded").Bool() {
			t.Fatalf("KV recovery scan did not publish confirmed snapshot: key=%q raw=%s", baseTransient.key, baseTransient.raw)
		}
		if baseTransient.mutates != 1 {
			t.Fatalf("KV recovery did not persist confirmed AICode hints: mutates=%d, want 1", baseTransient.mutates)
		}
		if flags, loaded := rtTransient.LookupAntigravityAICodeFlags(t.Context(), auth); !loaded || !flags[antigravityAICodeFlagUseJetskiEndpoint] {
			t.Fatalf("LookupAntigravityAICodeFlags after KV recovery = (%v, %v), want jetski=true loaded=true", flags, loaded)
		}
	})

	t.Run("Finding 2 (Round 4 Final): adopting newer valid v3 KV snapshot invalidates queued cold-start v2 strip persistence", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 16, 30, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32 // 0 = v1, 1 = revoke v2, 2 = upstream 503, 3 = healthy v3
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r4-final-f2","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 1 || phase.Load() == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch phase.Load() {
			case 1:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				if phase.Load() == 3 {
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":false},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				if phase.Load() == 3 {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-fresh-v3-tier"}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-old-v1-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-r4-final-queued-strip-vs-v3"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-broad",
				"refresh_token": "ref-r4-final-f2",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		baseAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rtSeed, errSeed := NewRuntime(cfg)
		if errSeed != nil {
			t.Fatal(errSeed)
		}
		rtSeed.SetClusterAdapter(baseAdapter)
		t.Cleanup(func() {
			rtSeed.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})

		// Seed v1 persisted hints -> staleCopy.
		rtSeed.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rtSeed.WaitAntigravityProbes()
		staleCopy, errStale := baseAdapter.GetFullAuth(t.Context(), id)
		if errStale != nil || staleCopy == nil {
			t.Fatalf("GetFullAuth v1 failed: %v", errStale)
		}
		staleCopy = staleCopy.Clone()

		// Revoke to v2 in KV.
		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, _ = rtSeed.fetchAntigravityModelCapabilityHints(t.Context(), staleCopy)
		rtSeed.WaitAntigravityProbes()
		v2Key := baseAdapter.key
		v2Raw := append([]byte(nil), baseAdapter.raw...)
		if ojson.GetBytes(v2Raw, "version").Int() != 2 {
			t.Fatalf("expected v2 revocation in KV, got: %s", v2Raw)
		}

		// Produce healthy v3 KV snapshot and v3 persisted auth via Node 2 (isolated cache).
		phase.Store(3)
		resetAntigravityCapabilityCache()
		node2Adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		node2Adapter.version.Store(2)
		node2Adapter.key = v2Key
		node2Adapter.raw = append([]byte(nil), v2Raw...)
		node2, errNode2 := NewRuntime(cfg)
		if errNode2 != nil {
			t.Fatal(errNode2)
		}
		node2.SetClusterAdapter(node2Adapter)
		t.Cleanup(func() { node2.WaitAntigravityProbes() })
		node2.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), staleCopy.Clone())
		node2.WaitAntigravityProbes()
		healthyV3Auth, errV3 := node2Adapter.GetFullAuth(t.Context(), id)
		if errV3 != nil || healthyV3Auth == nil {
			t.Fatalf("GetFullAuth v3 failed: %v", errV3)
		}
		healthyV3Auth = healthyV3Auth.Clone()
		v3Raw := append([]byte(nil), node2Adapter.raw...)
		if ojson.GetBytes(v3Raw, "version").Int() != 3 || ojson.GetBytes(v3Raw, "aicodeUserTier").String() != "g1-fresh-v3-tier" {
			t.Fatalf("expected healthy v3 KV snapshot, got: %s", v3Raw)
		}
		if parsedV3, okV3 := parsePersistedAntigravityCapabilityHints(healthyV3Auth.Metadata, antigravityProjectID(healthyV3Auth), v1internalSrv.URL); !okV3 || !parsedV3.AICodeFlagsLoaded || parsedV3.AICodeUserTier != "g1-fresh-v3-tier" {
			t.Fatalf("expected healthy v3 persisted auth, got ok=%v hints=%+v", okV3, parsedV3)
		}

		// Subcase A: Node 1 cold-starts against v2 revocation and queues a v2 strip worker
		// paused on entry to MutateAuthState -> healthy v3 is published to KV + storage and
		// adopted by Node 1 -> unblock the queued v2 worker -> storage MUST retain healthy v3!
		phase.Store(2)
		resetAntigravityCapabilityCache()
		registry.GetGlobalRegistry().UnregisterClient(id)
		stripEntered := make(chan struct{})
		releaseStrip := make(chan struct{})
		var stripEnteredOnce sync.Once
		var releaseStripOnce sync.Once
		unblockStrip := func() {
			releaseStripOnce.Do(func() { close(releaseStrip) })
		}
		t.Cleanup(unblockStrip)

		subABase := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     v2Key,
			raw:     append([]byte(nil), v2Raw...),
		}
		subABase.version.Store(2)
		var pausedOnce atomic.Bool
		subAAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: subABase,
			onMutateState: func(ctx context.Context, authID string, mutate func(*coreauth.Auth) coreauth.StateMutation, base func() (*coreauth.Auth, error)) (*coreauth.Auth, error) {
				if pausedOnce.CompareAndSwap(false, true) {
					stripEnteredOnce.Do(func() { close(stripEntered) })
					select {
					case <-releaseStrip:
					case <-ctx.Done():
					}
				}
				return base()
			},
		}
		node1A := &Runtime{cfg: cfg, clusterAdapter: subAAdapter}
		t.Cleanup(func() {
			unblockStrip()
			node1A.WaitAntigravityProbes()
		})

		coldHints, _ := node1A.cachedAntigravityHintsWithStatus(t.Context(), staleCopy)
		if coldHints.ModelIDs == nil || len(coldHints.ModelIDs) != 0 || coldHints.hasAICodeMetadata() {
			t.Fatalf("cold-start adopted a revoked catalog: %+v", coldHints)
		}
		select {
		case <-stripEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("cold-start catalog denial did not queue a credential revocation")
		}

		node1Key := node1A.antigravityCapabilityKey(staleCopy)
		antigravityCapabilityMu.RLock()
		beforeAdopt := antigravityCapabilityCache[node1Key]
		antigravityCapabilityMu.RUnlock()
		if !beforeAdopt.aicodeMetadataRevoked || beforeAdopt.revokedKVVersion != 2 {
			t.Fatalf("Node 1 cold-start entry did not hydrate v2 revocation: %+v", beforeAdopt)
		}

		// Publish healthy v3 to KV and credential storage, then adopt v3 on Node 1.
		subABase.kvMu.Lock()
		subABase.raw = append([]byte(nil), v3Raw...)
		subABase.kvMu.Unlock()
		subABase.mu.Lock()
		subABase.full[id] = healthyV3Auth.Clone()
		subABase.minimal[id] = healthyV3Auth.Clone()
		subABase.mu.Unlock()

		flagsV3, loadedV3 := node1A.LookupAntigravityAICodeFlags(t.Context(), staleCopy)
		if !loadedV3 || !flagsV3[antigravityAICodeFlagUsePreprodEndpoint] {
			t.Fatalf("Node 1 did not adopt healthy v3 flags from KV: (%v, %v)", flagsV3, loadedV3)
		}
		antigravityCapabilityMu.RLock()
		afterAdopt := antigravityCapabilityCache[node1Key]
		antigravityCapabilityMu.RUnlock()
		if afterAdopt.aicodeMetadataRevoked || afterAdopt.hints.revision <= beforeAdopt.hints.revision || afterAdopt.persistedRevision != afterAdopt.hints.revision || afterAdopt.kvVersion != 3 {
			t.Fatalf("Node 1 adopting v3 did not advance revision/persistedRevision or clear revoked state: beforeRev=%d afterRev=%d persistedRev=%d revoked=%v kvVer=%d",
				beforeAdopt.hints.revision, afterAdopt.hints.revision, afterAdopt.persistedRevision, afterAdopt.aicodeMetadataRevoked, afterAdopt.kvVersion)
		}

		// Release the queued v2 strip worker and verify healthy v3 in storage was NOT overwritten.
		unblockStrip()
		node1A.WaitAntigravityProbes()
		if subABase.mutates != 0 {
			t.Fatalf("obsolete queued v2 strip worker mutated storage after v3 adoption: mutates=%d", subABase.mutates)
		}
		storedAfterA, errStoredA := subABase.GetFullAuth(t.Context(), id)
		if errStoredA != nil || storedAfterA == nil {
			t.Fatalf("GetFullAuth after Subcase A failed: %v", errStoredA)
		}
		parsedAfterA, okParsedA := parsePersistedAntigravityCapabilityHints(storedAfterA.Metadata, antigravityProjectID(storedAfterA), v1internalSrv.URL)
		if !okParsedA || !parsedAfterA.AICodeFlagsLoaded || parsedAfterA.AICodeUserTier != "g1-fresh-v3-tier" || !parsedAfterA.AICodeExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] {
			t.Fatalf("healthy v3 credential in storage was overwritten by queued v2 strip: ok=%v hints=%+v", okParsedA, parsedAfterA)
		}

		// Subcase B: healthy v3 is published to KV + storage AFTER cold-start queued v2 strip
		// and BEFORE Node 1 calls LookupAntigravityAICodeFlags -> persistence worker's KV check
		// MUST detect v3, adopt it, and refuse to overwrite healthy v3 in storage.
		resetAntigravityCapabilityCache()
		subBBase := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     v2Key,
			raw:     append([]byte(nil), v2Raw...),
		}
		var kvGetCount atomic.Int32
		subBAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: subBBase,
			onKVGet: func(_ context.Context, _ string, base func() ([]byte, bool, error)) ([]byte, bool, error) {
				// 1st KVGet is cold-start hydration (sees v2 revocation);
				// 2nd KVGet is persistence worker pre-commit check (sees newly published healthy v3).
				if kvGetCount.Add(1) == 2 {
					subBBase.kvMu.Lock()
					subBBase.raw = append([]byte(nil), v3Raw...)
					subBBase.kvMu.Unlock()
					subBBase.mu.Lock()
					subBBase.full[id] = healthyV3Auth.Clone()
					subBBase.minimal[id] = healthyV3Auth.Clone()
					subBBase.mu.Unlock()
				}
				return base()
			},
		}
		node1B := &Runtime{cfg: cfg, clusterAdapter: subBAdapter}
		t.Cleanup(func() { node1B.WaitAntigravityProbes() })

		_, _ = node1B.cachedAntigravityHintsWithStatus(t.Context(), staleCopy)
		node1B.WaitAntigravityProbes()
		if subBBase.mutates != 0 {
			t.Fatalf("persistence worker overwrote healthy v3 without local adoption: mutates=%d", subBBase.mutates)
		}
		storedAfterB, errStoredB := subBBase.GetFullAuth(t.Context(), id)
		if errStoredB != nil || storedAfterB == nil {
			t.Fatalf("GetFullAuth after Subcase B failed: %v", errStoredB)
		}
		parsedAfterB, okParsedB := parsePersistedAntigravityCapabilityHints(storedAfterB.Metadata, antigravityProjectID(storedAfterB), v1internalSrv.URL)
		if !okParsedB || !parsedAfterB.AICodeFlagsLoaded || parsedAfterB.AICodeUserTier != "g1-fresh-v3-tier" {
			t.Fatalf("healthy v3 credential in storage was overwritten in Subcase B: ok=%v hints=%+v", okParsedB, parsedAfterB)
		}
	})

	t.Run("Finding 3 (Round 4 Final): reading newer v4 KV revocation clears recovered v3 memory cache and prevents resurrection after KV expiry", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32 // 0 = v1, 1 = revoke, 2 = upstream 503, 3 = healthy v3
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r4-final-f3","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 1 || phase.Load() == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch phase.Load() {
			case 1:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				if phase.Load() == 3 {
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				if phase.Load() == 3 {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-fresh-v3-tier"}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-old-v1-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-r4-final-v4-revocation-sync"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-broad",
				"refresh_token": "ref-r4-final-f3",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		seedAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rtSeed, errSeed := NewRuntime(cfg)
		if errSeed != nil {
			t.Fatal(errSeed)
		}
		rtSeed.SetClusterAdapter(seedAdapter)
		t.Cleanup(func() {
			rtSeed.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})

		// Prepare snapshots: v1 persisted auth, v2 stripped KV, v3 healthy KV, v4 stripped KV.
		rtSeed.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rtSeed.WaitAntigravityProbes()
		staleCopy, errStale := seedAdapter.GetFullAuth(t.Context(), id)
		if errStale != nil || staleCopy == nil {
			t.Fatalf("GetFullAuth failed: %v", errStale)
		}
		staleCopy = staleCopy.Clone()

		scope := antigravityModelEnumScopeForMode(staleCopy, config.AntigravityAICodeEndpointModeAuto)
		kvKey := antigravityModelEnumKVKey(id, scope)
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(staleCopy, "", resolveAntigravityModelUserAgent(staleCopy), config.AntigravityAICodeEndpointModeAuto)
		snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(staleCopy, config.AntigravityAICodeEndpointModeAuto)

		v2StrippedRaw := []byte(fmt.Sprintf(`{"scope":%q,"version":2,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"routeFingerprint":%q}`, scope, snapshotRouteFP))
		v3HealthyRaw := []byte(fmt.Sprintf(`{"scope":%q,"version":3,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"aicodeUserTier":"g1-fresh-v3-tier","aicodeExperimentFlags":{"use-aicode-jetski-endpoint":true,"use-aicode-preprod-endpoint":true},"aicodeFlagsLoaded":true,"routeFingerprint":%q}`, scope, snapshotRouteFP))
		v4StrippedRaw := []byte(fmt.Sprintf(`{"scope":%q,"version":4,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"routeFingerprint":%q}`, scope, snapshotRouteFP))

		for _, readerName := range []string{"LookupAntigravityAICodeFlags", "lookupVerifiedPriorAICodeMetadata"} {
			t.Run("via_"+readerName, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				registry.GetGlobalRegistry().UnregisterClient(id)

				adapter := &antigravityEnumTestAdapter{
					fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
						minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
						full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
					},
					kvStore: &runtimeKVTestAdapter{},
					key:     kvKey,
					raw:     append([]byte(nil), v2StrippedRaw...),
				}
				node1 := &Runtime{cfg: cfg, clusterAdapter: adapter}
				t.Cleanup(func() {
					node1.WaitAntigravityProbes()
					registry.GetGlobalRegistry().UnregisterClient(id)
				})

				// 1. Cold-start hydrates v2 revocation.
				_, _ = node1.cachedAntigravityHintsWithStatus(t.Context(), staleCopy)
				node1.WaitAntigravityProbes()
				node1Key := node1.antigravityCapabilityKey(staleCopy)

				// 2. Recover to healthy v3 in memory from KV.
				adapter.kvMu.Lock()
				adapter.raw = append([]byte(nil), v3HealthyRaw...)
				adapter.kvMu.Unlock()
				if flags3, loaded3 := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); !loaded3 || !flags3[antigravityAICodeFlagUsePreprodEndpoint] {
					t.Fatalf("Node 1 did not recover to v3: (%v, %v)", flags3, loaded3)
				}
				antigravityCapabilityMu.RLock()
				entryV3 := antigravityCapabilityCache[node1Key]
				antigravityCapabilityMu.RUnlock()
				if entryV3.aicodeMetadataRevoked || !entryV3.hints.AICodeFlagsLoaded || entryV3.hints.AICodeUserTier != "g1-fresh-v3-tier" || entryV3.kvVersion != 3 {
					t.Fatalf("Node 1 cache did not hold recovered v3 state: revoked=%v kvVer=%d hints=%+v",
						entryV3.aicodeMetadataRevoked, entryV3.kvVersion, entryV3.hints)
				}

				// 3. Publish higher-version v4 revocation to KV and read it via readerName.
				adapter.kvMu.Lock()
				adapter.raw = append([]byte(nil), v4StrippedRaw...)
				adapter.kvMu.Unlock()
				// Also simulate credential storage holding stale v3 hints so persistence stripping is verified too.
				adapter.mu.Lock()
				adapter.full[id] = staleCopy.Clone()
				adapter.minimal[id] = staleCopy.Clone()
				adapter.mu.Unlock()

				if readerName == "LookupAntigravityAICodeFlags" {
					if flags4, loaded4 := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); loaded4 || len(flags4) > 0 {
						t.Fatalf("LookupAntigravityAICodeFlags under v4 revocation = (%v, %v), want (nil, false)", flags4, loaded4)
					}
				} else {
					if prior4, okPrior4 := node1.lookupVerifiedPriorAICodeMetadata(t.Context(), staleCopy, node1Key, routeFP, snapshotRouteFP); okPrior4 || !prior4.isEmpty() {
						t.Fatalf("lookupVerifiedPriorAICodeMetadata under v4 revocation = (%+v, %v), want empty/false", prior4, okPrior4)
					}
				}
				node1.WaitAntigravityProbes()

				// Cache MUST have cleared v3 AICode fields and recorded revokedKVVersion=4.
				antigravityCapabilityMu.RLock()
				entryV4 := antigravityCapabilityCache[node1Key]
				antigravityCapabilityMu.RUnlock()
				if !entryV4.aicodeMetadataRevoked || !entryV4.revokedFromKV || entryV4.revokedKVVersion != 4 || entryV4.kvVersion != 4 || entryV4.hints.hasAICodeMetadata() {
					t.Fatalf("cache did not sync v4 revocation: revoked=%v fromKV=%v revokedVer=%d kvVer=%d hints=%+v",
						entryV4.aicodeMetadataRevoked, entryV4.revokedFromKV, entryV4.revokedKVVersion, entryV4.kvVersion, entryV4.hints)
				}
				storedAfterV4, errStoredV4 := adapter.GetFullAuth(t.Context(), id)
				if errStoredV4 != nil || storedAfterV4 == nil {
					t.Fatalf("GetFullAuth after v4 sync failed: %v", errStoredV4)
				}
				if parsedV4, okParsedV4 := parsePersistedAntigravityCapabilityHints(storedAfterV4.Metadata, antigravityProjectID(storedAfterV4), v1internalSrv.URL); !okParsedV4 || parsedV4.hasAICodeMetadata() {
					t.Fatalf("v4 revocation sync did not strip persisted AICode hints: ok=%v hints=%+v", okParsedV4, parsedV4)
				}

				// 4. Delete/expire KV: NEITHER lookup entrypoint may resurrect v3 flags or tier!
				adapter.kvMu.Lock()
				adapter.key = ""
				adapter.raw = nil
				adapter.kvMu.Unlock()

				if flagsExpired, loadedExpired := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); loadedExpired || len(flagsExpired) > 0 {
					t.Fatalf("LookupAntigravityAICodeFlags resurrected v3 after KV expiry: (%v, %v)", flagsExpired, loadedExpired)
				}
				if priorExpired, okPriorExpired := node1.lookupVerifiedPriorAICodeMetadata(t.Context(), staleCopy, node1Key, routeFP, snapshotRouteFP); okPriorExpired || !priorExpired.isEmpty() {
					t.Fatalf("lookupVerifiedPriorAICodeMetadata resurrected v3 after KV expiry: ok=%v meta=%+v", okPriorExpired, priorExpired)
				}
			})
		}
	})

	t.Run("Finding 4 (Round 4 Final): two local callers racing on the same pendingEnum both receive reconciled stripped hints", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 17, 30, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		const id = "ag-r4-final-concurrent-pending-enum"
		auth := &coreauth.Auth{
			ID:        id,
			Provider:  "antigravity",
			Status:    coreauth.StatusActive,
			CreatedAt: now,
			Metadata: map[string]any{
				"access_token":  "tok-race-pending",
				"refresh_token": "ref-r4-final-f4",
				"base_url":      "https://daily-cloudcode-pa.googleapis.com",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		scope := antigravityModelEnumScopeForMode(auth, config.AntigravityAICodeEndpointModeAuto)
		kvKey := antigravityModelEnumKVKey(id, scope)
		wantRouteFP := antigravitySnapshotRouteFingerprintForMode(auth, config.AntigravityAICodeEndpointModeAuto)
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(auth, "", resolveAntigravityModelUserAgent(auth), config.AntigravityAICodeEndpointModeAuto)
		grantFP := antigravityAuthGrantFingerprint(auth)
		v2RevocationRaw := []byte(fmt.Sprintf(`{"scope":%q,"version":2,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"routeFingerprint":%q}`, scope, wantRouteFP))

		caller1InKVGet := make(chan struct{})
		releaseCaller1 := make(chan struct{})
		var caller1Once sync.Once
		var releaseCaller1Once sync.Once
		unblockCaller1 := func() {
			releaseCaller1Once.Do(func() { close(releaseCaller1) })
		}
		t.Cleanup(unblockCaller1)

		baseAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: auth.Clone()},
				full:    map[string]*coreauth.Auth{id: auth.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     kvKey,
			raw:     append([]byte(nil), v2RevocationRaw...),
		}
		var getCalls atomic.Int32
		hookAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: baseAdapter,
			onKVGet: func(ctx context.Context, _ string, base func() ([]byte, bool, error)) ([]byte, bool, error) {
				if getCalls.Add(1) == 1 {
					caller1Once.Do(func() { close(caller1InKVGet) })
					select {
					case <-releaseCaller1:
					case <-ctx.Done():
					}
				}
				return base()
			},
		}
		rt := &Runtime{cfg: cfg, clusterAdapter: hookAdapter}
		cacheKey := rt.antigravityCapabilityKey(auth)

		// Seed a fresh cache entry carrying stale v1 healthy AICode flags and a shared pendingEnum.
		pending := &antigravityModelEnumPublication{
			version:               1,
			models:                map[string]string{"gemini-3-flash": "MODEL_GEMINI_3_FLASH"},
			aicodeUserTier:        "g1-ultra-tier",
			aicodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
			aicodeFlagsLoaded:     true,
			routeFingerprint:      wantRouteFP,
		}
		rev := antigravityProbeSequence.Add(1)
		antigravityCapabilityMu.Lock()
		antigravityCapabilityCache[cacheKey] = antigravityCapabilityCacheEntry{
			hints: antigravityModelCapabilityHints{
				ModelIDs:              map[string]struct{}{"gemini-3-flash": {}},
				modelEnumScope:        scope,
				revision:              rev,
				routeFingerprint:      routeFP,
				grantFingerprint:      grantFP,
				AICodeUserTier:        "g1-ultra-tier",
				AICodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
				AICodeFlagsLoaded:     true,
			},
			expiresAt:                now.Add(antigravityCapabilityCacheTTL),
			lastUsed:                 now,
			snapshotRouteFingerprint: wantRouteFP,
			pendingEnum:              pending,
		}
		antigravityCapabilityMu.Unlock()

		// Caller 1 begins reconciling pending and pauses inside KVGet.
		var caller1Hints antigravityModelCapabilityHints
		caller1Done := make(chan struct{})
		go func() {
			defer close(caller1Done)
			_, caller1Hints = rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		}()
		t.Cleanup(func() {
			unblockCaller1()
			<-caller1Done
		})
		<-caller1InKVGet

		// Caller 2 races on the EXACT same pendingEnum, adopts v2 revocation first, and clears pendingEnum.
		_, caller2Hints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if caller2Hints.hasAICodeMetadata() {
			t.Fatalf("Caller 2 did not receive reconciled stripped hints: %+v", caller2Hints)
		}
		antigravityCapabilityMu.RLock()
		afterCaller2 := antigravityCapabilityCache[cacheKey]
		antigravityCapabilityMu.RUnlock()
		if afterCaller2.pendingEnum != nil || !afterCaller2.aicodeMetadataRevoked || afterCaller2.revokedKVVersion != 2 {
			t.Fatalf("Caller 2 did not finish reconciling pendingEnum: pendingEnum=%v revoked=%v kvVer=%d",
				afterCaller2.pendingEnum, afterCaller2.aicodeMetadataRevoked, afterCaller2.revokedKVVersion)
		}

		// Release Caller 1: it observes current.pendingEnum != pending and MUST STILL return
		// the reconciled stripped hints (not its own stale v1 flags!).
		unblockCaller1()
		<-caller1Done
		if caller1Hints.hasAICodeMetadata() || caller1Hints.AICodeFlagsLoaded || caller1Hints.AICodeUserTier != "" || len(caller1Hints.AICodeExperimentFlags) > 0 {
			t.Fatalf("Caller 1 returned stale v1 AICode hints after Caller 2 reconciled pendingEnum: %+v", caller1Hints)
		}
		if _, okModel := caller1Hints.ModelIDs["gemini-3-flash"]; !okModel {
			t.Fatalf("Caller 1 lost v1internal model IDs on concurrent reconcile: %+v", caller1Hints)
		}
	})

	t.Run("Finding 1 (Round 5 Final): atomic MutateAuthState guard blocks queued v2 revocation write-back when healthy v3 lands after KV pre-check", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32 // 0 = v1, 1 = revoke v2, 2 = upstream 503, 3 = healthy v3
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r5-final-f1","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 1 || phase.Load() == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch phase.Load() {
			case 1:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				if phase.Load() == 3 {
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":false},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				if phase.Load() == 3 {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-fresh-v3-tier"}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-old-v1-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-r5-final-atomic-mutate-guard"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-broad",
				"refresh_token": "ref-r5-final-f1",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		seedAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rtSeed, errSeed := NewRuntime(cfg)
		if errSeed != nil {
			t.Fatal(errSeed)
		}
		rtSeed.SetClusterAdapter(seedAdapter)
		t.Cleanup(func() {
			rtSeed.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})

		// Seed v1 persisted hints -> staleCopy.
		rtSeed.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rtSeed.WaitAntigravityProbes()
		staleCopy, errStale := seedAdapter.GetFullAuth(t.Context(), id)
		if errStale != nil || staleCopy == nil {
			t.Fatalf("GetFullAuth v1 failed: %v", errStale)
		}
		staleCopy = staleCopy.Clone()
		if parsedV1, okV1 := parsePersistedAntigravityCapabilityHints(staleCopy.Metadata, antigravityProjectID(staleCopy), v1internalSrv.URL); !okV1 || !parsedV1.AICodeFlagsLoaded || parsedV1.aicodeKVVersion != 1 {
			t.Fatalf("expected persisted v1 auth with aicodeKVVersion=1, got ok=%v hints=%+v", okV1, parsedV1)
		}

		// Revoke to v2 in KV.
		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, _ = rtSeed.fetchAntigravityModelCapabilityHints(t.Context(), staleCopy)
		rtSeed.WaitAntigravityProbes()
		v2Key := seedAdapter.key
		v2Raw := append([]byte(nil), seedAdapter.raw...)
		if ojson.GetBytes(v2Raw, "version").Int() != 2 {
			t.Fatalf("expected v2 revocation in KV, got: %s", v2Raw)
		}

		// Node 2 produces healthy v3 KV snapshot and healthy v3 persisted auth (aicode_kv_version=3).
		phase.Store(3)
		resetAntigravityCapabilityCache()
		node2Adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     v2Key,
			raw:     append([]byte(nil), v2Raw...),
		}
		node2Adapter.version.Store(2)
		node2, errNode2 := NewRuntime(cfg)
		if errNode2 != nil {
			t.Fatal(errNode2)
		}
		node2.SetClusterAdapter(node2Adapter)
		t.Cleanup(func() { node2.WaitAntigravityProbes() })
		node2.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), staleCopy.Clone())
		node2.WaitAntigravityProbes()
		healthyV3Auth, errV3 := node2Adapter.GetFullAuth(t.Context(), id)
		if errV3 != nil || healthyV3Auth == nil {
			t.Fatalf("GetFullAuth v3 failed: %v", errV3)
		}
		healthyV3Auth = healthyV3Auth.Clone()
		if parsedV3, okV3 := parsePersistedAntigravityCapabilityHints(healthyV3Auth.Metadata, antigravityProjectID(healthyV3Auth), v1internalSrv.URL); !okV3 || !parsedV3.AICodeFlagsLoaded || parsedV3.AICodeUserTier != "g1-fresh-v3-tier" || parsedV3.aicodeKVVersion != 3 {
			t.Fatalf("expected persisted healthy v3 auth with aicodeKVVersion=3, got ok=%v hints=%+v", okV3, parsedV3)
		}

		// Subcase A: healthy v3 (with aicode_kv_version=3) is committed to credential storage
		// AFTER Node 1's persistence worker passes its KV pre-check (seeing v2) and RIGHT BEFORE
		// MutateAuthState executes -> atomic guard MUST abort and preserve healthy v3 intact.
		phase.Store(2)
		resetAntigravityCapabilityCache()
		registry.GetGlobalRegistry().UnregisterClient(id)
		subABase := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     v2Key,
			raw:     append([]byte(nil), v2Raw...),
		}
		var mutateHookCallsA atomic.Int32
		subAAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: subABase,
			onMutateState: func(_ context.Context, _ string, _ func(*coreauth.Auth) coreauth.StateMutation, base func() (*coreauth.Auth, error)) (*coreauth.Auth, error) {
				if mutateHookCallsA.Add(1) == 1 {
					// Simulate another node committing healthy v3 right before MutateAuthState locks the row.
					subABase.mu.Lock()
					subABase.full[id] = healthyV3Auth.Clone()
					subABase.minimal[id] = healthyV3Auth.Clone()
					subABase.mu.Unlock()
				}
				return base()
			},
		}
		node1A := &Runtime{cfg: cfg, clusterAdapter: subAAdapter}
		t.Cleanup(func() { node1A.WaitAntigravityProbes() })

		_, _ = node1A.cachedAntigravityHintsWithStatus(t.Context(), staleCopy)
		node1A.WaitAntigravityProbes()
		if mutateHookCallsA.Load() != 1 {
			t.Fatalf("Subcase A expected 1 MutateAuthState attempt, got %d", mutateHookCallsA.Load())
		}
		if subABase.mutates != 0 {
			t.Fatalf("Subcase A queued v2 revocation mutated storage over healthy v3: mutates=%d", subABase.mutates)
		}
		storedA, errStoredA := subABase.GetFullAuth(t.Context(), id)
		if errStoredA != nil || storedA == nil {
			t.Fatalf("GetFullAuth after Subcase A failed: %v", errStoredA)
		}
		parsedA, okParsedA := parsePersistedAntigravityCapabilityHints(storedA.Metadata, antigravityProjectID(storedA), v1internalSrv.URL)
		if !okParsedA || !parsedA.AICodeFlagsLoaded || parsedA.AICodeUserTier != "g1-fresh-v3-tier" || parsedA.aicodeKVVersion != 3 {
			t.Fatalf("Subcase A healthy v3 was corrupted by queued v2 revocation: ok=%v hints=%+v", okParsedA, parsedA)
		}

		// Subcase B: even if another node wrote healthy v3 without aicode_kv_version (legacy writer),
		// the captured expectedPersistedHints snapshot guard inside MutateAuthState MUST still abort.
		legacyV3Auth := healthyV3Auth.Clone()
		if rawHints, okMap := legacyV3Auth.Metadata[antigravityPersistedHintsMetaKey].(map[string]any); okMap {
			copiedMap := maps.Clone(rawHints)
			delete(copiedMap, "aicode_kv_version")
			legacyV3Auth.Metadata[antigravityPersistedHintsMetaKey] = copiedMap
		}
		resetAntigravityCapabilityCache()
		subBBase := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     v2Key,
			raw:     append([]byte(nil), v2Raw...),
		}
		var mutateHookCallsB atomic.Int32
		subBAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: subBBase,
			onMutateState: func(_ context.Context, _ string, _ func(*coreauth.Auth) coreauth.StateMutation, base func() (*coreauth.Auth, error)) (*coreauth.Auth, error) {
				if mutateHookCallsB.Add(1) == 1 {
					subBBase.mu.Lock()
					subBBase.full[id] = legacyV3Auth.Clone()
					subBBase.minimal[id] = legacyV3Auth.Clone()
					subBBase.mu.Unlock()
				}
				return base()
			},
		}
		node1B := &Runtime{cfg: cfg, clusterAdapter: subBAdapter}
		t.Cleanup(func() { node1B.WaitAntigravityProbes() })

		_, _ = node1B.cachedAntigravityHintsWithStatus(t.Context(), staleCopy)
		node1B.WaitAntigravityProbes()
		if mutateHookCallsB.Load() != 1 {
			t.Fatalf("Subcase B expected 1 MutateAuthState attempt, got %d", mutateHookCallsB.Load())
		}
		if subBBase.mutates != 0 {
			t.Fatalf("Subcase B queued v2 revocation mutated storage over legacy healthy v3: mutates=%d", subBBase.mutates)
		}
		storedB, errStoredB := subBBase.GetFullAuth(t.Context(), id)
		if errStoredB != nil || storedB == nil {
			t.Fatalf("GetFullAuth after Subcase B failed: %v", errStoredB)
		}
		parsedB, okParsedB := parsePersistedAntigravityCapabilityHints(storedB.Metadata, antigravityProjectID(storedB), v1internalSrv.URL)
		if !okParsedB || !parsedB.AICodeFlagsLoaded || parsedB.AICodeUserTier != "g1-fresh-v3-tier" {
			t.Fatalf("Subcase B legacy healthy v3 was corrupted by queued v2 revocation: ok=%v hints=%+v", okParsedB, parsedB)
		}

		// Subcase C: non-cluster coreManager.Update fallback path enforces the exact same guard.
		resetAntigravityCapabilityCache()
		rtLocal, errLocal := NewRuntime(cfg)
		if errLocal != nil {
			t.Fatal(errLocal)
		}
		// Simulate JSON-decoded metadata (float64 aicode_kv_version=3) already stored in coreManager.
		jsonV3Auth := healthyV3Auth.Clone()
		rawV3Bytes, errMarshalV3 := moegojson.Marshal(jsonV3Auth.Metadata[antigravityPersistedHintsMetaKey])
		if errMarshalV3 != nil {
			t.Fatalf("marshal v3 hints failed: %v", errMarshalV3)
		}
		var decodedV3Map map[string]any
		if errUnmarshalV3 := moegojson.Unmarshal(rawV3Bytes, &decodedV3Map); errUnmarshalV3 != nil {
			t.Fatalf("unmarshal v3 hints failed: %v", errUnmarshalV3)
		}
		jsonV3Auth.Metadata[antigravityPersistedHintsMetaKey] = decodedV3Map
		if _, errAdd := rtLocal.coreManager.Register(coreauth.WithSkipPersist(t.Context()), jsonV3Auth.Clone()); errAdd != nil {
			t.Fatalf("register local auth failed: %v", errAdd)
		}
		localKey := rtLocal.antigravityCapabilityKey(jsonV3Auth)
		localRev := antigravityProbeSequence.Add(1)
		strippedHints := antigravityModelCapabilityHints{
			ModelIDs:         map[string]struct{}{"gemini-3-flash": {}},
			revision:         localRev,
			modelEnumScope:   antigravityModelEnumScopeForMode(jsonV3Auth, config.AntigravityAICodeEndpointModeAuto),
			routeFingerprint: antigravityCapabilityRouteFingerprintWithAICode(jsonV3Auth, "", resolveAntigravityModelUserAgent(jsonV3Auth), config.AntigravityAICodeEndpointModeAuto),
			grantFingerprint: antigravityAuthGrantFingerprint(jsonV3Auth),
		}
		antigravityCapabilityMu.Lock()
		antigravityCapabilityCache[localKey] = antigravityCapabilityCacheEntry{
			hints:                 strippedHints.clone(),
			expiresAt:             now.Add(antigravityCapabilityCacheTTL),
			lastUsed:              now,
			aicodeMetadataRevoked: true,
			revokedFromKV:         true,
			revokedKVVersion:      2,
			kvVersion:             2,
		}
		antigravityCapabilityMu.Unlock()
		_ = rtLocal.persistAntigravityCapabilityHints(t.Context(), &antigravityHintPersistRequest{
			ctx:                 t.Context(),
			auth:                jsonV3Auth.Clone(),
			routeKey:            localKey,
			endpoint:            v1internalSrv.URL,
			hints:               strippedHints.clone(),
			revocationWriteBack: true,
			revocationKVVersion: 2,
		})
		gotLocal, okLocal := rtLocal.coreManager.GetByID(id)
		if !okLocal || gotLocal == nil {
			t.Fatal("Subcase C failed to load local auth from coreManager")
		}
		parsedC, okParsedC := parsePersistedAntigravityCapabilityHints(gotLocal.Metadata, antigravityProjectID(gotLocal), v1internalSrv.URL)
		if !okParsedC || !parsedC.AICodeFlagsLoaded || parsedC.AICodeUserTier != "g1-fresh-v3-tier" || parsedC.aicodeKVVersion != 3 {
			t.Fatalf("Subcase C coreManager fallback corrupted healthy v3: ok=%v hints=%+v", okParsedC, parsedC)
		}
	})

	t.Run("Finding 2 (Round 5 Final): unconfirmed AICode metadata stays stripped across expired-cache 503 fallback and backoff-period reads", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var failUpstreams atomic.Bool
		var v1internalCalls atomic.Int32
		var aicodeConfigCalls atomic.Int32

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-r5-final-f2","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v1internalCalls.Add(1)
			if failUpstreams.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failUpstreams.Load() {
				if r.URL.Path == antigravityAICodeFetchConfigPath {
					aicodeConfigCalls.Add(1)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch r.URL.Path {
			case antigravityAICodeFetchConfigPath:
				aicodeConfigCalls.Add(1)
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
			case antigravityAICodeFetchLicensesPath:
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-r5-final-unconfirmed-503-backoff"
		auth := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-broad-f2",
				"refresh_token": "ref-r5-final-f2",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: auth.Clone()},
				full:    map[string]*coreauth.Auth{id: auth.Clone()},
			},
			kvStore:   &runtimeKVTestAdapter{},
			failWrite: true,
		}
		rt := &Runtime{cfg: cfg, clusterAdapter: adapter}
		t.Cleanup(func() {
			rt.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})

		// 1. Initial probe succeeds, KV publish fails -> AICode metadata is unconfirmed and stripped.
		cacheKey, initialHints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if initialHints.AICodeFlagsLoaded || initialHints.AICodeUserTier != "" || initialHints.hasAICodeMetadata() {
			t.Fatalf("initial fetch leaked unconfirmed AICode metadata: %+v", initialHints)
		}
		if _, okModel := initialHints.ModelIDs["gemini-3-flash"]; !okModel {
			t.Fatalf("initial fetch lost v1internal model gemini-3-flash: %+v", initialHints)
		}
		antigravityCapabilityMu.RLock()
		entryAfterInit := antigravityCapabilityCache[cacheKey]
		antigravityCapabilityMu.RUnlock()
		if entryAfterInit.pendingEnum == nil || !entryAfterInit.aicodeUnconfirmed {
			t.Fatalf("expected pendingEnum!=nil and aicodeUnconfirmed=true after failed KV publish, got pendingEnum=%v unconfirmed=%v",
				entryAfterInit.pendingEnum != nil, entryAfterInit.aicodeUnconfirmed)
		}

		// 2. Cache expires and both upstreams return 503.
		failUpstreams.Store(true)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, fallback503Hints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if fallback503Hints.AICodeFlagsLoaded || fallback503Hints.AICodeUserTier != "" || fallback503Hints.hasAICodeMetadata() {
			t.Fatalf("expired-cache 503 fallback leaked unconfirmed AICode metadata: %+v", fallback503Hints)
		}
		if _, okModel := fallback503Hints.ModelIDs["gemini-3-flash"]; !okModel {
			t.Fatalf("expired-cache 503 fallback lost v1internal model gemini-3-flash: %+v", fallback503Hints)
		}

		// 3. Subsequent read during backoff MUST NOT call upstream and MUST STILL strip unconfirmed AICode fields.
		v1CallsAfter503 := v1internalCalls.Load()
		aicodeCallsAfter503 := aicodeConfigCalls.Load()
		_, backoffHints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if v1internalCalls.Load() != v1CallsAfter503 || aicodeConfigCalls.Load() != aicodeCallsAfter503 {
			t.Fatalf("expected backoff-period read to avoid upstream calls, got v1=%d->%d aicode=%d->%d",
				v1CallsAfter503, v1internalCalls.Load(), aicodeCallsAfter503, aicodeConfigCalls.Load())
		}
		if backoffHints.AICodeFlagsLoaded || backoffHints.AICodeUserTier != "" || backoffHints.hasAICodeMetadata() {
			t.Fatalf("backoff-period read leaked unconfirmed AICode metadata: %+v", backoffHints)
		}
		if _, okModel := backoffHints.ModelIDs["gemini-3-flash"]; !okModel {
			t.Fatalf("backoff-period read lost v1internal model gemini-3-flash: %+v", backoffHints)
		}
		if flags, loaded := rt.LookupAntigravityAICodeFlags(t.Context(), auth); loaded || len(flags) > 0 {
			t.Fatalf("LookupAntigravityAICodeFlags during backoff leaked unconfirmed flags: (%v, %v)", flags, loaded)
		}
		if cached := rt.cachedAntigravityHints(auth); cached.AICodeFlagsLoaded || cached.AICodeUserTier != "" || cached.hasAICodeMetadata() {
			t.Fatalf("cachedAntigravityHints during backoff leaked unconfirmed AICode metadata: %+v", cached)
		}

		// 4. After backoff expires and upstreams + KV recover, confirmed AICode metadata is returned cleanly.
		failUpstreams.Store(false)
		adapter.kvMu.Lock()
		adapter.failWrite = false
		adapter.kvMu.Unlock()
		now = now.Add(antigravityCapabilityRetryMax + time.Minute)
		_, recoveredHints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if !recoveredHints.AICodeFlagsLoaded || recoveredHints.AICodeUserTier != "g1-ultra-tier" {
			t.Fatalf("expected confirmed AICode metadata after KV/upstream recovery, got %+v", recoveredHints)
		}
		antigravityCapabilityMu.RLock()
		entryRecovered := antigravityCapabilityCache[cacheKey]
		antigravityCapabilityMu.RUnlock()
		if entryRecovered.aicodeUnconfirmed || entryRecovered.pendingEnum != nil {
			t.Fatalf("expected aicodeUnconfirmed=false and pendingEnum=nil after recovery, got unconfirmed=%v pendingEnum=%v",
				entryRecovered.aicodeUnconfirmed, entryRecovered.pendingEnum != nil)
		}
	})

	t.Run("Finding 3 (Round 5 Final): same-version matching KV snapshot completes publish without supersession and still persists credential hints", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 19, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		const id = "ag-r5-final-same-version-match"
		auth := &coreauth.Auth{
			ID:        id,
			Provider:  "antigravity",
			Status:    coreauth.StatusActive,
			CreatedAt: now,
			Metadata: map[string]any{
				"access_token":  "tok-same-ver",
				"refresh_token": "ref-r5-final-f3",
				"base_url":      "https://daily-cloudcode-pa.googleapis.com",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		scope := antigravityModelEnumScopeForMode(auth, config.AntigravityAICodeEndpointModeAuto)
		kvKey := antigravityModelEnumKVKey(id, scope)
		wantRouteFP := antigravitySnapshotRouteFingerprintForMode(auth, config.AntigravityAICodeEndpointModeAuto)
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(auth, "", resolveAntigravityModelUserAgent(auth), config.AntigravityAICodeEndpointModeAuto)
		grantFP := antigravityAuthGrantFingerprint(auth)

		pubV1 := &antigravityModelEnumPublication{
			version:               1,
			models:                map[string]string{"gemini-3-flash": "MODEL_GEMINI_3_FLASH"},
			aicodeUserTier:        "g1-ultra-tier",
			aicodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
			aicodeFlagsLoaded:     true,
			routeFingerprint:      wantRouteFP,
		}

		// Part A: direct storeAntigravityModelEnumsWithResult classification checks.
		matchingReorderedV1 := []byte(fmt.Sprintf(`{"routeFingerprint":%q,"aicodeFlagsLoaded":true,"aicodeExperimentFlags":{"use-aicode-jetski-endpoint":true},"aicodeUserTier":"g1-ultra-tier","models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"version":1,"scope":%q}`, wantRouteFP, scope))
		revokedSameVersionV1 := []byte(fmt.Sprintf(`{"scope":%q,"version":1,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"routeFingerprint":%q}`, scope, wantRouteFP))
		higherVersionV2 := []byte(fmt.Sprintf(`{"scope":%q,"version":2,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"aicodeUserTier":"g1-ultra-tier","aicodeExperimentFlags":{"use-aicode-jetski-endpoint":true},"aicodeFlagsLoaded":true,"routeFingerprint":%q}`, scope, wantRouteFP))

		matchAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
			key:                           kvKey,
			raw:                           matchingReorderedV1,
		}
		rtMatch := &Runtime{cfg: cfg, clusterAdapter: matchAdapter}
		matchRes := rtMatch.storeAntigravityModelEnumsWithResult(t.Context(), id, scope, pubV1)
		if !matchRes.completed || matchRes.superseded {
			t.Fatalf("same-version matching KV snapshot = %+v, want completed=true superseded=false", matchRes)
		}

		diffAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
			key:                           kvKey,
			raw:                           revokedSameVersionV1,
		}
		rtDiff := &Runtime{cfg: cfg, clusterAdapter: diffAdapter}
		diffRes := rtDiff.storeAntigravityModelEnumsWithResult(t.Context(), id, scope, pubV1)
		if !diffRes.completed || !diffRes.superseded || diffRes.winningVersion != 1 || !diffRes.winningMeta.isEmpty() {
			t.Fatalf("same-version differing KV revocation = %+v, want completed=true superseded=true winningVersion=1 empty winningMeta", diffRes)
		}

		higherAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
			key:                           kvKey,
			raw:                           higherVersionV2,
		}
		rtHigher := &Runtime{cfg: cfg, clusterAdapter: higherAdapter}
		higherRes := rtHigher.storeAntigravityModelEnumsWithResult(t.Context(), id, scope, pubV1)
		if !higherRes.completed || !higherRes.superseded || higherRes.winningVersion != 2 {
			t.Fatalf("strictly higher KV version = %+v, want completed=true superseded=true winningVersion=2", higherRes)
		}

		// Part B: two local callers racing on the exact same v1 pendingEnum:
		// Caller A CAS-writes v1 to KV and pauses before updating memory ->
		// Caller B reads v1 from KV -> confirms publish WITHOUT superseding ->
		// credential hints ARE persisted to storage (mutates == 1)!
		callerACASWritten := make(chan struct{})
		releaseCallerA := make(chan struct{})
		var casWrittenOnce sync.Once
		var releaseCallerAOnce sync.Once
		unblockCallerA := func() {
			releaseCallerAOnce.Do(func() { close(releaseCallerA) })
		}
		t.Cleanup(unblockCallerA)

		baseRace := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: auth.Clone()},
				full:    map[string]*coreauth.Auth{id: auth.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		var casCalls atomic.Int32
		raceAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: baseRace,
			onKVCAS: func(ctx context.Context, _ string, _ []byte, _ bool, _ []byte, _ time.Duration, base func() (bool, error)) (bool, error) {
				swapped, errSwap := base()
				if swapped && casCalls.Add(1) == 1 {
					casWrittenOnce.Do(func() { close(callerACASWritten) })
					select {
					case <-releaseCallerA:
					case <-ctx.Done():
					}
				}
				return swapped, errSwap
			},
		}
		rtRace := &Runtime{cfg: cfg, clusterAdapter: raceAdapter}
		cacheKey := rtRace.antigravityCapabilityKey(auth)
		rev := antigravityProbeSequence.Add(1)
		antigravityCapabilityMu.Lock()
		antigravityCapabilityCache[cacheKey] = antigravityCapabilityCacheEntry{
			hints: antigravityModelCapabilityHints{
				ModelIDs:              map[string]struct{}{"gemini-3-flash": {}},
				modelEnumScope:        scope,
				revision:              rev,
				routeFingerprint:      routeFP,
				grantFingerprint:      grantFP,
				AICodeUserTier:        "g1-ultra-tier",
				AICodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
				AICodeFlagsLoaded:     true,
			},
			expiresAt:                now.Add(antigravityCapabilityCacheTTL),
			lastUsed:                 now,
			snapshotRouteFingerprint: wantRouteFP,
			pendingEnum:              pubV1,
			aicodeUnconfirmed:        true,
		}
		antigravityCapabilityMu.Unlock()

		var callerAHints antigravityModelCapabilityHints
		callerADone := make(chan struct{})
		go func() {
			defer close(callerADone)
			_, callerAHints = rtRace.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		}()
		t.Cleanup(func() {
			unblockCallerA()
			<-callerADone
			rtRace.WaitAntigravityProbes()
		})

		<-callerACASWritten

		// Caller B reads v1 from KV while Caller A has not updated memory yet.
		_, callerBHints := rtRace.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if !callerBHints.AICodeFlagsLoaded || callerBHints.AICodeUserTier != "g1-ultra-tier" || callerBHints.aicodeKVVersion != 1 {
			t.Fatalf("Caller B did not confirm matching v1 KV publish: %+v", callerBHints)
		}
		antigravityCapabilityMu.RLock()
		entryAfterB := antigravityCapabilityCache[cacheKey]
		antigravityCapabilityMu.RUnlock()
		if entryAfterB.pendingEnum != nil || entryAfterB.aicodeUnconfirmed || entryAfterB.persistedRevision >= entryAfterB.hints.revision || entryAfterB.kvVersion != 1 {
			t.Fatalf("Caller B falsely marked persistedRevision or failed to confirm v1: pendingEnum=%v unconfirmed=%v persistedRev=%d rev=%d kvVer=%d",
				entryAfterB.pendingEnum != nil, entryAfterB.aicodeUnconfirmed, entryAfterB.persistedRevision, entryAfterB.hints.revision, entryAfterB.kvVersion)
		}

		// Queue persistence after Caller B confirmed publish, then release Caller A.
		rtRace.queueAntigravityHintPersistence(t.Context(), auth, cacheKey, "https://daily-cloudcode-pa.googleapis.com", callerBHints)
		unblockCallerA()
		<-callerADone
		rtRace.WaitAntigravityProbes()

		if !callerAHints.AICodeFlagsLoaded || callerAHints.AICodeUserTier != "g1-ultra-tier" {
			t.Fatalf("Caller A did not receive confirmed v1 hints: %+v", callerAHints)
		}
		if baseRace.writes != 1 {
			t.Fatalf("expected 1 KV write for v1 race, got %d", baseRace.writes)
		}
		if baseRace.mutates != 1 {
			t.Fatalf("expected credential hints to be persisted (mutates == 1), got mutates=%d", baseRace.mutates)
		}
		persistedRace, errPersistedRace := baseRace.GetFullAuth(t.Context(), id)
		if errPersistedRace != nil || persistedRace == nil {
			t.Fatalf("GetFullAuth after same-version race failed: %v", errPersistedRace)
		}
		parsedRace, okParsedRace := parsePersistedAntigravityCapabilityHints(persistedRace.Metadata, antigravityProjectID(persistedRace), "https://daily-cloudcode-pa.googleapis.com")
		if !okParsedRace || !parsedRace.AICodeFlagsLoaded || parsedRace.AICodeUserTier != "g1-ultra-tier" || parsedRace.aicodeKVVersion != 1 {
			t.Fatalf("persisted credential missing confirmed v1 AICode hints: ok=%v hints=%+v", okParsedRace, parsedRace)
		}
	})

	t.Run("Finding 1 (Final Micro): refresh loop re-enqueue preserves cold-start revocationExpectedHints for unversioned healthy v3", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32 // 0=v1 healthy, 1=v2 revoked, 2=503 outage during refresh loop, 3=v3 healthy
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-micro-f1","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch phase.Load() {
			case 1:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"US"}}]}}`)
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 3:
				switch r.URL.Path {
				case antigravityAICodeFetchConfigPath:
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
				case antigravityAICodeFetchLicensesPath:
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-fresh-v3-tier"}]}`)
				}
			default:
				switch r.URL.Path {
				case antigravityAICodeFetchConfigPath:
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
				case antigravityAICodeFetchLicensesPath:
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-stale-v1-tier"}]}`)
				}
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-micro-f1-reenqueue-expected-hints"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-broad-micro-f1",
				"refresh_token": "ref-micro-f1",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}

		// Seed v1 persisted auth, v2 stripped KV, and unversioned legacy healthy v3 auth.
		seedAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rtSeed, errSeed := NewRuntime(cfg)
		if errSeed != nil {
			t.Fatal(errSeed)
		}
		rtSeed.SetClusterAdapter(seedAdapter)
		t.Cleanup(func() {
			rtSeed.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})
		rtSeed.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rtSeed.WaitAntigravityProbes()
		staleCopy, errStale := seedAdapter.GetFullAuth(t.Context(), id)
		if errStale != nil || staleCopy == nil {
			t.Fatalf("GetFullAuth v1 failed: %v", errStale)
		}
		staleCopy = staleCopy.Clone()

		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, _ = rtSeed.fetchAntigravityModelCapabilityHints(t.Context(), staleCopy)
		rtSeed.WaitAntigravityProbes()
		v2Key := seedAdapter.key
		v2Raw := append([]byte(nil), seedAdapter.raw...)

		phase.Store(3)
		resetAntigravityCapabilityCache()
		node2Adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     v2Key,
			raw:     append([]byte(nil), v2Raw...),
		}
		node2Adapter.version.Store(2)
		node2, errNode2 := NewRuntime(cfg)
		if errNode2 != nil {
			t.Fatal(errNode2)
		}
		node2.SetClusterAdapter(node2Adapter)
		t.Cleanup(func() { node2.WaitAntigravityProbes() })
		node2.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), staleCopy.Clone())
		node2.WaitAntigravityProbes()
		v3Raw := append([]byte(nil), node2Adapter.raw...)
		healthyV3Auth, errV3 := node2Adapter.GetFullAuth(t.Context(), id)
		if errV3 != nil || healthyV3Auth == nil {
			t.Fatalf("GetFullAuth v3 failed: %v", errV3)
		}
		legacyV3Auth := healthyV3Auth.Clone()
		if rawHints, okMap := legacyV3Auth.Metadata[antigravityPersistedHintsMetaKey].(map[string]any); okMap {
			copiedMap := maps.Clone(rawHints)
			delete(copiedMap, "aicode_kv_version")
			legacyV3Auth.Metadata[antigravityPersistedHintsMetaKey] = copiedMap
		}

		// Node 1 cold-starts with staleCopy (v1) against v2 stripped KV while storage commits unversioned healthy v3.
		phase.Store(2) // Upstream 503 during refresh loop so cached stripped revision is retained and re-enqueued.
		resetAntigravityCapabilityCache()
		registry.GetGlobalRegistry().UnregisterClient(id)
		baseAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     v2Key,
			raw:     append([]byte(nil), v2Raw...),
		}
		var mutateHookCalls atomic.Int32
		hookAdapter := &hookableAntigravityEnumAdapter{
			antigravityEnumTestAdapter: baseAdapter,
			onMutateState: func(_ context.Context, _ string, _ func(*coreauth.Auth) coreauth.StateMutation, base func() (*coreauth.Auth, error)) (*coreauth.Auth, error) {
				if mutateHookCalls.Add(1) == 1 {
					baseAdapter.mu.Lock()
					baseAdapter.full[id] = legacyV3Auth.Clone()
					baseAdapter.minimal[id] = legacyV3Auth.Clone()
					baseAdapter.mu.Unlock()
				}
				return base()
			},
		}
		node1, errNode1 := NewRuntime(cfg)
		if errNode1 != nil {
			t.Fatal(errNode1)
		}
		node1.SetClusterAdapter(hookAdapter)
		t.Cleanup(func() {
			node1.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})
		if _, errAdd := node1.coreManager.Register(coreauth.WithSkipPersist(t.Context()), staleCopy.Clone()); errAdd != nil {
			t.Fatalf("register staleCopy failed: %v", errAdd)
		}

		// 1. Initial cold-start strip is blocked by unversioned healthy v3.
		_, _ = node1.cachedAntigravityHintsWithStatus(t.Context(), staleCopy)
		node1.WaitAntigravityProbes()
		if mutateHookCalls.Load() != 1 || baseAdapter.mutates != 0 {
			t.Fatalf("cold-start strip: hookCalls=%d mutates=%d, want (1, 0)", mutateHookCalls.Load(), baseAdapter.mutates)
		}
		node1Key := node1.antigravityCapabilityKey(staleCopy)
		antigravityCapabilityMu.RLock()
		entryAfterCold := antigravityCapabilityCache[node1Key]
		antigravityCapabilityMu.RUnlock()
		if entryAfterCold.revocationExpectedHints == nil || entryAfterCold.revocationExpectedRevision != entryAfterCold.hints.revision {
			t.Fatalf("expected revocationExpectedHints bound to rev=%d, got ptr=%v expectedRev=%d",
				entryAfterCold.hints.revision, entryAfterCold.revocationExpectedHints != nil, entryAfterCold.revocationExpectedRevision)
		}

		// 2. Refresh loop re-queues the exact same unpersisted revision via queueAntigravityHintPersistence (nil expectedPersistedHints).
		node1.refreshAntigravityModels(t.Context())
		node1.WaitAntigravityProbes()
		if mutateHookCalls.Load() != 2 {
			t.Fatalf("refresh loop did not re-enqueue persistence for same revision: hookCalls=%d, want 2", mutateHookCalls.Load())
		}
		if baseAdapter.mutates != 0 {
			t.Fatalf("refresh loop re-enqueue stripped unversioned healthy v3: mutates=%d, want 0", baseAdapter.mutates)
		}
		storedAfterRefresh, errStored := baseAdapter.GetFullAuth(t.Context(), id)
		if errStored != nil || storedAfterRefresh == nil {
			t.Fatalf("GetFullAuth after refresh failed: %v", errStored)
		}
		parsedAfterRefresh, okParsed := parsePersistedAntigravityCapabilityHints(storedAfterRefresh.Metadata, antigravityProjectID(storedAfterRefresh), v1internalSrv.URL)
		if !okParsed || !parsedAfterRefresh.AICodeFlagsLoaded || parsedAfterRefresh.AICodeUserTier != "g1-fresh-v3-tier" {
			t.Fatalf("unversioned healthy v3 corrupted after refresh re-enqueue: ok=%v hints=%+v", okParsed, parsedAfterRefresh)
		}

		// 3. Adopting a new non-revocation revision (healthy v3 from KV) clears revocationExpectedHints/Revision.
		baseAdapter.kvMu.Lock()
		baseAdapter.raw = append([]byte(nil), v3Raw...)
		baseAdapter.kvMu.Unlock()
		if flags, loaded := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); !loaded || !flags[antigravityAICodeFlagUsePreprodEndpoint] {
			t.Fatalf("expected node1 to adopt healthy v3 from KV, got (%v, %v)", flags, loaded)
		}
		antigravityCapabilityMu.RLock()
		entryAfterAdopt := antigravityCapabilityCache[node1Key]
		antigravityCapabilityMu.RUnlock()
		if entryAfterAdopt.revocationExpectedHints != nil || entryAfterAdopt.revocationExpectedRevision != 0 {
			t.Fatalf("expected revocationExpectedHints/Revision cleared after non-revocation revision, got ptr=%v rev=%d",
				entryAfterAdopt.revocationExpectedHints != nil, entryAfterAdopt.revocationExpectedRevision)
		}
	})

	t.Run("Finding 2 (Final Micro): non-cluster coreManager revocation fallback is atomic under lock when StateVersion == 0", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 20, 30, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		const id = "ag-micro-f2-coremanager-atomic"
		const endpoint = "https://daily-cloudcode-pa.googleapis.com"
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		baseAuth := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": endpoint},
			Metadata: map[string]any{
				"access_token":  "tok-micro-f2",
				"refresh_token": "ref-micro-f2",
			},
		}
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(baseAuth, "", resolveAntigravityModelUserAgent(baseAuth), config.AntigravityAICodeEndpointModeAuto)
		grantFP := antigravityAuthGrantFingerprint(baseAuth)
		scope := antigravityModelEnumScopeForMode(baseAuth, config.AntigravityAICodeEndpointModeAuto)
		project := antigravityProjectID(baseAuth)

		v1Hints := antigravityModelCapabilityHints{
			ModelIDs:              map[string]struct{}{"gemini-3-flash": {}},
			modelEnumScope:        scope,
			routeFingerprint:      routeFP,
			grantFingerprint:      grantFP,
			AICodeUserTier:        "g1-stale-v1-tier",
			AICodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
			AICodeFlagsLoaded:     true,
			aicodeKVVersion:       1,
		}
		v3Hints := antigravityModelCapabilityHints{
			ModelIDs:              map[string]struct{}{"gemini-3-flash": {}},
			modelEnumScope:        scope,
			routeFingerprint:      routeFP,
			grantFingerprint:      grantFP,
			AICodeUserTier:        "g1-fresh-v3-tier",
			AICodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true, antigravityAICodeFlagUsePreprodEndpoint: true},
			AICodeFlagsLoaded:     true,
			aicodeKVVersion:       3,
		}

		staleV1Auth := baseAuth.Clone()
		staleV1Auth.Metadata[antigravityPersistedHintsMetaKey] = buildPersistedAntigravityCapabilityHintsValue(project, endpoint, v1Hints)

		healthyV3Auth := baseAuth.Clone()
		healthyV3Auth.Metadata[antigravityPersistedHintsMetaKey] = buildPersistedAntigravityCapabilityHintsValue(project, endpoint, v3Hints)

		legacyV3Auth := healthyV3Auth.Clone()
		if rawHints, okMap := legacyV3Auth.Metadata[antigravityPersistedHintsMetaKey].(map[string]any); okMap {
			copied := maps.Clone(rawHints)
			delete(copied, "aicode_kv_version")
			legacyV3Auth.Metadata[antigravityPersistedHintsMetaKey] = copied
		}

		// Subcase A: concurrent unversioned (StateVersion == 0) healthy v3 update commits
		// right before coreManager.MutateByID acquires its per-auth lock -> atomic guard aborts.
		storeA := &antigravityNonVersionedTestStore{persisted: staleV1Auth.Clone()}
		rtA, errRtA := NewRuntime(cfg)
		if errRtA != nil {
			t.Fatal(errRtA)
		}
		rtA.coreManager.SetStore(storeA)
		if _, errReg := rtA.coreManager.Register(coreauth.WithSkipPersist(t.Context()), staleV1Auth.Clone()); errReg != nil {
			t.Fatalf("register staleV1Auth failed: %v", errReg)
		}
		localKey := rtA.antigravityCapabilityKey(staleV1Auth)
		localRev := antigravityProbeSequence.Add(1)
		strippedHints := antigravityModelCapabilityHints{
			ModelIDs:         map[string]struct{}{"gemini-3-flash": {}},
			revision:         localRev,
			modelEnumScope:   scope,
			routeFingerprint: routeFP,
			grantFingerprint: grantFP,
		}
		antigravityCapabilityMu.Lock()
		antigravityCapabilityCache[localKey] = antigravityCapabilityCacheEntry{
			hints:                      strippedHints.clone(),
			expiresAt:                  now.Add(antigravityCapabilityCacheTTL),
			lastUsed:                   now,
			aicodeMetadataRevoked:      true,
			revokedFromKV:              true,
			revokedKVVersion:           2,
			kvVersion:                  2,
			revocationExpectedHints:    &v1Hints,
			revocationExpectedRevision: localRev,
		}
		antigravityCapabilityMu.Unlock()

		var hookCallsA atomic.Int32
		hookA := func(authID string) {
			if authID == id && hookCallsA.Add(1) == 1 {
				if _, errUpd := rtA.coreManager.Update(t.Context(), healthyV3Auth.Clone()); errUpd != nil {
					t.Errorf("concurrent Update(healthyV3) failed: %v", errUpd)
				}
			}
		}
		antigravityPersistBeforeCoreMutateHook.Store(&hookA)
		t.Cleanup(func() { antigravityPersistBeforeCoreMutateHook.Store(nil) })

		_ = rtA.persistAntigravityCapabilityHints(t.Context(), &antigravityHintPersistRequest{
			ctx:                 t.Context(),
			auth:                staleV1Auth.Clone(),
			routeKey:            localKey,
			endpoint:            endpoint,
			hints:               strippedHints.clone(),
			revocationWriteBack: true,
			revocationKVVersion: 2,
		})
		antigravityPersistBeforeCoreMutateHook.Store(nil)

		if hookCallsA.Load() != 1 {
			t.Fatalf("Subcase A expected 1 pre-mutate hook call, got %d", hookCallsA.Load())
		}
		persistedA, savesA := storeA.snapshot()
		if savesA != 1 {
			t.Fatalf("Subcase A expected 1 store.Save (only healthy v3), got %d", savesA)
		}
		gotA, okA := rtA.coreManager.GetByID(id)
		if !okA || gotA == nil || gotA.StateVersion != 0 {
			t.Fatalf("Subcase A GetByID = (%#v, %v), want StateVersion=0 healthy v3", gotA, okA)
		}
		for label, candidate := range map[string]*coreauth.Auth{"memory": gotA, "store": persistedA} {
			parsed, okParsed := parsePersistedAntigravityCapabilityHints(candidate.Metadata, project, endpoint)
			if !okParsed || !parsed.AICodeFlagsLoaded || parsed.AICodeUserTier != "g1-fresh-v3-tier" || parsed.aicodeKVVersion != 3 {
				t.Fatalf("Subcase A %s corrupted healthy v3: ok=%v hints=%+v", label, okParsed, parsed)
			}
		}

		// Subcase B: blocking non-versioned store barrier with unversioned legacy healthy v3 (StateVersion == 0)
		// and nil expectedPersistedHints on the request (inherited from cache entry).
		v3SaveEntered := make(chan struct{})
		releaseV3Save := make(chan struct{})
		persistAtMutate := make(chan struct{})
		var enterOnce sync.Once
		var releaseOnce sync.Once
		var reachedOnce sync.Once
		unblockV3 := func() { releaseOnce.Do(func() { close(releaseV3Save) }) }
		t.Cleanup(unblockV3)

		storeB := &antigravityNonVersionedTestStore{
			persisted: staleV1Auth.Clone(),
			onSave: func(ctx context.Context, auth *coreauth.Auth) {
				parsed, okParsed := parsePersistedAntigravityCapabilityHints(auth.Metadata, project, endpoint)
				if okParsed && parsed.AICodeUserTier == "g1-fresh-v3-tier" {
					enterOnce.Do(func() { close(v3SaveEntered) })
					select {
					case <-releaseV3Save:
					case <-ctx.Done():
					}
				}
			},
		}
		rtB, errRtB := NewRuntime(cfg)
		if errRtB != nil {
			t.Fatal(errRtB)
		}
		rtB.coreManager.SetStore(storeB)
		if _, errReg := rtB.coreManager.Register(coreauth.WithSkipPersist(t.Context()), staleV1Auth.Clone()); errReg != nil {
			t.Fatalf("register staleV1Auth for Subcase B failed: %v", errReg)
		}

		hookB := func(authID string) {
			if authID == id {
				reachedOnce.Do(func() { close(persistAtMutate) })
			}
		}
		antigravityPersistBeforeCoreMutateHook.Store(&hookB)

		v3Done := make(chan struct{})
		var v3Err error
		go func() {
			defer close(v3Done)
			_, v3Err = rtB.coreManager.Update(t.Context(), legacyV3Auth.Clone())
		}()
		t.Cleanup(func() {
			unblockV3()
			<-v3Done
		})

		<-v3SaveEntered

		persistDone := make(chan struct{})
		go func() {
			defer close(persistDone)
			_ = rtB.persistAntigravityCapabilityHints(t.Context(), &antigravityHintPersistRequest{
				ctx:                 t.Context(),
				auth:                staleV1Auth.Clone(),
				routeKey:            localKey,
				endpoint:            endpoint,
				hints:               strippedHints.clone(),
				revocationWriteBack: true,
				revocationKVVersion: 2,
			})
		}()
		t.Cleanup(func() {
			unblockV3()
			<-persistDone
		})

		<-persistAtMutate
		unblockV3()
		<-v3Done
		<-persistDone
		antigravityPersistBeforeCoreMutateHook.Store(nil)
		if v3Err != nil {
			t.Fatalf("Subcase B Update(legacyV3) failed: %v", v3Err)
		}

		persistedB, savesB := storeB.snapshot()
		if savesB != 1 {
			t.Fatalf("Subcase B expected 1 store.Save (only legacy v3), got %d", savesB)
		}
		gotB, okB := rtB.coreManager.GetByID(id)
		if !okB || gotB == nil || gotB.StateVersion != 0 {
			t.Fatalf("Subcase B GetByID = (%#v, %v), want StateVersion=0 legacy v3", gotB, okB)
		}
		for label, candidate := range map[string]*coreauth.Auth{"memory": gotB, "store": persistedB} {
			parsed, okParsed := parsePersistedAntigravityCapabilityHints(candidate.Metadata, project, endpoint)
			if !okParsed || !parsed.AICodeFlagsLoaded || parsed.AICodeUserTier != "g1-fresh-v3-tier" {
				t.Fatalf("Subcase B %s corrupted legacy healthy v3: ok=%v hints=%+v", label, okParsed, parsed)
			}
		}
	})

	t.Run("Finding 3 (Final Micro): same-version oversized local candidate (> 2 MiB) is superseded and adopts valid KV v1 snapshot", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		const id = "ag-micro-f3-oversized-same-version"
		const endpoint = "https://daily-cloudcode-pa.googleapis.com"
		auth := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": endpoint},
			Metadata: map[string]any{
				"access_token":  "tok-micro-f3",
				"refresh_token": "ref-micro-f3",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		scope := antigravityModelEnumScopeForMode(auth, config.AntigravityAICodeEndpointModeAuto)
		kvKey := antigravityModelEnumKVKey(id, scope)
		wantRouteFP := antigravitySnapshotRouteFingerprintForMode(auth, config.AntigravityAICodeEndpointModeAuto)
		routeFP := antigravityCapabilityRouteFingerprintWithAICode(auth, "", resolveAntigravityModelUserAgent(auth), config.AntigravityAICodeEndpointModeAuto)
		grantFP := antigravityAuthGrantFingerprint(auth)

		validHealthyV1KV := []byte(fmt.Sprintf(`{"scope":%q,"version":1,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"aicodeUserTier":"g1-kv-v1-tier","aicodeExperimentFlags":{"use-aicode-preprod-endpoint":true},"aicodeFlagsLoaded":true,"routeFingerprint":%q}`, scope, wantRouteFP))
		validRevokedV1KV := []byte(fmt.Sprintf(`{"scope":%q,"version":1,"models":{"gemini-3-flash":"MODEL_GEMINI_3_FLASH"},"routeFingerprint":%q}`, scope, wantRouteFP))

		oversizedV1 := &antigravityModelEnumPublication{
			version:               1,
			models:                map[string]string{"gemini-3-flash": strings.Repeat("X", antigravityModelEnumMaxSnapshotBytes+1024)},
			aicodeUserTier:        "g1-local-oversized-tier",
			aicodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
			aicodeFlagsLoaded:     true,
			routeFingerprint:      wantRouteFP,
		}

		// Part A: direct storeAntigravityModelEnumsWithResult assertions.
		healthyAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
			key:                           kvKey,
			raw:                           append([]byte(nil), validHealthyV1KV...),
		}
		rtHealthy := &Runtime{cfg: cfg, clusterAdapter: healthyAdapter}
		resHealthy := rtHealthy.storeAntigravityModelEnumsWithResult(t.Context(), id, scope, oversizedV1)
		if !resHealthy.completed || !resHealthy.superseded || resHealthy.winningVersion != 1 || !resHealthy.hasWinningSnapshot ||
			!resHealthy.winningMeta.FlagsLoaded || resHealthy.winningMeta.UserTier != "g1-kv-v1-tier" ||
			!resHealthy.winningMeta.ExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] {
			t.Fatalf("oversized local v1 against valid healthy KV v1 = %+v, want completed=true superseded=true winningVersion=1 with KV v1 metadata", resHealthy)
		}
		if healthyAdapter.writes != 0 {
			t.Fatalf("oversized local v1 must not write to KV, got writes=%d", healthyAdapter.writes)
		}

		revokedAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
			key:                           kvKey,
			raw:                           append([]byte(nil), validRevokedV1KV...),
		}
		rtRevoked := &Runtime{cfg: cfg, clusterAdapter: revokedAdapter}
		resRevoked := rtRevoked.storeAntigravityModelEnumsWithResult(t.Context(), id, scope, oversizedV1)
		if !resRevoked.completed || !resRevoked.superseded || resRevoked.winningVersion != 1 || !resRevoked.hasWinningSnapshot || !resRevoked.winningMeta.isEmpty() {
			t.Fatalf("oversized local v1 against valid revoked KV v1 = %+v, want completed=true superseded=true winningVersion=1 empty winningMeta", resRevoked)
		}

		// Negative control: empty KV with oversized local v1 still returns completed=false, superseded=false.
		emptyAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{},
			kvStore:                       &runtimeKVTestAdapter{},
		}
		rtEmpty := &Runtime{cfg: cfg, clusterAdapter: emptyAdapter}
		resEmpty := rtEmpty.storeAntigravityModelEnumsWithResult(t.Context(), id, scope, oversizedV1)
		if resEmpty.completed || resEmpty.superseded || emptyAdapter.writes != 0 {
			t.Fatalf("oversized local v1 against empty KV = (%+v, writes=%d), want completed=false superseded=false writes=0", resEmpty, emptyAdapter.writes)
		}

		// Part B: publishAntigravityModelEnums adopts valid KV v1 snapshot cleanly into cache.
		cacheKey := rtHealthy.antigravityCapabilityKey(auth)
		revHealthy := antigravityProbeSequence.Add(1)
		seedEntry := antigravityCapabilityCacheEntry{
			hints: antigravityModelCapabilityHints{
				ModelIDs:              map[string]struct{}{"gemini-3-flash": {}},
				modelEnumScope:        scope,
				revision:              revHealthy,
				routeFingerprint:      routeFP,
				grantFingerprint:      grantFP,
				AICodeUserTier:        "g1-local-oversized-tier",
				AICodeExperimentFlags: map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true},
				AICodeFlagsLoaded:     true,
			},
			expiresAt:                now.Add(antigravityCapabilityCacheTTL),
			lastUsed:                 now,
			snapshotRouteFingerprint: wantRouteFP,
			pendingEnum:              oversizedV1,
			aicodeUnconfirmed:        true,
		}
		antigravityCapabilityMu.Lock()
		antigravityCapabilityCache[cacheKey] = seedEntry
		antigravityCapabilityMu.Unlock()

		adoptedHints, okAdopt := rtHealthy.publishAntigravityModelEnums(t.Context(), id, cacheKey, seedEntry)
		if !okAdopt || !adoptedHints.AICodeFlagsLoaded || adoptedHints.AICodeUserTier != "g1-kv-v1-tier" ||
			!adoptedHints.AICodeExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] || adoptedHints.aicodeKVVersion != 1 {
			t.Fatalf("publishAntigravityModelEnums did not adopt valid KV v1 snapshot: ok=%v hints=%+v", okAdopt, adoptedHints)
		}
		antigravityCapabilityMu.RLock()
		entryHealthyAfter := antigravityCapabilityCache[cacheKey]
		antigravityCapabilityMu.RUnlock()
		if entryHealthyAfter.pendingEnum != nil || entryHealthyAfter.aicodeUnconfirmed || entryHealthyAfter.persistedRevision != revHealthy ||
			entryHealthyAfter.kvVersion != 1 || entryHealthyAfter.hints.AICodeUserTier != "g1-kv-v1-tier" {
			t.Fatalf("cache entry did not adopt valid KV v1 snapshot cleanly: %+v", entryHealthyAfter)
		}

		// Also verify adoption when valid KV v1 snapshot is a stripped revocation.
		revRevoked := antigravityProbeSequence.Add(1)
		seedRevokedEntry := seedEntry
		seedRevokedEntry.hints = seedEntry.hints.clone()
		seedRevokedEntry.hints.revision = revRevoked
		antigravityCapabilityMu.Lock()
		antigravityCapabilityCache[cacheKey] = seedRevokedEntry
		antigravityCapabilityMu.Unlock()

		revokedHints, okRevokeAdopt := rtRevoked.publishAntigravityModelEnums(t.Context(), id, cacheKey, seedRevokedEntry)
		if !okRevokeAdopt || revokedHints.hasAICodeMetadata() {
			t.Fatalf("publishAntigravityModelEnums did not adopt revoked KV v1 snapshot: ok=%v hints=%+v", okRevokeAdopt, revokedHints)
		}
		antigravityCapabilityMu.RLock()
		entryRevokedAfter := antigravityCapabilityCache[cacheKey]
		antigravityCapabilityMu.RUnlock()
		if entryRevokedAfter.pendingEnum != nil || entryRevokedAfter.aicodeUnconfirmed || !entryRevokedAfter.aicodeMetadataRevoked ||
			!entryRevokedAfter.revokedFromKV || entryRevokedAfter.revokedKVVersion != 1 || entryRevokedAfter.persistedRevision != revRevoked {
			t.Fatalf("cache entry did not adopt revoked KV v1 snapshot cleanly: %+v", entryRevokedAfter)
		}
	})

	t.Run("Finding 1 (Final Micro-2): warm-cache revocation binds pre-strip revocationExpectedHints and preserves unversioned healthy v3", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32 // 0=v1 healthy, 1=v2 revoked, 2=503 outage, 3=v3 healthy
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-micro2-f1","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch phase.Load() {
			case 1:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"US"}}]}}`)
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 3:
				switch r.URL.Path {
				case antigravityAICodeFetchConfigPath:
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
				case antigravityAICodeFetchLicensesPath:
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-fresh-v3-tier"}]}`)
				}
			default:
				switch r.URL.Path {
				case antigravityAICodeFetchConfigPath:
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
				case antigravityAICodeFetchLicensesPath:
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-stale-v1-tier"}]}`)
				}
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-micro2-f1-warm-cache-revocation"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-broad-micro2-f1",
				"refresh_token": "ref-micro2-f1",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}

		// Seed v1 healthy auth + KV snapshot, v2 stripped KV snapshot, and unversioned legacy healthy v3 auth.
		seedAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rtSeed, errSeed := NewRuntime(cfg)
		if errSeed != nil {
			t.Fatal(errSeed)
		}
		rtSeed.SetClusterAdapter(seedAdapter)
		t.Cleanup(func() {
			rtSeed.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})
		rtSeed.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rtSeed.WaitAntigravityProbes()
		staleCopy, errStale := seedAdapter.GetFullAuth(t.Context(), id)
		if errStale != nil || staleCopy == nil {
			t.Fatalf("GetFullAuth v1 failed: %v", errStale)
		}
		staleCopy = staleCopy.Clone()
		v1Key := seedAdapter.key
		v1Raw := append([]byte(nil), seedAdapter.raw...)

		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, _ = rtSeed.fetchAntigravityModelCapabilityHints(t.Context(), staleCopy)
		rtSeed.WaitAntigravityProbes()
		v2Raw := append([]byte(nil), seedAdapter.raw...)

		phase.Store(3)
		resetAntigravityCapabilityCache()
		node2Adapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
				full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
			key:     v1Key,
			raw:     append([]byte(nil), v2Raw...),
		}
		node2Adapter.version.Store(2)
		node2, errNode2 := NewRuntime(cfg)
		if errNode2 != nil {
			t.Fatal(errNode2)
		}
		node2.SetClusterAdapter(node2Adapter)
		t.Cleanup(func() { node2.WaitAntigravityProbes() })
		node2.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), staleCopy.Clone())
		node2.WaitAntigravityProbes()
		healthyV3Auth, errV3 := node2Adapter.GetFullAuth(t.Context(), id)
		if errV3 != nil || healthyV3Auth == nil {
			t.Fatalf("GetFullAuth v3 failed: %v", errV3)
		}
		legacyV3Auth := healthyV3Auth.Clone()
		if rawHints, okMap := legacyV3Auth.Metadata[antigravityPersistedHintsMetaKey].(map[string]any); okMap {
			copiedMap := maps.Clone(rawHints)
			delete(copiedMap, "aicode_kv_version")
			legacyV3Auth.Metadata[antigravityPersistedHintsMetaKey] = copiedMap
		}

		routeFP := antigravityCapabilityRouteFingerprintWithAICode(staleCopy, "", resolveAntigravityModelUserAgent(staleCopy), config.AntigravityAICodeEndpointModeAuto)
		snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(staleCopy, config.AntigravityAICodeEndpointModeAuto)

		for _, readerName := range []string{"LookupAntigravityAICodeFlags", "lookupVerifiedPriorAICodeMetadata"} {
			t.Run("via_"+readerName, func(t *testing.T) {
				phase.Store(2) // Upstream 503 during any refresh loop re-enqueue.
				resetAntigravityCapabilityCache()
				registry.GetGlobalRegistry().UnregisterClient(id)

				baseAdapter := &antigravityEnumTestAdapter{
					fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
						minimal: map[string]*coreauth.Auth{id: staleCopy.Clone()},
						full:    map[string]*coreauth.Auth{id: staleCopy.Clone()},
					},
					kvStore: &runtimeKVTestAdapter{},
					key:     v1Key,
					raw:     append([]byte(nil), v1Raw...),
				}
				var mutateHookCalls atomic.Int32
				hookAdapter := &hookableAntigravityEnumAdapter{
					antigravityEnumTestAdapter: baseAdapter,
					onMutateState: func(_ context.Context, _ string, _ func(*coreauth.Auth) coreauth.StateMutation, base func() (*coreauth.Auth, error)) (*coreauth.Auth, error) {
						if mutateHookCalls.Add(1) == 1 {
							// Simulate another node committing unversioned healthy v3 right before MutateAuthState.
							baseAdapter.mu.Lock()
							baseAdapter.full[id] = legacyV3Auth.Clone()
							baseAdapter.minimal[id] = legacyV3Auth.Clone()
							baseAdapter.mu.Unlock()
						}
						return base()
					},
				}
				node1, errNode1 := NewRuntime(cfg)
				if errNode1 != nil {
					t.Fatal(errNode1)
				}
				node1.SetClusterAdapter(hookAdapter)
				t.Cleanup(func() {
					node1.WaitAntigravityProbes()
					registry.GetGlobalRegistry().UnregisterClient(id)
				})
				if _, errReg := node1.coreManager.Register(coreauth.WithSkipPersist(t.Context()), staleCopy.Clone()); errReg != nil {
					t.Fatalf("register staleCopy failed: %v", errReg)
				}

				// 1. Warm Node 1's memory cache with healthy v1 while KV holds healthy v1.
				_, _ = node1.cachedAntigravityHintsWithStatus(t.Context(), staleCopy)
				node1.WaitAntigravityProbes()
				node1Key := node1.antigravityCapabilityKey(staleCopy)
				if warmFlags, warmLoaded := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); !warmLoaded || !warmFlags[antigravityAICodeFlagUseJetskiEndpoint] || warmFlags[antigravityAICodeFlagUsePreprodEndpoint] {
					t.Fatalf("expected warm v1 flags before revocation, got (%v, %v)", warmFlags, warmLoaded)
				}
				if mutateHookCalls.Load() != 0 || baseAdapter.mutates != 0 {
					t.Fatalf("warm v1 hydration should not mutate storage: hookCalls=%d mutates=%d", mutateHookCalls.Load(), baseAdapter.mutates)
				}

				// 2. Publish v2 revocation to KV and trigger warm-cache revocation via readerName.
				baseAdapter.kvMu.Lock()
				baseAdapter.raw = append([]byte(nil), v2Raw...)
				baseAdapter.kvMu.Unlock()

				if readerName == "LookupAntigravityAICodeFlags" {
					if flags, loaded := node1.LookupAntigravityAICodeFlags(t.Context(), staleCopy); loaded || len(flags) > 0 {
						t.Fatalf("LookupAntigravityAICodeFlags under v2 revocation = (%v, %v), want (nil, false)", flags, loaded)
					}
				} else {
					if prior, okPrior := node1.lookupVerifiedPriorAICodeMetadata(t.Context(), staleCopy, node1Key, routeFP, snapshotRouteFP); okPrior || !prior.isEmpty() {
						t.Fatalf("lookupVerifiedPriorAICodeMetadata under v2 revocation = (%+v, %v), want empty/false", prior, okPrior)
					}
				}
				node1.WaitAntigravityProbes()

				if mutateHookCalls.Load() != 1 {
					t.Fatalf("warm-cache revocation expected 1 MutateAuthState attempt, got %d", mutateHookCalls.Load())
				}
				if baseAdapter.mutates != 0 {
					t.Fatalf("warm-cache revocation overwrote unversioned healthy v3: mutates=%d, want 0", baseAdapter.mutates)
				}

				antigravityCapabilityMu.RLock()
				entryAfterRevoke := antigravityCapabilityCache[node1Key]
				antigravityCapabilityMu.RUnlock()
				if !entryAfterRevoke.aicodeMetadataRevoked || !entryAfterRevoke.revokedFromKV || entryAfterRevoke.revokedKVVersion != 2 ||
					entryAfterRevoke.revocationExpectedHints == nil ||
					entryAfterRevoke.revocationExpectedRevision != entryAfterRevoke.hints.revision ||
					entryAfterRevoke.revocationExpectedHints.AICodeUserTier != "g1-stale-v1-tier" {
					t.Fatalf("warm-cache revocation did not bind pre-strip revocationExpectedHints: revoked=%v fromKV=%v kvVer=%d expectedPtr=%v expectedRev=%d rev=%d",
						entryAfterRevoke.aicodeMetadataRevoked, entryAfterRevoke.revokedFromKV, entryAfterRevoke.revokedKVVersion,
						entryAfterRevoke.revocationExpectedHints != nil, entryAfterRevoke.revocationExpectedRevision, entryAfterRevoke.hints.revision)
				}

				stored, errStored := baseAdapter.GetFullAuth(t.Context(), id)
				if errStored != nil || stored == nil {
					t.Fatalf("GetFullAuth after warm-cache revocation failed: %v", errStored)
				}
				parsed, okParsed := parsePersistedAntigravityCapabilityHints(stored.Metadata, antigravityProjectID(stored), v1internalSrv.URL)
				if !okParsed || !parsed.AICodeFlagsLoaded || parsed.AICodeUserTier != "g1-fresh-v3-tier" ||
					!parsed.AICodeExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] || parsed.aicodeKVVersion != 0 {
					t.Fatalf("unversioned healthy v3 was corrupted after warm-cache revocation: ok=%v hints=%+v", okParsed, parsed)
				}

				// 3. Re-enqueuing via the refresh loop preserves revocationExpectedHints and still keeps mutates == 0.
				node1.refreshAntigravityModels(t.Context())
				node1.WaitAntigravityProbes()
				if mutateHookCalls.Load() != 2 || baseAdapter.mutates != 0 {
					t.Fatalf("refresh re-enqueue after warm-cache revocation: hookCalls=%d mutates=%d, want (2, 0)", mutateHookCalls.Load(), baseAdapter.mutates)
				}
			})
		}
	})

	t.Run("Finding 1 (Final Micro-3): warm-cache v2 revocation strips legacy unversioned persisted credential matching KV v1 business fields", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		t.Setenv("USE_AICODE", "")

		now := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return now }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var phase atomic.Int32 // 0=v1 healthy, 1=v2 revoked, 2=503 outage
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-micro3-f1","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch phase.Load() {
			case 1:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"US"}}]}}`)
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				switch r.URL.Path {
				case antigravityAICodeFetchConfigPath:
					_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true},{"name":"use-aicode-fetch-licenses","boolValue":true}]},"availableExperiences":[{"name":"exp-f","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-f"]}}}`)
				case antigravityAICodeFetchLicensesPath:
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-legacy-v1-tier"}]}`)
				}
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-micro3-f1-legacy-unversioned-strip"
		full := &coreauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Status:     coreauth.StatusActive,
			CreatedAt:  now,
			Attributes: map[string]string{"base_url": v1internalSrv.URL},
			Metadata: map[string]any{
				"access_token":  "tok-broad-micro3-f1",
				"refresh_token": "ref-micro3-f1",
			},
		}
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}

		// Seed v1 persisted auth + v1 healthy KV snapshot, then v2 stripped KV snapshot.
		seedAdapter := &antigravityEnumTestAdapter{
			fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
				minimal: map[string]*coreauth.Auth{id: full.Clone()},
				full:    map[string]*coreauth.Auth{id: full.Clone()},
			},
			kvStore: &runtimeKVTestAdapter{},
		}
		rtSeed, errSeed := NewRuntime(cfg)
		if errSeed != nil {
			t.Fatal(errSeed)
		}
		rtSeed.SetClusterAdapter(seedAdapter)
		t.Cleanup(func() {
			rtSeed.WaitAntigravityProbes()
			registry.GetGlobalRegistry().UnregisterClient(id)
		})
		rtSeed.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(t.Context()), full.Clone())
		rtSeed.WaitAntigravityProbes()
		v1PersistedAuth, errV1 := seedAdapter.GetFullAuth(t.Context(), id)
		if errV1 != nil || v1PersistedAuth == nil {
			t.Fatalf("GetFullAuth v1 failed: %v", errV1)
		}
		v1Key := seedAdapter.key
		v1Raw := append([]byte(nil), seedAdapter.raw...)

		// Legacy unversioned persisted credential: identical business AICode fields, no aicode_kv_version.
		legacyV1Auth := v1PersistedAuth.Clone()
		if rawHints, okMap := legacyV1Auth.Metadata[antigravityPersistedHintsMetaKey].(map[string]any); okMap {
			copiedMap := maps.Clone(rawHints)
			delete(copiedMap, "aicode_kv_version")
			legacyV1Auth.Metadata[antigravityPersistedHintsMetaKey] = copiedMap
		}

		phase.Store(1)
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, _ = rtSeed.fetchAntigravityModelCapabilityHints(t.Context(), v1PersistedAuth.Clone())
		rtSeed.WaitAntigravityProbes()
		v2Raw := append([]byte(nil), seedAdapter.raw...)

		routeFP := antigravityCapabilityRouteFingerprintWithAICode(legacyV1Auth, "", resolveAntigravityModelUserAgent(legacyV1Auth), config.AntigravityAICodeEndpointModeAuto)
		snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(legacyV1Auth, config.AntigravityAICodeEndpointModeAuto)

		for _, readerName := range []string{"LookupAntigravityAICodeFlags", "lookupVerifiedPriorAICodeMetadata"} {
			t.Run("via_"+readerName, func(t *testing.T) {
				phase.Store(2)
				resetAntigravityCapabilityCache()
				registry.GetGlobalRegistry().UnregisterClient(id)

				adapter := &antigravityEnumTestAdapter{
					fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{
						minimal: map[string]*coreauth.Auth{id: legacyV1Auth.Clone()},
						full:    map[string]*coreauth.Auth{id: legacyV1Auth.Clone()},
					},
					kvStore: &runtimeKVTestAdapter{},
					key:     v1Key,
					raw:     append([]byte(nil), v1Raw...),
				}
				node1, errNode1 := NewRuntime(cfg)
				if errNode1 != nil {
					t.Fatal(errNode1)
				}
				node1.SetClusterAdapter(adapter)
				t.Cleanup(func() {
					node1.WaitAntigravityProbes()
					registry.GetGlobalRegistry().UnregisterClient(id)
				})
				if _, errReg := node1.coreManager.Register(coreauth.WithSkipPersist(t.Context()), legacyV1Auth.Clone()); errReg != nil {
					t.Fatalf("register legacyV1Auth failed: %v", errReg)
				}

				// 1. Hydrate from legacy unversioned credential (aicode_kv_version=0), then refresh warm cache from KV v1 (aicodeKVVersion=1).
				_, _ = node1.cachedAntigravityHintsWithStatus(t.Context(), legacyV1Auth)
				node1.WaitAntigravityProbes()
				node1Key := node1.antigravityCapabilityKey(legacyV1Auth)
				if warmFlags, warmLoaded := node1.LookupAntigravityAICodeFlags(t.Context(), legacyV1Auth); !warmLoaded || !warmFlags[antigravityAICodeFlagUseJetskiEndpoint] {
					t.Fatalf("expected warm v1 flags before revocation, got (%v, %v)", warmFlags, warmLoaded)
				}
				antigravityCapabilityMu.RLock()
				warmEntry := antigravityCapabilityCache[node1Key]
				antigravityCapabilityMu.RUnlock()
				if warmEntry.hints.aicodeKVVersion != 1 || warmEntry.kvVersion != 1 {
					t.Fatalf("expected warm cache upgraded to KV v1, got hints.aicodeKVVersion=%d kvVersion=%d", warmEntry.hints.aicodeKVVersion, warmEntry.kvVersion)
				}
				if adapter.mutates != 0 {
					t.Fatalf("warm hydration must not mutate storage before revocation, got mutates=%d", adapter.mutates)
				}

				// 2. Publish stripped v2 to KV and trigger warm-cache revocation via readerName.
				adapter.kvMu.Lock()
				adapter.raw = append([]byte(nil), v2Raw...)
				adapter.kvMu.Unlock()

				if readerName == "LookupAntigravityAICodeFlags" {
					if flags, loaded := node1.LookupAntigravityAICodeFlags(t.Context(), legacyV1Auth); loaded || len(flags) > 0 {
						t.Fatalf("LookupAntigravityAICodeFlags under v2 revocation = (%v, %v), want (nil, false)", flags, loaded)
					}
				} else {
					if prior, okPrior := node1.lookupVerifiedPriorAICodeMetadata(t.Context(), legacyV1Auth, node1Key, routeFP, snapshotRouteFP); okPrior || !prior.isEmpty() {
						t.Fatalf("lookupVerifiedPriorAICodeMetadata under v2 revocation = (%+v, %v), want empty/false", prior, okPrior)
					}
				}
				node1.WaitAntigravityProbes()

				if adapter.mutates != 1 {
					t.Fatalf("warm-cache v2 revocation did not strip legacy unversioned credential: mutates=%d, want 1", adapter.mutates)
				}
				persistedAfterStrip, errStored := adapter.GetFullAuth(t.Context(), id)
				if errStored != nil || persistedAfterStrip == nil {
					t.Fatalf("GetFullAuth after v2 strip failed: %v", errStored)
				}
				parsedAfterStrip, okParsed := parsePersistedAntigravityCapabilityHints(persistedAfterStrip.Metadata, antigravityProjectID(persistedAfterStrip), v1internalSrv.URL)
				if !okParsed || parsedAfterStrip.hasAICodeMetadata() {
					t.Fatalf("persisted legacy credential still contains AICode metadata after v2 strip: ok=%v hints=%+v", okParsed, parsedAfterStrip)
				}

				// 3. Simulate restart + KV expiry: revoked legacy flags MUST stay unloaded and never resurrect.
				adapter.kvMu.Lock()
				adapter.key = ""
				adapter.raw = nil
				adapter.kvMu.Unlock()
				resetAntigravityCapabilityCache()
				registry.GetGlobalRegistry().UnregisterClient(id)

				nodeRestart, errRestart := NewRuntime(cfg)
				if errRestart != nil {
					t.Fatal(errRestart)
				}
				nodeRestart.SetClusterAdapter(adapter)
				t.Cleanup(func() {
					nodeRestart.WaitAntigravityProbes()
					registry.GetGlobalRegistry().UnregisterClient(id)
				})
				restartCopy := persistedAfterStrip.Clone()
				_, _ = nodeRestart.cachedAntigravityHintsWithStatus(t.Context(), restartCopy)
				nodeRestart.WaitAntigravityProbes()
				restartKey := nodeRestart.antigravityCapabilityKey(restartCopy)

				if flagsAfterRestart, loadedAfterRestart := nodeRestart.LookupAntigravityAICodeFlags(t.Context(), restartCopy); loadedAfterRestart || len(flagsAfterRestart) > 0 {
					t.Fatalf("revoked legacy flags resurrected via LookupAntigravityAICodeFlags after restart+KV expiry: (%v, %v)", flagsAfterRestart, loadedAfterRestart)
				}
				if priorAfterRestart, okPriorAfterRestart := nodeRestart.lookupVerifiedPriorAICodeMetadata(t.Context(), restartCopy, restartKey, routeFP, snapshotRouteFP); okPriorAfterRestart || !priorAfterRestart.isEmpty() {
					t.Fatalf("revoked legacy metadata resurrected via lookupVerifiedPriorAICodeMetadata after restart+KV expiry: (%+v, %v)", priorAfterRestart, okPriorAfterRestart)
				}
			})
		}
	})
}

func TestAntigravityCrossRepoScopeAlignmentRegressions(t *testing.T) {
	t.Run("HTTP 403 non-scope ErrorInfo with scope message text does not classify as scope-insufficient", func(t *testing.T) {
		otherBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Request had insufficient scopes: ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"OTHER_REASON"}]}}`)
		rpcOther, okOther := parseAntigravityGoogleRPCError(otherBody)
		if !okOther || !rpcOther.HasErrorInfo || rpcOther.IsScopeInsufficient {
			t.Fatalf("parseAntigravityGoogleRPCError(OTHER_REASON) = (%+v, %v), want HasErrorInfo=true IsScopeInsufficient=false", rpcOther, okOther)
		}
		if isAntigravityAICodeScopeError(http.StatusForbidden, otherBody) {
			t.Fatal("isAntigravityAICodeScopeError(403, OTHER_REASON + scope message) = true, want false")
		}
		if status := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcOther, okOther, otherBody); status != antigravityAICodeHTTPStatusForbidden {
			t.Fatalf("classifyAntigravityAICodeProbeStatus(OTHER_REASON + scope message) = %v, want Forbidden", status)
		}

		locBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
		rpcLoc, okLoc := parseAntigravityGoogleRPCError(locBody)
		if !okLoc || !rpcLoc.HasErrorInfo || rpcLoc.IsScopeInsufficient || !rpcLoc.IsLocationNotEligible {
			t.Fatalf("parseAntigravityGoogleRPCError(LOCATION_NOT_ELIGIBLE) = (%+v, %v), want HasErrorInfo=true IsScopeInsufficient=false IsLocationNotEligible=true", rpcLoc, okLoc)
		}
		if status := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcLoc, okLoc, locBody); status != antigravityAICodeHTTPStatusLocationNotEligible {
			t.Fatalf("classifyAntigravityAICodeProbeStatus(LOCATION_NOT_ELIGIBLE + scope message) = %v, want LocationNotEligible", status)
		}
	})

	t.Run("token exchange sets 1h scope cooldown only on HTTP 400/403 and never on HTTP 500/5xx", func(t *testing.T) {
		nonCooldownCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_500_invalid_scope",
				status: http.StatusInternalServerError,
				body:   `{"error":"invalid_scope","error_description":"internal server error"}`,
			},
			{
				name:   "http_500_scope_insufficient_string",
				status: http.StatusInternalServerError,
				body:   `{"error":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}`,
			},
			{
				name:   "http_500_rpc_internal_scope_message",
				status: http.StatusInternalServerError,
				body:   `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			},
			{
				name:   "http_500_rpc_scope_errorinfo",
				status: http.StatusInternalServerError,
				body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name:   "http_503_invalid_scope",
				status: http.StatusServiceUnavailable,
				body:   `{"error":"invalid_scope"}`,
			},
			{
				name:   "http_200_inband_500_scope_message",
				status: http.StatusOK,
				body:   `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			},
			{
				name:   "http_403_non_scope_errorinfo_with_scope_message",
				status: http.StatusForbidden,
				body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"OTHER_REASON"}]}}`,
			},
			{
				name:   "http_200_empty_error_object",
				status: http.StatusOK,
				body:   `{"error":{}}`,
			},
			{
				name:   "http_200_empty_error_object_and_empty_access_token",
				status: http.StatusOK,
				body:   `{"error":{},"access_token":""}`,
			},
			{
				name:   "http_200_empty_string_error_without_access_token",
				status: http.StatusOK,
				body:   `{"error":""}`,
			},
			{
				name:   "http_200_non_null_numeric_error_without_access_token",
				status: http.StatusOK,
				body:   `{"error":502}`,
			},
		}

		for _, tc := range nonCooldownCases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				t.Cleanup(resetAntigravityCapabilityCache)

				now := time.Date(2026, 11, 30, 13, 0, 0, 0, time.UTC)
				origNow := antigravityNowFunc
				antigravityNowFunc = func() time.Time { return now }
				t.Cleanup(func() { antigravityNowFunc = origNow })

				var calls atomic.Int32
				var failFirst atomic.Bool
				failFirst.Store(true)
				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					if failFirst.Load() {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"access_token":"recovered-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

				rt, errRT := NewRuntime(&config.Config{})
				if errRT != nil {
					t.Fatalf("NewRuntime() error = %v", errRT)
				}
				t.Cleanup(rt.Stop)

				authID := "ag-token-5xx-" + tc.name
				refreshTok := "ref-" + tc.name
				registered, errReg := rt.CoreManager().Register(coreauth.WithSkipPersist(t.Context()), &coreauth.Auth{
					ID:       authID,
					Index:    "idx-" + authID,
					Provider: "antigravity",
					Status:   coreauth.StatusActive,
					Metadata: map[string]any{"access_token": "broad-tok", "refresh_token": refreshTok},
				})
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

				grant := coreauth.AntigravitySignatureGrantIdentity(registered)
				credKey := antigravityAICodeProbeCredentialKey(registered, refreshTok)

				_, errMint := rt.MintAntigravityAICodeToken(t.Context(), registered.Index, grant, "")
				if errMint == nil {
					t.Fatalf("MintAntigravityAICodeToken(%s) = nil, want transient error", tc.name)
				}
				if errors.Is(errMint, ErrAntigravityAICodeScopeInsufficient) {
					t.Fatalf("MintAntigravityAICodeToken(%s) returned ErrAntigravityAICodeScopeInsufficient, want transient error", tc.name)
				}
				if isAntigravityAICodeScopeCooldown(credKey, now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}

				// Recovery on next call must succeed immediately without being blocked by cooldown.
				failFirst.Store(false)
				resOK, errOK := rt.MintAntigravityAICodeToken(t.Context(), registered.Index, grant, "")
				if errOK != nil || resOK.AccessToken != "recovered-aicode-tok" || calls.Load() != 2 {
					t.Fatalf("recovery after %s = (%+v, %v, calls=%d), want recovered-aicode-tok with 2 calls", tc.name, resOK, errOK, calls.Load())
				}
			})
		}

		cooldownCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_400_invalid_scope",
				status: http.StatusBadRequest,
				body:   `{"error":"invalid_scope"}`,
			},
			{
				name:   "http_403_scope_insufficient",
				status: http.StatusForbidden,
				body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
		}

		for _, tc := range cooldownCases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				t.Cleanup(resetAntigravityCapabilityCache)

				now := time.Date(2026, 11, 30, 13, 30, 0, 0, time.UTC)
				origNow := antigravityNowFunc
				antigravityNowFunc = func() time.Time { return now }
				t.Cleanup(func() { antigravityNowFunc = origNow })

				var calls atomic.Int32
				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				t.Cleanup(tokenSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

				rt, errRT := NewRuntime(&config.Config{})
				if errRT != nil {
					t.Fatalf("NewRuntime() error = %v", errRT)
				}
				t.Cleanup(rt.Stop)

				authID := "ag-token-4xx-" + tc.name
				refreshTok := "ref-" + tc.name
				registered, errReg := rt.CoreManager().Register(coreauth.WithSkipPersist(t.Context()), &coreauth.Auth{
					ID:       authID,
					Index:    "idx-" + authID,
					Provider: "antigravity",
					Status:   coreauth.StatusActive,
					Metadata: map[string]any{"access_token": "broad-tok", "refresh_token": refreshTok},
				})
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

				grant := coreauth.AntigravitySignatureGrantIdentity(registered)
				credKey := antigravityAICodeProbeCredentialKey(registered, refreshTok)

				if _, errScope := rt.MintAntigravityAICodeToken(t.Context(), registered.Index, grant, ""); !errors.Is(errScope, ErrAntigravityAICodeScopeInsufficient) {
					t.Fatalf("MintAntigravityAICodeToken(%s) err = %v, want ErrAntigravityAICodeScopeInsufficient", tc.name, errScope)
				}
				if !isAntigravityAICodeScopeCooldown(credKey, now) {
					t.Fatalf("%s did not arm 1h scope cooldown", tc.name)
				}
				if _, errCached := rt.MintAntigravityAICodeToken(t.Context(), registered.Index, grant, ""); !errors.Is(errCached, ErrAntigravityAICodeScopeInsufficient) || calls.Load() != 1 {
					t.Fatalf("second call during cooldown(%s): err=%v calls=%d, want ErrAntigravityAICodeScopeInsufficient with 1 call", tc.name, errCached, calls.Load())
				}
			})
		}
	})

	t.Run("HTTP 403 exact PERMISSION_DENIED with typeless detail or DebugInfo scope text falls back cleanly without cooldown", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{
				name: "typeless_invalid_scope_detail",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied by backend","details":[{"reason":"INVALID_SCOPE"}]}}`,
			},
			{
				name: "typeless_access_token_scope_insufficient_detail",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied by backend","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name: "debug_info_detail_with_scope_insufficient_text",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied by backend","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","detail":"backend trace: ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.body)
				rpcErr, okRPC := parseAntigravityGoogleRPCError(raw)
				if !okRPC || rpcErr.HasErrorInfo || rpcErr.IsScopeInsufficient {
					t.Fatalf("parseAntigravityGoogleRPCError(%s) = (%+v, %v), want ok=true HasErrorInfo=false IsScopeInsufficient=false", tc.name, rpcErr, okRPC)
				}
				if isAntigravityAICodeScopeError(http.StatusForbidden, raw) {
					t.Fatalf("isAntigravityAICodeScopeError(403, %s) = true, want false", tc.name)
				}
				if got := classifyAntigravityAICodeProbeStatus(http.StatusForbidden, rpcErr, okRPC, raw); got != antigravityAICodeHTTPStatusBackendPermissionDenied {
					t.Fatalf("classifyAntigravityAICodeProbeStatus(403, %s) = %v, want BackendPermissionDenied", tc.name, got)
				}

				// End-to-end probe: must fall back cleanly to v1internal without setting 1h scope cooldown.
				resetAntigravityCapabilityCache()
				t.Cleanup(resetAntigravityCapabilityCache)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
				origNow := antigravityNowFunc
				antigravityNowFunc = func() time.Time { return now }
				t.Cleanup(func() { antigravityNowFunc = origNow })

				var v1internalCalls, aicodeCalls atomic.Int32
				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = fmt.Fprintf(w, `{"access_token":"aicode-tok","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
				}))
				t.Cleanup(tokenSrv.Close)

				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					aicodeCalls.Add(1)
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write(raw)
				}))
				t.Cleanup(aicodeSrv.Close)

				v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					v1internalCalls.Add(1)
					_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
				}))
				t.Cleanup(v1internalSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				origProdEP := antigravityAICodeProdEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				antigravityAICodeProdEndpoint = aicodeSrv.URL
				t.Cleanup(func() {
					antigravityAICodeTokenEndpoint = origTokenEP
					antigravityAICodeProdEndpoint = origProdEP
				})

				rt := &Runtime{
					cfg: &config.Config{
						Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
					},
				}
				refreshTok := "rt-home-" + tc.name
				auth := &coreauth.Auth{
					ID:         "ag-home-" + tc.name,
					Provider:   "antigravity",
					Status:     coreauth.StatusActive,
					Attributes: map[string]string{"base_url": v1internalSrv.URL},
					Metadata: map[string]any{
						"access_token":  "legacy-tok",
						"refresh_token": refreshTok,
						"project_id":    "proj-1",
					},
				}
				credKey := antigravityAICodeProbeCredentialKey(auth, refreshTok)

				_, hints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
				if len(hints.ModelIDs) != 0 || hints.hasAICodeMetadata() {
					t.Fatalf("§19.3 denial(%s) published a catalog: %+v", tc.name, hints.ModelIDs)
				}
				if aicodeCalls.Load() != 1 {
					t.Fatalf("calls(%s) = aicode:%d v1internal:%d", tc.name, aicodeCalls.Load(), v1internalCalls.Load())
				}
				if isAntigravityAICodeScopeCooldown(credKey, now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}
			})
		}
	})

	t.Run("fetchConfig and fetchLicenses 401 with ONLY ACCESS_TOKEN_EXPIRED evicts token as Unauthorized instead of StrictDenial", func(t *testing.T) {
		unauthCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_401_only_access_token_expired",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Request had invalid authentication credentials.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_200_inband_401_only_access_token_expired",
				status: http.StatusOK,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_200_inband_grpc16_only_access_token_expired",
				status: http.StatusOK,
				body:   `{"error":{"code":16,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_401_access_token_expired_with_non_strict_reason",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"OTHER_NON_STRICT"}]}}`,
			},
		}
		for _, tc := range unauthCases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.body)
				rpcErr, okRPC := parseAntigravityGoogleRPCError(raw)
				if !okRPC || !rpcErr.HasStrictDenial {
					t.Fatalf("parseAntigravityGoogleRPCError(%s) = (%+v, %v), want ok=true HasStrictDenial=true", tc.name, rpcErr, okRPC)
				}
				if got := classifyAntigravityAICodeProbeStatus(tc.status, rpcErr, okRPC, raw); got != antigravityAICodeHTTPStatusUnauthorized {
					t.Fatalf("classifyAntigravityAICodeProbeStatus(%s) = %v, want Unauthorized", tc.name, got)
				}
			})
		}

		strictCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_401_expired_plus_account_suspended",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`,
			},
			{
				name:   "http_401_tos_violation_plus_expired",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_401_account_suspended_only",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`,
			},
			{
				name:   "http_403_access_token_expired_only",
				status: http.StatusForbidden,
				body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_403_wire_with_rpc_401_access_token_expired",
				status: http.StatusForbidden,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_429_access_token_expired",
				status: http.StatusTooManyRequests,
				body:   `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_402_access_token_expired",
				status: http.StatusPaymentRequired,
				body:   `{"error":{"code":402,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_200_inband_403_access_token_expired",
				status: http.StatusOK,
				body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
		}
		for _, tc := range strictCases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.body)
				rpcErr, okRPC := parseAntigravityGoogleRPCError(raw)
				if !okRPC || !rpcErr.HasStrictDenial {
					t.Fatalf("parseAntigravityGoogleRPCError(%s) = (%+v, %v), want ok=true HasStrictDenial=true", tc.name, rpcErr, okRPC)
				}
				if got := classifyAntigravityAICodeProbeStatus(tc.status, rpcErr, okRPC, raw); got != antigravityAICodeHTTPStatusStrictDenial {
					t.Fatalf("classifyAntigravityAICodeProbeStatus(%s) = %v, want StrictDenial", tc.name, got)
				}
			})
		}

		// End-to-end: fetchConfig 401 with ONLY ACCESS_TOKEN_EXPIRED evicts the expired cached
		// downscoped token, does not publish a catalog for the rejected token, and
		// succeeds after re-minting a fresh token on the next probe.
		t.Run("end_to_end_fetchConfig_evicts_and_remints", func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return now }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var tokenCalls, cfgCalls atomic.Int32
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := tokenCalls.Add(1)
				tok := fmt.Sprintf("aicode-tok-%d", n)
				_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"scope":%q}`, tok, agauth.AICodeScope)
			}))
			t.Cleanup(tokenSrv.Close)

			const validCfgBody = `{"availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"],"defaultExperience":"exp-flash"}}}`
			aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case antigravityAICodeFetchConfigPath:
					cfgCalls.Add(1)
					if r.Header.Get("Authorization") == "Bearer aicode-tok-1" {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`))
						return
					}
					_, _ = w.Write([]byte(validCfgBody))
				case antigravityAICodeFetchLicensesPath:
					_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-pro-tier"}]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(aicodeSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			origProdEP := antigravityAICodeProdEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			antigravityAICodeProdEndpoint = aicodeSrv.URL
			t.Cleanup(func() {
				antigravityAICodeTokenEndpoint = origTokenEP
				antigravityAICodeProdEndpoint = origProdEP
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			}
			rt := &Runtime{cfg: cfg}
			auth := &coreauth.Auth{
				ID:       "ag-home-401-expired",
				Provider: "antigravity",
				Status:   coreauth.StatusActive,
				Metadata: map[string]any{"refresh_token": "rt-401-expired"},
			}
			credKey := antigravityAICodeProbeCredentialKey(auth, "rt-401-expired")

			_, _, _, outcome1, _ := rt.probeAntigravityAICodeControlPlane(t.Context(), auth, cfg, config.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/hub/2.36.0")
			if outcome1 != antigravityAICodeProbeStrictDenial {
				t.Fatalf("first probe outcome = %v, want catalog denial", outcome1)
			}
			if isAntigravityAICodeScopeCooldown(credKey, now) {
				t.Fatal("401 ACCESS_TOKEN_EXPIRED must not arm 1h scope cooldown")
			}
			if tokCached, _, okCached := cachedAntigravityAICodeToken(credKey, now); okCached || tokCached != "" {
				t.Fatalf("expired token was not evicted from cache: (%q, %v)", tokCached, okCached)
			}

			cfgResp2, licResp2, _, outcome2, licOutcome2 := rt.probeAntigravityAICodeControlPlane(t.Context(), auth, cfg, config.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/hub/2.36.0")
			if outcome2 != antigravityAICodeProbeSuccess || cfgResp2 == nil || licOutcome2 != antigravityAICodeLicenseSuccess || licResp2 == nil {
				t.Fatalf("second probe after eviction = (%v, %v, %v, %v), want Success", cfgResp2 != nil, licResp2 != nil, outcome2, licOutcome2)
			}
			if tokenCalls.Load() != 2 || cfgCalls.Load() != 2 {
				t.Fatalf("calls = token:%d cfg:%d, want 2/2", tokenCalls.Load(), cfgCalls.Load())
			}
		})

		t.Run("end_to_end_fetchLicenses_401_expired_evicts_and_rejects_fetchConfig", func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			now := time.Date(2026, 11, 30, 15, 10, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return now }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var tokenCalls, licCalls atomic.Int32
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := tokenCalls.Add(1)
				_, _ = fmt.Fprintf(w, `{"access_token":"lic-tok-%d","expires_in":3600,"scope":%q}`, n, agauth.AICodeScope)
			}))
			t.Cleanup(tokenSrv.Close)

			const validCfgBody = `{"availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_FLASH"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"],"defaultExperience":"exp-flash"}}}`
			aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case antigravityAICodeFetchConfigPath:
					_, _ = w.Write([]byte(validCfgBody))
				case antigravityAICodeFetchLicensesPath:
					licCalls.Add(1)
					if r.Header.Get("Authorization") == "Bearer lic-tok-1" {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`))
						return
					}
					_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-ultra-tier"}]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(aicodeSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			origProdEP := antigravityAICodeProdEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			antigravityAICodeProdEndpoint = aicodeSrv.URL
			t.Cleanup(func() {
				antigravityAICodeTokenEndpoint = origTokenEP
				antigravityAICodeProdEndpoint = origProdEP
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			}
			rt := &Runtime{cfg: cfg}
			auth := &coreauth.Auth{
				ID:       "ag-home-lic-401-expired",
				Provider: "antigravity",
				Status:   coreauth.StatusActive,
				Metadata: map[string]any{"refresh_token": "rt-lic-401-expired"},
			}
			credKey := antigravityAICodeProbeCredentialKey(auth, "rt-lic-401-expired")

			cfgResp1, licResp1, _, outcome1, licOutcome1 := rt.probeAntigravityAICodeControlPlane(t.Context(), auth, cfg, config.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/hub/2.36.0")
			if outcome1 != antigravityAICodeProbeStrictDenial || cfgResp1 != nil || licResp1 != nil || licOutcome1 != antigravityAICodeLicenseNotAttempted {
				t.Fatalf("first probe = (cfg=%v lic=%v outcome=%v licOutcome=%v), want catalog denial", cfgResp1 != nil, licResp1 != nil, outcome1, licOutcome1)
			}
			if isAntigravityAICodeScopeCooldown(credKey, now) {
				t.Fatal("fetchLicenses 401 ACCESS_TOKEN_EXPIRED must not arm 1h scope cooldown")
			}
			if tokCached, _, okCached := cachedAntigravityAICodeToken(credKey, now); okCached || tokCached != "" {
				t.Fatalf("expired token was not evicted after fetchLicenses 401: (%q, %v)", tokCached, okCached)
			}

			_, licResp2, _, outcome2, licOutcome2 := rt.probeAntigravityAICodeControlPlane(t.Context(), auth, cfg, config.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/hub/2.36.0")
			if outcome2 != antigravityAICodeProbeSuccess || licOutcome2 != antigravityAICodeLicenseSuccess || licResp2 == nil {
				t.Fatalf("second probe = (lic=%v outcome=%v licOutcome=%v), want Success", licResp2 != nil, outcome2, licOutcome2)
			}
			if tokenCalls.Load() != 2 || licCalls.Load() != 2 {
				t.Fatalf("calls = token:%d lic:%d, want 2/2", tokenCalls.Load(), licCalls.Load())
			}
		})
	})

	t.Run("fetchConfig and fetchLicenses scope cooldown gated strictly on HTTP 400 and 403", func(t *testing.T) {
		nonScopeCases := []struct {
			name       string
			status     int
			body       string
			wantStatus antigravityAICodeHTTPStatus
		}{
			{
				name:       "http_500_internal_scope_message",
				status:     http.StatusInternalServerError,
				body:       `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantStatus: antigravityAICodeHTTPStatusTransientError,
			},
			{
				name:       "http_500_internal_scope_errorinfo",
				status:     http.StatusInternalServerError,
				body:       `{"error":{"code":500,"status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus: antigravityAICodeHTTPStatusTransientError,
			},
			{
				name:       "http_500_wire_with_rpc_403_scope_errorinfo",
				status:     http.StatusInternalServerError,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus: antigravityAICodeHTTPStatusTransientError,
			},
			{
				name:       "http_503_unavailable_scope_message",
				status:     http.StatusServiceUnavailable,
				body:       `{"error":{"code":503,"status":"UNAVAILABLE","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantStatus: antigravityAICodeHTTPStatusTransientError,
			},
			{
				name:       "http_200_inband_500_internal_scope_message",
				status:     http.StatusOK,
				body:       `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantStatus: antigravityAICodeHTTPStatusTransientError,
			},
			{
				name:       "http_200_inband_grpc13_internal_scope_errorinfo",
				status:     http.StatusOK,
				body:       `{"error":{"code":13,"status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus: antigravityAICodeHTTPStatusTransientError,
			},
			{
				name:       "http_401_unauthenticated_scope_message",
				status:     http.StatusUnauthorized,
				body:       `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantStatus: antigravityAICodeHTTPStatusUnauthorized,
			},
		}

		for _, tc := range nonScopeCases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.body)
				rpcErr, okRPC := parseAntigravityGoogleRPCError(raw)
				if got := classifyAntigravityAICodeProbeStatus(tc.status, rpcErr, okRPC, raw); got != tc.wantStatus {
					t.Fatalf("classifyAntigravityAICodeProbeStatus(%s) = %v, want %v", tc.name, got, tc.wantStatus)
				}

				// End-to-end fetchConfig check: must NEVER arm 1h scope cooldown.
				resetAntigravityCapabilityCache()
				t.Cleanup(resetAntigravityCapabilityCache)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				now := time.Date(2026, 11, 30, 15, 30, 0, 0, time.UTC)
				origNow := antigravityNowFunc
				antigravityNowFunc = func() time.Time { return now }
				t.Cleanup(func() { antigravityNowFunc = origNow })

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = fmt.Fprintf(w, `{"access_token":"aicode-tok","expires_in":3600,"scope":%q}`, agauth.AICodeScope)
				}))
				t.Cleanup(tokenSrv.Close)

				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write(raw)
				}))
				t.Cleanup(aicodeSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				origProdEP := antigravityAICodeProdEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				antigravityAICodeProdEndpoint = aicodeSrv.URL
				t.Cleanup(func() {
					antigravityAICodeTokenEndpoint = origTokenEP
					antigravityAICodeProdEndpoint = origProdEP
				})

				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				}
				rt := &Runtime{cfg: cfg}
				refreshTok := "rt-probe-nocooldown-" + tc.name
				auth := &coreauth.Auth{
					ID:       "ag-probe-nocooldown-" + tc.name,
					Provider: "antigravity",
					Status:   coreauth.StatusActive,
					Metadata: map[string]any{"refresh_token": refreshTok},
				}
				credKey := antigravityAICodeProbeCredentialKey(auth, refreshTok)

				_, _, _, outcome, _ := rt.probeAntigravityAICodeControlPlane(t.Context(), auth, cfg, config.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/hub/2.36.0")
				wantOutcome := antigravityAICodeProbeTransientError
				if tc.wantStatus == antigravityAICodeHTTPStatusUnauthorized {
					// An explicit authentication failure can deny the catalog without starting a scope cooldown.
					wantOutcome = antigravityAICodeProbeStrictDenial
				}
				if outcome != wantOutcome {
					t.Fatalf("probeAntigravityAICodeControlPlane(%s) outcome = %v, want %v", tc.name, outcome, wantOutcome)
				}
				if isAntigravityAICodeScopeCooldown(credKey, now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}
			})
		}

		// Positive controls: HTTP 400, HTTP 403, and HTTP 200 in-band 403/gRPC 7 still classify ScopeInsufficient.
		scopeCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_400_invalid_scope",
				status: http.StatusBadRequest,
				body:   `{"error":"invalid_scope"}`,
			},
			{
				name:   "http_403_scope_message",
				status: http.StatusForbidden,
				body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			},
			{
				name:   "http_200_inband_grpc7_scope_errorinfo",
				status: http.StatusOK,
				body:   `{"error":{"code":7,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
		}
		for _, tc := range scopeCases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.body)
				rpcErr, okRPC := parseAntigravityGoogleRPCError(raw)
				if got := classifyAntigravityAICodeProbeStatus(tc.status, rpcErr, okRPC, raw); got != antigravityAICodeHTTPStatusScopeInsufficient {
					t.Fatalf("classifyAntigravityAICodeProbeStatus(%s) = %v, want ScopeInsufficient", tc.name, got)
				}
			})
		}
	})
}

type antigravityNonVersionedTestStore struct {
	mu        sync.Mutex
	persisted *coreauth.Auth
	saves     int
	onSave    func(ctx context.Context, auth *coreauth.Auth)
}

func (s *antigravityNonVersionedTestStore) List(context.Context) ([]*coreauth.Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persisted == nil {
		return nil, nil
	}
	return []*coreauth.Auth{s.persisted.Clone()}, nil
}

func (s *antigravityNonVersionedTestStore) Save(ctx context.Context, auth *coreauth.Auth) (string, error) {
	s.mu.Lock()
	hook := s.onSave
	s.mu.Unlock()
	if hook != nil {
		hook(ctx, auth.Clone())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves++
	s.persisted = auth.Clone()
	return auth.ID, nil
}

func (s *antigravityNonVersionedTestStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persisted != nil && s.persisted.ID == id {
		s.persisted = nil
	}
	return nil
}

func (s *antigravityNonVersionedTestStore) snapshot() (*coreauth.Auth, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persisted.Clone(), s.saves
}

type hookableAntigravityEnumAdapter struct {
	*antigravityEnumTestAdapter
	onKVGet       func(ctx context.Context, key string, base func() ([]byte, bool, error)) ([]byte, bool, error)
	onKVCAS       func(ctx context.Context, key string, previous []byte, found bool, raw []byte, ttl time.Duration, base func() (bool, error)) (bool, error)
	onMutateState func(ctx context.Context, id string, mutate func(*coreauth.Auth) coreauth.StateMutation, base func() (*coreauth.Auth, error)) (*coreauth.Auth, error)
}

func (h *hookableAntigravityEnumAdapter) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if h.onKVGet != nil {
		return h.onKVGet(ctx, key, func() ([]byte, bool, error) {
			return h.antigravityEnumTestAdapter.KVGet(ctx, key)
		})
	}
	return h.antigravityEnumTestAdapter.KVGet(ctx, key)
}

func (h *hookableAntigravityEnumAdapter) KVCompareAndSwap(ctx context.Context, key string, previous []byte, found bool, raw []byte, ttl time.Duration) (bool, error) {
	if h.onKVCAS != nil {
		return h.onKVCAS(ctx, key, previous, found, raw, ttl, func() (bool, error) {
			return h.antigravityEnumTestAdapter.KVCompareAndSwap(ctx, key, previous, found, raw, ttl)
		})
	}
	return h.antigravityEnumTestAdapter.KVCompareAndSwap(ctx, key, previous, found, raw, ttl)
}

func (h *hookableAntigravityEnumAdapter) MutateAuthState(ctx context.Context, id string, mutate func(*coreauth.Auth) coreauth.StateMutation) (*coreauth.Auth, error) {
	if h.onMutateState != nil {
		return h.onMutateState(ctx, id, mutate, func() (*coreauth.Auth, error) {
			return h.antigravityEnumTestAdapter.MutateAuthState(ctx, id, mutate)
		})
	}
	return h.antigravityEnumTestAdapter.MutateAuthState(ctx, id, mutate)
}
