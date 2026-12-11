package management

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	cpasdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	copilotauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	cpaAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cpaconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	devinRedirectURI    = "http://127.0.0.1:57121/callback"
	xaiRedirectURI      = "http://127.0.0.1:56121/callback"
	maxOAuthStateLength = 128

	codexRedirectURI = "http://localhost:1455/auth/callback"

	antigravityCallbackPort = 51121
)

var (
	errInvalidOAuthState   = errors.New("invalid oauth state")
	errUnsupportedProvider = errors.New("unsupported oauth provider")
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
	authURL := h.buildAnthropicAuthURL(state, pkce)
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

	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()

	state, errState := generateOAuthState("kmi")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate kimi state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	provider, domain := "kimi", cpasdkauth.KimiDefaultDomain
	if strings.EqualFold(strings.TrimSpace(c.Query("provider")), "kimi-ai") {
		provider, domain = "kimi-ai", cpasdkauth.KimiAIDomain
	}
	kimiAuth := cpasdkauth.NewKimiLogin(h.oauthGrantConfig(), domain)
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

	go h.waitForKimiAuthorization(state, kimiAuth, deviceFlow, provider, domain)

	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

// RequestXAIToken handles request xAI token.
func (h *Handler) RequestXAIToken(c *gin.Context) {
	// Resolve credential context before calling upstream OAuth services.
	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()

	pkceCodes, errPKCE := generatePKCECodes()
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

	authSvc := cpasdkauth.NewXAIBrowserLogin(h.oauthGrantConfig())
	discovery, errDiscover := authSvc.DiscoverBrowser(ctx)
	if errDiscover != nil {
		log.Errorf("cluster oauth: failed to discover xai OAuth endpoints: %v", errDiscover)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to discover oauth endpoints"})
		return
	}

	redirectURI := xaiRedirectURI
	authURL, errAuthURL := cpasdkauth.BuildXAIAuthorizationURL(discovery.AuthorizationEndpoint, redirectURI, pkceCodes.CodeChallenge, state, nonce)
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
	pkceCodes, errPKCE := cpasdkauth.GenerateDevinPKCE()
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

	authSvc := cpasdkauth.NewDevinLogin(h.oauthHTTPClient())
	redirectURI := devinRedirectURI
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

	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()

	state, errState := generateOAuthState("mta")
	if errState != nil {
		log.Errorf("cluster oauth: failed to generate meta state: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	metaAuth := cpasdkauth.NewMetaLogin(h.oauthGrantConfig())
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
func (h *Handler) waitForKimiAuthorization(state string, kimiAuth *cpasdkauth.KimiLogin, deviceFlow *cpasdkauth.KimiDeviceCode, provider, domain string) {
	// Validate request inputs before mutating persisted state.
	ctx, cancel := h.oauthSessionContext(context.Background(), state, 16*time.Minute)
	defer cancel()

	record, err := cpasdkauth.CompleteKimiDeviceLogin(ctx, kimiAuth, deviceFlow, provider, domain)
	if err != nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Authentication failed")
		return
	}
	storeCtx, cancelStore := context.WithTimeout(ctx, 30*time.Second)
	defer cancelStore()
	if errStore := h.storeGrantLogin(storeCtx, record, nil); errStore != nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Failed to save authentication tokens")
		log.Errorf("cluster oauth: store kimi token failed: %v", errStore)
		return
	}
}

// waitForMetaAuthorization waits for Meta device-flow authorization to complete.
func (h *Handler) waitForMetaAuthorization(state string, metaAuth *cpasdkauth.MetaLogin, deviceFlow *cpasdkauth.MetaDeviceCode) {
	ctx, cancel := h.oauthSessionContext(context.Background(), state, 16*time.Minute)
	defer cancel()

	record, err := cpasdkauth.CompleteMetaDeviceLogin(ctx, metaAuth, deviceFlow)
	if err != nil {
		_ = h.repo.SetOAuthSessionError(context.Background(), state, "Authentication failed")
		return
	}
	storeCtx, cancelStore := context.WithTimeout(ctx, 30*time.Second)
	defer cancelStore()
	if errStore := h.storeGrantLogin(storeCtx, record, nil); errStore != nil {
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
	if verifier := stringFromAny(data["code_verifier"]); verifier != "" {
		client := cpasdkauth.NewClaudeGrantClient(h.oauthGrantConfig(), "", nil)
		record, err := cpasdkauth.CompleteClaudeCode(ctx, client, strings.TrimSpace(code), state, &cpasdkauth.ClaudePKCE{CodeVerifier: verifier})
		return h.storeGrantLogin(ctx, record, err)
	}
	return fmt.Errorf("missing PKCE verifier")
}

// exchangeCodexCallback handles an exchange codex callback.
func (h *Handler) exchangeCodexCallback(ctx context.Context, code string, data map[string]any) error {
	if verifier := stringFromAny(data["code_verifier"]); verifier != "" {
		client := cpasdkauth.NewCodexGrantClient(h.oauthGrantConfig(), "", h.oauthHTTPClient())
		record, err := cpasdkauth.CompleteCodexCode(ctx, client, strings.TrimSpace(code), codexRedirectURI, &cpasdkauth.CodexPKCE{CodeVerifier: verifier})
		return h.storeGrantLogin(ctx, record, err)
	}
	return fmt.Errorf("missing PKCE verifier")
}

// exchangeAntigravityCallback handles an exchange antigravity callback.
func (h *Handler) exchangeAntigravityCallback(ctx context.Context, code string, data map[string]any) error {
	// Validate request inputs before mutating persisted state.
	redirectURI := stringFromAny(data["redirect_uri"])
	if redirectURI == "" {
		redirectURI = fmt.Sprintf("http://localhost:%d/oauth-callback", antigravityCallbackPort)
	}

	client, cleanup := h.oauthAntigravityHTTPClient()
	defer cleanup()
	record, err := cpasdkauth.CompleteAntigravityOAuthWithPKCE(ctx, strings.TrimSpace(code), redirectURI, stringFromAny(data["code_verifier"]), client)
	return h.storeGrantLogin(ctx, record, err)
}

// exchangeXAICallback handles an exchange xAI callback.
func (h *Handler) exchangeXAICallback(ctx context.Context, code string, data map[string]any) error {
	redirect := firstNonEmptyString(stringFromAny(data["redirect_uri"]), xaiRedirectURI)
	record, err := cpasdkauth.CompleteXAIBrowserCode(ctx, cpasdkauth.NewXAIBrowserLogin(h.oauthGrantConfig()), strings.TrimSpace(code), redirect, stringFromAny(data["code_verifier"]), stringFromAny(data["token_endpoint"]))
	return h.storeGrantLogin(ctx, record, err)
}

// exchangeDevinCallback handles a Devin OAuth callback.
func (h *Handler) exchangeDevinCallback(ctx context.Context, code string, data map[string]any) error {
	codeVerifier := stringFromAny(data["code_verifier"])
	if codeVerifier == "" {
		return fmt.Errorf("missing PKCE verifier")
	}
	authSvc := cpasdkauth.NewDevinLogin(h.oauthHTTPClient())
	token, errExchange := authSvc.ExchangeCodeForToken(ctx, strings.TrimSpace(code), codeVerifier)
	if errExchange != nil {
		return errExchange
	}
	record, err := authSvc.CreateAuthRecord(ctx, token)
	return h.storeGrantLogin(ctx, record, err)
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
func (h *Handler) buildAnthropicAuthURL(state string, pkce *pkceCodes) string {
	svc := cpasdkauth.NewClaudeGrantClient(h.oauthGrantConfig(), "", nil)
	link, _, _ := svc.GenerateAuthURL(state, &cpasdkauth.ClaudePKCE{CodeChallenge: pkce.CodeChallenge})
	return link
}

// buildCodexAuthURL builds a codex auth url.
func buildCodexAuthURL(state string, pkce *pkceCodes) string {
	client := cpasdkauth.NewCodexGrantClient(nil, "", nil)
	link, _ := client.GenerateAuthURL(state, &cpasdkauth.CodexPKCE{CodeChallenge: pkce.CodeChallenge})
	return link
}

// buildAntigravityAuthURL builds an antigravity auth url.
func buildAntigravityAuthURL(state, redirectURI string, pkce *pkceCodes) string {
	var challenge string
	if pkce != nil {
		challenge = pkce.CodeChallenge
	}
	return cpasdkauth.BuildAntigravityAuthURLWithPKCE(state, redirectURI, challenge)
}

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

func (h *Handler) oauthGrantConfig() *cpaconfig.Config {
	return h.oauthConfig().ProviderGrantConfig()
}

func (h *Handler) storeGrantLogin(ctx context.Context, record *cpaAuth.Auth, err error) error {
	if err != nil {
		return err
	}
	fields, err := cpasdkauth.LoginCredentialMetadata(record)
	if err != nil {
		return err
	}
	return h.storeOAuthMetadataWithContext(ctx, fields, record.FileName)
}
