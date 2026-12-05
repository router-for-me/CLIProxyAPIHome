package cluster

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	log "github.com/sirupsen/logrus"
)

const (
	credentialRefreshTimeout = 30 * time.Second
	refreshLeaseAttribute    = "__home_refresh_lease"
	refreshLeaseDuration     = 5 * time.Minute
	refreshFinalizeTimeout   = 10 * time.Second
)

type RefreshController struct {
	coordinator      *Coordinator
	runtime          *home.Runtime
	repo             *Repository
	forwardTLSConfig *tls.Config
	forwardRefresh   func(context.Context, *ClusterNodeRecord, string, string, string, *tls.Config) ([]byte, error)
	refreshLocks     sync.Map
}

type contextRefreshLock struct {
	semaphore chan struct{}
}

func newContextRefreshLock() *contextRefreshLock {
	lock := &contextRefreshLock{semaphore: make(chan struct{}, 1)}
	lock.semaphore <- struct{}{}
	return lock
}

func (l *contextRefreshLock) Lock(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-l.semaphore:
		return nil
	}
}

func (l *contextRefreshLock) Unlock() {
	l.semaphore <- struct{}{}
}

// NewRefreshController creates a new refresh controller.
func NewRefreshController(coordinator *Coordinator, runtime *home.Runtime, repo *Repository, forwardTLSConfig *tls.Config) *RefreshController {
	controller := &RefreshController{
		coordinator:      coordinator,
		runtime:          runtime,
		repo:             repo,
		forwardTLSConfig: forwardTLSConfig,
		forwardRefresh:   ForwardRefreshToMasterObserved,
	}
	if runtime != nil && runtime.CoreManager() != nil {
		runtime.CoreManager().SetAutoRefreshHandler(func(ctx context.Context, auth *coreauth.Auth) error {
			if auth == nil {
				return coreauth.ErrRefreshUnsupported
			}
			authIndex := strings.TrimSpace(auth.Index)
			if authIndex == "" {
				authIndex = strings.TrimSpace(auth.ID)
			}
			_, errRefresh := controller.refreshLocal(ctx, authIndex, coreauth.AccessTokenSHA256(auth), true)
			return errRefresh
		})
	}
	return controller
}

// OnMasterChanged handles an on master changed.
func (c *RefreshController) OnMasterChanged(isMaster bool) {
	if c == nil || c.runtime == nil {
		return
	}
	if isMaster {
		if c.CanAutoRefresh() {
			c.runtime.StartAutoRefresh(context.Background())
		}
		return
	}
	c.runtime.StopAutoRefresh()
}

// CanAutoRefresh reports whether can auto refresh.
func (c *RefreshController) CanAutoRefresh() bool {
	if c == nil || c.coordinator == nil {
		return false
	}
	return c.coordinator.IsMaster()
}

// RefreshNow refreshes refresh now.
func (c *RefreshController) RefreshNow(ctx context.Context, authIndex string) ([]byte, error) {
	return c.RefreshNowObserved(ctx, authIndex, "")
}

// RefreshNowObserved refreshes unless the master already stores a newer token.
func (c *RefreshController) RefreshNowObserved(ctx context.Context, authIndex, observedAccessTokenSHA256 string) ([]byte, error) {
	if c == nil || c.runtime == nil {
		return nil, fmt.Errorf("cluster refresh: runtime is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	refreshCtx, cancelRefresh := context.WithTimeout(ctx, credentialRefreshTimeout)
	defer cancelRefresh()
	if c.coordinator == nil || c.repo == nil {
		return c.runtime.RefreshNowLocalObserved(refreshCtx, authIndex, observedAccessTokenSHA256)
	}
	master, errMaster := c.coordinator.CurrentMaster(refreshCtx)
	if errMaster != nil {
		return nil, fmt.Errorf("cluster refresh master lookup: %w", errMaster)
	}
	if c.isSelf(master) {
		return c.refreshLocalWithLock(refreshCtx, authIndex, observedAccessTokenSHA256)
	}

	forwardAuthUUID := strings.TrimSpace(authIndex)
	if core := c.runtime.CoreManager(); core != nil {
		if targetUUID, _, errTarget := c.refreshTarget(core, authIndex); errTarget == nil && strings.TrimSpace(targetUUID) != "" {
			forwardAuthUUID = targetUUID
		}
	}
	if master != nil && strings.TrimSpace(master.IP) != "" && master.Port > 0 {
		nodeSecret := c.coordinator.NodeSecret()
		if strings.TrimSpace(nodeSecret) == "" {
			return nil, fmt.Errorf("cluster refresh node secret is unavailable")
		}
		forwardRefresh := c.forwardRefresh
		if forwardRefresh == nil {
			forwardRefresh = ForwardRefreshToMasterObserved
		}
		if payload, errForward := forwardRefresh(refreshCtx, master, forwardAuthUUID, nodeSecret, observedAccessTokenSHA256, c.forwardTLSConfig); errForward == nil {
			if errSync := c.syncForwardedAuth(refreshCtx, forwardAuthUUID); errSync != nil {
				return nil, fmt.Errorf("cluster refresh sync after master success: %w", errSync)
			}
			return payload, nil
		} else {
			var authErr *coreauth.Error
			if errors.As(errForward, &authErr) && authErr != nil && strings.TrimSpace(authErr.Code) != "" {
				if errSync := c.syncForwardedAuth(refreshCtx, forwardAuthUUID); errSync != nil {
					log.Warnf("cluster refresh forwarded auth sync failed | auth=%s err=%v", forwardAuthUUID, errSync)
					switch strings.ToLower(strings.TrimSpace(authErr.Code)) {
					case "authentication_error", "refresh_temporarily_unavailable", "refresh_unsupported", coreauth.ErrorCodeRefreshOutcomeUnknown:
						if errFailClosed := c.applyForwardedRefreshFailureInMemory(refreshCtx, forwardAuthUUID, authErr); errFailClosed != nil {
							log.Warnf("cluster refresh forwarded auth fail-closed update failed | auth=%s err=%v", forwardAuthUUID, errFailClosed)
						}
					}
				}
				return nil, errForward
			}
			return nil, fmt.Errorf("cluster refresh forward to master: %w", errForward)
		}
	} else {
		return nil, fmt.Errorf("cluster refresh master is unavailable")
	}
	return nil, fmt.Errorf("cluster refresh master is unavailable")
}

// syncForwardedAuth applies the state already persisted by the master without
// retrying the provider refresh on the standby.
func (c *RefreshController) syncForwardedAuth(ctx context.Context, authUUID string) error {
	if c == nil || c.runtime == nil || c.repo == nil {
		return fmt.Errorf("cluster refresh: controller is not ready")
	}
	authUUID = strings.TrimSpace(authUUID)
	if authUUID == "" {
		return fmt.Errorf("cluster auth uuid is required")
	}
	auth, _, errAuth := c.repo.GetAuth(ctx, authUUID)
	if errAuth != nil {
		return errAuth
	}
	if errIndex := c.runtime.RefreshClusterAuthIndex(ctx, authUUID); errIndex != nil {
		return errIndex
	}
	_, errUpdate := c.runtime.UpdateAuthInMemory(ctx, auth)
	return errUpdate
}

// applyForwardedRefreshFailureInMemory applies the master's refresh outcome
// when the standby cannot reload the persisted state. A locally known-safe
// Antigravity token remains dispatchable outside the request safety window.
func (c *RefreshController) applyForwardedRefreshFailureInMemory(ctx context.Context, authUUID string, authErr *coreauth.Error) error {
	if c == nil || c.runtime == nil {
		return fmt.Errorf("cluster refresh: runtime is nil")
	}
	core := c.runtime.CoreManager()
	if core == nil {
		return fmt.Errorf("cluster refresh: core manager is nil")
	}
	auth, ok := core.GetByIndex(authUUID)
	if !ok || auth == nil {
		auth, ok = core.GetByID(authUUID)
	}
	if !ok || auth == nil {
		return nil
	}
	now := time.Now().UTC()
	lastError := &coreauth.Error{}
	if authErr != nil {
		*lastError = *authErr
		if authErr.Upstream != nil {
			lastError.Upstream = &coreauth.UpstreamResponse{
				Status: authErr.Upstream.Status,
				Body:   append([]byte(nil), authErr.Upstream.Body...),
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(lastError.Code)) {
	case "authentication_error":
		if strings.TrimSpace(lastError.Message) == "" {
			lastError.Message = "credential unauthorized"
		}
		if lastError.HTTPStatus == 0 {
			lastError.HTTPStatus = http.StatusUnauthorized
		}
		auth.Disabled = true
		auth.Unavailable = true
		auth.RuntimeRefreshBlocked = false
		auth.Status = coreauth.StatusDisabled
		auth.StatusMessage = "unauthorized"
		auth.NextRetryAfter = time.Time{}
		auth.NextRefreshAfter = time.Time{}
		auth.LastRefreshError = nil
		auth.Quota = coreauth.QuotaState{}
		auth.UpdatedAt = now
		auth.LastError = lastError
	case "refresh_temporarily_unavailable", coreauth.ErrorCodeRefreshOutcomeUnknown:
		if strings.TrimSpace(lastError.Message) == "" {
			lastError.Message = "credential refresh temporarily unavailable"
		}
		if lastError.HTTPStatus == 0 {
			lastError.HTTPStatus = http.StatusServiceUnavailable
		}
		lastError.Retryable = true
		if lastError.Code == coreauth.ErrorCodeRefreshOutcomeUnknown {
			lastError.Code = "refresh_temporarily_unavailable"
			lastError.Message = "credential refresh temporarily unavailable"
		}
		coreauth.ApplyRefreshFailureState(auth, lastError, now)
	case "refresh_unsupported":
		if strings.TrimSpace(lastError.Message) == "" {
			lastError.Message = "token refresh is not supported for this provider"
		}
		coreauth.ApplyUnsupportedRefreshBackoff(auth, now)
		auth.LastRefreshError = lastError
		if auth.LastError != nil && strings.EqualFold(strings.TrimSpace(auth.LastError.Code), "refresh_unsupported") {
			auth.LastError = lastError
		}
	default:
		return fmt.Errorf("cluster refresh: unsupported forwarded error %q", lastError.Code)
	}
	_, errUpdate := c.runtime.UpdateAuthInMemory(ctx, auth)
	return errUpdate
}

// isSelf reports whether self.
func (c *RefreshController) isSelf(node *ClusterNodeRecord) bool {
	if c == nil || c.coordinator == nil || node == nil {
		return false
	}
	return strings.TrimSpace(node.IP) == strings.TrimSpace(c.coordinator.node.IP) && node.Port == c.coordinator.node.Port
}

func (c *RefreshController) refreshLocalWithLock(ctx context.Context, authIndex, observedAccessTokenSHA256 string) ([]byte, error) {
	return c.refreshLocal(ctx, authIndex, observedAccessTokenSHA256, false)
}

// refreshLocal claims a short persisted lease, performs OAuth outside
// the transaction, then applies the result only while the lease is still owned.
func (c *RefreshController) refreshLocal(ctx context.Context, authIndex, observedAccessTokenSHA256 string, automatic bool) ([]byte, error) {
	if c == nil || c.runtime == nil || c.repo == nil {
		return nil, fmt.Errorf("cluster refresh: controller is not ready")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	finishRefresh, errBegin := beginRefresh()
	if errBegin != nil {
		return nil, errBegin
	}
	defer finishRefresh()
	refreshCtx, cancelRefresh := context.WithTimeout(ctx, credentialRefreshTimeout)
	defer cancelRefresh()
	core := c.runtime.CoreManager()
	if core == nil {
		return nil, fmt.Errorf("cluster refresh: core manager is nil")
	}

	requestedIndex := strings.TrimSpace(authIndex)
	if requestedIndex == "" {
		return nil, fmt.Errorf("auth manager: missing auth index")
	}
	targetUUID, targetIndex, errTarget := c.refreshTarget(core, requestedIndex)
	if errTarget != nil {
		return nil, errTarget
	}

	lockValue, _ := c.refreshLocks.LoadOrStore(targetUUID, newContextRefreshLock())
	refreshLock := lockValue.(*contextRefreshLock)
	if errLock := refreshLock.Lock(refreshCtx); errLock != nil {
		return nil, errLock
	}
	defer refreshLock.Unlock()
	// A refresh that waited on this credential's lock while a drain began must not start one.
	if refreshDraining.Load() {
		return nil, errRefreshDraining
	}

	now := time.Now().UTC()
	leaseID := newRefreshLeaseID()
	var refreshErr error
	var beforeClaim *coreauth.Auth
	skipRefresh := false
	leased, _, leaseClaimed, errClaim := c.repo.MutateAuth(refreshCtx, targetUUID, "refresh-claim", func(auth *coreauth.Auth) bool {
		if auth.Disabled || auth.Status == coreauth.StatusDisabled {
			refreshErr = newClusterUnauthorizedRefreshError()
			if snapshot := auth.Clone(); snapshot.LastError != nil && strings.EqualFold(strings.TrimSpace(snapshot.LastError.Code), "authentication_error") {
				refreshErr = snapshot.LastError
			}
			skipRefresh = true
			return false
		}
		// The scheduler's cached auth may predate a TOS suspension recorded in the database.
		if automatic && coreauth.HasAntigravityTOSViolation(auth) {
			if cfg := c.runtime.Config(); cfg != nil && cfg.Antigravity.SkipRefreshOnTOSViolation {
				skipRefresh = true
				return false
			}
		}
		if coreauth.AuthIsNewerThanObserved(auth, observedAccessTokenSHA256) {
			skipRefresh = true
			return false
		}
		if refreshLeaseActive(auth, now) {
			refreshErr = coreauth.NewTransientRefreshError()
			skipRefresh = true
			return false
		}
		if coreauth.RefreshRetryBackoffOpen(auth, now) {
			refreshErr = coreauth.NewTransientRefreshError()
			if snapshot := auth.Clone(); snapshot != nil {
				refreshError := snapshot.LastRefreshError
				if refreshError == nil {
					refreshError = snapshot.LastError
				}
				if refreshError != nil {
					switch strings.ToLower(strings.TrimSpace(refreshError.Code)) {
					case "refresh_temporarily_unavailable", "refresh_unsupported", coreauth.ErrorCodeRefreshOutcomeUnknown:
						refreshErr = refreshError
					}
				}
			}
			skipRefresh = true
			return false
		}
		beforeClaim = auth.Clone()
		if auth.Attributes == nil {
			auth.Attributes = make(map[string]string)
		}
		auth.Attributes[refreshLeaseAttribute] = leaseID
		coreauth.ApplyRefreshPendingState(auth, now)
		auth.NextRefreshAfter = now.Add(refreshLeaseDuration)
		return true
	})
	if errClaim != nil {
		return nil, errClaim
	}
	updated := leased
	if !skipRefresh && leaseClaimed {
		// Once claimed, a stop must not abort the provider call: the provider may already have
		// rotated the refresh token, and only this call's write-back keeps the new one.
		providerDeadline, _ := refreshCtx.Deadline()
		providerCtx, cancelProvider := context.WithDeadline(context.WithoutCancel(refreshCtx), providerDeadline)
		refreshed, errRefresh := core.RefreshAuthCredential(providerCtx, leased.Clone())
		cancelProvider()
		refreshErr = errRefresh
		if refreshed == nil {
			refreshed = leased.Clone()
		}

		finalizeCtx, cancelFinalize := context.WithTimeout(context.WithoutCancel(refreshCtx), refreshFinalizeTimeout)
		finalized, finalizedLease, refreshSuperseded, disabledTarget, errFinalize := c.retryRefreshFinalize(finalizeCtx, targetUUID, leaseID, leased, beforeClaim, refreshed, refreshErr)
		cancelFinalize()
		if errFinalize != nil {
			finishContinued := holdRefresh()
			go func() {
				defer finishContinued()
				c.continueRefreshFinalize(targetUUID, leaseID, leased.Clone(), beforeClaim.Clone(), refreshed.Clone(), refreshErr, now.Add(refreshLeaseDuration))
			}()
			return nil, errFinalize
		}
		updated = finalized
		noteRefreshRejection(targetUUID, refreshErr, finalized, finalizedLease, refreshSuperseded, disabledTarget)
		switch {
		case disabledTarget:
			refreshErr = newClusterUnauthorizedRefreshError()
			if updated != nil && updated.LastError != nil && strings.EqualFold(strings.TrimSpace(updated.LastError.Code), "authentication_error") {
				refreshErr = updated.LastError
			}
		case refreshSuperseded:
			refreshErr = nil
		case !finalizedLease:
			refreshErr = coreauth.NewTransientRefreshError()
		}
	}

	if updated == nil {
		return nil, fmt.Errorf("auth manager: auth not found")
	}
	syncCtx, cancelSync := context.WithTimeout(context.WithoutCancel(refreshCtx), refreshFinalizeTimeout)
	defer cancelSync()
	if errIndex := c.runtime.RefreshClusterAuthIndex(syncCtx, targetUUID); errIndex != nil {
		if refreshErr != nil {
			log.Warnf("cluster refresh index sync failed after persisted refresh failure | auth=%s err=%v", targetUUID, errIndex)
			if _, errFailClosed := c.runtime.UpdateAuthInMemory(syncCtx, updated); errFailClosed != nil {
				log.Warnf("cluster refresh fail-closed memory update failed | auth=%s err=%v", targetUUID, errFailClosed)
			}
			return nil, refreshErr
		}
		return nil, errIndex
	}
	updatedInMemory, errUpdate := c.runtime.UpdateAuthInMemory(syncCtx, updated)
	if errUpdate != nil {
		if refreshErr != nil {
			log.Warnf("cluster refresh memory sync failed after persisted refresh failure | auth=%s err=%v", targetUUID, errUpdate)
			return nil, refreshErr
		}
		return nil, errUpdate
	}
	updated = updatedInMemory
	if updated.Disabled || updated.Status == coreauth.StatusDisabled {
		if updated.LastError != nil && strings.EqualFold(strings.TrimSpace(updated.LastError.Code), "authentication_error") {
			return nil, updated.LastError
		}
		return nil, newClusterUnauthorizedRefreshError()
	}
	if refreshErr != nil {
		if coreauth.AuthIsNewerThanObserved(updated, observedAccessTokenSHA256) {
			return home.BuildRefreshPayload(updated, c.runtime.Config())
		}
		if coreauth.CanUseObservedTokenAfterRefreshFailure(updated, observedAccessTokenSHA256, refreshErr, time.Now().UTC()) {
			return home.BuildRefreshPayload(updated, c.runtime.Config())
		}
		return nil, refreshErr
	}
	if targetIndex != requestedIndex {
		if requested, ok := core.GetByIndex(requestedIndex); ok && requested != nil {
			return home.BuildRefreshPayload(requested, c.runtime.Config())
		}
		return nil, fmt.Errorf("auth manager: auth not found")
	}
	return home.BuildRefreshPayload(updated, c.runtime.Config())
}

func (c *RefreshController) retryRefreshFinalize(ctx context.Context, targetUUID, leaseID string, leased, beforeClaim, refreshed *coreauth.Auth, errRefresh error) (*coreauth.Auth, bool, bool, bool, error) {
	for {
		finalized, finalizedLease, refreshSuperseded, disabledTarget, errFinalize := c.finalizeRefreshLease(ctx, targetUUID, leaseID, leased, beforeClaim, refreshed, errRefresh)
		if errFinalize == nil {
			return finalized, finalizedLease, refreshSuperseded, disabledTarget, nil
		}
		select {
		case <-ctx.Done():
			return nil, false, false, false, errFinalize
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *RefreshController) finalizeRefreshLease(ctx context.Context, targetUUID, leaseID string, leased, beforeClaim, refreshed *coreauth.Auth, errRefresh error) (*coreauth.Auth, bool, bool, bool, error) {
	refreshSuperseded := false
	disabledTarget := false
	finalized, _, finalizedLease, errFinalize := c.repo.MutateAuth(ctx, targetUUID, "refresh-finalize", func(current *coreauth.Auth) bool {
		if current.Attributes == nil || current.Attributes[refreshLeaseAttribute] != leaseID {
			return false
		}
		if current.Disabled || current.Status == coreauth.StatusDisabled {
			clearRefreshLease(current)
			disabledTarget = true
			return true
		}
		if coreauth.AuthIsNewerThanObserved(current, coreauth.AccessTokenSHA256(leased)) || codexRefreshGrantReplaced(current, leased) {
			clearRefreshLease(current)
			if beforeClaim != nil && current.NextRefreshAfter.Equal(leased.NextRefreshAfter) {
				current.NextRefreshAfter = beforeClaim.NextRefreshAfter
			}
			refreshSuperseded = true
			return true
		}
		merged := mergeClusterRefreshOutcome(current, leased, refreshed, errRefresh, time.Now().UTC())
		clearRefreshLease(merged)
		*current = *merged
		return true
	})
	return finalized, finalizedLease, refreshSuperseded, disabledTarget, errFinalize
}

func (c *RefreshController) continueRefreshFinalize(targetUUID, leaseID string, leased, beforeClaim, refreshed *coreauth.Auth, errRefresh error, deadline time.Time) {
	if c == nil || c.repo == nil || c.runtime == nil || leased == nil || refreshed == nil {
		return
	}
	for time.Now().UTC().Before(deadline) {
		attemptCtx, cancelAttempt := context.WithTimeout(context.Background(), 5*time.Second)
		finalized, finalizedLease, superseded, disabledTarget, errFinalize := c.finalizeRefreshLease(attemptCtx, targetUUID, leaseID, leased, beforeClaim, refreshed, errRefresh)
		cancelAttempt()
		if errFinalize == nil {
			noteRefreshRejection(targetUUID, errRefresh, finalized, finalizedLease, superseded, disabledTarget)
			if finalizedLease && finalized != nil {
				syncCtx, cancelSync := context.WithTimeout(context.Background(), refreshFinalizeTimeout)
				if errSync := c.syncForwardedAuth(syncCtx, targetUUID); errSync != nil {
					log.Warnf("cluster refresh background finalization sync failed | auth=%s err=%v", targetUUID, errSync)
				}
				cancelSync()
			}
			return
		}
		wait := 250 * time.Millisecond
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			return
		}
		timer := time.NewTimer(wait)
		<-timer.C
	}
	log.Warnf("cluster refresh background finalization expired | auth=%s", targetUUID)
}

func newClusterUnauthorizedRefreshError() *coreauth.Error {
	return &coreauth.Error{Code: "authentication_error", Message: "credential unauthorized", HTTPStatus: http.StatusUnauthorized}
}

func newRefreshLeaseID() string {
	var raw [16]byte
	if _, errRead := rand.Read(raw[:]); errRead == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%d", time.Now().UTC().UnixNano())
}

func refreshLeaseActive(auth *coreauth.Auth, now time.Time) bool {
	return auth != nil && auth.Attributes != nil && strings.TrimSpace(auth.Attributes[refreshLeaseAttribute]) != "" && auth.NextRefreshAfter.After(now)
}

func clearRefreshLease(auth *coreauth.Auth) {
	if auth == nil || auth.Attributes == nil {
		return
	}
	delete(auth.Attributes, refreshLeaseAttribute)
	if len(auth.Attributes) == 0 {
		auth.Attributes = nil
	}
}

func codexRefreshGrantReplaced(current, before *coreauth.Auth) bool {
	if current == nil || before == nil || !strings.EqualFold(strings.TrimSpace(before.Provider), "codex") {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(current.Provider), "codex") {
		return true
	}
	currentToken, _ := current.Metadata["refresh_token"].(string)
	beforeToken, _ := before.Metadata["refresh_token"].(string)
	return strings.TrimSpace(currentToken) != strings.TrimSpace(beforeToken)
}

func mergeClusterRefreshOutcome(current, base, refreshed *coreauth.Auth, errRefresh error, now time.Time) *coreauth.Auth {
	if current == nil {
		return refreshed
	}
	merged := current.Clone()
	if refreshed == nil {
		return merged
	}
	refreshed = refreshed.Clone()
	if codexRefreshGrantReplaced(current, base) {
		return merged
	}
	if errRefresh == nil {
		if base == nil {
			base = &coreauth.Auth{}
		}
		merged.Provider = mergeRefreshString(current.Provider, base.Provider, refreshed.Provider)
		merged.Prefix = mergeRefreshString(current.Prefix, base.Prefix, refreshed.Prefix)
		merged.Label = mergeRefreshString(current.Label, base.Label, refreshed.Label)
		merged.ProxyURL = mergeRefreshString(current.ProxyURL, base.ProxyURL, refreshed.ProxyURL)
		merged.Attributes = mergeRefreshStringMap(current.Attributes, base.Attributes, refreshed.Attributes)
		merged.Metadata = mergeRefreshMetadata(current.Metadata, base.Metadata, refreshed.Metadata)
		merged.Runtime = refreshed.Runtime
		coreauth.ApplyRefreshSuccessState(merged, now)
		if refreshed.NextRefreshAfter.After(now) {
			merged.NextRefreshAfter = refreshed.NextRefreshAfter
		}
		return merged
	}
	if refreshed.Disabled || refreshed.Status == coreauth.StatusDisabled {
		merged.Disabled = refreshed.Disabled
		merged.Unavailable = refreshed.Unavailable
		merged.RuntimeRefreshBlocked = refreshed.RuntimeRefreshBlocked
		merged.Status = refreshed.Status
		merged.StatusMessage = refreshed.StatusMessage
		merged.LastError = refreshed.LastError
		merged.LastRefreshError = refreshed.LastRefreshError
		merged.LastRefreshedAt = refreshed.LastRefreshedAt
		merged.NextRefreshAfter = refreshed.NextRefreshAfter
		merged.NextRetryAfter = refreshed.NextRetryAfter
		merged.Quota = refreshed.Quota
		merged.UpdatedAt = refreshed.UpdatedAt
		return merged
	}

	// Preserve concurrent model and quota details while applying only the
	// credential-level refresh transition to the latest persisted snapshot.
	merged.LastRefreshedAt = refreshed.LastRefreshedAt
	merged.NextRefreshAfter = refreshed.NextRefreshAfter
	refreshError := refreshed.LastRefreshError
	if refreshError == nil {
		refreshError = refreshed.LastError
	}
	unsupportedRefresh := refreshError != nil && strings.EqualFold(strings.TrimSpace(refreshError.Code), "refresh_unsupported")
	switch {
	case errors.Is(errRefresh, context.Canceled), errors.Is(errRefresh, context.DeadlineExceeded):
		// Keep the lease backoff without turning a canceled acquisition into a
		// credential availability failure.
	case unsupportedRefresh:
		coreauth.ApplyUnsupportedRefreshBackoff(merged, now)
		merged.NextRefreshAfter = refreshed.NextRefreshAfter
		merged.LastRefreshError = refreshError
	default:
		coreauth.ApplyRefreshFailureState(merged, errRefresh, now)
		if !refreshed.NextRefreshAfter.IsZero() && (merged.NextRefreshAfter.IsZero() || refreshed.NextRefreshAfter.Before(merged.NextRefreshAfter)) {
			merged.NextRefreshAfter = refreshed.NextRefreshAfter
		}
	}
	if merged.UpdatedAt.Before(refreshed.UpdatedAt) {
		merged.UpdatedAt = refreshed.UpdatedAt
	}
	return merged
}

func mergeRefreshString(current, base, refreshed string) string {
	if current == base && refreshed != base {
		return refreshed
	}
	return current
}

func mergeRefreshStringMap(current, base, refreshed map[string]string) map[string]string {
	merged := make(map[string]string, len(current)+len(refreshed))
	for key, value := range current {
		merged[key] = value
	}
	keys := make(map[string]struct{}, len(base)+len(refreshed))
	for key := range base {
		keys[key] = struct{}{}
	}
	for key := range refreshed {
		keys[key] = struct{}{}
	}
	for key := range keys {
		baseValue, baseOK := base[key]
		refreshedValue, refreshedOK := refreshed[key]
		if baseOK == refreshedOK && baseValue == refreshedValue {
			continue
		}
		currentValue, currentOK := current[key]
		if currentOK != baseOK || currentValue != baseValue {
			continue
		}
		if refreshedOK {
			merged[key] = refreshedValue
		} else {
			delete(merged, key)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

func mergeRefreshMetadata(current, base, refreshed map[string]any) map[string]any {
	merged := make(map[string]any, len(current)+len(refreshed))
	for key, value := range current {
		merged[key] = value
	}
	keys := make(map[string]struct{}, len(base)+len(refreshed))
	for key := range base {
		keys[key] = struct{}{}
	}
	for key := range refreshed {
		keys[key] = struct{}{}
	}
	for key := range keys {
		baseValue, baseOK := base[key]
		refreshedValue, refreshedOK := refreshed[key]
		if baseOK == refreshedOK && reflect.DeepEqual(baseValue, refreshedValue) {
			continue
		}
		currentValue, currentOK := current[key]
		if currentOK != baseOK || !reflect.DeepEqual(currentValue, baseValue) {
			continue
		}
		if refreshedOK {
			merged[key] = refreshedValue
		} else {
			delete(merged, key)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// refreshTarget refreshes a target.
func (c *RefreshController) refreshTarget(core *coreauth.Manager, authIndex string) (string, string, error) {
	// Resolve credential context before calling upstream OAuth services.
	if core == nil {
		return "", "", fmt.Errorf("cluster refresh: core manager is nil")
	}
	requested, okRequested := core.GetByIndex(authIndex)
	if !okRequested || requested == nil {
		return "", "", fmt.Errorf("auth manager: auth not found")
	}

	target := requested
	targetIndex := authIndex

	uuid := strings.TrimSpace(target.ID)
	if uuid == "" {
		uuid = strings.TrimSpace(target.Index)
	}
	if uuid == "" {
		return "", "", fmt.Errorf("auth manager: auth not found")
	}
	if targetIndex == "" {
		targetIndex = uuid
	}
	return uuid, targetIndex, nil
}
