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

	t.Run("dynamic endpoint failure falls back to fixed default endpoint", func(t *testing.T) {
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
					StatusCode: http.StatusServiceUnavailable,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":503,"message":"unavailable"}}`)),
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

	t.Run("onboardUser HTTP 200 in-band RPC 5xx falls back and 403 fails fast", func(t *testing.T) {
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
					Body:       io.NopCloser(strings.NewReader(`{"done":true,"error":{"code":13,"status":"INTERNAL","message":"backend failure"}}`)),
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

		projectID, errFetch := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-rpc-5xx")
		if errFetch != nil || projectID != "rpc-fallback-proj" {
			t.Fatalf("fetchAntigravityProjectID(onboard 5xx RPC) = (%q, %v), want (rpc-fallback-proj, nil)", projectID, errFetch)
		}
		if len(seenURLs) != 3 {
			t.Fatalf("seenURLs = %v, want 3 calls", seenURLs)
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

	t.Run("5 consecutive done=false polls fall back from dynamic endpoint and error when all endpoints exhaust", func(t *testing.T) {
		previousTransport := http.DefaultTransport
		previousInterval := antigravityOnboardPollInterval
		antigravityOnboardPollInterval = 0
		t.Cleanup(func() {
			http.DefaultTransport = previousTransport
			antigravityOnboardPollInterval = previousInterval
		})

		var dynamicAttempts, defaultAttempts int
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				dynamicAttempts++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":false}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				defaultAttempts++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":true,"response":{"cloudaicompanionProject":"exhaust-fallback-proj"}}`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unexpected")), Request: req}, nil
			}
		})

		projectID, errFetch := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-exhaust-fb")
		if errFetch != nil || projectID != "exhaust-fallback-proj" {
			t.Fatalf("fetchAntigravityProjectID(dynamic exhaust fallback) = (%q, %v), want (exhaust-fallback-proj, nil)", projectID, errFetch)
		}
		if dynamicAttempts != 5 || defaultAttempts != 1 {
			t.Fatalf("attempts dynamic=%d default=%d, want 5/1", dynamicAttempts, defaultAttempts)
		}

		// When all endpoints exhaust 5 done=false polls, return explicit non-nil error.
		dynamicAttempts = 0
		defaultAttempts = 0
		http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`)),
					Request:    req,
				}, nil
			case "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				dynamicAttempts++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":false}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				defaultAttempts++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"done":false}`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unexpected")), Request: req}, nil
			}
		})

		gotProj, errExhaust := (&Handler{}).fetchAntigravityProjectID(context.Background(), "tok-exhaust-all")
		if errExhaust == nil || gotProj != "" {
			t.Fatalf("fetchAntigravityProjectID(all exhaust) = (%q, %v), want (\"\", non-nil error)", gotProj, errExhaust)
		}
		if !strings.Contains(errExhaust.Error(), "did not complete after 5 attempts") {
			t.Fatalf("exhaust error = %v, want attempts exhausted message", errExhaust)
		}
		if dynamicAttempts != 5 || defaultAttempts != 5 {
			t.Fatalf("all-exhaust attempts dynamic=%d default=%d, want 5/5", dynamicAttempts, defaultAttempts)
		}
	})
}
