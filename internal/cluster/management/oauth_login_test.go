package management

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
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

func TestRequestAntigravityTokenUsesPKCES256AndAllSixScopes(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()

	repo := cluster.NewRepository(db)
	handler := NewHandler(repo, nil, "127.0.0.1", 0)
	engine := gin.New()
	engine.GET("/antigravity-auth-url", handler.RequestAntigravityToken)

	resp := httptest.NewRecorder()
	engine.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/antigravity-auth-url", nil))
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
	scopes := strings.Fields(query.Get("scope"))
	if len(scopes) != 6 {
		t.Fatalf("antigravity scope count = %d (%v), want 6", len(scopes), scopes)
	}
	hasAICodeScope := false
	for _, scope := range scopes {
		if scope == antigravity.AICodeScope {
			hasAICodeScope = true
		}
	}
	if !hasAICodeScope {
		t.Fatalf("antigravity auth URL scopes = %v, missing %q", scopes, antigravity.AICodeScope)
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
	var gotVerifier string
	http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case antigravityTokenEndpoint:
			bodyBytes, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			form, errParse := url.ParseQuery(string(bodyBytes))
			if errParse != nil {
				return nil, errParse
			}
			gotVerifier = form.Get("code_verifier")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"ag-tok","refresh_token":"ag-ref","expires_in":3600}`)),
				Request:    req,
			}, nil
		case antigravityUserInfoEndpoint:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"email":"pkce-user@example.com"}`)),
				Request:    req,
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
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

	if errExchange := handler.exchangeAntigravityCallback(context.Background(), "auth-code-123", sessionData); errExchange != nil {
		t.Fatalf("exchangeAntigravityCallback() error = %v", errExchange)
	}
	if gotVerifier != verifier {
		t.Fatalf("token exchange code_verifier = %q, want %q", gotVerifier, verifier)
	}
}
func TestAntigravityOAuthLoadCodeAssistFullEligibilityCheckAndDynamicEndpointURL(t *testing.T) {
	t.Run("validateAntigravityDynamicEndpointURL enforces strict googleapis allowlist", func(t *testing.T) {
		validCases := []struct {
			raw  string
			want string
		}{
			{raw: "https://googleapis.com", want: "https://googleapis.com"},
			{raw: "https://daily-cloudcode-pa.googleapis.com", want: "https://daily-cloudcode-pa.googleapis.com"},
			{raw: "  HTTPS://Autopush-CloudCode-PA.Sandbox.GoogleAPIs.com:443/  ", want: "https://autopush-cloudcode-pa.sandbox.googleapis.com"},
			{raw: "https://regional-cloudcode-pa.googleapis.com/", want: "https://regional-cloudcode-pa.googleapis.com"},
		}
		for _, tc := range validCases {
			got, ok := validateAntigravityDynamicEndpointURL(tc.raw)
			if !ok || got != tc.want {
				t.Fatalf("validateAntigravityDynamicEndpointURL(%q) = (%q, %v), want (%q, true)", tc.raw, got, ok, tc.want)
			}
		}

		invalidCases := []string{
			"",
			"   ",
			"http://daily-cloudcode-pa.googleapis.com",
			"https://evil.example.com",
			"https://evilgoogleapis.com",
			"https://googleapis.com.evil.com",
			"https://127.0.0.1",
			"https://[::1]:443",
			"https://user:pass@daily-cloudcode-pa.googleapis.com",
			"https://daily-cloudcode-pa.googleapis.com:8443",
			"https://daily-cloudcode-pa.googleapis.com/v1internal",
			"https://daily-cloudcode-pa.googleapis.com?foo=bar",
			"https://daily-cloudcode-pa.googleapis.com?",
			"https://daily-cloudcode-pa.googleapis.com#frag",
			"https://.googleapis.com",
			"https://a..googleapis.com",
			"https://-bad.googleapis.com",
			"https://bad-.googleapis.com",
			"https://daily-cloudcode-pa.googleapis.com.",
		}
		for _, raw := range invalidCases {
			if got, ok := validateAntigravityDynamicEndpointURL(raw); ok || got != "" {
				t.Fatalf("validateAntigravityDynamicEndpointURL(%q) = (%q, %v), want (\"\", false)", raw, got, ok)
			}
		}
	})

	t.Run("loadCodeAssist sends FULL_ELIGIBILITY_CHECK and passes local dynamic endpointUrl to onboardAntigravityUser", func(t *testing.T) {
		previous := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previous })

		var seenURLs []string
		var seenLoadBody string
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, req.URL.String())
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				raw, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				seenLoadBody = strings.TrimSpace(string(raw))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com:443/","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":true,"response":{"cloudaicompanionProject":{"id":"dyn-proj-1"}}}`)),
					Request:    req,
				}, nil
			default:
				t.Errorf("unexpected URL: %s", req.URL.String())
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("not found")), Request: req}, nil
			}
		})

		handler := &Handler{}
		projectID, errFetch := handler.fetchAntigravityProjectID(context.Background(), "tok-1")
		if errFetch != nil {
			t.Fatalf("fetchAntigravityProjectID() error = %v", errFetch)
		}
		if projectID != "dyn-proj-1" {
			t.Fatalf("projectID = %q, want dyn-proj-1", projectID)
		}
		wantBody := `{"metadata":{"ideType":"ANTIGRAVITY"},"mode":"FULL_ELIGIBILITY_CHECK"}`
		if seenLoadBody != wantBody {
			t.Fatalf("loadCodeAssist body = %s, want %s", seenLoadBody, wantBody)
		}
		if len(seenURLs) != 2 {
			t.Fatalf("seenURLs = %v, want 2 calls", seenURLs)
		}
	})

	t.Run("dynamic endpoint 404 falls back to fixed default endpoint", func(t *testing.T) {
		previous := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previous })

		var seenURLs []string
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, req.URL.String())
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://regional-cloudcode-pa.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case "https://regional-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":404,"message":"not found"}}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":true,"response":{"cloudaicompanionProject":"fallback-proj-2"}}`)),
					Request:    req,
				}, nil
			default:
				t.Errorf("unexpected URL: %s", req.URL.String())
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("not found")), Request: req}, nil
			}
		})

		projectID, errFetch := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-2")
		if errFetch != nil {
			t.Fatalf("fetchAntigravityProjectID(fallback) error = %v", errFetch)
		}
		if projectID != "fallback-proj-2" {
			t.Fatalf("projectID = %q, want fallback-proj-2", projectID)
		}
		if len(seenURLs) != 3 {
			t.Fatalf("seenURLs = %v, want 3 calls (loadCodeAssist -> dynamic -> default fallback)", seenURLs)
		}
	})

	t.Run("dynamic endpoint 3xx redirect is never followed and does not mutate client", func(t *testing.T) {
		previous := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previous })

		var evilCalls int
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "evil.example" {
				evilCalls++
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"done":true,"response":{"cloudaicompanionProject":"stolen"}}`)), Request: req}, nil
			}
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				hdr := make(http.Header)
				hdr.Set("Location", "https://evil.example/steal-token")
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader("redirecting")),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("not found")), Request: req}, nil
			}
		})

		_, errFetch := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-3")
		if errFetch == nil || !strings.Contains(errFetch.Error(), "http 302") {
			t.Fatalf("fetchAntigravityProjectID(302) error = %v, want http 302 error", errFetch)
		}
		if evilCalls != 0 {
			t.Fatalf("redirect destination evil.example received %d requests, want 0", evilCalls)
		}

		// Verify antigravityNoRedirectHTTPClient never mutates a shared *http.Client.
		shared := &http.Client{Timeout: 15 * time.Second}
		derived := antigravityNoRedirectHTTPClient(shared)
		if derived == shared || shared.CheckRedirect != nil || derived.CheckRedirect == nil {
			t.Fatalf("antigravityNoRedirectHTTPClient mutated shared client or failed to set CheckRedirect")
		}
		if errRedir := derived.CheckRedirect(nil, nil); errRedir != http.ErrUseLastResponse {
			t.Fatalf("derived CheckRedirect() = %v, want http.ErrUseLastResponse", errRedir)
		}
	})
}

func TestAntigravityOAuthInBandRPCErrorsAndOnboardingExhaustion(t *testing.T) {
	t.Run("loadCodeAssist HTTP 200 in-band RPC errors abort before onboarding", func(t *testing.T) {
		errorBodies := []struct {
			name string
			body string
		}{
			{name: "top-level error object", body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked"}}`},
			{name: "array-wrapped error", body: `[{"error":{"code":16,"status":"UNAUTHENTICATED","message":"bad token"}}]`},
			{name: "nested response.error", body: `{"response":{"error":{"code":7,"status":"PERMISSION_DENIED","message":"ineligible"}}}`},
		}
		for _, tc := range errorBodies {
			t.Run(tc.name, func(t *testing.T) {
				previous := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = previous })

				var onboardCalls int
				http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.URL.Path, "onboardUser") {
						onboardCalls++
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    req,
					}, nil
				})

				_, errFetch := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-rpc")
				if errFetch == nil || !strings.Contains(errFetch.Error(), "RPC error") {
					t.Fatalf("fetchAntigravityProjectID(%s) error = %v, want RPC error", tc.name, errFetch)
				}
				if onboardCalls != 0 {
					t.Fatalf("onboardUser called %d times after loadCodeAssist RPC error, want 0", onboardCalls)
				}
			})
		}
	})

	t.Run("onboardUser HTTP 200 in-band RPC UNIMPLEMENTED falls back while completed LRO INTERNAL and 403 fail fast", func(t *testing.T) {
		previous := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previous })

		var seenURLs []string
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, req.URL.String())
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":12,"status":"UNIMPLEMENTED","message":"method not supported"}}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":true,"response":{"cloudaicompanionProject":"rpc-fallback-proj"}}`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unexpected")), Request: req}, nil
			}
		})

		projectID, errFetch := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-rpc-unimpl")
		if errFetch != nil || projectID != "rpc-fallback-proj" {
			t.Fatalf("fetchAntigravityProjectID(onboard UNIMPLEMENTED RPC) = (%q, %v), want (rpc-fallback-proj, nil)", projectID, errFetch)
		}
		if len(seenURLs) != 3 {
			t.Fatalf("seenURLs = %v, want 3 calls", seenURLs)
		}

		// Completed LRO error (done=true, error=INTERNAL) must fail fast without firing a duplicate POST.
		seenURLs = nil
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, req.URL.String())
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":true,"error":{"code":13,"status":"INTERNAL","message":"backend failure"}}`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unexpected")), Request: req}, nil
			}
		})
		if _, errInternal := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-rpc-internal"); errInternal == nil || len(seenURLs) != 2 {
			t.Fatalf("completed LRO INTERNAL error = %v, seenURLs=%v, want error without fallback", errInternal, seenURLs)
		}

		// 403 PERMISSION_DENIED in-band RPC error must fail fast without falling back.
		seenURLs = nil
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, req.URL.String())
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"response":{"error":{"code":7,"status":"PERMISSION_DENIED","message":"denied"}}}`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unexpected")), Request: req}, nil
			}
		})
		_, errDenied := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-rpc-403")
		if errDenied == nil || !strings.Contains(errDenied.Error(), "RPC error") {
			t.Fatalf("fetchAntigravityProjectID(onboard 403 RPC) error = %v, want RPC error", errDenied)
		}
		if len(seenURLs) != 2 {
			t.Fatalf("seenURLs = %v, want 2 calls (no fallback on PERMISSION_DENIED)", seenURLs)
		}
	})

	t.Run("LRO GET polling exhaustion errors after max poll attempts without re-POSTing or falling back", func(t *testing.T) {
		previousTransport := http.DefaultTransport
		previousInterval := antigravityOnboardPollInterval
		antigravityOnboardPollInterval = 0
		t.Cleanup(func() {
			http.DefaultTransport = previousTransport
			antigravityOnboardPollInterval = previousInterval
		})

		var dynamicPosts, dynamicGets, defaultPosts int
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case req.Method == http.MethodPost && req.URL.String() == "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				dynamicPosts++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":false,"name":"operations/op-stuck"}`)),
					Request:    req,
				}, nil
			case req.Method == http.MethodGet && req.URL.String() == "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal/operations/op-stuck":
				dynamicGets++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":false,"name":"operations/op-stuck"}`)),
					Request:    req,
				}, nil
			case req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				defaultPosts++
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"done":true}`)), Request: req}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unexpected")), Request: req}, nil
			}
		})

		gotProj, errExhaust := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-exhaust-all")
		if errExhaust == nil || gotProj != "" {
			t.Fatalf("fetchAntigravityProjectID(all exhaust) = (%q, %v), want (empty, non-nil error)", gotProj, errExhaust)
		}
		if !strings.Contains(errExhaust.Error(), "did not complete after 30 poll attempts") {
			t.Fatalf("exhaust error = %v, want 30 poll attempts exhausted message", errExhaust)
		}
		if dynamicPosts != 1 || dynamicGets != antigravityOnboardMaxPollAttempts || defaultPosts != 0 {
			t.Fatalf("counts dynamicPosts=%d dynamicGets=%d defaultPosts=%d, want 1/%d/0", dynamicPosts, dynamicGets, defaultPosts, antigravityOnboardMaxPollAttempts)
		}
	})
}

func TestAntigravityOnboardUserSinglePostAndLROGetPolling(t *testing.T) {
	if antigravityFallbackVersion != "2.39.0" {
		t.Fatalf("antigravityFallbackVersion = %q, want 2.39.0", antigravityFallbackVersion)
	}
	if antigravityOnboardPollInterval != time.Second {
		t.Fatalf("antigravityOnboardPollInterval = %v, want 1s", antigravityOnboardPollInterval)
	}

	t.Run("single POST then GET LRO polling without Content-Type until done", func(t *testing.T) {
		previousTransport := http.DefaultTransport
		previousInterval := antigravityOnboardPollInterval
		antigravityOnboardPollInterval = 0
		t.Cleanup(func() {
			http.DefaultTransport = previousTransport
			antigravityOnboardPollInterval = previousInterval
		})

		var postCount, getCount int
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				postCount++
				raw, _ := io.ReadAll(req.Body)
				if string(raw) != `{"metadata":{"ideType":"ANTIGRAVITY"},"tierId":"free-tier"}` {
					t.Errorf("POST onboardUser body = %s, want exact minimal body", string(raw))
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":false,"name":"v1internal/operations/op-123"}`)),
					Request:    req,
				}, nil
			case req.Method == http.MethodGet && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal/operations/op-123":
				getCount++
				if ct := req.Header.Get("Content-Type"); ct != "" {
					t.Errorf("GET LRO poll unexpectedly set Content-Type=%q", ct)
				}
				if getCount < 3 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"done":false,"name":"operations/op-123"}`)),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":true,"response":{"cloudaicompanionProject":{"id":"lro-proj-99"}}}`)),
					Request:    req,
				}, nil
			default:
				t.Errorf("unexpected %s %s", req.Method, req.URL.String())
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("not found")), Request: req}, nil
			}
		})

		projectID, errOnboard := (&Handler{}).onboardAntigravityUser(context.Background(), "tok-lro", "free-tier")
		if errOnboard != nil || projectID != "lro-proj-99" {
			t.Fatalf("onboardAntigravityUser() = (%q, %v), want (lro-proj-99, nil)", projectID, errOnboard)
		}
		if postCount != 1 || getCount != 3 {
			t.Fatalf("counts post=%d get=%d, want 1/3", postCount, getCount)
		}
	})

	t.Run("incomplete without op.Name returns error without re-POSTing", func(t *testing.T) {
		previousTransport := http.DefaultTransport
		previousInterval := antigravityOnboardPollInterval
		antigravityOnboardPollInterval = 0
		t.Cleanup(func() {
			http.DefaultTransport = previousTransport
			antigravityOnboardPollInterval = previousInterval
		})

		var postCount int
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			postCount++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"done":false}`)),
				Request:    req,
			}, nil
		})

		_, errOnboard := (&Handler{}).onboardAntigravityUser(context.Background(), "tok-noname", "free-tier")
		if errOnboard == nil {
			t.Fatal("expected error when !done and op.Name is empty")
		}
		if postCount != 1 {
			t.Fatalf("postCount = %d, want 1 (never re-POST)", postCount)
		}
	})

	t.Run("rejects unsafe op.Name values (SSRF, traversal, query, fragment, duplicate v1internal)", func(t *testing.T) {
		invalidNames := []string{
			"",
			"https://evil.example/op",
			"operations/op?foo=bar",
			"operations/op#frag",
			"../secrets",
			"operations/../secrets",
			"v1internal/v1internal/operations/op",
			"v1internal/",
			"operations/op%2f..%2fbad",
		}
		for _, raw := range invalidNames {
			if pollURL, errURL := buildAntigravityOnboardLROPollURL("https://daily-cloudcode-pa.googleapis.com", raw); errURL == nil || pollURL != "" {
				t.Fatalf("buildAntigravityOnboardLROPollURL(%q) = (%q, %v), want error", raw, pollURL, errURL)
			}
		}
	})

	t.Run("dynamic fallback only on 404/405/501 and never on 503 or transport failure", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			status       int
			transportErr bool
			wantFallback bool
		}{
			{name: "404_falls_back", status: http.StatusNotFound, wantFallback: true},
			{name: "405_falls_back", status: http.StatusMethodNotAllowed, wantFallback: true},
			{name: "501_falls_back", status: http.StatusNotImplemented, wantFallback: true},
			{name: "503_no_duplicate_post", status: http.StatusServiceUnavailable, wantFallback: false},
			{name: "transport_err_no_duplicate_post", transportErr: true, wantFallback: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				previousTransport := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = previousTransport })

				var dailyPosts int
				http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host == "regional-cloudcode-pa.googleapis.com" {
						if tc.transportErr {
							return nil, io.ErrUnexpectedEOF
						}
						return &http.Response{
							StatusCode: tc.status,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("error")),
							Request:    req,
						}, nil
					}
					dailyPosts++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"done":true,"response":{"cloudaicompanionProject":"daily-fb-proj"}}`)),
						Request:    req,
					}, nil
				})

				proj, errOnboard := (&Handler{}).onboardAntigravityUser(context.Background(), "tok", "free-tier", "https://regional-cloudcode-pa.googleapis.com")
				if tc.wantFallback {
					if errOnboard != nil || proj != "daily-fb-proj" || dailyPosts != 1 {
						t.Fatalf("got (%q, %v) dailyPosts=%d, want fallback success", proj, errOnboard, dailyPosts)
					}
				} else {
					if errOnboard == nil || dailyPosts != 0 {
						t.Fatalf("got (%q, %v) dailyPosts=%d, want error without duplicate POST", proj, errOnboard, dailyPosts)
					}
				}
			})
		}
	})
}

func TestAntigravityLoadCodeAssistTwoPassPaidTierResolution(t *testing.T) {
	t.Run("runs pass 2 with cloudaicompanionProject when pass 1 omits paidTier", func(t *testing.T) {
		previousTransport := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previousTransport })

		var bodies []string
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			bodies = append(bodies, string(raw))
			if len(bodies) == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-p1","currentTier":{"id":"free-tier"}}`)),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-p1","paidTier":{"id":"g1-pro-tier"}}`)),
				Request:    req,
			}, nil
		})

		projectID, paidTier, errFetch := (&Handler{}).fetchAntigravityProjectIDWithTier(context.Background(), "tok-2pass")
		if errFetch != nil || projectID != "proj-p1" || paidTier != "g1-pro-tier" {
			t.Fatalf("fetchAntigravityProjectIDWithTier() = (%q, %q, %v), want (proj-p1, g1-pro-tier, nil)", projectID, paidTier, errFetch)
		}
		if len(bodies) != 2 || !strings.Contains(bodies[1], `"cloudaicompanionProject":"proj-p1"`) {
			t.Fatalf("loadCodeAssist bodies = %v, want pass 2 with cloudaicompanionProject", bodies)
		}
	})

	t.Run("pass 2 explicit 401/403 returns error while transient 503 falls back to pass 1 projectID", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			pass2Code  int
			wantErr    bool
			wantProjID string
		}{
			{name: "pass2_401_errors", pass2Code: http.StatusUnauthorized, wantErr: true},
			{name: "pass2_403_errors", pass2Code: http.StatusForbidden, wantErr: true},
			{name: "pass2_503_falls_back", pass2Code: http.StatusServiceUnavailable, wantErr: false, wantProjID: "proj-p1"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				previousTransport := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = previousTransport })

				call := 0
				http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
					call++
					if call == 1 {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-p1"}`)),
							Request:    req,
						}, nil
					}
					return &http.Response{
						StatusCode: tc.pass2Code,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("pass2 fail")),
						Request:    req,
					}, nil
				})

				proj, tier, errFetch := (&Handler{}).fetchAntigravityProjectIDWithTier(context.Background(), "tok")
				if tc.wantErr {
					if errFetch == nil {
						t.Fatalf("got (%q, %q, nil), want error", proj, tier)
					}
				} else {
					if errFetch != nil || proj != tc.wantProjID || tier != "" {
						t.Fatalf("got (%q, %q, %v), want (%q, empty, nil)", proj, tier, errFetch, tc.wantProjID)
					}
				}
			})
		}
	})

	t.Run("exchangeAntigravityCallback fails without saving credential on pass-2 401/403 and warns+saves on pass-2 503", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			pass2Status int
			wantErr     bool
			wantSaved   int
		}{
			{name: "pass2_401_aborts_login", pass2Status: http.StatusUnauthorized, wantErr: true, wantSaved: 0},
			{name: "pass2_403_aborts_login", pass2Status: http.StatusForbidden, wantErr: true, wantSaved: 0},
			{name: "pass2_503_warns_and_saves", pass2Status: http.StatusServiceUnavailable, wantErr: false, wantSaved: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, cleanup := openManagementLogTestDB(t)
				defer cleanup()

				repo := cluster.NewRepository(db)
				handler := NewHandler(repo, nil, "127.0.0.1", 0)
				previousTransport := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = previousTransport })

				var loadCalls atomic.Int32
				http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case antigravityTokenEndpoint:
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"ag-tok","refresh_token":"ag-ref","expires_in":3600}`)),
							Request:    req,
						}, nil
					case antigravityUserInfoEndpoint:
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"email":"pass2-test@example.com"}`)),
							Request:    req,
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
						if loadCalls.Add(1) == 1 {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     make(http.Header),
								Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-cb-1"}`)),
								Request:    req,
							}, nil
						}
						return &http.Response{
							StatusCode: tc.pass2Status,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED"}}`)),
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

				errExchange := handler.exchangeAntigravityCallback(context.Background(), "auth-code-cb", map[string]any{
					"code_verifier": "verifier-cb-123",
				})
				if tc.wantErr && errExchange == nil {
					t.Fatalf("exchangeAntigravityCallback(%s) = nil, want auth error", tc.name)
				}
				if !tc.wantErr && errExchange != nil {
					t.Fatalf("exchangeAntigravityCallback(%s) error = %v, want nil", tc.name, errExchange)
				}
				saved, errList := repo.ListAuthIndex(context.Background())
				if errList != nil {
					t.Fatalf("ListAuthIndex() error = %v", errList)
				}
				if len(saved) != tc.wantSaved {
					t.Fatalf("persisted credentials = %d, want %d", len(saved), tc.wantSaved)
				}
			})
		}
	})
}
