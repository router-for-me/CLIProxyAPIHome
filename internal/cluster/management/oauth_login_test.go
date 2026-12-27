package management

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
)

func TestGetAuthStatusRejectsUnknownStateAndAcceptsCompletedState(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()

	repo := cluster.NewRepository(db)
	handler := NewHandler(repo, nil, "127.0.0.1", 0)
	engine := gin.New()
	engine.GET("/get-auth-status", handler.GetAuthStatus)

	unknown := performOAuthStatusRequest(t, engine, "unknown-state")
	if unknown.Status != "error" || unknown.Error != "unknown or expired state" {
		t.Fatalf("unknown state response = %+v, want unknown/expired error", unknown)
	}

	record, errRecord := cluster.NewOAuthSessionRecord("codex", "completed-state", nil, time.Now().UTC())
	if errRecord != nil {
		t.Fatalf("NewOAuthSessionRecord() error = %v", errRecord)
	}
	if errUpsert := repo.UpsertOAuthSession(context.Background(), record); errUpsert != nil {
		t.Fatalf("UpsertOAuthSession() error = %v", errUpsert)
	}
	if errComplete := repo.CompleteOAuthSession(context.Background(), record.State); errComplete != nil {
		t.Fatalf("CompleteOAuthSession() error = %v", errComplete)
	}

	completed := performOAuthStatusRequest(t, engine, record.State)
	if completed.Status != "ok" || completed.Error != "" {
		t.Fatalf("completed state response = %+v, want success", completed)
	}
}

type oauthStatusResponse struct {
	Status string `json:"status"`
	Error  string `json:"error"`
}

func performOAuthStatusRequest(t *testing.T, handler http.Handler, state string) oauthStatusResponse {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/get-auth-status?state="+state, nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /get-auth-status returned %d, want %d; body=%s", resp.Code, http.StatusOK, resp.Body.String())
	}

	var body oauthStatusResponse
	if errDecode := json.Unmarshal(resp.Body.Bytes(), &body); errDecode != nil {
		t.Fatalf("decode auth status response: %v", errDecode)
	}
	return body
}

func TestDeviceFlowAuthView(t *testing.T) {
	url, code, errView := deviceFlowAuthView("https://auth.example/complete", "https://auth.example/verify", "ABCD")
	if errView != nil || url != "https://auth.example/complete" || code != "ABCD" {
		t.Fatalf("complete URI view = %q %q %v", url, code, errView)
	}

	url, code, errView = deviceFlowAuthView("", "https://auth.example/verify", "ABCD")
	if errView != nil || url != "https://auth.example/verify" || code != "ABCD" {
		t.Fatalf("verification URI view = %q %q %v", url, code, errView)
	}

	if _, _, errView = deviceFlowAuthView("", "https://auth.example/verify", ""); errView == nil {
		t.Fatal("expected error when verification URI has no user code")
	}
	if _, _, errView = deviceFlowAuthView("", "", "ABCD"); errView == nil {
		t.Fatal("expected error when both verification URLs are empty")
	}
}

func TestOAuthAuthorizationURLMatchesStoredSession(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)
	handler := NewHandler(repo, nil, "127.0.0.1", 0)
	for _, tc := range []struct {
		provider string
		name     string
	}{
		{"anthropic", "claude"},
		{"codex", "codex"},
		{"devin", "devin"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			engine := gin.New()
			engine.GET("/auth-url", handler.StartOAuthV8)
			resp := httptest.NewRecorder()
			engine.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/auth-url?provider="+tc.name, nil))
			var payload struct{ URL, State string }
			if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &payload) != nil || payload.State == "" {
				t.Fatalf("expected an authorization URL and state, got HTTP %d", resp.Code)
			}
			link, err := url.Parse(payload.URL)
			if err != nil || link.Host == "" || link.Query().Get("state") != payload.State {
				t.Fatal("authorization URL does not identify the returned session")
			}
			session, err := repo.GetOAuthSession(t.Context(), payload.State)
			if err != nil || session == nil || session.Provider != tc.provider {
				t.Fatalf("missing %s login session: %v", tc.provider, err)
			}
			data, err := cluster.OAuthSessionData(session)
			if err != nil {
				t.Fatal(err)
			}
			verifier := stringFromAny(data["code_verifier"])
			digest := sha256.Sum256([]byte(verifier))
			if verifier == "" || link.Query().Get("code_challenge_method") != "S256" ||
				link.Query().Get("code_challenge") != base64.RawURLEncoding.EncodeToString(digest[:]) {
				t.Fatal("SDK authorization challenge does not match the stored PKCE verifier")
			}
		})
	}
}

func TestRequestAntigravityTokenUsesUnifiedOAuthAndPKCES256(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()

	repo := cluster.NewRepository(db)
	handler := NewHandler(repo, nil, "127.0.0.1", 0)
	engine := gin.New()
	engine.GET("/antigravity-auth-url", handler.StartOAuthV8)

	resp := httptest.NewRecorder()
	engine.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/antigravity-auth-url?provider=antigravity", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /antigravity-auth-url status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var payload struct {
		Status string `json:"status"`
		URL    string `json:"url"`
		State  string `json:"state"`
	}
	if errDecode := json.Unmarshal(resp.Body.Bytes(), &payload); errDecode != nil {
		t.Fatalf("decode response: %v", errDecode)
	}
	if payload.Status != "ok" || payload.URL == "" || payload.State == "" {
		t.Fatalf("unexpected response payload: %+v", payload)
	}

	parsedURL, errURL := url.Parse(payload.URL)
	if errURL != nil {
		t.Fatalf("parse auth URL: %v", errURL)
	}
	query := parsedURL.Query()
	if got := query.Get("code_challenge_method"); got != "S256" {
		t.Fatalf("code_challenge_method = %q, want S256", got)
	}
	challenge := query.Get("code_challenge")
	if challenge == "" {
		t.Fatal("code_challenge missing from Antigravity auth URL")
	}
	if got := query.Get("scope"); got != "https://www.googleapis.com/auth/flexible-api" {
		t.Fatalf("unexpected Unified OAuth scope: %q", got)
	}

	// Verify code_verifier is persisted in OAuth session and matches S256 challenge.
	sessionRecord, errSess := repo.GetOAuthSession(context.Background(), payload.State)
	if errSess != nil || sessionRecord == nil {
		t.Fatalf("GetOAuthSession() = (%v, %v)", sessionRecord, errSess)
	}
	sessionData, errData := cluster.OAuthSessionData(sessionRecord)
	if errData != nil {
		t.Fatalf("OAuthSessionData() error = %v", errData)
	}
	if sessionData["oauth_client"] != "unified" {
		t.Fatal("session did not preserve the Unified OAuth client")
	}
	verifier := stringFromAny(sessionData["code_verifier"])
	if verifier == "" {
		t.Fatal("OAuth session missing code_verifier")
	}
	sum := sha256.Sum256([]byte(verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if challenge != wantChallenge {
		t.Fatalf("code_challenge = %q, want S256(%q) = %q", challenge, verifier, wantChallenge)
	}

	// Verify token exchange passes code_verifier in form body.
	previousTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	var gotVerifier, projectTrack string
	var scopedRefresh bool
	http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			bodyBytes, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			form, errParse := url.ParseQuery(string(bodyBytes))
			if errParse != nil {
				return nil, errParse
			}
			switch form.Get("grant_type") {
			case "authorization_code":
				gotVerifier = form.Get("code_verifier")
			case "refresh_token":
				scopedRefresh = len(strings.Fields(form.Get("scope"))) == 6 && strings.Contains(form.Get("scope"), "https://www.googleapis.com/auth/aicode")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"ag-tok","refresh_token":"ag-ref","expires_in":3600}`)),
				Request:    req,
			}, nil
		case "https://www.googleapis.com/oauth2/v2/userinfo?alt=json":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"email":"pkce-user@example.com","id":"123456789","verified_email":true}`)),
				Request:    req,
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist", "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			projectTrack = req.Header.Get("X-Aicode-Account-Track")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"pkce-proj"}`)),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("not found")),
				Request:    req,
			}, nil
		}
	})

	if errExchange := handler.exchangeBrowserCallback(context.Background(), "antigravity", payload.State, "auth-code-123", sessionData); errExchange != nil {
		t.Fatalf("exchangeBrowserCallback() error = %v", errExchange)
	}
	if !scopedRefresh || projectTrack != "consumer" {
		t.Fatalf("scoped refresh = %v, project track = %q", scopedRefresh, projectTrack)
	}
	stored, errList := repo.ListAuths(t.Context())
	if errList != nil || len(stored) != 1 || stored[0].Metadata["oauth_client"] != "unified" || stored[0].Metadata["aicode_scope_granted"] != true {
		t.Fatalf("Unified login metadata was not persisted: count=%d err=%v", len(stored), errList)
	}
	if gotVerifier != verifier {
		t.Fatal("token exchange used a different PKCE verifier")
	}
}

func TestAntigravityCallbackRejectsUnverifiedIdentity(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)
	h := NewHandler(repo, nil, "127.0.0.1", 0)
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	checkedIdentity := false
	http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
		body := ""
		switch req.URL.Host {
		case "oauth2.googleapis.com":
			body = `{"access_token":"login-access","refresh_token":"login-grant","expires_in":3600}`
		case "www.googleapis.com":
			checkedIdentity = true
			body = `{"email":"unverified@example.com","id":"1234567","verified_email":false}`
		default:
			t.Fatalf("unexpected stage after denied identity: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	if err := h.exchangeBrowserCallback(t.Context(), "antigravity", "fixture-state", "code", map[string]any{"code_verifier": "verifier"}); err == nil {
		t.Fatal("stored an unverified login")
	}
	if !checkedIdentity {
		t.Fatal("authorization failed before the identity lookup")
	}
	var count int64
	if err := db.Model(&cluster.AuthRecord{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("stored rows=%d err=%v", count, err)
	}
}
