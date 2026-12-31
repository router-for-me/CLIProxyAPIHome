package management

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"gorm.io/gorm"
)

// StartOAuthV8 dispatches login using the provider query parameter.
func (h *Handler) StartOAuthV8(c *gin.Context) {
	query, errQuery := url.ParseQuery(c.Request.URL.RawQuery)
	if errQuery != nil {
		respondError(c, http.StatusBadRequest, "invalid_credential_selector", nil)
		return
	}
	if query.Has("target_auth_id") || query.Has("auth_id") || query.Has("auth_index") || query.Has("name") {
		h.ReauthorizeCredentialV8(c)
		return
	}
	provider := strings.ToLower(strings.TrimSpace(c.Query("provider")))
	if capability, ok := grants.LookupOAuthProvider(provider); ok && capability.BrowserSession != "" {
		h.requestBrowserLogin(c, provider, nil)
		return
	}
	switch provider {
	case "":
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider is required"})
	case "kimi", "kimi-ai":
		h.RequestKimiToken(c)
	case "copilot", "meta":
		h.requestDeviceLogin(c, provider, nil)
	default:
		if !h.ServePluginAuthURL(c) {
			c.JSON(http.StatusNotFound, gin.H{"error": "provider_not_found"})
		}
	}
}

// ReauthorizeCredentialV8 accepts the resource ID or CPA's login selectors.
// A supplied selector must never fall through to a new login.
func (h *Handler) ReauthorizeCredentialV8(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	query := oauthFileQuery(c)
	if query == nil {
		return
	}
	pathID := strings.TrimSpace(c.Param("credential_id"))
	id, ok := credentialSelectorValue(query, "target_auth_id", "auth_id", "auth_index")
	name := strings.TrimSpace(query.Get("name"))
	if !ok || (pathID != "" && id != "" && pathID != id) ||
		(query.Has("ownership") && query.Get("ownership") != "public") || query.Has("user_id") ||
		query.Has("proxy_url") || query.Has("proxy-url") || query.Has("proxy_id") {
		respondError(c, http.StatusBadRequest, "invalid_credential_selector", nil)
		return
	}
	if pathID != "" {
		id = pathID
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	if name != "" {
		records, found := h.selectOAuthFiles(c, ctx, url.Values{"name": {name}, "ownership": {"public"}}, false)
		if !found {
			return
		}
		if id != "" && records[0].ID != id {
			respondError(c, http.StatusBadRequest, "invalid_credential_selector", nil)
			return
		}
		id = records[0].ID
	}
	if id == "" {
		respondError(c, http.StatusBadRequest, "invalid_credential_selector", nil)
		return
	}
	target, errTarget := h.repo.PublicOAuthTarget(ctx, id)
	switch {
	case errors.Is(errTarget, gorm.ErrRecordNotFound):
		respondError(c, http.StatusNotFound, "not_found", nil)
		return
	case errors.Is(errTarget, cluster.ErrReauthorizationUnsupported):
		respondError(c, http.StatusBadRequest, "reauthorization_unsupported", nil)
		return
	case errors.Is(errTarget, cluster.ErrProxyUnavailable):
		respondError(c, http.StatusServiceUnavailable, "proxy_unavailable", nil)
		return
	case errTarget != nil:
		respondError(c, http.StatusInternalServerError, "auth_load_failed", nil)
		return
	}
	provider := strings.ToLower(strings.TrimSpace(query.Get("provider")))
	if !cluster.MatchesReauthorizationProvider(target.Provider, provider, query.Get("domain"), query.Get("channel")) {
		respondError(c, http.StatusBadRequest, "provider_mismatch", nil)
		return
	}
	capability, known := grants.LookupOAuthProvider(target.Provider)
	switch {
	case known && capability.BrowserSession != "":
		h.requestBrowserLogin(c, target.Provider, target)
	case known:
		h.requestDeviceLogin(c, target.Provider, target)
	default:
		respondError(c, http.StatusBadRequest, "reauthorization_unsupported", nil)
	}
}

// ImportOAuthV8 dispatches credential import using the provider query parameter.
func (h *Handler) ImportOAuthV8(c *gin.Context) {
	switch strings.ToLower(strings.TrimSpace(c.Query("provider"))) {
	case "":
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider is required"})
	case "vertex":
		h.ImportVertexCredential(c)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "provider_not_found"})
	}
}

// CancelAuthSession invalidates a pending database-backed login session.
func (h *Handler) CancelAuthSession(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "missing state"})
		return
	}
	if errState := validateOAuthState(state); errState != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	cancelled, errCancel := h.repo.CancelOAuthSession(ctx, state)
	if errCancel != nil {
		respondError(c, http.StatusInternalServerError, "oauth_session_failed", errCancel)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "cancelled": cancelled})
}
