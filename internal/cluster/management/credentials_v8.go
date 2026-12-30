package management

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"gorm.io/gorm"
)

// ListCredentialsV8 includes the quota plugin selected for each credential by the runtime host.
func (h *Handler) ListCredentialsV8(c *gin.Context) {
	h.listAuthFiles(c, h.runtime.PluginHost().QuotaProviderPluginIDs(c.Request.Context()), true)
}

// RefreshAuthFiles uses the Home refresh coordinator so refreshed credentials
// follow the database ownership and cross-node fencing rules.
func (h *Handler) RefreshAuthFiles(c *gin.Context) {
	if h.runtime == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	var req struct {
		Name      string      `json:"name"`
		ID        string      `json:"id"`
		UUID      string      `json:"uuid"`
		AuthIndex string      `json:"auth_index"`
		All       bool        `json:"all"`
		Ownership string      `json:"ownership"`
		UserID    json.Number `json:"user_id"`
		ProxyID   string      `json:"proxy_id"`
		Provider  string      `json:"provider"`
		Status    string      `json:"status"`
	}
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		if errBind := c.ShouldBindJSON(&req); errBind != nil && !errors.Is(errBind, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
	}
	query := oauthFileQuery(c)
	if query == nil {
		return
	}
	req.All = req.All || query.Get("all") == "true"
	for key, value := range map[string]string{"name": req.Name, "id": req.ID, "uuid": req.UUID, "auth_index": req.AuthIndex} {
		if value != "" {
			query.Set(key, value)
		}
	}
	if req.All {
		// Preserve the legacy precedence of all=true over name and auth_index.
		query.Del("name")
		query.Del("auth_index")
	} else if !query.Has("index") && firstNonEmptyQueryValue(
		query.Get("name"), query.Get("file"), query.Get("filename"),
		query.Get("id"), query.Get("uuid"), query.Get("auth_index"),
	) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name or all=true is required"})
		return
	}
	for key, value := range map[string]string{
		"ownership": req.Ownership, "user_id": req.UserID.String(), "proxy_id": req.ProxyID,
		"provider": req.Provider, "status": req.Status,
	} {
		if value == "" {
			continue
		}
		if current := query.Get(key); current != "" && current != value && !(key == "provider" && strings.EqualFold(current, value)) {
			respondError(c, http.StatusBadRequest, "invalid_credential_filter", nil)
			return
		}
		query.Set(key, value)
	}
	ctx := c.Request.Context()
	auths, ok := h.selectOAuthFiles(c, ctx, query, req.All)
	if !ok {
		return
	}
	results := make([]gin.H, 0, len(auths))
	for _, auth := range auths {
		if req.All && (auth.Disabled || auth.AuthKind() == coreauth.AuthKindAPIKey) {
			continue
		}
		_, errRefresh := h.runtime.RefreshNow(ctx, auth.ID)
		if !req.All {
			if errRefresh != nil {
				respondError(c, http.StatusInternalServerError, "refresh_failed", errRefresh)
				return
			}
			updated, errFind := h.repo.ListAuths(ctx, auth.ID)
			if errFind != nil {
				respondError(c, http.StatusInternalServerError, "auth_load_failed", errFind)
				return
			}
			// Refresh can change status. Render the resolved ID without reapplying stale filters.
			plugins := h.runtime.PluginHost().QuotaProviderPluginIDs(ctx)
			files, _, errEntries := h.authFileEntries(ctx, updated, nil, plugins, true)
			if errEntries != nil {
				respondError(c, http.StatusInternalServerError, "credential_owner_load_failed", nil)
				return
			}
			if len(files) == 0 {
				respondError(c, http.StatusNotFound, "not_found", nil)
				return
			}
			c.JSON(http.StatusOK, gin.H{"ok": true, "auth": files[0]})
			return
		}
		result := gin.H{"id": auth.ID, "success": errRefresh == nil}
		if errRefresh != nil {
			result["error"] = "refresh failed"
		}
		results = append(results, result)
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "results": results})
}

// ResetQuota accepts the CPA auth_index contract and clears authoritative Home
// cooldowns, rather than mutating a separate SDK auth manager.
func (h *Handler) ResetQuota(c *gin.Context) {
	var body struct {
		AuthIndex string `json:"auth_index"`
	}
	if errBind := c.ShouldBindJSON(&body); errBind != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if strings.TrimSpace(body.AuthIndex) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "auth_index is required"})
		return
	}
	if h.runtime == nil || h.runtime.CoreManager() == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	result, errClear := h.runtime.CoreManager().ClearQuotaCooldown(ctx, strings.TrimSpace(body.AuthIndex), "")
	if errClear != nil {
		status := quotaReadErrorStatus(errClear)
		if errors.Is(errClear, gorm.ErrRecordNotFound) {
			status = http.StatusNotFound
		}
		respondError(c, status, "cooldown_reset_failed", errClear)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "auth_index": result.CredentialID, "models": append([]string{}, result.ClearedModels...)})
}
