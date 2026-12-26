package management

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	cpasdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	copilotauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	cpaAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/util"
	log "github.com/sirupsen/logrus"
)

const maxOAuthStateLength = 128

var (
	errInvalidOAuthState   = errors.New("invalid oauth state")
	errUnsupportedProvider = errors.New("unsupported oauth provider")
)

type oauthCallbackRequest struct {
	Provider    string `json:"provider"`
	RedirectURL string `json:"redirect_url"`
	Code        string `json:"code"`
	State       string `json:"state"`
	Error       string `json:"error"`
}

// requestBrowserLogin only persists the private session in the cluster database.
// Force consent for explicit logins so renewal does not depend on a local file.
func (h *Handler) requestBrowserLogin(c *gin.Context, provider string) {
	state, errState := generateOAuthState(provider)
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()
	login, errLogin := cpasdkauth.BeginBrowserLogin(ctx, h.oauthConfig().ProviderGrantConfig(), provider, state, true)
	if errLogin != nil {
		if errors.Is(errLogin, cpasdkauth.ErrLoginNotConfigured) {
			c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": errLogin.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization URL"})
		return
	}
	if errRegister := h.registerOAuthSessionWithLifetime(c, login.SessionProvider, state, login.SessionData, login.Lifetime); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errRegister)
		return
	}
	response := gin.H{"status": "ok", "url": login.URL, "state": state}
	if login.Lifetime > 0 {
		response["expires_in"] = int(login.Lifetime.Seconds())
	}
	c.JSON(http.StatusOK, response)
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
	kimiAuth := cpasdkauth.NewKimiLogin(h.oauthConfig().ProviderGrantConfig(), domain)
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

	metaAuth := cpasdkauth.NewMetaLogin(h.oauthConfig().ProviderGrantConfig())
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
		provider = cpasdkauth.OAuthSessionProvider(providerInput)
		if !cpasdkauth.IsBrowserSession(provider) {
			errProvider = errUnsupportedProvider
		}
	}
	if errProvider != nil {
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

	errProcess := h.exchangeBrowserCallback(ctx, provider, state, code, data)
	if errProcess != nil {
		_ = h.repo.SetOAuthSessionError(ctx, state, authStatusMessage(provider, errProcess))
		log.WithField("provider", provider).Error("cluster oauth: callback failed")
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

func (h *Handler) registerOAuthSession(c *gin.Context, provider, state string, data map[string]any) error {
	return h.registerOAuthSessionWithLifetime(c, provider, state, data, 0)
}

func (h *Handler) registerOAuthSessionWithLifetime(c *gin.Context, provider, state string, data map[string]any, lifetime time.Duration) error {
	ctx, cancel := h.requestContext(c)
	defer cancel()
	record, errRecord := cluster.NewOAuthSessionRecord(provider, state, data, time.Now().UTC())
	if errRecord != nil {
		return errRecord
	}
	if lifetime > 0 && lifetime < cluster.OAuthSessionTTL {
		record.ExpiresAt = record.CreatedAt.Add(lifetime)
	}
	return h.repo.UpsertOAuthSession(ctx, record)
}

func (h *Handler) exchangeBrowserCallback(ctx context.Context, provider, state, code string, data map[string]any) error {
	record, err := cpasdkauth.CompleteBrowserLogin(ctx, h.oauthConfig().ProviderGrantConfig(), provider, state, code, data, nil)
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

// requestContextOrBackground handles a request context or background.
func requestContextOrBackground(c *gin.Context) context.Context {
	if c != nil && c.Request != nil && c.Request.Context() != nil {
		return c.Request.Context()
	}
	return context.Background()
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
