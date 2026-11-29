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
			ID:        "ag-v1internal-only",
			Provider:  "antigravity",
			Status:    coreauth.StatusActive,
			CreatedAt: time.Unix(100, 0),
			Metadata: map[string]any{
				"access_token":  "tok-full",
				"refresh_token": "ref-full",
				"project_id":    "proj-1",
				"base_url":      v1internalSrv.URL,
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
			body:           `[{"error":{"details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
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
				}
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
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode-downscoped","expires_in":3600}`)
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
	if gotScope != agauth.AICodeScope || gotCID != agauth.ClientID {
		t.Fatalf("token exchange scope=%q client_id=%q, want %q / %q", gotScope, gotCID, agauth.AICodeScope, agauth.ClientID)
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

	// Verify explicit 200 {"licenses":[]} clears aicodeUserTier.
	licensesBody.Store(`{"licenses":[]}`)
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	_, refreshed := rt.fetchAntigravityModelCapabilityHints(t.Context(), full)
	if refreshed.AICodeUserTier != "" || refreshed.AICodeUserTierEndpoint != "" {
		t.Fatalf("explicit empty licenses did not clear userTier: tier=%q ep=%q", refreshed.AICodeUserTier, refreshed.AICodeUserTierEndpoint)
	}
	// Verify token was reused from cache (still within 1h - 5m window if TTL <= 55m, or refreshed if > 55m).
	if licenseCalls.Load() != 2 {
		t.Fatalf("expected second fetchLicenses call, got %d", licenseCalls.Load())
	}
}

func TestAntigravityV1AlphaFetchLicensesGatingInAutoVsV1Alpha(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	var licenseCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
	}))
	t.Cleanup(tokenSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case antigravityAICodeFetchConfigPath:
			_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-fetch-licenses","boolValue":false}]},"availableModels":[{"modelId":"gemini-3-flash"}]}`)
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
		ID:       "ag-license-gate",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"base_url":      v1internalSrv.URL,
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
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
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
				"availableExperiences":[{"name":"exp-prod","model":{"modelId":"gemini-3-pro"}}]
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
					"availableExperiences":[{"name":"exp-preprod","model":{"modelId":"gemini-3-pro"}}]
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
		ID:       "ag-preprod-test",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"base_url":      v1internalSrv.URL,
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
	t.Run("scope insufficient triggers 6h cooldown and preserves prior same-route metadata without failing v1internal", func(t *testing.T) {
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
			_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":60}`)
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
				_, _ = fmt.Fprint(w, `[{"error":{"code":7,"status":"PERMISSION_DENIED","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`)
				return
			}
			_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},"availableExperiences":[{"name":"exp-cached","model":{"modelId":"gemini-3-flash"}}]}`)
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
			ID:       "ag-scope-cooldown",
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "tok-1",
				"refresh_token": "ref-1",
				"base_url":      v1internalSrv.URL,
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

		// Expire both capability cache (3h TTL) and downscoped token (60s TTL); next call gets HTTP 200 in-band RPC scope error -> 6h cooldown, preserves prior metadata, v1internal succeeds.
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		scopeFailMode.Store(1)
		_, h2 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if _, ok := h2.ModelIDs["gemini-3-flash"]; !ok || !h2.AICodeFlagsLoaded || h2.AICodeExperiences["gemini-3-flash"] != "exp-cached" {
			t.Fatalf("scope cooldown should preserve prior metadata and keep v1internal catalog: %+v", h2)
		}
		if tokenCalls.Load() != 2 || configCalls.Load() != 2 {
			t.Fatalf("step 2 expected 2 token and 2 config calls, got %d / %d", tokenCalls.Load(), configCalls.Load())
		}

		// Expire capability cache again (3h+1m later), still inside the 6h scope cooldown window: zero additional token/config calls, still preserves metadata!
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		_, h3 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if tokenCalls.Load() != 2 || configCalls.Load() != 2 {
			t.Fatalf("cooldown bypassed: tokenCalls=%d/2 configCalls=%d/2", tokenCalls.Load(), configCalls.Load())
		}
		if !h3.AICodeFlagsLoaded || h3.AICodeExperiences["gemini-3-flash"] != "exp-cached" {
			t.Fatalf("during cooldown metadata was lost: %+v", h3)
		}

		// Advance past the remaining 6h cooldown and capability cache TTL: retries and succeeds.
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		scopeFailMode.Store(0)
		_, h4 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
		if tokenCalls.Load() != 3 || configCalls.Load() != 3 || !h4.AICodeFlagsLoaded {
			t.Fatalf("after 6h cooldown did not retry: tokenCalls=%d want 3, configCalls=%d want 3", tokenCalls.Load(), configCalls.Load())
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
			ID:       "ag-no-refresh",
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "tok-1", "base_url": v1internalSrv.URL},
		}
		_, hNoRef := rt.fetchAntigravityModelCapabilityHints(t.Context(), noRefresh)
		if _, ok := hNoRef.ModelIDs["gemini-3-flash"]; !ok {
			t.Fatalf("expected v1internal catalog for no-refresh auth, got %+v", hNoRef)
		}

		tosAuth := &coreauth.Auth{
			ID:       "ag-tos-violation",
			Provider: "antigravity",
			Disabled: false,
			Status:   coreauth.StatusError,
			Metadata: map[string]any{
				"access_token":  "tok-2",
				"refresh_token": "ref-2",
				"tos_violation": true,
				"base_url":      v1internalSrv.URL,
			},
		}
		if !skipAntigravityAICodeProbeForTOS(tosAuth, rt.cfg) {
			t.Fatalf("expected skipAntigravityAICodeProbeForTOS to return true for TOS-violated auth")
		}
		_, hTOS := rt.fetchAntigravityModelCapabilityHints(t.Context(), tosAuth)
		if _, ok := hTOS.ModelIDs["gemini-3-flash"]; !ok {
			t.Fatalf("expected v1internal catalog for TOS auth, got %+v", hTOS)
		}

		if v1internalCalls.Load() != 2 {
			t.Fatalf("expected 2 v1internal probes to execute, got %d", v1internalCalls.Load())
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
			_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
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
				_, _ = fmt.Fprint(w, `{"licenses":[]}`)
				return
			}
			if allDisabled.Load() {
				_, _ = fmt.Fprint(w, `{"availableExperiences":[{"name":"exp-dis","model":{"modelId":"gemini-3-flash","disabled":true},"surfaceConfig":{"disabled":true}}]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"availableExperiences":[{"name":"exp-ok","model":{"modelId":"gemini-3-flash"}}]}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

		const id = "ag-auth-empty"
		full := &coreauth.Auth{
			ID:        id,
			Provider:  "antigravity",
			Status:    coreauth.StatusActive,
			CreatedAt: time.Unix(400, 0),
			Metadata: map[string]any{
				"access_token":  "tok-1",
				"refresh_token": "ref-1",
				"base_url":      v1internalSrv.URL,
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

		// Now v1internal fails and v1alpha returns all-disabled catalog -> must revoke stale models and write {"models":{}}.
		now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
		v1internalDown.Store(true)
		allDisabled.Store(true)
		rt.probeAndRegisterAntigravityModels(t.Context(), full, "antigravity")

		if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
			t.Fatalf("expected stale models to be revoked, got %d models", len(got))
		}
		if !ojson.GetBytes(adapter.raw, "models").IsObject() {
			t.Fatalf("expected KV models to be JSON object {}, got %s", adapter.raw)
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
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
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
			"availableModels": [{"modelId": "gemini-3-flash"}]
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
		Attributes: map[string]string{
			"quota_project": "proj-a",
		},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"base_url":      v1internalSrv.URL,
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
	wantKey := fmt.Sprintf("%s%x:%s", antigravityModelEnumKeyPrefix, sha256.Sum256([]byte(id)), antigravityModelEnumScope(full))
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
		ID:       "ag-fp-projectid-kv",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"projectId":     "my-project",
			"base_url":      v1internalSrv.URL,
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
		Metadata: map[string]any{
			"access_token":  "tok-grant-1",
			"refresh_token": "ref-grant-1",
			"project_id":    "proj-shared",
			"base_url":      v1internalSrv.URL,
		},
	}
	grant2 := &coreauth.Auth{
		ID:                        id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		Metadata: map[string]any{
			"access_token":  "tok-grant-2",
			"refresh_token": "ref-grant-2",
			"project_id":    "proj-shared",
			"base_url":      v1internalSrv.URL,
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
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":36000}`)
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
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},"availableExperiences":[{"name":"exp-pro","model":{"modelId":"gemini-3-pro"}}]}`)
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
		ID:       "ag-malformed-json-types",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"base_url":      v1internalSrv.URL,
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
	if h2.AICodeUserTier != "pro-tier" {
		t.Fatalf("step 2a malformed licenses:{} cleared prior tier, got %q", h2.AICodeUserTier)
	}

	// Step 2b: Malformed {"licenses":[false]} must preserve verified same-endpoint pro-tier.
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	licenseMode.Store(3)
	_, h2b := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h2b.AICodeUserTier != "pro-tier" {
		t.Fatalf("step 2b malformed licenses:[false] cleared prior tier, got %q", h2b.AICodeUserTier)
	}

	// Step 3: Explicit empty {"licenses":[]} clears prior tier.
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	licenseMode.Store(2)
	_, h3 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h3.AICodeUserTier != "" || h3.AICodeUserTierEndpoint != "" {
		t.Fatalf("step 3 explicit licenses:[] did not clear tier: tier=%q ep=%q", h3.AICodeUserTier, h3.AICodeUserTierEndpoint)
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

	// Step 5: v1internal down + explicit empty arrays [] revokes cached models authoritatively.
	now = now.Add(antigravityCapabilityCacheTTL + time.Minute)
	configMode.Store(3)
	_, h5 := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if h5.ModelIDs == nil || len(h5.ModelIDs) != 0 {
		t.Fatalf("step 5 explicit empty arrays should produce non-nil empty ModelIDs, got %#v", h5.ModelIDs)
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

	var preprodCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
	}))
	t.Cleanup(tokenSrv.Close)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)
	prodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		},
	}
	auth := &coreauth.Auth{
		ID:       "ag-dup-flags",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"base_url":      v1internalSrv.URL,
		},
	}
	_, hints := rt.fetchAntigravityModelCapabilityHints(t.Context(), auth)
	if preprodCalls.Load() != 0 {
		t.Fatalf("expected zero preprod calls on conflicting duplicate flags, got %d", preprodCalls.Load())
	}
	if hints.AICodeFlagsLoaded || hints.AICodeExperimentFlags[antigravityAICodeFlagUsePreprodEndpoint] {
		t.Fatalf("conflicting duplicate flags must not publish preprod=true or loaded=true: %+v", hints)
	}
	if _, ok := hints.ModelIDs["gemini-3-flash"]; !ok {
		t.Fatalf("v1internal fallback should still succeed: %+v", hints)
	}
}

func TestAntigravityInvalidQuotaProjectAttrFallsBackConsistentlyForProbeAndLookup(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	t.Setenv("USE_AICODE", "")

	var gotQuotaHeader atomic.Value
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
	}))
	t.Cleanup(tokenSrv.Close)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)
	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuotaHeader.Store(r.Header.Get("X-Goog-User-Project"))
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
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
		Attributes: map[string]string{
			"quota_project": "projects/",
		},
		Metadata: map[string]any{
			"access_token":  "tok-1",
			"refresh_token": "ref-1",
			"quota_project": "proj-a",
			"base_url":      v1internalSrv.URL,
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
			Metadata: map[string]any{
				"project_id": full.Metadata["project_id"],
				"base_url":   full.Metadata["base_url"],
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
		Metadata: map[string]any{
			"access_token":  "tok-grant-1",
			"refresh_token": "ref-grant-1",
			"project_id":    "proj-1",
			"base_url":      v1internalSrv.URL,
		},
	}
	grant2 := &coreauth.Auth{
		ID:                        id,
		Index:                     id,
		Provider:                  "antigravity",
		Status:                    coreauth.StatusActive,
		CredentialIdentityVersion: 1,
		Metadata: map[string]any{
			"access_token":  "tok-grant-2",
			"refresh_token": "ref-grant-2",
			"project_id":    "proj-1",
			"base_url":      v1internalSrv.URL,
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
		Metadata: map[string]any{
			"access_token":  "tok-full-grant-1",
			"refresh_token": "ref-full-grant-1",
			"project_id":    "proj-tokenless",
			"base_url":      v1internalSrv.URL,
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
		Metadata: map[string]any{
			"project_id": "proj-tokenless",
			"base_url":   v1internalSrv.URL,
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
		Metadata: map[string]any{
			"access_token":  "",
			"refresh_token": "",
			"project_id":    "proj-tokenless",
			"base_url":      v1internalSrv.URL,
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
			Metadata: map[string]any{
				"project_id": full.Metadata["project_id"],
				"base_url":   full.Metadata["base_url"],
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
		Metadata: map[string]any{
			"access_token":  "tok-grant-1",
			"refresh_token": "ref-grant-1",
			"project_id":    "proj-pending",
			"base_url":      v1internalSrv.URL,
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
			Metadata: map[string]any{
				"project_id": full.Metadata["project_id"],
				"base_url":   full.Metadata["base_url"],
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
			Metadata: map[string]any{
				"access_token":  "tok-cold-grant-a",
				"refresh_token": "ref-cold-grant-a",
				"project_id":    "proj-cold",
				"base_url":      v1internalSrv.URL,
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
					Metadata: map[string]any{
						"access_token":  "tok-dr-grant-a-" + name,
						"refresh_token": "ref-dr-grant-a-" + name,
						"project_id":    "proj-dr",
						"base_url":      v1internalSrv.URL,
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
				_, _ = fmt.Fprint(w, `{"access_token":"tok-aicode","expires_in":3600}`)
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
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
			}))
			t.Cleanup(aicodeSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
			t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

			meta := maps.Clone(tc.meta)
			meta["base_url"] = v1internalSrv.URL
			auth := &coreauth.Auth{
				ID:         "ag-nested-qp-" + tc.name,
				Index:      "ag-nested-qp-" + tc.name,
				Provider:   "antigravity",
				Status:     coreauth.StatusActive,
				CreatedAt:  time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC),
				Attributes: maps.Clone(tc.attrs),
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
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-minted-tok","expires_in":3600}`)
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
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-for-%s","expires_in":3600}`, rtVal)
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
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
	}))
	t.Cleanup(defaultProdSrv.Close)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"tok-safe-fallback","expires_in":3600}`)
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

	// Invalid Attributes["base_url"] (http://) MUST be skipped so valid Metadata["base_url"] (https://) wins,
	// while http://businessaicode.googleapis.com stays excluded from v1internal CCPA probes.
	fallbackAuth := &coreauth.Auth{
		ID:         "ag-base-url-scan-1",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
	}
	if got, ok := resolveAntigravityExplicitAICodeBaseURL(fallbackAuth); !ok || got != "https://businessaicode.googleapis.com" {
		t.Fatalf("resolveAntigravityExplicitAICodeBaseURL(http attr + https meta) = (%q, %v), want (https://businessaicode.googleapis.com, true)", got, ok)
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

	// Scan continues across Metadata["baseUrl"], Attributes["base_urls"], and Metadata["base_urls"].
	multiSlotAuth := &coreauth.Auth{
		ID:       "ag-base-url-multislot",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":  "https://businessaicode.googleapis.com\r\n",
			"base_urls": "http://aicode.googleapis.com,https://evil.example.com",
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
		_, _ = fmt.Fprint(w, `{"access_token":"tok-legacy-qp","expires_in":3600}`)
	}))
	t.Cleanup(tokenSrv.Close)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)
	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader.Store(r.Header.Get("X-Goog-User-Project"))
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
	}))
	t.Cleanup(aicodeSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeSrv.URL)

	// Credential with ONLY Metadata["quotaProject"] = "proj-legacy" must resolve to "proj-legacy"
	// identically across Home model probe (header + routeFingerprint), SanitizeAuthForDownstream, and CPA.
	auth := &coreauth.Auth{
		ID:       "ag-only-quotaProject-legacy",
		Index:    "ag-only-quotaProject-legacy",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "tok-legacy",
			"refresh_token": "ref-legacy",
			"quotaProject":  "proj-legacy",
			"base_url":      v1internalSrv.URL,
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
					"client_model_enum_name": "MODEL_TOP_ENUM",
					"surface_config": {"client_model_enum_name": "MODEL_SC_ENUM", "disabled": false},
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
		if hints.modelEnums["m-exp"] != "MODEL_SC_ENUM" {
			t.Fatalf("modelEnums = %+v, want m-exp->MODEL_SC_ENUM", hints.modelEnums)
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
