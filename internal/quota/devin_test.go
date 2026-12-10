package quota

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

const devinQuotaFixture = `{"userStatus":{"planStatus":{"planInfo":{"planName":"pro"},"planEnd":"2026-11-11T08:42:00Z","dailyQuotaRemainingPercent":65,"weeklyQuotaRemainingPercent":"83","dailyQuotaResetAtUnix":"1793980800","weeklyQuotaResetAtUnix":1794153600}}}`

func TestParseDevinQuotaDailyWeeklyAndPlan(t *testing.T) {
	now := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	windows, plan, errParse := parseDevinQuota([]byte(devinQuotaFixture), now)
	if errParse != nil || len(windows) != 2 {
		t.Fatalf("parseDevinQuota(): windows=%+v error=%v", windows, errParse)
	}
	for index, remaining := range []float64{65, 83} {
		window := windows[index]
		if window.Remaining == nil || *window.Remaining != remaining || window.RemainingRatio == nil || *window.RemainingRatio != remaining/100 || window.ResetAt == nil || !window.ObservedAt.Equal(now) {
			t.Fatalf("unexpected quota window: %+v", window)
		}
	}
	if windows[0].ID != "devin-daily" || windows[0].PeriodUnit != "day" || windows[1].ID != "devin-weekly" || windows[1].PeriodUnit != "week" {
		t.Fatalf("unstable quota window identities: %+v", windows)
	}
	if plan == nil || plan.Name != "Pro" || plan.ExpiresAt == nil || plan.ExpiresAt.Format(time.RFC3339) != "2026-11-11T08:42:00Z" {
		t.Fatalf("unexpected subscription: %+v", plan)
	}
}

func TestParseDevinQuotaDoesNotInventMissingRemaining(t *testing.T) {
	now := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	for _, body := range []string{
		`{"userStatus":{"planStatus":{"dailyQuotaRemainingPercent":0,"weeklyQuotaResetAtUnix":1794153600}}}`,
		`{"userStatus":{"planStatus":{"dailyQuotaRemainingPercent":"0","weeklyQuotaRemainingPercent":101,"weeklyQuotaResetAtUnix":"1794153600"}}}`,
	} {
		windows, _, errParse := parseDevinQuota([]byte(body), now)
		if errParse != nil || len(windows) != 2 {
			t.Fatalf("parse partial quota: windows=%+v error=%v", windows, errParse)
		}
		if windows[0].Status != "exhausted" || windows[0].Remaining == nil || *windows[0].Remaining != 0 {
			t.Fatalf("valid zero remaining was lost: %+v", windows[0])
		}
		if windows[1].Remaining != nil || windows[1].RemainingRatio != nil || windows[1].Status != "unknown" {
			t.Fatalf("missing remaining was fabricated: %+v", windows[1])
		}
	}
	windows, _, errParse := parseDevinQuota([]byte(`{"userStatus":{"planStatus":{"dailyQuotaRemainingPercent":-1,"dailyQuotaResetAtUnix":1.5,"weeklyQuotaResetAtUnix":"99999999999999999"}}}`), now)
	if errParse != nil || len(windows) != 0 {
		t.Fatalf("invalid quota facts were accepted: windows=%+v error=%v", windows, errParse)
	}
}

func TestParseDevinQuotaRejectsExpiredCycle(t *testing.T) {
	now := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	body := strings.Replace(devinQuotaFixture, `"dailyQuotaResetAtUnix":"1793980800"`, `"dailyQuotaResetAtUnix":1`, 1)
	windows, _, errParse := parseDevinQuota([]byte(body), now)
	if errParse != nil || len(windows) != 1 || windows[0].ID != "devin-weekly" || windows[0].Remaining == nil || *windows[0].Remaining != 83 {
		t.Fatalf("expired daily cycle survived or current weekly cycle was lost: windows=%+v error=%v", windows, errParse)
	}
}

func TestDevinIdleQuotaRevalidationReleasesOnlyAfterBothWindowsRecover(t *testing.T) {
	repo := newCollectorTestRepository(t)
	ctx := t.Context()
	const id = "idle-devin"
	now := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	delay := 8 * time.Hour
	at := now.Add(-time.Minute)
	until := at.Add(delay)
	a := &coreauth.Auth{ID: id, Index: id, Provider: "devin", Status: coreauth.StatusError,
		Metadata:    map[string]any{"auth_kind": "oauth", "type": "devin", "api_key": "test"},
		Unavailable: true, NextRetryAfter: until, CredentialObservedAt: at,
		Quota: coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", Scope: "credential", NextRecoverAt: until},
	}
	if _, err := repo.UpsertAuth(ctx, a, "register"); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body := devinQuotaFixture
		switch hits.Add(1) {
		case 1:
			body = strings.Replace(body, `"weeklyQuotaRemainingPercent":"83"`, `"weeklyQuotaRemainingPercent":0`, 1)
		case 2:
			body = `{"userStatus":{"planStatus":{"dailyQuotaRemainingPercent":65}}}`
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	collector := NewCollector(repo, Options{Owner: "check", DevinQuotaURL: srv.URL, Now: func() time.Time { return now }})
	t.Cleanup(collector.Stop)
	for i, dt := range []time.Duration{0, 59 * time.Minute, time.Hour, 2 * time.Hour, 3 * time.Hour} {
		now = at.Add(time.Minute + dt)
		collector.collect(ctx)
		current, _, err := repo.GetAuth(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if current.Quota.Exceeded != (i < 3) || hits.Load() != []int32{1, 1, 2, 3, 3}[i] {
			t.Fatalf("pass %d: hits=%d, quota=%+v", i, hits.Load(), current.Quota)
		}
		if !current.LastRefreshedAt.IsZero() {
			t.Fatal("quota probe was treated as OAuth token rotation")
		}
	}
}

func TestDevinProbeFences(t *testing.T) {
	for _, name := range []string{"expired lease", "same owner new lease", "other owner", "replaced session", "newer quota"} {
		t.Run(name, func(t *testing.T) {
			repo := newCollectorTestRepository(t)
			ctx := t.Context()
			at := time.Now().UTC().Truncate(time.Microsecond)
			var elapsed atomic.Int64
			now := func() time.Time { return at.Add(time.Duration(elapsed.Load())) }
			until := at.Add(5 * time.Hour)
			a := &coreauth.Auth{ID: "probe-fence", Index: "probe-fence", Provider: "devin", Status: coreauth.StatusError, Unavailable: true, NextRetryAfter: until, CredentialObservedAt: at.Add(-time.Minute),
				Quota: coreauth.QuotaState{Exceeded: true, Scope: "credential", Reason: "credential_quota", NextRecoverAt: until}, Metadata: map[string]any{"type": "devin", "auth_kind": "oauth", "api_key": "first"}}
			if _, err := repo.UpsertAuth(ctx, a, "register"); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				switch name {
				case "expired lease", "same owner new lease", "other owner":
					elapsed.Store(int64(2 * time.Minute))
					if name != "expired lease" {
						owner := "node"
						if name == "other owner" {
							owner = "peer"
						}
						claimed, err := repo.ForceClaimEligibleQuotaProbe(ctx, a.ID, owner, now(), time.Minute)
						if err != nil || !claimed {
							t.Errorf("reclaim = %v, %v", claimed, err)
						}
					}
				case "replaced session", "newer quota":
					elapsed.Store(int64(time.Second))
					_, _, _, err := repo.MutateAuth(ctx, a.ID, "update", func(s *coreauth.Auth) bool {
						if name == "replaced session" {
							s.Metadata["api_key"] = "replacement"
						} else {
							s.CredentialObservedAt = now()
						}
						return true
					})
					if err != nil {
						t.Error(err)
					}
				}
				_, _ = w.Write([]byte(`{"userStatus":{"planStatus":{"dailyQuotaRemainingPercent":65,"weeklyQuotaRemainingPercent":83}}}`))
			}))
			defer srv.Close()
			c := NewCollector(repo, Options{Owner: "node", Now: now, DevinQuotaURL: srv.URL})
			t.Cleanup(c.Stop)
			c.collectCredential(ctx, a, true)
			s, _, err := repo.GetAuth(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 1 || !s.Quota.Exceeded || !s.Quota.NextRecoverAt.Equal(until) || !s.DevinQuotaObservedAt.IsZero() {
				t.Fatalf("stale %s: requests=%d quota=%+v", name, requests.Load(), s.Quota)
			}
		})
	}
}

func TestDevinPeerDispatchAfterProbeAndReplay(t *testing.T) {
	repo := newCollectorTestRepository(t)
	ctx := t.Context()
	const id, provider, metered, guard, free = "devin-peer", "devin", "metered", "guarded", "free"
	seed := &coreauth.Auth{ID: id, Index: id, Provider: provider, Status: coreauth.StatusActive, Metadata: map[string]any{"type": "devin", "auth_kind": "oauth", "api_key": "test"}}
	if _, err := repo.UpsertAuth(ctx, seed, "register"); err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: metered}, {ID: guard}, {ID: free}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	loadPeer := func(modelPolicy bool) *coreauth.Manager {
		t.Helper()
		adapter := cluster.NewRuntimeAdapter(repo, "")
		if err := adapter.LoadIndex(ctx); err != nil {
			t.Fatal(err)
		}
		m := coreauth.NewManager(adapter, nil, nil)
		t.Cleanup(m.Shutdown)
		m.SetConfig(&config.Config{CredentialRules: sdk.CredentialResultPolicy{DevinModelLevelCooling: modelPolicy}})
		for _, row := range adapter.ListMinimalAuths() {
			if _, err := m.Register(coreauth.WithSkipPersist(ctx), row); err != nil {
				t.Fatal(err)
			}
		}
		return m
	}
	dispatch := func(m *coreauth.Manager, model string, want bool) {
		t.Helper()
		selected, err := m.Dispatch(ctx, []string{provider}, model, coreauth.Options{})
		if (err == nil) != want || (want && (selected == nil || selected.Auth == nil || selected.Auth.ID != id)) {
			t.Fatalf("Dispatch(%s) success=%v, want %v: %v", model, err == nil, want, err)
		}
	}
	at := time.Now().UTC().Add(-time.Minute)
	delay := 4 * time.Hour
	node := loadPeer(false)
	if err := node.MarkResult(ctx, coreauth.Result{AuthID: id, Provider: provider, Model: guard, ObservedAt: at, Error: &coreauth.Error{HTTPStatus: 403, Code: coreauth.ErrorCodeForceCooldown, Message: "forbidden"}}); err != nil {
		t.Fatal(err)
	}
	exhausted := coreauth.Result{AuthID: id, Provider: provider, Model: metered, ObservedAt: at.Add(time.Second), CredentialScope: true, RetryAfter: &delay, Error: &coreauth.Error{HTTPStatus: 429, Message: "weekly usage quota exhausted"}}
	if err := node.MarkResult(ctx, exhausted); err != nil {
		t.Fatal(err)
	}
	dispatch(loadPeer(false), free, false)
	node.SetConfig(&config.Config{CredentialRules: sdk.CredentialResultPolicy{DevinModelLevelCooling: true}})
	if err := node.ClearDisabledCooldownStates(ctx); err != nil {
		t.Fatal(err)
	}
	peer := loadPeer(true)
	dispatch(peer, free, true)
	dispatch(peer, guard, false)
	dispatch(peer, metered, false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"userStatus":{"planStatus":{"dailyQuotaRemainingPercent":65,"weeklyQuotaRemainingPercent":83}}}`))
	}))
	defer srv.Close()
	c := NewCollector(repo, Options{Owner: "collector", DevinQuotaURL: srv.URL})
	t.Cleanup(c.Stop)
	c.collect(ctx)
	if err := peer.MarkResult(ctx, exhausted); err != nil {
		t.Fatal(err)
	}
	saved, _, err := repo.GetAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.DevinQuotaObservedAt.IsZero() || saved.Quota.Exceeded || !saved.ModelStates[guard].NextRetryAfter.Equal(at.Add(30*time.Minute)) {
		t.Fatalf("after replay quota=%+v, guard=%+v", saved.Quota, saved.ModelStates[guard])
	}
	restarted := loadPeer(true)
	dispatch(restarted, metered, true)
	dispatch(restarted, guard, false)
	dispatch(restarted, free, true)
}

func TestCollectorPersistsDevinBodyAuthenticatedQuota(t *testing.T) {
	repo := newCollectorTestRepository(t)
	seedCollectorProviderAuth(t, repo, "devin-quota", "devin", map[string]any{"type": "devin", "auth_kind": "oauth", "api_key": "devin-session-token$test"})
	now := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Connect-Protocol-Version") != "1" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Devin request method or headers")
		}
		var body struct {
			Metadata struct {
				APIKey string `json:"apiKey"`
				IDE    string `json:"ideName"`
			} `json:"metadata"`
		}
		if errDecode := json.NewDecoder(r.Body).Decode(&body); errDecode != nil || body.Metadata.APIKey != "devin-session-token$test" || body.Metadata.IDE != "chisel" {
			t.Errorf("Devin body authentication was not resolved")
		}
		_, _ = w.Write([]byte(devinQuotaFixture))
	}))
	defer server.Close()
	collector := NewCollector(repo, Options{Owner: "devin-test", DevinQuotaURL: server.URL, Now: func() time.Time { return now }})
	collector.collect(context.Background())
	item, errGet := repo.GetQuotaCredential(context.Background(), "devin-quota", now)
	if errGet != nil || requests.Load() != 1 || item.CollectionStatus != "success" || len(item.Windows) != 2 || len(item.PrimaryWindows) != 2 {
		t.Fatalf("Devin quota was not collected: item=%+v requests=%d error=%v", item, requests.Load(), errGet)
	}
	if item.Plan == nil || item.Plan.ExpiresAt == nil || item.Plan.Name != "Pro" {
		t.Fatalf("Devin subscription did not survive persistence: %+v", item.Plan)
	}
}

func TestCollectorDevinRetainsPlanWhenOptionalMetadataIsInvalid(t *testing.T) {
	repo := newCollectorTestRepository(t)
	seedCollectorProviderAuth(t, repo, "devin-plan-retained", "devin", map[string]any{"type": "devin", "api_key": "test"})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body := devinQuotaFixture
		if requests.Add(1) > 1 {
			body = strings.Replace(body, `"planInfo":{"planName":"pro"}`, `"planInfo":[]`, 1)
			body = strings.Replace(body, `"planEnd":"2026-11-11T08:42:00Z"`, `"planEnd":123`, 1)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	now := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	collector := NewCollector(repo, Options{Owner: "devin-plan-retained-test", DevinQuotaURL: server.URL, Now: func() time.Time { return now }})
	collector.collect(context.Background())
	now = now.Add(time.Minute)
	collector.collectCredential(context.Background(), &coreauth.Auth{ID: "devin-plan-retained", Provider: "devin"}, true)
	item, errGet := repo.GetQuotaCredential(context.Background(), "devin-plan-retained", now)
	if errGet != nil || len(item.Windows) != 2 || item.CollectionStatus != "success" || item.Plan == nil || item.Plan.Name != "Pro" || item.Plan.ExpiresAt == nil {
		t.Fatalf("optional metadata corrupted valid quota or cleared the plan: item=%+v error=%v", item, errGet)
	}
}

func TestParseDevinQuotaIgnoresInvalidSubscriptionExpiry(t *testing.T) {
	for _, expiry := range []string{`null`, `123`, `"0001-01-01T00:00:00Z"`, `"not-a-date"`} {
		body := strings.Replace(devinQuotaFixture, `"2026-11-11T08:42:00Z"`, expiry, 1)
		windows, plan, errParse := parseDevinQuota([]byte(body), time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC))
		if errParse != nil || len(windows) != 2 || plan == nil || plan.ExpiresAt != nil {
			t.Fatalf("invalid optional plan expiry discarded quota: windows=%d plan=%+v error=%v", len(windows), plan, errParse)
		}
	}
}

func TestCollectorDevinMissingTokenAndPartialQuota(t *testing.T) {
	repo := newCollectorTestRepository(t)
	collector := NewCollector(repo, Options{Owner: "devin-missing"})
	_, errMissing := collector.probeDevin(context.Background(), &coreauth.Auth{Provider: "devin"})
	if errMissing == nil || errMissing.code != "AUTH_TOKEN_UNAVAILABLE" {
		t.Fatalf("missing session token was not rejected")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"userStatus":{"planStatus":{"dailyQuotaRemainingPercent":65}}}`))
	}))
	defer server.Close()
	collector.options.DevinQuotaURL = server.URL
	result, errProbe := collector.probeDevin(context.Background(), &coreauth.Auth{Metadata: map[string]any{"session_token": "test"}})
	if errProbe != nil || !result.partial || result.collectionError == nil || len(result.windows) != 1 {
		t.Fatalf("partial Devin response was not preserved: %+v error=%v", result, errProbe)
	}
	for _, auth := range []*coreauth.Auth{
		{ID: "disabled", Provider: "devin", Disabled: true},
		{ID: "api-key", Provider: "devin", Attributes: map[string]string{"auth_kind": "provider_api_key"}},
	} {
		if quotaProbeEligible(auth) {
			t.Fatalf("ineligible Devin credential was accepted")
		}
	}
	_, _, errInvalid := parseDevinQuota([]byte(strings.Repeat("x", 5)), time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC))
	if errInvalid == nil {
		t.Fatal("malformed upstream JSON was accepted")
	}
}
