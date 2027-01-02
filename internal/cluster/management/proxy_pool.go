package management

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

const defaultProxyMaxUsers = 4

type proxyPoolRequest struct {
	MaxUsers             *int    `json:"max_users"`
	FailureThreshold     *int    `json:"failure_threshold"`
	CheckIntervalSeconds *int    `json:"check_interval_seconds"`
	Name                 *string `json:"name"`
	ProxyURL             *string `json:"proxy_url"`
	Enabled              *bool   `json:"enabled"`
	Scope                *string `json:"scope"`
	Priority             *int    `json:"priority"`
	Note                 *string `json:"note"`
}

func (h *Handler) ListProxyPoolItems(c *gin.Context) {
	ctx, cancel := h.requestContext(c)
	defer cancel()

	records, errRecords := h.repo.ListProxyPoolItems(ctx)
	if errRecords != nil {
		respondError(c, http.StatusInternalServerError, "proxy_pool_load_failed", errRecords)
		return
	}
	counts, errRead := h.repo.ProxyOccupancy(ctx)
	if errRead != nil {
		respondError(c, http.StatusInternalServerError, "proxy_occupancy_unavailable", nil)
		return
	}
	items := make([]gin.H, 0, len(records))
	var capacity, bound, reserved, remaining, passed, failed, public int
	for i := range records {
		p := &records[i]
		o := counts[p.ID]
		capacity += p.MaxUsers
		bound += o.BoundUsers
		public += o.PublicCredentials
		reserved += o.ReservedUsers
		remaining += o.Remaining(p)
		switch p.HealthStatus {
		case cluster.ProxyPoolTestResultPassed:
			passed++
		case cluster.ProxyPoolTestResultFailed:
			failed++
		}
		items = append(items, proxyPoolResponse(p, o))
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "stats": gin.H{
		"total": len(records), "healthy": passed, "failed": failed, "max_users": capacity,
		"credential_count": bound, "public_credential_count": public, "private_credential_count": bound - public,
		"bound_users": bound, "reserved_users": reserved, "remaining_users": remaining,
		"load_ratio": proxyLoad(bound+reserved, capacity),
	}})
}

func (h *Handler) CreateProxyPoolItem(c *gin.Context) {
	var body proxyPoolRequest
	if errBind := c.ShouldBindJSON(&body); errBind != nil || (body.FailureThreshold != nil && *body.FailureThreshold < 1) {
		respondError(c, http.StatusBadRequest, "invalid_body", nil)
		return
	}
	update := proxyPoolUpdateFromCreateRequest(body)
	// HTTP and HTTPS entries can be stored and tested but cannot serve private credentials.
	if body.MaxUsers == nil && !proxyutil.ValidSOCKS5(update.ProxyURL) {
		update.MaxUsers = 0
	}

	ctx, cancel := h.requestContext(c)
	defer cancel()
	record, errCreate := h.repo.CreateProxyPoolItem(ctx, update)
	if errCreate != nil {
		respondError(c, http.StatusBadRequest, "invalid_body", errCreate)
		return
	}
	counts, errRead := h.repo.ProxyOccupancy(ctx)
	if errRead != nil {
		respondError(c, http.StatusInternalServerError, "proxy_occupancy_unavailable", nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "proxy_pool": proxyPoolResponse(record, counts[record.ID])})
}

func (h *Handler) UpdateProxyPoolItem(c *gin.Context) {
	var body proxyPoolRequest
	if errBind := c.ShouldBindJSON(&body); errBind != nil {
		respondError(c, http.StatusBadRequest, "invalid_body", errBind)
		return
	}
	patch := proxyPoolPatchFromRequest(body)

	ctx, cancel := h.requestContext(c)
	defer cancel()
	record, errUpdate := h.repo.PatchProxyPoolItem(ctx, c.Param("id"), patch)
	if errUpdate != nil {
		if errors.Is(errUpdate, cluster.ErrProxyCapacity) {
			respondError(c, http.StatusConflict, "proxy_unavailable", nil)
			return
		}
		if errors.Is(errUpdate, gorm.ErrRecordNotFound) {
			respondError(c, http.StatusNotFound, "proxy_pool_not_found", errUpdate)
			return
		}
		respondError(c, http.StatusBadRequest, "invalid_body", errUpdate)
		return
	}
	counts, errRead := h.repo.ProxyOccupancy(ctx)
	if errRead != nil {
		respondError(c, http.StatusInternalServerError, "proxy_occupancy_unavailable", nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "proxy_pool": proxyPoolResponse(record, counts[record.ID])})
}

func (h *Handler) DeleteProxyPoolItem(c *gin.Context) {
	ctx, cancel := h.requestContext(c)
	defer cancel()

	if errDelete := h.repo.DeleteProxyPoolItem(ctx, c.Param("id")); errDelete != nil {
		if errors.Is(errDelete, cluster.ErrProxyInUse) {
			respondError(c, http.StatusConflict, "proxy_in_use", errDelete)
			return
		}
		if errors.Is(errDelete, gorm.ErrRecordNotFound) {
			respondError(c, http.StatusNotFound, "proxy_pool_not_found", errDelete)
			return
		}
		respondError(c, http.StatusInternalServerError, "proxy_pool_delete_failed", errDelete)
		return
	}
	respondOK(c)
}

func (h *Handler) TestProxyPoolItem(c *gin.Context) {
	ctx, cancel := h.requestContext(c)
	defer cancel()

	record, errGet := h.repo.GetProxyPoolItem(ctx, c.Param("id"))
	if errGet != nil {
		if errors.Is(errGet, gorm.ErrRecordNotFound) {
			respondError(c, http.StatusNotFound, "proxy_pool_not_found", errGet)
			return
		}
		respondError(c, http.StatusInternalServerError, "proxy_pool_load_failed", errGet)
		return
	}

	result, message, errTest := h.repo.TestProxy(ctx, *record)
	if errTest != nil {
		respondError(c, http.StatusInternalServerError, "proxy_pool_test_result_update_failed", nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "result": result, "message": message})
}

func proxyPoolUpdateFromCreateRequest(body proxyPoolRequest) cluster.ProxyPoolUpdate {
	update := cluster.ProxyPoolUpdate{
		MaxUsers: defaultProxyMaxUsers,
		Enabled:  body.Enabled,
	}
	if body.MaxUsers != nil {
		update.MaxUsers = *body.MaxUsers
	}
	if body.FailureThreshold != nil {
		update.FailureThreshold = *body.FailureThreshold
	}
	if body.CheckIntervalSeconds != nil {
		update.CheckIntervalSeconds = *body.CheckIntervalSeconds
	}
	if body.Name != nil {
		update.Name = strings.TrimSpace(*body.Name)
	}
	if body.ProxyURL != nil {
		update.ProxyURL = strings.TrimSpace(*body.ProxyURL)
	}
	if body.Scope != nil {
		update.Scope = strings.TrimSpace(*body.Scope)
	}
	if body.Priority != nil {
		update.Priority = *body.Priority
	}
	if body.Note != nil {
		update.Note = strings.TrimSpace(*body.Note)
	}
	return update
}

func proxyPoolPatchFromRequest(body proxyPoolRequest) cluster.ProxyPoolPatch {
	return cluster.ProxyPoolPatch{
		MaxUsers: body.MaxUsers, FailureThreshold: body.FailureThreshold, CheckIntervalSeconds: body.CheckIntervalSeconds,
		Name:     body.Name,
		ProxyURL: body.ProxyURL,
		Enabled:  body.Enabled,
		Scope:    body.Scope,
		Priority: body.Priority,
		Note:     body.Note,
	}
}

func proxyLoad(used, capacity int) float64 {
	if capacity <= 0 {
		return 0
	}
	return float64(used) / float64(capacity)
}

func proxyPoolResponse(record *cluster.ProxyPoolRecord, o cluster.ProxyOccupancy) gin.H {
	if record == nil {
		return gin.H{}
	}
	return gin.H{
		"id":        record.ID,
		"max_users": record.MaxUsers, "bound_users": o.BoundUsers, "reserved_users": o.ReservedUsers,
		"remaining_users": o.Remaining(record), "credential_count": o.CredentialCount,
		"public_credential_count": o.PublicCredentials, "private_credential_count": o.CredentialCount - o.PublicCredentials,
		"load_ratio": proxyLoad(o.Used(), record.MaxUsers), "health_status": record.HealthStatus,
		"consecutive_failures": record.ConsecutiveFailures, "failure_threshold": record.FailureThreshold,
		"check_interval_seconds": record.CheckIntervalSeconds,
		"name":                   record.Name,
		"proxy_url":              proxyutil.NormalizeURL(record.ProxyURL),
		"enabled":                record.Enabled,
		"scope":                  record.Scope,
		"priority":               record.Priority,
		"last_tested_at":         record.LastTestedAt,
		"last_test_result":       record.LastTestResult,
		"note":                   record.Note,
		"updated_at":             record.UpdatedAt,
	}
}

func (h *Handler) ImportProxyPoolItems(c *gin.Context) {
	var body struct {
		proxyPoolRequest
		Lines []string `json:"lines"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2<<20)
	if errBind := c.ShouldBindJSON(&body); errBind != nil || (body.FailureThreshold != nil && *body.FailureThreshold < 1) {
		respondError(c, http.StatusBadRequest, "invalid_body", nil)
		return
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	result, errImport := h.repo.ImportProxies(ctx, body.Lines, proxyPoolUpdateFromCreateRequest(body.proxyPoolRequest))
	if errImport != nil {
		respondError(c, http.StatusBadRequest, "proxy_import_failed", nil)
		return
	}
	c.JSON(http.StatusOK, result)
}

func (h *Handler) PatchProxyPoolItems(c *gin.Context) {
	var body struct {
		proxyPoolRequest
		IDs []string `json:"ids"`
	}
	if errBind := c.ShouldBindJSON(&body); errBind != nil || (body.Enabled == nil && body.MaxUsers == nil && body.CheckIntervalSeconds == nil && body.FailureThreshold == nil && body.Priority == nil) ||
		body.Name != nil || body.ProxyURL != nil || body.Scope != nil || body.Note != nil {
		respondError(c, http.StatusBadRequest, "invalid_body", nil)
		return
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	records, errPatch := h.repo.PatchProxyPoolItems(ctx, body.IDs, proxyPoolPatchFromRequest(body.proxyPoolRequest))
	if errPatch != nil {
		respondError(c, http.StatusBadRequest, "proxy_update_failed", nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"updated": len(records)})
}

func (h *Handler) TestProxyPoolItems(c *gin.Context) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if errBind := c.ShouldBindJSON(&body); errBind != nil || len(body.IDs) == 0 || len(body.IDs) > 1000 {
		respondError(c, http.StatusBadRequest, "invalid_body", nil)
		return
	}
	ctx := c.Request.Context()
	records, errList := h.repo.ListProxyPoolItems(ctx)
	if errList != nil {
		respondError(c, http.StatusInternalServerError, "proxy_pool_load_failed", nil)
		return
	}
	byID := make(map[string]cluster.ProxyPoolRecord, len(records))
	for _, record := range records {
		byID[record.ID] = record
	}
	selected := make([]cluster.ProxyPoolRecord, 0, len(body.IDs))
	for _, id := range body.IDs {
		p, ok := byID[id]
		if !ok {
			respondError(c, http.StatusBadRequest, "invalid_proxy_selection", nil)
			return
		}
		selected = append(selected, p)
		delete(byID, id)
	}
	results := make([]gin.H, len(selected))
	var jobs errgroup.Group
	jobs.SetLimit(8)
	for i, p := range selected {
		jobs.Go(func() error {
			result, message, errTest := h.repo.TestProxy(ctx, p)
			results[i] = gin.H{"id": p.ID, "result": result, "message": message}
			return errTest
		})
	}
	if errTest := jobs.Wait(); errTest != nil {
		respondError(c, http.StatusInternalServerError, "proxy_pool_test_result_update_failed", nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": results})
}

// GetCredentialProxy also accepts the ID of an upstream provider API key.
func (h *Handler) GetCredentialProxy(c *gin.Context) {
	ctx, cancel := h.requestContext(c)
	defer cancel()
	auth, _, errAuth := h.repo.GetAuth(ctx, c.Param("credential_id"))
	if errors.Is(errAuth, gorm.ErrRecordNotFound) {
		respondError(c, http.StatusNotFound, "credential_not_found", nil)
		return
	}
	if errAuth != nil || auth == nil {
		respondError(c, http.StatusInternalServerError, "auth_load_failed", nil)
		return
	}
	proxies, errRead := h.repo.CredentialProxies(ctx, []*coreauth.Auth{auth})
	if errRead != nil {
		respondError(c, http.StatusInternalServerError, "credential_proxy_load_failed", nil)
		return
	}
	c.JSON(http.StatusOK, proxies[auth.ID])
}

// SetCredentialProxy assigns one public or private upstream credential.
func (h *Handler) SetCredentialProxy(c *gin.Context) {
	var body struct {
		ProxyID string `json:"proxy_id"`
	}
	if c.Request.Method == http.MethodPut {
		if errBind := c.ShouldBindJSON(&body); errBind != nil || strings.TrimSpace(body.ProxyID) == "" {
			respondError(c, http.StatusBadRequest, "proxy_id_required", nil)
			return
		}
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	if errSet := h.repo.SetCredentialProxy(ctx, c.Param("credential_id"), body.ProxyID); errSet != nil {
		switch {
		case errors.Is(errSet, cluster.ErrProxyCapacity), errors.Is(errSet, cluster.ErrProxyUnavailable):
			respondError(c, http.StatusConflict, "proxy_unavailable", nil)
		case errors.Is(errSet, gorm.ErrRecordNotFound):
			respondError(c, http.StatusNotFound, "credential_not_found", nil)
		default:
			respondError(c, http.StatusInternalServerError, "credential_proxy_update_failed", nil)
		}
		return
	}
	if errRefresh := h.refreshAuths(ctx); errRefresh != nil {
		respondError(c, http.StatusInternalServerError, "reload_failed", nil)
		return
	}
	respondOK(c)
}
