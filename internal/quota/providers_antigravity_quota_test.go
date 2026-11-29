package quota

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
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
	cpasdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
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

func TestCollectorAntigravityPrimaryWindowsStayDistinctWhenFiveHourBucketsDiffer(t *testing.T) {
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
	if item.CollectionStatus != "success" || len(item.Windows) != 3 || len(item.PrimaryWindows) != 2 {
		t.Fatalf("unexpected asymmetric quota snapshot: %+v", item)
	}
	if item.PrimaryWindows[0].ID != "antigravity-gemini-5h" || item.PrimaryWindows[1].ID != "antigravity-3p-weekly" {
		t.Fatalf("primary windows did not retain both groups: %+v", item.PrimaryWindows)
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
			want: cpasdkauth.AntigravityUserAgent(),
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
			if strings.TrimSpace(string(raw)) != string(antigravityCodeAssistRequestBody) {
				t.Errorf("loadCodeAssist body = %s, want %s", string(raw), string(antigravityCodeAssistRequestBody))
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

func TestCollectorAntigravityV1AlphaDownscopedTokenAndEndpoints(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	repo := newCollectorTestRepository(t)
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	seedCollectorProviderAuth(t, repo, "ag-v1alpha", "antigravity", map[string]any{
		"type":          "antigravity",
		"access_token":  "legacy-access-token",
		"refresh_token": "ag-refresh-grant",
		"project_id":    "proj-aicode-1",
	})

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
				r.Form.Get("client_id") == "" ||
				r.Form.Get("client_secret") == "" {
				t.Errorf("unexpected token form: %v", r.Form)
			}
			_, _ = w.Write([]byte(`{"access_token":"aicode-downscoped-tok","expires_in":3600}`))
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
			tokenBody:       `{"access_token":"aicode-tok","expires_in":3600}`,
			quotaStatusCode: http.StatusForbidden,
			quotaStatusBody: `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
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

			// After cooldown expires (31m later): probes /token again.
			now = now.Add(31 * time.Minute)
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
			_, _ = w.Write([]byte(`{"access_token":"aicode-tok-noproj","expires_in":3600}`))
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
					_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600}`))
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
		_, _ = w.Write([]byte(`{"access_token":"aicode-h1-token","expires_in":3600}`))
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
				_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600}`))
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
						_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600}`))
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
				_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600}`))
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
				_, _ = w.Write([]byte(`{"access_token":"aicode-tok","expires_in":3600}`))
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
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"preprod-tok","expires_in":3600}`)), Request: r}, nil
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
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"custom-tok","expires_in":3600}`)), Request: r}, nil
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
				_, _ = w.Write([]byte(`{"access_token":"shadow-tok","expires_in":3600}`))
			case "/v1alpha:fetchQuotaStatus":
				shadowQuotaCalls.Add(1)
				if shadowReturnScopeErr.Load() {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`))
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
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-shadow", "project_id": "proj-shadow"},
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
		})
		sharedClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.String() == antigravityOAuthTokenURL:
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"biz-tok","expires_in":3600}`)), Request: r}, nil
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
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"biz-tok","expires_in":3600}`)), Request: r}, nil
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

	t.Run("invalid nested quota_project and control chars are rejected", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		invalidInputs := []string{
			"projects/projects/p",
			"PROJECTS/projects/p",
			"projects/",
			"projects/a/b",
			"a/b",
			"projects/proj a",
			"proj\r\n",
			"\r\nproj",
			"\tproj\t",
			"proj\x00id",
		}
		for _, raw := range invalidInputs {
			if got := normalizeAntigravityQuotaProjectID(raw); got != "" {
				t.Fatalf("normalizeAntigravityQuotaProjectID(%q) = %q, want empty", raw, got)
			}
		}
		if got := normalizeAntigravityQuotaProjectID("  projects/my-proj  "); got != "my-proj" {
			t.Fatalf("normalizeAntigravityQuotaProjectID(valid) = %q, want my-proj", got)
		}

		var gotHeader, gotParent string
		now := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
		collector := NewCollector(newCollectorTestRepository(t), Options{
			Owner:                           "home-a",
			Now:                             func() time.Time { return now },
			AntigravityAICodeEndpointMode:   "v1alpha",
			AntigravityAICodeQuotaStatusURL: "https://businessaicode.googleapis.com/v1alpha:fetchQuotaStatus",
			AntigravityAICodeLicensesURL:    "https://businessaicode.googleapis.com/v1alpha:fetchLicenses",
			HTTPClient: func(*coreauth.Auth, time.Duration) (*http.Client, error) {
				return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/token":
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"tok","expires_in":3600}`)), Request: r}, nil
					case "/v1alpha:fetchQuotaStatus":
						gotHeader = r.Header.Get("X-Goog-User-Project")
						gotParent = r.URL.Query().Get("parent")
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"groups":[{"buckets":[{"bucketId":"biz-1","window":"5h","remainingFraction":0.5}]}],"overageInfo":{"enabled":false}}`)), Request: r}, nil
					case "/v1alpha:fetchLicenses":
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"licenses":[]}`)), Request: r}, nil
					default:
						return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("not found")), Request: r}, nil
					}
				})}, nil
			},
		})
		_, failure := collector.probeAntigravity(context.Background(), &coreauth.Auth{
			ID:       "ag-bad-qp",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-bad", "quota_project": "projects/projects/p"},
		})
		if failure != nil {
			t.Fatalf("probeAntigravity(invalid quota_project) failure = %+v", failure)
		}
		if gotHeader != "" || gotParent != "" {
			t.Fatalf("invalid quota_project leaked to header=%q parent=%q, want both empty", gotHeader, gotParent)
		}
	})

	t.Run("loadCodeAssist body includes FULL_ELIGIBILITY_CHECK", func(t *testing.T) {
		want := `{"metadata":{"ideType":"ANTIGRAVITY"},"mode":"FULL_ELIGIBILITY_CHECK"}`
		if string(antigravityCodeAssistRequestBody) != want {
			t.Fatalf("antigravityCodeAssistRequestBody = %s, want %s", string(antigravityCodeAssistRequestBody), want)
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
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name: "array-wrapped in-band ACCESS_TOKEN_SCOPE_INSUFFICIENT",
				body: `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
			},
		}
		for _, tc := range scopeCases {
			t.Run(tc.name, func(t *testing.T) {
				var tokenCalls, v1AlphaCalls, legacyCalls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/token":
						tokenCalls.Add(1)
						_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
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
					_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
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
		"https://aicode.googleapis.com/v1alpha",
		"https://aicode.googleapis.com:8443",
		"https://evil.example.com",
		"https://aicode.googleapis.com.evil.com",
		"https://127.0.0.1",
		"https://aicode.googleapis.com.",
	}
	for _, raw := range invalidURLs {
		if got, ok := validateAntigravityCustomAICodeBaseURL(raw); ok || got != "" {
			t.Fatalf("validateAntigravityCustomAICodeBaseURL(%q) = (%q, %v), want (\"\", false)", raw, got, ok)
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
		if got, ok := validateAntigravityCustomAICodeBaseURL(tc.raw); !ok || got != tc.want {
			t.Fatalf("validateAntigravityCustomAICodeBaseURL(%q) = (%q, %v), want (%q, true)", tc.raw, got, ok, tc.want)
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
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"tok-https","expires_in":3600}`)), Request: r}, nil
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
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"shadow-tok","expires_in":3600}`)), Request: r}, nil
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
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"shadow-tok","expires_in":3600}`)), Request: r}, nil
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
			_, _ = w.Write([]byte(`{"access_token":"tls-tok","expires_in":3600}`))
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
				_, _ = w.Write([]byte(`{"access_token":"lic-only-tok","expires_in":3600}`))
			case "/v1alpha:fetchQuotaStatus":
				v1AlphaQuotaCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			case "/v1alpha:fetchLicenses":
				v1AlphaLicensesCalls.Add(1)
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
			Metadata: map[string]any{"access_token": "legacy-tok", "refresh_token": "rt-lic-only", "project_id": "proj-lic-only"},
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
				_, _ = w.Write([]byte(`{"access_token":"lic-scope-tok","expires_in":3600}`))
			case "/v1alpha:fetchLicenses":
				v1AlphaLicensesCalls.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`))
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
			got, ok := parseAntigravityExactJSONInt64(res)
			if !ok || got != tc.want {
				t.Fatalf("parseAntigravityExactJSONInt64(%s) = (%d, %v), want (%d, true)", tc.jsonExpr, got, ok, tc.want)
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
			if got, ok := parseAntigravityExactJSONInt64(res); ok {
				t.Fatalf("parseAntigravityExactJSONInt64(%s) = (%d, true), want (0, false)", tc.jsonExpr, got)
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
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"shadow-tok","expires_in":3600}`)), Request: r}, nil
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
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"race-tok","expires_in":3600}`)), Request: r}, nil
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
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"access_token":"stop-tok","expires_in":3600}`)), Request: r}, nil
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

func TestResolveAntigravityAICodeQuotaProjectPrecedence(t *testing.T) {
	// Metadata["project_id"] must take precedence over legacy Metadata["quotaProject"]
	// so quota collection matches Home's model probe and CPA routing 1:1.
	authBoth := &coreauth.Auth{
		ID:       "ag-qp-precedence",
		Provider: "antigravity",
		Metadata: map[string]any{
			"project_id":   "proj-canonical",
			"quotaProject": "proj-alias",
		},
	}
	if got := resolveAntigravityAICodeQuotaProject(authBoth); got != "proj-canonical" {
		t.Fatalf("resolveAntigravityAICodeQuotaProject(project_id + quotaProject) = %q, want proj-canonical", got)
	}

	// Canonical Metadata["quota_project"] beats Metadata["project_id"].
	authMetaQP := &coreauth.Auth{
		ID:       "ag-qp-meta",
		Provider: "antigravity",
		Metadata: map[string]any{
			"quota_project": "projects/qp-meta",
			"project_id":    "proj-canonical",
			"quotaProject":  "proj-alias",
		},
	}
	if got := resolveAntigravityAICodeQuotaProject(authMetaQP); got != "qp-meta" {
		t.Fatalf("resolveAntigravityAICodeQuotaProject(quota_project + project_id) = %q, want qp-meta", got)
	}

	// Attributes["quota_project"] beats Metadata["quota_project"] and Metadata["project_id"].
	authAttrQP := &coreauth.Auth{
		ID:         "ag-qp-attr",
		Provider:   "antigravity",
		Attributes: map[string]string{"quota_project": "qp-attr"},
		Metadata: map[string]any{
			"quota_project": "qp-meta",
			"project_id":    "proj-canonical",
			"quotaProject":  "proj-alias",
		},
	}
	if got := resolveAntigravityAICodeQuotaProject(authAttrQP); got != "qp-attr" {
		t.Fatalf("resolveAntigravityAICodeQuotaProject(attr quota_project) = %q, want qp-attr", got)
	}

	// Credential with ONLY Metadata["quotaProject"] = "proj-legacy" resolves to "proj-legacy"
	// identically across Home quota collector, Home model probe, and CPA.
	authOnlyQuotaProject := &coreauth.Auth{
		ID:       "ag-qp-only-legacy",
		Provider: "antigravity",
		Metadata: map[string]any{
			"quotaProject": "proj-legacy",
		},
	}
	if got := resolveAntigravityAICodeQuotaProject(authOnlyQuotaProject); got != "proj-legacy" {
		t.Fatalf("resolveAntigravityAICodeQuotaProject(only quotaProject) = %q, want proj-legacy", got)
	}

	// Legacy aliases still serve as fallback when canonical keys are absent or invalid.
	authLegacyFallback := &coreauth.Auth{
		ID:         "ag-qp-legacy",
		Provider:   "antigravity",
		Attributes: map[string]string{"quota_project": "projects/"},
		Metadata: map[string]any{
			"quota_project": "invalid\r\n",
			"project_id":    "projects/",
			"quotaProject":  "proj-alias",
		},
	}
	if got := resolveAntigravityAICodeQuotaProject(authLegacyFallback); got != "proj-alias" {
		t.Fatalf("resolveAntigravityAICodeQuotaProject(legacy fallback) = %q, want proj-alias", got)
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
		if got, ok := validateAntigravityCustomAICodeBaseURL(raw); ok || got != "" {
			t.Fatalf("validateAntigravityCustomAICodeBaseURL(%q) = (%q, %v), want (\"\", false)", raw, got, ok)
		}
	}
	if got, ok := validateAntigravityCustomAICodeBaseURL("  https://businessaicode.googleapis.com/  "); !ok || got != "https://businessaicode.googleapis.com" {
		t.Fatalf("validateAntigravityCustomAICodeBaseURL(ascii spaces) = (%q, %v), want (https://businessaicode.googleapis.com, true)", got, ok)
	}

	// Invalid Attributes["base_url"] (http://) MUST be skipped so valid Metadata["base_url"] (https://) wins.
	fallbackAuth := &coreauth.Auth{
		ID:         "ag-quota-base-scan",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
	}
	if got := antigravityCustomAICodeBaseURL(fallbackAuth); got != "https://businessaicode.googleapis.com" {
		t.Fatalf("antigravityCustomAICodeBaseURL(http attr + https meta) = %q, want https://businessaicode.googleapis.com", got)
	}

	// Raw trailing CRLF MUST be rejected even when present alone in Metadata["base_url"].
	crlfAuth := &coreauth.Auth{
		ID:       "ag-quota-base-crlf",
		Provider: "antigravity",
		Metadata: map[string]any{"base_url": "https://businessaicode.googleapis.com\r\n"},
	}
	if got := antigravityCustomAICodeBaseURL(crlfAuth); got != "" {
		t.Fatalf("antigravityCustomAICodeBaseURL(crlf) = %q, want empty", got)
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
	if got := antigravityCustomAICodeBaseURL(attrListAuth); got != "https://businessaicode.googleapis.com" {
		t.Fatalf("antigravityCustomAICodeBaseURL(attr base_urls) = %q, want https://businessaicode.googleapis.com", got)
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
	if got := antigravityCustomAICodeBaseURL(metaListAuth); got != "https://preprod-aicode.sandbox.googleapis.com" {
		t.Fatalf("antigravityCustomAICodeBaseURL(meta base_urls) = %q, want https://preprod-aicode.sandbox.googleapis.com", got)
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
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"shadow-no-deadline-tok","expires_in":3600}`)),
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
