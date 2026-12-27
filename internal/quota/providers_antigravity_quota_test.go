package quota

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	antigravityauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
)

func TestParseAntigravityWindowsWeeklyOnly(t *testing.T) {
	now := time.Date(2026, 7, 22, 3, 0, 0, 0, time.UTC)
	windows, errParse := parseAntigravityWindows([]byte(`{
		"groups": [
			{"displayName":"Gemini models","buckets":[
				{"bucketId":"gemini-5h","disabled":true,"remainingFraction":0.5},
				{"bucketId":"gemini-weekly","remainingFraction":0.8,"resetTime":"2026-07-27T00:00:00Z"},
				{"bucketId":"gemini-image-5h","remainingFraction":0.2}
			]},
			{"displayName":"Claude and GPT models","buckets":[
				{"bucketId":"3p-5h"},
				{"bucketId":"3p-5h","remainingFraction":1.2},
				{"bucketId":"3p-weekly","remainingFraction":0.6,"resetTime":"2026-07-27T00:00:00Z"}
			]}
		],
		"models": {"chat_20706":{"displayName":"Internal completion model","quotaInfo":{"remainingFraction":0.01}}}
	}`), now)
	if errParse != nil {
		t.Fatalf("parseAntigravityWindows() error = %v", errParse)
	}
	if len(windows) != 2 || !antigravityQuotaGroupsComplete(windows) {
		t.Fatalf("weekly-only windows = %+v, want two complete weekly buckets", windows)
	}
	for index, expected := range []struct {
		id      string
		scopeID string
		label   string
		ratio   float64
	}{
		{id: "antigravity-gemini-weekly", scopeID: "gemini", label: "Gemini models", ratio: 0.8},
		{id: "antigravity-3p-weekly", scopeID: "third-party", label: "Claude and GPT models", ratio: 0.6},
	} {
		window := windows[index]
		if window.ID != expected.id || window.ScopeID == nil || *window.ScopeID != expected.scopeID || window.Label == nil || *window.Label != expected.label {
			t.Fatalf("weekly window %d identity = %+v", index, window)
		}
		if window.PeriodUnit != "week" || window.PeriodValue == nil || *window.PeriodValue != 1 || window.WindowSeconds == nil || *window.WindowSeconds != 7*24*60*60 {
			t.Fatalf("weekly window %d period = %+v", index, window)
		}
		if window.RemainingRatio == nil || *window.RemainingRatio != expected.ratio {
			t.Fatalf("weekly window %d ratio = %+v", index, window.RemainingRatio)
		}
	}
}

func TestParseAntigravityWindowsProUsesFourStableBuckets(t *testing.T) {
	now := time.Date(2026, 7, 22, 3, 0, 0, 0, time.UTC)
	windows, errParse := parseAntigravityWindows([]byte(`{
		"groups": [
			{"displayName":"Claude and GPT models","buckets":[
				{"bucketId":"3p-weekly","remainingFraction":0.9},
				{"bucketId":"3p-5h","remainingFraction":0.4}
			]},
			{"displayName":"Gemini models","buckets":[
				{"bucketId":"gemini-weekly","remainingFraction":0.7},
				{"bucketId":"gemini-5h","remainingFraction":0.3}
			]}
		]
	}`), now)
	if errParse != nil {
		t.Fatalf("parseAntigravityWindows() error = %v", errParse)
	}
	wantIDs := []string{
		"antigravity-gemini-5h",
		"antigravity-3p-5h",
		"antigravity-gemini-weekly",
		"antigravity-3p-weekly",
	}
	if len(windows) != len(wantIDs) || !antigravityQuotaGroupsComplete(windows) {
		t.Fatalf("pro windows = %+v, want four complete stable buckets", windows)
	}
	for index, window := range windows {
		if window.ID != wantIDs[index] || window.Priority != index {
			t.Fatalf("pro window %d = %+v", index, window)
		}
	}
}

func TestParseAntigravityWindowsAcceptsFlexibleFractionsAndSkipsMalformedBuckets(t *testing.T) {
	now := time.Date(2026, 7, 22, 3, 30, 0, 0, time.UTC)
	windows, errParse := parseAntigravityWindows([]byte(`{
		"groups": [
			{"displayName":"Gemini models","buckets":[
				"invalid-bucket",
				{"bucketId":"gemini-5h","remainingFraction":"40%"},
				{"bucketId":"gemini-weekly","remainingFraction":"0.8"},
				{"bucketId":"gemini-weekly","remainingFraction":{"unexpected":1}}
			]},
			{"displayName":"Claude and GPT models","buckets":[
				{"bucketId":"3p-5h","remainingFraction":"not-a-number"},
				{"bucketId":"3p-weekly","remainingFraction":0.6}
			]}
		]
	}`), now)
	if errParse != nil {
		t.Fatalf("parseAntigravityWindows() error = %v", errParse)
	}
	if len(windows) != 3 || !antigravityQuotaGroupsComplete(windows) {
		t.Fatalf("flexible fraction windows = %+v", windows)
	}
	if windows[0].ID != "antigravity-gemini-5h" || windows[0].RemainingRatio == nil || *windows[0].RemainingRatio != 0.4 {
		t.Fatalf("percentage fraction = %+v", windows[0])
	}
	if windows[1].ID != "antigravity-gemini-weekly" || windows[1].RemainingRatio == nil || *windows[1].RemainingRatio != 0.8 {
		t.Fatalf("numeric string fraction = %+v", windows[1])
	}
	if windows[2].ID != "antigravity-3p-weekly" {
		t.Fatalf("malformed bucket was not omitted independently: %+v", windows)
	}
}

func TestCollectorAntigravityPrimaryWindowsKeepEveryWindowWhenFiveHourBucketMissing(t *testing.T) {
	repo := newCollectorTestRepository(t)
	now := time.Date(2026, 7, 22, 4, 0, 0, 0, time.UTC)
	seedCollectorProviderAuth(t, repo, "antigravity-asymmetric", "antigravity", map[string]any{
		"type": "antigravity", "access_token": "ag-secret", "project_id": "project-123",
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"groups": [
				{"displayName":"Gemini models","buckets":[
					{"bucketId":"gemini-5h","remainingFraction":0.4},
					{"bucketId":"gemini-weekly","remainingFraction":0.7}
				]},
				{"displayName":"Claude and GPT models","buckets":[
					{"bucketId":"3p-5h","disabled":true,"remainingFraction":0.5},
					{"bucketId":"3p-weekly","remainingFraction":0.8}
				]}
			]
		}`))
	}))
	defer server.Close()

	collector := NewCollector(repo, Options{
		Owner: "home-a", Now: func() time.Time { return now }, AntigravityURLs: []string{server.URL},
	})
	collector.collect(context.Background())

	item, errGet := repo.GetQuotaCredential(context.Background(), "antigravity-asymmetric", now.Add(time.Minute))
	if errGet != nil {
		t.Fatalf("GetQuotaCredential() error = %v", errGet)
	}
	if item.CollectionStatus != "success" || len(item.Windows) != 3 || item.WindowCount != 3 || len(item.PrimaryWindows) != 3 {
		t.Fatalf("unexpected asymmetric quota snapshot: %+v", item)
	}
	if item.PrimaryWindows[0].ID != "antigravity-gemini-5h" || item.PrimaryWindows[1].ID != "antigravity-gemini-weekly" || item.PrimaryWindows[2].ID != "antigravity-3p-weekly" {
		t.Fatalf("primary windows did not keep every current window: %+v", item.PrimaryWindows)
	}
}

func TestCollectorAntigravityIncompleteResponseRetainsLastKnownWindows(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "only five hour buckets",
			body: `{"groups":[{"buckets":[{"bucketId":"gemini-5h","remainingFraction":0.2}]},{"buckets":[{"bucketId":"3p-5h","remainingFraction":0.3}]}]}`,
		},
		{
			name: "missing third party weekly",
			body: `{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.2}]},{"buckets":[{"bucketId":"3p-5h","remainingFraction":0.3}]}]}`,
		},
		{
			name: "missing gemini weekly",
			body: `{"groups":[{"buckets":[{"bucketId":"gemini-5h","remainingFraction":0.2}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.3}]}]}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repo := newCollectorTestRepository(t)
			now := time.Date(2026, 7, 22, 5, 0, 0, 0, time.UTC)
			credentialID := "antigravity-incomplete-" + quotaIDSlug(test.name)
			seedCollectorProviderAuth(t, repo, credentialID, "antigravity", map[string]any{
				"type": "antigravity", "access_token": "ag-secret", "project_id": "project-123",
			})
			oldObservedAt := now.Add(-time.Hour)
			oldExpiresAt := now.Add(-time.Minute)
			oldWindows, errParse := parseAntigravityWindows([]byte(`{
				"groups": [
					{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
					{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.6}]}
				]
			}`), oldObservedAt)
			if errParse != nil {
				t.Fatalf("parseAntigravityWindows() error = %v", errParse)
			}
			version := cluster.QuotaSnapshotVersion("antigravity")
			_, errSeed := repo.UpsertQuotaSnapshot(context.Background(), cluster.QuotaSnapshotWrite{
				CredentialID: credentialID, QuotaStatus: "healthy", CollectionStatus: "success", Source: "active_probe",
				ObservedAt: &oldObservedAt, ExpiresAt: &oldExpiresAt, LastSuccessAt: &oldObservedAt, NextProbeAt: &oldExpiresAt,
				ParserVersion: version, CollectorVersion: version, ReplaceWindows: true, Windows: oldWindows,
			})
			if errSeed != nil {
				t.Fatalf("seed snapshot: %v", errSeed)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()

			collector := NewCollector(repo, Options{
				Owner: "home-a", Now: func() time.Time { return now }, AntigravityURLs: []string{server.URL},
			})
			collector.collect(context.Background())

			item, errGet := repo.GetQuotaCredential(context.Background(), credentialID, now)
			if errGet != nil {
				t.Fatalf("GetQuotaCredential() error = %v", errGet)
			}
			if item.QuotaStatus != "healthy" || item.CollectionStatus != "failed" || len(item.Windows) != 2 {
				t.Fatalf("incomplete response replaced last-known windows: %+v", item)
			}
			if item.Error == nil || item.Error.Code != "UPSTREAM_RESPONSE_INVALID" || !item.Error.Retryable {
				t.Fatalf("unexpected incomplete response error: %+v", item.Error)
			}
			if item.Windows[0].ID != "antigravity-gemini-weekly" || item.Windows[1].ID != "antigravity-3p-weekly" {
				t.Fatalf("last-known windows changed after incomplete response: %+v", item.Windows)
			}
		})
	}
}

func TestProbeAntigravityUsesRequestUserAgent(t *testing.T) {
	const body = `{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}`
	tests := []struct {
		name string
		auth *coreauth.Auth
		want string
	}{
		{
			name: "default hub user agent",
			auth: &coreauth.Auth{Provider: "antigravity", Metadata: map[string]any{"access_token": "ag-secret", "project_id": "project-123"}},
			want: sdkgrant.AntigravityRequestUserAgent(""),
		},
		{
			name: "configured metadata user agent",
			auth: &coreauth.Auth{Provider: "antigravity", Metadata: map[string]any{
				"access_token": "ag-secret", "project_id": "project-123",
				"user_agent": "antigravity/hub/1.23.2 windows/amd64 google-api-nodejs-client/10.3.0",
			}},
			want: "antigravity/hub/1.23.2 windows/amd64",
		},
		{
			name: "configured attribute user agent wins",
			auth: &coreauth.Auth{Provider: "antigravity", Attributes: map[string]string{"user_agent": "antigravity/hub/2.30.0 darwin/arm64"}, Metadata: map[string]any{
				"access_token": "ag-secret", "project_id": "project-123", "user_agent": "antigravity/1.11.5 windows/amd64",
			}},
			want: "antigravity/hub/2.30.0 darwin/arm64",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var gotUserAgent string
			collector := NewCollector(newCollectorTestRepository(t), Options{
				AntigravityURLs: []string{"https://antigravity.invalid/quota"},
				HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
					return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
						gotUserAgent = request.Header.Get("User-Agent")
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
					})}, nil
				},
			})
			if _, failure := collector.probeAntigravity(context.Background(), test.auth); failure != nil {
				t.Fatalf("probeAntigravity() failure = %+v", failure)
			}
			if gotUserAgent != test.want {
				t.Fatalf("User-Agent = %q, want %q", gotUserAgent, test.want)
			}
		})
	}
}

func TestProbeAntigravityFallbacksShareDeadline(t *testing.T) {
	const probeTimeout = 80 * time.Millisecond
	var attempts atomic.Int32
	collector := NewCollector(newCollectorTestRepository(t), Options{
		ProbeTimeout: probeTimeout,
		AntigravityURLs: []string{
			"https://antigravity.invalid/one",
			"https://antigravity.invalid/two",
			"https://antigravity.invalid/three",
		},
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				attempts.Add(1)
				<-request.Context().Done()
				return nil, request.Context().Err()
			})}, nil
		},
	})
	auth := &coreauth.Auth{Provider: "antigravity", Metadata: map[string]any{
		"access_token": "ag-secret", "project_id": "project-123",
	}}
	startedAt := time.Now()
	_, failure := collector.probeAntigravity(context.Background(), auth)
	elapsed := time.Since(startedAt)
	if failure == nil || failure.code != "UPSTREAM_UNAVAILABLE" {
		t.Fatalf("probeAntigravity() failure = %+v", failure)
	}
	if attempts.Load() != 1 {
		t.Fatalf("fallback attempts after shared deadline = %d, want 1", attempts.Load())
	}
	if elapsed >= 2*probeTimeout {
		t.Fatalf("shared fallback deadline elapsed = %v, want less than %v", elapsed, 2*probeTimeout)
	}
}

func TestParseAntigravitySubscriptionPlans(t *testing.T) {
	for _, test := range []struct {
		name    string
		body    string
		plan    string
		premium bool
		invalid bool
	}{
		{
			name:    "paid ultra overrides free current tier",
			body:    `{"currentTier":{"id":"free-tier","name":"Antigravity"},"paidTier":{"id":"g1-ultra-tier","name":"Google AI Ultra"}}`,
			plan:    "Ultra",
			premium: true,
		},
		{
			name:    "paid ultra lite",
			body:    `{"current_tier":{"id":"free-tier"},"paid_tier":{"id":"g1-ultra-lite-tier","name":"Google AI Ultra Lite"}}`,
			plan:    "Ultra Lite",
			premium: true,
		},
		{
			name:    "paid pro",
			body:    `{"currentTier":{"id":"free-tier","name":"Antigravity"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`,
			plan:    "Pro",
			premium: false,
		},
		{
			name:    "free current tier without paid tier",
			body:    `{"currentTier":{"id":"free-tier","name":"Antigravity"}}`,
			plan:    "Free",
			premium: false,
		},
		{
			name:    "unknown tier falls back to tier name",
			body:    `{"paidTier":{"id":"g1-enterprise-tier","name":"Enterprise Plus"}}`,
			plan:    "Enterprise Plus",
			premium: false,
		},
		{
			name:    "unknown tier without name falls back to tier id",
			body:    `{"currentTier":{"id":"custom-tier"}}`,
			plan:    "custom-tier",
			premium: false,
		},
		{
			name: "missing tier metadata clears plan",
			body: `{"cloudaicompanionProject":"project-123"}`,
			plan: "",
		},
		{
			name:    "in-band error rejected",
			body:    `{"error":{"code":500,"message":"internal"}}`,
			invalid: true,
		},
		{
			name:    "invalid json rejected",
			body:    `invalid`,
			invalid: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, errParse := parseAntigravitySubscriptionPlan([]byte(test.body))
			if test.invalid {
				if errParse == nil {
					t.Fatalf("parseAntigravitySubscriptionPlan() succeeded with %+v, want error", plan)
				}
				return
			}
			if errParse != nil {
				t.Fatalf("parseAntigravitySubscriptionPlan() error = %v", errParse)
			}
			if test.plan == "" {
				if plan != nil {
					t.Fatalf("plan = %+v, want nil", plan)
				}
				return
			}
			if plan == nil || plan.Name != test.plan || plan.Premium != test.premium {
				t.Fatalf("plan = %+v, want %q premium=%v", plan, test.plan, test.premium)
			}
		})
	}
}

func TestCollectorAntigravityPersistsSubscriptionPlanAndPreservesOnPartialFailure(t *testing.T) {
	const quotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-5h","remainingFraction":0.8},{"bucketId":"gemini-weekly","remainingFraction":0.9}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-5h","remainingFraction":0.7},{"bucketId":"3p-weekly","remainingFraction":0.85}]}
		]
	}`
	repo := newCollectorTestRepository(t)
	now := time.Date(2026, 7, 22, 6, 0, 0, 0, time.UTC)
	seedCollectorProviderAuth(t, repo, "antigravity-plan", "antigravity", map[string]any{
		"type": "antigravity", "access_token": "ag-secret", "project_id": "project-123",
	})

	var codeAssistStatus atomic.Int32
	codeAssistStatus.Store(http.StatusOK)
	var codeAssistBody atomic.Value
	codeAssistBody.Store(`{"currentTier":{"id":"free-tier","name":"Antigravity"},"paidTier":{"id":"g1-ultra-tier","name":"Google AI Ultra"}}`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/quota":
			_, _ = w.Write([]byte(quotaBody))
		case "/loadCodeAssist":
			raw, _ := io.ReadAll(request.Body)
			const wantBody = `{"metadata":{"ideType":"ANTIGRAVITY"},"mode":"FULL_ELIGIBILITY_CHECK"}`
			if strings.TrimSpace(string(raw)) != wantBody {
				t.Errorf("loadCodeAssist body = %s, want %s", string(raw), wantBody)
			}
			status := int(codeAssistStatus.Load())
			w.WriteHeader(status)
			if body, ok := codeAssistBody.Load().(string); ok {
				_, _ = w.Write([]byte(body))
			}
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()

	collector := NewCollector(repo, Options{
		Owner:                    "home-a",
		Now:                      func() time.Time { return now },
		AntigravityURLs:          []string{server.URL + "/quota"},
		AntigravityCodeAssistURL: server.URL + "/loadCodeAssist",
	})
	collector.collect(context.Background())

	first, errFirst := repo.GetQuotaCredential(context.Background(), "antigravity-plan", now.Add(time.Minute))
	if errFirst != nil {
		t.Fatalf("GetQuotaCredential(first) error = %v", errFirst)
	}
	if first.CollectionStatus != "success" || first.Plan == nil || first.Plan.Name != "Ultra" || !first.Plan.Premium {
		t.Fatalf("first snapshot = %+v, want success with Ultra premium plan", first)
	}

	now = now.Add(31 * time.Minute)
	codeAssistStatus.Store(http.StatusTooManyRequests)
	codeAssistBody.Store(`{"error":"rate limited"}`)
	accepted, errTrigger := collector.TriggerCollection(context.Background(), map[string]struct{}{"antigravity-plan": {}}, nil)
	if errTrigger != nil || accepted != 1 {
		t.Fatalf("TriggerCollection(partial) = %d, %v, want 1, nil", accepted, errTrigger)
	}
	collector.Wait()

	second, errSecond := repo.GetQuotaCredential(context.Background(), "antigravity-plan", now.Add(time.Minute))
	if errSecond != nil {
		t.Fatalf("GetQuotaCredential(second) error = %v", errSecond)
	}
	if second.CollectionStatus != "partial" || second.Plan == nil || second.Plan.Name != "Ultra" || !second.Plan.Premium || second.Error == nil || second.Error.Code != "UPSTREAM_RATE_LIMITED" {
		t.Fatalf("partial refresh snapshot = %+v, want partial with preserved Ultra plan", second)
	}

	now = now.Add(31 * time.Minute)
	codeAssistStatus.Store(http.StatusOK)
	codeAssistBody.Store(`{"currentTier":{"id":"free-tier","name":"Antigravity"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`)
	accepted, errTrigger = collector.TriggerCollection(context.Background(), map[string]struct{}{"antigravity-plan": {}}, nil)
	if errTrigger != nil || accepted != 1 {
		t.Fatalf("TriggerCollection(pro) = %d, %v, want 1, nil", accepted, errTrigger)
	}
	collector.Wait()

	third, errThird := repo.GetQuotaCredential(context.Background(), "antigravity-plan", now.Add(time.Minute))
	if errThird != nil {
		t.Fatalf("GetQuotaCredential(third) error = %v", errThird)
	}
	if third.CollectionStatus != "success" || third.Plan == nil || third.Plan.Name != "Pro" || third.Plan.Premium {
		t.Fatalf("pro refresh snapshot = %+v, want success with Pro non-premium plan", third)
	}
}

func TestAntigravityQuotaUsesCatalogGrant(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/quota" {
			t.Error("unexpected quota request for an API key")
			http.Error(w, "unexpected quota request", http.StatusForbidden)
			return
		}
		if r.PostFormValue("refresh_token") != "grant" {
			t.Error("unexpected refresh grant")
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"scoped","expires_in":3600,"scope":"%s"}`, antigravityAICodeScope)
	}))
	t.Cleanup(server.Close)
	c := NewCollector(newCollectorTestRepository(t), Options{
		AntigravityOAuthTokenURL:  server.URL,
		AntigravityURLs:           []string{server.URL + "/quota"},
		AntigravityAICodeCooldown: antigravityauth.NewAICodeCooldownRegistry(8),
	})
	t.Cleanup(c.Stop)
	auth := &coreauth.Auth{ID: "quota-grant", Provider: "antigravity", Metadata: map[string]any{
		"Token": map[string]any{"accessToken": []byte(" access "), "refreshToken": " grant "},
	}}
	if quotaAccessToken(auth) != "access" || antigravityAICodeCacheKey(auth) != antigravityauth.AICodeGrantKey(auth.ID, "grant", "") {
		t.Error("quota and catalog resolved different credentials")
	}
	token, failure, missing := c.ensureAntigravityAICodeAccessToken(t.Context(), auth)
	if token != "scoped" || failure != nil || missing || calls.Load() != 1 {
		t.Fatal("did not exchange the nested grant")
	}
	auth.Metadata = map[string]any{"access_token": "rotated", "refresh_token": "grant"}
	token, failure, missing = c.ensureAntigravityAICodeAccessToken(t.Context(), auth)
	if token != "scoped" || failure != nil || missing || calls.Load() != 1 {
		t.Fatal("same grant failed to reuse its cached token")
	}
	auth.Attributes = map[string]string{"auth_kind": coreauth.AuthKindAPIKey}
	token, failure, missing = c.ensureAntigravityAICodeAccessToken(t.Context(), auth)
	if token != "" || failure != nil || !missing || calls.Load() != 1 {
		t.Fatal("API key reused or exchanged a stale OAuth grant")
	}
	auth.Attributes["api_key"] = "static"
	delete(auth.Metadata, "access_token")
	if _, errProbe := c.probeAntigravityV1Internal(t.Context(), auth, "test-project", "test-agent", false); errProbe == nil || calls.Load() != 1 {
		t.Fatal("the quota request used an API key as a bearer token")
	}
}

func TestCollectorAntigravityV1AlphaDownscopedTokenAndEndpoints(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	repo := newCollectorTestRepository(t)
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	seedCollectorProviderAuth(t, repo, "ag-v1alpha", "antigravity", map[string]any{
		"type":          "antigravity",
		"access_token":  "legacy-access-token",
		"refresh_token": "ag-refresh-grant",
		"oauth_client":  "unified",
		"quota_project": "projects/default-cli-project",
		"project_id":    "proj-aicode-1",
	})

	wantForm := sdkgrant.AntigravityAICodeGrantFormForMetadata("ag-refresh-grant", map[string]any{"oauth_client": "unified"})
	var tokenCalls, quotaStatusCalls, licensesCalls, legacyCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenCalls.Add(1)
			if r.Method != http.MethodPost {
				t.Errorf("/token method = %s, want POST", r.Method)
			}
			if errParse := r.ParseForm(); errParse != nil {
				t.Errorf("parse token form: %v", errParse)
			}
			if r.Form.Get("grant_type") != "refresh_token" ||
				r.Form.Get("refresh_token") != "ag-refresh-grant" ||
				r.Form.Get("scope") != antigravityAICodeScope ||
				r.Form.Get("client_id") != wantForm.Get("client_id") ||
				r.Form.Get("client_secret") != wantForm.Get("client_secret") {
				t.Error("unexpected Unified AICode token form")
			}
			_, _ = w.Write([]byte(`{"access_token":"aicode-downscoped-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
		case "/v1alpha:fetchQuotaStatus":
			quotaStatusCalls.Add(1)
			if r.Method != http.MethodGet {
				t.Errorf("fetchQuotaStatus method = %s, want GET", r.Method)
			}
			if r.Header.Get("Authorization") != "Bearer aicode-downscoped-tok" {
				t.Errorf("fetchQuotaStatus Authorization = %q, want downscoped token", r.Header.Get("Authorization"))
			}
			if r.Header.Get("X-Goog-User-Project") != "proj-aicode-1" {
				t.Errorf("fetchQuotaStatus X-Goog-User-Project = %q, want proj-aicode-1", r.Header.Get("X-Goog-User-Project"))
			}
			_, _ = w.Write([]byte(`{
				"quotaSummary": {
					"groups": [
						{"displayName":"Gemini models","buckets":[
							{"bucketId":"gemini-5h","remainingFraction":0.75,"resetTime":"2026-11-27T15:00:00Z"},
							{"bucketId":"gemini-weekly","remainingFraction":0.85,"resetTime":"2026-12-04T00:00:00Z"}
						]},
						{"displayName":"Claude and GPT models","buckets":[
							{"bucketId":"3p-5h","remainingFraction":0.6,"resetTime":"2026-11-27T15:00:00Z"},
							{"bucketId":"3p-weekly","remainingFraction":0.9,"resetTime":"2026-12-04T00:00:00Z"}
						]}
					]
				}
			}`))
		case "/v1alpha:fetchLicenses":
			licensesCalls.Add(1)
			if r.Method != http.MethodGet {
				t.Errorf("fetchLicenses method = %s, want GET", r.Method)
			}
			if r.Header.Get("Authorization") != "Bearer aicode-downscoped-tok" {
				t.Errorf("fetchLicenses Authorization = %q, want downscoped token", r.Header.Get("Authorization"))
			}
			if got := r.Header.Get("X-Goog-User-Project"); got != "proj-aicode-1" {
				t.Errorf("fetchLicenses X-Goog-User-Project = %q, want proj-aicode-1", got)
			}
			_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Google AI Ultra"}]}`))
		default:
			legacyCalls.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(repo, Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		AntigravityAICodeEndpointMode:   "v1alpha",
		AntigravityOAuthTokenURL:        server.URL + "/token",
		AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
		AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
		AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
		AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
	})
	collector.collect(context.Background())

	item, errGet := repo.GetQuotaCredential(context.Background(), "ag-v1alpha", now.Add(time.Minute))
	if errGet != nil {
		t.Fatalf("GetQuotaCredential() error = %v", errGet)
	}
	if item.CollectionStatus != "success" || len(item.Windows) != 4 || item.Plan == nil || item.Plan.Name != "Ultra" || !item.Plan.Premium {
		t.Fatalf("v1alpha quota snapshot = %+v, want success with 4 windows and Ultra plan", item)
	}
	if tokenCalls.Load() != 1 || quotaStatusCalls.Load() != 1 || licensesCalls.Load() != 1 || legacyCalls.Load() != 0 {
		t.Fatalf("calls = token:%d quotaStatus:%d licenses:%d legacy:%d, want 1/1/1/0",
			tokenCalls.Load(), quotaStatusCalls.Load(), licensesCalls.Load(), legacyCalls.Load())
	}

	// Second collection within downscoped token validity must reuse cached token (0 extra /token calls).
	now = now.Add(31 * time.Minute)
	accepted, errTrigger := collector.TriggerCollection(context.Background(), map[string]struct{}{"ag-v1alpha": {}}, nil)
	if errTrigger != nil || accepted != 1 {
		t.Fatalf("TriggerCollection() = %d, %v", accepted, errTrigger)
	}
	collector.Wait()
	if tokenCalls.Load() != 1 || quotaStatusCalls.Load() != 2 || licensesCalls.Load() != 2 {
		t.Fatalf("cached token reuse failed: token:%d quotaStatus:%d licenses:%d",
			tokenCalls.Load(), quotaStatusCalls.Load(), licensesCalls.Load())
	}

	// Advancing past token expiry refreshes downscoped token.
	now = now.Add(40 * time.Minute)
	accepted, errTrigger = collector.TriggerCollection(context.Background(), map[string]struct{}{"ag-v1alpha": {}}, nil)
	if errTrigger != nil || accepted != 1 {
		t.Fatalf("TriggerCollection(expired) = %d, %v", accepted, errTrigger)
	}
	collector.Wait()
	if tokenCalls.Load() != 2 {
		t.Fatalf("expired token calls = %d, want 2", tokenCalls.Load())
	}
}

func TestCollectorAntigravityV1AlphaScopeFallbackAndCooldown(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	const legacyQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.6}]}
		]
	}`
	const legacyCodeAssistBody = `{"currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	for _, tc := range []struct {
		name            string
		tokenStatus     int
		tokenBody       string
		quotaStatusCode int
		quotaStatusBody string
		wantTokenCalls1 int32
		wantV1Alpha1    int32
	}{
		{
			name:            "invalid_scope during token minting falls back to v1internal with cooldown",
			tokenStatus:     http.StatusBadRequest,
			tokenBody:       `{"error":"invalid_scope","error_description":"Bad Request"}`,
			wantTokenCalls1: 1,
			wantV1Alpha1:    0,
		},
		{
			name:            "array-wrapped ACCESS_TOKEN_SCOPE_INSUFFICIENT on fetchQuotaStatus falls back to v1internal with cooldown",
			tokenStatus:     http.StatusOK,
			tokenBody:       `{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`,
			quotaStatusCode: http.StatusForbidden,
			quotaStatusBody: `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
			wantTokenCalls1: 1,
			wantV1Alpha1:    1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newCollectorTestRepository(t)
			now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
			credID := "ag-fallback-" + quotaIDSlug(tc.name)
			seedCollectorProviderAuth(t, repo, credID, "antigravity", map[string]any{
				"type":          "antigravity",
				"access_token":  "legacy-tok",
				"refresh_token": "old-refresh-grant",
				"project_id":    "proj-fallback",
			})

			var tokenCalls, v1alphaCalls, legacyQuotaCalls, legacyAssistCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					tokenCalls.Add(1)
					w.WriteHeader(tc.tokenStatus)
					_, _ = w.Write([]byte(tc.tokenBody))
				case "/v1alpha:fetchQuotaStatus":
					v1alphaCalls.Add(1)
					w.WriteHeader(tc.quotaStatusCode)
					_, _ = w.Write([]byte(tc.quotaStatusBody))
				case "/v1internal:retrieveUserQuotaSummary":
					legacyQuotaCalls.Add(1)
					if r.Header.Get("Authorization") != "Bearer legacy-tok" {
						t.Errorf("legacy quota Authorization = %q, want legacy-tok", r.Header.Get("Authorization"))
					}
					_, _ = w.Write([]byte(legacyQuotaBody))
				case "/v1internal:loadCodeAssist":
					legacyAssistCalls.Add(1)
					_, _ = w.Write([]byte(legacyCodeAssistBody))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			collector := NewCollector(repo, Options{
				Owner:                         "home-a",
				Now:                           func() time.Time { return now },
				AntigravityAICodeEndpointMode: "auto",
				AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
					return map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true}, true
				},
				AntigravityOAuthTokenURL:        server.URL + "/token",
				AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
				AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
				AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
				AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
			})
			collector.collect(context.Background())

			item, errGet := repo.GetQuotaCredential(context.Background(), credID, now.Add(time.Minute))
			if errGet != nil {
				t.Fatalf("GetQuotaCredential() error = %v", errGet)
			}
			if item.CollectionStatus != "success" || len(item.Windows) != 2 || item.Plan == nil || item.Plan.Name != "Pro" {
				t.Fatalf("fallback snapshot = %+v, want success with 2 windows and Pro plan", item)
			}
			if tokenCalls.Load() != tc.wantTokenCalls1 || v1alphaCalls.Load() != tc.wantV1Alpha1 || legacyQuotaCalls.Load() != 1 || legacyAssistCalls.Load() != 1 {
				t.Fatalf("round 1 calls = token:%d v1alpha:%d legacyQuota:%d legacyAssist:%d",
					tokenCalls.Load(), v1alphaCalls.Load(), legacyQuotaCalls.Load(), legacyAssistCalls.Load())
			}

			// Within scope cooldown (5m later): must bypass /token and v1alpha completely.
			now = now.Add(5 * time.Minute)
			accepted, errTrigger := collector.TriggerCollection(context.Background(), map[string]struct{}{credID: {}}, nil)
			if errTrigger != nil || accepted != 1 {
				t.Fatalf("TriggerCollection(in cooldown) = %d, %v", accepted, errTrigger)
			}
			collector.Wait()
			if tokenCalls.Load() != tc.wantTokenCalls1 || v1alphaCalls.Load() != tc.wantV1Alpha1 || legacyQuotaCalls.Load() != 2 {
				t.Fatalf("cooldown bypass failed: token:%d v1alpha:%d legacyQuota:%d",
					tokenCalls.Load(), v1alphaCalls.Load(), legacyQuotaCalls.Load())
			}

			// After cooldown expires (1h total = 5m + 56m): probes /token again.
			now = now.Add(56 * time.Minute)
			accepted, errTrigger = collector.TriggerCollection(context.Background(), map[string]struct{}{credID: {}}, nil)
			if errTrigger != nil || accepted != 1 {
				t.Fatalf("TriggerCollection(post cooldown) = %d, %v", accepted, errTrigger)
			}
			collector.Wait()
			if tokenCalls.Load() != tc.wantTokenCalls1+1 || legacyQuotaCalls.Load() != 3 {
				t.Fatalf("post-cooldown re-probe failed: token:%d legacyQuota:%d",
					tokenCalls.Load(), legacyQuotaCalls.Load())
			}
		})
	}
}

func TestParseAntigravityV1AlphaOmittedZeroRemainingFraction(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	body := []byte(`{
		"quotaSummary": {
			"groups": [
				{
					"displayName": "Gemini models",
					"buckets": [
						{"bucketId": "gemini-5h", "disabled": true},
						{"bucketId": "gemini-weekly", "resetTime": "2026-12-04T00:00:00Z"}
					]
				},
				{
					"displayName": "Claude and GPT models",
					"buckets": [
						{"bucketId": "3p-5h", "remainingFraction": "not-a-number"},
						{"bucketId": "3p-weekly", "remainingFraction": 0.45, "resetTime": "2026-12-04T00:00:00Z"}
					]
				}
			]
		}
	}`)

	windows, errParse := parseAntigravityV1AlphaWindows(body, now)
	if errParse != nil {
		t.Fatalf("parseAntigravityV1AlphaWindows() error = %v", errParse)
	}
	if len(windows) != 2 || !antigravityQuotaGroupsComplete(windows) {
		t.Fatalf("v1alpha windows = %+v, want 2 complete weekly buckets (omitted exhausted gemini-weekly + 3p-weekly)", windows)
	}
	geminiWeekly := windows[0]
	if geminiWeekly.ID != "antigravity-gemini-weekly" ||
		geminiWeekly.RemainingRatio == nil || *geminiWeekly.RemainingRatio != 0 ||
		geminiWeekly.UsedRatio == nil || *geminiWeekly.UsedRatio != 1 ||
		geminiWeekly.Remaining == nil || *geminiWeekly.Remaining != 0 ||
		geminiWeekly.Used == nil || *geminiWeekly.Used != 100 ||
		geminiWeekly.Status != "exhausted" ||
		geminiWeekly.ResetAt == nil {
		t.Fatalf("exhausted omitted gemini-weekly window = %+v, want 0%% remaining / exhausted with resetTime", geminiWeekly)
	}

	// Legacy v1internal parser must preserve unchanged behavior and still reject omitted remainingFraction.
	legacyBody := []byte(`{
		"groups": [
			{"displayName": "Gemini models", "buckets": [{"bucketId": "gemini-weekly", "resetTime": "2026-12-04T00:00:00Z"}]},
			{"displayName": "Claude and GPT models", "buckets": [{"bucketId": "3p-weekly", "remainingFraction": 0.45}]}
		]
	}`)
	legacyWindows, errLegacy := parseAntigravityWindows(legacyBody, now)
	if errLegacy != nil {
		t.Fatalf("parseAntigravityWindows() error = %v", errLegacy)
	}
	if antigravityQuotaGroupsComplete(legacyWindows) || len(legacyWindows) != 1 {
		t.Fatalf("legacy v1internal windows = %+v, want omitted remainingFraction still skipped", legacyWindows)
	}
}

func TestCollectorAntigravityV1AlphaSucceedsWithoutLegacyProjectID(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	repo := newCollectorTestRepository(t)
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	seedCollectorProviderAuth(t, repo, "ag-v1alpha-no-project-id", "antigravity", map[string]any{
		"type":          "antigravity",
		"refresh_token": "ag-refresh-no-proj",
		"quota_project": "quota-proj-only",
	})

	var gotQuotaProject, gotLicensesProject string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"aicode-tok-noproj","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
		case "/v1alpha:fetchQuotaStatus":
			gotQuotaProject = r.Header.Get("X-Goog-User-Project")
			_, _ = w.Write([]byte(`{
				"quotaSummary": {
					"groups": [
						{"displayName": "Gemini models", "buckets": [{"bucketId": "gemini-weekly", "resetTime": "2026-12-04T00:00:00Z"}]},
						{"displayName": "Claude and GPT models", "buckets": [{"bucketId": "3p-weekly", "remainingFraction": 0.75}]}
					]
				}
			}`))
		case "/v1alpha:fetchLicenses":
			gotLicensesProject = r.Header.Get("X-Goog-User-Project")
			_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-pro-tier","tierDisplayName":"Google AI Pro"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	collector := NewCollector(repo, Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		AntigravityAICodeEndpointMode:   "v1alpha",
		AntigravityOAuthTokenURL:        server.URL + "/token",
		AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
		AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
		AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
	})
	collector.collect(context.Background())

	item, errGet := repo.GetQuotaCredential(context.Background(), "ag-v1alpha-no-project-id", now.Add(time.Minute))
	if errGet != nil {
		t.Fatalf("GetQuotaCredential() error = %v", errGet)
	}
	if item.CollectionStatus != "success" || len(item.Windows) != 2 || item.Plan == nil || item.Plan.Name != "Pro" {
		t.Fatalf("v1alpha snapshot without project_id = %+v, want success with 2 windows and Pro plan", item)
	}
	if gotQuotaProject != "quota-proj-only" || gotLicensesProject != "quota-proj-only" {
		t.Fatalf("X-Goog-User-Project = (quota:%q, licenses:%q), want quota-proj-only", gotQuotaProject, gotLicensesProject)
	}

	// Verify v1internal mode still rejects a credential missing project_id.
	legacyCollector := NewCollector(repo, Options{
		Owner:                         "home-a",
		Now:                           func() time.Time { return now },
		AntigravityAICodeEndpointMode: "v1internal",
		AntigravityURLs:               []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
	})
	_, failure := legacyCollector.probeAntigravity(context.Background(), &coreauth.Auth{
		ID:       "ag-legacy-no-project-id",
		Provider: "antigravity",
		Metadata: map[string]any{"refresh_token": "r", "quota_project": "quota-proj-only"},
	})
	if failure == nil || failure.code != "PROJECT_ID_UNAVAILABLE" {
		t.Fatalf("legacy probeAntigravity without project_id failure = %+v, want PROJECT_ID_UNAVAILABLE", failure)
	}
}

func TestCollectorAntigravityAICodeCacheEvictsSingleEarliestEntry(t *testing.T) {
	collector := NewCollector(newCollectorTestRepository(t), Options{})
	baseTime := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)

	// Fill token cache to exact capacity with unexpired entries; key-0000 expires earliest.
	for i := range antigravityAICodeCacheCapacity {
		key := fmt.Sprintf("tok-%04d", i)
		collector.storeAntigravityAICodeToken(key, "val-"+key, baseTime.Add(time.Hour+time.Duration(i)*time.Second), baseTime)
	}
	collector.storeAntigravityAICodeToken("tok-new", "val-new", baseTime.Add(2*time.Hour), baseTime)

	collector.aicodeMu.Lock()
	tokenLen := len(collector.aicodeTokenCache)
	_, earliestPresent := collector.aicodeTokenCache["tok-0000"]
	_, secondPresent := collector.aicodeTokenCache["tok-0001"]
	_, newestPresent := collector.aicodeTokenCache["tok-new"]
	collector.aicodeMu.Unlock()

	if tokenLen != antigravityAICodeCacheCapacity {
		t.Fatalf("token cache len = %d, want %d", tokenLen, antigravityAICodeCacheCapacity)
	}
	if earliestPresent {
		t.Fatal("earliest-expiring token entry tok-0000 was not evicted")
	}
	if !secondPresent || !newestPresent {
		t.Fatalf("expected non-earliest entries and new entry to remain: tok-0001=%v tok-new=%v", secondPresent, newestPresent)
	}

	// Fill scope-cooldown map to exact capacity with unexpired entries; cd-0000 expires earliest.
	for i := range antigravityAICodeCacheCapacity {
		key := fmt.Sprintf("cd-%04d", i)
		collector.markAntigravityAICodeScopeMissing(key, baseTime.Add(time.Duration(i)*time.Second))
	}
	// Mark one more entry while all existing entries remain unexpired at checkNow.
	checkNow := baseTime.Add(time.Duration(antigravityAICodeCacheCapacity) * time.Second)
	collector.markAntigravityAICodeScopeMissing("cd-new", checkNow)

	collector.aicodeMu.Lock()
	cooldownLen := len(collector.aicodeScopeCooldown)
	_, cdEarliestPresent := collector.aicodeScopeCooldown["cd-0000"]
	_, cdSecondPresent := collector.aicodeScopeCooldown["cd-0001"]
	_, cdNewestPresent := collector.aicodeScopeCooldown["cd-new"]
	collector.aicodeMu.Unlock()

	if cooldownLen != antigravityAICodeCacheCapacity {
		t.Fatalf("cooldown map len = %d, want %d", cooldownLen, antigravityAICodeCacheCapacity)
	}
	if cdEarliestPresent {
		t.Fatal("earliest-expiring cooldown entry cd-0000 was not evicted")
	}
	if !cdSecondPresent || !cdNewestPresent {
		t.Fatalf("expected non-earliest cooldown entries and new entry to remain: cd-0001=%v cd-new=%v", cdSecondPresent, cdNewestPresent)
	}
}

func TestCollectorAntigravitySkipsTOSViolationCredentialsZeroTokenRequests(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	const tosBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`
	now := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)

	for _, mode := range []string{"auto", "v1alpha"} {
		t.Run("mode_"+mode, func(t *testing.T) {
			repo := newCollectorTestRepository(t)
			tosErrAuth := &coreauth.Auth{
				ID:            "ag-tos-error-" + mode,
				Index:         "ag-tos-error-" + mode,
				Label:         "ag-tos-error-" + mode,
				Provider:      "antigravity",
				Status:        coreauth.StatusError,
				StatusMessage: tosBody,
				CreatedAt:     now,
				UpdatedAt:     now,
				LastError: &coreauth.Error{
					HTTPStatus: http.StatusForbidden,
					Code:       "tos_violation",
					Message:    tosBody,
				},
				Metadata: map[string]any{
					"type":          "antigravity",
					"access_token":  "ag-access-tos",
					"refresh_token": "ag-refresh-tos",
					"project_id":    "proj-tos",
					"quota_project": "proj-tos",
				},
			}
			tosDisabledAuth := &coreauth.Auth{
				ID:        "ag-tos-disabled-" + mode,
				Index:     "ag-tos-disabled-" + mode,
				Label:     "ag-tos-disabled-" + mode,
				Provider:  "antigravity",
				Disabled:  true,
				Status:    coreauth.StatusDisabled,
				CreatedAt: now,
				UpdatedAt: now,
				Metadata: map[string]any{
					"type":            "antigravity",
					"disabled_reason": "TOS_VIOLATION",
					"access_token":    "ag-access-disabled",
					"refresh_token":   "ag-refresh-disabled",
					"project_id":      "proj-disabled",
				},
			}
			seedUsage := func(id string) {
				usagePayload := fmt.Sprintf(`{"timestamp":%q,"provider":"antigravity","auth_type":"oauth","auth_index":%q}`, now.Format(time.RFC3339Nano), id)
				if _, errAppend := repo.AppendUsageWithRuntime(context.Background(), usagePayload, cluster.UsageRuntimeMetadata{ReceivedAt: now}); errAppend != nil {
					t.Fatalf("AppendUsageWithRuntime(%s) error = %v", id, errAppend)
				}
			}
			if _, errSave := repo.UpsertAuth(context.Background(), tosErrAuth, "test"); errSave != nil {
				t.Fatalf("UpsertAuth(tosErrAuth) error = %v", errSave)
			}
			seedUsage(tosErrAuth.ID)
			if _, errSave := repo.UpsertAuth(context.Background(), tosDisabledAuth, "test"); errSave != nil {
				t.Fatalf("UpsertAuth(tosDisabledAuth) error = %v", errSave)
			}
			seedUsage(tosDisabledAuth.ID)

			var tokenCalls atomic.Int32
			var totalCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				totalCalls.Add(1)
				switch r.URL.Path {
				case "/token":
					tokenCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
				case "/v1alpha:fetchQuotaStatus":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"quotaSummary":{"groups":[{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}}`))
				case "/v1alpha:fetchLicenses":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-pro-tier","tierDisplayName":"Google AI Pro"}]}`))
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}`))
				}
			}))
			defer server.Close()

			flagEnabled := true
			collector := NewCollector(repo, Options{
				Owner:                         "home-a",
				Now:                           func() time.Time { return now },
				AntigravityAICodeEndpointMode: mode,
				AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
					return map[string]bool{antigravityAICodeFlagUseJetskiEndpoint: true}, true
				},
				AntigravitySkipRefreshOnTOSViolationProvider: func() bool { return flagEnabled },
				AntigravityOAuthTokenURL:                     server.URL + "/token",
				AntigravityAICodeQuotaStatusURL:              server.URL + "/v1alpha:fetchQuotaStatus",
				AntigravityAICodeLicensesURL:                 server.URL + "/v1alpha:fetchLicenses",
				AntigravityURLs:                              []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
			})

			// 1. Scheduled collection must skip TOS credentials with 0 outbound /token or quota requests.
			collector.collect(context.Background())
			if got := tokenCalls.Load(); got != 0 {
				t.Fatalf("scheduled collect() /token requests = %d, want 0", got)
			}
			if got := totalCalls.Load(); got != 0 {
				t.Fatalf("scheduled collect() total HTTP requests = %d, want 0", got)
			}

			// 2. TriggerCollection must accept 0 TOS credentials when flag is true.
			accepted, errTrig := collector.TriggerCollection(context.Background(), nil, nil)
			if errTrig != nil {
				t.Fatalf("TriggerCollection() error = %v", errTrig)
			}
			if accepted != 0 {
				t.Fatalf("TriggerCollection() accepted = %d, want 0", accepted)
			}

			// 3. Direct probeAntigravity and ensureAntigravityAICodeAccessToken defense-in-depth guards.
			if _, failure := collector.probeAntigravity(context.Background(), tosErrAuth); failure == nil || failure.code != "TOS_VIOLATION_SKIPPED" {
				t.Fatalf("probeAntigravity(tosErrAuth) failure = %+v, want TOS_VIOLATION_SKIPPED", failure)
			}
			if _, failure, scopeMissing := collector.ensureAntigravityAICodeAccessToken(context.Background(), tosErrAuth); failure == nil || failure.code != "TOS_VIOLATION_SKIPPED" || scopeMissing {
				t.Fatalf("ensureAntigravityAICodeAccessToken(tosErrAuth) = (failure=%+v, scopeMissing=%v), want TOS_VIOLATION_SKIPPED", failure, scopeMissing)
			}
			if got := tokenCalls.Load(); got != 0 {
				t.Fatalf("after direct guard checks /token requests = %d, want 0", got)
			}

			// 4. Non-TOS HTTP 500 credential mentioning "TOS_VIOLATION" must NOT be skipped.
			http500Auth := &coreauth.Auth{
				ID:            "ag-500-text-" + mode,
				Index:         "ag-500-text-" + mode,
				Label:         "ag-500-text-" + mode,
				Provider:      "antigravity",
				Status:        coreauth.StatusError,
				StatusMessage: "HTTP 500 internal error mentioning TOS_VIOLATION",
				CreatedAt:     now,
				UpdatedAt:     now,
				LastError:     &coreauth.Error{HTTPStatus: http.StatusInternalServerError, Message: "HTTP 500 internal error mentioning TOS_VIOLATION"},
				Metadata: map[string]any{
					"type":          "antigravity",
					"access_token":  "ag-access-500",
					"refresh_token": "ag-refresh-500",
					"project_id":    "proj-500",
					"quota_project": "proj-500",
				},
			}
			if _, errSave := repo.UpsertAuth(context.Background(), http500Auth, "test"); errSave != nil {
				t.Fatalf("UpsertAuth(http500Auth) error = %v", errSave)
			}
			seedUsage(http500Auth.ID)
			collector.collect(context.Background())
			if got := tokenCalls.Load(); got != 1 {
				t.Fatalf("HTTP 500 non-TOS credential /token calls = %d, want 1", got)
			}

			// 5. Flipping flag back to false restores scheduled collection for TOS StatusError auth.
			flagEnabled = false
			collector.collect(context.Background())
			if got := tokenCalls.Load(); got != 2 {
				t.Fatalf("with flag=false /token calls = %d, want 2", got)
			}
		})
	}
}

func TestCollectorAntigravityAICodeTokenUsesIsolatedHTTP11NoALPNTransport(t *testing.T) {
	var mu sync.Mutex
	helloProtosByAddr := make(map[string][]string)
	type tokenRequestRecord struct {
		proto           string
		negotiatedProto string
		remoteAddr      string
		alpn            []string
	}
	var records []tokenRequestRecord
	closedCh := make(chan string, 8)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		negotiated := ""
		if r.TLS != nil {
			negotiated = r.TLS.NegotiatedProtocol
		}
		mu.Lock()
		records = append(records, tokenRequestRecord{
			proto:           r.Proto,
			negotiatedProto: negotiated,
			remoteAddr:      r.RemoteAddr,
			alpn:            append([]string(nil), helloProtosByAddr[r.RemoteAddr]...),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"aicode-h1-token","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateClosed && conn != nil && conn.RemoteAddr() != nil {
			select {
			case closedCh <- conn.RemoteAddr().String():
			default:
			}
		}
	}
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if hello != nil && hello.Conn != nil && hello.Conn.RemoteAddr() != nil {
				mu.Lock()
				helloProtosByAddr[hello.Conn.RemoteAddr().String()] = append([]string(nil), hello.SupportedProtos...)
				mu.Unlock()
			}
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	var h2Protocols http.Protocols
	h2Protocols.SetHTTP1(true)
	h2Protocols.SetHTTP2(true)
	base.Protocols = &h2Protocols
	base.ForceAttemptHTTP2 = true
	base.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2", "http/1.1"},
	}
	defer base.CloseIdleConnections()

	// Verify derived client transport settings directly without mutating base.
	derivedClient, derivedCleanup := cloneQuotaHTTPClientHTTP11NoALPN(&http.Client{Transport: base})
	defer derivedCleanup()
	derivedTr, okTr := derivedClient.Transport.(*http.Transport)
	if !okTr || derivedTr == nil {
		t.Fatalf("derived transport = %T, want *http.Transport", derivedClient.Transport)
	}
	if derivedTr.Protocols == nil || !derivedTr.Protocols.HTTP1() || derivedTr.Protocols.HTTP2() || derivedTr.Protocols.UnencryptedHTTP2() {
		t.Fatalf("derived Protocols = %#v, want HTTP/1.1-only", derivedTr.Protocols)
	}
	if derivedTr.ForceAttemptHTTP2 || derivedTr.TLSNextProto == nil || len(derivedTr.TLSNextProto) != 0 {
		t.Fatalf("derived HTTP/1.1 fields invalid: ForceAttemptHTTP2=%v TLSNextProto=%#v", derivedTr.ForceAttemptHTTP2, derivedTr.TLSNextProto)
	}
	if derivedTr.TLSClientConfig == nil || len(derivedTr.TLSClientConfig.NextProtos) != 0 {
		t.Fatalf("derived TLSClientConfig.NextProtos = %v, want empty", derivedTr.TLSClientConfig)
	}
	if derivedTr.MaxIdleConnsPerHost != -1 {
		t.Fatalf("derived MaxIdleConnsPerHost = %d, want -1", derivedTr.MaxIdleConnsPerHost)
	}

	repo := newCollectorTestRepository(t)
	now := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)
	collector := NewCollector(repo, Options{
		Owner:                    "home-aicode-tls",
		Now:                      func() time.Time { return now },
		AntigravityOAuthTokenURL: srv.URL + "/token",
		HTTPClient: func(_ *coreauth.Auth, timeout time.Duration) (*http.Client, error) {
			return &http.Client{Timeout: timeout, Transport: base}, nil
		},
	})

	authA := &coreauth.Auth{
		ID:       "ag-aicode-tls-a",
		Provider: "antigravity",
		Metadata: map[string]any{"refresh_token": "rt-a"},
	}
	authB := &coreauth.Auth{
		ID:       "ag-aicode-tls-b",
		Provider: "antigravity",
		Metadata: map[string]any{"refresh_token": "rt-b"},
	}

	tokA, failA, scopeMissingA := collector.ensureAntigravityAICodeAccessToken(context.Background(), authA)
	if failA != nil || scopeMissingA || tokA != "aicode-h1-token" {
		t.Fatalf("ensureAntigravityAICodeAccessToken(authA) = (%q, %+v, %v), want aicode-h1-token", tokA, failA, scopeMissingA)
	}
	tokB, failB, scopeMissingB := collector.ensureAntigravityAICodeAccessToken(context.Background(), authB)
	if failB != nil || scopeMissingB || tokB != "aicode-h1-token" {
		t.Fatalf("ensureAntigravityAICodeAccessToken(authB) = (%q, %+v, %v), want aicode-h1-token", tokB, failB, scopeMissingB)
	}

	// Base transport must remain untouched.
	if !base.ForceAttemptHTTP2 || base.Protocols == nil || !base.Protocols.HTTP2() || !slices.Equal(base.TLSClientConfig.NextProtos, []string{"h2", "http/1.1"}) {
		t.Fatalf("base HTTP/2 transport was mutated: ForceAttemptHTTP2=%v Protocols=%#v NextProtos=%v", base.ForceAttemptHTTP2, base.Protocols, base.TLSClientConfig.NextProtos)
	}

	mu.Lock()
	if len(records) != 2 {
		mu.Unlock()
		t.Fatalf("captured /token requests = %d, want 2", len(records))
	}
	recA, recB := records[0], records[1]
	mu.Unlock()

	for idx, rec := range []tokenRequestRecord{recA, recB} {
		if len(rec.alpn) != 0 {
			t.Fatalf("request %d ClientHello ALPN = %v, want empty (no ALPN)", idx, rec.alpn)
		}
		if rec.proto != "HTTP/1.1" {
			t.Fatalf("request %d proto = %q, want HTTP/1.1", idx, rec.proto)
		}
		if rec.negotiatedProto != "" {
			t.Fatalf("request %d negotiated ALPN = %q, want empty", idx, rec.negotiatedProto)
		}
	}
	if recA.remoteAddr == recB.remoteAddr {
		t.Fatalf("distinct /token exchanges shared TCP/TLS connection %q", recA.remoteAddr)
	}

	closedAddrs := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for !closedAddrs[recA.remoteAddr] || !closedAddrs[recB.remoteAddr] {
		select {
		case addr := <-closedCh:
			closedAddrs[addr] = true
		case <-deadline:
			t.Fatalf("timed out waiting for idle /token connections to close; closed=%v", closedAddrs)
		}
	}
}
func TestAntigravityQuotaAutoModeFollowsMendelFlagsAndLicenseGating(t *testing.T) {
	const v1InternalQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.7}]}
		]
	}`
	const v1AlphaQuotaBody = `{
		"quotaSummary": {
			"groups": [
				{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.25}]},
				{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.35}]}
			]
		}
	}`
	const loadCodeAssistBody = `{"currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`
	const fetchLicensesBody = `{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Google AI Ultra"}]}`

	t.Run("USE_AICODE env resolution", func(t *testing.T) {
		collector := NewCollector(newCollectorTestRepository(t), Options{
			AntigravityAICodeEndpointMode: "v1internal",
		})
		t.Setenv("USE_AICODE", "true")
		if got := collector.antigravityAICodeEndpointMode(); got != "v1alpha" {
			t.Fatalf("USE_AICODE=true mode = %q, want v1alpha", got)
		}
		t.Setenv("USE_AICODE", "1")
		if got := collector.antigravityAICodeEndpointMode(); got != "v1alpha" {
			t.Fatalf("USE_AICODE=1 mode = %q, want v1alpha", got)
		}
		t.Setenv("USE_AICODE", "false")
		collectorV1Alpha := NewCollector(newCollectorTestRepository(t), Options{
			AntigravityAICodeEndpointMode: "v1alpha",
		})
		if got := collectorV1Alpha.antigravityAICodeEndpointMode(); got != "v1internal" {
			t.Fatalf("USE_AICODE=false mode = %q, want v1internal", got)
		}
		t.Setenv("USE_AICODE", "")
		if got := collector.antigravityAICodeEndpointMode(); got != "v1internal" {
			t.Fatalf("default mode = %q, want v1internal", got)
		}
		collectorAuto := NewCollector(newCollectorTestRepository(t), Options{
			AntigravityAICodeEndpointMode: "auto",
		})
		if got := collectorAuto.antigravityAICodeEndpointMode(); got != "auto" {
			t.Fatalf("configured auto mode = %q, want auto", got)
		}
	})

	t.Run("v1internal mode makes zero v1alpha calls even when flags exist", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		repo := newCollectorTestRepository(t)
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		var tokenCalls, v1AlphaCalls, v1InternalCalls, loadAssistCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				tokenCalls.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
			case "/v1alpha:fetchQuotaStatus", "/v1alpha:fetchLicenses":
				v1AlphaCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			case "/v1internal:retrieveUserQuotaSummary":
				v1InternalCalls.Add(1)
				_, _ = w.Write([]byte(v1InternalQuotaBody))
			case "/v1internal:loadCodeAssist":
				loadAssistCalls.Add(1)
				_, _ = w.Write([]byte(loadCodeAssistBody))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		collector := NewCollector(repo, Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeEndpointMode:   "v1internal",
			AntigravityOAuthTokenURL:        server.URL + "/token",
			AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
			AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
			AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
			AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
				return map[string]bool{
					"use-aicode-jetski-endpoint": true,
					"use-aicode-fetch-licenses":  true,
				}, true
			},
		})
		auth := &coreauth.Auth{
			ID:       "ag-v1internal-zero",
			Provider: "antigravity",
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-1", "project_id": "proj-1"},
		}
		res, failure := collector.probeAntigravity(context.Background(), auth)
		if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Pro" {
			t.Fatalf("probeAntigravity(v1internal) = (%+v, %+v)", res, failure)
		}
		if tokenCalls.Load() != 0 || v1AlphaCalls.Load() != 0 || v1InternalCalls.Load() != 1 || loadAssistCalls.Load() != 1 {
			t.Fatalf("calls = token:%d v1alpha:%d v1internal:%d loadAssist:%d, want 0/0/1/1",
				tokenCalls.Load(), v1AlphaCalls.Load(), v1InternalCalls.Load(), loadAssistCalls.Load())
		}
	})

	t.Run("auto mode unloaded or all false runs v1internal only with zero v1alpha calls", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		cases := []struct {
			name     string
			provider func(context.Context, *coreauth.Auth) (map[string]bool, bool)
		}{
			{name: "nil provider", provider: nil},
			{
				name: "unloaded flags",
				provider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
					return map[string]bool{"use-aicode-jetski-endpoint": true}, false
				},
			},
			{
				name: "all false flags",
				provider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
					return map[string]bool{
						"use-aicode-jetski-endpoint":      false,
						"use-aicode-preprod-endpoint":     false,
						"dark-launch-aicode-quota-status": false,
						"use-aicode-fetch-licenses":       false,
					}, true
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var tokenCalls, v1AlphaCalls, v1InternalCalls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						tokenCalls.Add(1)
						_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
					case "/v1alpha:fetchQuotaStatus", "/v1alpha:fetchLicenses":
						v1AlphaCalls.Add(1)
						w.WriteHeader(http.StatusInternalServerError)
					case "/v1internal:retrieveUserQuotaSummary":
						v1InternalCalls.Add(1)
						_, _ = w.Write([]byte(v1InternalQuotaBody))
					case "/v1internal:loadCodeAssist":
						_, _ = w.Write([]byte(loadCodeAssistBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				now := time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeEndpointMode:   "auto",
					AntigravityOAuthTokenURL:        server.URL + "/token",
					AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
					AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
					AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
					AntigravityAICodeFlagsProvider:  tc.provider,
				})
				auth := &coreauth.Auth{
					ID:       "ag-auto-off",
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-1", "project_id": "proj-1"},
				}
				res, failure := collector.probeAntigravity(context.Background(), auth)
				if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Pro" {
					t.Fatalf("probeAntigravity() = (%+v, %+v)", res, failure)
				}
				if tokenCalls.Load() != 0 || v1AlphaCalls.Load() != 0 || v1InternalCalls.Load() != 1 {
					t.Fatalf("calls = token:%d v1alpha:%d v1internal:%d, want 0/0/1",
						tokenCalls.Load(), v1AlphaCalls.Load(), v1InternalCalls.Load())
				}
			})
		}
	})

	t.Run("auto mode jetski=true fetch-licenses=false uses v1alpha quota and loadCodeAssist FULL_ELIGIBILITY_CHECK", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		var quotaCalls, licensesCalls, loadAssistCalls, v1InternalQuotaCalls atomic.Int32
		var seenLoadAssistBody string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
			case "/v1alpha:fetchQuotaStatus":
				quotaCalls.Add(1)
				_, _ = w.Write([]byte(v1AlphaQuotaBody))
			case "/v1alpha:fetchLicenses":
				licensesCalls.Add(1)
				_, _ = w.Write([]byte(fetchLicensesBody))
			case "/v1internal:loadCodeAssist":
				loadAssistCalls.Add(1)
				if r.Header.Get("Authorization") != "Bearer legacy-tok" {
					t.Errorf("loadCodeAssist Authorization = %q, want Bearer legacy-tok", r.Header.Get("Authorization"))
				}
				raw, _ := io.ReadAll(r.Body)
				seenLoadAssistBody = strings.TrimSpace(string(raw))
				_, _ = w.Write([]byte(loadCodeAssistBody))
			case "/v1internal:retrieveUserQuotaSummary":
				v1InternalQuotaCalls.Add(1)
				_, _ = w.Write([]byte(v1InternalQuotaBody))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		now := time.Date(2026, 12, 1, 9, 10, 0, 0, time.UTC)
		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeEndpointMode:   "auto",
			AntigravityOAuthTokenURL:        server.URL + "/token",
			AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
			AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
			AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
			AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
				return map[string]bool{
					"use-aicode-jetski-endpoint": true,
					"use-aicode-fetch-licenses":  false,
				}, true
			},
		})
		auth := &coreauth.Auth{
			ID:       "ag-auto-jetski-nolic",
			Provider: "antigravity",
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-1", "project_id": "proj-1"},
		}
		res, failure := collector.probeAntigravity(context.Background(), auth)
		if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Pro" {
			t.Fatalf("probeAntigravity() = (%+v, %+v), want 2 windows and Pro plan from loadCodeAssist", res, failure)
		}
		if res.windows[0].RemainingRatio == nil || *res.windows[0].RemainingRatio != 0.25 {
			t.Fatalf("gemini-weekly remainingRatio = %v, want 0.25 from v1alpha", res.windows[0].RemainingRatio)
		}
		if quotaCalls.Load() != 1 || licensesCalls.Load() != 0 || loadAssistCalls.Load() != 1 || v1InternalQuotaCalls.Load() != 0 {
			t.Fatalf("calls = quota:%d licenses:%d loadAssist:%d v1InternalQuota:%d, want 1/0/1/0",
				quotaCalls.Load(), licensesCalls.Load(), loadAssistCalls.Load(), v1InternalQuotaCalls.Load())
		}
		if !strings.Contains(seenLoadAssistBody, `"mode":"FULL_ELIGIBILITY_CHECK"`) {
			t.Fatalf("loadCodeAssist body = %q, want FULL_ELIGIBILITY_CHECK", seenLoadAssistBody)
		}
	})

	t.Run("auto mode jetski=true fetch-licenses=true calls both v1alpha endpoints", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		var quotaCalls, licensesCalls, loadAssistCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
			case "/v1alpha:fetchQuotaStatus":
				quotaCalls.Add(1)
				_, _ = w.Write([]byte(v1AlphaQuotaBody))
			case "/v1alpha:fetchLicenses":
				licensesCalls.Add(1)
				_, _ = w.Write([]byte(fetchLicensesBody))
			case "/v1internal:loadCodeAssist":
				loadAssistCalls.Add(1)
				_, _ = w.Write([]byte(loadCodeAssistBody))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		now := time.Date(2026, 12, 1, 9, 15, 0, 0, time.UTC)
		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeEndpointMode:   "auto",
			AntigravityOAuthTokenURL:        server.URL + "/token",
			AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
			AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
			AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
			AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
				return map[string]bool{
					"use-aicode-jetski-endpoint": true,
					"use-aicode-fetch-licenses":  true,
				}, true
			},
		})
		auth := &coreauth.Auth{
			ID:       "ag-auto-jetski-lic",
			Provider: "antigravity",
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-1", "project_id": "proj-1"},
		}
		res, failure := collector.probeAntigravity(context.Background(), auth)
		if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Ultra" || !res.plan.Premium {
			t.Fatalf("probeAntigravity() = (%+v, %+v), want Ultra plan from fetchLicenses", res, failure)
		}
		if quotaCalls.Load() != 1 || licensesCalls.Load() != 1 || loadAssistCalls.Load() != 0 {
			t.Fatalf("calls = quota:%d licenses:%d loadAssist:%d, want 1/1/0",
				quotaCalls.Load(), licensesCalls.Load(), loadAssistCalls.Load())
		}
	})

	t.Run("auto mode preprod=true with jetski=false routes to preprod when no explicit custom URL", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		var seenURLs []string
		now := time.Date(2026, 12, 1, 9, 20, 0, 0, time.UTC)
		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                         "home-a",
			Now:                           func() time.Time { return now },
			AntigravityAICodeEndpointMode: "auto",
			AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
				return map[string]bool{
					"use-aicode-jetski-endpoint":  false,
					"use-aicode-preprod-endpoint": true,
					"use-aicode-fetch-licenses":   true,
				}, true
			},
			HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
				return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					seenURLs = append(seenURLs, r.URL.String())
					switch r.URL.String() {
					case antigravityOAuthTokenURL:
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"preprod-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
					case "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchQuotaStatus":
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1AlphaQuotaBody)), Request: r}, nil
					case "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchLicenses":
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(fetchLicensesBody)), Request: r}, nil
					default:
						return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected url: " + r.URL.String())), Request: r}, nil
					}
				})}, nil
			},
		})
		auth := &coreauth.Auth{
			ID:       "ag-auto-preprod",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-preprod", "project_id": "proj-preprod"},
		}
		res, failure := collector.probeAntigravity(context.Background(), auth)
		if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Ultra" {
			t.Fatalf("probeAntigravity(preprod) = (%+v, %+v), seenURLs=%v", res, failure, seenURLs)
		}
		if !slices.Contains(seenURLs, "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchQuotaStatus") ||
			!slices.Contains(seenURLs, "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchLicenses") {
			t.Fatalf("expected preprod URLs, got %v", seenURLs)
		}

		// Explicit AICODE_ENDPOINT_URL must prevent preprod override.
		t.Setenv("AICODE_ENDPOINT_URL", "https://custom-aicode.example.com")
		var explicitSeen []string
		explicitCollector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                         "home-a",
			Now:                           func() time.Time { return now },
			AntigravityAICodeEndpointMode: "v1alpha",
			AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
				return map[string]bool{"use-aicode-preprod-endpoint": true}, true
			},
			HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
				return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					explicitSeen = append(explicitSeen, r.URL.String())
					switch r.URL.String() {
					case antigravityOAuthTokenURL:
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"custom-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
					case "https://custom-aicode.example.com/v1alpha:fetchQuotaStatus":
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1AlphaQuotaBody)), Request: r}, nil
					case "https://custom-aicode.example.com/v1alpha:fetchLicenses":
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(fetchLicensesBody)), Request: r}, nil
					default:
						return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected: " + r.URL.String())), Request: r}, nil
					}
				})}, nil
			},
		})
		resCustom, failCustom := explicitCollector.probeAntigravity(context.Background(), auth)
		if failCustom != nil || len(resCustom.windows) != 2 {
			t.Fatalf("explicit AICODE_ENDPOINT_URL probe = (%+v, %+v), seen=%v", resCustom, failCustom, explicitSeen)
		}
		if slices.Contains(explicitSeen, "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchQuotaStatus") {
			t.Fatalf("explicit AICODE_ENDPOINT_URL was overridden by preprod: %v", explicitSeen)
		}
	})

	t.Run("auto mode dark-launch-only runs authoritative v1internal plus non-mutating shadow v1alpha with cooldown", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		var v1InternalCalls, loadAssistCalls, tokenCalls, shadowQuotaCalls, licensesCalls atomic.Int32
		var shadowReturnScopeErr atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				tokenCalls.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"shadow-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
			case "/v1alpha:fetchQuotaStatus":
				shadowQuotaCalls.Add(1)
				if got := r.Header.Get("X-Goog-User-Project"); got != "proj-shadow" {
					t.Errorf("shadow X-Goog-User-Project = %q, want proj-shadow", got)
				}
				if shadowReturnScopeErr.Load() {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`))
					return
				}
				_, _ = w.Write([]byte(v1AlphaQuotaBody))
			case "/v1alpha:fetchLicenses":
				licensesCalls.Add(1)
				_, _ = w.Write([]byte(fetchLicensesBody))
			case "/v1internal:retrieveUserQuotaSummary":
				v1InternalCalls.Add(1)
				_, _ = w.Write([]byte(v1InternalQuotaBody))
			case "/v1internal:loadCodeAssist":
				loadAssistCalls.Add(1)
				_, _ = w.Write([]byte(loadCodeAssistBody))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		now := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeEndpointMode:   "auto",
			AntigravityOAuthTokenURL:        server.URL + "/token",
			AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
			AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
			AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
			AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
				return map[string]bool{
					"use-aicode-jetski-endpoint":      false,
					"use-aicode-preprod-endpoint":     false,
					"dark-launch-aicode-quota-status": true,
					"use-aicode-fetch-licenses":       false,
				}, true
			},
		})
		auth := &coreauth.Auth{
			ID:       "ag-dark-launch",
			Provider: "antigravity",
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-shadow", "quota_project": "outside-of-project", "project_id": "proj-shadow"},
		}
		res, failure := collector.probeAntigravity(context.Background(), auth)
		if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Pro" {
			t.Fatalf("dark-launch probe = (%+v, %+v), want authoritative v1internal Pro result", res, failure)
		}
		if res.windows[0].RemainingRatio == nil || *res.windows[0].RemainingRatio != 0.8 ||
			res.windows[1].RemainingRatio == nil || *res.windows[1].RemainingRatio != 0.7 {
			t.Fatalf("shadow response overwrote authoritative v1internal windows: %+v", res.windows)
		}
		collector.WaitShadow()
		if v1InternalCalls.Load() != 1 || loadAssistCalls.Load() != 1 || tokenCalls.Load() != 1 || shadowQuotaCalls.Load() != 1 || licensesCalls.Load() != 0 {
			t.Fatalf("dark-launch calls = v1int:%d loadAssist:%d token:%d shadowQuota:%d licenses:%d, want 1/1/1/1/0",
				v1InternalCalls.Load(), loadAssistCalls.Load(), tokenCalls.Load(), shadowQuotaCalls.Load(), licensesCalls.Load())
		}

		// Shadow scope-insufficient error must enter cooldown without disturbing authoritative v1internal result.
		shadowReturnScopeErr.Store(true)
		now = now.Add(time.Minute)
		res2, fail2 := collector.probeAntigravity(context.Background(), auth)
		if fail2 != nil || len(res2.windows) != 2 || res2.plan == nil || res2.plan.Name != "Pro" {
			t.Fatalf("dark-launch probe2 = (%+v, %+v)", res2, fail2)
		}
		collector.WaitShadow()
		if shadowQuotaCalls.Load() != 2 {
			t.Fatalf("shadowQuotaCalls after probe2 = %d, want 2", shadowQuotaCalls.Load())
		}

		// Within cooldown: shadow probe must skip both /token and v1alpha:fetchQuotaStatus.
		now = now.Add(5 * time.Minute)
		res3, fail3 := collector.probeAntigravity(context.Background(), auth)
		if fail3 != nil || len(res3.windows) != 2 {
			t.Fatalf("dark-launch probe3 = (%+v, %+v)", res3, fail3)
		}
		collector.WaitShadow()
		if tokenCalls.Load() != 1 || shadowQuotaCalls.Load() != 2 {
			t.Fatalf("shadow cooldown not honored: token=%d shadowQuota=%d, want 1/2", tokenCalls.Load(), shadowQuotaCalls.Load())
		}
	})
}

func TestAntigravityQuotaV1AlphaBusinessParentAndFullEligibilityCheck(t *testing.T) {
	t.Run("businessaicode sends bare X-Goog-User-Project and parent query, parses business schema and overageInfo, and blocks 3xx redirects", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		var seenUserProject, seenParent, seenRawQuery string
		const bizBody = `{
			"groups": [
				{
					"displayName": "Enterprise Pool",
					"description": "Shared business quota",
					"buckets": [
						{
							"bucketId": "biz-frac",
							"displayName": "Pro Rolling",
							"window": "5h",
							"remainingFraction": 0.625,
							"disabled": false,
							"resetTime": "2026-12-01T15:00:00Z"
						},
						{
							"bucketId": "biz-disabled",
							"displayName": "Disabled Pool",
							"window": "1h",
							"remainingFraction": 0,
							"disabled": true
						},
						{
							"bucketId": "biz-amount",
							"displayName": "Daily Allowance",
							"window": "24h",
							"remainingAmount": "1250",
							"disabled": false,
							"resetTime": "2026-12-02T00:00:00Z"
						}
					]
				}
			],
			"description": "Business org quota",
			"overageInfo": {"enabled": true}
		}`

		parsedBiz, errBiz := parseAntigravityV1AlphaQuotaStatusForEndpoint([]byte(bizBody), now, true)
		if errBiz != nil {
			t.Fatalf("parseAntigravityV1AlphaQuotaStatusForEndpoint() error = %v", errBiz)
		}
		if parsedBiz.overageInfo == nil || !parsedBiz.overageInfo.enabled || parsedBiz.description != "Business org quota" {
			t.Fatalf("parsed business metadata = %+v, want overageInfo.enabled=true and description", parsedBiz)
		}
		if len(parsedBiz.windows) != 2 {
			t.Fatalf("business windows = %+v, want 2 enabled buckets", parsedBiz.windows)
		}
		if parsedBiz.windows[0].ID != "antigravity-biz-frac" || parsedBiz.windows[0].RemainingRatio == nil || *parsedBiz.windows[0].RemainingRatio != 0.625 || parsedBiz.windows[0].PeriodUnit != "hour" || parsedBiz.windows[0].PeriodValue == nil || *parsedBiz.windows[0].PeriodValue != 5 {
			t.Fatalf("biz-frac window = %+v", parsedBiz.windows[0])
		}
		if parsedBiz.windows[1].ID != "antigravity-biz-amount" || parsedBiz.windows[1].Remaining == nil || *parsedBiz.windows[1].Remaining != 1250 || parsedBiz.windows[1].Unit != "credits" || parsedBiz.windows[1].PeriodUnit != "hour" || parsedBiz.windows[1].PeriodValue == nil || *parsedBiz.windows[1].PeriodValue != 24 {
			t.Fatalf("biz-amount window = %+v", parsedBiz.windows[1])
		}

		// Consumer quotaSummary + availableCredits exact int64 string/number & camelCase/snake_case.
		const consumerCreditsBody = `{
			"quota_summary": {
				"groups": [
					{"display_name": "Gemini models", "buckets": [{"bucket_id": "gemini-weekly", "remaining_fraction": 0.9}]},
					{"display_name": "Claude and GPT models", "buckets": [{"bucket_id": "3p-weekly", "remaining_fraction": 0.8}]}
				]
			},
			"available_credits": [
				{"credit_type": "GOOGLE_ONE_AI", "credit_amount": "9007199254740993", "minimum_usable_credit_amount": 50}
			]
		}`
		parsedConsumer, errConsumer := parseAntigravityV1AlphaQuotaStatusForEndpoint([]byte(consumerCreditsBody), now, false)
		if errConsumer != nil {
			t.Fatalf("parse consumer snake_case credits error = %v", errConsumer)
		}
		if len(parsedConsumer.availableCredits) != 1 ||
			parsedConsumer.availableCredits[0].creditType != "GOOGLE_ONE_AI" ||
			parsedConsumer.availableCredits[0].creditAmount != 9007199254740993 ||
			parsedConsumer.availableCredits[0].minimumUsableCreditAmount != 50 {
			t.Fatalf("parsed availableCredits = %+v, want exact int64 9007199254740993 and min 50", parsedConsumer.availableCredits)
		}

		repo := newCollectorTestRepository(t)
		seedCollectorProviderAuth(t, repo, "ag-biz-1", "antigravity", map[string]any{
			"type":          "antigravity",
			"refresh_token": "rt-biz",
			"quota_project": "projects/my-proj",
			"auth_mode":     "business_licensed_enterprise",
		})
		sharedClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.String() == antigravityOAuthTokenURL:
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"biz-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
				case r.URL.Host == "businessaicode.googleapis.com" && r.URL.Path == "/v1alpha:fetchQuotaStatus":
					seenUserProject = r.Header.Get("X-Goog-User-Project")
					seenParent = r.URL.Query().Get("parent")
					seenRawQuery = r.URL.RawQuery
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(bizBody)), Request: r}, nil
				case r.URL.Host == "businessaicode.googleapis.com" && r.URL.Path == "/v1alpha:fetchLicenses":
					if got := r.Header.Get("X-Goog-User-Project"); got != "my-proj" {
						t.Errorf("fetchLicenses X-Goog-User-Project = %q, want my-proj", got)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Google AI Ultra"}]}`)), Request: r}, nil
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected: " + r.URL.String())), Request: r}, nil
				}
			}),
		}

		collector := NewCollector(repo, Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeEndpointMode:   "v1alpha",
			AntigravityAICodeQuotaStatusURL: "https://businessaicode.googleapis.com/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    "https://businessaicode.googleapis.com/v1alpha:fetchLicenses",
			HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
				return sharedClient, nil
			},
		})
		accepted, errTrigger := collector.TriggerCollection(context.Background(), map[string]struct{}{"ag-biz-1": {}}, nil)
		if errTrigger != nil || accepted != 1 {
			t.Fatalf("TriggerCollection() = (%d, %v), want (1, nil)", accepted, errTrigger)
		}
		collector.Wait()

		if seenUserProject != "my-proj" || seenParent != "projects/my-proj" || seenRawQuery != "parent=projects%2Fmy-proj" {
			t.Fatalf("business request headers/query = (X-Goog-User-Project:%q, parent:%q, rawQuery:%q)", seenUserProject, seenParent, seenRawQuery)
		}
		item, errGet := repo.GetQuotaCredential(context.Background(), "ag-biz-1", now.Add(time.Minute))
		if errGet != nil {
			t.Fatalf("GetQuotaCredential() error = %v", errGet)
		}
		if item.CollectionStatus != "success" || len(item.Windows) != 2 || item.Plan == nil || item.Plan.Name != "Ultra" {
			t.Fatalf("persisted business snapshot = %+v", item)
		}

		// 3xx redirect from businessaicode must NOT be followed and must NOT mutate sharedClient.
		var redirectTargetCalls atomic.Int32
		redirectClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "evil.example" {
					redirectTargetCalls.Add(1)
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(bizBody)), Request: r}, nil
				}
				if r.URL.String() == antigravityOAuthTokenURL {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"biz-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
				}
				hdr := make(http.Header)
				hdr.Set("Location", "https://evil.example/steal")
				return &http.Response{StatusCode: http.StatusFound, Header: hdr, Body: io.NopCloser(strings.NewReader("redirect")), Request: r}, nil
			}),
		}
		redirectCollector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeEndpointMode:   "v1alpha",
			AntigravityAICodeQuotaStatusURL: "https://businessaicode.googleapis.com/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    "https://businessaicode.googleapis.com/v1alpha:fetchLicenses",
			HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
				return redirectClient, nil
			},
		})
		_, failRedir := redirectCollector.probeAntigravity(context.Background(), &coreauth.Auth{
			ID:       "ag-biz-redir",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-redir", "quota_project": "projects/my-proj"},
		})
		if failRedir == nil || failRedir.statusCode != http.StatusFound {
			t.Fatalf("3xx redirect failure = %+v, want statusCode 302", failRedir)
		}
		if redirectTargetCalls.Load() != 0 {
			t.Fatalf("redirect target received %d calls, want 0", redirectTargetCalls.Load())
		}
		if redirectClient.CheckRedirect != nil {
			t.Fatal("shared HTTP client CheckRedirect was mutated")
		}
	})

	t.Run("HTTP 200 in-band Google RPC errors trigger scope cooldown fallback and proper error classification", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		const legacyQuotaBody = `{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.6}]}]}`
		const legacyAssistBody = `{"currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

		scopeCases := []struct {
			name string
			body string
		}{
			{
				name: "object in-band ACCESS_TOKEN_SCOPE_INSUFFICIENT",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name: "array-wrapped in-band ACCESS_TOKEN_SCOPE_INSUFFICIENT",
				body: `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
			},
		}
		for _, tc := range scopeCases {
			t.Run(tc.name, func(t *testing.T) {
				var tokenCalls, v1AlphaCalls, legacyCalls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						tokenCalls.Add(1)
						_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
					case "/v1alpha:fetchQuotaStatus":
						v1AlphaCalls.Add(1)
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(tc.body))
					case "/v1internal:retrieveUserQuotaSummary":
						legacyCalls.Add(1)
						_, _ = w.Write([]byte(legacyQuotaBody))
					case "/v1internal:loadCodeAssist":
						_, _ = w.Write([]byte(legacyAssistBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				now := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeEndpointMode:   "v1alpha",
					AntigravityOAuthTokenURL:        server.URL + "/token",
					AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
					AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
					AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
				})
				auth := &coreauth.Auth{
					ID:       "ag-inband-scope-" + quotaIDSlug(tc.name),
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-inband", "project_id": "proj-1"},
				}
				res, failure := collector.probeAntigravity(context.Background(), auth)
				if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Pro" {
					t.Fatalf("HTTP 200 in-band scope fallback = (%+v, %+v)", res, failure)
				}
				if tokenCalls.Load() != 1 || v1AlphaCalls.Load() != 1 || legacyCalls.Load() != 1 {
					t.Fatalf("round 1 calls = token:%d v1alpha:%d legacy:%d, want 1/1/1", tokenCalls.Load(), v1AlphaCalls.Load(), legacyCalls.Load())
				}

				// Second call within cooldown must bypass /token and v1alpha.
				now = now.Add(5 * time.Minute)
				res2, fail2 := collector.probeAntigravity(context.Background(), auth)
				if fail2 != nil || len(res2.windows) != 2 {
					t.Fatalf("round 2 cooldown fallback = (%+v, %+v)", res2, fail2)
				}
				if tokenCalls.Load() != 1 || v1AlphaCalls.Load() != 1 || legacyCalls.Load() != 2 {
					t.Fatalf("round 2 calls = token:%d v1alpha:%d legacy:%d, want 1/1/2", tokenCalls.Load(), v1AlphaCalls.Load(), legacyCalls.Load())
				}
			})
		}

		// Non-scope HTTP 200 in-band RPC error (RESOURCE_EXHAUSTED) must be classified as UPSTREAM_RATE_LIMITED (not scope fallback).
		t.Run("non-scope HTTP 200 in-band RPC error is classified cleanly", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
				case "/v1alpha:fetchQuotaStatus":
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`[{"error":{"code":8,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}]`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			now := time.Date(2026, 12, 1, 10, 20, 0, 0, time.UTC)
			collector := NewCollector(newCollectorTestRepository(t), Options{
				Owner:                           "home-a",
				Now:                             func() time.Time { return now },
				AntigravityAICodeEndpointMode:   "v1alpha",
				AntigravityOAuthTokenURL:        server.URL + "/token",
				AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
				AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
			})
			_, failure := collector.probeAntigravity(context.Background(), &coreauth.Auth{
				ID:       "ag-inband-429",
				Provider: "antigravity",
				Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-429", "project_id": "proj-1"},
			})
			if failure == nil || failure.code != "UPSTREAM_RATE_LIMITED" || failure.statusCode != http.StatusTooManyRequests {
				t.Fatalf("HTTP 200 in-band RESOURCE_EXHAUSTED failure = %+v, want UPSTREAM_RATE_LIMITED (429)", failure)
			}
		})
	})
}

func TestAntigravityQuotaRejectsInsecureCredentialBaseURL(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	invalidURLs := []string{
		"http://aicode.googleapis.com",
		"http://businessaicode.googleapis.com",
		"aicode.googleapis.com",
		"https://user:pass@aicode.googleapis.com",
		"https://aicode.googleapis.com?foo=bar",
		"https://aicode.googleapis.com#frag",
		"https://aicode.googleapis.com#",
		"https://aicode.googleapis.com?",
		"https://evil.example.com,https://businessaicode.googleapis.com",
		"https://aicode.googleapis.com/v1alpha",
		"https://aicode.googleapis.com:8443",
		"https://evil.example.com",
		"https://aicode.googleapis.com.evil.com",
		"https://127.0.0.1",
		"https://aicode.googleapis.com.",
	}
	for _, raw := range invalidURLs {
		auth := &coreauth.Auth{Attributes: map[string]string{"base_url": raw}}
		if got, _ := sdk.ResolveAntigravityCustomAICodeBaseURL(antigravityQuotaEndpointCredential(auth)); got != "" {
			t.Fatalf("invalid quota origin %q resolved to %q", raw, got)
		}
	}

	validCases := []struct {
		raw  string
		want string
	}{
		{"https://aicode.googleapis.com", "https://aicode.googleapis.com"},
		{"HTTPS://BUSINESSAICODE.GOOGLEAPIS.COM/", "https://businessaicode.googleapis.com"},
		{"https://preprod-aicode.sandbox.googleapis.com:443/", "https://preprod-aicode.sandbox.googleapis.com"},
	}
	for _, tc := range validCases {
		auth := &coreauth.Auth{Attributes: map[string]string{"base_url": tc.raw}}
		if got, _ := sdk.ResolveAntigravityCustomAICodeBaseURL(antigravityQuotaEndpointCredential(auth)); got != tc.want {
			t.Fatalf("quota origin %q resolved to %q, want %q", tc.raw, got, tc.want)
		}
	}

	const v1AlphaQuotaBody = `{
		"quotaSummary": {
			"groups": [
				{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},
				{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}
			]
		}
	}`
	const fetchLicensesBody = `{"licenses":[{"userTier":"g1-pro-tier","tierDisplayName":"Google AI Pro"}]}`

	var seenURLs []string
	var seenMu sync.Mutex
	collector := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                         "home-a",
		Now:                           func() time.Time { return time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC) },
		AntigravityAICodeEndpointMode: "v1alpha",
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				seenMu.Lock()
				seenURLs = append(seenURLs, r.URL.String())
				seenMu.Unlock()
				if r.URL.Scheme != "https" {
					t.Errorf("request sent over non-HTTPS scheme: %s", r.URL.String())
				}
				switch r.URL.String() {
				case antigravityOAuthTokenURL:
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"tok-https","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
				case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1AlphaQuotaBody)), Request: r}, nil
				case "https://aicode.googleapis.com/v1alpha:fetchLicenses":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(fetchLicensesBody)), Request: r}, nil
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected: " + r.URL.String())), Request: r}, nil
				}
			})}, nil
		},
	})
	auth := &coreauth.Auth{
		ID:         "ag-http-baseurl",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://aicode.googleapis.com"},
		Metadata:   map[string]any{"refresh_token": "rt-http", "base_url": "http://aicode.googleapis.com"},
	}
	res, failure := collector.probeAntigravity(context.Background(), auth)
	if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Pro" {
		t.Fatalf("probeAntigravity(http base_url) = (%+v, %+v), seen=%v", res, failure, seenURLs)
	}
	if !slices.Contains(seenURLs, "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus") {
		t.Fatalf("expected fallback to HTTPS aicode endpoint, seen=%v", seenURLs)
	}
}

func TestAntigravityQuotaDarkLaunchShadowRunsAsyncWithDedup(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	const v1InternalQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.85}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.75}]}
		]
	}`
	const v1AlphaQuotaBody = `{
		"quotaSummary": {
			"groups": [
				{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.25}]},
				{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.15}]}
			]
		}
	}`
	const loadCodeAssistBody = `{"currentTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	shadowStarted := make(chan struct{}, 4)
	releaseShadow := make(chan struct{})
	var shadowCalls atomic.Int32
	var v1InternalCalls atomic.Int32

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	repo := newCollectorTestRepository(t)
	seedCollectorProviderAuth(t, repo, "ag-async-shadow", "antigravity", map[string]any{
		"type":          "antigravity",
		"access_token":  "legacy-tok",
		"refresh_token": "rt-async-shadow",
		"project_id":    "proj-async-shadow",
	})

	collector := NewCollector(repo, Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		ProbeTimeout:                    5 * time.Second,
		AntigravityAICodeEndpointMode:   "auto",
		AntigravityOAuthTokenURL:        "https://oauth2.googleapis.com/token",
		AntigravityAICodeQuotaStatusURL: "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus",
		AntigravityAICodeLicensesURL:    "https://aicode.googleapis.com/v1alpha:fetchLicenses",
		AntigravityURLs:                 []string{"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"},
		AntigravityCodeAssistURL:        "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
			return map[string]bool{
				"use-aicode-jetski-endpoint":      false,
				"use-aicode-preprod-endpoint":     false,
				"dark-launch-aicode-quota-status": true,
				"use-aicode-fetch-licenses":       false,
			}, true
		},
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1internal:retrieveUserQuotaSummary":
					v1InternalCalls.Add(1)
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1InternalQuotaBody)), Request: r}, nil
				case "/v1internal:loadCodeAssist":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(loadCodeAssistBody)), Request: r}, nil
				case "/token":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"shadow-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
				case "/v1alpha:fetchQuotaStatus":
					shadowCalls.Add(1)
					shadowStarted <- struct{}{}
					select {
					case <-releaseShadow:
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1AlphaQuotaBody)), Request: r}, nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected: " + r.URL.String())), Request: r}, nil
				}
			})}, nil
		},
	})
	defer collector.Stop()

	accepted, errTrigger := collector.TriggerCollection(context.Background(), map[string]struct{}{"ag-async-shadow": {}}, nil)
	if errTrigger != nil || accepted != 1 {
		t.Fatalf("TriggerCollection() = (%d, %v), want (1, nil)", accepted, errTrigger)
	}

	// Authoritative collection and snapshot persistence MUST finish BEFORE releaseShadow is unblocked.
	collector.Wait()
	item, errGet := repo.GetQuotaCredential(context.Background(), "ag-async-shadow", now.Add(time.Minute))
	if errGet != nil {
		t.Fatalf("GetQuotaCredential() error = %v", errGet)
	}
	if item.CollectionStatus != "success" || len(item.Windows) != 2 || item.Plan == nil || item.Plan.Name != "Pro" {
		t.Fatalf("authoritative snapshot before shadow completion = %+v", item)
	}

	// Wait deterministically until the async shadow HTTP request is blocked in-flight.
	select {
	case <-shadowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async dark-launch shadow request to start")
	}

	// Second probe for the same credential while shadow is in-flight must return immediately and deduplicate.
	res2, fail2 := collector.probeAntigravity(context.Background(), &coreauth.Auth{
		ID:       "ag-async-shadow",
		Provider: "antigravity",
		Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-async-shadow", "project_id": "proj-async-shadow"},
	})
	if fail2 != nil || len(res2.windows) != 2 {
		t.Fatalf("second probe while shadow in-flight = (%+v, %+v)", res2, fail2)
	}
	if got := shadowCalls.Load(); got != 1 {
		t.Fatalf("shadowCalls during per-auth dedup = %d, want 1", got)
	}

	// Unblock shadow and confirm clean completion.
	close(releaseShadow)
	collector.WaitShadow()
	if v1InternalCalls.Load() != 2 || shadowCalls.Load() != 1 {
		t.Fatalf("final counts v1internal=%d shadow=%d, want 2/1", v1InternalCalls.Load(), shadowCalls.Load())
	}

	// Verify Collector.Stop cancels a blocked shadow cleanly without hanging.
	blockCtxDone := make(chan struct{})
	stopShadowStarted := make(chan struct{}, 1)
	stopCollector := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		ProbeTimeout:                    5 * time.Second,
		AntigravityAICodeEndpointMode:   "auto",
		AntigravityOAuthTokenURL:        "https://oauth2.googleapis.com/token",
		AntigravityAICodeQuotaStatusURL: "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus",
		AntigravityURLs:                 []string{"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"},
		AntigravityCodeAssistURL:        "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
			return map[string]bool{"dark-launch-aicode-quota-status": true}, true
		},
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1internal:retrieveUserQuotaSummary":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1InternalQuotaBody)), Request: r}, nil
				case "/v1internal:loadCodeAssist":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(loadCodeAssistBody)), Request: r}, nil
				case "/token":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"shadow-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
				case "/v1alpha:fetchQuotaStatus":
					stopShadowStarted <- struct{}{}
					<-r.Context().Done()
					close(blockCtxDone)
					return nil, r.Context().Err()
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected")), Request: r}, nil
				}
			})}, nil
		},
	})
	if _, failStop := stopCollector.probeAntigravity(context.Background(), &coreauth.Auth{
		ID:       "ag-stop-shadow",
		Provider: "antigravity",
		Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-stop", "project_id": "proj-stop"},
	}); failStop != nil {
		t.Fatalf("probe before Stop() failed: %+v", failStop)
	}
	select {
	case <-stopShadowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stop-test shadow to start")
	}
	stopCollector.Stop()
	select {
	case <-blockCtxDone:
	default:
		t.Fatal("Collector.Stop() returned before blocked shadow context was canceled")
	}
}

func TestAntigravityQuotaV1AlphaGETsUseHTTP11NoALPNNoRedirectWithoutMutatingSharedClient(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	const v1InternalQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.7}]}
		]
	}`
	const v1AlphaQuotaBody = `{
		"quotaSummary": {
			"groups": [
				{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},
				{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.85}]}
			]
		}
	}`
	const fetchLicensesBody = `{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Google AI Ultra"}]}`
	const loadCodeAssistBody = `{"currentTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	type seenConn struct {
		path   string
		proto  int
		alpn   string
		method string
	}
	var seenMu sync.Mutex
	var seen []seenConn
	var redirectQuota atomic.Bool
	var redirectTargetHits atomic.Int32

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-target" {
			redirectTargetHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		alpn := ""
		if r.TLS != nil {
			alpn = r.TLS.NegotiatedProtocol
		}
		seenMu.Lock()
		seen = append(seen, seenConn{path: r.URL.Path, proto: r.ProtoMajor, alpn: alpn, method: r.Method})
		seenMu.Unlock()

		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"tls-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
		case "/v1alpha:fetchQuotaStatus":
			if redirectQuota.Load() {
				http.Redirect(w, r, "/redirect-target", http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(v1AlphaQuotaBody))
		case "/v1alpha:fetchLicenses":
			_, _ = w.Write([]byte(fetchLicensesBody))
		case "/v1internal:retrieveUserQuotaSummary":
			_, _ = w.Write([]byte(v1InternalQuotaBody))
		case "/v1internal:loadCodeAssist":
			_, _ = w.Write([]byte(loadCodeAssistBody))
		default:
			http.NotFound(w, r)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	baseTransport := srv.Client().Transport.(*http.Transport).Clone()
	baseTransport.ForceAttemptHTTP2 = true
	baseTransport.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}
	sharedClient := &http.Client{Transport: baseTransport}

	now := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)

	// 1. Authoritative v1alpha fetchQuotaStatus + fetchLicenses.
	collectorV1Alpha := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		AntigravityAICodeEndpointMode:   "v1alpha",
		AntigravityOAuthTokenURL:        srv.URL + "/token",
		AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
		AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return sharedClient, nil
		},
	})
	resV1Alpha, failV1Alpha := collectorV1Alpha.probeAntigravity(context.Background(), &coreauth.Auth{
		ID:       "ag-tls-v1alpha",
		Provider: "antigravity",
		Metadata: map[string]any{"refresh_token": "rt-tls-1"},
	})
	if failV1Alpha != nil || len(resV1Alpha.windows) != 2 || resV1Alpha.plan == nil || resV1Alpha.plan.Name != "Ultra" {
		t.Fatalf("v1alpha TLS probe = (%+v, %+v)", resV1Alpha, failV1Alpha)
	}

	// 2. Dark-launch shadow fetchQuotaStatus.
	collectorShadow := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		AntigravityAICodeEndpointMode:   "auto",
		AntigravityOAuthTokenURL:        srv.URL + "/token",
		AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
		AntigravityURLs:                 []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
		AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
		AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
			return map[string]bool{"dark-launch-aicode-quota-status": true}, true
		},
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return sharedClient, nil
		},
	})
	defer collectorShadow.Stop()
	resShadow, failShadow := collectorShadow.probeAntigravity(context.Background(), &coreauth.Auth{
		ID:       "ag-tls-shadow",
		Provider: "antigravity",
		Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-tls-2", "project_id": "proj-tls"},
	})
	if failShadow != nil || len(resShadow.windows) != 2 {
		t.Fatalf("shadow TLS probe = (%+v, %+v)", resShadow, failShadow)
	}
	collectorShadow.WaitShadow()

	// Verify all v1alpha GET calls (authoritative quota, licenses, shadow quota) and /token used HTTP/1.1 with no ALPN.
	seenMu.Lock()
	snapshotSeen := append([]seenConn(nil), seen...)
	seenMu.Unlock()
	var quotaCount, licensesCount, tokenCount int
	for _, entry := range snapshotSeen {
		switch entry.path {
		case "/token", "/v1alpha:fetchQuotaStatus", "/v1alpha:fetchLicenses":
			if entry.proto != 1 || entry.alpn != "" {
				t.Fatalf("endpoint %s used HTTP/%d ALPN=%q, want HTTP/1 with empty ALPN", entry.path, entry.proto, entry.alpn)
			}
			switch entry.path {
			case "/token":
				tokenCount++
			case "/v1alpha:fetchQuotaStatus":
				quotaCount++
			case "/v1alpha:fetchLicenses":
				licensesCount++
			}
		}
	}
	if tokenCount != 2 || quotaCount != 2 || licensesCount != 1 {
		t.Fatalf("TLS v1alpha call counts = token:%d quota:%d licenses:%d, want 2/2/1", tokenCount, quotaCount, licensesCount)
	}

	// 3. Verify 3xx redirect is blocked even on same-origin TLS server.
	redirectQuota.Store(true)
	_, failRedir := collectorV1Alpha.probeAntigravity(context.Background(), &coreauth.Auth{
		ID:       "ag-tls-v1alpha",
		Provider: "antigravity",
		Metadata: map[string]any{"refresh_token": "rt-tls-1"},
	})
	if failRedir == nil || failRedir.statusCode != http.StatusFound || redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect check = (%+v, hits=%d), want status 302 and 0 redirect target hits", failRedir, redirectTargetHits.Load())
	}

	// 4. Shared http.Client and its Transport must remain completely unmutated.
	if sharedClient.CheckRedirect != nil {
		t.Fatal("sharedClient.CheckRedirect was mutated")
	}
	if !baseTransport.ForceAttemptHTTP2 || !slices.Equal(baseTransport.TLSClientConfig.NextProtos, []string{"h2", "http/1.1"}) {
		t.Fatalf("shared transport was mutated: ForceAttemptHTTP2=%v NextProtos=%v", baseTransport.ForceAttemptHTTP2, baseTransport.TLSClientConfig.NextProtos)
	}
}

func TestAntigravityQuotaAutoModeStandaloneFetchLicensesAndFallback(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	const v1InternalQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.7}]}
		]
	}`
	const fetchLicensesBody = `{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Google AI Ultra"}]}`
	const loadCodeAssistBody = `{"currentTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	t.Run("standalone fetch-licenses=true uses v1internal quota and v1alpha fetchLicenses", func(t *testing.T) {
		var v1InternalCalls, v1AlphaQuotaCalls, v1AlphaLicensesCalls, loadAssistCalls, tokenCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				tokenCalls.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"lic-only-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
			case "/v1alpha:fetchQuotaStatus":
				v1AlphaQuotaCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			case "/v1alpha:fetchLicenses":
				v1AlphaLicensesCalls.Add(1)
				if got := r.Header.Get("X-Goog-User-Project"); got != "proj-lic-only" {
					t.Errorf("standalone fetchLicenses X-Goog-User-Project = %q, want proj-lic-only", got)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer lic-only-tok" {
					t.Errorf("fetchLicenses Authorization = %q, want Bearer lic-only-tok", got)
				}
				_, _ = w.Write([]byte(fetchLicensesBody))
			case "/v1internal:retrieveUserQuotaSummary":
				v1InternalCalls.Add(1)
				_, _ = w.Write([]byte(v1InternalQuotaBody))
			case "/v1internal:loadCodeAssist":
				loadAssistCalls.Add(1)
				_, _ = w.Write([]byte(loadCodeAssistBody))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC) },
			AntigravityAICodeEndpointMode:   "auto",
			AntigravityOAuthTokenURL:        server.URL + "/token",
			AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
			AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
			AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
			AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
				return map[string]bool{
					"use-aicode-jetski-endpoint":      false,
					"use-aicode-preprod-endpoint":     false,
					"dark-launch-aicode-quota-status": false,
					"use-aicode-fetch-licenses":       true,
				}, true
			},
		})
		res, failure := collector.probeAntigravity(context.Background(), &coreauth.Auth{
			ID:       "ag-lic-only",
			Provider: "antigravity",
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-lic-only", "quota_project": "projects/agy-sobi-project", "project_id": "proj-lic-only"},
		})
		if failure != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Ultra" {
			t.Fatalf("standalone fetchLicenses probe = (%+v, %+v), want Ultra plan from v1alpha:fetchLicenses", res, failure)
		}
		if v1InternalCalls.Load() != 1 || v1AlphaQuotaCalls.Load() != 0 || tokenCalls.Load() != 1 || v1AlphaLicensesCalls.Load() != 1 || loadAssistCalls.Load() != 0 {
			t.Fatalf("calls = v1int:%d v1aQuota:%d token:%d v1aLic:%d loadAssist:%d, want 1/0/1/1/0",
				v1InternalCalls.Load(), v1AlphaQuotaCalls.Load(), tokenCalls.Load(), v1AlphaLicensesCalls.Load(), loadAssistCalls.Load())
		}
	})

	t.Run("standalone fetch-licenses=true falls back to loadCodeAssist on scope error and enters cooldown", func(t *testing.T) {
		var tokenCalls, v1AlphaLicensesCalls, loadAssistCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				tokenCalls.Add(1)
				_, _ = w.Write([]byte(`{"access_token":"lic-scope-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
			case "/v1alpha:fetchLicenses":
				v1AlphaLicensesCalls.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`))
			case "/v1internal:retrieveUserQuotaSummary":
				_, _ = w.Write([]byte(v1InternalQuotaBody))
			case "/v1internal:loadCodeAssist":
				loadAssistCalls.Add(1)
				_, _ = w.Write([]byte(loadCodeAssistBody))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		now := time.Date(2026, 12, 1, 14, 10, 0, 0, time.UTC)
		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeEndpointMode:   "auto",
			AntigravityOAuthTokenURL:        server.URL + "/token",
			AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
			AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
			AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
			AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
				return map[string]bool{"use-aicode-fetch-licenses": true}, true
			},
		})
		auth := &coreauth.Auth{
			ID:       "ag-lic-scope-fallback",
			Provider: "antigravity",
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-lic-fb", "project_id": "proj-lic-fb"},
		}
		res1, fail1 := collector.probeAntigravity(context.Background(), auth)
		if fail1 != nil || len(res1.windows) != 2 || res1.plan == nil || res1.plan.Name != "Pro" {
			t.Fatalf("round 1 scope fallback = (%+v, %+v), want Pro plan from loadCodeAssist", res1, fail1)
		}
		if tokenCalls.Load() != 1 || v1AlphaLicensesCalls.Load() != 1 || loadAssistCalls.Load() != 1 {
			t.Fatalf("round 1 calls = token:%d v1aLic:%d loadAssist:%d, want 1/1/1", tokenCalls.Load(), v1AlphaLicensesCalls.Load(), loadAssistCalls.Load())
		}

		// Second call inside cooldown must skip /token and fetchLicenses directly to loadCodeAssist.
		now = now.Add(5 * time.Minute)
		res2, fail2 := collector.probeAntigravity(context.Background(), auth)
		if fail2 != nil || res2.plan == nil || res2.plan.Name != "Pro" {
			t.Fatalf("round 2 cooldown fallback = (%+v, %+v)", res2, fail2)
		}
		if tokenCalls.Load() != 1 || v1AlphaLicensesCalls.Load() != 1 || loadAssistCalls.Load() != 2 {
			t.Fatalf("round 2 calls = token:%d v1aLic:%d loadAssist:%d, want 1/1/2", tokenCalls.Load(), v1AlphaLicensesCalls.Load(), loadAssistCalls.Load())
		}
	})
}

func TestAntigravityQuotaV1InternalAndLoadCodeAssistInBandRPCErrors(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	const v1InternalQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.7}]}
		]
	}`

	t.Run("v1internal quota HTTP 200 in-band RPC errors classify cleanly and stop on auth error", func(t *testing.T) {
		cases := []struct {
			name           string
			body           string
			wantCode       string
			wantStatusCode int
			wantSecondHits int32
		}{
			{
				name:           "object UNAUTHENTICATED stops retries",
				body:           `{"error":{"code":16,"status":"UNAUTHENTICATED","message":"invalid token"}}`,
				wantCode:       "UPSTREAM_AUTH_REJECTED",
				wantStatusCode: http.StatusUnauthorized,
				wantSecondHits: 0,
			},
			{
				name:           "array-wrapped PERMISSION_DENIED stops retries",
				body:           `[{"error":{"code":7,"status":"PERMISSION_DENIED","message":"forbidden"}}]`,
				wantCode:       "UPSTREAM_AUTH_REJECTED",
				wantStatusCode: http.StatusForbidden,
				wantSecondHits: 0,
			},
			{
				name:           "nested response.error RESOURCE_EXHAUSTED retries secondary",
				body:           `{"response":{"error":{"code":8,"status":"RESOURCE_EXHAUSTED","message":"rate limited"}}}`,
				wantCode:       "UPSTREAM_RATE_LIMITED",
				wantStatusCode: http.StatusTooManyRequests,
				wantSecondHits: 1,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var secondHits atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/secondary" {
						secondHits.Add(1)
					}
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer server.Close()

				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                         "home-a",
					Now:                           func() time.Time { return time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC) },
					AntigravityAICodeEndpointMode: "v1internal",
					AntigravityURLs:               []string{server.URL + "/primary", server.URL + "/secondary"},
				})
				_, failure := collector.probeAntigravity(context.Background(), &coreauth.Auth{
					ID:       "ag-v1int-rpc",
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "tok", "project_id": "proj-1"},
				})
				if failure == nil || failure.code != tc.wantCode || failure.statusCode != tc.wantStatusCode {
					t.Fatalf("v1internal in-band RPC failure = %+v, want code=%q status=%d", failure, tc.wantCode, tc.wantStatusCode)
				}
				if secondHits.Load() != tc.wantSecondHits {
					t.Fatalf("secondary endpoint hits = %d, want %d", secondHits.Load(), tc.wantSecondHits)
				}
			})
		}
	})

	t.Run("loadCodeAssist HTTP 200 nested response.error preserves existing persisted plan", func(t *testing.T) {
		now := time.Date(2026, 12, 1, 15, 10, 0, 0, time.UTC)
		repo := newCollectorTestRepository(t)
		seedCollectorProviderAuth(t, repo, "ag-plan-preserve", "antigravity", map[string]any{
			"type":         "antigravity",
			"access_token": "tok-plan",
			"project_id":   "proj-plan",
		})
		// Seed an existing persisted Ultra plan.
		expiresAt := now.Add(time.Hour)
		if _, errSeed := repo.UpsertQuotaSnapshot(context.Background(), cluster.QuotaSnapshotWrite{
			CredentialID: "ag-plan-preserve", QuotaStatus: "healthy", CollectionStatus: "success", Source: "active_probe",
			ObservedAt: &now, ExpiresAt: &expiresAt, Plan: &cluster.QuotaPlan{Name: "Ultra", Premium: true},
			ReplacePlan: true, ReplaceWindows: true,
		}); errSeed != nil {
			t.Fatalf("UpsertQuotaSnapshot() error = %v", errSeed)
		}

		for _, rpcBody := range []string{
			`{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}}`,
			`[{"error":{"code":16,"status":"UNAUTHENTICATED","message":"expired"}}]`,
		} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1internal:retrieveUserQuotaSummary":
					_, _ = w.Write([]byte(v1InternalQuotaBody))
				case "/v1internal:loadCodeAssist":
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(rpcBody))
				default:
					http.NotFound(w, r)
				}
			}))
			now = now.Add(time.Minute)
			collector := NewCollector(repo, Options{
				Owner:                         "home-a",
				Now:                           func() time.Time { return now },
				AntigravityAICodeEndpointMode: "v1internal",
				AntigravityURLs:               []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
				AntigravityCodeAssistURL:      server.URL + "/v1internal:loadCodeAssist",
			})
			accepted, errTrigger := collector.TriggerCollection(context.Background(), map[string]struct{}{"ag-plan-preserve": {}}, nil)
			if errTrigger != nil || accepted != 1 {
				server.Close()
				t.Fatalf("TriggerCollection() = (%d, %v), want (1, nil)", accepted, errTrigger)
			}
			collector.Wait()
			server.Close()

			item, errGet := repo.GetQuotaCredential(context.Background(), "ag-plan-preserve", now.Add(time.Minute))
			if errGet != nil {
				t.Fatalf("GetQuotaCredential() error = %v", errGet)
			}
			if item.CollectionStatus != "partial" || item.Plan == nil || item.Plan.Name != "Ultra" {
				t.Fatalf("rpcBody=%s overwrote plan or missed partial status: %+v", rpcBody, item)
			}
			if item.Error == nil || item.Error.Code != "UPSTREAM_AUTH_REJECTED" {
				t.Fatalf("rpcBody=%s error = %+v, want UPSTREAM_AUTH_REJECTED", rpcBody, item.Error)
			}
		}
	})
}

func TestAntigravityQuotaExactJSONInt64GrammarAndCredits(t *testing.T) {
	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	validCases := []struct {
		name     string
		jsonExpr string
		want     int64
	}{
		{"number 1e3", `1e3`, 1000},
		{"string 1e3", `"1e3"`, 1000},
		{"number 1.5e2", `1.5e2`, 150},
		{"string 1.5e2", `"1.5e2"`, 150},
		{"number 100.0", `100.0`, 100},
		{"string 100.0", `"100.0"`, 100},
		{"number zero", `0`, 0},
		{"string negative zero decimal", `"-0.0"`, 0},
		{"number MaxInt64", `9223372036854775807`, math.MaxInt64},
		{"string MaxInt64", `"9223372036854775807"`, math.MaxInt64},
		{"number MinInt64", `-9223372036854775808`, math.MinInt64},
		{"string MinInt64", `"-9223372036854775808"`, math.MinInt64},
		{"string MaxInt64.0", `"9223372036854775807.0"`, math.MaxInt64},
		{"string 100e-2", `"100e-2"`, 1},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			res := ojson.Parse(`{"v":` + tc.jsonExpr + `}`).Get("v")
			got, ok := sdkgrant.ParseAntigravityInt64(res)
			if !ok || got != tc.want {
				t.Fatalf("sdkgrant.ParseAntigravityInt64(%s) = (%d, %v), want (%d, true)", tc.jsonExpr, got, ok, tc.want)
			}
			body := fmt.Sprintf(`{"quotaSummary":{"groups":[]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":%s}]}`, tc.jsonExpr)
			parsed, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint([]byte(body), now, false)
			if errParse != nil || len(parsed.availableCredits) != 1 || parsed.availableCredits[0].creditAmount != tc.want {
				t.Fatalf("availableCredits(%s) = (%+v, %v), want creditAmount=%d", tc.jsonExpr, parsed.availableCredits, errParse, tc.want)
			}
		})
	}

	invalidCases := []struct {
		name     string
		jsonExpr string
	}{
		{"string leading plus", `"+1"`},
		{"string leading zero", `"01"`},
		{"string leading zero scientific", `"01e2"`},
		{"string surrounding spaces", `" 1e2 "`},
		{"number fractional 12.5", `12.5`},
		{"string fractional 12.5", `"12.5"`},
		{"number overflow", `9223372036854775808`},
		{"string overflow", `"9223372036854775808"`},
		{"number underflow", `-9223372036854775809`},
		{"string underflow", `"-9223372036854775809"`},
		{"string huge exponent", `"1e19"`},
		{"string trailing dot", `"1."`},
		{"string leading dot", `".5"`},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			res := ojson.Parse(`{"v":` + tc.jsonExpr + `}`).Get("v")
			if got, ok := sdkgrant.ParseAntigravityInt64(res); ok {
				t.Fatalf("sdkgrant.ParseAntigravityInt64(%s) = (%d, true), want (0, false)", tc.jsonExpr, got)
			}
			body := fmt.Sprintf(`{"quotaSummary":{"groups":[]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":%s}]}`, tc.jsonExpr)
			if _, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint([]byte(body), now, false); errParse == nil {
				t.Fatalf("availableCredits(%s) unexpectedly succeeded", tc.jsonExpr)
			}
		})
	}
}

func TestAntigravityQuotaBusinessOmittedRemainingAndExplicitWindowPrecedence(t *testing.T) {
	now := time.Date(2026, 12, 1, 16, 30, 0, 0, time.UTC)

	t.Run("business bucket omitting both remainingFraction and remainingAmount is skipped rather than 0 percent", func(t *testing.T) {
		const bizBody = `{
			"groups": [
				{
					"displayName": "Enterprise Pool",
					"buckets": [
						{"bucketId": "biz-unset", "displayName": "Unset Remaining", "window": "86400s"},
						{"bucketId": "biz-zero", "displayName": "Explicit Zero", "window": "3600s", "remainingFraction": 0},
						{"bucketId": "biz-half", "displayName": "Half Pool", "window": "18000s", "remainingFraction": 0.5}
					]
				}
			],
			"overageInfo": {"enabled": false}
		}`
		parsed, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint([]byte(bizBody), now, true)
		if errParse != nil {
			t.Fatalf("parseAntigravityV1AlphaQuotaStatusForEndpoint() error = %v", errParse)
		}
		if len(parsed.windows) != 2 {
			t.Fatalf("business windows = %+v, want exactly 2 windows (biz-unset skipped)", parsed.windows)
		}
		for _, w := range parsed.windows {
			if w.ID == "antigravity-biz-unset" {
				t.Fatalf("omitted remaining business bucket emitted fake depleted window: %+v", w)
			}
		}
		if parsed.windows[0].ID != "antigravity-biz-zero" || parsed.windows[0].RemainingRatio == nil || *parsed.windows[0].RemainingRatio != 0 || parsed.windows[0].Status != "exhausted" {
			t.Fatalf("explicit remainingFraction=0 business window = %+v", parsed.windows[0])
		}
		if parsed.windows[1].ID != "antigravity-biz-half" || parsed.windows[1].WindowSeconds == nil || *parsed.windows[1].WindowSeconds != 18000 || parsed.windows[1].PeriodUnit != "hour" {
			t.Fatalf("half business window = %+v", parsed.windows[1])
		}
	})

	t.Run("business bucket explicit window overrides known consumer bucket preset", func(t *testing.T) {
		const bizKnownIDBody = `{
			"groups": [
				{
					"displayName": "Enterprise Gemini",
					"buckets": [
						{
							"bucketId": "gemini-weekly",
							"window": "86400s",
							"remainingFraction": 0.75
						}
					]
				}
			],
			"overageInfo": {"enabled": true}
		}`
		parsed, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint([]byte(bizKnownIDBody), now, true)
		if errParse != nil {
			t.Fatalf("parseAntigravityV1AlphaQuotaStatusForEndpoint() error = %v", errParse)
		}
		if len(parsed.windows) != 1 {
			t.Fatalf("windows = %+v, want 1", parsed.windows)
		}
		w := parsed.windows[0]
		if w.ID != "antigravity-gemini-weekly" {
			t.Fatalf("window ID = %q, want antigravity-gemini-weekly", w.ID)
		}
		if w.WindowSeconds == nil || *w.WindowSeconds != 86400 || w.PeriodUnit != "day" || w.PeriodValue == nil || *w.PeriodValue != 1 {
			t.Fatalf("business gemini-weekly with window=86400s got unit=%q value=%v seconds=%v, want day/1/86400", w.PeriodUnit, w.PeriodValue, w.WindowSeconds)
		}
	})
}

func TestAntigravityQuotaBusinessRemainingAmountTimedWindowRollingVsBalance(t *testing.T) {
	now := time.Date(2026, 12, 1, 16, 45, 0, 0, time.UTC)
	const bizBody = `{
		"groups": [
			{
				"displayName": "Enterprise Credits",
				"buckets": [
					{
						"bucketId": "biz-timed-90s",
						"displayName": "Short Rolling Credits",
						"window": "90s",
						"remainingAmount": "250"
					},
					{
						"bucketId": "biz-no-window",
						"displayName": "Prepaid Balance",
						"remainingAmount": "500"
					},
					{
						"bucketId": "biz-zero-window",
						"displayName": "Zero Window Balance",
						"window": "0s",
						"remainingAmount": "100"
					},
					{
						"bucketId": "gemini-weekly",
						"window": "90s",
						"remainingAmount": "75"
					}
				]
			}
		],
		"overageInfo": {"enabled": true}
	}`

	parsed, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint([]byte(bizBody), now, true)
	if errParse != nil {
		t.Fatalf("parseAntigravityV1AlphaQuotaStatusForEndpoint() error = %v", errParse)
	}
	if len(parsed.windows) != 4 {
		t.Fatalf("windows = %+v, want 4 buckets", parsed.windows)
	}

	byID := make(map[string]cluster.QuotaWindow, len(parsed.windows))
	for _, w := range parsed.windows {
		byID[w.ID] = w
	}

	timed := byID["antigravity-biz-timed-90s"]
	if timed.WindowSeconds == nil || *timed.WindowSeconds != 90 {
		t.Fatalf("biz-timed-90s WindowSeconds = %v, want 90", timed.WindowSeconds)
	}
	if timed.PeriodUnit != "unknown" {
		t.Fatalf("biz-timed-90s PeriodUnit = %q, want unknown", timed.PeriodUnit)
	}
	if timed.Mode != "rolling" {
		t.Fatalf("biz-timed-90s Mode = %q, want rolling", timed.Mode)
	}
	if timed.Unit != "credits" || timed.Remaining == nil || *timed.Remaining != 250 {
		t.Fatalf("biz-timed-90s unit/remaining = (%q, %v), want (credits, 250)", timed.Unit, timed.Remaining)
	}

	noWindow := byID["antigravity-biz-no-window"]
	if noWindow.WindowSeconds != nil {
		t.Fatalf("biz-no-window WindowSeconds = %v, want nil", noWindow.WindowSeconds)
	}
	if noWindow.Mode != "balance" {
		t.Fatalf("biz-no-window Mode = %q, want balance", noWindow.Mode)
	}
	if noWindow.Unit != "credits" || noWindow.Remaining == nil || *noWindow.Remaining != 500 {
		t.Fatalf("biz-no-window unit/remaining = (%q, %v), want (credits, 500)", noWindow.Unit, noWindow.Remaining)
	}

	zeroWindow := byID["antigravity-biz-zero-window"]
	if zeroWindow.WindowSeconds != nil || zeroWindow.Mode != "balance" {
		t.Fatalf("biz-zero-window = (WindowSeconds=%v, Mode=%q), want (nil, balance)", zeroWindow.WindowSeconds, zeroWindow.Mode)
	}

	knownTimed := byID["antigravity-gemini-weekly"]
	if knownTimed.WindowSeconds == nil || *knownTimed.WindowSeconds != 90 || knownTimed.PeriodUnit != "unknown" || knownTimed.Mode != "rolling" {
		t.Fatalf("known bucket with 90s remainingAmount = (WindowSeconds=%v, PeriodUnit=%q, Mode=%q), want (90, unknown, rolling)",
			knownTimed.WindowSeconds, knownTimed.PeriodUnit, knownTimed.Mode)
	}
}

func TestAntigravityQuotaDarkLaunchShadowConcurrencyCapNonBlocking(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	if got := (&Collector{}).antigravityShadowConcurrencyLimit(); got != defaultAntigravityShadowConcurrency {
		t.Fatalf("default antigravityShadowConcurrencyLimit() = %d, want %d", got, defaultAntigravityShadowConcurrency)
	}

	const v1InternalQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.85}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.75}]}
		]
	}`
	const v1AlphaQuotaBody = `{
		"quotaSummary": {
			"groups": [
				{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.25}]},
				{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.15}]}
			]
		}
	}`
	const loadCodeAssistBody = `{"currentTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	shadowEntered := make(chan struct{}, 8)
	releaseShadows := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(releaseShadows) }) }
	defer releaseAll()

	var activeShadows atomic.Int32
	var maxActiveShadows atomic.Int32
	var shadowCalls atomic.Int32
	var v1InternalCalls atomic.Int32

	now := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)
	collector := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		ProbeTimeout:                    5 * time.Second,
		ProviderConcurrency:             2,
		AntigravityAICodeEndpointMode:   "auto",
		AntigravityOAuthTokenURL:        "https://oauth2.googleapis.com/token",
		AntigravityAICodeQuotaStatusURL: "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus",
		AntigravityAICodeLicensesURL:    "https://aicode.googleapis.com/v1alpha:fetchLicenses",
		AntigravityURLs:                 []string{"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"},
		AntigravityCodeAssistURL:        "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
			return map[string]bool{
				"use-aicode-jetski-endpoint":      false,
				"use-aicode-preprod-endpoint":     false,
				"dark-launch-aicode-quota-status": true,
				"use-aicode-fetch-licenses":       false,
			}, true
		},
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1internal:retrieveUserQuotaSummary":
					v1InternalCalls.Add(1)
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1InternalQuotaBody)), Request: r}, nil
				case "/v1internal:loadCodeAssist":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(loadCodeAssistBody)), Request: r}, nil
				case "/token":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"shadow-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
				case "/v1alpha:fetchQuotaStatus":
					cur := activeShadows.Add(1)
					defer activeShadows.Add(-1)
					for {
						prev := maxActiveShadows.Load()
						if cur <= prev || maxActiveShadows.CompareAndSwap(prev, cur) {
							break
						}
					}
					shadowCalls.Add(1)
					shadowEntered <- struct{}{}
					select {
					case <-releaseShadows:
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1AlphaQuotaBody)), Request: r}, nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected: " + r.URL.String())), Request: r}, nil
				}
			})}, nil
		},
	})
	// SQLite NewCollector clamps ProviderConcurrency to 1 for single-writer DB access;
	// set 2 before dispatching probes to exercise multi-slot shadow capping.
	collector.options.ProviderConcurrency = 2
	defer collector.Stop()

	if got := collector.antigravityShadowConcurrencyLimit(); got != 2 {
		t.Fatalf("antigravityShadowConcurrencyLimit() = %d, want 2", got)
	}

	creds := []*coreauth.Auth{
		{ID: "ag-shadow-cap-1", Provider: "antigravity", Metadata: map[string]any{"access_token": "tok-1", "refresh_token": "rt-cap-1", "project_id": "proj-cap-1"}},
		{ID: "ag-shadow-cap-2", Provider: "antigravity", Metadata: map[string]any{"access_token": "tok-2", "refresh_token": "rt-cap-2", "project_id": "proj-cap-2"}},
		{ID: "ag-shadow-cap-3", Provider: "antigravity", Metadata: map[string]any{"access_token": "tok-3", "refresh_token": "rt-cap-3", "project_id": "proj-cap-3"}},
	}

	type probeOutcome struct {
		res  probeResult
		fail *probeError
	}
	outcomes := make([]probeOutcome, len(creds))
	startGate := make(chan struct{})
	var probesWG sync.WaitGroup
	for i, cred := range creds {
		probesWG.Add(1)
		go func(idx int, auth *coreauth.Auth) {
			defer probesWG.Done()
			<-startGate
			res, fail := collector.probeAntigravity(context.Background(), auth)
			outcomes[idx] = probeOutcome{res: res, fail: fail}
		}(i, cred)
	}
	close(startGate)

	// All 3 authoritative v1internal probes MUST complete immediately while the 2 shadow slots remain blocked.
	probesDone := make(chan struct{})
	go func() {
		probesWG.Wait()
		close(probesDone)
	}()
	select {
	case <-probesDone:
	case <-time.After(3 * time.Second):
		t.Fatal("authoritative v1internal probes blocked on capped shadow evaluations")
	}

	for i, out := range outcomes {
		if out.fail != nil || len(out.res.windows) != 2 || out.res.plan == nil || out.res.plan.Name != "Pro" {
			t.Fatalf("credential %d authoritative probe = (%+v, %+v), want Pro with 2 windows", i, out.res, out.fail)
		}
	}

	// Deterministically wait for the 2 admitted shadow probes to block inside fetchQuotaStatus.
	for i := 0; i < 2; i++ {
		select {
		case <-shadowEntered:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for shadow slot %d/2 to start", i+1)
		}
	}

	if gotMax := maxActiveShadows.Load(); gotMax != 2 {
		t.Fatalf("maxActiveShadows = %d, want 2", gotMax)
	}
	if gotCalls := shadowCalls.Load(); gotCalls != 2 {
		t.Fatalf("shadowCalls while saturated = %d, want 2 (3rd credential must skip non-blockingly)", gotCalls)
	}

	releaseAll()
	collector.WaitShadow()

	if v1InternalCalls.Load() != 3 || shadowCalls.Load() != 2 || maxActiveShadows.Load() != 2 {
		t.Fatalf("post-burst counts v1internal=%d shadowCalls=%d maxActive=%d, want 3/2/2",
			v1InternalCalls.Load(), shadowCalls.Load(), maxActiveShadows.Load())
	}

	// Once slots drain, a subsequent probe for the 3rd credential can launch a shadow evaluation normally.
	resAfter, failAfter := collector.probeAntigravity(context.Background(), creds[2])
	if failAfter != nil || len(resAfter.windows) != 2 {
		t.Fatalf("probe after shadow drain = (%+v, %+v)", resAfter, failAfter)
	}
	collector.WaitShadow()
	if shadowCalls.Load() != 3 {
		t.Fatalf("shadowCalls after drain = %d, want 3", shadowCalls.Load())
	}
}

func TestAntigravityQuotaDarkLaunchShadowConcurrentWaitAndStopRaceSafety(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	const v1AlphaQuotaBody = `{
		"quotaSummary": {
			"groups": [
				{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.5}]},
				{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.5}]}
			]
		}
	}`
	now := time.Date(2026, 12, 1, 17, 30, 0, 0, time.UTC)
	authoritative := probeResult{
		windows: []cluster.QuotaWindow{
			{ID: "antigravity-gemini-weekly", RemainingRatio: quotaFloatPtr(0.5)},
		},
	}

	// Phase 1: hammer concurrent shadow launches + WaitShadow() across rapid 0->N->0 transitions.
	fastCollector := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		ProbeTimeout:                    5 * time.Second,
		AntigravityAICodeEndpointMode:   "auto",
		AntigravityOAuthTokenURL:        "https://oauth2.googleapis.com/token",
		AntigravityAICodeQuotaStatusURL: "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus",
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/token":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"race-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
				case "/v1alpha:fetchQuotaStatus":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(v1AlphaQuotaBody)), Request: r}, nil
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected")), Request: r}, nil
				}
			})}, nil
		},
	})
	fastCollector.options.ProviderConcurrency = 8
	defer fastCollector.Stop()

	launchDone := make(chan struct{})
	var launchersWG sync.WaitGroup
	for worker := 0; worker < 6; worker++ {
		launchersWG.Add(1)
		go func(w int) {
			defer launchersWG.Done()
			for iter := 0; iter < 25; iter++ {
				id := fmt.Sprintf("ag-race-%d", (w*7+iter)%12)
				auth := &coreauth.Auth{
					ID:       id,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": "rt-" + id, "project_id": "proj-" + id},
				}
				fastCollector.launchAntigravityAICodeQuotaShadowEval(auth, "antigravity/test", authoritative)
			}
		}(worker)
	}

	var waitersWG sync.WaitGroup
	for waiter := 0; waiter < 4; waiter++ {
		waitersWG.Add(1)
		go func() {
			defer waitersWG.Done()
			for {
				fastCollector.WaitShadow()
				select {
				case <-launchDone:
					return
				default:
				}
			}
		}()
	}

	launchersWG.Wait()
	close(launchDone)
	waitersWG.Wait()
	fastCollector.WaitShadow()

	fastCollector.shadowMu.Lock()
	remainingFast := len(fastCollector.shadowInFlight)
	fastCollector.shadowMu.Unlock()
	if remainingFast != 0 {
		t.Fatalf("fastCollector shadowInFlight after WaitShadow = %d, want 0", remainingFast)
	}

	// Phase 2: concurrent shadow launches + WaitShadow() + duplicate Stop() cancellation.
	entered := make(chan struct{}, 16)
	var blockedCalls atomic.Int32
	stopCollector := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		ProbeTimeout:                    5 * time.Second,
		AntigravityAICodeEndpointMode:   "auto",
		AntigravityOAuthTokenURL:        "https://oauth2.googleapis.com/token",
		AntigravityAICodeQuotaStatusURL: "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus",
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/token":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"stop-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)), Request: r}, nil
				case "/v1alpha:fetchQuotaStatus":
					blockedCalls.Add(1)
					select {
					case entered <- struct{}{}:
					default:
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected")), Request: r}, nil
				}
			})}, nil
		},
	})
	stopCollector.options.ProviderConcurrency = 4

	stopLaunchDone := make(chan struct{})
	var stopLaunchersWG sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		stopLaunchersWG.Add(1)
		go func(w int) {
			defer stopLaunchersWG.Done()
			for iter := 0; iter < 30; iter++ {
				id := fmt.Sprintf("ag-stop-race-%d-%d", w, iter)
				auth := &coreauth.Auth{
					ID:       id,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": "rt-" + id, "project_id": "proj-" + id},
				}
				stopCollector.launchAntigravityAICodeQuotaShadowEval(auth, "antigravity/test", authoritative)
			}
		}(worker)
	}

	var stopWaitersWG sync.WaitGroup
	for waiter := 0; waiter < 2; waiter++ {
		stopWaitersWG.Add(1)
		go func() {
			defer stopWaitersWG.Done()
			for {
				stopCollector.WaitShadow()
				select {
				case <-stopLaunchDone:
					return
				default:
				}
			}
		}()
	}

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stop-race shadow probe to enter fetchQuotaStatus")
	}

	var stopCallsWG sync.WaitGroup
	for i := 0; i < 2; i++ {
		stopCallsWG.Add(1)
		go func() {
			defer stopCallsWG.Done()
			stopCollector.Stop()
		}()
	}
	stopCallsWG.Wait()
	stopLaunchersWG.Wait()
	close(stopLaunchDone)
	stopWaitersWG.Wait()

	stopCollector.shadowMu.Lock()
	remainingStopped := len(stopCollector.shadowInFlight)
	stopCollector.shadowMu.Unlock()
	if remainingStopped != 0 {
		t.Fatalf("stopCollector shadowInFlight after Stop = %d, want 0", remainingStopped)
	}

	callsAfterStop := blockedCalls.Load()
	stopCollector.launchAntigravityAICodeQuotaShadowEval(&coreauth.Auth{
		ID:       "ag-post-stop",
		Provider: "antigravity",
		Metadata: map[string]any{"refresh_token": "rt-post-stop", "project_id": "proj-post-stop"},
	}, "antigravity/test", authoritative)
	stopCollector.WaitShadow()
	if blockedCalls.Load() != callsAfterStop {
		t.Fatalf("shadow launched after Stop(): calls=%d, want %d", blockedCalls.Load(), callsAfterStop)
	}
}

func TestAntigravityAICodeQuotaProjectRequests(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var quotaRequest, licenseRequest *http.Request
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/token":
			body = `{"access_token":"tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`
		case "/v1alpha:fetchQuotaStatus":
			quotaRequest = r
			body = `{"groups":[{"buckets":[{"bucketId":"biz-1","window":"5h","remainingFraction":0.5}]}],"overageInfo":{"enabled":false}}`
		case "/v1alpha:fetchLicenses":
			licenseRequest = r
			body = `{"licenses":[{"userTier":"g1-pro-tier"}]}`
		default:
			return nil, fmt.Errorf("unexpected request path: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	collector := NewCollector(newCollectorTestRepository(t), Options{
		AntigravityAICodeEndpointMode:   "v1alpha",
		AntigravityAICodeQuotaStatusURL: "https://businessaicode.googleapis.com/v1alpha:fetchQuotaStatus",
		AntigravityAICodeLicensesURL:    "https://businessaicode.googleapis.com/v1alpha:fetchLicenses",
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return client, nil
		},
	})
	t.Cleanup(collector.Stop)

	for _, tc := range []struct {
		name, attr, quota, project, alias, want string
	}{
		{"attribute first", "qp-attr", "qp-meta", "proj-canonical", "proj-alias", "qp-attr"},
		{"metadata quota first", "", "  projects/qp-meta  ", "proj-canonical", "proj-alias", "qp-meta"},
		{"project before alias", "", "", "proj-canonical", "proj-alias", "proj-canonical"},
		{"legacy alias", "", "", "", "proj-legacy", "proj-legacy"},
		{"invalid fields before alias", "projects/", "invalid\r\n", "projects/", "proj-alias", "proj-alias"},
		{"placeholder before project", "", "projects/default-cli-project", "fallback-valid", "", "fallback-valid"},
		{"placeholders before alias", "OUTSIDE-OF-PROJECT", "projects/agy-sobi-project", "default-cli-project", "proj-alias", "proj-alias"},
		{"only placeholders", "PROJECTS/AGY-SOBI-PROJECT", "outside-of-project", "projects/default-cli-project", "", ""},
		{"nested prefix", "", "projects/projects/p", "", "", ""},
		{"mixed case nested prefix", "", "PROJECTS/projects/p", "", "", ""},
		{"empty project", "", "projects/", "", "", ""},
		{"nested path", "", "projects/a/b", "", "", ""},
		{"bare path", "", "a/b", "", "", ""},
		{"embedded space", "", "projects/proj a", "", "", ""},
		{"trailing newline", "", "proj\r\n", "", "", ""},
		{"leading newline", "", "\r\nproj", "", "", ""},
		{"tabs", "", "\tproj\t", "", "", ""},
		{"control character", "", "proj\x00id", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quotaRequest, licenseRequest = nil, nil
			auth := &coreauth.Auth{
				ID: "ag-qp", Provider: "antigravity",
				Attributes: map[string]string{"quota_project": tc.attr, "auth_mode": "business_licensed_enterprise"},
				Metadata:   map[string]any{"refresh_token": "rt", "quota_project": tc.quota, "project_id": tc.project, "quotaProject": tc.alias},
			}
			if _, failure := collector.probeAntigravity(t.Context(), auth); failure != nil {
				t.Fatalf("probeAntigravity() failed: %+v", failure)
			}
			if quotaRequest == nil || licenseRequest == nil {
				t.Fatal("expected both quota and license requests")
			}
			var wantHeader []string
			wantParent := ""
			if tc.want != "" {
				wantHeader = []string{tc.want}
				wantParent = "projects/" + tc.want
			}
			for _, req := range []*http.Request{quotaRequest, licenseRequest} {
				if got := req.Header.Values("X-Goog-User-Project"); !slices.Equal(got, wantHeader) {
					t.Errorf("%s X-Goog-User-Project = %q, want %q", req.URL.Path, got, wantHeader)
				}
			}
			query := quotaRequest.URL.Query()
			if got := query.Get("parent"); got != wantParent || query.Has("parent") != (tc.want != "") {
				t.Errorf("quota parent = %q, want %q", got, wantParent)
			}
		})
	}
}

func TestAntigravityQuotaEndpointPrecedence(t *testing.T) {
	const (
		prod     = "https://aicode.googleapis.com"
		business = "https://businessaicode.googleapis.com"
		preprod  = "https://preprod-aicode.sandbox.googleapis.com"
		override = "https://proxy.example.com/custom/quota"
	)
	for _, tc := range []struct {
		name                    string
		env                     string
		attrs                   map[string]string
		meta                    map[string]any
		quotaOverride           string
		preprod                 bool
		wantQuota, wantLicenses string
	}{
		{name: "invalid environment falls back to credential", env: "http://proxy.example.com", attrs: map[string]string{"baseUrl": business}, wantQuota: business, wantLicenses: business},
		{name: "loopback override wins", env: "http://127.0.0.1:9000/", attrs: map[string]string{"base_url": business}, preprod: true, wantQuota: "http://127.0.0.1:9000", wantLicenses: "http://127.0.0.1:9000"},
		{name: "environment path rejected", env: "https://proxy.example.com/path", preprod: true, wantQuota: preprod, wantLicenses: preprod},
		{name: "individual metadata before attribute list", attrs: map[string]string{"base_urls": prod}, meta: map[string]any{"baseUrl": business}, wantQuota: business, wantLicenses: business},
		{name: "attribute list before metadata list", attrs: map[string]string{"baseUrls": "https://evil.example.com," + business}, meta: map[string]any{"base_urls": []string{preprod}}, wantQuota: business, wantLicenses: business},
		{name: "explicit quota URL disables preprod", quotaOverride: override, preprod: true, wantLicenses: prod},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AICODE_ENDPOINT_URL", tc.env)
			collector := &Collector{options: Options{AntigravityAICodeQuotaStatusURL: tc.quotaOverride}}
			auth := &coreauth.Auth{Attributes: tc.attrs, Metadata: tc.meta}
			before := maps.Clone(auth.Attributes)
			quotaURL, licensesURL := collector.resolveAntigravityAICodeEndpoints(auth, tc.preprod)
			if !maps.Equal(auth.Attributes, before) {
				t.Error("quota endpoint resolution changed the source credential")
			}
			wantQuota := tc.quotaOverride
			if wantQuota == "" {
				wantQuota = tc.wantQuota + "/v1alpha:fetchQuotaStatus"
			}
			if quotaURL != wantQuota || licensesURL != tc.wantLicenses+"/v1alpha:fetchLicenses" {
				t.Fatalf("quota URL = %q, licenses URL = %q", quotaURL, licensesURL)
			}
		})
	}
}

func TestAntigravityQuotaCustomAICodeBaseURLCandidateScanAndControlChars(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	// Control characters and non-ASCII whitespace MUST be rejected before trimming.
	for _, raw := range []string{
		"https://businessaicode.googleapis.com\r\n",
		"https://businessaicode.googleapis.com\n",
		"\thttps://businessaicode.googleapis.com",
		"\u00a0https://businessaicode.googleapis.com",
		"https://businessaicode.googleapis.com\u00a0",
	} {
		auth := &coreauth.Auth{Attributes: map[string]string{"base_url": raw}}
		if got, _ := sdk.ResolveAntigravityCustomAICodeBaseURL(antigravityQuotaEndpointCredential(auth)); got != "" {
			t.Fatalf("invalid quota origin %q resolved to %q", raw, got)
		}
	}
	spaced := &coreauth.Auth{Metadata: map[string]any{"base_url": "  https://businessaicode.googleapis.com/  "}}
	if got, _ := sdk.ResolveAntigravityCustomAICodeBaseURL(antigravityQuotaEndpointCredential(spaced)); got != "https://businessaicode.googleapis.com" {
		t.Fatalf("quota origin with outer spaces = %q", got)
	}

	// Invalid Attributes["base_url"] (http://) MUST be skipped so valid Metadata["base_url"] (https://) wins.
	fallbackAuth := &coreauth.Auth{
		ID:         "ag-quota-base-scan",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
	}
	if got, _ := sdk.ResolveAntigravityCustomAICodeBaseURL(antigravityQuotaEndpointCredential(fallbackAuth)); got != "https://businessaicode.googleapis.com" {
		t.Fatalf("ResolveAntigravityCustomAICodeBaseURL(http attr + https meta) = %q, want https://businessaicode.googleapis.com", got)
	}

	// Raw trailing CRLF MUST be rejected even when present alone in Metadata["base_url"].
	crlfAuth := &coreauth.Auth{
		ID:       "ag-quota-base-crlf",
		Provider: "antigravity",
		Metadata: map[string]any{"base_url": "https://businessaicode.googleapis.com\r\n"},
	}
	if got, _ := sdk.ResolveAntigravityCustomAICodeBaseURL(antigravityQuotaEndpointCredential(crlfAuth)); got != "" {
		t.Fatalf("ResolveAntigravityCustomAICodeBaseURL(crlf) = %q, want empty", got)
	}

	// Full candidate scan continues across Attributes["base_urls"] and Metadata["base_urls"].
	attrListAuth := &coreauth.Auth{
		ID:       "ag-quota-base-attr-list",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":  "https://businessaicode.googleapis.com\r\n",
			"base_urls": "http://aicode.googleapis.com,https://businessaicode.googleapis.com/",
		},
		Metadata: map[string]any{
			"base_url":  "http://businessaicode.googleapis.com",
			"baseUrl":   "https://aicode.googleapis.com\n",
			"base_urls": []string{"https://preprod-aicode.sandbox.googleapis.com"},
		},
	}
	if got, _ := sdk.ResolveAntigravityCustomAICodeBaseURL(antigravityQuotaEndpointCredential(attrListAuth)); got != "https://businessaicode.googleapis.com" {
		t.Fatalf("ResolveAntigravityCustomAICodeBaseURL(attr base_urls) = %q, want https://businessaicode.googleapis.com", got)
	}

	metaListAuth := &coreauth.Auth{
		ID:       "ag-quota-base-meta-list",
		Provider: "antigravity",
		Attributes: map[string]string{
			"base_url":  "http://businessaicode.googleapis.com",
			"base_urls": "https://businessaicode.googleapis.com\r\n,https://evil.example.com",
		},
		Metadata: map[string]any{
			"base_urls": []any{"http://aicode.googleapis.com", "https://preprod-aicode.sandbox.googleapis.com/"},
		},
	}
	if got, _ := sdk.ResolveAntigravityCustomAICodeBaseURL(antigravityQuotaEndpointCredential(metaListAuth)); got != "https://preprod-aicode.sandbox.googleapis.com" {
		t.Fatalf("ResolveAntigravityCustomAICodeBaseURL(meta base_urls) = %q, want https://preprod-aicode.sandbox.googleapis.com", got)
	}
}

func TestAntigravityQuotaShadowGETHasNoDeadlineAndCancelsOnStop(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	now := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	authoritative := probeResult{
		windows: []cluster.QuotaWindow{
			{ID: "antigravity-gemini-weekly", RemainingRatio: quotaFloatPtr(0.5)},
		},
	}

	tokenDeadlineCh := make(chan bool, 1)
	shadowDeadlineCh := make(chan bool, 1)
	shadowEntered := make(chan struct{}, 1)
	shadowCancelErrCh := make(chan error, 1)

	// Return a shared client with a non-zero Timeout to verify the shadow path
	// zeroes Timeout on its shallow copy without mutating the shared client.
	sharedClient := &http.Client{
		Timeout: 25 * time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/token":
				_, hasDeadline := r.Context().Deadline()
				tokenDeadlineCh <- hasDeadline
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"shadow-no-deadline-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					Request:    r,
				}, nil
			case "/v1alpha:fetchQuotaStatus":
				_, hasDeadline := r.Context().Deadline()
				shadowDeadlineCh <- hasDeadline
				close(shadowEntered)
				<-r.Context().Done()
				shadowCancelErrCh <- r.Context().Err()
				return nil, r.Context().Err()
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("unexpected path: " + r.URL.Path)),
					Request:    r,
				}, nil
			}
		}),
	}

	collector := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		ProbeTimeout:                    5 * time.Second,
		AntigravityAICodeEndpointMode:   "auto",
		AntigravityOAuthTokenURL:        "https://oauth2.googleapis.com/token",
		AntigravityAICodeQuotaStatusURL: "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus",
		HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
			return sharedClient, nil
		},
	})

	auth := &coreauth.Auth{
		ID:       "ag-shadow-no-deadline",
		Provider: "antigravity",
		Metadata: map[string]any{"refresh_token": "rt-shadow-no-deadline", "project_id": "proj-shadow"},
	}
	collector.launchAntigravityAICodeQuotaShadowEval(auth, "antigravity/test", authoritative)

	select {
	case hasTokenDeadline := <-tokenDeadlineCh:
		if !hasTokenDeadline {
			t.Fatal("token exchange request context had no deadline, want credential-acquisition deadline")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for token exchange request")
	}

	select {
	case <-shadowEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shadow fetchQuotaStatus request")
	}

	select {
	case hasShadowDeadline := <-shadowDeadlineCh:
		if hasShadowDeadline {
			t.Fatal("shadow GET /v1alpha:fetchQuotaStatus request context unexpectedly had a deadline")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shadow deadline observation")
	}

	// Verify shared client Timeout was not mutated by shadow request setup.
	if sharedClient.Timeout != 25*time.Millisecond {
		t.Fatalf("sharedClient.Timeout = %v, want untouched 25ms", sharedClient.Timeout)
	}

	// Verify Stop() cancels the in-flight shadow GET cleanly with context.Canceled.
	stopDone := make(chan struct{})
	go func() {
		collector.Stop()
		close(stopDone)
	}()

	select {
	case errCancel := <-shadowCancelErrCh:
		if errCancel != context.Canceled {
			t.Fatalf("shadow GET cancel err = %v, want context.Canceled", errCancel)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Stop() to cancel in-flight shadow GET")
	}

	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Stop() to drain in-flight shadow GET")
	}
}

func TestCollectorAntigravityStrictSingleScopeAndExact1hCooldown(t *testing.T) {
	if antigravityAICodeScopeCooldownPeriod != time.Hour {
		t.Fatalf("antigravityAICodeScopeCooldownPeriod = %v, want 1h (3600s)", antigravityAICodeScopeCooldownPeriod)
	}
	const legacyQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.6}]}
		]
	}`
	const legacyCodeAssistBody = `{"currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	cases := []struct {
		name      string
		body      string
		malformed bool
	}{
		{name: "missing_scope", body: `{"access_token":"aicode-tok","expires_in":3600}`},
		{name: "multi_scope", body: `{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode https://www.googleapis.com/auth/cloud-platform"}`},
		{name: "wrong_scope", body: `{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/cloud-platform"}`},
		{name: "zero_expires_in", malformed: true, body: `{"access_token":"aicode-tok","expires_in":0,"scope":"https://www.googleapis.com/auth/aicode"}`},
		{name: "empty_access_token", malformed: true, body: `{"access_token":"","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")
			now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

			var tokenCalls, legacyQuotaCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					tokenCalls.Add(1)
					_, _ = w.Write([]byte(tc.body))
				case "/v1internal:retrieveUserQuotaSummary":
					legacyQuotaCalls.Add(1)
					_, _ = w.Write([]byte(legacyQuotaBody))
				case "/v1internal:loadCodeAssist":
					_, _ = w.Write([]byte(legacyCodeAssistBody))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			collector := NewCollector(newCollectorTestRepository(t), Options{
				Owner:                           "home-a",
				Now:                             func() time.Time { return now },
				AntigravityAICodeEndpointMode:   "v1alpha",
				AntigravityOAuthTokenURL:        server.URL + "/token",
				AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
				AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
				AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
				AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
			})
			auth := &coreauth.Auth{
				ID:       "ag-strict-quota-" + tc.name,
				Provider: "antigravity",
				Metadata: map[string]any{
					"access_token":  "legacy-tok",
					"refresh_token": "rt-" + tc.name,
					"project_id":    "proj-1",
				},
			}
			cacheKey := antigravityAICodeCacheKey(auth)
			collector.storeAntigravityAICodeToken(cacheKey, "stale-tok", now.Add(time.Minute), now)

			res, fail := collector.probeAntigravity(context.Background(), auth)
			if tc.malformed {
				if fail == nil || !fail.retryable || fail.code != "UPSTREAM_RESPONSE_INVALID" || tokenCalls.Load() != 1 || legacyQuotaCalls.Load() != 0 || collector.isAntigravityAICodeInScopeCooldown(cacheKey, now) {
					t.Fatal("malformed grant should return a retryable probe error without setting a scope cooldown")
				}
				return
			}
			if fail != nil || len(res.windows) != 2 {
				t.Fatalf("probeAntigravity() = (%+v, %+v), want clean v1internal fallback", res, fail)
			}
			if _, stillCached := collector.cachedAntigravityAICodeToken(cacheKey, now); stillCached {
				t.Fatal("expected cached AICode token evicted on strict scope gate failure")
			}
			if tokenCalls.Load() != 1 || legacyQuotaCalls.Load() != 1 {
				t.Fatalf("calls = token:%d legacy:%d, want 1/1", tokenCalls.Load(), legacyQuotaCalls.Load())
			}

			// At 59m59s: still in 1h cooldown -> must bypass /token.
			now = now.Add(59*time.Minute + 59*time.Second)
			res2, fail2 := collector.probeAntigravity(context.Background(), auth)
			if fail2 != nil || len(res2.windows) != 2 || tokenCalls.Load() != 1 {
				t.Fatalf("at 59m59s: res=%+v fail=%+v tokenCalls=%d, want bypassed /token", res2, fail2, tokenCalls.Load())
			}

			// At 60m00s: cooldown expired -> retries /token.
			now = now.Add(time.Second)
			res3, fail3 := collector.probeAntigravity(context.Background(), auth)
			if fail3 != nil || len(res3.windows) != 2 || tokenCalls.Load() != 2 {
				t.Fatalf("at 60m00s: res=%+v fail=%+v tokenCalls=%d, want retried /token", res3, fail3, tokenCalls.Load())
			}
		})
	}
}

func TestCollectorAntigravityV1AlphaFourTierErrorsAndHub2360Classifications(t *testing.T) {
	const legacyQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.7}]}
		]
	}`
	const legacyCodeAssistBody = `{"currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	t.Run("LOCATION_NOT_ELIGIBLE and strict zero-ErrorInfo 403 PERMISSION_DENIED fall back cleanly without cooldown or ban", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{
				name: "location_not_eligible",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`,
			},
			{
				name: "zero_errorinfo_403_permission_denied",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 29, 11, 0, 0, 0, time.UTC)

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
					case "/v1alpha:fetchQuotaStatus":
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte(tc.body))
					case "/v1internal:retrieveUserQuotaSummary":
						_, _ = w.Write([]byte(legacyQuotaBody))
					case "/v1internal:loadCodeAssist":
						_, _ = w.Write([]byte(legacyCodeAssistBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeEndpointMode:   "v1alpha",
					AntigravityOAuthTokenURL:        server.URL + "/token",
					AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
					AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
					AntigravityCodeAssistURL:        server.URL + "/v1internal:loadCodeAssist",
				})
				auth := &coreauth.Auth{
					ID:       "ag-fallback-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-" + tc.name, "project_id": "proj-1"},
				}
				res, fail := collector.probeAntigravity(context.Background(), auth)
				if fail != nil || len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Pro" {
					t.Fatalf("probeAntigravity(%s) = (%+v, %+v), want clean v1internal fallback", tc.name, res, fail)
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s must not enter scope cooldown", tc.name)
				}
			})
		}
	})

	t.Run("strict denials and Hub 2.36.0 billing/policy errors never fall back and classify cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			httpStatus    int
			body          string
			wantCode      string
			wantRetryable bool
			wantMsgSubstr string
		}{
			{
				name:          "account_not_eligible_for_free_tier",
				httpStatus:    http.StatusForbidden,
				body:          `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER"}]}}`,
				wantCode:      "ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
				wantRetryable: false,
			},
			{
				name:          "prepaid_balance_exhausted",
				httpStatus:    http.StatusForbidden,
				body:          `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PREPAID_BALANCE_EXHAUSTED"}]}}`,
				wantCode:      "PREPAID_BALANCE_EXHAUSTED",
				wantRetryable: false,
			},
			{
				name:          "http_402_payment_required",
				httpStatus:    http.StatusPaymentRequired,
				body:          `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"payment required"}}`,
				wantCode:      "UPSTREAM_PAYMENT_REQUIRED",
				wantRetryable: false,
			},
			{
				name:          "ai_policy_required_with_pa_id",
				httpStatus:    http.StatusForbidden,
				body:          `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"pa-policy-42"}}]}}`,
				wantCode:      "AI_POLICY_REQUIRED",
				wantRetryable: false,
				wantMsgSubstr: "pa-policy-42",
			},
			{
				name:          "tos_violation_beats_location_and_scope_message",
				httpStatus:    http.StatusForbidden,
				body:          `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				wantCode:      "UPSTREAM_AUTH_REJECTED",
				wantRetryable: true,
			},
			{
				name:          "bare_403_without_status_does_not_fallback",
				httpStatus:    http.StatusForbidden,
				body:          `{"error":{"code":403}}`,
				wantCode:      "UPSTREAM_AUTH_REJECTED",
				wantRetryable: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 29, 11, 30, 0, 0, time.UTC)

				var legacyCalls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
					case "/v1alpha:fetchQuotaStatus":
						w.WriteHeader(tc.httpStatus)
						_, _ = w.Write([]byte(tc.body))
					case "/v1internal:retrieveUserQuotaSummary":
						legacyCalls.Add(1)
						_, _ = w.Write([]byte(legacyQuotaBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeEndpointMode:   "v1alpha",
					AntigravityOAuthTokenURL:        server.URL + "/token",
					AntigravityAICodeQuotaStatusURL: server.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    server.URL + "/v1alpha:fetchLicenses",
					AntigravityURLs:                 []string{server.URL + "/v1internal:retrieveUserQuotaSummary"},
				})
				auth := &coreauth.Auth{
					ID:       "ag-strict-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-strict-" + tc.name, "project_id": "proj-1"},
				}
				_, fail := collector.probeAntigravity(context.Background(), auth)
				if fail == nil || fail.code != tc.wantCode || fail.retryable != tc.wantRetryable {
					t.Fatalf("probeAntigravity(%s) fail = %+v, want code=%q retryable=%v", tc.name, fail, tc.wantCode, tc.wantRetryable)
				}
				if tc.wantMsgSubstr != "" && !strings.Contains(fail.message, tc.wantMsgSubstr) {
					t.Fatalf("fail.message = %q, want substring %q", fail.message, tc.wantMsgSubstr)
				}
				if legacyCalls.Load() != 0 {
					t.Fatalf("strict denial fell back to v1internal (%d calls), want 0", legacyCalls.Load())
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("strict denial entered scope cooldown unexpectedly")
				}
			})
		}
	})
}

func TestCollectorAntigravityV1AlphaRequiredQuotaSummaryAndLicensesUserTier(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	// fetchQuotaStatus rejects {"groups":[{}]} and {} when quotaSummary is absent and there are no business buckets.
	for _, body := range []string{`{"groups":[{}]}`, `{}`, `{"groups":[{"buckets":[]}]}`} {
		if _, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint([]byte(body), now, false); errParse == nil {
			t.Fatalf("parseAntigravityV1AlphaQuotaStatusForEndpoint(%s) = nil error, want missing quotaSummary error", body)
		}
	}

	// fetchLicenses rejects missing/null/empty licenses and missing/empty/boolean-false userTier
	// via errAntigravityInvalidLicensesUserTier so callers fall back cleanly to loadCodeAssist.
	for _, body := range []string{`{}`, `{"licenses":null}`, `{"licenses":[]}`, `{"licenses":[{}]}`, `{"licenses":[{"userTier":false}]}`, `{"licenses":[{"userTier":""}]}`} {
		if _, errPlan := parseAntigravityAICodeLicensesPlan([]byte(body)); !errors.Is(errPlan, errAntigravityInvalidLicensesUserTier) {
			t.Fatalf("parseAntigravityAICodeLicensesPlan(%s) error = %v, want errAntigravityInvalidLicensesUserTier", body, errPlan)
		}
	}
	// Non-array malformed licenses value still returns a parse error (not clean fallback sentinel).
	if _, errBad := parseAntigravityAICodeLicensesPlan([]byte(`{"licenses":"bad"}`)); errBad == nil || errors.Is(errBad, errAntigravityInvalidLicensesUserTier) {
		t.Fatalf("parseAntigravityAICodeLicensesPlan(non-array) = %v, want non-fallback parse error", errBad)
	}

	// End-to-end: fetchQuotaStatus returning {"groups":[{}]} falls back cleanly to v1internal.
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const legacyQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}
		]
	}`
	const legacyAssistBody = `{"currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	var legacyQuotaCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))
		case "/v1alpha:fetchQuotaStatus":
			_, _ = w.Write([]byte(`{"groups":[{}]}`))
		case "/v1internal:retrieveUserQuotaSummary":
			legacyQuotaCalls.Add(1)
			_, _ = w.Write([]byte(legacyQuotaBody))
		case "/v1internal:loadCodeAssist":
			_, _ = w.Write([]byte(legacyAssistBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	collector := NewCollector(newCollectorTestRepository(t), Options{
		Owner:                           "home-a",
		Now:                             func() time.Time { return now },
		AntigravityAICodeEndpointMode:   "v1alpha",
		AntigravityOAuthTokenURL:        srv.URL + "/token",
		AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
		AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
		AntigravityURLs:                 []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
		AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
	})
	res, fail := collector.probeAntigravity(context.Background(), &coreauth.Auth{
		ID:       "ag-missing-summary",
		Provider: "antigravity",
		Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-ms", "project_id": "proj-1"},
	})
	if fail != nil || len(res.windows) != 2 || legacyQuotaCalls.Load() != 1 {
		t.Fatalf("missing quotaSummary fallback = (%+v, %+v) legacyCalls=%d, want clean v1internal fallback", res, fail, legacyQuotaCalls.Load())
	}
}

func TestCollectorAntigravityLoadCodeAssistTwoPassPaidTierAndUserProjectOmission(t *testing.T) {
	const v1InternalQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.7}]}
		]
	}`

	t.Run("pass 1 without paidTier triggers pass 2 with cloudaicompanionProject and resolves paidTier", func(t *testing.T) {
		var passBodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1internal:retrieveUserQuotaSummary":
				_, _ = w.Write([]byte(v1InternalQuotaBody))
			case "/v1internal:loadCodeAssist":
				raw, _ := io.ReadAll(r.Body)
				body := string(raw)
				passBodies = append(passBodies, body)
				if len(passBodies) == 1 {
					_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-two-pass","currentTier":{"id":"free-tier","name":"Free"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-two-pass","currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-ultra-tier","name":"Google AI Ultra"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                         "home-a",
			Now:                           func() time.Time { return time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC) },
			AntigravityAICodeEndpointMode: "v1internal",
			AntigravityURLs:               []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
			AntigravityCodeAssistURL:      srv.URL + "/v1internal:loadCodeAssist",
		})
		res, fail := collector.probeAntigravity(context.Background(), &coreauth.Auth{
			ID:       "ag-2pass-paid",
			Provider: "antigravity",
			Metadata: map[string]any{"access_token": "tok-1", "project_id": "proj-two-pass"},
		})
		if fail != nil || res.plan == nil || res.plan.Name != "Ultra" || !res.plan.Premium {
			t.Fatalf("2-pass loadCodeAssist = (%+v, %+v), want Ultra plan", res, fail)
		}
		if len(passBodies) != 2 || !strings.Contains(passBodies[1], `"cloudaicompanionProject":"proj-two-pass"`) {
			t.Fatalf("passBodies = %v, want 2 passes with cloudaicompanionProject on pass 2", passBodies)
		}
	})

	t.Run("X-Goog-User-Project omitted for PAYGO, enterprise cloudcode-pa, and non-AICode Google hosts", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			authMode string
			url      string
			wantOmit bool
		}{
			{name: "paygo_omits", authMode: "business_agent_platform_paygo", url: "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus", wantOmit: true},
			{name: "enterprise_keeps_businessaicode", authMode: "business_licensed_enterprise", url: "https://businessaicode.googleapis.com/v1alpha:fetchQuotaStatus", wantOmit: false},
			{name: "enterprise_omits_cloudcode_pa", authMode: "business_licensed_enterprise", url: "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary", wantOmit: true},
			{name: "consumer_omits_businessaicode", authMode: "", url: "https://businessaicode.googleapis.com/v1alpha:fetchQuotaStatus", wantOmit: true},
			{name: "consumer_omits_rep", authMode: "", url: "https://us-central1.rep.googleapis.com/v1alpha:fetchQuotaStatus", wantOmit: true},
			{name: "consumer_keeps_aicode", authMode: "", url: "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus", wantOmit: false},
		} {
			if got := sdkgrant.ShouldOmitAntigravityUserProjectHeader(tc.authMode, tc.url); got != tc.wantOmit {
				t.Fatalf("%s: sdkgrant.ShouldOmitAntigravityUserProjectHeader(%q, %q) = %v, want %v", tc.name, tc.authMode, tc.url, got, tc.wantOmit)
			}
		}
	})
}

func TestAntigravityReviewFindingsQuotaRegressions(t *testing.T) {
	t.Run("Finding 1: pinned in-flight guard discards late token and cooldown uses exact failure time", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
		getNow := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}

		// Part A: concurrent cooldown armed mid-flight discards late token.
		started := make(chan struct{})
		release := make(chan struct{})
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"late-q-tok","expires_in":3600,"scope":%q}`, antigravityAICodeScope)
		}))
		defer tokenSrv.Close()

		collector := NewCollector(newCollectorTestRepository(t), Options{
			Now:                      getNow,
			AntigravityOAuthTokenURL: tokenSrv.URL,
		})
		auth := &coreauth.Auth{
			ID:       "ag-q-inflight",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-q-inflight"},
		}
		key := antigravityAICodeCacheKey(auth)

		type tokOut struct {
			tok          string
			err          *probeError
			scopeMissing bool
		}
		doneCh := make(chan tokOut, 1)
		go func() {
			tok, errTok, scopeMissing := collector.ensureAntigravityAICodeAccessToken(context.Background(), auth)
			doneCh <- tokOut{tok: tok, err: errTok, scopeMissing: scopeMissing}
		}()

		<-started
		// Simulate another component (e.g. internal/home) arming shared cooldown mid-flight.
		antigravityauth.DefaultAICodeCooldown().MarkScopeMissing(key, getNow().Add(5*time.Second))
		close(release)

		res := <-doneCh
		if !res.scopeMissing || res.tok != "" || res.err != nil {
			t.Fatalf("in-flight ensureAntigravityAICodeAccessToken = (%q, %+v, %v), want scopeMissing=true with empty token", res.tok, res.err, res.scopeMissing)
		}
		if _, cached := collector.cachedAntigravityAICodeToken(key, getNow().Add(6*time.Second)); cached {
			t.Fatal("late token must NOT be cached after mid-flight cooldown")
		}

		// Part B: cooldown expiration uses failure time (NOT request start time).
		slowFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Advance simulated clock by 10m during slow /token exchange.
			advance(10 * time.Minute)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
		}))
		defer slowFailSrv.Close()

		collector2 := NewCollector(newCollectorTestRepository(t), Options{
			Now:                      getNow,
			AntigravityOAuthTokenURL: slowFailSrv.URL,
		})
		auth2 := &coreauth.Auth{
			ID:       "ag-q-failtime",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-q-failtime"},
		}
		startAt := getNow()
		_, _, scopeMissing := collector2.ensureAntigravityAICodeAccessToken(context.Background(), auth2)
		if !scopeMissing {
			t.Fatal("expected scopeMissing on invalid_scope")
		}
		key2 := antigravityAICodeCacheKey(auth2)
		// At startAt + 1h + 5m (55m after failureTime), cooldown MUST still be active.
		if !collector2.isAntigravityAICodeInScopeCooldown(key2, startAt.Add(time.Hour+5*time.Minute)) {
			t.Fatal("cooldown expired early: used request start time instead of failure time")
		}
		// At startAt + 1h + 10m (exact failureTime + 1h), cooldown expires.
		if collector2.isAntigravityAICodeInScopeCooldown(key2, startAt.Add(time.Hour+10*time.Minute)) {
			t.Fatal("cooldown should have expired at failureTime + 1h")
		}
	})

	t.Run("Finding 4: HTTP 429 carrying hard-billing or strict denial reason NEVER degrades to UPSTREAM_RATE_LIMITED", func(t *testing.T) {
		for _, reason := range []string{
			"USER_SPEND_CAP_EXCEEDED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"INSUFFICIENT_G1_CREDITS_BALANCE",
			"INSUFFICIENT_CREDITS",
			"CREDITS_EXHAUSTED",
			"FREE_TIER_LIMIT_EXCEEDED",
			"FREE_TIER_LIMIT_EXHAUSTED",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
			"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
			"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
			"PREPAID_BALANCE_EXHAUSTED",
			"TOS_VIOLATION",
			"ACCOUNT_SUSPENDED",
			"USER_DISABLED",
			"PROJECT_DISABLED",
		} {
			body := fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":%q}]}}`, reason)
			action, errProbe, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusTooManyRequests, []byte(body), http.Header{}, quotaHTTPProbeError(http.StatusTooManyRequests, "req-429"))
			if action != antigravityV1AlphaActionError || errProbe == nil {
				t.Fatalf("reason=%s: got action=%v err=%+v, want ActionError", reason, action, errProbe)
			}
			if errProbe.code == "UPSTREAM_RATE_LIMITED" || errProbe.retryable {
				t.Fatalf("reason=%s on HTTP 429 degraded to retryable rate limit: %+v", reason, errProbe)
			}
		}
	})

	t.Run("Finding 5: strict 06 §19.3 rejects HTTP 200 in-band PERMISSION_DENIED and accepts HTTP 403 with DebugInfo reason", func(t *testing.T) {
		inBandBody := []byte(`{"error":{"code":7,"status":"PERMISSION_DENIED","message":"denied"}}`)
		rpcInBand, okInBand := sdkgrant.ParseAntigravityRPCError(inBandBody)
		if !okInBand {
			t.Fatal("expected in-band RPC error to parse")
		}
		if action, _, _ := classifyAntigravityV1AlphaRPCFailure(rpcInBand, http.Header{}); action == antigravityV1AlphaActionCleanFallback {
			t.Fatal("HTTP 200 in-band PERMISSION_DENIED must NOT trigger zero-ErrorInfo 403 clean fallback")
		}

		debugBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"backend_acl"}]}}`)
		rpcDebug, okDebug := sdkgrant.ParseAntigravityRPCError(debugBody)
		if !okDebug || rpcDebug.HasErrorInfo {
			t.Fatalf("DebugInfo wrongly marked hasErrorInfo=true: %+v", rpcDebug)
		}
		if action, _, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, debugBody, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action != antigravityV1AlphaActionCleanFallback {
			t.Fatalf("HTTP 403 with DebugInfo classified as %v, want CleanFallback", action)
		}

		// String {"error":"PERMISSION_DENIED"} lacks an explicit JSON object error.status string field
		// and MUST NOT trigger clean §19.3 fallback.
		strErrBody := []byte(`{"error":"PERMISSION_DENIED"}`)
		rpcStr, okStr := sdkgrant.ParseAntigravityRPCError(strErrBody)
		if !okStr || rpcStr.RawStatus != "" {
			t.Fatalf("string error body parsed as (%+v, %v), want ok=true hasExplicitStatusField=false", rpcStr, okStr)
		}
		if action, _, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, strErrBody, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action == antigravityV1AlphaActionCleanFallback {
			t.Fatal(`HTTP 403 with string {"error":"PERMISSION_DENIED"} must NOT trigger clean §19.3 fallback`)
		}

		nonStrStatusBody := []byte(`{"error":{"code":403,"status":123}}`)
		rpcNonStr, okNonStr := sdkgrant.ParseAntigravityRPCError(nonStrStatusBody)
		if !okNonStr || rpcNonStr.RawStatus != "" {
			t.Fatalf("non-string status parsed as (%+v, %v), want hasExplicitStatusField=false", rpcNonStr, okNonStr)
		}
		if action, _, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, nonStrStatusBody, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action == antigravityV1AlphaActionCleanFallback {
			t.Fatal("HTTP 403 with non-string error.status must NOT trigger clean §19.3 fallback")
		}

		// Round-3 Finding 4: §19.3 zero-ErrorInfo HTTP 403 fallback requires exact raw
		// string "PERMISSION_DENIED" with no whitespace trimming and no case folding.
		for _, rawStatus := range []string{" permission_denied ", "permission_denied", " PERMISSION_DENIED "} {
			body := []byte(fmt.Sprintf(`{"error":{"code":403,"status":%q,"message":"denied"}}`, rawStatus))
			rpcErr, okRPC := sdkgrant.ParseAntigravityRPCError(body)
			if !okRPC || rpcErr.RawStatus != rawStatus {
				t.Fatalf("rawStatus=%q parsed as (%+v, %v), want ok=true rawStatusField=%q", rawStatus, rpcErr, okRPC, rawStatus)
			}
			if action, _, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, body, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action == antigravityV1AlphaActionCleanFallback {
				t.Fatalf("HTTP 403 with non-exact status %q must NOT trigger clean §19.3 fallback", rawStatus)
			}
		}
	})

	t.Run("Finding 6: quota pass-2 LoadCodeAssist 401/403 propagates error and never overwrites known paidTier", func(t *testing.T) {
		for _, pass2Status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			t.Run(fmt.Sprintf("pass2_%d", pass2Status), func(t *testing.T) {
				var pass atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1internal:retrieveUserQuotaSummary":
						_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}`))
					case "/v1internal:loadCodeAssist":
						if pass.Add(1) == 1 {
							_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-p2-err","currentTier":{"id":"free-tier","name":"Free"}}`))
							return
						}
						w.WriteHeader(pass2Status)
						_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}`))
					}
				}))
				defer srv.Close()

				collector := NewCollector(newCollectorTestRepository(t), Options{
					AntigravityAICodeEndpointMode: "v1internal",
					AntigravityURLs:               []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
					AntigravityCodeAssistURL:      srv.URL + "/v1internal:loadCodeAssist",
				})
				res, fail := collector.probeAntigravity(context.Background(), &coreauth.Auth{
					ID:       fmt.Sprintf("ag-p2-%d", pass2Status),
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "tok-p2", "project_id": "proj-p2-err"},
				})
				if fail != nil {
					t.Fatalf("unexpected fatal probe error: %+v", fail)
				}
				if !res.partial || res.collectionError == nil || res.collectionError.Code != "UPSTREAM_AUTH_REJECTED" {
					t.Fatalf("expected partial UPSTREAM_AUTH_REJECTED on pass-2 %d, got partial=%v err=%+v", pass2Status, res.partial, res.collectionError)
				}
				if res.replacePlan || res.plan != nil {
					t.Fatalf("pass-2 %d must NOT replace known paidTier with pass-1 free tier: replacePlan=%v plan=%+v", pass2Status, res.replacePlan, res.plan)
				}
			})
		}
	})

	t.Run("Finding 7: v1internal non-2xx preserves AI_POLICY_REQUIRED(pa_id), 402, PREPAID_BALANCE_EXHAUSTED, ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER and stops endpoint loop", func(t *testing.T) {
		cases := []struct {
			name       string
			status     int
			body       string
			wantCode   string
			wantSubstr string
		}{
			{
				name:       "403_ai_policy_required_with_pa_id",
				status:     http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"PA-V1INT-42"}}]}}`,
				wantCode:   "AI_POLICY_REQUIRED",
				wantSubstr: "pa_id=PA-V1INT-42",
			},
			{
				name:     "402_payment_required",
				status:   http.StatusPaymentRequired,
				body:     `{"error":{"code":402,"message":"payment required"}}`,
				wantCode: "UPSTREAM_PAYMENT_REQUIRED",
			},
			{
				name:     "403_prepaid_balance_exhausted",
				status:   http.StatusForbidden,
				body:     `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PREPAID_BALANCE_EXHAUSTED"}]}}`,
				wantCode: "PREPAID_BALANCE_EXHAUSTED",
			},
			{
				name:     "403_free_tier_ineligible",
				status:   http.StatusForbidden,
				body:     `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER"}]}}`,
				wantCode: "ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var ep1Calls, ep2Calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/ep1" {
						ep1Calls.Add(1)
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					ep2Calls.Add(1)
					_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}`))
				}))
				defer srv.Close()

				collector := NewCollector(newCollectorTestRepository(t), Options{
					AntigravityAICodeEndpointMode: "v1internal",
					AntigravityURLs:               []string{srv.URL + "/ep1", srv.URL + "/ep2"},
				})
				_, fail := collector.probeAntigravity(context.Background(), &coreauth.Auth{
					ID:       "ag-v1int-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "tok-v1int", "project_id": "proj-1"},
				})
				if fail == nil || fail.code != tc.wantCode || fail.retryable {
					t.Fatalf("failure = %+v, want non-retryable code %s", fail, tc.wantCode)
				}
				if tc.wantSubstr != "" && !strings.Contains(fail.message, tc.wantSubstr) {
					t.Fatalf("failure.message = %q, want substring %q", fail.message, tc.wantSubstr)
				}
				if ep1Calls.Load() != 1 || ep2Calls.Load() != 0 {
					t.Fatalf("ep1Calls=%d ep2Calls=%d, want (1, 0) to stop endpoint loop immediately", ep1Calls.Load(), ep2Calls.Load())
				}
			})
		}

		// Round-2 Finding 2A: HTTP 503 carrying TOS_VIOLATION MUST stop immediately on endpoint 1
		// with 0 calls to endpoint 2 (never degraded to retryable UPSTREAM_UNAVAILABLE).
		t.Run("503_tos_violation_stops_immediately_zero_calls_to_ep2", func(t *testing.T) {
			var ep1Calls, ep2Calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ep1" {
					ep1Calls.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`))
					return
				}
				ep2Calls.Add(1)
				_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}`))
			}))
			defer srv.Close()

			collector := NewCollector(newCollectorTestRepository(t), Options{
				AntigravityAICodeEndpointMode: "v1internal",
				AntigravityURLs:               []string{srv.URL + "/ep1", srv.URL + "/ep2"},
			})
			t.Cleanup(collector.Stop)
			_, fail := collector.probeAntigravity(context.Background(), &coreauth.Auth{
				ID:       "ag-v1int-503-tos",
				Provider: "antigravity",
				Metadata: map[string]any{"access_token": "tok-v1int", "project_id": "proj-1"},
			})
			if fail == nil || fail.code != "UPSTREAM_AUTH_REJECTED" || fail.retryable {
				t.Fatalf("failure = %+v, want non-retryable UPSTREAM_AUTH_REJECTED", fail)
			}
			if ep1Calls.Load() != 1 || ep2Calls.Load() != 0 {
				t.Fatalf("ep1Calls=%d ep2Calls=%d, want (1, 0) to stop endpoint loop immediately", ep1Calls.Load(), ep2Calls.Load())
			}
		})

		// Round-2 Finding 2B: ordinary HTTP 404 on endpoint 1 MUST NOT stop the endpoint loop
		// and MUST fall back cleanly to endpoint 2 and succeed.
		t.Run("ordinary_404_on_ep1_falls_back_cleanly_to_ep2", func(t *testing.T) {
			var ep1Calls, ep2Calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/ep1":
					ep1Calls.Add(1)
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"not found"}}`))
				case "/ep2":
					ep2Calls.Add(1)
					_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			collector := NewCollector(newCollectorTestRepository(t), Options{
				AntigravityAICodeEndpointMode: "v1internal",
				AntigravityURLs:               []string{srv.URL + "/ep1", srv.URL + "/ep2"},
			})
			t.Cleanup(collector.Stop)
			res, fail := collector.probeAntigravity(context.Background(), &coreauth.Auth{
				ID:       "ag-v1int-404-fallback",
				Provider: "antigravity",
				Metadata: map[string]any{"access_token": "tok-v1int", "project_id": "proj-1"},
			})
			if fail != nil || len(res.windows) != 2 {
				t.Fatalf("ordinary 404 fallback = (%+v, %+v), want 2 windows with nil error", res, fail)
			}
			if ep1Calls.Load() != 1 || ep2Calls.Load() != 1 {
				t.Fatalf("ep1Calls=%d ep2Calls=%d, want (1, 1) for clean fallback", ep1Calls.Load(), ep2Calls.Load())
			}
		})
	})

	t.Run("Finding 4 (Round 2): quota cached AICode token rejects stale cooldown generation independently of eviction hook", func(t *testing.T) {
		reg := antigravityauth.NewAICodeCooldownRegistry(16)
		now := time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC)
		collector := NewCollector(newCollectorTestRepository(t), Options{
			Now:                       func() time.Time { return now },
			AntigravityAICodeCooldown: reg,
		})
		t.Cleanup(collector.Stop)

		key := antigravityauth.AICodeGrantKey("ag-q-gen", "rt-q-gen", "")
		gen0 := reg.Generation(key)
		collector.storeAntigravityAICodeTokenWithGeneration(key, "tok-2h-pre", now.Add(2*time.Hour), now, gen0)

		// Arm cooldown (bumps generation AND triggers eviction hook).
		reg.MarkScopeMissing(key, now)
		// Re-insert the stale-generation entry directly to verify cache-read generation check too.
		collector.storeAntigravityAICodeTokenWithGeneration(key, "tok-2h-pre", now.Add(2*time.Hour), now, gen0)

		// After 61m (past 1h cooldown, before 2h token expiry), stale generation MUST be rejected.
		if tok, ok := collector.cachedAntigravityAICodeToken(key, now.Add(61*time.Minute)); ok || tok != "" {
			t.Fatalf("cachedAntigravityAICodeToken returned pre-cooldown token %q after generation mismatch", tok)
		}
	})

	t.Run("Finding 9: fetchLicenses missing/invalid userTier falls back cleanly to loadCodeAssist", func(t *testing.T) {
		for _, badBody := range []string{`{}`, `{"licenses":null}`, `{"licenses":[]}`, `{"licenses":[{"userTier":false}]}`} {
			var loadCodeAssistCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					_, _ = fmt.Fprintf(w, `{"access_token":"aicode-tok","expires_in":3600,"scope":%q}`, antigravityAICodeScope)
				case antigravityAICodeQuotaStatusPath:
					_, _ = w.Write([]byte(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}}`))
				case antigravityAICodeLicensesPath:
					_, _ = w.Write([]byte(badBody))
				case "/v1internal:loadCodeAssist":
					loadCodeAssistCalls.Add(1)
					_, _ = w.Write([]byte(`{"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`))
				}
			}))
			defer srv.Close()

			collector := NewCollector(newCollectorTestRepository(t), Options{
				AntigravityAICodeEndpointMode:   "v1alpha",
				AntigravityOAuthTokenURL:        srv.URL + "/token",
				AntigravityAICodeQuotaStatusURL: srv.URL + antigravityAICodeQuotaStatusPath,
				AntigravityAICodeLicensesURL:    srv.URL + antigravityAICodeLicensesPath,
				AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
			})
			res, fail := collector.probeAntigravity(context.Background(), &coreauth.Auth{
				ID:       "ag-lic-fallback",
				Provider: "antigravity",
				Metadata: map[string]any{"access_token": "tok-1", "refresh_token": "rt-lic-fb-clean", "project_id": "proj-1"},
			})
			if fail != nil || res.partial || res.collectionError != nil {
				t.Fatalf("badBody=%s: expected clean fallback without partial error, got res=%+v fail=%+v", badBody, res, fail)
			}
			if res.plan == nil || res.plan.Name != "Pro" || loadCodeAssistCalls.Load() != 1 {
				t.Fatalf("badBody=%s: plan=%+v loadCodeAssistCalls=%d, want Pro via loadCodeAssist", badBody, res.plan, loadCodeAssistCalls.Load())
			}
		}
	})

	t.Run("trailing DNS dot X-Goog-User-Project", func(t *testing.T) {
		if !sdkgrant.ShouldOmitAntigravityUserProjectHeader("", "https://businessaicode.googleapis.com./v1alpha:fetchQuotaStatus") {
			t.Fatal("consumer must omit X-Goog-User-Project for trailing-dot businessaicode.googleapis.com.")
		}
		if sdkgrant.ShouldOmitAntigravityUserProjectHeader("business_licensed_enterprise", "https://businessaicode.googleapis.com./v1alpha:fetchQuotaStatus") {
			t.Fatal("enterprise must keep X-Goog-User-Project for trailing-dot businessaicode.googleapis.com.")
		}
	})
}

func TestCollectorAntigravityCrossRepoScopeAlignmentRegressions(t *testing.T) {
	const legacyQuotaBody = `{
		"groups": [
			{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},
			{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.7}]}
		]
	}`
	const legacyCodeAssistBody = `{"currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`

	t.Run("HTTP 403 with non-scope ErrorInfo and scope message text does not trigger scope cooldown", func(t *testing.T) {
		otherReasonBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Request had insufficient scopes: ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"OTHER_REASON"}]}}`)
		rpcOther, hasOther := sdkgrant.ParseAntigravityRPCError(otherReasonBody)
		if !hasOther || !rpcOther.HasErrorInfo || rpcOther.IsScopeInsufficient {
			t.Fatalf("sdkgrant.ParseAntigravityRPCError(OTHER_REASON) = (%+v, %v), want hasErrorInfo=true isScopeInsufficient=false", rpcOther, hasOther)
		}
		if sdkgrant.IsAntigravityAICodeScopeError(http.StatusForbidden, otherReasonBody) {
			t.Fatal("sdkgrant.IsAntigravityAICodeScopeError(403, OTHER_REASON + scope message) = true, want false")
		}
		if action, _, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, otherReasonBody, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action != antigravityV1AlphaActionError {
			t.Fatalf("classifyAntigravityV1AlphaProbeFailure(OTHER_REASON + scope message) = %v, want ActionError (no cooldown)", action)
		}

		locReasonBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
		rpcLoc, hasLoc := sdkgrant.ParseAntigravityRPCError(locReasonBody)
		if !hasLoc || !rpcLoc.HasErrorInfo || rpcLoc.IsScopeInsufficient || !rpcLoc.IsLocationNotEligible {
			t.Fatalf("sdkgrant.ParseAntigravityRPCError(LOCATION_NOT_ELIGIBLE) = (%+v, %v), want hasErrorInfo=true isScopeInsufficient=false hasLocationNotElig=true", rpcLoc, hasLoc)
		}
		if action, _, detectedLoc := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, locReasonBody, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action != antigravityV1AlphaActionCleanFallback || detectedLoc != "CN" {
			t.Fatalf("classifyAntigravityV1AlphaProbeFailure(LOCATION_NOT_ELIGIBLE + scope message) = (%v, %q), want (CleanFallback, CN)", action, detectedLoc)
		}

		// Positive controls: zero-ErrorInfo scope message and explicit scope ErrorInfo still trigger scope cooldown.
		zeroErrorInfoScopeBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`)
		if action, _, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, zeroErrorInfoScopeBody, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action != antigravityV1AlphaActionScopeCooldown {
			t.Fatalf("classifyAntigravityV1AlphaProbeFailure(zero-ErrorInfo scope message) = %v, want ScopeCooldown", action)
		}
		mixedScopeErrorInfoBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"OTHER_REASON"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
		if action, _, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, mixedScopeErrorInfoBody, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action != antigravityV1AlphaActionScopeCooldown {
			t.Fatalf("classifyAntigravityV1AlphaProbeFailure(OTHER_REASON + ACCESS_TOKEN_SCOPE_INSUFFICIENT) = %v, want ScopeCooldown", action)
		}

		// End-to-end collector probe: HTTP 403 OTHER_REASON + scope message must NOT set 1h scope cooldown.
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		var legacyCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				_, _ = fmt.Fprintf(w, `{"access_token":"aicode-tok","expires_in":3600,"scope":%q}`, antigravityAICodeScope)
			case "/v1alpha:fetchQuotaStatus":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write(otherReasonBody)
			case "/v1internal:retrieveUserQuotaSummary":
				legacyCalls.Add(1)
				_, _ = w.Write([]byte(legacyQuotaBody))
			case "/v1internal:loadCodeAssist":
				_, _ = w.Write([]byte(legacyCodeAssistBody))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		reg := antigravityauth.NewAICodeCooldownRegistry(16)
		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeCooldown:       reg,
			AntigravityAICodeEndpointMode:   "v1alpha",
			AntigravityOAuthTokenURL:        srv.URL + "/token",
			AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
			AntigravityURLs:                 []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
			AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
		})
		t.Cleanup(collector.Stop)

		auth := &coreauth.Auth{
			ID:       "ag-other-reason-scope-msg",
			Provider: "antigravity",
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-other-reason-scope-msg", "project_id": "proj-1"},
		}
		_, fail := collector.probeAntigravity(context.Background(), auth)
		if fail == nil {
			t.Fatal("probeAntigravity(403 OTHER_REASON + scope message) succeeded unexpectedly, want error without fallback")
		}
		if legacyCalls.Load() != 0 {
			t.Fatalf("legacyCalls = %d, want 0", legacyCalls.Load())
		}
		if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
			t.Fatal("HTTP 403 with non-scope ErrorInfo (OTHER_REASON) unexpectedly triggered 1h scope cooldown")
		}
	})

	t.Run("token exchange scope cooldown triggers only on HTTP 400/403 and never on HTTP 500/5xx", func(t *testing.T) {
		now := time.Date(2026, 11, 30, 12, 30, 0, 0, time.UTC)

		nonCooldownCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_500_invalid_scope",
				status: http.StatusInternalServerError,
				body:   `{"error":"invalid_scope","error_description":"transient server error"}`,
			},
			{
				name:   "http_500_scope_insufficient_string",
				status: http.StatusInternalServerError,
				body:   `{"error":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}`,
			},
			{
				name:   "http_500_rpc_scope_insufficient_errorinfo",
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
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Now:                       func() time.Time { return now },
					AntigravityAICodeCooldown: reg,
					AntigravityOAuthTokenURL:  srv.URL + "/token",
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-tok-5xx-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": "rt-" + tc.name},
				}
				tok, errTok, scopeMissing := collector.ensureAntigravityAICodeAccessToken(context.Background(), auth)
				if tok != "" || errTok == nil || scopeMissing {
					t.Fatalf("ensureAntigravityAICodeAccessToken(%s) = (%q, %+v, %v), want transient error with scopeMissing=false", tc.name, tok, errTok, scopeMissing)
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}
				// Second call must hit /token again rather than being blocked by cooldown.
				_, _, scopeMissing2 := collector.ensureAntigravityAICodeAccessToken(context.Background(), auth)
				if scopeMissing2 || calls.Load() != 2 {
					t.Fatalf("second call after %s: scopeMissing=%v calls=%d, want false/2", tc.name, scopeMissing2, calls.Load())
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
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Now:                       func() time.Time { return now },
					AntigravityAICodeCooldown: reg,
					AntigravityOAuthTokenURL:  srv.URL + "/token",
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-tok-4xx-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": "rt-" + tc.name},
				}
				tok, errTok, scopeMissing := collector.ensureAntigravityAICodeAccessToken(context.Background(), auth)
				if tok != "" || errTok != nil || !scopeMissing {
					t.Fatalf("ensureAntigravityAICodeAccessToken(%s) = (%q, %+v, %v), want scopeMissing=true", tc.name, tok, errTok, scopeMissing)
				}
				if !collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s did not arm 1h scope cooldown", tc.name)
				}
				if calls.Load() != 1 {
					t.Fatalf("calls = %d, want 1", calls.Load())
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
				rpcErr, okRPC := sdkgrant.ParseAntigravityRPCError(raw)
				if !okRPC || rpcErr.HasErrorInfo || rpcErr.IsScopeInsufficient {
					t.Fatalf("sdkgrant.ParseAntigravityRPCError(%s) = (%+v, %v), want ok=true hasErrorInfo=false isScopeInsufficient=false", tc.name, rpcErr, okRPC)
				}
				if sdkgrant.IsAntigravityAICodeScopeError(http.StatusForbidden, raw) {
					t.Fatalf("sdkgrant.IsAntigravityAICodeScopeError(403, %s) = true, want false", tc.name)
				}
				if action, _, _ := classifyAntigravityV1AlphaProbeFailure(http.StatusForbidden, raw, http.Header{}, quotaHTTPProbeError(http.StatusForbidden, "")); action != antigravityV1AlphaActionCleanFallback {
					t.Fatalf("classifyAntigravityV1AlphaProbeFailure(403, %s) = %v, want CleanFallback", tc.name, action)
				}

				// End-to-end collector probe: clean §19.3 fallback to v1internal without setting 1h scope cooldown.
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 30, 14, 30, 0, 0, time.UTC)

				var v1AlphaCalls, legacyQuotaCalls, legacyAssistCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						_, _ = fmt.Fprintf(w, `{"access_token":"aicode-tok","expires_in":3600,"scope":%q}`, antigravityAICodeScope)
					case "/v1alpha:fetchQuotaStatus":
						v1AlphaCalls.Add(1)
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write(raw)
					case "/v1internal:retrieveUserQuotaSummary":
						legacyQuotaCalls.Add(1)
						_, _ = w.Write([]byte(legacyQuotaBody))
					case "/v1internal:loadCodeAssist":
						legacyAssistCalls.Add(1)
						_, _ = w.Write([]byte(legacyCodeAssistBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeCooldown:       reg,
					AntigravityAICodeEndpointMode:   "v1alpha",
					AntigravityOAuthTokenURL:        srv.URL + "/token",
					AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
					AntigravityURLs:                 []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
					AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-quota-clean-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-quota-" + tc.name, "project_id": "proj-1"},
				}
				res, fail := collector.probeAntigravity(context.Background(), auth)
				if fail != nil {
					t.Fatalf("probeAntigravity(%s) failed unexpectedly: %+v", tc.name, fail)
				}
				if len(res.windows) != 2 || res.plan == nil || res.plan.Name != "Pro" {
					t.Fatalf("probeAntigravity(%s) fallback result = %+v, want 2 windows and Pro plan", tc.name, res)
				}
				if v1AlphaCalls.Load() != 1 || legacyQuotaCalls.Load() != 1 || legacyAssistCalls.Load() != 1 {
					t.Fatalf("calls(%s) = v1alpha:%d legacyQuota:%d legacyAssist:%d, want 1/1/1", tc.name, v1AlphaCalls.Load(), legacyQuotaCalls.Load(), legacyAssistCalls.Load())
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}
			})
		}
	})

	t.Run("fetchQuotaStatus, fetchLicenses, and shadow probe gate scope cooldown strictly on HTTP 400 and 403", func(t *testing.T) {
		nonCooldownCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_500_internal_scope_message",
				status: http.StatusInternalServerError,
				body:   `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			},
			{
				name:   "http_500_internal_scope_errorinfo",
				status: http.StatusInternalServerError,
				body:   `{"error":{"code":500,"status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name:   "http_503_unavailable_scope_message",
				status: http.StatusServiceUnavailable,
				body:   `{"error":{"code":503,"status":"UNAVAILABLE","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			},
			{
				name:   "http_200_inband_500_internal_scope_message",
				status: http.StatusOK,
				body:   `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			},
			{
				name:   "http_200_inband_grpc13_internal_scope_errorinfo",
				status: http.StatusOK,
				body:   `{"error":{"code":13,"status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
		}

		for _, tc := range nonCooldownCases {
			t.Run("fetchQuotaStatus_"+tc.name, func(t *testing.T) {
				raw := []byte(tc.body)
				if tc.status == http.StatusOK {
					rpcErr, okRPC := sdkgrant.ParseAntigravityRPCError(raw)
					if !okRPC {
						t.Fatalf("sdkgrant.ParseAntigravityRPCError(%s) = false, want true", tc.name)
					}
					action, errProbe, _ := classifyAntigravityV1AlphaRPCFailure(rpcErr, http.Header{})
					if action != antigravityV1AlphaActionError || errProbe == nil || errProbe.statusCode != http.StatusInternalServerError {
						t.Fatalf("classifyAntigravityV1AlphaRPCFailure(%s) = (%v, %+v), want ActionError 500", tc.name, action, errProbe)
					}
				} else {
					action, errProbe, _ := classifyAntigravityV1AlphaProbeFailure(tc.status, raw, http.Header{}, quotaHTTPProbeError(tc.status, ""))
					if action != antigravityV1AlphaActionError || errProbe == nil {
						t.Fatalf("classifyAntigravityV1AlphaProbeFailure(%s) = (%v, %+v), want ActionError", tc.name, action, errProbe)
					}
				}

				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)

				var quotaCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						_, _ = fmt.Fprintf(w, `{"access_token":"aicode-tok","expires_in":3600,"scope":%q}`, antigravityAICodeScope)
					case "/v1alpha:fetchQuotaStatus":
						quotaCalls.Add(1)
						w.WriteHeader(tc.status)
						_, _ = w.Write(raw)
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeCooldown:       reg,
					AntigravityAICodeEndpointMode:   "v1alpha",
					AntigravityOAuthTokenURL:        srv.URL + "/token",
					AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
					AntigravityURLs:                 []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
					AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-quota-500-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-quota-500-" + tc.name, "project_id": "proj-1"},
				}
				_, fail := collector.probeAntigravity(context.Background(), auth)
				if fail == nil || !fail.retryable {
					t.Fatalf("probeAntigravity(%s) fail = %+v, want retryable transient error", tc.name, fail)
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}
				if quotaCalls.Load() != 1 {
					t.Fatalf("quotaCalls = %d, want 1", quotaCalls.Load())
				}
			})
		}

		// Dark-launch shadow fetchQuotaStatus must also ignore HTTP 200 in-band 500 INTERNAL scope message.
		t.Run("shadow_inband_500_internal_scope_message_no_cooldown", func(t *testing.T) {
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")
			now := time.Date(2026, 11, 30, 16, 15, 0, 0, time.UTC)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					_, _ = fmt.Fprintf(w, `{"access_token":"shadow-tok","expires_in":3600,"scope":%q}`, antigravityAICodeScope)
				case "/v1alpha:fetchQuotaStatus":
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`))
				case "/v1internal:retrieveUserQuotaSummary":
					_, _ = w.Write([]byte(legacyQuotaBody))
				case "/v1internal:loadCodeAssist":
					_, _ = w.Write([]byte(legacyCodeAssistBody))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			reg := antigravityauth.NewAICodeCooldownRegistry(16)
			collector := NewCollector(newCollectorTestRepository(t), Options{
				Owner:                           "home-a",
				Now:                             func() time.Time { return now },
				AntigravityAICodeCooldown:       reg,
				AntigravityAICodeEndpointMode:   "auto",
				AntigravityOAuthTokenURL:        srv.URL + "/token",
				AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
				AntigravityURLs:                 []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
				AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
				AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
					return map[string]bool{"dark-launch-aicode-quota-status": true}, true
				},
			})
			t.Cleanup(collector.Stop)

			auth := &coreauth.Auth{
				ID:       "ag-shadow-inband-500",
				Provider: "antigravity",
				Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-shadow-500", "project_id": "proj-1"},
			}
			if _, fail := collector.probeAntigravity(context.Background(), auth); fail != nil {
				t.Fatalf("probeAntigravity() failed: %+v", fail)
			}
			collector.WaitShadow()
			if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
				t.Fatal("shadow in-band 500 INTERNAL scope message unexpectedly armed 1h scope cooldown")
			}
		})

		// Positive control: HTTP 200 in-band gRPC 7 PERMISSION_DENIED with ACCESS_TOKEN_SCOPE_INSUFFICIENT still arms cooldown.
		rpc403, okRPC403 := sdkgrant.ParseAntigravityRPCError([]byte(`{"error":{"code":7,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`))
		if !okRPC403 {
			t.Fatal("expected in-band gRPC 7 scope error to parse")
		}
		if action, _, _ := classifyAntigravityV1AlphaRPCFailure(rpc403, http.Header{}); action != antigravityV1AlphaActionScopeCooldown {
			t.Fatalf("classifyAntigravityV1AlphaRPCFailure(gRPC 7 scope) = %v, want ScopeCooldown", action)
		}
	})

	t.Run("fetchQuotaStatus 401 ACCESS_TOKEN_EXPIRED evicts cached token and re-mints on next probe", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_401_access_token_expired",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
			{
				name:   "http_200_inband_401_access_token_expired",
				status: http.StatusOK,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 30, 16, 30, 0, 0, time.UTC)

				var tokenCalls, quotaCalls atomic.Int32
				const v1AlphaQuotaBody = `{"quotaSummary":{"groups":[{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.85}]}]}}`
				const licensesBody = `{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Google AI Ultra"}]}`

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						n := tokenCalls.Add(1)
						_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":3600,"scope":%q}`, n, antigravityAICodeScope)
					case "/v1alpha:fetchQuotaStatus":
						quotaCalls.Add(1)
						if r.Header.Get("Authorization") == "Bearer tok-1" {
							w.WriteHeader(tc.status)
							_, _ = w.Write([]byte(tc.body))
							return
						}
						_, _ = w.Write([]byte(v1AlphaQuotaBody))
					case "/v1alpha:fetchLicenses":
						_, _ = w.Write([]byte(licensesBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeCooldown:       reg,
					AntigravityAICodeEndpointMode:   "v1alpha",
					AntigravityOAuthTokenURL:        srv.URL + "/token",
					AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-quota-401-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": "rt-quota-401-" + tc.name},
				}
				_, fail1 := collector.probeAntigravity(context.Background(), auth)
				if fail1 == nil || fail1.statusCode != http.StatusUnauthorized || !fail1.retryable {
					t.Fatalf("first probe(%s) fail = %+v, want retryable 401", tc.name, fail1)
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}
				if cachedTok, okCached := collector.cachedAntigravityAICodeToken(antigravityAICodeCacheKey(auth), now); okCached || cachedTok != "" {
					t.Fatalf("expired token was not evicted from quota cache: (%q, %v)", cachedTok, okCached)
				}

				res2, fail2 := collector.probeAntigravity(context.Background(), auth)
				if fail2 != nil || len(res2.windows) != 2 || res2.plan == nil || res2.plan.Name != "Ultra" {
					t.Fatalf("second probe(%s) = (%+v, %+v), want success after re-mint", tc.name, res2, fail2)
				}
				if tokenCalls.Load() != 2 || quotaCalls.Load() != 2 {
					t.Fatalf("calls(%s) = token:%d quota:%d, want 2/2", tc.name, tokenCalls.Load(), quotaCalls.Load())
				}
			})
		}
	})
}

func TestCollectorAntigravityAICodeUnauthorizedTokenEvictionGuard(t *testing.T) {
	const (
		v1AlphaQuotaBody     = `{"quotaSummary":{"groups":[{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.85}]}]}}`
		licensesBody         = `{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Google AI Ultra"}]}`
		legacyQuotaBody      = `{"groups":[{"displayName":"Gemini models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.8}]},{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","remainingFraction":0.7}]}]}`
		legacyCodeAssistBody = `{"currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`
		expiredOnlyBody      = `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`
		expiredAndSuspended  = `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`
	)

	t.Run("helper classification matches CLIProxyAPI and home model probe", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			want   bool
		}{
			{
				name:   "http_401_only_access_token_expired",
				status: http.StatusUnauthorized,
				body:   expiredOnlyBody,
				want:   true,
			},
			{
				name:   "http_200_inband_401_only_access_token_expired",
				status: http.StatusOK,
				body:   expiredOnlyBody,
				want:   true,
			},
			{
				name:   "http_200_inband_grpc16_only_access_token_expired",
				status: http.StatusOK,
				body:   `{"error":{"code":16,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
				want:   true,
			},
			{
				name:   "http_401_access_token_expired_with_non_strict_reason",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"OTHER_NON_STRICT"}]}}`,
				want:   true,
			},
			{
				name:   "http_401_plain_non_json_body",
				status: http.StatusUnauthorized,
				body:   `Unauthorized`,
				want:   true,
			},
			{
				name:   "http_401_access_token_expired_and_account_suspended",
				status: http.StatusUnauthorized,
				body:   expiredAndSuspended,
				want:   false,
			},
			{
				name:   "http_401_account_suspended_and_access_token_expired_reversed",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
				want:   false,
			},
			{
				name:   "http_401_tos_violation_and_access_token_expired",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
				want:   false,
			},
			{
				name:   "http_401_access_token_expired_and_hard_billing_credits_exhausted",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"CREDITS_EXHAUSTED"}]}}`,
				want:   false,
			},
			{
				name:   "http_200_inband_401_access_token_expired_and_account_suspended",
				status: http.StatusOK,
				body:   expiredAndSuspended,
				want:   false,
			},
			{
				name:   "http_401_only_account_suspended",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`,
				want:   false,
			},
			{
				name:   "http_403_access_token_expired_never_evicts",
				status: http.StatusForbidden,
				body:   expiredOnlyBody,
				want:   false,
			},
			{
				name:   "http_401_with_rpc_code_402_never_evicts",
				status: http.StatusUnauthorized,
				body:   `{"error":{"code":402,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
				want:   false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.body)
				rpcErr, _ := sdkgrant.ParseAntigravityRPCError(raw)
				if got := shouldEvictAntigravityAICodeTokenOnUnauthorized(tc.status, rpcErr); got != tc.want {
					t.Fatalf("shouldEvictAntigravityAICodeTokenOnUnauthorized(%d, %s) = %v, want %v", tc.status, tc.name, got, tc.want)
				}
				if gotHTTP := shouldEvictAntigravityAICodeTokenOnHTTPFailure(tc.status, raw); gotHTTP != tc.want {
					t.Fatalf("shouldEvictAntigravityAICodeTokenOnHTTPFailure(%d, %s) = %v, want %v", tc.status, tc.name, gotHTTP, tc.want)
				}
			})
		}
	})

	t.Run("fetchQuotaStatus 401 with ACCESS_TOKEN_EXPIRED and ACCOUNT_SUSPENDED keeps cached token and returns strict denial", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
		}{
			{name: "http_401", status: http.StatusUnauthorized},
			{name: "http_200_inband_401", status: http.StatusOK},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)

				var tokenCalls, quotaCalls, legacyCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						n := tokenCalls.Add(1)
						_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":3600,"scope":%q}`, n, antigravityAICodeScope)
					case "/v1alpha:fetchQuotaStatus":
						quotaCalls.Add(1)
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(expiredAndSuspended))
					case "/v1internal:retrieveUserQuotaSummary":
						legacyCalls.Add(1)
						_, _ = w.Write([]byte(legacyQuotaBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeCooldown:       reg,
					AntigravityAICodeEndpointMode:   "v1alpha",
					AntigravityOAuthTokenURL:        srv.URL + "/token",
					AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
					AntigravityURLs:                 []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-quota-strict-401-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-quota-strict-401-" + tc.name, "project_id": "proj-1"},
				}
				_, fail1 := collector.probeAntigravity(context.Background(), auth)
				if fail1 == nil || fail1.code != "UPSTREAM_AUTH_REJECTED" || fail1.statusCode != http.StatusUnauthorized {
					t.Fatalf("first probe(%s) fail = %+v, want strict denial UPSTREAM_AUTH_REJECTED 401", tc.name, fail1)
				}
				if legacyCalls.Load() != 0 {
					t.Fatalf("strict denial(%s) fell back to v1internal (%d calls), want 0", tc.name, legacyCalls.Load())
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}
				cachedTok, okCached := collector.cachedAntigravityAICodeToken(antigravityAICodeCacheKey(auth), now)
				if !okCached || cachedTok != "tok-1" {
					t.Fatalf("cached token after strict denial(%s) = (%q, %v), want (\"tok-1\", true)", tc.name, cachedTok, okCached)
				}

				_, fail2 := collector.probeAntigravity(context.Background(), auth)
				if fail2 == nil || fail2.code != "UPSTREAM_AUTH_REJECTED" || fail2.statusCode != http.StatusUnauthorized {
					t.Fatalf("second probe(%s) fail = %+v, want strict denial UPSTREAM_AUTH_REJECTED 401", tc.name, fail2)
				}
				if tokenCalls.Load() != 1 || quotaCalls.Load() != 2 {
					t.Fatalf("calls(%s) = token:%d quota:%d, want 1/2 (no re-mint on strict denial)", tc.name, tokenCalls.Load(), quotaCalls.Load())
				}
			})
		}
	})

	t.Run("fetchLicenses in v1alpha path honors strict denial vs pure ACCESS_TOKEN_EXPIRED eviction", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			status      int
			body        string
			expectEvict bool
		}{
			{
				name:        "http_401_expired_and_suspended_keeps_token",
				status:      http.StatusUnauthorized,
				body:        expiredAndSuspended,
				expectEvict: false,
			},
			{
				name:        "http_200_inband_401_expired_and_suspended_keeps_token",
				status:      http.StatusOK,
				body:        expiredAndSuspended,
				expectEvict: false,
			},
			{
				name:        "http_401_only_expired_evicts_and_remints",
				status:      http.StatusUnauthorized,
				body:        expiredOnlyBody,
				expectEvict: true,
			},
			{
				name:        "http_200_inband_401_only_expired_evicts_and_remints",
				status:      http.StatusOK,
				body:        expiredOnlyBody,
				expectEvict: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 30, 17, 10, 0, 0, time.UTC)

				var tokenCalls, licCalls, assistCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						n := tokenCalls.Add(1)
						_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":3600,"scope":%q}`, n, antigravityAICodeScope)
					case "/v1alpha:fetchQuotaStatus":
						_, _ = w.Write([]byte(v1AlphaQuotaBody))
					case "/v1alpha:fetchLicenses":
						licCalls.Add(1)
						if r.Header.Get("Authorization") == "Bearer tok-1" {
							w.WriteHeader(tc.status)
							_, _ = w.Write([]byte(tc.body))
							return
						}
						_, _ = w.Write([]byte(licensesBody))
					case "/v1internal:loadCodeAssist":
						assistCalls.Add(1)
						_, _ = w.Write([]byte(legacyCodeAssistBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeCooldown:       reg,
					AntigravityAICodeEndpointMode:   "v1alpha",
					AntigravityOAuthTokenURL:        srv.URL + "/token",
					AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
					AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-lic-v1alpha-401-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-lic-v1alpha-401-" + tc.name, "project_id": "proj-1"},
				}
				res1, fail1 := collector.probeAntigravity(context.Background(), auth)
				if fail1 != nil {
					t.Fatalf("first probe(%s) unexpected top-level error: %+v", tc.name, fail1)
				}
				if !res1.partial || res1.replacePlan || res1.collectionError == nil || res1.collectionError.Code != "UPSTREAM_AUTH_REJECTED" || res1.collectionError.UpstreamStatusCode == nil || *res1.collectionError.UpstreamStatusCode != http.StatusUnauthorized {
					t.Fatalf("first probe(%s) result = %+v, want partial UPSTREAM_AUTH_REJECTED 401", tc.name, res1)
				}
				if assistCalls.Load() != 0 {
					t.Fatalf("fetchLicenses(%s) unexpectedly fell back to loadCodeAssist (%d calls)", tc.name, assistCalls.Load())
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}

				cachedTok, okCached := collector.cachedAntigravityAICodeToken(antigravityAICodeCacheKey(auth), now)
				if tc.expectEvict {
					if okCached || cachedTok != "" {
						t.Fatalf("cached token(%s) = (%q, %v), want evicted", tc.name, cachedTok, okCached)
					}
					res2, fail2 := collector.probeAntigravity(context.Background(), auth)
					if fail2 != nil || res2.partial || res2.plan == nil || res2.plan.Name != "Ultra" {
						t.Fatalf("second probe(%s) = (%+v, %+v), want Ultra plan after re-mint", tc.name, res2, fail2)
					}
					if tokenCalls.Load() != 2 || licCalls.Load() != 2 {
						t.Fatalf("calls(%s) = token:%d lic:%d, want 2/2", tc.name, tokenCalls.Load(), licCalls.Load())
					}
				} else {
					if !okCached || cachedTok != "tok-1" {
						t.Fatalf("cached token(%s) = (%q, %v), want (\"tok-1\", true)", tc.name, cachedTok, okCached)
					}
					if tokenCalls.Load() != 1 || licCalls.Load() != 1 {
						t.Fatalf("calls(%s) = token:%d lic:%d, want 1/1", tc.name, tokenCalls.Load(), licCalls.Load())
					}
				}
			})
		}
	})

	t.Run("populateAntigravityAICodeLicensesPlan honors strict denial vs pure ACCESS_TOKEN_EXPIRED eviction", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			status      int
			body        string
			expectEvict bool
		}{
			{
				name:        "http_401_expired_and_suspended_keeps_token",
				status:      http.StatusUnauthorized,
				body:        expiredAndSuspended,
				expectEvict: false,
			},
			{
				name:        "http_200_inband_401_expired_and_suspended_keeps_token",
				status:      http.StatusOK,
				body:        expiredAndSuspended,
				expectEvict: false,
			},
			{
				name:        "http_401_only_expired_evicts_and_remints",
				status:      http.StatusUnauthorized,
				body:        expiredOnlyBody,
				expectEvict: true,
			},
			{
				name:        "http_200_inband_401_only_expired_evicts_and_remints",
				status:      http.StatusOK,
				body:        expiredOnlyBody,
				expectEvict: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 30, 17, 20, 0, 0, time.UTC)

				var tokenCalls, licCalls, assistCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						n := tokenCalls.Add(1)
						_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":3600,"scope":%q}`, n, antigravityAICodeScope)
					case "/v1internal:retrieveUserQuotaSummary":
						_, _ = w.Write([]byte(legacyQuotaBody))
					case "/v1alpha:fetchLicenses":
						licCalls.Add(1)
						if r.Header.Get("Authorization") == "Bearer tok-1" {
							w.WriteHeader(tc.status)
							_, _ = w.Write([]byte(tc.body))
							return
						}
						_, _ = w.Write([]byte(licensesBody))
					case "/v1internal:loadCodeAssist":
						assistCalls.Add(1)
						_, _ = w.Write([]byte(legacyCodeAssistBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                         "home-a",
					Now:                           func() time.Time { return now },
					AntigravityAICodeCooldown:     reg,
					AntigravityAICodeEndpointMode: "auto",
					AntigravityOAuthTokenURL:      srv.URL + "/token",
					AntigravityAICodeLicensesURL:  srv.URL + "/v1alpha:fetchLicenses",
					AntigravityURLs:               []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
					AntigravityCodeAssistURL:      srv.URL + "/v1internal:loadCodeAssist",
					AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
						return map[string]bool{antigravityAICodeFlagUseFetchLicenses: true}, true
					},
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-lic-plan-401-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-lic-plan-401-" + tc.name, "project_id": "proj-1"},
				}
				res1, fail1 := collector.probeAntigravity(context.Background(), auth)
				if fail1 != nil {
					t.Fatalf("first probe(%s) unexpected top-level error: %+v", tc.name, fail1)
				}
				if !res1.partial || res1.replacePlan || res1.collectionError == nil || res1.collectionError.Code != "UPSTREAM_AUTH_REJECTED" || res1.collectionError.UpstreamStatusCode == nil || *res1.collectionError.UpstreamStatusCode != http.StatusUnauthorized {
					t.Fatalf("first probe(%s) result = %+v, want partial UPSTREAM_AUTH_REJECTED 401", tc.name, res1)
				}
				if assistCalls.Load() != 0 {
					t.Fatalf("populateAntigravityAICodeLicensesPlan(%s) unexpectedly fell back to loadCodeAssist (%d calls)", tc.name, assistCalls.Load())
				}
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("%s unexpectedly armed 1h scope cooldown", tc.name)
				}

				cachedTok, okCached := collector.cachedAntigravityAICodeToken(antigravityAICodeCacheKey(auth), now)
				if tc.expectEvict {
					if okCached || cachedTok != "" {
						t.Fatalf("cached token(%s) = (%q, %v), want evicted", tc.name, cachedTok, okCached)
					}
					res2, fail2 := collector.probeAntigravity(context.Background(), auth)
					if fail2 != nil || res2.partial || res2.plan == nil || res2.plan.Name != "Ultra" {
						t.Fatalf("second probe(%s) = (%+v, %+v), want Ultra plan after re-mint", tc.name, res2, fail2)
					}
					if tokenCalls.Load() != 2 || licCalls.Load() != 2 {
						t.Fatalf("calls(%s) = token:%d lic:%d, want 2/2", tc.name, tokenCalls.Load(), licCalls.Load())
					}
				} else {
					if !okCached || cachedTok != "tok-1" {
						t.Fatalf("cached token(%s) = (%q, %v), want (\"tok-1\", true)", tc.name, cachedTok, okCached)
					}
					if tokenCalls.Load() != 1 || licCalls.Load() != 1 {
						t.Fatalf("calls(%s) = token:%d lic:%d, want 1/1", tc.name, tokenCalls.Load(), licCalls.Load())
					}
				}
			})
		}
	})

	t.Run("dark-launch shadow fetchQuotaStatus honors strict denial vs pure ACCESS_TOKEN_EXPIRED eviction", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			status      int
			body        string
			expectEvict bool
		}{
			{
				name:        "http_401_expired_and_suspended_keeps_token",
				status:      http.StatusUnauthorized,
				body:        expiredAndSuspended,
				expectEvict: false,
			},
			{
				name:        "http_200_inband_401_expired_and_suspended_keeps_token",
				status:      http.StatusOK,
				body:        expiredAndSuspended,
				expectEvict: false,
			},
			{
				name:        "http_401_only_expired_evicts_token",
				status:      http.StatusUnauthorized,
				body:        expiredOnlyBody,
				expectEvict: true,
			},
			{
				name:        "http_200_inband_401_only_expired_evicts_token",
				status:      http.StatusOK,
				body:        expiredOnlyBody,
				expectEvict: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")
				now := time.Date(2026, 11, 30, 17, 30, 0, 0, time.UTC)

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						_, _ = fmt.Fprintf(w, `{"access_token":"shadow-tok","expires_in":3600,"scope":%q}`, antigravityAICodeScope)
					case "/v1alpha:fetchQuotaStatus":
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
					case "/v1internal:retrieveUserQuotaSummary":
						_, _ = w.Write([]byte(legacyQuotaBody))
					case "/v1internal:loadCodeAssist":
						_, _ = w.Write([]byte(legacyCodeAssistBody))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				reg := antigravityauth.NewAICodeCooldownRegistry(16)
				collector := NewCollector(newCollectorTestRepository(t), Options{
					Owner:                           "home-a",
					Now:                             func() time.Time { return now },
					AntigravityAICodeCooldown:       reg,
					AntigravityAICodeEndpointMode:   "auto",
					AntigravityOAuthTokenURL:        srv.URL + "/token",
					AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
					AntigravityURLs:                 []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
					AntigravityCodeAssistURL:        srv.URL + "/v1internal:loadCodeAssist",
					AntigravityAICodeFlagsProvider: func(context.Context, *coreauth.Auth) (map[string]bool, bool) {
						return map[string]bool{antigravityAICodeFlagDarkLaunchQuotaStatus: true}, true
					},
				})
				t.Cleanup(collector.Stop)

				auth := &coreauth.Auth{
					ID:       "ag-shadow-401-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-shadow-401-" + tc.name, "project_id": "proj-1"},
				}
				if _, fail := collector.probeAntigravity(context.Background(), auth); fail != nil {
					t.Fatalf("probeAntigravity(%s) failed: %+v", tc.name, fail)
				}
				collector.WaitShadow()
				if collector.isAntigravityAICodeInScopeCooldown(antigravityAICodeCacheKey(auth), now) {
					t.Fatalf("shadow(%s) unexpectedly armed 1h scope cooldown", tc.name)
				}
				cachedTok, okCached := collector.cachedAntigravityAICodeToken(antigravityAICodeCacheKey(auth), now)
				if tc.expectEvict {
					if okCached || cachedTok != "" {
						t.Fatalf("shadow(%s) cached token = (%q, %v), want evicted", tc.name, cachedTok, okCached)
					}
				} else {
					if !okCached || cachedTok != "shadow-tok" {
						t.Fatalf("shadow(%s) cached token = (%q, %v), want (\"shadow-tok\", true)", tc.name, cachedTok, okCached)
					}
				}
			})
		}
	})
}
