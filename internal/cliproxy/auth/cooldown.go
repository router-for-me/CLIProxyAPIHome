package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// ErrCooldownMutationUnsupported indicates that the auth store cannot apply an
// atomic cooldown reset. Home requires atomic mutation so multiple instances
// sharing one database cannot overwrite each other's credential state.
var ErrCooldownMutationUnsupported = errors.New("auth manager: cooldown reset requires an atomic state store")

// CooldownClearResult describes quota cooldown state removed by an operator.
type CooldownClearResult struct {
	CredentialID  string
	Model         string
	Cleared       bool
	ClearedModels []string
}

type cooldownClearTransition struct {
	clearedModels     []string
	clearedCredential bool
}

func (t cooldownClearTransition) changed() bool {
	return t.clearedCredential || len(t.clearedModels) > 0
}

type cooldownMutationResult struct {
	authSnapshot *Auth
	changed      bool
	adopted      bool
}

// mutateCooldownState applies one cooldown transition to the authoritative
// auth row and synchronizes the local scheduler and registry with the result.
// Both operator resets and global disable-cooling use this same pipeline so
// persisted state remains authoritative across Home nodes. persistUnchanged
// advances the row revision even when the stored state is already clean, which
// fences older result snapshots still waiting in the asynchronous save queue.
func (m *Manager) mutateCooldownState(ctx context.Context, credentialID string, now time.Time, persistUnchanged bool, mutate func(*Auth) bool) (cooldownMutationResult, error) {
	result := cooldownMutationResult{}
	if m == nil {
		return result, errors.New("auth manager: nil manager")
	}
	credentialID = strings.TrimSpace(credentialID)
	if credentialID == "" {
		return result, errors.New("auth manager: missing auth id")
	}
	if mutate == nil {
		return result, errors.New("auth manager: missing cooldown mutation")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	mutator, ok := store.(StateMutator)
	if !ok || mutator == nil {
		return result, ErrCooldownMutationUnsupported
	}

	persisted, errMutate := mutator.MutateAuthState(ctx, credentialID, func(auth *Auth) StateMutation {
		result.changed = mutate(auth)
		if result.changed || persistUnchanged {
			return StateMutationChanged
		}
		return StateMutationUnchanged
	})
	if errMutate != nil {
		return result, errMutate
	}
	if persisted == nil {
		return result, errors.New("auth manager: cooldown reset returned no auth")
	}

	result.authSnapshot, result.adopted = m.adoptPersistedCooldownState(persisted, now)
	if result.adopted && result.authSnapshot != nil {
		m.RefreshSchedulerEntry(credentialID)
		m.ReconcileRegistryModelStates(ctx, credentialID)
	}
	return result, nil
}

// ClearQuotaCooldown atomically clears model quota cooldown state for one
// credential. An empty model clears every model; a non-empty model clears only
// that canonical model key.
func (m *Manager) ClearQuotaCooldown(ctx context.Context, credentialID, model string) (CooldownClearResult, error) {
	result := CooldownClearResult{}
	if m == nil {
		return result, errors.New("auth manager: nil manager")
	}
	credentialID = strings.TrimSpace(credentialID)
	if credentialID == "" {
		return result, errors.New("auth manager: missing auth id")
	}
	requestedModel := canonicalModelKey(model)
	result.CredentialID = credentialID
	result.Model = requestedModel
	if ctx == nil {
		ctx = context.Background()
	}

	now := time.Now().UTC()
	transition := cooldownClearTransition{}
	mutation, errMutate := m.mutateCooldownState(ctx, credentialID, now, false, func(auth *Auth) bool {
		modelKeys := []string(nil)
		if requestedModel != "" {
			resolvedModel := requestedModel
			if resolved := m.resolveDispatchModel(auth, requestedModel); resolved.Key != "" {
				resolvedModel = resolved.Key
			}
			result.Model = resolvedModel
			modelKeys = append(modelKeys, resolvedModel)
			if native, ok := publishedNativeSourceModelKey(auth, resolvedModel); ok {
				modelKeys = append(modelKeys, native)
			}
			if requestedModel != resolvedModel && !isPublishedSourceModelKey(auth, resolvedModel) {
				// Clear the pre-upstream-key route state too so rolling upgrades do
				// not leave non-published routes blocked by their compatibility fallback.
				modelKeys = append(modelKeys, requestedModel)
			}
		}
		for i, modelKey := range modelKeys {
			modelKeys[i] = existingModelStateKey(auth, modelKey)
		}
		transition = clearQuotaCooldownState(auth, modelKeys, now, false)
		if requestedModel == "" && transition.changed() {
			auth.QuotaResetAt = now
		}
		return transition.changed()
	})
	if errMutate != nil {
		return result, errMutate
	}

	result.Cleared = mutation.changed
	result.ClearedModels = append([]string(nil), transition.clearedModels...)
	return result, nil
}

// ClearDisabledCooldownStates reconciles ordinary cooldowns with disable-cooling
// and converts active Devin account quotas when model-level cooling is enabled.
// Cluster-backed stores are mutated through StateMutator so the persisted row
// remains authoritative across Home nodes.
func (m *Manager) ClearDisabledCooldownStates(ctx context.Context) error {
	return m.clearDisabledCooldownStates(ctx, false)
}

// FenceDisabledCooldownStates clears covered cooldown state and advances the
// revision of auths with queued result snapshots or a prior failed cleanup. It
// is used when global disable-cooling changes so older asynchronous snapshots
// cannot restore a cooldown after the configuration switch.
func (m *Manager) FenceDisabledCooldownStates(ctx context.Context) error {
	return m.clearDisabledCooldownStates(ctx, true)
}

func (m *Manager) clearDisabledCooldownStates(ctx context.Context, forceFence bool) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.resultPersistMu.Lock()
	fenceAuthIDs := make(map[string]struct{}, len(m.cooldownFencePending)+len(m.resultPersistPending)+len(m.resultPersistActive))
	for authID := range m.cooldownFencePending {
		fenceAuthIDs[authID] = struct{}{}
	}
	if forceFence {
		for authID := range m.resultPersistPending {
			fenceAuthIDs[authID] = struct{}{}
		}
		for authID := range m.resultPersistActive {
			fenceAuthIDs[authID] = struct{}{}
		}
	}
	m.resultPersistMu.Unlock()

	now := time.Now().UTC()
	m.mu.RLock()
	store := m.store
	authIDs := make([]string, 0, len(m.auths))
	for authID, auth := range m.auths {
		_, needsFence := fenceAuthIDs[authID]
		if strings.TrimSpace(authID) != "" &&
			((m.quotaCooldownDisabledForAuth(auth) && (needsFence || hasDisabledCooldownState(auth, now))) || m.needsDevinQuotaRescope(auth, now)) {
			authIDs = append(authIDs, authID)
		}
	}
	m.mu.RUnlock()
	sort.Strings(authIDs)
	if len(authIDs) == 0 {
		return nil
	}

	mutator, hasMutator := store.(StateMutator)
	if !hasMutator || mutator == nil {
		if forceFence {
			m.resultPersistMu.Lock()
			if m.cooldownFencePending == nil {
				m.cooldownFencePending = make(map[string]struct{}, len(authIDs))
			}
			for _, authID := range authIDs {
				m.cooldownFencePending[authID] = struct{}{}
			}
			m.resultPersistMu.Unlock()
			return ErrCooldownMutationUnsupported
		}
		var firstErr error
		failedAuthIDs := make(map[string]struct{})
		for _, authID := range authIDs {
			_, needsFence := fenceAuthIDs[authID]
			snapshot, changed := m.clearLocalDisabledCooldownState(ctx, authID, now)
			if snapshot == nil {
				continue
			}
			if needsFence {
				failedAuthIDs[authID] = struct{}{}
				if firstErr == nil {
					firstErr = ErrCooldownMutationUnsupported
				}
			}
			if !changed {
				continue
			}
			if errPersist := m.persist(ctx, snapshot); errPersist != nil {
				failedAuthIDs[authID] = struct{}{}
				if firstErr == nil {
					firstErr = errPersist
				}
			}
		}
		m.resultPersistMu.Lock()
		if m.cooldownFencePending == nil {
			m.cooldownFencePending = make(map[string]struct{}, len(failedAuthIDs))
		}
		for _, authID := range authIDs {
			if _, failed := failedAuthIDs[authID]; failed {
				m.cooldownFencePending[authID] = struct{}{}
			} else {
				delete(m.cooldownFencePending, authID)
			}
		}
		m.resultPersistMu.Unlock()
		return firstErr
	}

	var firstErr error
	failedAuthIDs := make(map[string]struct{})
	for _, authID := range authIDs {
		_, errMutate := m.mutateCooldownState(ctx, authID, now, true, func(auth *Auth) bool {
			return m.applyCoolingPolicy(auth, now)
		})
		if errMutate != nil {
			failedAuthIDs[authID] = struct{}{}
			// The config switch must take effect locally even when the shared row
			// cannot be updated yet. A later auth reload will retry persistence.
			m.clearLocalDisabledCooldownState(ctx, authID, now)
			if firstErr == nil {
				firstErr = fmt.Errorf("clear disabled cooldown state for %s: %w", authID, errMutate)
			}
			continue
		}

		// The persisted row may already be clear while this node still has a
		// local cooldown from an older observation. The shared mutation pipeline
		// first adopts the authoritative row; this local pass then removes only
		// the covered cooldown fields that the merge intentionally retained.
		m.clearLocalDisabledCooldownState(ctx, authID, now)
	}
	m.resultPersistMu.Lock()
	if m.cooldownFencePending == nil {
		m.cooldownFencePending = make(map[string]struct{}, len(failedAuthIDs))
	}
	for _, authID := range authIDs {
		if _, failed := failedAuthIDs[authID]; failed {
			m.cooldownFencePending[authID] = struct{}{}
		} else {
			delete(m.cooldownFencePending, authID)
		}
	}
	m.resultPersistMu.Unlock()
	return firstErr
}

func (m *Manager) clearLocalDisabledCooldownState(ctx context.Context, authID string, now time.Time) (*Auth, bool) {
	if m == nil {
		return nil, false
	}
	unlockUpdate := m.updateLocks.lock(authID)
	m.mu.Lock()
	auth := m.auths[authID]
	if auth == nil {
		m.mu.Unlock()
		unlockUpdate()
		return nil, false
	}
	changed := m.applyCoolingPolicy(auth, now)
	snapshot := auth.Clone()
	m.mu.Unlock()
	unlockUpdate()
	if changed {
		m.RefreshSchedulerEntry(authID)
		m.ReconcileRegistryModelStates(ctx, authID)
	}
	return snapshot, changed
}

func (m *Manager) applyCoolingPolicy(auth *Auth, now time.Time) bool {
	if m.quotaCooldownDisabledForAuth(auth) {
		return clearDisabledCooldownState(auth, now)
	}
	return m.needsDevinQuotaRescope(auth, now) && rescopeDevinQuota(auth, now)
}

func hasDisabledCooldownState(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	if len(auth.CredentialCooldowns) != 0 && !RefreshBlocksDispatch(auth) && !auth.Disabled && auth.Status != StatusDisabled {
		return sdk.ClearDisabledCredentialCooldowns(sdkSchedulingAuth(auth, now, false), now)
	}
	hasForceQuotaModel := false
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if isForceCooldownResultError(state.LastError) {
			if state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() {
				hasForceQuotaModel = true
			}
			continue
		}
		if state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() {
			return true
		}
		if state.Status == StatusDisabled {
			continue
		}
		status := statusCodeFromResult(state.LastError)
		legacyRequestError := status == 0 && !state.Quota.Exceeded
		quotaOwnsRetry := state.Quota.Exceeded && state.NextRetryAfter.Equal(state.Quota.NextRecoverAt)
		if !state.NextRetryAfter.IsZero() && !quotaOwnsRetry && (legacyRequestError || isRequestErrorCooldownStatus(status)) {
			return true
		}
	}
	if isForceCooldownResultError(auth.LastError) {
		return false
	}
	if (auth.Quota.Exceeded || !auth.Quota.NextRecoverAt.IsZero()) && (!hasForceQuotaModel || hasLegacyCredentialQuota(auth)) {
		return true
	}
	if auth.Disabled || auth.Status == StatusDisabled || len(auth.ModelStates) > 0 {
		return false
	}
	if RefreshBlocksDispatch(auth) {
		return false
	}
	authStatus := statusCodeFromResult(auth.LastError)
	legacyRequestError := authStatus == 0 && !auth.Quota.Exceeded
	quotaOwnsRetry := auth.Quota.Exceeded && auth.NextRetryAfter.Equal(auth.Quota.NextRecoverAt)
	return !auth.NextRetryAfter.IsZero() && !quotaOwnsRetry && (legacyRequestError || isRequestErrorCooldownStatus(authStatus))
}

func clearDisabledCooldownState(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	if len(auth.CredentialCooldowns) > 0 && !RefreshBlocksDispatch(auth) && !auth.Disabled && auth.Status != StatusDisabled {
		view := sdkSchedulingAuth(auth, now, false)
		if !sdk.ClearDisabledCredentialCooldowns(view, now) {
			return false
		}
		copySDKAvailability(auth, view, now, true)
		return true
	}
	preserveRefreshAcquisition := !auth.Disabled && auth.Status != StatusDisabled && RefreshBlocksDispatch(auth)
	refreshStatus := auth.Status
	refreshStatusMessage := auth.StatusMessage
	refreshLastError := cloneError(auth.LastError)
	refreshUnavailable := auth.Unavailable
	refreshNextRetryAfter := auth.NextRetryAfter
	refreshRuntimeBlocked := auth.RuntimeRefreshBlocked
	var nonForceQuotaModels []string
	hasNonForceQuotaModel := false
	hasForceCooldownQuotaModel := false
	for modelID, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if isForceCooldownResultError(state.LastError) {
			if state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() {
				hasForceCooldownQuotaModel = true
			}
			continue
		}
		nonForceQuotaModels = append(nonForceQuotaModels, modelID)
		if state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() {
			hasNonForceQuotaModel = true
		}
	}
	var quotaTransition cooldownClearTransition
	if hasForceCooldownQuotaModel {
		if hasNonForceQuotaModel {
			quotaTransition = clearQuotaCooldownState(auth, nonForceQuotaModels, now, false)
		}
	} else if !isForceCooldownResultError(auth.LastError) {
		quotaTransition = clearQuotaCooldownState(auth, nil, now, true)
	}

	wasDisabled := auth.Disabled || auth.Status == StatusDisabled
	disabledStatus := auth.Status
	disabledMessage := auth.StatusMessage
	disabledLastError := cloneError(auth.LastError)
	disabledUnavailable := auth.Unavailable
	disabledRetryAfter := auth.NextRetryAfter
	disabledQuota := auth.Quota
	authStatus := statusCodeFromResult(auth.LastError)
	preserveAuthState := auth.LastError != nil &&
		!isRequestErrorCooldownStatus(authStatus) &&
		!authErrorMirroredByModel(auth)
	preservedUnavailable := auth.Unavailable
	preservedRetryAfter := auth.NextRetryAfter
	changed := quotaTransition.changed()

	for _, state := range auth.ModelStates {
		if state == nil || state.Status == StatusDisabled || isForceCooldownResultError(state.LastError) {
			continue
		}
		status := statusCodeFromResult(state.LastError)
		legacyRequestError := status == 0 && !state.Quota.Exceeded
		quotaOwnsRetry := state.Quota.Exceeded && state.NextRetryAfter.Equal(state.Quota.NextRecoverAt)
		if state.NextRetryAfter.IsZero() || quotaOwnsRetry || (!legacyRequestError && !isRequestErrorCooldownStatus(status)) {
			continue
		}
		if state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) {
			state.Unavailable = true
			state.NextRetryAfter = state.Quota.NextRecoverAt
		} else {
			state.Unavailable = false
			state.NextRetryAfter = time.Time{}
		}
		// Keep the execution timestamp so this reset cannot overwrite a newer
		// non-covered model error observed by another Home node.
		changed = true
	}

	legacyAuthRequestError := authStatus == 0 && !auth.Quota.Exceeded
	quotaOwnsAuthRetry := auth.Quota.Exceeded && auth.NextRetryAfter.Equal(auth.Quota.NextRecoverAt)
	clearAuthRetry := !wasDisabled && !preserveRefreshAcquisition && !isForceCooldownResultError(auth.LastError) && len(auth.ModelStates) == 0 && !auth.NextRetryAfter.IsZero() &&
		!quotaOwnsAuthRetry && (legacyAuthRequestError || isRequestErrorCooldownStatus(authStatus))
	if clearAuthRetry {
		if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now) {
			auth.Unavailable = true
			auth.NextRetryAfter = auth.Quota.NextRecoverAt
		} else {
			auth.Unavailable = false
			auth.NextRetryAfter = time.Time{}
		}
		auth.UpdatedAt = now
		changed = true
	}

	if !changed {
		return false
	}
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
	}
	if wasDisabled {
		auth.Disabled = true
		auth.Status = disabledStatus
		auth.StatusMessage = disabledMessage
		auth.LastError = disabledLastError
		auth.Unavailable = disabledUnavailable
		auth.NextRetryAfter = disabledRetryAfter
		auth.Quota = disabledQuota
	} else if preserveAuthState {
		auth.Unavailable = preservedUnavailable
		auth.NextRetryAfter = preservedRetryAfter
	}
	if preserveRefreshAcquisition {
		auth.Status = refreshStatus
		auth.StatusMessage = refreshStatusMessage
		auth.LastError = refreshLastError
		auth.Unavailable = refreshUnavailable
		auth.NextRetryAfter = refreshNextRetryAfter
		auth.RuntimeRefreshBlocked = refreshRuntimeBlocked
	}
	auth.UpdatedAt = now
	return true
}

func isRequestErrorCooldownStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusUnprocessableEntity,
		http.StatusRequestTimeout,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout, 520, 521, 522, 523, 524, 525, 526:
		return true
	default:
		return false
	}
}

func clearQuotaCooldownState(auth *Auth, models []string, now time.Time, clearCredentialQuota bool) cooldownClearTransition {
	// Old Home rows can have a display-only credential aggregate. Retain its
	// exact header when clearing model quotas during a rolling upgrade.
	preserveHeader := !clearCredentialQuota && auth.Quota.Reason != "credential_quota" && hasLegacyCredentialQuota(auth)
	legacyClear := clearCredentialQuota && auth.Quota.Reason != "credential_quota" && hasLegacyCredentialQuota(auth)
	view := sdkSchedulingAuth(auth, now, false)
	if legacyClear {
		view.Quota = sdkQuota(aggregateModelQuota(auth.ModelStates))
		view.Unavailable, view.NextRetryAfter = false, time.Time{}
	}
	reset := sdk.ResetCredentialQuota(view, models, now)
	if legacyClear && !view.Quota.Exceeded && !view.Unavailable && !auth.Disabled && !hasModelError(auth, now) {
		view.Status, view.StatusMessage, view.LastError = sdk.StatusActive, "", nil
	}
	if !reset.Account && len(reset.Models) == 0 && !legacyClear {
		return cooldownClearTransition{}
	}
	if preserveHeader {
		copySDKModelAvailability(auth, view)
		auth.CredentialCooldowns = sdk.CredentialCooldowns(view, now, false)
	} else {
		copySDKAvailability(auth, view, now, false)
	}
	auth.UpdatedAt = now
	return cooldownClearTransition{clearedModels: reset.Models, clearedCredential: reset.Account || legacyClear}
}

func hasLegacyCredentialQuota(auth *Auth) bool {
	if auth == nil || !auth.Quota.Exceeded {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(auth.Quota.Scope)) {
	case "credential":
		return true
	case quotaScopeModel:
		return false
	}

	// Quota scope was not persisted before Home introduced model-only
	// scheduling. Distinguish the old model aggregate from an independent
	// credential quota so an operator reset changes only ModelStates.
	hasModelQuota := false
	recoverAt := time.Time{}
	maxBackoffLevel := 0
	for _, state := range auth.ModelStates {
		if state == nil || !state.Quota.Exceeded {
			continue
		}
		hasModelQuota = true
		if recoverAt.IsZero() || (!state.Quota.NextRecoverAt.IsZero() && state.Quota.NextRecoverAt.Before(recoverAt)) {
			recoverAt = state.Quota.NextRecoverAt
		}
		if state.Quota.BackoffLevel > maxBackoffLevel {
			maxBackoffLevel = state.Quota.BackoffLevel
		}
	}
	return !hasModelQuota ||
		!strings.EqualFold(strings.TrimSpace(auth.Quota.Reason), "quota") ||
		!auth.Quota.NextRecoverAt.Equal(recoverAt) ||
		auth.Quota.BackoffLevel != maxBackoffLevel
}

func authErrorMirroredByModel(auth *Auth) bool {
	if auth == nil || auth.LastError == nil {
		return false
	}
	for _, state := range auth.ModelStates {
		if state == nil || state.LastError == nil {
			continue
		}
		if state.LastError.HTTPStatus == auth.LastError.HTTPStatus &&
			strings.TrimSpace(state.LastError.Code) == strings.TrimSpace(auth.LastError.Code) &&
			strings.TrimSpace(state.LastError.Message) == strings.TrimSpace(auth.LastError.Message) {
			return true
		}
	}
	return false
}

func reconcileAuthErrorAfterQuotaClear(auth *Auth) {
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled || auth.Quota.Exceeded || auth.LastError == nil || statusCodeFromResult(auth.LastError) != http.StatusTooManyRequests {
		return
	}
	var latest *ModelState
	for _, state := range auth.ModelStates {
		if state == nil || state.LastError == nil || state.Quota.Exceeded {
			continue
		}
		if latest == nil || state.UpdatedAt.After(latest.UpdatedAt) {
			latest = state
		}
	}
	if latest == nil {
		return
	}
	auth.Status = latest.Status
	if auth.Status == StatusActive || auth.Status == StatusDisabled {
		auth.Status = StatusError
	}
	auth.StatusMessage = latest.StatusMessage
	auth.LastError = cloneError(latest.LastError)
}

func (m *Manager) adoptPersistedCooldownState(persisted *Auth, now time.Time) (*Auth, bool) {
	if m == nil || persisted == nil {
		return nil, false
	}
	unlockUpdate := m.updateLocks.lock(persisted.ID)
	defer unlockUpdate()
	m.mu.Lock()
	defer m.mu.Unlock()
	local := m.auths[persisted.ID]
	if local == nil {
		return persisted.Clone(), false
	}
	if local.StateVersion > 0 && persisted.StateVersion > 0 && local.StateVersion > persisted.StateVersion {
		return local.Clone(), false
	}

	persistedClone := persisted.Clone()
	MergePersistedCredentialFeedback(persistedClone, local, now)
	persistedLegacyCredentialQuota := hasLegacyCredentialQuota(persistedClone)
	persistedGlobalError := persistedClone.LastError != nil && statusCodeFromResult(persistedClone.LastError) != http.StatusTooManyRequests && !authErrorMirroredByModel(persistedClone)
	if persistedClone.StateVersion > 0 && persistedClone.StateVersion > local.StateVersion {
		m.adoptPersistedCredentialLocked(local, persistedClone)
	}
	local.CredentialCooldowns = persistedClone.CredentialCooldowns
	local.CredentialObservedAt = persistedClone.CredentialObservedAt
	local.DevinQuotaObservedAt = persistedClone.DevinQuotaObservedAt
	local.QuotaResetAt = persistedClone.QuotaResetAt
	local.StateVersion = persistedClone.StateVersion
	local.Disabled = persistedClone.Disabled
	local.Status = persistedClone.Status
	local.StatusMessage = persistedClone.StatusMessage
	local.LastError = cloneError(persistedClone.LastError)
	local.LastRefreshError = cloneError(persistedClone.LastRefreshError)
	local.Unavailable = persistedClone.Unavailable
	local.RuntimeRefreshBlocked = RefreshBlocksDispatch(persistedClone)
	local.NextRefreshAfter = persistedClone.NextRefreshAfter
	local.NextRetryAfter = persistedClone.NextRetryAfter
	local.Quota = persistedClone.Quota
	local.ModelStates = persistedClone.ModelStates
	local.UpdatedAt = persistedClone.UpdatedAt

	if !local.Disabled && local.Status != StatusDisabled {
		updateAggregatedAvailability(local, now)
		switch {
		case persistedLegacyCredentialQuota:
			local.Status = persistedClone.Status
			local.StatusMessage = persistedClone.StatusMessage
			local.LastError = cloneError(persistedClone.LastError)
			local.Unavailable = persistedClone.Unavailable
			local.NextRetryAfter = persistedClone.NextRetryAfter
			local.Quota = persistedClone.Quota
		case persistedGlobalError:
			local.Status = persistedClone.Status
			local.StatusMessage = persistedClone.StatusMessage
			local.LastError = cloneError(persistedClone.LastError)
			local.Unavailable = persistedClone.Unavailable
			local.NextRetryAfter = persistedClone.NextRetryAfter
		}
		reconcileAuthErrorAfterQuotaClear(local)
	}
	return local.Clone(), true
}
