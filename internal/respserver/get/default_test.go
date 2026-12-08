package get

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/dispatch"
	"github.com/tidwall/gjson"
)

func newGetTestRuntime(t *testing.T) (*home.Runtime, *cluster.Repository) {
	t.Helper()

	ctx := context.Background()
	db, errOpenSQLite := cluster.OpenSQLite(ctx, filepath.Join(t.TempDir(), "home.db"))
	if errOpenSQLite != nil {
		t.Fatalf("OpenSQLite() error = %v", errOpenSQLite)
	}
	sqlDB, errDB := db.DB()
	if errDB != nil {
		t.Fatalf("get sqlite db: %v", errDB)
	}
	t.Cleanup(func() {
		if errClose := sqlDB.Close(); errClose != nil {
			t.Errorf("close sqlite db: %v", errClose)
		}
	})
	if errMigrate := cluster.AutoMigrate(db); errMigrate != nil {
		t.Fatalf("AutoMigrate() error = %v", errMigrate)
	}

	rt, errRuntime := home.NewRuntime(&config.Config{})
	if errRuntime != nil {
		t.Fatalf("NewRuntime() error = %v", errRuntime)
	}
	repo := cluster.NewRepository(db)
	rt.SetClusterAdapter(cluster.NewRuntimeAdapter(repo, ""))
	return rt, repo
}

func TestHandleDefaultGETPlainKeyUsesKV(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	if written, errSet := rt.KVSet(context.Background(), "plain:key", []byte("value"), 0, ""); errSet != nil || !written {
		t.Fatalf("KVSet() = %v, %v, want true, nil", written, errSet)
	}

	reply := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", "plain:key"})
	if reply.Kind != dispatch.ReplyKindBulkString || string(reply.BulkString) != "value" {
		t.Fatalf("handleDefault(GET plain:key) = %#v, want bulk value", reply)
	}
}

func TestHandleDefaultGETPlainKeyMissingReturnsNullBulk(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	reply := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", "missing"})
	if reply.Kind != dispatch.ReplyKindBulkString || reply.BulkString != nil {
		t.Fatalf("handleDefault(GET missing) = %#v, want null bulk", reply)
	}
}

func TestHandleDefaultGETRefreshJSONCompatibility(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	rt.SetClusterRefreshHandler(func(ctx context.Context, authIndex, observedAccessTokenSHA256 string) ([]byte, error) {
		if authIndex != "auth-1" {
			t.Fatalf("authIndex = %q, want auth-1", authIndex)
		}
		if observedAccessTokenSHA256 != "token-hash" {
			t.Fatalf("access token hash = %q, want token-hash", observedAccessTokenSHA256)
		}
		return []byte(`{"ok":true}`), nil
	})

	reply := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", `{"type":"refresh","auth_index":"auth-1","access_token_sha256":"token-hash"}`})
	if reply.Kind != dispatch.ReplyKindBulkString || string(reply.BulkString) != `{"ok":true}` {
		t.Fatalf("handleDefault(refresh) = %#v, want refresh payload", reply)
	}
}

func TestHandleDefaultGETRefreshPreservesAuthenticationError(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	rt.SetClusterRefreshHandler(func(context.Context, string, string) ([]byte, error) {
		return nil, &coreauth.Error{
			Code:       "authentication_error",
			Message:    "credential unauthorized",
			Diagnostic: `antigravity refresh failed: stage=upstream_response error="invalid_grant" refresh_token=provider-secret`,
			HTTPStatus: 401,
		}
	})

	reply := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", `{"type":"refresh","auth_index":"auth-1"}`})
	if reply.Kind != dispatch.ReplyKindBulkString {
		t.Fatalf("reply kind = %v, want bulk string", reply.Kind)
	}
	if got := gjson.GetBytes(reply.BulkString, "error.type").String(); got != "authentication_error" {
		t.Fatalf("error.type = %q, want authentication_error; body=%s", got, string(reply.BulkString))
	}
	if got := gjson.GetBytes(reply.BulkString, "error.message").String(); got != "credential unauthorized" {
		t.Fatalf("error.message = %q, want generic authentication message; body=%s", got, string(reply.BulkString))
	}
	if got := gjson.GetBytes(reply.BulkString, "error.diagnostic").String(); !strings.Contains(got, "stage=upstream_response") || !strings.Contains(got, "invalid_grant") {
		t.Fatalf("error.diagnostic = %q, want safe provider diagnostic; body=%s", got, string(reply.BulkString))
	}
	if strings.Contains(string(reply.BulkString), "provider-secret") {
		t.Fatalf("error.diagnostic leaked provider detail: %s", string(reply.BulkString))
	}
}

func TestHandleDefaultGETRefreshUsesGenericTransientInfrastructureError(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	rt.SetClusterRefreshHandler(func(context.Context, string, string) ([]byte, error) {
		return nil, errors.New("database unavailable: provider-secret")
	})

	reply := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", `{"type":"refresh","auth_index":"auth-1"}`})
	if got := gjson.GetBytes(reply.BulkString, "error.type").String(); got != "refresh_temporarily_unavailable" {
		t.Fatalf("error.type = %q, want refresh_temporarily_unavailable; body=%s", got, string(reply.BulkString))
	}
	if strings.Contains(string(reply.BulkString), "provider-secret") {
		t.Fatalf("refresh error included infrastructure detail: %s", string(reply.BulkString))
	}
	if gjson.GetBytes(reply.BulkString, "error.diagnostic").Exists() {
		t.Fatalf("unstructured infrastructure error was exposed as diagnostic: %s", string(reply.BulkString))
	}
}

func TestHandleDefaultGETRefreshPreservesUpstreamResponse(t *testing.T) {
	rt, _ := newGetTestRuntime(t)
	tests := []struct {
		name   string
		status int
		body   []byte
	}{
		{name: "json", status: http.StatusBadRequest, body: []byte(`{"error":"invalid_request","request_id":"req-123"}`)},
		{name: "text", status: http.StatusBadGateway, body: []byte("provider unavailable")},
		{name: "multiline", status: http.StatusTooManyRequests, body: []byte("first line\r\nsecond line\n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt.SetClusterRefreshHandler(func(context.Context, string, string) ([]byte, error) {
				return nil, &coreauth.Error{
					Code:       "refresh_temporarily_unavailable",
					Message:    "credential refresh temporarily unavailable",
					Diagnostic: "antigravity refresh failed: stage=upstream_response status=400",
					Retryable:  true,
					HTTPStatus: http.StatusServiceUnavailable,
					Upstream: &coreauth.UpstreamResponse{
						Status: tt.status,
						Body:   tt.body,
					},
				}
			})

			reply := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", `{"type":"refresh","auth_index":"auth-1"}`})
			if got := gjson.GetBytes(reply.BulkString, "error.type").String(); got != "refresh_temporarily_unavailable" {
				t.Fatalf("error.type = %q, want refresh_temporarily_unavailable; body=%s", got, string(reply.BulkString))
			}
			if got := gjson.GetBytes(reply.BulkString, "error.diagnostic").String(); !strings.Contains(got, "stage=upstream_response") {
				t.Fatalf("error.diagnostic = %q, want safe provider diagnostic; body=%s", got, string(reply.BulkString))
			}
			var env struct {
				Error struct {
					Upstream *coreauth.UpstreamResponse `json:"upstream"`
				} `json:"error"`
			}
			if errUnmarshal := json.Unmarshal(reply.BulkString, &env); errUnmarshal != nil {
				t.Fatalf("unmarshal refresh response: %v", errUnmarshal)
			}
			if env.Error.Upstream == nil || env.Error.Upstream.Status != tt.status || !bytes.Equal(env.Error.Upstream.Body, tt.body) {
				t.Fatalf("upstream response = %#v, want %d/%q", env.Error.Upstream, tt.status, tt.body)
			}
		})
	}
}

func TestHandleDefaultGETJSONErrorsRemainJSON(t *testing.T) {
	rt, _ := newGetTestRuntime(t)

	unsupported := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", `{"type":"unknown"}`})
	if unsupported.Kind != dispatch.ReplyKindBulkString || !strings.Contains(strings.ToLower(gjson.GetBytes(unsupported.BulkString, "error.message").String()), "unsupported") {
		t.Fatalf("handleDefault(unsupported) = %#v, want unsupported type JSON error", unsupported)
	}

	invalid := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", `{bad}`})
	if invalid.Kind != dispatch.ReplyKindBulkString || !strings.Contains(strings.ToLower(gjson.GetBytes(invalid.BulkString, "error.message").String()), "invalid") {
		t.Fatalf("handleDefault(invalid) = %#v, want invalid request JSON error", invalid)
	}
}

func TestHandleDefaultModelsRejectsBadCredentials(t *testing.T) {
	// The models branch must route through AuthenticateHTTPRequest, so requests
	// without a valid credential surface an auth error instead of model data.
	rt, _ := newGetTestRuntime(t)

	cases := []struct {
		name      string
		payload   string
		wantError string
	}{
		{"missing", `{"type":"models"}`, "no_credentials"},
		{"invalid", `{"type":"models","headers":{"x-api-key":"missing-client-key"}}`, "invalid_credential"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := handleDefault(context.Background(), dispatch.Env{Runtime: rt}, []string{"GET", tc.payload})
			if reply.Kind != dispatch.ReplyKindBulkString {
				t.Fatalf("reply kind = %v, want bulk string", reply.Kind)
			}

			var got struct {
				Error *struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if errUnmarshal := json.Unmarshal(reply.BulkString, &got); errUnmarshal != nil {
				t.Fatalf("unmarshal response: %v; body=%s", errUnmarshal, string(reply.BulkString))
			}
			if got.Error == nil {
				t.Fatalf("error = nil, want %q; body=%s", tc.wantError, string(reply.BulkString))
			}
			if got.Error.Type != tc.wantError {
				t.Fatalf("error.type = %q, want %q; body=%s", got.Error.Type, tc.wantError, string(reply.BulkString))
			}
		})
	}
}

func newGetTestRuntimeWithRepo(t *testing.T) (*home.Runtime, *cluster.Repository, func() []cluster.KVRecord) {
	t.Helper()

	ctx := context.Background()
	db, errOpenSQLite := cluster.OpenSQLite(ctx, filepath.Join(t.TempDir(), "home.db"))
	if errOpenSQLite != nil {
		t.Fatalf("OpenSQLite() error = %v", errOpenSQLite)
	}
	sqlDB, errDB := db.DB()
	if errDB != nil {
		t.Fatalf("get sqlite db: %v", errDB)
	}
	t.Cleanup(func() {
		if errClose := sqlDB.Close(); errClose != nil {
			t.Errorf("close sqlite db: %v", errClose)
		}
	})
	if errMigrate := cluster.AutoMigrate(db); errMigrate != nil {
		t.Fatalf("AutoMigrate() error = %v", errMigrate)
	}

	repo := cluster.NewRepository(db)
	rt, errRuntime := home.NewRuntime(&config.Config{})
	if errRuntime != nil {
		t.Fatalf("NewRuntime() error = %v", errRuntime)
	}
	rt.SetClusterAdapter(cluster.NewRuntimeAdapter(repo, ""))
	t.Cleanup(rt.Stop)

	listKV := func() []cluster.KVRecord {
		t.Helper()
		var records []cluster.KVRecord
		if errFind := db.Find(&records).Error; errFind != nil {
			t.Fatalf("list kv records: %v", errFind)
		}
		return records
	}
	return rt, repo, listKV
}

func TestHandleDefaultGETAICodeTokenHandoff(t *testing.T) {
	home.ResetAntigravityAICodeProbeCachesForTest()
	t.Cleanup(home.ResetAntigravityAICodeProbeCachesForTest)

	const (
		tokenOK int32 = iota
		tokenScopeRejected
		tokenUnavailable
		tokenMissing
		tokenInvalidExpiry
		tokenExpiredInFlight
		tokenDuplicateGrant
		tokenPolicyRejected
		tokenLatency
	)
	var tokenCalls atomic.Int32
	var tokenMode atomic.Int32
	var exchangeElapsed atomic.Int64
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		switch tokenMode.Load() {
		case tokenScopeRejected:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_scope","error_description":"missing auth/aicode"}`)
		case tokenUnavailable:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":"temporarily_unavailable"}`)
		case tokenMissing:
			_, _ = fmt.Fprint(w, `{"expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		case tokenInvalidExpiry:
			_, _ = fmt.Fprint(w, `{"access_token":"invalid-expiry","expires_in":"3600","scope":"https://www.googleapis.com/auth/aicode"}`)
		case tokenExpiredInFlight:
			exchangeElapsed.Add(int64(2 * time.Second))
			_, _ = fmt.Fprint(w, `{"access_token":"expired-in-flight","expires_in":2,"scope":"https://www.googleapis.com/auth/aicode"}`)
		case tokenDuplicateGrant:
			_, _ = fmt.Fprint(w, `{"access_token":"ambiguous","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","\u0073cope":"https://www.googleapis.com/auth/cloud-platform"}`)
		case tokenPolicyRejected:
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"aicode.googleapis.com","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"},{"reason":"VALIDATION_REQUIRED"}]}}`)
		case tokenLatency:
			exchangeElapsed.Add(int64(3 * time.Second))
			_, _ = fmt.Fprint(w, `{"access_token":"short-lived-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"short-lived-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}
	}))
	t.Cleanup(tokenSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	restoreEndpoint := home.SetAntigravityAICodeTokenEndpointForTest(tokenSrv.URL)
	t.Cleanup(restoreEndpoint)

	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	restoreNow := home.SetAntigravityNowFuncForTest(func() time.Time { return now.Add(time.Duration(exchangeElapsed.Load())) })
	t.Cleanup(restoreNow)

	ctx := context.Background()
	rt, repo, listKV := newGetTestRuntimeWithRepo(t)

	agAuth := &coreauth.Auth{
		ID:       "ag-resp-handoff-1",
		Index:    "ag-resp-handoff-1",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "broad-oauth-token",
			"refresh_token": "secret-refresh-token-1",
			"project_id":    "proj-1",
			"base_url":      v1internalSrv.URL,
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, agAuth, "create"); errUpsert != nil {
		t.Fatalf("UpsertAuth(ag) error = %v", errUpsert)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(agAuth.ID) })

	nonAGAuth := &coreauth.Auth{
		ID:       "openai-resp-1",
		Index:    "openai-resp-1",
		Provider: "openai",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"access_token": "oa-tok", "refresh_token": "oa-ref"},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, nonAGAuth, "create"); errUpsert != nil {
		t.Fatalf("UpsertAuth(openai) error = %v", errUpsert)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(nonAGAuth.ID) })

	disabledAG := &coreauth.Auth{
		ID:       "ag-resp-disabled-1",
		Index:    "ag-resp-disabled-1",
		Provider: "antigravity",
		Status:   coreauth.StatusDisabled,
		Disabled: true,
		Metadata: map[string]any{
			"access_token":  "disabled-tok",
			"refresh_token": "disabled-ref",
			"base_url":      v1internalSrv.URL,
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, disabledAG, "create"); errUpsert != nil {
		t.Fatalf("UpsertAuth(disabled) error = %v", errUpsert)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(disabledAG.ID) })

	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatalf("ReloadAuths() error = %v", errReload)
	}
	rt.WaitAntigravityProbes()

	// Verify sanitized downstream payload strips refresh_token while preserving auth_index.
	sanitizedPayload, errBuild := home.BuildRefreshPayload(agAuth, rt.Config())
	if errBuild != nil {
		t.Fatalf("BuildRefreshPayload() error = %v", errBuild)
	}
	if strings.Contains(string(sanitizedPayload), "secret-refresh-token-1") || gjson.GetBytes(sanitizedPayload, "auth.metadata.refresh_token").Exists() {
		t.Fatalf("sanitized dispatch payload leaked refresh_token: %s", string(sanitizedPayload))
	}
	authIndex := gjson.GetBytes(sanitizedPayload, "auth_index").String()
	if authIndex != agAuth.ID {
		t.Fatalf("sanitized auth_index = %q, want %q", authIndex, agAuth.ID)
	}
	grantScope := gjson.GetBytes(sanitizedPayload, "auth.metadata."+coreauth.AntigravitySignatureGrantScopeMetadataKey).String()
	accessHash := coreauth.AccessTokenSHA256(agAuth)
	if grantScope == "" || accessHash == "" {
		t.Fatalf("missing binding fields for agAuth: grantScope=%q accessHash=%q", grantScope, accessHash)
	}

	kvBefore := listKV()

	// Index-only unverified request (both grant_scope and access_token_sha256 empty)
	// MUST be rejected with auth_mismatch without hitting OAuth.
	indexOnlyReq := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q}`, authIndex)
	indexOnlyReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", indexOnlyReq})
	if indexOnlyReply.Sensitive {
		t.Fatal("indexOnlyReply.Sensitive = true, want false on error reply")
	}
	if gotType := gjson.GetBytes(indexOnlyReply.BulkString, "error.type").String(); gotType != "auth_mismatch" {
		t.Fatalf("index-only aicode-token error.type = %q, want auth_mismatch; body=%s", gotType, string(indexOnlyReply.BulkString))
	}
	if tokenCalls.Load() != 0 {
		t.Fatalf("tokenCalls after index-only rejection = %d, want 0", tokenCalls.Load())
	}

	// Bound aicode-token request mints short-lived token via DB-backed full credential lookup
	// and echoes verified_grant_scope via SensitiveBulkString.
	reqJSON := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"grant_scope":%q,"access_token_sha256":%q}`, authIndex, grantScope, accessHash)
	reply1 := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
	if reply1.Kind != dispatch.ReplyKindBulkString {
		t.Fatalf("reply1 kind = %v, want bulk string", reply1.Kind)
	}
	if !reply1.Sensitive {
		t.Fatal("reply1.Sensitive = false, want true (SensitiveBulkString)")
	}
	if gjson.GetBytes(reply1.BulkString, "error").Exists() {
		t.Fatalf("reply1 returned unexpected error: %s", string(reply1.BulkString))
	}
	if gotTok := gjson.GetBytes(reply1.BulkString, "access_token").String(); gotTok != "short-lived-aicode-tok" {
		t.Fatalf("reply1 access_token = %q, want short-lived-aicode-tok", gotTok)
	}
	if gotExp := gjson.GetBytes(reply1.BulkString, "expires_in").Int(); gotExp != 3600 {
		t.Fatalf("reply1 expires_in = %d, want 3600", gotExp)
	}
	if gotGrant := gjson.GetBytes(reply1.BulkString, "verified_grant_scope").String(); gotGrant != grantScope {
		t.Fatalf("reply1 verified_grant_scope = %q, want %q; body=%s", gotGrant, grantScope, string(reply1.BulkString))
	}
	if gjson.GetBytes(reply1.BulkString, "verified_access_token_sha256").Exists() {
		t.Fatalf("reply1 unexpectedly included verified_access_token_sha256 when bound by grant_scope: %s", string(reply1.BulkString))
	}
	if strings.Contains(string(reply1.BulkString), "refresh_token") || strings.Contains(string(reply1.BulkString), "secret-refresh-token-1") {
		t.Fatalf("reply1 leaked refresh_token: %s", string(reply1.BulkString))
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls after first mint = %d, want 1", tokenCalls.Load())
	}

	// Advance clock by 10 minutes: second call reuses warm cached token with remaining TTL.
	now = now.Add(10 * time.Minute)
	reply2 := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
	if reply2.Kind != dispatch.ReplyKindBulkString {
		t.Fatalf("reply2 kind = %v, want bulk string", reply2.Kind)
	}
	if !reply2.Sensitive {
		t.Fatal("reply2.Sensitive = false, want true (SensitiveBulkString)")
	}
	if gotTok := gjson.GetBytes(reply2.BulkString, "access_token").String(); gotTok != "short-lived-aicode-tok" {
		t.Fatalf("reply2 access_token = %q, want short-lived-aicode-tok", gotTok)
	}
	if gotExp := gjson.GetBytes(reply2.BulkString, "expires_in").Int(); gotExp != 3000 {
		t.Fatalf("reply2 expires_in = %d, want 3000 (remaining TTL)", gotExp)
	}
	if gotGrant := gjson.GetBytes(reply2.BulkString, "verified_grant_scope").String(); gotGrant != grantScope {
		t.Fatalf("reply2 verified_grant_scope = %q, want %q; body=%s", gotGrant, grantScope, string(reply2.BulkString))
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls after cached hit = %d, want 1", tokenCalls.Load())
	}

	// Bound by access_token_sha256 alone echoes verified_access_token_sha256 via SensitiveBulkString.
	reqHashOnly := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"access_token_sha256":%q}`, authIndex, accessHash)
	replyHashOnly := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqHashOnly})
	if replyHashOnly.Kind != dispatch.ReplyKindBulkString || !replyHashOnly.Sensitive {
		t.Fatalf("replyHashOnly = (kind=%v, sensitive=%v), want (BulkString, true)", replyHashOnly.Kind, replyHashOnly.Sensitive)
	}
	if gotHash := gjson.GetBytes(replyHashOnly.BulkString, "verified_access_token_sha256").String(); gotHash != accessHash {
		t.Fatalf("replyHashOnly verified_access_token_sha256 = %q, want %q; body=%s", gotHash, accessHash, string(replyHashOnly.BulkString))
	}
	if gjson.GetBytes(replyHashOnly.BulkString, "verified_grant_scope").Exists() {
		t.Fatalf("replyHashOnly unexpectedly included verified_grant_scope: %s", string(replyHashOnly.BulkString))
	}

	// Verify ZERO tokens were written to KV.
	kvAfter := listKV()
	if len(kvAfter) != len(kvBefore) {
		t.Fatalf("kv record count changed from %d to %d after aicode-token handoff", len(kvBefore), len(kvAfter))
	}
	for _, rec := range kvAfter {
		if bytes.Contains(rec.Value, []byte("short-lived-aicode-tok")) || bytes.Contains(rec.Value, []byte("secret-refresh-token-1")) {
			t.Fatalf("KV record %q leaked token material", rec.Key)
		}
	}

	// Credential with NO access_token MUST reject observed access_token_sha256 with auth_mismatch.
	noAccessAG := &coreauth.Auth{
		ID:       "ag-resp-no-access-1",
		Index:    "ag-resp-no-access-1",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"refresh_token": "secret-refresh-no-access",
			"base_url":      v1internalSrv.URL,
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, noAccessAG, "create"); errUpsert != nil {
		t.Fatalf("UpsertAuth(noAccessAG) error = %v", errUpsert)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(noAccessAG.ID) })
	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatalf("ReloadAuths(noAccessAG) error = %v", errReload)
	}
	rt.WaitAntigravityProbes()
	noAccessReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"access_token_sha256":%q}`, noAccessAG.ID, accessHash)})
	if noAccessReply.Sensitive {
		t.Fatal("noAccessReply.Sensitive = true, want false on auth_mismatch")
	}
	if gotType := gjson.GetBytes(noAccessReply.BulkString, "error.type").String(); gotType != "auth_mismatch" {
		t.Fatalf("noAccessAG with access_token_sha256 error.type = %q, want auth_mismatch; body=%s", gotType, string(noAccessReply.BulkString))
	}

	// Missing auth_index returns missing auth_index error JSON.
	missingIdxReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", `{"type":"aicode-token"}`})
	if !strings.Contains(strings.ToLower(gjson.GetBytes(missingIdxReply.BulkString, "error.message").String()), "missing auth_index") {
		t.Fatalf("missing auth_index reply = %s, want missing auth_index error", string(missingIdxReply.BulkString))
	}

	// Missing, disabled, or non-antigravity auth_index (with binding supplied) returns auth_not_found.
	for _, badIdx := range []string{"does-not-exist", nonAGAuth.ID, disabledAG.ID} {
		badReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"grant_scope":%q}`, badIdx, grantScope)})
		if gotType := gjson.GetBytes(badReply.BulkString, "error.type").String(); gotType != "auth_not_found" {
			t.Fatalf("aicode-token(%q) error.type = %q, want auth_not_found; body=%s", badIdx, gotType, string(badReply.BulkString))
		}
	}

	// Transient 503 returns refresh_temporarily_unavailable WITHOUT setting scope cooldown.
	home.ResetAntigravityAICodeProbeCachesForTest()
	tokenCalls.Store(0)
	tokenMode.Store(tokenUnavailable)
	transientReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
	if gotType := gjson.GetBytes(transientReply.BulkString, "error.type").String(); gotType != "refresh_temporarily_unavailable" {
		t.Fatalf("transient 503 error.type = %q, want refresh_temporarily_unavailable; body=%s", gotType, string(transientReply.BulkString))
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls on 503 = %d, want 1", tokenCalls.Load())
	}
	tokenMode.Store(tokenOK)
	recoveredReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
	if !recoveredReply.Sensitive {
		t.Fatal("recoveredReply.Sensitive = false, want true (SensitiveBulkString)")
	}
	if gotTok := gjson.GetBytes(recoveredReply.BulkString, "access_token").String(); gotTok != "short-lived-aicode-tok" {
		t.Fatalf("post-503 recovery access_token = %q, want short-lived-aicode-tok; body=%s", gotTok, string(recoveredReply.BulkString))
	}
	if gotGrant := gjson.GetBytes(recoveredReply.BulkString, "verified_grant_scope").String(); gotGrant != grantScope {
		t.Fatalf("post-503 recovery verified_grant_scope = %q, want %q; body=%s", gotGrant, grantScope, string(recoveredReply.BulkString))
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("tokenCalls after recovery = %d, want 2 (transient 503 must not set cooldown)", tokenCalls.Load())
	}

	// These responses are unusable, but they are not scope denials. The same
	// fixture is decoded by CPA, and the next mint must reach OAuth again.
	const invalidGrantFixture = `{"error":{"type":"invalid_aicode_token","message":"aicode token exchange returned an invalid access token or lifetime"}}`
	for _, mode := range []int32{tokenMissing, tokenInvalidExpiry, tokenExpiredInFlight, tokenDuplicateGrant} {
		home.ResetAntigravityAICodeProbeCachesForTest()
		tokenCalls.Store(0)
		tokenMode.Store(mode)
		bad := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
		if bad.Kind != dispatch.ReplyKindBulkString || bad.Sensitive || string(bad.BulkString) != invalidGrantFixture {
			t.Fatalf("mode %d: invalid grant reply = %+v, want non-sensitive %s", mode, bad, invalidGrantFixture)
		}
		tokenMode.Store(tokenLatency)
		good := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
		if ttl := gjson.GetBytes(good.BulkString, "expires_in").Int(); !good.Sensitive || ttl != 3597 || tokenCalls.Load() != 2 {
			t.Fatalf("mode %d: recovered at TTL %d with %d exchanges, want 3597 and 2", mode, ttl, tokenCalls.Load())
		}
	}

	const policyDeniedFixture = `{"error":{"type":"aicode_policy_denied","message":"aicode token denied by upstream policy"}}`
	home.ResetAntigravityAICodeProbeCachesForTest()
	tokenMode.Store(tokenPolicyRejected)
	policyReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
	if policyReply.Kind != dispatch.ReplyKindBulkString || policyReply.Sensitive || string(policyReply.BulkString) != policyDeniedFixture {
		t.Fatalf("policy denial response = %+v, want non-sensitive %s", policyReply, policyDeniedFixture)
	}

	// Missing auth/aicode scope (invalid_scope) returns scope_insufficient and enters cooldown.
	home.ResetAntigravityAICodeProbeCachesForTest()
	tokenCalls.Store(0)
	tokenMode.Store(tokenScopeRejected)
	scopeReply1 := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
	const scopeDeniedFixture = `{"error":{"type":"scope_insufficient","message":"credential lacks auth/aicode scope"}}`
	if scopeReply1.Sensitive || string(scopeReply1.BulkString) != scopeDeniedFixture {
		t.Fatalf("invalid_scope reply = %+v, want non-sensitive %s", scopeReply1, scopeDeniedFixture)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls after invalid_scope = %d, want 1", tokenCalls.Load())
	}
	tokenMode.Store(tokenOK)
	scopeReply2 := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqJSON})
	if gotType := gjson.GetBytes(scopeReply2.BulkString, "error.type").String(); gotType != "scope_insufficient" {
		t.Fatalf("cooldown error.type = %q, want scope_insufficient; body=%s", gotType, string(scopeReply2.BulkString))
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls during scope cooldown = %d, want 1", tokenCalls.Load())
	}
}

func TestHandleDefaultGETAICodeTokenGrantIdentityBindingAndSensitiveReply(t *testing.T) {
	home.ResetAntigravityAICodeProbeCachesForTest()
	t.Cleanup(home.ResetAntigravityAICodeProbeCachesForTest)

	var mintedForA atomic.Int32
	var mintedForB atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.FormValue("refresh_token") {
		case "secret-refresh-a":
			mintedForA.Add(1)
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-tok-account-a","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		case "secret-refresh-b":
			mintedForB.Add(1)
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-tok-account-b","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant"}`)
		}
	}))
	t.Cleanup(tokenSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	restoreEndpoint := home.SetAntigravityAICodeTokenEndpointForTest(tokenSrv.URL)
	t.Cleanup(restoreEndpoint)

	now := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	restoreNow := home.SetAntigravityNowFuncForTest(func() time.Time { return now })
	t.Cleanup(restoreNow)

	ctx := context.Background()
	rt, repo, _ := newGetTestRuntimeWithRepo(t)

	const sharedID = "ag-resp-slot-swap"
	credA := &coreauth.Auth{
		ID:       sharedID,
		Index:    sharedID,
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "broad-tok-a",
			"refresh_token": "secret-refresh-a",
			"project_id":    "proj-a",
			"base_url":      v1internalSrv.URL,
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, credA, "create"); errUpsert != nil {
		t.Fatalf("UpsertAuth(credA) error = %v", errUpsert)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(sharedID) })
	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatalf("ReloadAuths(credA) error = %v", errReload)
	}
	rt.WaitAntigravityProbes()

	// Dispatch Credential A via SanitizeAuthForDownstream and capture its downstream identity.
	dispatchedA, errSanitizeA := home.SanitizeAuthForDownstream(credA, rt.Config())
	if errSanitizeA != nil {
		t.Fatalf("SanitizeAuthForDownstream(credA) error = %v", errSanitizeA)
	}
	authIndex := dispatchedA.EnsureIndex()
	grantScopeA, _ := dispatchedA.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey].(string)
	accessHashA := coreauth.AccessTokenSHA256(dispatchedA)
	if authIndex == "" || grantScopeA == "" || accessHashA == "" {
		t.Fatalf("dispatchedA missing identity fields: authIndex=%q grantScope=%q accessHash=%q", authIndex, grantScopeA, accessHashA)
	}

	// Bound request for Credential A succeeds, returns SensitiveBulkString, and echoes verified_grant_scope.
	reqA := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"grant_scope":%q,"access_token_sha256":%q}`, authIndex, grantScopeA, accessHashA)
	replyA := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqA})
	if replyA.Kind != dispatch.ReplyKindBulkString || !replyA.Sensitive {
		t.Fatalf("replyA = (kind=%v, sensitive=%v), want (BulkString, true)", replyA.Kind, replyA.Sensitive)
	}
	if gotTok := gjson.GetBytes(replyA.BulkString, "access_token").String(); gotTok != "aicode-tok-account-a" {
		t.Fatalf("replyA access_token = %q, want aicode-tok-account-a; body=%s", gotTok, string(replyA.BulkString))
	}
	if gotGrant := gjson.GetBytes(replyA.BulkString, "verified_grant_scope").String(); gotGrant != grantScopeA {
		t.Fatalf("replyA verified_grant_scope = %q, want %q; body=%s", gotGrant, grantScopeA, string(replyA.BulkString))
	}
	if gjson.GetBytes(replyA.BulkString, "verified_access_token_sha256").Exists() {
		t.Fatalf("replyA unexpectedly included verified_access_token_sha256: %s", string(replyA.BulkString))
	}
	if mintedForA.Load() != 1 || mintedForB.Load() != 0 {
		t.Fatalf("after credA mint: mintedForA=%d mintedForB=%d, want 1/0", mintedForA.Load(), mintedForB.Load())
	}

	// Replace the same auth_index with Credential B (different account/grant).
	credB := &coreauth.Auth{
		ID:       sharedID,
		Index:    sharedID,
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "broad-tok-b",
			"refresh_token": "secret-refresh-b",
			"project_id":    "proj-b",
			"base_url":      v1internalSrv.URL,
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, credB, "update"); errUpsert != nil {
		t.Fatalf("UpsertAuth(credB) error = %v", errUpsert)
	}
	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatalf("ReloadAuths(credB) error = %v", errReload)
	}
	rt.WaitAntigravityProbes()

	// Stale request carrying Credential A's grant_scope MUST return auth_mismatch
	// and MUST NEVER mint Credential B's token.
	staleReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqA})
	if staleReply.Sensitive {
		t.Fatal("staleReply.Sensitive = true, want false on error reply")
	}
	if gotType := gjson.GetBytes(staleReply.BulkString, "error.type").String(); gotType != "auth_mismatch" {
		t.Fatalf("stale request error.type = %q, want auth_mismatch; body=%s", gotType, string(staleReply.BulkString))
	}
	if mintedForB.Load() != 0 {
		t.Fatalf("mintedForB = %d after stale grant_scope request, want 0 (Credential B must never be minted)", mintedForB.Load())
	}

	// Stale request carrying only Credential A's access_token_sha256 MUST also return auth_mismatch.
	reqHashOnlyA := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"access_token_sha256":%q}`, authIndex, accessHashA)
	staleHashReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqHashOnlyA})
	if gotType := gjson.GetBytes(staleHashReply.BulkString, "error.type").String(); gotType != "auth_mismatch" {
		t.Fatalf("stale access_token_sha256 error.type = %q, want auth_mismatch; body=%s", gotType, string(staleHashReply.BulkString))
	}
	if mintedForB.Load() != 0 {
		t.Fatalf("mintedForB = %d after stale access_token_sha256 request, want 0", mintedForB.Load())
	}

	// Unbound index-only request against replaced slot MUST also return auth_mismatch without minting credB.
	unboundReply := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", fmt.Sprintf(`{"type":"aicode-token","auth_index":%q}`, authIndex)})
	if unboundReply.Sensitive {
		t.Fatal("unboundReply.Sensitive = true, want false on error reply")
	}
	if gotType := gjson.GetBytes(unboundReply.BulkString, "error.type").String(); gotType != "auth_mismatch" {
		t.Fatalf("unbound request error.type = %q, want auth_mismatch; body=%s", gotType, string(unboundReply.BulkString))
	}
	if mintedForB.Load() != 0 {
		t.Fatalf("mintedForB = %d after unbound request, want 0", mintedForB.Load())
	}

	// Re-dispatched Credential B succeeds with its own grant identity and echoes verified_grant_scope via SensitiveBulkString.
	dispatchedB, errSanitizeB := home.SanitizeAuthForDownstream(credB, rt.Config())
	if errSanitizeB != nil {
		t.Fatalf("SanitizeAuthForDownstream(credB) error = %v", errSanitizeB)
	}
	grantScopeB, _ := dispatchedB.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey].(string)
	accessHashB := coreauth.AccessTokenSHA256(dispatchedB)
	reqB := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"grant_scope":%q,"access_token_sha256":%q}`, authIndex, grantScopeB, accessHashB)
	replyB := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqB})
	if replyB.Kind != dispatch.ReplyKindBulkString || !replyB.Sensitive {
		t.Fatalf("replyB = (kind=%v, sensitive=%v), want (BulkString, true)", replyB.Kind, replyB.Sensitive)
	}
	if gotTok := gjson.GetBytes(replyB.BulkString, "access_token").String(); gotTok != "aicode-tok-account-b" {
		t.Fatalf("replyB access_token = %q, want aicode-tok-account-b; body=%s", gotTok, string(replyB.BulkString))
	}
	if gotGrant := gjson.GetBytes(replyB.BulkString, "verified_grant_scope").String(); gotGrant != grantScopeB {
		t.Fatalf("replyB verified_grant_scope = %q, want %q; body=%s", gotGrant, grantScopeB, string(replyB.BulkString))
	}
	if gjson.GetBytes(replyB.BulkString, "verified_access_token_sha256").Exists() {
		t.Fatalf("replyB unexpectedly included verified_access_token_sha256: %s", string(replyB.BulkString))
	}
	if mintedForB.Load() != 1 {
		t.Fatalf("mintedForB after re-dispatched credB = %d, want 1", mintedForB.Load())
	}

	// Hash-only bound request for Credential B succeeds via SensitiveBulkString and echoes verified_access_token_sha256.
	reqHashOnlyB := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"access_token_sha256":%q}`, authIndex, accessHashB)
	replyHashB := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", reqHashOnlyB})
	if replyHashB.Kind != dispatch.ReplyKindBulkString || !replyHashB.Sensitive {
		t.Fatalf("replyHashB = (kind=%v, sensitive=%v), want (BulkString, true)", replyHashB.Kind, replyHashB.Sensitive)
	}
	if gotHash := gjson.GetBytes(replyHashB.BulkString, "verified_access_token_sha256").String(); gotHash != accessHashB {
		t.Fatalf("replyHashB verified_access_token_sha256 = %q, want %q; body=%s", gotHash, accessHashB, string(replyHashB.BulkString))
	}
	if gjson.GetBytes(replyHashB.BulkString, "verified_grant_scope").Exists() {
		t.Fatalf("replyHashB unexpectedly included verified_grant_scope: %s", string(replyHashB.BulkString))
	}
}

func TestHandleDefaultAICodeTokenScopeAndForceRefreshParity(t *testing.T) {
	home.ResetAntigravityAICodeProbeCachesForTest()
	t.Cleanup(home.ResetAntigravityAICodeProbeCachesForTest)

	const aicodeScope = "https://www.googleapis.com/auth/aicode"
	var tokenCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"aicode-tok-T%d","expires_in":3600,"scope":%q}`, n, aicodeScope)
	}))
	t.Cleanup(tokenSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_GEMINI_3_FLASH"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	restoreEndpoint := home.SetAntigravityAICodeTokenEndpointForTest(tokenSrv.URL)
	t.Cleanup(restoreEndpoint)

	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	restoreNow := home.SetAntigravityNowFuncForTest(func() time.Time { return now })
	t.Cleanup(restoreNow)

	ctx := context.Background()
	rt, repo, _ := newGetTestRuntimeWithRepo(t)

	agAuth := &coreauth.Auth{
		ID:       "ag-resp-force-refresh",
		Index:    "ag-resp-force-refresh",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "broad-oauth-token",
			"refresh_token": "secret-refresh-token-force",
			"project_id":    "proj-force",
			"base_url":      v1internalSrv.URL,
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, agAuth, "create"); errUpsert != nil {
		t.Fatalf("UpsertAuth() error = %v", errUpsert)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(agAuth.ID) })

	dispatched, errSan := home.SanitizeAuthForDownstream(agAuth, rt.Config())
	if errSan != nil {
		t.Fatalf("SanitizeAuthForDownstream() error = %v", errSan)
	}
	grantScope, _ := dispatched.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey].(string)
	authIndex := dispatched.EnsureIndex()
	sha256Hex := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

	// 1. Pre-warm Home AICode token cache with T1 and verify "scope" is emitted.
	req1 := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"grant_scope":%q}`, authIndex, grantScope)
	reply1 := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", req1})
	if reply1.Kind != dispatch.ReplyKindBulkString || !reply1.Sensitive {
		t.Fatalf("reply1 = (kind=%v, sensitive=%v), want (BulkString, true)", reply1.Kind, reply1.Sensitive)
	}
	if gotTok := gjson.GetBytes(reply1.BulkString, "access_token").String(); gotTok != "aicode-tok-T1" {
		t.Fatalf("reply1 access_token = %q, want aicode-tok-T1; body=%s", gotTok, string(reply1.BulkString))
	}
	if gotScope := gjson.GetBytes(reply1.BulkString, "scope").String(); gotScope != aicodeScope {
		t.Fatalf("reply1 scope = %q, want %q; body=%s", gotScope, aicodeScope, string(reply1.BulkString))
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls = %d, want 1", tokenCalls.Load())
	}

	// 2. force_refresh=true + rejected_aicode_token_sha256=sha256(T1) evicts T1, re-mints T2, and returns scope.
	req2 := fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"grant_scope":%q,"force_refresh":true,"rejected_aicode_token_sha256":%q}`, authIndex, grantScope, sha256Hex("aicode-tok-T1"))
	reply2 := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", req2})
	if reply2.Kind != dispatch.ReplyKindBulkString || !reply2.Sensitive {
		t.Fatalf("reply2 = (kind=%v, sensitive=%v), want (BulkString, true)", reply2.Kind, reply2.Sensitive)
	}
	if gotTok := gjson.GetBytes(reply2.BulkString, "access_token").String(); gotTok != "aicode-tok-T2" {
		t.Fatalf("reply2 access_token = %q, want aicode-tok-T2; body=%s", gotTok, string(reply2.BulkString))
	}
	if gotScope := gjson.GetBytes(reply2.BulkString, "scope").String(); gotScope != aicodeScope {
		t.Fatalf("reply2 scope = %q, want %q; body=%s", gotScope, aicodeScope, string(reply2.BulkString))
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("tokenCalls = %d, want 2", tokenCalls.Load())
	}

	// 3. Mismatched stale fingerprint sha256(T1) keeps fresh T2 cached without re-minting.
	reply3 := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", req2})
	if reply3.Kind != dispatch.ReplyKindBulkString || !reply3.Sensitive {
		t.Fatalf("reply3 = (kind=%v, sensitive=%v), want (BulkString, true)", reply3.Kind, reply3.Sensitive)
	}
	if gotTok := gjson.GetBytes(reply3.BulkString, "access_token").String(); gotTok != "aicode-tok-T2" {
		t.Fatalf("reply3 access_token = %q, want cached aicode-tok-T2; body=%s", gotTok, string(reply3.BulkString))
	}
	if gotScope := gjson.GetBytes(reply3.BulkString, "scope").String(); gotScope != aicodeScope {
		t.Fatalf("reply3 scope = %q, want %q; body=%s", gotScope, aicodeScope, string(reply3.BulkString))
	}
	if tokenCalls.Load() != 2 {
		t.Fatalf("mismatched fingerprint unexpectedly re-minted: tokenCalls = %d, want 2", tokenCalls.Load())
	}

	// 4. force_refresh=true with empty or malformed rejected_aicode_token_sha256 MUST NOT evict valid cached T2.
	for _, badReq := range []string{
		fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"grant_scope":%q,"force_refresh":true}`, authIndex, grantScope),
		fmt.Sprintf(`{"type":"aicode-token","auth_index":%q,"grant_scope":%q,"force_refresh":true,"rejected_aicode_token_sha256":"not-hex"}`, authIndex, grantScope),
	} {
		replyBad := handleDefault(ctx, dispatch.Env{Runtime: rt}, []string{"GET", badReq})
		if replyBad.Kind != dispatch.ReplyKindBulkString || !replyBad.Sensitive {
			t.Fatalf("replyBad = (kind=%v, sensitive=%v), want (BulkString, true)", replyBad.Kind, replyBad.Sensitive)
		}
		if gotTok := gjson.GetBytes(replyBad.BulkString, "access_token").String(); gotTok != "aicode-tok-T2" || tokenCalls.Load() != 2 {
			t.Fatalf("invalid fingerprint force_refresh = (%s, calls=%d), want cached aicode-tok-T2 with 2 calls", string(replyBad.BulkString), tokenCalls.Load())
		}
	}
}
