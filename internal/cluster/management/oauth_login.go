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
	cpaAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth"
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
func (h *Handler) requestBrowserLogin(c *gin.Context, provider string, target *cluster.OAuthReauthorization) {
	state, errState := generateOAuthState(provider)
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()
	login, errLogin := cpasdkauth.BeginBrowserLogin(ctx, h.oauthGrantConfig(target), provider, state, true)
	if errLogin != nil {
		if errors.Is(errLogin, cpasdkauth.ErrLoginNotConfigured) {
			c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": errLogin.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization URL"})
		return
	}
	if errRegister := h.registerOAuthSessionWithLifetime(c, login.SessionProvider, state, login.SessionData, login.Lifetime, target); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", nil)
		return
	}
	response := gin.H{"status": "ok", "url": login.URL, "state": state}
	if target != nil {
		response["target_auth_id"], response["provider"] = target.AuthID, target.Provider
	}
	if login.Lifetime > 0 {
		response["expires_in"] = int(login.Lifetime.Seconds())
	}
	c.JSON(http.StatusOK, response)
}

// RequestKimiToken also accepts the legacy request without a provider.
func (h *Handler) RequestKimiToken(c *gin.Context) {
	provider := "kimi"
	if strings.EqualFold(strings.TrimSpace(c.Query("provider")), "kimi-ai") {
		provider = "kimi-ai"
	}
	h.requestDeviceLogin(c, provider, nil)
}

func (h *Handler) requestDeviceLogin(c *gin.Context, provider string, target *cluster.OAuthReauthorization) {
	ctx, cancel := context.WithTimeout(requestContextOrBackground(c), 30*time.Second)
	defer cancel()
	prefix := "kmi"
	cfg := h.oauthGrantConfig(target)
	var client *http.Client
	if provider == "copilot" {
		prefix, client = "cpl", oauthHTTPClientForProxy(cfg.ProxyURL)
	} else if provider == "meta" {
		prefix = "mta"
	}
	state, errState := generateOAuthState(prefix)
	if errState != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errState)
		return
	}
	login, errStart := auth.BeginDeviceLogin(ctx, cfg, provider, client)
	if errStart != nil {
		status := http.StatusInternalServerError
		if provider == "copilot" {
			status = http.StatusBadGateway
		}
		c.JSON(status, gin.H{"error": "failed to generate authorization url"})
		return
	}
	var data map[string]any
	if provider != "copilot" {
		data = map[string]any{"device_code": login.DeviceCode, "user_code": login.UserCode}
	}
	var lifetime time.Duration
	if target != nil && login.ExpiresIn > 0 {
		lifetime = time.Duration(login.ExpiresIn) * time.Second
	}
	if errRegister := h.registerOAuthSessionWithLifetime(c, provider, state, data, lifetime, target); errRegister != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", nil)
		return
	}
	go func() {
		timeout := 16 * time.Minute
		if provider == "copilot" {
			timeout = cluster.OAuthSessionTTL
		}
		sessionCtx, cancelSession := h.oauthSessionContext(context.Background(), state, timeout)
		defer cancelSession()
		record, errLogin := login.Complete(sessionCtx)
		if errLogin != nil {
			h.recordOAuthSessionError(provider, state, "Authentication failed")
			return
		}
		storeCtx, cancelStore := context.WithTimeout(sessionCtx, 30*time.Second)
		defer cancelStore()
		if errStore := h.storeGrantLogin(storeCtx, record, nil, target); errStore != nil {
			message := "Failed to save authentication tokens"
			if target != nil {
				message = authStatusMessage(provider, errStore)
			}
			h.recordOAuthSessionError(provider, state, message)
		}
	}()
	payload := gin.H{"status": "ok", "url": login.URL, "state": state}
	if target != nil {
		payload["target_auth_id"], payload["provider"] = target.AuthID, target.Provider
		if provider == "kimi" || provider == "kimi-ai" {
			payload["flow"] = "device"
		}
		if lifetime > 0 {
			payload["expires_in"] = int(min(lifetime, cluster.OAuthSessionTTL).Seconds())
		}
	}
	if login.UserCode != "" && (target != nil || provider == "meta" || provider == "copilot") {
		payload["user_code"] = login.UserCode
	}
	c.JSON(http.StatusOK, payload)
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
		result := gin.H{"status": "ok"}
		if session.AuthID != "" {
			result["auth_id"] = session.AuthID
		}
		c.JSON(http.StatusOK, result)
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
	if !session.PendingManagementOAuth() {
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
	if !session.PendingManagementOAuth() || ctx.Err() != nil {
		return
	}
	data, errData := cluster.OAuthSessionData(session)
	if errData != nil {
		_ = h.repo.SetOAuthSessionError(ctx, state, "Authentication failed")
		log.Errorf("cluster oauth: decode session data failed: %v", errData)
		return
	}

	errProcess := h.exchangeBrowserCallback(ctx, session, code, data)
	if errProcess != nil {
		_ = h.repo.SetOAuthSessionError(ctx, state, authStatusMessage(provider, errProcess))
		log.WithField("provider", provider).Error("cluster oauth: callback failed")
		return
	}
}

func (h *Handler) registerOAuthSession(c *gin.Context, provider, state string, data map[string]any) error {
	return h.registerOAuthSessionWithLifetime(c, provider, state, data, 0, nil)
}

func (h *Handler) registerOAuthSessionWithLifetime(c *gin.Context, provider, state string, data map[string]any, lifetime time.Duration, target *cluster.OAuthReauthorization) error {
	ctx, cancel := h.requestContext(c)
	defer cancel()
	record, errRecord := cluster.NewOAuthSessionRecord(provider, state, data, time.Now().UTC())
	if errRecord != nil {
		return errRecord
	}
	if lifetime > 0 && lifetime < cluster.OAuthSessionTTL {
		record.ExpiresAt = record.CreatedAt.Add(lifetime)
	}
	if target != nil {
		if errBind := target.Bind(record); errBind != nil {
			return errBind
		}
	}
	return h.repo.UpsertOAuthSession(ctx, record)
}

func (h *Handler) exchangeBrowserCallback(ctx context.Context, session *cluster.OAuthSessionRecord, code string, data map[string]any) error {
	var target *cluster.OAuthReauthorization
	if session.AuthID != "" {
		var errTarget error
		target, errTarget = h.repo.PublicOAuthTarget(ctx, session.AuthID)
		if errTarget != nil || !target.Matches(session) {
			return cluster.ErrAccountConflict
		}
	}
	record, err := cpasdkauth.CompleteBrowserLogin(ctx, h.oauthGrantConfig(target), session.Provider, session.State, code, data, nil)
	return h.storeGrantLogin(ctx, record, err, target)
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

// authStatusMessage handles an auth status message.
func authStatusMessage(provider string, err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, cluster.ErrAccountConflict) || errors.Is(err, cluster.ErrProxyUnavailable) {
		return "Reauthorization failed. Check the original account and start a new session."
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

func (h *Handler) oauthGrantConfig(target *cluster.OAuthReauthorization) *sdkconfig.Config {
	cfg := h.oauthConfig().ProviderGrantConfig()
	if target != nil {
		cfg.ProxyURL = target.ProxyURL
	}
	return cfg
}

func (h *Handler) oauthHTTPClient() *http.Client {
	return oauthHTTPClientForProxy(h.oauthConfig().ProxyURL)
}

func oauthHTTPClientForProxy(proxyURL string) *http.Client {
	return util.SetProxy(&config.SDKConfig{ProxyURL: proxyURL}, &http.Client{Timeout: 60 * time.Second})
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
	if errSession != nil || !session.PendingManagementOAuth() {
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

func (h *Handler) storeGrantLogin(ctx context.Context, record *cpaAuth.Auth, err error, target *cluster.OAuthReauthorization) error {
	if err != nil {
		return err
	}
	if target != nil {
		state, _ := ctx.Value(oauthSessionStateKey{}).(string)
		if errSave := h.repo.CompletePublicOAuthReauthorization(ctx, state, record); errSave != nil {
			return errSave
		}
		if errReload := h.refreshAuths(ctx); errReload != nil {
			// The event and grant have committed. Other nodes can still reload.
			log.Warn("cluster oauth: local reload deferred after reauthorization")
		}
		return nil
	}
	if record == nil {
		return cpasdkauth.ErrOAuthIncompleteGrant
	}
	fields, err := cpasdkauth.LoginCredentialMetadata(record)
	if err != nil {
		return err
	}
	return h.storeOAuthMetadataWithContext(ctx, fields, record.FileName)
}
