package management

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

func (h *Handler) GetTransactionDetails(c *gin.Context) {
	ctx, cancel := h.requestContext(c)
	defer cancel()
	status, errRead := h.repo.TransactionDetails(ctx)
	if errRead != nil {
		respondError(c, http.StatusInternalServerError, "transaction_details_read_failed", nil)
		return
	}
	c.JSON(http.StatusOK, status)
}

func (h *Handler) PutTransactionDetails(c *gin.Context) {
	var body struct {
		Enabled  *bool  `json:"enabled"`
		Duration *int64 `json:"duration"`
	}
	if errBind := c.ShouldBindJSON(&body); errBind != nil || body.Enabled == nil {
		respondError(c, http.StatusBadRequest, "invalid_body", nil)
		return
	}
	var duration time.Duration
	if *body.Enabled {
		duration = 10 * time.Minute
		if body.Duration != nil {
			if *body.Duration < 1 || *body.Duration > 86400 {
				respondError(c, http.StatusBadRequest, "invalid_duration", nil)
				return
			}
			duration = time.Duration(*body.Duration) * time.Second
		}
	} else if body.Duration != nil && *body.Duration != 0 {
		respondError(c, http.StatusBadRequest, "invalid_duration", nil)
		return
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	status, errWrite := h.repo.SetTransactionDetails(ctx, duration)
	if errWrite != nil {
		respondError(c, http.StatusInternalServerError, "transaction_details_update_failed", nil)
		return
	}
	c.JSON(http.StatusOK, status)
}
