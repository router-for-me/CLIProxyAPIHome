package userapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const credentialOwner = "credentialOwner"

func (h *Handler) requireCredentialOwner(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx, cancel := requestContext(c)
	user, ok := h.authenticatedUser(c, ctx, authFields{})
	cancel()
	if !ok {
		c.Abort()
		return
	}
	c.Set(credentialOwner, user.ID)
}

func credentialError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		respondError(c, http.StatusNotFound, "not_found", nil)
	case errors.Is(err, cluster.ErrAPIKeyExists):
		respondError(c, http.StatusConflict, "api_key_exists", nil)
	case errors.Is(err, cluster.ErrAccountConflict):
		respondError(c, http.StatusConflict, "account_conflict", nil)
	case errors.Is(err, cluster.ErrReauthorizationUnsupported):
		respondError(c, http.StatusBadRequest, "reauthorization_unsupported", nil)
	case errors.Is(err, cluster.ErrUserOAuthLimit):
		respondError(c, http.StatusTooManyRequests, "oauth_session_limit", nil)
	case errors.Is(err, cluster.ErrOAuthSessionNotPending):
		respondError(c, http.StatusConflict, "oauth_session_inactive", nil)
	case errors.Is(err, cluster.ErrProxyCapacity):
		respondError(c, http.StatusServiceUnavailable, "account_capacity_exhausted", nil)
	case errors.Is(err, cluster.ErrProxyUnavailable):
		respondError(c, http.StatusServiceUnavailable, "account_service_unavailable", nil)
	default:
		respondError(c, http.StatusInternalServerError, "credential_operation_failed", err)
	}
}

func quotaResponse(q cluster.QuotaCredentialSnapshot) gin.H {
	windows := make([]gin.H, 0, len(q.Windows))
	for _, w := range q.Windows {
		windows = append(windows, gin.H{"id": w.ID, "status": w.Status, "unit": w.Unit, "remaining": w.Remaining, "remaining_ratio": w.RemainingRatio,
			"limit": w.Limit, "used": w.Used, "used_ratio": w.UsedRatio, "is_unlimited": w.IsUnlimited, "reset_at": w.ResetAt, "window_seconds": w.WindowSeconds})
	}
	return gin.H{"status": q.QuotaStatus, "freshness": q.Freshness, "observed_at": q.ObservedAt, "reset_at": q.EarliestResetAt, "windows": windows}
}

func credentialResponse(item cluster.UserCredential) gin.H {
	a := item.Auth
	email, _ := a.Metadata["email"].(string)
	username, _ := a.Metadata["username"].(string)
	userName, _ := a.Metadata["user_name"].(string)
	var refreshed any
	if !a.LastRefreshedAt.IsZero() {
		refreshed = a.LastRefreshedAt
	}
	masked := ""
	if key := item.Key.APIKey; len(key) > 8 {
		masked = "••••" + key[len(key)-4:]
	}
	return gin.H{"id": a.ID, "name": firstNonEmpty(email, username, userName, item.AccountID, a.Provider), "provider": a.Provider, "account_id": item.AccountID,
		"supports_reauthorization": cluster.SupportsOAuthReauthorization(a),
		"status":                   a.Status, "disabled": a.Disabled, "service_available": item.ServiceAvailable, "created_at": a.CreatedAt,
		"last_refreshed_at": refreshed, "api_key_id": item.Key.ID, "key_type": cluster.APIKeyDedicated, "masked_key": masked, "quota": quotaResponse(item.Quota)}
}

func (h *Handler) readCredentials(c *gin.Context) {
	ctx, cancel := requestContext(c)
	defer cancel()
	id := c.Param("id")
	rows, errRows := h.repo.UserCredentials(ctx, c.GetUint(credentialOwner), id)
	if errRows != nil {
		credentialError(c, errRows)
		return
	}
	if id != "" {
		c.JSON(http.StatusOK, credentialResponse(rows[0]))
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		items = append(items, credentialResponse(row))
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (h *Handler) collectCredentialQuota(c *gin.Context) {
	ctx, cancel := requestContext(c)
	defer cancel()
	a, _, errGet := h.repo.GetAuth(ctx, c.Param("id"))
	if errGet != nil {
		credentialError(c, errGet)
		return
	}
	if a == nil || a.OwnerUserID == nil || *a.OwnerUserID != c.GetUint(credentialOwner) {
		credentialError(c, gorm.ErrRecordNotFound)
		return
	}
	if h.QuotaRecollect == nil || h.repo.CheckPrivateProxy(ctx, a) != nil {
		credentialError(c, cluster.ErrProxyUnavailable)
		return
	}
	accepted, errTrigger := h.QuotaRecollect.TriggerCollection(ctx, map[string]struct{}{a.ID: {}}, nil)
	if errTrigger != nil {
		credentialError(c, errTrigger)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"accepted": accepted})
}

func (h *Handler) changeCredential(c *gin.Context) {
	var body struct {
		Disabled *bool `json:"disabled"`
	}
	if c.Request.Method == http.MethodPatch {
		if !decodeJSONBody(c, &body) {
			return
		}
		if body.Disabled == nil {
			respondError(c, http.StatusBadRequest, "disabled_required", nil)
			return
		}
	}
	ctx, cancel := requestContext(c)
	defer cancel()
	if errChange := h.repo.ChangeUserCredential(ctx, c.GetUint(credentialOwner), c.Param("id"), body.Disabled); errChange != nil {
		credentialError(c, errChange)
		return
	}
	h.refreshCredential(ctx, c.Param("id"))
	respondOK(c)
}

// The database transaction has committed. Cluster events retry local refresh
// if a client disconnects or a reload fails after a successful mutation.
func (h *Handler) refreshCredential(ctx context.Context, id string) {
	// Record deletions before the full reload merges in-flight index updates.
	errReload := h.runtime.RefreshClusterAuthIndex(ctx, id)
	if errReload == nil {
		errReload = h.runtime.ReloadAuths(ctx)
	}
	if errReload != nil {
		log.Warn("credential reload deferred to cluster event")
	}
}

func respondPrivateKey(c *gin.Context, key *cluster.APIKeyRecord, err error) {
	if err != nil {
		credentialError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": key.ID, "key_type": key.KeyType(), "api_key": key.APIKey})
}

func (h *Handler) readPrivateKey(c *gin.Context) {
	ctx, cancel := requestContext(c)
	defer cancel()
	owner := c.GetUint(credentialOwner)
	if id := c.Param("id"); id != "" {
		key, errRead := h.repo.UserCredentialKey(ctx, owner, id)
		respondPrivateKey(c, key, errRead)
		return
	}
	key, errRead := h.repo.UserPrivatePoolKey(ctx, owner)
	respondPrivateKey(c, key, errRead)
}

func (h *Handler) createPrivatePoolKey(c *gin.Context) {
	next, errGenerate := generateAPIKey(cluster.APIKeyPrivatePool)
	if errGenerate != nil {
		credentialError(c, errGenerate)
		return
	}
	ctx, cancel := requestContext(c)
	defer cancel()
	key, errCreate := h.repo.CreateAPIKeyForUser(ctx, c.GetUint(credentialOwner), cluster.APIKeyUserUpdate{PrivatePool: true, APIKey: &next})
	respondPrivateKey(c, key, errCreate)
}

func (h *Handler) rotatePrivateKey(c *gin.Context) {
	id := c.Param("id")
	kind := cluster.APIKeyDedicated
	if id == "" {
		kind = cluster.APIKeyPrivatePool
	}
	next, errGenerate := generateAPIKey(kind)
	if errGenerate != nil {
		credentialError(c, errGenerate)
		return
	}
	ctx, cancel := requestContext(c)
	defer cancel()
	update := cluster.APIKeyUserUpdate{CredentialID: id, PrivatePool: kind == cluster.APIKeyPrivatePool, APIKey: &next}
	key, errRotate := h.repo.UpdateAPIKeyForUser(ctx, c.GetUint(credentialOwner), 0, "", update)
	respondPrivateKey(c, key, errRotate)
}

func (h *Handler) deletePrivatePoolKey(c *gin.Context) {
	ctx, cancel := requestContext(c)
	defer cancel()
	if errDelete := h.repo.DeleteUserPrivatePoolKey(ctx, c.GetUint(credentialOwner)); errDelete != nil {
		credentialError(c, errDelete)
		return
	}
	respondOK(c)
}
