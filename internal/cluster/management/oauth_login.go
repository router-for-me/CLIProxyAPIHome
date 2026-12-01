package management

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	cpasdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	copilotauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth/codex"
	devinauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/devin"
	kimiauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/kimi"
	metaauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/meta"
	xaiauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const (
	maxOAuthStateLength = 128

	anthropicAuthURL     = "https://claude.ai/oauth/authorize"
	anthropicRedirectURI = "http://localhost:54545/callback"

	codexAuthURL     = "https://auth.openai.com/oauth/authorize"
	codexRedirectURI = "http://localhost:1455/auth/callback"

	antigravityAuthEndpoint                           = "https://accounts.google.com/o/oauth2/v2/auth"
	antigravityTokenEndpoint                          = "https://oauth2.googleapis.com/token"
	antigravityUserInfoEndpoint                       = "https://www.googleapis.com/oauth2/v2/userinfo?alt=json"
	antigravityCallbackPort                           = 51121
	antigravityDailyAPIEndpoint                       = "https://daily-cloudcode-pa.googleapis.com"
	antigravityAPIVersion                             = "v1internal"
	antigravityFallbackVersion                        = "2.36.0"
	antigravityLoadCodeAssistModeFullEligibilityCheck = "FULL_ELIGIBILITY_CHECK"
	antigravityOnboardOperationTimeout                = 30 * time.Second
	antigravityOnboardMaxPollAttempts                 = 30
)

var (
	errInvalidOAuthState           = errors.New("invalid oauth state")
	errUnsupportedProvider         = errors.New("unsupported oauth provider")
	antigravityOnboardPollInterval = 1 * time.Second
)

type pkceCodes struct {
	CodeVerifier  string
	CodeChallenge string
}

type oauthCallbackRequest struct {
	Provider    string `json:"provider"`
	RedirectURL string `json:"redirect_url"`
	Code        string `json:"code"`
	State       string `json:"state"`
	Error       string `json:"error"`
}

// RequestAnthropicToken handles request anthropic token.
func (h *Handler) RequestAnthropicToken(c *gin.Context) {
	// Resolve credential context before calling upstream OAuth services.
	pkce, errPKCE := generatePKCECodes()
	if errPKCE != nil {
		log.Errorf("cluster oauth: failed to generate anthropic PKCE codes: %v", errPKCE)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}
	state, errState := generateOAuthState("cla")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate anthropic state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	authURL := buildAnthropicAuthURL(state, pkce)
	if errRegister := h.registerOAuthSession(c, "anthropic", state, map[string]any{
		"code_verifier":  pkce.CodeVerifier,
		"code_challenge": pkce.CodeChallenge,
	}); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

// RequestCodexToken handles request codex token.
func (h *Handler) RequestCodexToken(c *gin.Context) {
	// Resolve credential context before calling upstream OAuth services.
	pkce, errPKCE := generatePKCECodes()
	if errPKCE != nil {
		log.Errorf("cluster oauth: failed to generate codex PKCE codes: %v", errPKCE)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}
	state, errState := generateOAuthState("cdx")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate codex state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	authURL := buildCodexAuthURL(state, pkce)
	if errRegister := h.registerOAuthSession(c, "codex", state, map[string]any{
		"code_verifier":  pkce.CodeVerifier,
		"code_challenge": pkce.CodeChallenge,
	}); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

// RequestAntigravityToken handles request antigravity token.
func (h *Handler) RequestAntigravityToken(c *gin.Context) {
	pkce, errPKCE := generatePKCECodes()
	if errPKCE != nil {
		log.Errorf("cluster oauth: failed to generate antigravity PKCE codes: %v", errPKCE)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}
	state, errState := generateOAuthState("agv")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate antigravity state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	redirectURI := fmt.Sprintf("http://localhost:%d/oauth-callback", antigravityCallbackPort)
	authURL := buildAntigravityAuthURL(state, redirectURI, pkce)
	if errRegister := h.registerOAuthSession(c, "antigravity", state, map[string]any{
		"redirect_uri":   redirectURI,
		"code_verifier":  pkce.CodeVerifier,
		"code_challenge": pkce.CodeChallenge,
	}); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

// RequestKimiToken handles request kimi token.
func (h *Handler) RequestKimiToken(c *gin.Context) {
	// Resolve credential context before calling upstream OAuth services.
	cfg := h.oauthConfig()
	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()

	state, errState := generateOAuthState("kmi")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate kimi state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	provider, domain := "kimi", kimiauth.KimiDefaultDomain
	if strings.EqualFold(strings.TrimSpace(c.Query("provider")), "kimi-ai") {
		provider, domain = "kimi-ai", kimiauth.KimiAIDomain
	}
	kimiAuth := kimiauth.NewKimiAuth(cfg, domain)
	deviceFlow, errDevice := kimiAuth.StartDeviceFlow(ctx)
	if errDevice != nil {
		log.Errorf("cluster oauth: failed to start kimi device flow: %v", errDevice)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	if errRegister := h.registerOAuthSession(c, provider, state, map[string]any{
		"device_code": deviceFlow.DeviceCode,
		"user_code":   deviceFlow.UserCode,
	}); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}

	go h.waitForKimiAuthorization(state, kimiAuth, deviceFlow)

	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

// RequestXAIToken handles request xAI token.
func (h *Handler) RequestXAIToken(c *gin.Context) {
	// Resolve credential context before calling upstream OAuth services.
	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()

	pkceCodes, errPKCE := xaiauth.GeneratePKCECodes()
	if errPKCE != nil {
		log.Errorf("cluster oauth: failed to generate xai PKCE codes: %v", errPKCE)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}
	state, errState := generateOAuthState("xai")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate xai state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	nonce, errNonce := randomURLSafe(24)
	if errNonce != nil {
		log.Errorf("cluster oauth: failed to generate xai nonce: %v", errNonce)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate nonce parameter"})
		return
	}

	authSvc := xaiauth.NewXAIAuth(h.oauthConfig())
	discovery, errDiscover := authSvc.Discover(ctx)
	if errDiscover != nil {
		log.Errorf("cluster oauth: failed to discover xai OAuth endpoints: %v", errDiscover)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to discover oauth endpoints"})
		return
	}

	redirectURI := fmt.Sprintf("http://%s:%d%s", xaiauth.RedirectHost, xaiauth.CallbackPort, xaiauth.RedirectPath)
	authURL, errAuthURL := xaiauth.BuildAuthorizeURL(xaiauth.AuthorizeURLParams{
		AuthorizationEndpoint: discovery.AuthorizationEndpoint,
		RedirectURI:           redirectURI,
		CodeChallenge:         pkceCodes.CodeChallenge,
		State:                 state,
		Nonce:                 nonce,
	})
	if errAuthURL != nil {
		log.Errorf("cluster oauth: failed to generate xai authorization URL: %v", errAuthURL)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	if errRegister := h.registerOAuthSession(c, "xai", state, map[string]any{
		"code_verifier":          pkceCodes.CodeVerifier,
		"code_challenge":         pkceCodes.CodeChallenge,
		"nonce":                  nonce,
		"redirect_uri":           redirectURI,
		"authorization_endpoint": discovery.AuthorizationEndpoint,
		"token_endpoint":         discovery.TokenEndpoint,
	}); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

// RequestDevinToken handles request Devin token.
func (h *Handler) RequestDevinToken(c *gin.Context) {
	pkceCodes, errPKCE := devinauth.GeneratePKCECodes()
	if errPKCE != nil {
		log.Errorf("cluster oauth: failed to generate devin PKCE codes: %v", errPKCE)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}
	state, errState := generateOAuthState("dvn")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate devin state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	authSvc := devinauth.NewDevinAuthService(h.oauthConfig())
	redirectURI := devinauth.DefaultRedirectURI()
	authURL := authSvc.BuildAuthorizationURL(redirectURI, pkceCodes.CodeChallenge, state)
	if errRegister := h.registerOAuthSession(c, "devin", state, map[string]any{
		"code_verifier":  pkceCodes.CodeVerifier,
		"code_challenge": pkceCodes.CodeChallenge,
		"redirect_uri":   redirectURI,
	}); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

// RequestMetaToken handles request Meta token.
func (h *Handler) RequestMetaToken(c *gin.Context) {
	cfg := h.oauthConfig()
	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()

	state, errState := generateOAuthState("mta")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate meta state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	metaAuth := metaauth.NewMetaAuth(cfg)
	deviceFlow, errDevice := metaAuth.StartDeviceFlow(ctx)
	if errDevice != nil {
		log.Errorf("cluster oauth: failed to start meta device flow: %v", errDevice)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}
	authURL, userCode, errView := deviceFlowAuthView(deviceFlow.VerificationURIComplete, deviceFlow.VerificationURI, deviceFlow.UserCode)
	if errView != nil {
		log.Errorf("cluster oauth: meta device flow missing verification target: %v", errView)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	if errRegister := h.registerOAuthSession(c, "meta", state, map[string]any{
		"device_code": deviceFlow.DeviceCode,
		"user_code":   userCode,
	}); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}

	go h.waitForMetaAuthorization(state, metaAuth, deviceFlow)

	payload := gin.H{"status": "ok", "url": authURL, "state": state}
	if userCode != "" {
		payload["user_code"] = userCode
	}
	c.JSON(http.StatusOK, payload)
}

// RequestCopilotToken starts GitHub device authorization.
func (h *Handler) RequestCopilotToken(c *gin.Context) {
	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()

	state, errState := generateOAuthState("cpl")
	if errState != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errState)
		return
	}
	client := h.oauthHTTPClient()
	device, errDevice := copilotauth.StartDeviceFlow(ctx, client)
	if errDevice != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to generate authorization url"})
		return
	}
	if errRegister := h.registerOAuthSession(c, "copilot", state, nil); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}
	go func() {
		sessionCtx, cancelSession := h.oauthSessionContext(context.Background(), state, cluster.OAuthSessionTTL)
		defer cancelSession()
		auth, errLogin := cpasdkauth.CompleteCopilotDeviceLogin(sessionCtx, client, device)
		if errLogin != nil {
			h.recordOAuthSessionError("copilot", state, "Authentication failed")
			log.Errorf("cluster oauth: copilot authorization failed: %v", errLogin)
			return
		}
		storeCtx, cancelStore := context.WithTimeout(sessionCtx, 30*time.Second)
		defer cancelStore()
		if errStore := h.storeOAuthMetadataWithContext(storeCtx, auth.Metadata, auth.FileName); errStore != nil {
			h.recordOAuthSessionError("copilot", state, "Failed to save authentication tokens")
			log.Errorf("cluster oauth: store copilot token failed: %v", errStore)
		}
	}()
	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": device.VerificationURI, "user_code": device.UserCode, "state": state})
}

// GetAuthStatus returns an auth status.
func (h *Handler) GetAuthStatus(c *gin.Context) {
	// Validate request inputs before mutating persisted state.
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if errState := validateOAuthState(state); errState != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}

	ctx, cancel := h.requestContext(c)
	defer cancel()
	session, errSession := h.repo.GetOAuthSession(ctx, state)
	if errSession != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errSession)
		return
	}
	if session == nil {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if strings.EqualFold(session.Status, "complete") {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if strings.EqualFold(session.Status, "error") {
		errMsg := strings.TrimSpace(session.Error)
		if errMsg == "" {
			errMsg = "Authentication failed"
		}
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": errMsg})
		return
	}
	data, errData := cluster.OAuthSessionData(session)
	if errData != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errData)
		return
	}
	if h.respondPluginAuthStatus(c, ctx, session, data) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "wait"})
}

// handleOAuthCallback handles an o auth callback.
func (h *Handler) handleOAuthCallback(c *gin.Context) {
	// Resolve credential context before calling upstream OAuth services.
	var req oauthCallbackRequest
	if c.Request.Method == http.MethodGet {
		req.State = c.Query("state")
		req.Code = c.Query("code")
		req.Error = c.Query("error")
		if req.Error == "" {
			req.Error = c.Query("error_description")
		}
		req.Provider = c.Query("provider")
	} else if errBind := c.ShouldBindJSON(&req); errBind != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid body"})
		return
	}

	state := strings.TrimSpace(req.State)
	code := strings.TrimSpace(req.Code)
	errorMessage := strings.TrimSpace(req.Error)
	if rawRedirect := strings.TrimSpace(req.RedirectURL); rawRedirect != "" {
		parsedURL, errParse := url.Parse(rawRedirect)
		if errParse != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid redirect_url"})
			return
		}
		query := parsedURL.Query()
		if state == "" {
			state = strings.TrimSpace(query.Get("state"))
		}
		if code == "" {
			code = strings.TrimSpace(query.Get("code"))
		}
		if errorMessage == "" {
			errorMessage = strings.TrimSpace(query.Get("error"))
			if errorMessage == "" {
				errorMessage = strings.TrimSpace(query.Get("error_description"))
			}
		}
	}

	if state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "state is required"})
		return
	}
	if errState := validateOAuthState(state); errState != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}
	if code == "" && errorMessage == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "code or error is required"})
		return
	}

	ctx, cancel := h.requestContext(c)
	defer cancel()
	session, errSession := h.repo.GetOAuthSession(ctx, state)
	if errSession != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errSession)
		return
	}
	if session == nil {
		c.JSON(http.StatusNotFound, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if strings.TrimSpace(session.Status) != "" {
		c.JSON(http.StatusConflict, gin.H{"status": "error", "error": "oauth flow is not pending"})
		return
	}
	data, errData := cluster.OAuthSessionData(session)
	if errData != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errData)
		return
	}

	providerInput := strings.TrimSpace(req.Provider)
	if providerInput == "" {
		providerInput = strings.TrimSpace(session.Provider)
	}
	isPlugin := oauthSessionIsPlugin(data)
	var provider string
	var errProvider error
	if isPlugin {
		provider, errProvider = normalizePluginOAuthProvider(providerInput)
	} else {
		provider, errProvider = normalizeOAuthProvider(providerInput)
	}
	if errProvider != nil || (!isPlugin && (provider == "kimi" || provider == "kimi-ai" || provider == "meta" || provider == "copilot")) {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "unsupported provider"})
		return
	}
	if !strings.EqualFold(session.Provider, provider) {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "provider does not match state"})
		return
	}

	if errorMessage != "" {
		if errMerge := h.repo.MergeOAuthSessionData(ctx, state, map[string]any{
			"callback_received_at": time.Now().UTC().Format(time.RFC3339),
			"callback_error":       errorMessage,
		}); errMerge != nil {
			respondOAuthSessionMergeError(c, errMerge)
			return
		}
		if errSet := h.repo.SetOAuthSessionError(ctx, state, "Authentication failed"); errSet != nil {
			respondError(c, http.StatusInternalServerError, "oauth_session_failed", errSet)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}

	if isPlugin {
		if errMerge := h.repo.MergeOAuthSessionData(ctx, state, pluginOAuthCallbackSessionData(code, provider)); errMerge != nil {
			respondOAuthSessionMergeError(c, errMerge)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}

	if errMerge := h.repo.MergeOAuthSessionData(ctx, state, map[string]any{
		"callback_received_at": time.Now().UTC().Format(time.RFC3339),
	}); errMerge != nil {
		respondOAuthSessionMergeError(c, errMerge)
		return
	}

	go h.processOAuthCallback(provider, state, code)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func respondOAuthSessionMergeError(c *gin.Context, errMerge error) {
	if errors.Is(errMerge, cluster.ErrOAuthSessionNotPending) {
		c.JSON(http.StatusConflict, gin.H{"status": "error", "error": "oauth flow is not pending"})
		return
	}
	respondError(c, http.StatusInternalServerError, "oauth_session_failed", errMerge)
}

// processOAuthCallback handles a process o auth callback.
func (h *Handler) processOAuthCallback(provider, state, code string) {
	// Resolve credential context before calling upstream OAuth services.
	ctx, cancel := h.oauthSessionContext(context.Background(), state, 5*time.Minute)
	defer cancel()

	session, errSession := h.repo.GetOAuthSession(ctx, state)
	if errSession != nil {
		log.Errorf("cluster oauth: load session failed: %v", errSession)
		return
	}
	if session == nil || session.Status != "" || ctx.Err() != nil {
		return
	}
	data, errData := cluster.OAuthSessionData(session)
	if errData != nil {
		_ = h.repo.SetOAuthSessionError(ctx, state, "Authentication failed")
		log.Errorf("cluster oauth: decode session data failed: %v", errData)
		return
	}

	var errProcess error
	switch provider {
	case "anthropic":
		errProcess = h.exchangeAnthropicCallback(ctx, state, code, data)
	case "codex":
		errProcess = h.exchangeCodexCallback(ctx, code, data)
	case "antigravity":
		errProcess = h.exchangeAntigravityCallback(ctx, code, data)
	case "xai":
		errProcess = h.exchangeXAICallback(ctx, code, data)
	case "devin":
		errProcess = h.exchangeDevinCallback(ctx, code, data)
	default:
		errProcess = fmt.Errorf("unsupported provider: %s", provider)
	}
	if errProcess != nil {
		_ = h.repo.SetOAuthSessionError(ctx, state, authStatusMessage(provider, errProcess))
		log.Errorf("cluster oauth: %s callback failed: %v", provider, errProcess)
		return
	}
}

// waitForKimiAuthorization returns a wait for kimi authorization.
func (h *Handler) waitForKimiAuthorization(state string, kimiAuth *kimiauth.KimiAuth, deviceFlow *kimiauth.DeviceCodeResponse) {
	// Validate request inputs before mutating persisted state.
	ctx, cancel := h.oauthSessionContext(context.Background(), state, 16*time.Minute)
	defer cancel()

	authBundle, errWait := kimiAuth.WaitForAuthorization(ctx, deviceFlow)
	if errWait != nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Authentication failed")
		log.Errorf("cluster oauth: kimi authorization failed: %v", errWait)
		return
	}
	if authBundle == nil || authBundle.TokenData == nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Authentication failed")
		return
	}

	tokenData := authBundle.TokenData
	provider := "kimi"
	if authBundle.Domain == kimiauth.KimiAIDomain {
		provider = "kimi-ai"
	}
	metadata := map[string]any{
		"type":          provider,
		"domain":        authBundle.Domain,
		"base_url":      kimiauth.ResolveKimiAPIBaseURL(authBundle.Domain),
		"access_token":  tokenData.AccessToken,
		"refresh_token": tokenData.RefreshToken,
		"token_type":    tokenData.TokenType,
		"scope":         tokenData.Scope,
		"timestamp":     time.Now().UnixMilli(),
	}
	if tokenData.ExpiresAt > 0 {
		metadata["expired"] = time.Unix(tokenData.ExpiresAt, 0).UTC().Format(time.RFC3339)
	}
	if deviceID := strings.TrimSpace(authBundle.DeviceID); deviceID != "" {
		metadata["device_id"] = deviceID
	}

	storeCtx, cancelStore := context.WithTimeout(ctx, 30*time.Second)
	defer cancelStore()
	fileName := fmt.Sprintf("%s-%d.json", provider, time.Now().UnixMilli())
	if errStore := h.storeOAuthMetadataWithContext(storeCtx, metadata, fileName); errStore != nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Failed to save authentication tokens")
		log.Errorf("cluster oauth: store kimi token failed: %v", errStore)
		return
	}
}

// waitForMetaAuthorization waits for Meta device-flow authorization to complete.
func (h *Handler) waitForMetaAuthorization(state string, metaAuth *metaauth.MetaAuth, deviceFlow *metaauth.DeviceCodeResponse) {
	ctx, cancel := h.oauthSessionContext(context.Background(), state, 16*time.Minute)
	defer cancel()

	authBundle, errWait := metaAuth.WaitForAuthorization(ctx, deviceFlow)
	if errWait != nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Authentication failed")
		log.Errorf("cluster oauth: meta authorization failed: %v", errWait)
		return
	}
	if authBundle == nil || authBundle.TokenData == nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Authentication failed")
		return
	}

	tokenStorage := metaAuth.CreateTokenStorage(authBundle)
	if tokenStorage == nil || strings.TrimSpace(tokenStorage.AccessToken) == "" {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Authentication failed")
		return
	}

	storeCtx, cancelStore := context.WithTimeout(ctx, 30*time.Second)
	defer cancelStore()
	fileName := metaauth.CredentialFileName(tokenStorage.Email, tokenStorage.DCAToken)
	if errStore := h.storeOAuthMetadataWithContext(storeCtx, metaauth.BuildOAuthMetadata(tokenStorage), fileName); errStore != nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Failed to save authentication tokens")
		log.Errorf("cluster oauth: store meta token failed: %v", errStore)
		return
	}
}

// registerOAuthSession handles a register o auth session.
func (h *Handler) registerOAuthSession(c *gin.Context, provider, state string, data map[string]any) error {
	ctx, cancel := h.requestContext(c)
	defer cancel()
	record, errRecord := cluster.NewOAuthSessionRecord(provider, state, data, time.Now().UTC())
	if errRecord != nil {
		return errRecord
	}
	return h.repo.UpsertOAuthSession(ctx, record)
}

// exchangeAnthropicCallback handles an exchange anthropic callback.
func (h *Handler) exchangeAnthropicCallback(ctx context.Context, state, code string, data map[string]any) error {
	// Validate request inputs before mutating persisted state.
	pkce := pkceCodes{
		CodeVerifier:  stringFromAny(data["code_verifier"]),
		CodeChallenge: stringFromAny(data["code_challenge"]),
	}
	if pkce.CodeVerifier == "" {
		return fmt.Errorf("missing PKCE verifier")
	}

	reqBody := map[string]any{
		"code":          strings.Split(strings.TrimSpace(code), "#")[0],
		"state":         state,
		"grant_type":    "authorization_code",
		"client_id":     claude.ClientID,
		"redirect_uri":  anthropicRedirectURI,
		"code_verifier": pkce.CodeVerifier,
	}
	if parts := strings.Split(strings.TrimSpace(code), "#"); len(parts) > 1 && strings.TrimSpace(parts[1]) != "" {
		reqBody["state"] = strings.TrimSpace(parts[1])
	}

	rawBody, errMarshal := json.Marshal(reqBody)
	if errMarshal != nil {
		return errMarshal
	}
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, claude.TokenURL, bytes.NewReader(rawBody))
	if errRequest != nil {
		return errRequest
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	client := claude.NewAnthropicHttpClient(&h.oauthConfig().SDKConfig)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("anthropic oauth: response body close error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return errRead
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token exchange failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Account      struct {
			EmailAddress string `json:"email_address"`
		} `json:"account"`
	}
	if errUnmarshal := json.Unmarshal(body, &tokenResp); errUnmarshal != nil {
		return errUnmarshal
	}
	now := time.Now()
	metadata := map[string]any{
		"type":          "claude",
		"access_token":  tokenResp.AccessToken,
		"refresh_token": tokenResp.RefreshToken,
		"last_refresh":  now.Format(time.RFC3339),
		"email":         tokenResp.Account.EmailAddress,
		"expired":       now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}
	return h.storeOAuthMetadataWithContext(ctx, metadata, claudeCredentialFileName(tokenResp.Account.EmailAddress))
}

// exchangeCodexCallback handles an exchange codex callback.
func (h *Handler) exchangeCodexCallback(ctx context.Context, code string, data map[string]any) error {
	// Validate request inputs before mutating persisted state.
	pkce := pkceCodes{
		CodeVerifier:  stringFromAny(data["code_verifier"]),
		CodeChallenge: stringFromAny(data["code_challenge"]),
	}
	if pkce.CodeVerifier == "" {
		return fmt.Errorf("missing PKCE verifier")
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", codex.ClientID)
	form.Set("code", strings.TrimSpace(code))
	form.Set("redirect_uri", codexRedirectURI)
	form.Set("code_verifier", pkce.CodeVerifier)

	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, codex.TokenURL, strings.NewReader(form.Encode()))
	if errRequest != nil {
		return errRequest
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, errDo := h.oauthHTTPClient().Do(req)
	if errDo != nil {
		return errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("codex oauth: response body close error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return errRead
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token exchange failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if errUnmarshal := json.Unmarshal(body, &tokenResp); errUnmarshal != nil {
		return errUnmarshal
	}

	accountID := ""
	email := ""
	planType := ""
	hashAccountID := ""
	if claims, errParse := codex.ParseJWTToken(tokenResp.IDToken); errParse == nil && claims != nil {
		accountID = claims.GetAccountID()
		email = claims.GetUserEmail()
		planType = strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType)
		if accountID != "" {
			digest := sha256.Sum256([]byte(accountID))
			hashAccountID = hex.EncodeToString(digest[:])[:8]
		}
	}

	now := time.Now()
	metadata := map[string]any{
		"type":          "codex",
		"id_token":      tokenResp.IDToken,
		"access_token":  tokenResp.AccessToken,
		"refresh_token": tokenResp.RefreshToken,
		"account_id":    accountID,
		"last_refresh":  now.Format(time.RFC3339),
		"email":         email,
		"expired":       now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}
	return h.storeOAuthMetadataWithContext(ctx, metadata, codexCredentialFileName(email, planType, hashAccountID, true))
}

// exchangeAntigravityCallback handles an exchange antigravity callback.
func (h *Handler) exchangeAntigravityCallback(ctx context.Context, code string, data map[string]any) error {
	// Validate request inputs before mutating persisted state.
	redirectURI := stringFromAny(data["redirect_uri"])
	if redirectURI == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", antigravityCallbackPort)
	}

	form := url.Values{}
	form.Set("code", strings.TrimSpace(code))
	form.Set("client_id", antigravity.ClientID)
	form.Set("client_secret", antigravity.ClientSecret)
	form.Set("redirect_uri", redirectURI)
	form.Set("grant_type", "authorization_code")
	if codeVerifier := stringFromAny(data["code_verifier"]); codeVerifier != "" {
		form.Set("code_verifier", codeVerifier)
	}

	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, antigravityTokenEndpoint, strings.NewReader(form.Encode()))
	if errRequest != nil {
		return errRequest
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	httpClient, cleanup := h.oauthAntigravityHTTPClient()
	defer cleanup()
	resp, errDo := httpClient.Do(req)
	if errDo != nil {
		return errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity oauth: response body close error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return errRead
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("token exchange failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		TokenType    string `json:"token_type"`
	}
	if errUnmarshal := json.Unmarshal(body, &tokenResp); errUnmarshal != nil {
		return errUnmarshal
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return fmt.Errorf("token exchange returned empty access token")
	}

	email, errEmail := h.fetchAntigravityEmail(ctx, tokenResp.AccessToken)
	if errEmail != nil {
		return errEmail
	}
	projectID := ""
	paidTier := ""
	if fetchedProjectID, fetchedPaidTier, errProject := h.fetchAntigravityProjectIDWithTier(ctx, tokenResp.AccessToken); errProject != nil {
		var authErr *antigravityLoadCodeAssistAuthError
		if errors.As(errProject, &authErr) {
			return errProject
		}
		log.Warnf("cluster oauth: failed to fetch antigravity project ID: %v", errProject)
	} else {
		projectID = strings.TrimSpace(fetchedProjectID)
		paidTier = strings.TrimSpace(fetchedPaidTier)
	}
	now := time.Now()
	metadata := map[string]any{
		"type":          "antigravity",
		"access_token":  tokenResp.AccessToken,
		"refresh_token": tokenResp.RefreshToken,
		"expires_in":    tokenResp.ExpiresIn,
		"timestamp":     now.UnixMilli(),
		"expired":       now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
		"email":         email,
	}
	if projectID != "" {
		metadata["project_id"] = projectID
	}
	if paidTier != "" {
		metadata["paid_tier"] = paidTier
	}
	return h.storeOAuthMetadataWithContext(ctx, metadata, antigravityCredentialFileName(email))
}

// exchangeXAICallback handles an exchange xAI callback.
func (h *Handler) exchangeXAICallback(ctx context.Context, code string, data map[string]any) error {
	// Validate request inputs before mutating persisted state.
	pkce := &xaiauth.PKCECodes{
		CodeVerifier:  stringFromAny(data["code_verifier"]),
		CodeChallenge: stringFromAny(data["code_challenge"]),
	}
	if pkce.CodeVerifier == "" {
		return fmt.Errorf("missing PKCE verifier")
	}
	redirectURI := stringFromAny(data["redirect_uri"])
	if redirectURI == "" {
		redirectURI = fmt.Sprintf("http://%s:%d%s", xaiauth.RedirectHost, xaiauth.CallbackPort, xaiauth.RedirectPath)
	}
	tokenEndpoint := stringFromAny(data["token_endpoint"])

	authSvc := xaiauth.NewXAIAuth(h.oauthConfig())
	bundle, errExchange := authSvc.ExchangeCodeForTokens(ctx, strings.TrimSpace(code), redirectURI, pkce, tokenEndpoint)
	if errExchange != nil {
		return errExchange
	}
	if bundle == nil || strings.TrimSpace(bundle.TokenData.AccessToken) == "" {
		return fmt.Errorf("token exchange returned empty access token")
	}

	tokenData := bundle.TokenData
	metadata := map[string]any{
		"type":           "xai",
		"access_token":   tokenData.AccessToken,
		"refresh_token":  tokenData.RefreshToken,
		"id_token":       tokenData.IDToken,
		"token_type":     tokenData.TokenType,
		"expires_in":     tokenData.ExpiresIn,
		"expired":        tokenData.Expire,
		"last_refresh":   bundle.LastRefresh,
		"base_url":       firstNonEmptyString(bundle.BaseURL, xaiauth.DefaultAPIBaseURL),
		"redirect_uri":   bundle.RedirectURI,
		"token_endpoint": bundle.TokenEndpoint,
		"auth_kind":      "oauth",
	}
	if tokenData.Email != "" {
		metadata["email"] = tokenData.Email
	}
	if tokenData.Subject != "" {
		metadata["sub"] = tokenData.Subject
	}
	return h.storeOAuthMetadataWithContext(ctx, metadata, xaiauth.CredentialFileName(tokenData.Email, tokenData.Subject))
}

// exchangeDevinCallback handles a Devin OAuth callback.
func (h *Handler) exchangeDevinCallback(ctx context.Context, code string, data map[string]any) error {
	codeVerifier := stringFromAny(data["code_verifier"])
	if codeVerifier == "" {
		return fmt.Errorf("missing PKCE verifier")
	}
	authSvc := devinauth.NewDevinAuthService(h.oauthConfig())
	token, errExchange := authSvc.ExchangeCodeForToken(ctx, strings.TrimSpace(code), codeVerifier)
	if errExchange != nil {
		return errExchange
	}
	sessionToken := devinauth.FormatSessionToken(token)
	if sessionToken == "" {
		return fmt.Errorf("token exchange returned empty session token")
	}
	userName, userID, orgID, errSelf := authSvc.FetchSelfProfile(ctx, sessionToken)
	if errSelf != nil {
		log.Warnf("cluster oauth: failed to fetch devin user profile: %v", errSelf)
	}
	return h.storeOAuthMetadataWithContext(ctx, devinauth.BuildOAuthMetadata(sessionToken, userName, userID, orgID), devinauth.CredentialFileName(userName, userID))
}

// storeOAuthMetadataWithContext stores an o auth metadata with context.
func (h *Handler) storeOAuthMetadataWithContext(ctx context.Context, metadata map[string]any, originalFilename string) error {
	raw, errMarshal := json.MarshalIndent(metadata, "", "  ")
	if errMarshal != nil {
		return errMarshal
	}
	raw = append(raw, '\n')
	_, errStore := h.storeOAuthPayloadWithContext(ctx, raw, originalFilename)
	return errStore
}

// buildAnthropicAuthURL builds an anthropic auth url.
func buildAnthropicAuthURL(state string, pkce *pkceCodes) string {
	params := url.Values{
		"code":                  {"true"},
		"client_id":             {claude.ClientID},
		"response_type":         {"code"},
		"redirect_uri":          {anthropicRedirectURI},
		"scope":                 {"user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload"},
		"code_challenge":        {pkce.CodeChallenge},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}
	return anthropicAuthURL + "?" + params.Encode()
}

// buildCodexAuthURL builds a codex auth url.
func buildCodexAuthURL(state string, pkce *pkceCodes) string {
	params := url.Values{
		"client_id":                  {codex.ClientID},
		"response_type":              {"code"},
		"redirect_uri":               {codexRedirectURI},
		"scope":                      {"openid email profile offline_access"},
		"state":                      {state},
		"code_challenge":             {pkce.CodeChallenge},
		"code_challenge_method":      {"S256"},
		"prompt":                     {"login"},
		"id_token_add_organizations": {"true"},
		"codex_cli_simplified_flow":  {"true"},
	}
	return codexAuthURL + "?" + params.Encode()
}

// buildAntigravityAuthURL builds an antigravity auth url.
func buildAntigravityAuthURL(state, redirectURI string, pkce *pkceCodes) string {
	params := url.Values{}
	params.Set("access_type", "offline")
	params.Set("client_id", antigravity.ClientID)
	params.Set("prompt", "consent")
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", strings.Join(antigravity.Scopes, " "))
	params.Set("state", state)
	if pkce != nil && strings.TrimSpace(pkce.CodeChallenge) != "" {
		params.Set("code_challenge", pkce.CodeChallenge)
		params.Set("code_challenge_method", "S256")
	}
	return antigravityAuthEndpoint + "?" + params.Encode()
}

// geminiProjectIDFromMap derives gemini project id from map.
func geminiProjectIDFromMap(values map[string]any) string {
	if values == nil {
		return ""
	}
	switch projectValue := values["cloudaicompanionProject"].(type) {
	case string:
		return strings.TrimSpace(projectValue)
	case map[string]any:
		return stringFromAny(projectValue["id"])
	default:
		return ""
	}
}

// fetchAntigravityEmail fetches an antigravity email.
func (h *Handler) fetchAntigravityEmail(ctx context.Context, accessToken string) (string, error) {
	// Validate request inputs before mutating persisted state.
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, antigravityUserInfoEndpoint, nil)
	if errRequest != nil {
		return "", errRequest
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	req.Header.Set("User-Agent", home.AntigravityRequestUserAgent(""))
	httpClient, cleanup := h.oauthAntigravityHTTPClient()
	defer cleanup()
	resp, errDo := httpClient.Do(req)
	if errDo != nil {
		return "", errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity userinfo: response body close error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return "", errRead
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("userinfo request failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	email := strings.TrimSpace(gjson.GetBytes(body, "email").String())
	if email == "" {
		return "", fmt.Errorf("userinfo response missing email")
	}
	return email, nil
}

// validateAntigravityDynamicEndpointURL validates and normalizes a dynamic
// Google API endpoint URL returned by Antigravity loadCodeAssist responses.
func validateAntigravityDynamicEndpointURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n?#") {
		return "", false
	}
	trimmed = strings.TrimRight(trimmed, "/")
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return "", false
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", false
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return "", false
	}
	if parsed.Path != "" || parsed.RawPath != "" || parsed.Opaque != "" {
		return "", false
	}
	if parsed.Host == "" {
		return "", false
	}
	if strings.Contains(parsed.Host, ":") {
		splitHost, port, errSplit := net.SplitHostPort(parsed.Host)
		if errSplit != nil || splitHost == "" || port != "443" {
			return "", false
		}
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return "", false
	}
	if _, errIP := netip.ParseAddr(host); errIP == nil {
		return "", false
	}
	if !isValidTrustedGoogleAPIsHost(host) {
		return "", false
	}
	return "https://" + host, true
}

func isValidTrustedGoogleAPIsHost(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	if host != "googleapis.com" && !strings.HasSuffix(host, ".googleapis.com") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			isLower := ch >= 'a' && ch <= 'z'
			isDigit := ch >= '0' && ch <= '9'
			if !isLower && !isDigit && ch != '-' {
				return false
			}
		}
	}
	return true
}

func antigravityOnboardingBaseURLs(dynamicEndpoint string) []string {
	if normalized, ok := validateAntigravityDynamicEndpointURL(dynamicEndpoint); ok && normalized != antigravityDailyAPIEndpoint {
		return []string{normalized, antigravityDailyAPIEndpoint}
	}
	return []string{antigravityDailyAPIEndpoint}
}

// antigravityNoRedirectHTTPClient returns a shallow copy of client with automatic
// HTTP redirect following disabled so shared clients are never mutated.
func antigravityNoRedirectHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &copied
}

type antigravityLoadCodeAssistAuthError struct {
	statusCode int
	err        error
}

func (e *antigravityLoadCodeAssistAuthError) Error() string {
	if e == nil || e.err == nil {
		return "antigravity loadCodeAssist auth error"
	}
	return e.err.Error()
}

func (e *antigravityLoadCodeAssistAuthError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

type antigravityOAuthRPCError struct {
	code    int
	status  string
	message string
}

func (e antigravityOAuthRPCError) summary() string {
	parts := make([]string, 0, 3)
	if e.code != 0 {
		parts = append(parts, fmt.Sprintf("code=%d", e.code))
	}
	if e.status != "" {
		parts = append(parts, "status="+e.status)
	}
	if e.message != "" {
		msg := e.message
		if len(msg) > 200 {
			msg = msg[:200]
		}
		parts = append(parts, msg)
	}
	if len(parts) == 0 {
		return "unknown RPC error"
	}
	return strings.Join(parts, ": ")
}

func parseAntigravityOAuthGoogleRPCError(body []byte) (antigravityOAuthRPCError, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return antigravityOAuthRPCError{}, false
	}
	top := ojson.ParseBytes(trimmed)
	var errNode ojson.Result
	switch {
	case top.IsObject():
		errNode = top.Get("error")
		if !errNode.Exists() || errNode.Type == ojson.Null {
			errNode = top.Get("response.error")
		}
	case top.IsArray():
		for _, elem := range top.Array() {
			if !elem.IsObject() {
				continue
			}
			candidate := elem.Get("error")
			if !candidate.Exists() || candidate.Type == ojson.Null {
				candidate = elem.Get("response.error")
			}
			if candidate.Exists() && candidate.Type != ojson.Null {
				errNode = candidate
				break
			}
		}
	default:
		return antigravityOAuthRPCError{}, false
	}
	if !errNode.Exists() || errNode.Type == ojson.Null {
		return antigravityOAuthRPCError{}, false
	}
	if errNode.Type == ojson.String {
		errStr := strings.TrimSpace(errNode.Str)
		if errStr == "" {
			return antigravityOAuthRPCError{}, false
		}
		return antigravityOAuthRPCError{status: errStr, message: errStr}, true
	}
	if !errNode.IsObject() {
		return antigravityOAuthRPCError{}, false
	}
	var out antigravityOAuthRPCError
	if codeNode := errNode.Get("code"); codeNode.Exists() && codeNode.Type != ojson.Null {
		rawCode := ""
		switch codeNode.Type {
		case ojson.Number:
			rawCode = strings.TrimSpace(codeNode.Raw)
		case ojson.String:
			rawCode = strings.TrimSpace(codeNode.Str)
		}
		if parsedCode, errParse := strconv.ParseInt(rawCode, 10, 64); errParse == nil && parsedCode >= 0 && parsedCode <= math.MaxInt {
			out.code = int(parsedCode)
		}
	}
	out.status = strings.TrimSpace(errNode.Get("status").String())
	out.message = strings.TrimSpace(errNode.Get("message").String())
	details := errNode.Get("details")
	hasDetails := details.Exists() && details.IsArray() && len(details.Array()) > 0
	if out.code == 0 && out.status == "" && out.message == "" && !hasDetails {
		return antigravityOAuthRPCError{}, false
	}
	return out, true
}

func antigravityOAuthRPCErrorHTTPCode(rpcCode int, rpcStatus string) int {
	if rpcCode >= http.StatusBadRequest && rpcCode <= 599 {
		return rpcCode
	}
	switch rpcCode {
	case 1:
		return 499
	case 2:
		return http.StatusInternalServerError
	case 3:
		return http.StatusBadRequest
	case 4:
		return http.StatusGatewayTimeout
	case 5:
		return http.StatusNotFound
	case 6:
		return http.StatusConflict
	case 7:
		return http.StatusForbidden
	case 8:
		return http.StatusTooManyRequests
	case 9:
		return http.StatusBadRequest
	case 10:
		return http.StatusConflict
	case 11:
		return http.StatusBadRequest
	case 12:
		return http.StatusNotImplemented
	case 13:
		return http.StatusInternalServerError
	case 14:
		return http.StatusServiceUnavailable
	case 15:
		return http.StatusInternalServerError
	case 16:
		return http.StatusUnauthorized
	}
	switch strings.ToUpper(strings.TrimSpace(rpcStatus)) {
	case "CANCELLED":
		return 499
	case "UNKNOWN":
		return http.StatusInternalServerError
	case "INVALID_ARGUMENT":
		return http.StatusBadRequest
	case "DEADLINE_EXCEEDED":
		return http.StatusGatewayTimeout
	case "NOT_FOUND":
		return http.StatusNotFound
	case "ALREADY_EXISTS":
		return http.StatusConflict
	case "PERMISSION_DENIED":
		return http.StatusForbidden
	case "RESOURCE_EXHAUSTED":
		return http.StatusTooManyRequests
	case "FAILED_PRECONDITION":
		return http.StatusBadRequest
	case "ABORTED":
		return http.StatusConflict
	case "OUT_OF_RANGE":
		return http.StatusBadRequest
	case "UNIMPLEMENTED":
		return http.StatusNotImplemented
	case "INTERNAL":
		return http.StatusInternalServerError
	case "UNAVAILABLE":
		return http.StatusServiceUnavailable
	case "DATA_LOSS":
		return http.StatusInternalServerError
	case "UNAUTHENTICATED":
		return http.StatusUnauthorized
	default:
		return http.StatusBadGateway
	}
}

// loadAntigravityCodeAssist calls the fixed loadCodeAssist endpoint with
// FULL_ELIGIBILITY_CHECK and returns the decoded response plus any validated
// per-flow dynamic endpointUrl.
func (h *Handler) loadAntigravityCodeAssist(ctx context.Context, accessToken string) (map[string]any, string, error) {
	loadResp, dynamicEndpoint, _, errLoad := h.loadAntigravityCodeAssistWithProject(ctx, accessToken, "")
	return loadResp, dynamicEndpoint, errLoad
}

func (h *Handler) loadAntigravityCodeAssistWithProject(ctx context.Context, accessToken, cloudaicompanionProject string) (map[string]any, string, int, error) {
	userAgent := home.AntigravityRequestUserAgent("")
	doc := ojson.NewDocString("{}")
	_ = doc.Set("metadata.ideType", "ANTIGRAVITY")
	_ = doc.Set("mode", antigravityLoadCodeAssistModeFullEligibilityCheck)
	if trimmedProject := strings.TrimSpace(cloudaicompanionProject); trimmedProject != "" {
		_ = doc.Set("cloudaicompanionProject", trimmedProject)
	}
	// Always query the fixed endpoint so a broken dynamic endpoint never wedges future discoveries.
	endpointURL := fmt.Sprintf("%s/%s:loadCodeAssist", antigravityDailyAPIEndpoint, antigravityAPIVersion)
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, strings.NewReader(doc.String()))
	if errRequest != nil {
		return nil, "", 0, fmt.Errorf("create request: %w", errRequest)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)

	httpClient, cleanup := h.oauthAntigravityHTTPClient()
	defer cleanup()
	resp, errDo := antigravityNoRedirectHTTPClient(httpClient).Do(req)
	if errDo != nil {
		return nil, "", 0, fmt.Errorf("execute request: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity loadCodeAssist: response body close error: %v", errClose)
		}
	}()
	bodyBytes, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return nil, "", resp.StatusCode, fmt.Errorf("read response: %w", errRead)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, "", resp.StatusCode, fmt.Errorf("request failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}
	if rpcErr, hasRPC := parseAntigravityOAuthGoogleRPCError(bodyBytes); hasRPC {
		mappedStatus := antigravityOAuthRPCErrorHTTPCode(rpcErr.code, rpcErr.status)
		return nil, "", mappedStatus, fmt.Errorf("antigravity loadCodeAssist RPC error: %s", rpcErr.summary())
	}
	var loadResp map[string]any
	if errDecode := json.Unmarshal(bodyBytes, &loadResp); errDecode != nil {
		return nil, "", resp.StatusCode, fmt.Errorf("decode response: %w", errDecode)
	}
	dynamicEndpoint := ""
	for _, key := range []string{"endpointUrl", "endpoint_url"} {
		if rawEndpoint, okEP := loadResp[key].(string); okEP {
			if normalized, okValid := validateAntigravityDynamicEndpointURL(rawEndpoint); okValid {
				dynamicEndpoint = normalized
				break
			}
		}
	}
	return loadResp, dynamicEndpoint, resp.StatusCode, nil
}

func extractAntigravityPaidTierIDFromMap(loadResp map[string]any) string {
	if loadResp == nil {
		return ""
	}
	for _, key := range []string{"paidTier", "paid_tier"} {
		if tierMap, okTier := loadResp[key].(map[string]any); okTier {
			if id, okID := tierMap["id"].(string); okID {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

// fetchAntigravityProjectID fetches an antigravity project id.
func (h *Handler) fetchAntigravityProjectID(ctx context.Context, accessToken string) (string, error) {
	projectID, _, errFetch := h.fetchAntigravityProjectIDWithTier(ctx, accessToken)
	return projectID, errFetch
}

// fetchAntigravityProjectIDWithTier retrieves both project ID and paidTier.id via
// Hub 2.36.0's two-pass loadCodeAssist resolution when pass 1 returns a project
// ID without paidTier.
func (h *Handler) fetchAntigravityProjectIDWithTier(ctx context.Context, accessToken string) (string, string, error) {
	// Validate request inputs before mutating persisted state.
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return "", "", fmt.Errorf("antigravity project: missing access token")
	}
	loadResp, dynamicEndpoint, firstStatus, errLoad := h.loadAntigravityCodeAssistWithProject(ctx, accessToken, "")
	if errLoad != nil {
		if firstStatus == http.StatusUnauthorized || firstStatus == http.StatusForbidden {
			return "", "", &antigravityLoadCodeAssistAuthError{statusCode: firstStatus, err: errLoad}
		}
		return "", "", errLoad
	}
	projectID := geminiProjectIDFromMap(loadResp)
	paidTierID := extractAntigravityPaidTierIDFromMap(loadResp)
	if projectID == "" {
		tierID := "legacy-tier"
		if tiers, okTiers := loadResp["allowedTiers"].([]any); okTiers {
			for _, rawTier := range tiers {
				tier, okTier := rawTier.(map[string]any)
				if !okTier {
					continue
				}
				if isDefault, okDefault := tier["isDefault"].(bool); okDefault && isDefault {
					if id, okID := tier["id"].(string); okID && strings.TrimSpace(id) != "" {
						tierID = strings.TrimSpace(id)
						break
					}
				}
			}
		}
		onboardedProjectID, errOnboard := h.onboardAntigravityUser(ctx, accessToken, tierID, dynamicEndpoint)
		if errOnboard != nil {
			return "", "", errOnboard
		}
		return onboardedProjectID, paidTierID, nil
	}

	// Pass 2 (Hub 2.36.0 fetchLoadCodeAssistResponse): when pass 1 returns a
	// cloudaicompanionProject without paidTier, immediately re-query loadCodeAssist
	// passing cloudaicompanionProject so project-bound paidTier is resolved.
	if paidTierID == "" {
		secondResp, _, secondStatus, errSecond := h.loadAntigravityCodeAssistWithProject(ctx, accessToken, projectID)
		if errSecond != nil {
			if ctx != nil && ctx.Err() != nil {
				return "", "", errSecond
			}
			if secondStatus == http.StatusUnauthorized || secondStatus == http.StatusForbidden {
				return "", "", &antigravityLoadCodeAssistAuthError{statusCode: secondStatus, err: errSecond}
			}
			log.Warnf("antigravity loadCodeAssist: second-pass paidTier lookup failed: %v", errSecond)
		} else {
			if secondPaidTier := extractAntigravityPaidTierIDFromMap(secondResp); secondPaidTier != "" {
				paidTierID = secondPaidTier
			}
			if secondProject := geminiProjectIDFromMap(secondResp); secondProject != "" {
				projectID = secondProject
			}
		}
	}
	return projectID, paidTierID, nil
}

// onboardAntigravityUser handles an onboard antigravity user using Hub 2.36.0's
// single POST /v1internal:onboardUser followed by LRO GET /v1internal/<op.Name> polling.
func (h *Handler) onboardAntigravityUser(ctx context.Context, accessToken string, tierID string, dynamicEndpoint ...string) (string, error) {
	// Validate request inputs before mutating persisted state.
	if ctx == nil {
		ctx = context.Background()
	}
	userAgent := home.AntigravityRequestUserAgent("")
	requestBody := map[string]any{
		"tierId": strings.TrimSpace(tierID),
		"metadata": map[string]string{
			"ideType": "ANTIGRAVITY",
		},
	}
	rawBody, errMarshal := json.Marshal(requestBody)
	if errMarshal != nil {
		return "", fmt.Errorf("marshal request body: %w", errMarshal)
	}

	httpClient, cleanup := h.oauthAntigravityHTTPClient()
	defer cleanup()
	noRedirectClient := antigravityNoRedirectHTTPClient(httpClient)

	// Apply ONE shared 30s operation timeout across the initial POST and all LRO GET polls.
	opCtx, cancelOp := context.WithTimeout(ctx, antigravityOnboardOperationTimeout)
	defer cancelOp()

	resolvedDynamic := ""
	if len(dynamicEndpoint) > 0 {
		resolvedDynamic = dynamicEndpoint[0]
	}
	baseURLs := antigravityOnboardingBaseURLs(resolvedDynamic)
	var lastErr error
	for idx, baseURL := range baseURLs {
		projectID, fallbackEligible, errOnboard := h.onboardAntigravityUserAtBaseURL(opCtx, noRedirectClient, accessToken, baseURL, userAgent, rawBody)
		if errOnboard == nil {
			return projectID, nil
		}
		lastErr = errOnboard
		if !fallbackEligible || idx == len(baseURLs)-1 || opCtx.Err() != nil {
			return "", errOnboard
		}
		log.Warnf("antigravity onboardUser: dynamic endpoint %s unsupported (%v); falling back to %s", baseURL, errOnboard, baseURLs[idx+1])
	}
	return "", lastErr
}

func isAntigravityOnboardEndpointUnsupportedStatus(statusCode int) bool {
	return statusCode == http.StatusNotFound ||
		statusCode == http.StatusMethodNotAllowed ||
		statusCode == http.StatusNotImplemented
}

func (h *Handler) onboardAntigravityUserAtBaseURL(ctx context.Context, httpClient *http.Client, accessToken, baseURL, userAgent string, rawBody []byte) (string, bool, error) {
	endpointURL := fmt.Sprintf("%s/%s:onboardUser", baseURL, antigravityAPIVersion)
	data, fallback, errPost := doAntigravityOnboardOperationRequest(ctx, httpClient, http.MethodPost, endpointURL, accessToken, userAgent, rawBody)
	if errPost != nil {
		return "", fallback, errPost
	}
	if projectID, done, errDone := parseCompletedAntigravityOnboardOperation(data); done {
		return projectID, false, errDone
	}

	rawOpName, _ := data["name"].(string)
	pollURL, errPollURL := buildAntigravityOnboardLROPollURL(baseURL, rawOpName)
	if errPollURL != nil {
		return "", false, fmt.Errorf("antigravity onboarding did not complete: %w", errPollURL)
	}

	for pollAttempt := 1; pollAttempt <= antigravityOnboardMaxPollAttempts; pollAttempt++ {
		if errCtx := ctx.Err(); errCtx != nil {
			return "", false, errCtx
		}
		if antigravityOnboardPollInterval > 0 {
			timer := time.NewTimer(antigravityOnboardPollInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", false, ctx.Err()
			case <-timer.C:
			}
		}
		pollData, _, errPoll := doAntigravityOnboardOperationRequest(ctx, httpClient, http.MethodGet, pollURL, accessToken, userAgent, nil)
		if errPoll != nil {
			return "", false, errPoll
		}
		if projectID, done, errDone := parseCompletedAntigravityOnboardOperation(pollData); done {
			return projectID, false, errDone
		}
	}
	return "", false, fmt.Errorf("antigravity onboarding did not complete after %d poll attempts", antigravityOnboardMaxPollAttempts)
}

func doAntigravityOnboardOperationRequest(ctx context.Context, httpClient *http.Client, method, targetURL, accessToken, userAgent string, rawBody []byte) (map[string]any, bool, error) {
	var bodyReader io.Reader
	if method == http.MethodPost {
		bodyReader = bytes.NewReader(rawBody)
	}
	req, errRequest := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if errRequest != nil {
		return nil, false, fmt.Errorf("create request: %w", errRequest)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", userAgent)

	resp, errDo := httpClient.Do(req)
	if errDo != nil {
		// Never fire a duplicate POST to the daily endpoint on ambiguous
		// transport/timeout errors where onboarding may already be in flight.
		return nil, false, fmt.Errorf("execute request: %w", errDo)
	}
	bodyBytes, errRead := io.ReadAll(resp.Body)
	if errClose := resp.Body.Close(); errClose != nil {
		log.Errorf("antigravity onboardUser: response body close error: %v", errClose)
	}
	if errRead != nil {
		return nil, false, fmt.Errorf("read response: %w", errRead)
	}
	if resp.StatusCode != http.StatusOK {
		responsePreview := strings.TrimSpace(string(bodyBytes))
		if len(responsePreview) > 200 {
			responsePreview = responsePreview[:200]
		}
		fallback := isAntigravityOnboardEndpointUnsupportedStatus(resp.StatusCode)
		return nil, fallback, fmt.Errorf("http %d: %s", resp.StatusCode, responsePreview)
	}
	if rpcErr, hasRPC := parseAntigravityOAuthGoogleRPCError(bodyBytes); hasRPC {
		top := ojson.ParseBytes(bytes.TrimSpace(bodyBytes))
		isCompletedLROTopError := top.IsObject() &&
			top.Get("done").Type == ojson.True &&
			top.Get("error").Exists() &&
			top.Get("error").Type != ojson.Null
		if !isCompletedLROTopError {
			mappedHTTP := antigravityOAuthRPCErrorHTTPCode(rpcErr.code, rpcErr.status)
			fallback := isAntigravityOnboardEndpointUnsupportedStatus(mappedHTTP)
			return nil, fallback, fmt.Errorf("antigravity onboardUser RPC error: %s", rpcErr.summary())
		}
	}
	var data map[string]any
	if errDecode := json.Unmarshal(bodyBytes, &data); errDecode != nil {
		return nil, false, fmt.Errorf("decode response: %w", errDecode)
	}
	return data, false, nil
}

func parseCompletedAntigravityOnboardOperation(data map[string]any) (string, bool, error) {
	done, okDone := data["done"].(bool)
	if !okDone || !done {
		return "", false, nil
	}
	if errOp := antigravityOnboardOperationError(data["error"]); errOp != nil {
		return "", true, errOp
	}
	if responseData, okResp := data["response"].(map[string]any); okResp {
		if projectID := geminiProjectIDFromMap(responseData); projectID != "" {
			return projectID, true, nil
		}
	}
	return "", true, fmt.Errorf("no project_id in response")
}

func antigravityOnboardOperationError(raw any) error {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case string:
		msg := strings.TrimSpace(v)
		if msg == "" {
			return nil
		}
		return fmt.Errorf("antigravity onboardUser operation error: %s", msg)
	case map[string]any:
		if len(v) == 0 {
			return nil
		}
		var parts []string
		if codeVal, okCode := v["code"].(float64); okCode && codeVal != 0 {
			parts = append(parts, fmt.Sprintf("code %d", int(codeVal)))
		}
		if statusVal, okStatus := v["status"].(string); okStatus {
			if trimmed := strings.TrimSpace(statusVal); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		if msgVal, okMsg := v["message"].(string); okMsg {
			if trimmed := strings.TrimSpace(msgVal); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		if len(parts) > 0 {
			return fmt.Errorf("antigravity onboardUser operation error (%s)", strings.Join(parts, ": "))
		}
		if encoded, errMarshal := json.Marshal(v); errMarshal == nil && len(encoded) > 0 {
			return fmt.Errorf("antigravity onboardUser operation error: %s", strings.TrimSpace(string(encoded)))
		}
		return fmt.Errorf("antigravity onboardUser operation error")
	default:
		return fmt.Errorf("antigravity onboardUser operation error: %v", raw)
	}
}

func buildAntigravityOnboardLROPollURL(baseURL, rawOpName string) (string, error) {
	opName := strings.TrimSpace(rawOpName)
	if opName == "" {
		return "", fmt.Errorf("missing operation name")
	}
	if len(opName) > 512 || strings.Contains(opName, "://") || strings.ContainsAny(opName, `?#@%`) {
		return "", fmt.Errorf("invalid operation name")
	}
	if strings.IndexFunc(opName, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", fmt.Errorf("invalid operation name")
	}
	opName = strings.TrimPrefix(opName, "/")
	const apiPrefix = antigravityAPIVersion + "/"
	if strings.HasPrefix(opName, apiPrefix) {
		opName = strings.TrimPrefix(opName, apiPrefix)
	}
	if opName == "" {
		return "", fmt.Errorf("missing operation name")
	}
	if opName == antigravityAPIVersion || strings.HasPrefix(opName, apiPrefix) {
		return "", fmt.Errorf("invalid operation name: duplicate %s prefix", antigravityAPIVersion)
	}
	segments := strings.Split(opName, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid operation name segment")
		}
		for i := 0; i < len(seg); i++ {
			ch := seg[i]
			valid := (ch >= 'a' && ch <= 'z') ||
				(ch >= 'A' && ch <= 'Z') ||
				(ch >= '0' && ch <= '9') ||
				ch == '-' || ch == '_' || ch == '.' || ch == ':' || ch == '~'
			if !valid {
				return "", fmt.Errorf("invalid operation name character")
			}
		}
	}
	baseParsed, errBase := url.Parse(baseURL)
	if errBase != nil || baseParsed == nil || baseParsed.Scheme == "" || baseParsed.Host == "" {
		return "", fmt.Errorf("invalid base URL")
	}
	pollURL := fmt.Sprintf("%s/%s/%s", strings.TrimRight(baseURL, "/"), antigravityAPIVersion, opName)
	pollParsed, errPoll := url.Parse(pollURL)
	if errPoll != nil || pollParsed == nil ||
		!strings.EqualFold(pollParsed.Scheme, baseParsed.Scheme) ||
		!strings.EqualFold(pollParsed.Host, baseParsed.Host) {
		return "", fmt.Errorf("poll URL escaped base endpoint")
	}
	return pollURL, nil
}

// antigravityVersionFromUserAgent derives antigravity version from either the
// Hub UA family ("antigravity/hub/<ver> ...") or legacy "antigravity/<ver>".
func antigravityVersionFromUserAgent(userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	lower := strings.ToLower(userAgent)
	const hubPrefix = "antigravity/hub/"
	const legacyPrefix = "antigravity/"
	var rest string
	switch {
	case strings.HasPrefix(lower, hubPrefix):
		rest = userAgent[len(hubPrefix):]
	case strings.HasPrefix(lower, legacyPrefix):
		rest = userAgent[len(legacyPrefix):]
	default:
		return antigravityFallbackVersion
	}
	if idx := strings.IndexAny(rest, " \t"); idx >= 0 {
		rest = rest[:idx]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return antigravityFallbackVersion
	}
	return rest
}

// generatePKCECodes generates a pkce codes.
func generatePKCECodes() (*pkceCodes, error) {
	verifier, errVerifier := randomURLSafe(96)
	if errVerifier != nil {
		return nil, errVerifier
	}
	hash := sha256.Sum256([]byte(verifier))
	return &pkceCodes{
		CodeVerifier:  verifier,
		CodeChallenge: base64.RawURLEncoding.EncodeToString(hash[:]),
	}, nil
}

// generateOAuthState generates an o auth state.
func generateOAuthState(prefix string) (string, error) {
	value, errState := randomURLSafe(24)
	if errState != nil {
		return "", errState
	}
	prefix = strings.Trim(prefix, "-_ .")
	if prefix == "" {
		return value, nil
	}
	return prefix + "-" + value, nil
}

// randomURLSafe handles a random url safe.
func randomURLSafe(size int) (string, error) {
	if size <= 0 {
		size = 32
	}
	raw := make([]byte, size)
	if _, errRead := rand.Read(raw); errRead != nil {
		return "", errRead
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// validateOAuthState validates an o auth state.
func validateOAuthState(state string) error {
	// Resolve credential context before calling upstream OAuth services.
	trimmed := strings.TrimSpace(state)
	if trimmed == "" {
		return fmt.Errorf("%w: empty", errInvalidOAuthState)
	}
	if len(trimmed) > maxOAuthStateLength {
		return fmt.Errorf("%w: too long", errInvalidOAuthState)
	}
	if strings.Contains(trimmed, "/") || strings.Contains(trimmed, "\\") {
		return fmt.Errorf("%w: contains path separator", errInvalidOAuthState)
	}
	if strings.Contains(trimmed, "..") {
		return fmt.Errorf("%w: contains '..'", errInvalidOAuthState)
	}
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
		default:
			return fmt.Errorf("%w: invalid character", errInvalidOAuthState)
		}
	}
	return nil
}

// deviceFlowAuthView picks the client-facing verification URL and user code.
// verification_uri_complete is preferred. A bare verification_uri requires user_code.
func deviceFlowAuthView(completeURI, verificationURI, userCode string) (authURL, code string, err error) {
	code = strings.TrimSpace(userCode)
	completeURI = strings.TrimSpace(completeURI)
	verificationURI = strings.TrimSpace(verificationURI)
	if completeURI != "" {
		return completeURI, code, nil
	}
	if verificationURI != "" {
		if code == "" {
			return "", "", fmt.Errorf("device flow missing user code")
		}
		return verificationURI, code, nil
	}
	return "", "", fmt.Errorf("device flow missing verification url")
}

// normalizeOAuthProvider normalizes an o auth provider.
func normalizeOAuthProvider(provider string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic", "claude":
		return "anthropic", nil
	case "codex", "openai":
		return "codex", nil
	case "antigravity", "anti-gravity":
		return "antigravity", nil
	case "kimi":
		return "kimi", nil
	case "kimi-ai":
		return "kimi-ai", nil
	case "xai", "x-ai", "x.ai", "grok":
		return "xai", nil
	case "devin":
		return "devin", nil
	case "copilot":
		return "copilot", nil
	case "meta", "muse":
		return "meta", nil
	default:
		return "", errUnsupportedProvider
	}
}

// authStatusMessage handles an auth status message.
func authStatusMessage(provider string, err error) string {
	if err == nil {
		return ""
	}
	switch provider {
	case "anthropic", "codex", "xai", "devin":
		return "Failed to exchange authorization code for tokens"
	case "antigravity":
		return "Failed to exchange token"
	default:
		return "Authentication failed"
	}
}

// oauthConfig handles an oauth config.
func (h *Handler) oauthConfig() *config.Config {
	if h != nil && h.runtime != nil {
		if cfg := h.runtime.Config(); cfg != nil {
			return cfg
		}
	}
	return &config.Config{}
}

// oauthHTTPClient handles an oauth http client.
func (h *Handler) oauthHTTPClient() *http.Client {
	cfg := h.oauthConfig()
	sdkCfg := cfg.SDKConfig
	if strings.TrimSpace(sdkCfg.ProxyURL) == "" {
		sdkCfg.ProxyURL = strings.TrimSpace(cfg.ProxyURL)
	}
	return util.SetProxy(&sdkCfg, &http.Client{Timeout: 60 * time.Second})
}

// oauthAntigravityHTTPClient returns an isolated HTTP/1.1 no-ALPN client for
// Antigravity OAuth login and onboarding requests, matching native Hub 2.36.0.
func (h *Handler) oauthAntigravityHTTPClient() (*http.Client, func()) {
	client := h.oauthHTTPClient()
	cleanup := func() {}
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	var base *http.Transport
	switch transport := client.Transport.(type) {
	case nil:
		if defaultTransport, okDefault := http.DefaultTransport.(*http.Transport); okDefault && defaultTransport != nil {
			base = defaultTransport
		} else if http.DefaultTransport != nil {
			return client, cleanup
		}
	case *http.Transport:
		base = transport
	default:
		return client, cleanup
	}
	var owned *http.Transport
	if base != nil {
		owned = base.Clone()
	} else {
		owned = &http.Transport{}
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	owned.Protocols = &protocols
	owned.ForceAttemptHTTP2 = false
	owned.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if owned.TLSClientConfig != nil {
		owned.TLSClientConfig = owned.TLSClientConfig.Clone()
	} else {
		owned.TLSClientConfig = &tls.Config{}
	}
	owned.TLSClientConfig.NextProtos = nil
	owned.MaxIdleConnsPerHost = -1
	client.Transport = owned
	cleanup = owned.CloseIdleConnections
	return client, cleanup
}

// requestContextOrBackground handles a request context or background.
func requestContextOrBackground(c *gin.Context) context.Context {
	if c != nil && c.Request != nil && c.Request.Context() != nil {
		return c.Request.Context()
	}
	return context.Background()
}

// claudeCredentialFileName handles a claude credential file name.
func claudeCredentialFileName(email string) string {
	return fmt.Sprintf("claude-%s.json", strings.TrimSpace(email))
}

// codexCredentialFileName handles a codex credential file name.
func codexCredentialFileName(email, planType, hashAccountID string, includeProviderPrefix bool) string {
	email = strings.TrimSpace(email)
	plan := normalizePlanTypeForFilename(planType)
	prefix := ""
	if includeProviderPrefix {
		prefix = "codex"
	}
	if plan == "" {
		return fmt.Sprintf("%s-%s.json", prefix, email)
	}
	if plan == "team" {
		return fmt.Sprintf("%s-%s-%s-%s.json", prefix, hashAccountID, email, plan)
	}
	return fmt.Sprintf("%s-%s-%s.json", prefix, email, plan)
}

// normalizePlanTypeForFilename normalizes a plan type for filename.
func normalizePlanTypeForFilename(planType string) string {
	planType = strings.TrimSpace(planType)
	if planType == "" {
		return ""
	}
	parts := strings.FieldsFunc(planType, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(parts) == 0 {
		return ""
	}
	for i, part := range parts {
		parts[i] = strings.ToLower(strings.TrimSpace(part))
	}
	return strings.Join(parts, "-")
}

// antigravityCredentialFileName handles an antigravity credential file name.
func antigravityCredentialFileName(email string) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return "antigravity.json"
	}
	return fmt.Sprintf("antigravity-%s.json", email)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

const oauthSessionErrorAttemptTimeout = 5 * time.Second

var (
	oauthSessionErrorRetryDelays = []time.Duration{250 * time.Millisecond, time.Second, 2 * time.Second}
	oauthSessionErrorSleep       = time.Sleep
)

// recordOAuthSessionError persists a terminal session error with bounded per-attempt timeouts and retries.
func (h *Handler) recordOAuthSessionError(provider, state, message string) {
	if h == nil || h.repo == nil {
		return
	}
	if errSet := recordOAuthSessionErrorWith(h.repo.SetOAuthSessionError, state, message); errSet != nil {
		log.Errorf("cluster oauth: failed to mark %s session error after %d attempts: %v", provider, len(oauthSessionErrorRetryDelays)+1, errSet)
	}
}

func recordOAuthSessionErrorWith(write func(context.Context, string, string) error, state, message string) error {
	var errLast error
	for attempt := 0; attempt <= len(oauthSessionErrorRetryDelays); attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), oauthSessionErrorAttemptTimeout)
		errSet := write(ctx, state, message)
		cancel()
		if errSet == nil {
			return nil
		}
		errLast = errSet
		if attempt < len(oauthSessionErrorRetryDelays) {
			oauthSessionErrorSleep(oauthSessionErrorRetryDelays[attempt])
		}
	}
	return errLast
}

// oauthSessionStateKey binds credential persistence to the session that authorized it.
type oauthSessionStateKey struct{}

// oauthSessionContext stops in-flight acquisition when another Home node cancels the session.
// The database transaction remains the authority for credential persistence.
func (h *Handler) oauthSessionContext(parent context.Context, state string, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithValue(parent, oauthSessionStateKey{}, state), timeout)
	session, errSession := h.repo.GetOAuthSession(ctx, state)
	if errSession != nil || session == nil || session.Status != "" {
		cancel()
		return ctx, cancel
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				current, errCurrent := h.repo.GetOAuthSession(ctx, state)
				if errCurrent != nil || current == nil || current.Status == "error" {
					cancel()
					return
				}
				if current.Status == "complete" {
					return
				}
			}
		}
	}()
	return ctx, func() { cancel(); <-done }
}
