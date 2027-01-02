package management

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
)

func reauthorizationRouter(repo *cluster.Repository) *gin.Engine {
	h := NewHandler(repo, nil, "127.0.0.1", 0)
	router := gin.New()
	router.GET("/credentials", h.ListCredentialsV8)
	router.POST("/credentials/:credential_id/reauthorize", h.ReauthorizeCredentialV8)
	router.GET("/oauth/auth-url", h.StartOAuthV8)
	router.GET("/oauth/status", h.GetAuthStatus)
	router.POST("/oauth/callback", h.PostOAuthCallback)
	router.DELETE("/oauth/session", h.CancelAuthSession)
	return router
}

func requestRenewal(t *testing.T, router http.Handler, method, path, body string, want int) gin.H {
	t.Helper()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	if rec.Code != want {
		t.Fatalf("unexpected HTTP status %d, want %d", rec.Code, want)
	}
	var result gin.H
	if errJSON := json.Unmarshal(rec.Body.Bytes(), &result); errJSON != nil {
		t.Fatal(errJSON)
	}
	for _, private := range []string{"code_verifier", "session_token", "refresh_token", "fixture-original", "fixture-new", "person@example.org", "_home_reauthorization"} {
		if strings.Contains(rec.Body.String(), private) {
			t.Fatal("management response disclosed private login data")
		}
	}
	return result
}

func TestOAuthReauthorizationV8Selectors(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)
	router := reauthorizationRouter(repo)
	ctx := t.Context()
	for _, a := range []*coreauth.Auth{
		{ID: "existing", Provider: "claude", Metadata: map[string]any{"type": "claude", "account_uuid": "subject", "access_token": "fixture-original", "email": "person@example.org", "filename": "display.json"}},
		{ID: "static", Provider: "codex", Metadata: map[string]any{"type": "codex", "account_id": "subject", "auth_kind": "api_key", "api_key": "fixture-original"}},
		{ID: "legacy", Provider: "codex", Metadata: map[string]any{"type": "codex", "email": "person@example.org", "access_token": "fixture-original"}},
		{ID: "plugin", Provider: "codex", Metadata: map[string]any{"type": "codex", "oauth_provider": "custom", "account_id": "subject", "access_token": "fixture-original"}},
		{ID: "kimi-static", Provider: "kimi", Metadata: map[string]any{"type": "kimi", "auth_kind": "apikey", "access_token": "fixture-original"}},
		{ID: "kimi-plugin", Provider: "kimi-ai", Metadata: map[string]any{"type": "kimi-ai", "oauth_provider": "custom", "refresh_token": "fixture-original"}},
	} {
		a.Index = a.ID
		if _, errSave := repo.UpsertAuth(ctx, a, "upsert"); errSave != nil {
			t.Fatal(errSave)
		}
	}
	for _, unsupported := range []string{"static", "legacy", "plugin", "kimi-static", "kimi-plugin"} {
		if resp := requestRenewal(t, router, "POST", "/credentials/"+unsupported+"/reauthorize", "", 400); resp["error"] != "reauthorization_unsupported" {
			t.Fatal("unexpected eligibility response")
		}
	}
	requestRenewal(t, router, "POST", "/credentials/missing/reauthorize", "", 404)
	for _, query := range []string{"provider=codex", "proxy_url=direct", "ownership=private", "auth_id=other"} {
		requestRenewal(t, router, "POST", "/credentials/existing/reauthorize?"+query, "", 400)
	}
	for _, query := range []string{"target_auth_id=", "name=", "auth_id=existing&auth_index=other", "auth_id=existing&auth_id=other"} {
		requestRenewal(t, router, "GET", "/oauth/auth-url?provider=claude&"+query, "", 400)
	}
	requestRenewal(t, router, "GET", "/oauth/auth-url?provider=claude&target_auth_id=missing", "", 404)
	var count int64
	if errCount := db.Model(&cluster.OAuthSessionRecord{}).Count(&count).Error; errCount != nil || count != 0 {
		t.Fatalf("invalid selectors created a new login: %v", errCount)
	}
	for _, selector := range []string{"target_auth_id=existing", "auth_id=existing", "auth_index=existing", "name=display.json"} {
		start := requestRenewal(t, router, "GET", "/oauth/auth-url?provider=claude&"+selector, "", 200)
		state, _ := start["state"].(string)
		s, errGet := repo.GetOAuthSession(ctx, state)
		if errGet != nil || s == nil || s.AuthID != "existing" || s.Provider != "anthropic" || start["provider"] != "claude" || start["target_auth_id"] != s.AuthID || start["url"] == nil {
			t.Fatalf("invalid targeted browser session: %v", errGet)
		}
		requestRenewal(t, router, "POST", "/oauth/callback", `{"provider":"codex","state":"`+state+`","code":"attempt"}`, 400)
		requestRenewal(t, router, "DELETE", "/oauth/session?state="+state, "", 200)
		requestRenewal(t, router, "POST", "/oauth/callback", `{"state":"`+state+`","code":"late"}`, 409)
	}
}

func TestOAuthReauthorizationV8BrowserCallback(t *testing.T) {
	t.Run("same account", func(t *testing.T) { runDevinReauthorization(t, "account") })
	t.Run("different account", func(t *testing.T) { runDevinReauthorization(t, "other") })
}

func TestKimiOAuthReauthorizationV8(t *testing.T) {
	for _, tc := range []struct {
		provider, domain, wrongDomain string
	}{
		{"kimi", "kimi.com", "kimi.ai"},
		{"kimi-ai", "kimi.ai", "kimi.com"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			db, cleanup := openManagementLogTestDB(t)
			defer cleanup()
			repo := cluster.NewRepository(db)
			router := reauthorizationRouter(repo)
			old := &coreauth.Auth{ID: "existing", Index: "existing", Provider: tc.provider, Metadata: map[string]any{
				"type": tc.provider, "domain": tc.domain, "refresh_token": "fixture-original", "device_id": "previous", "note": "operator",
			}}
			if _, errCreate := repo.UpsertAuth(t.Context(), old, "upsert"); errCreate != nil {
				t.Fatal(errCreate)
			}
			files := requestRenewal(t, router, "GET", "/credentials?ownership=public", "", 200)["files"].([]any)
			if len(files) != 1 || files[0].(map[string]any)["supports_reauthorization"] != true {
				t.Fatal("missing public Kimi reauthorization capability")
			}
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = kimiLoginTransport(func(req *http.Request) (*http.Response, error) {
				var body string
				switch req.Host + req.URL.Path {
				case "auth." + tc.domain + "/api/oauth/device_authorization":
					if tc.provider == "kimi-ai" {
						body = `{"device_code":"fixture-original","verification_uri":"https://auth.kimi.ai/login?code=ABCD","expires_in":120}`
					} else {
						body = `{"device_code":"fixture-original","verification_uri":"https://auth.kimi.com/login","user_code":"ABCD","expires_in":120}`
					}
				case "auth." + tc.domain + "/api/oauth/token":
					if req.FormValue("device_code") != "fixture-original" {
						t.Error("missing device grant")
					}
					body = `{"access_token":"fixture-new","refresh_token":"new-refresh","expires_in":3600}`
				default:
					t.Error("unexpected Kimi device endpoint")
					return nil, http.ErrNotSupported
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})
			for _, query := range []string{"domain=" + tc.wrongDomain, "channel=" + tc.wrongDomain, "domain=unknown", "domain=" + tc.domain + "&channel=" + tc.wrongDomain} {
				requestRenewal(t, router, "GET", "/oauth/auth-url?auth_id=existing&"+query, "", 400)
			}
			method, path := "POST", "/credentials/existing/reauthorize"
			if tc.provider == "kimi-ai" {
				method, path = "GET", "/oauth/auth-url?provider=kimi&domain=kimi.ai&target_auth_id=existing"
			}
			start := requestRenewal(t, router, method, path, "", 200)
			if start["target_auth_id"] != old.ID || start["provider"] != tc.provider || start["flow"] != "device" || start["expires_in"] != float64(120) {
				t.Fatal("device login did not target the stored Kimi credential")
			}
			if tc.provider == "kimi-ai" {
				if start["url"] != "https://auth.kimi.ai/login?code=ABCD" || start["user_code"] != nil {
					t.Fatal("missing Kimi AI verification URL")
				}
			} else if start["url"] != "https://auth.kimi.com/login" || start["user_code"] != "ABCD" {
				t.Fatal("missing Kimi verification code")
			}
			status := waitForRenewal(t, router, start["state"].(string))
			if status["status"] != "ok" || status["auth_id"] != old.ID {
				t.Fatal("Kimi device login did not complete")
			}
			rows, errList := repo.ListAuths(t.Context())
			if errList != nil || len(rows) != 1 || rows[0].ID != old.ID || rows[0].Provider != tc.provider || rows[0].OwnerUserID != nil {
				t.Fatalf("unexpected public credential after renewal: %v", errList)
			}
			meta := rows[0].Metadata
			if meta["domain"] != tc.domain || meta["note"] != "operator" || meta["access_token"] != "fixture-new" ||
				meta["refresh_token"] != "new-refresh" || stringFromAny(meta["device_id"]) == "" || meta["device_id"] == "previous" {
				t.Fatal("new device and grant must replace the old grant in place")
			}
		})
	}
}

func runDevinReauthorization(t *testing.T, account string) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)
	startNode, callbackNode := reauthorizationRouter(repo), reauthorizationRouter(cluster.NewRepository(db))
	ctx := t.Context()
	old := &coreauth.Auth{ID: "existing", Index: "existing", Provider: "devin", Metadata: map[string]any{
		"type": "devin", "auth_kind": "oauth", "user_id": account, "session_token": "fixture-original", "api_key": "fixture-original", "note": "operator",
	}}
	if _, errCreate := repo.UpsertAuth(ctx, old, "upsert"); errCreate != nil {
		t.Fatal(errCreate)
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = copilotDeviceTransport(func(req *http.Request) (*http.Response, error) {
		body, status := "", http.StatusOK
		switch req.Host + req.URL.Path {
		case "api.devin.ai/auth/cli/token":
			body = `{"token":"fixture-new"}`
		case "api.devin.ai/v3/self":
			body = `{"user_id":"account","user_name":"person","org_id":"company"}`
		default:
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	start := requestRenewal(t, startNode, "POST", "/credentials/existing/reauthorize", "", 200)
	state, _ := start["state"].(string)
	if start["target_auth_id"] != "existing" || start["provider"] != "devin" || start["status"] != "ok" || state == "" {
		t.Fatal("missing browser login fields")
	}
	if waiting := requestRenewal(t, callbackNode, "GET", "/oauth/status?state="+state, "", 200); waiting["status"] != "wait" {
		t.Fatal("reauthorization did not start pending")
	}
	body := `{"state":"` + state + `","provider":"devin","code":"fixture-code","target_auth_id":"other"}`
	requestRenewal(t, callbackNode, "POST", "/oauth/callback", body, 200)
	requestRenewal(t, startNode, "POST", "/oauth/callback", body, 409)
	status := waitForRenewal(t, startNode, state)
	auths, errList := repo.ListAuths(ctx)
	if account != "account" {
		if status["status"] != "error" || status["error"] == nil || status["auth_id"] != nil {
			t.Fatal("account mismatch was reported as a successful login")
		}
		if errList != nil || len(auths) != 1 || auths[0].ID != "existing" || auths[0].Metadata["session_token"] != "fixture-original" {
			t.Fatal("account mismatch modified the stored credential")
		}
		return
	}
	if status["status"] != "ok" || status["auth_id"] != "existing" {
		t.Fatalf("unexpected login result: %v", status["status"])
	}
	if ids, ok := status["auth_ids"].([]any); !ok || len(ids) != 1 || ids[0] != "existing" {
		t.Fatalf("auth_ids = %v, want only the renewed credential", status["auth_ids"])
	}
	if errList != nil || len(auths) != 1 || auths[0].ID != "existing" || auths[0].Metadata["note"] != "operator" || !strings.Contains(stringFromAny(auths[0].Metadata["session_token"]), "fixture-new") {
		t.Fatalf("browser login did not update only the selected grant: %v", errList)
	}
}

func waitForRenewal(t *testing.T, router http.Handler, state string) gin.H {
	t.Helper()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-timer.C:
			t.Fatal("reauthorization did not finish")
		case <-ticker.C:
			status := requestRenewal(t, router, "GET", "/oauth/status?state="+state, "", 200)
			if status["status"] != "wait" {
				return status
			}
		}
	}
}
