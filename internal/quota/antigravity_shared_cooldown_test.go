package quota_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	antigravityauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/quota"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAntigravitySharedCooldownAcrossHomeAndQuota(t *testing.T) {
	antigravityauth.ResetAICodeCooldownForTest()
	t.Cleanup(antigravityauth.ResetAICodeCooldownForTest)
	t.Setenv("USE_AICODE", "")

	ctx := context.Background()
	var tokenCalls atomic.Int32
	var v1InternalCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenCalls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
		case "/v1internal:retrieveUserQuotaSummary":
			v1InternalCalls.Add(1)
			_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}`))
		case "/v1internal:loadCodeAssist":
			_, _ = w.Write([]byte(`{"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	db, errOpen := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "shared.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if errOpen != nil {
		t.Fatalf("open sqlite: %v", errOpen)
	}
	if errMigrate := cluster.AutoMigrate(db); errMigrate != nil {
		t.Fatalf("AutoMigrate: %v", errMigrate)
	}
	sqlDB, errDB := db.DB()
	if errDB != nil {
		t.Fatalf("database handle: %v", errDB)
	}
	t.Cleanup(func() {
		if errClose := sqlDB.Close(); errClose != nil {
			t.Errorf("close db: %v", errClose)
		}
	})
	repo := cluster.NewRepository(db)

	auth := &coreauth.Auth{
		ID:       "ag-shared-cd-1",
		Index:    "ag-shared-cd-1",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-shared-cd-1",
			"project_id":    "proj-shared-1",
		},
	}
	auth.EnsureIndex()
	if _, errUpsert := repo.UpsertAuth(ctx, auth, "create"); errUpsert != nil {
		t.Fatalf("UpsertAuth: %v", errUpsert)
	}

	// Direction 1: quota.Collector hits invalid_scope on /token (1 call), arms shared 1h cooldown,
	// and falls back cleanly to v1internal.
	collector := quota.NewCollector(repo, quota.Options{
		Owner:                         "home-shared",
		Now:                           func() time.Time { return time.Now().UTC() },
		AntigravityAICodeEndpointMode: "v1alpha",
		AntigravityOAuthTokenURL:      srv.URL + "/token",
		AntigravityURLs:               []string{srv.URL + "/v1internal:retrieveUserQuotaSummary"},
		AntigravityCodeAssistURL:      srv.URL + "/v1internal:loadCodeAssist",
	})
	triggered, errTrig := collector.TriggerCollection(ctx, map[string]struct{}{auth.ID: {}}, nil)
	if errTrig != nil || triggered != 1 {
		t.Fatalf("TriggerCollection = (%d, %v), want (1, nil)", triggered, errTrig)
	}
	collector.Wait()
	if tokenCalls.Load() != 1 {
		t.Fatalf("after quota probe tokenCalls = %d, want 1", tokenCalls.Load())
	}
	if v1InternalCalls.Load() != 1 {
		t.Fatalf("after quota probe v1InternalCalls = %d, want 1", v1InternalCalls.Load())
	}

	// home.Runtime backed by the same credential MUST immediately observe the shared cooldown
	// and return ErrAntigravityAICodeScopeInsufficient without making any /token call.
	rt, errRT := home.NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
	})
	if errRT != nil {
		t.Fatalf("NewRuntime: %v", errRT)
	}
	rt.SetClusterAdapter(cluster.NewRuntimeAdapter(repo, ""))
	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatalf("ReloadAuths: %v", errReload)
	}
	rt.WaitAntigravityProbes()

	sanitized, errSan := home.SanitizeAuthForDownstream(auth, rt.Config())
	if errSan != nil {
		t.Fatalf("SanitizeAuthForDownstream: %v", errSan)
	}
	grantScope, _ := sanitized.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey].(string)
	_, errMint := rt.MintAntigravityAICodeToken(ctx, auth.EnsureIndex(), grantScope, "")
	if !errors.Is(errMint, home.ErrAntigravityAICodeScopeInsufficient) {
		t.Fatalf("home.Runtime.MintAntigravityAICodeToken after quota cooldown = %v, want ErrAntigravityAICodeScopeInsufficient", errMint)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("home.Runtime unexpectedly called /token despite shared quota cooldown: tokenCalls=%d", tokenCalls.Load())
	}

	// Direction 2: reset, arm cooldown via shared grant key (as home does), verify quota.Collector makes 0 /token calls.
	antigravityauth.ResetAICodeCooldownForTest()
	auth2 := &coreauth.Auth{
		ID:       "ag-shared-cd-2",
		Index:    "ag-shared-cd-2",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "broad-tok-2",
			"refresh_token": "rt-shared-cd-2",
			"project_id":    "proj-shared-2",
		},
	}
	auth2.EnsureIndex()
	if _, errUpsert2 := repo.UpsertAuth(ctx, auth2, "create"); errUpsert2 != nil {
		t.Fatalf("UpsertAuth(auth2): %v", errUpsert2)
	}
	grantKey2 := antigravityauth.AICodeGrantKey(auth2.ID, "rt-shared-cd-2", "broad-tok-2")
	antigravityauth.DefaultAICodeCooldown().MarkScopeMissing(grantKey2, time.Now().UTC())

	triggered2, errTrig2 := collector.TriggerCollection(ctx, map[string]struct{}{auth2.ID: {}}, nil)
	if errTrig2 != nil || triggered2 != 1 {
		t.Fatalf("TriggerCollection(auth2) = (%d, %v), want (1, nil)", triggered2, errTrig2)
	}
	collector.Wait()
	if tokenCalls.Load() != 1 {
		t.Fatalf("quota.Collector unexpectedly called /token despite shared home cooldown: tokenCalls=%d", tokenCalls.Load())
	}
	if v1InternalCalls.Load() != 2 {
		t.Fatalf("expected clean fallback to v1internal for auth2: v1InternalCalls=%d", v1InternalCalls.Load())
	}
}

func TestAntigravitySharedCooldownEvictsQuotaLongTTLTokenAndChecksGeneration(t *testing.T) {
	home.ResetAntigravityAICodeProbeCachesForTest()
	t.Cleanup(home.ResetAntigravityAICodeProbeCachesForTest)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var clockMu sync.Mutex
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	t.Cleanup(home.SetAntigravityNowFuncForTest(getNow))

	var tokenCalls atomic.Int32
	var quotaAuthHeadersMu sync.Mutex
	var quotaAuthHeaders []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			call := tokenCalls.Add(1)
			switch call {
			case 1:
				// Quota caches a 2h token.
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"access_token":"tok-2h-pre-cooldown","expires_in":7200,"scope":%q}`, antigravityauth.AICodeScope)
			case 2:
				// Home hits invalid_scope and arms the shared 1h cooldown.
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
			default:
				// After 1h cooldown expires, Quota MUST mint a fresh token.
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"access_token":"tok-fresh-post-cooldown","expires_in":3600,"scope":%q}`, antigravityauth.AICodeScope)
			}
		case "/v1alpha:fetchQuotaStatus":
			quotaAuthHeadersMu.Lock()
			quotaAuthHeaders = append(quotaAuthHeaders, r.Header.Get("Authorization"))
			quotaAuthHeadersMu.Unlock()
			_, _ = w.Write([]byte(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.9}]},{"buckets":[{"bucketId":"3p-weekly","remainingFraction":0.8}]}]}}`))
		case "/v1alpha:fetchLicenses":
			_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-pro-tier"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Cleanup(home.SetAntigravityAICodeTokenEndpointForTest(srv.URL + "/token"))

	db, errOpen := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "shared-evict.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if errOpen != nil {
		t.Fatalf("open sqlite: %v", errOpen)
	}
	if errMigrate := cluster.AutoMigrate(db); errMigrate != nil {
		t.Fatalf("AutoMigrate: %v", errMigrate)
	}
	sqlDB, errDB := db.DB()
	if errDB != nil {
		t.Fatalf("database handle: %v", errDB)
	}
	t.Cleanup(func() {
		if errClose := sqlDB.Close(); errClose != nil {
			t.Errorf("close db: %v", errClose)
		}
	})
	repo := cluster.NewRepository(db)

	ctx := context.Background()
	auth := &coreauth.Auth{
		ID:       "ag-shared-evict-2h",
		Index:    "ag-shared-evict-2h",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "broad-tok-evict",
			"refresh_token": "rt-shared-evict-2h",
			"project_id":    "proj-shared-evict",
		},
	}
	auth.EnsureIndex()
	if _, errUpsert := repo.UpsertAuth(ctx, auth, "create"); errUpsert != nil {
		t.Fatalf("UpsertAuth: %v", errUpsert)
	}

	collector := quota.NewCollector(repo, quota.Options{
		Owner:                           "home-shared-evict",
		Now:                             getNow,
		AntigravityAICodeEndpointMode:   "v1alpha",
		AntigravityOAuthTokenURL:        srv.URL + "/token",
		AntigravityAICodeQuotaStatusURL: srv.URL + "/v1alpha:fetchQuotaStatus",
		AntigravityAICodeLicensesURL:    srv.URL + "/v1alpha:fetchLicenses",
	})
	t.Cleanup(collector.Stop)

	// Step 1: Quota mints and caches a 2h AICode token.
	triggered1, errTrig1 := collector.TriggerCollection(ctx, map[string]struct{}{auth.ID: {}}, nil)
	if errTrig1 != nil || triggered1 != 1 {
		t.Fatalf("TriggerCollection #1 = (%d, %v), want (1, nil)", triggered1, errTrig1)
	}
	collector.Wait()
	if tokenCalls.Load() != 1 {
		t.Fatalf("step 1 tokenCalls = %d, want 1", tokenCalls.Load())
	}

	// Step 2: Home hits invalid_scope and arms the shared 1h cooldown while Quota is idle.
	rt, errRT := home.NewRuntime(&config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
	})
	if errRT != nil {
		t.Fatalf("NewRuntime: %v", errRT)
	}
	rt.SetClusterAdapter(cluster.NewRuntimeAdapter(repo, ""))
	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatalf("ReloadAuths: %v", errReload)
	}
	rt.WaitAntigravityProbes()

	sanitized, errSan := home.SanitizeAuthForDownstream(auth, rt.Config())
	if errSan != nil {
		t.Fatalf("SanitizeAuthForDownstream: %v", errSan)
	}
	grantScope, _ := sanitized.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey].(string)
	if _, errMint := rt.MintAntigravityAICodeToken(ctx, auth.EnsureIndex(), grantScope, ""); !errors.Is(errMint, home.ErrAntigravityAICodeScopeInsufficient) {
		t.Fatalf("home MintAntigravityAICodeToken = %v, want ErrAntigravityAICodeScopeInsufficient", errMint)
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("step 2 tokenCalls = %d, want 2", tokenCalls.Load())
	}

	// Step 3: Advance clock 61m (past 1h cooldown, well before 2h token expiry).
	// Quota was NOT called during the cooldown, yet MUST NOT reuse tok-2h-pre-cooldown.
	advance(61 * time.Minute)
	triggered2, errTrig2 := collector.TriggerCollection(ctx, map[string]struct{}{auth.ID: {}}, nil)
	if errTrig2 != nil || triggered2 != 1 {
		t.Fatalf("TriggerCollection #2 = (%d, %v), want (1, nil)", triggered2, errTrig2)
	}
	collector.Wait()

	if tokenCalls.Load() != 3 {
		t.Fatalf("step 3 tokenCalls = %d, want 3 (Quota must mint fresh token post-cooldown)", tokenCalls.Load())
	}
	quotaAuthHeadersMu.Lock()
	gotHeaders := append([]string(nil), quotaAuthHeaders...)
	quotaAuthHeadersMu.Unlock()
	if len(gotHeaders) != 2 {
		t.Fatalf("fetchQuotaStatus calls = %d (%v), want 2", len(gotHeaders), gotHeaders)
	}
	if gotHeaders[0] != "Bearer tok-2h-pre-cooldown" {
		t.Fatalf("first fetchQuotaStatus Authorization = %q, want Bearer tok-2h-pre-cooldown", gotHeaders[0])
	}
	if gotHeaders[1] != "Bearer tok-fresh-post-cooldown" {
		t.Fatalf("second fetchQuotaStatus Authorization = %q, want Bearer tok-fresh-post-cooldown (reused stale pre-cooldown token)", gotHeaders[1])
	}
}
