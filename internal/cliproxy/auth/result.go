package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/feedback"
	sdkusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	log "github.com/sirupsen/logrus"
)

const quotaScopeModel = "model"

// Result captures an upstream execution result reported by a downstream CPA node.
type Result struct {
	CredentialScope bool

	AuthID            string
	AuthIndex         string
	Provider          string
	Model             string
	Success           bool
	Error             *Error
	RetryAfter        *time.Duration
	ResetAt           *time.Time
	AccessTokenSHA256 string
	// ObservedAt is the event time of the usage result. Non-zero values fence
	// replayed or out-of-order deliveries against the model state.
	ObservedAt time.Time
	// StartedAt fences a successful request that was already in flight when another attempt opened a cooldown.
	StartedAt time.Time
	// RequestStatsEventID identifies a completed execution independently of usage
	// persistence. Identified replays count only if this manager has not counted it.
	RequestStatsEventID string
	// SkipRequestStats suppresses statistics for legacy replays without an event ID.
	SkipRequestStats bool
}

// ErrAuthNotLoaded reports a result for a credential this manager has not
// loaded. Callers that can resolve the authoritative credential should load it
// and retry instead of dropping the result.
var ErrAuthNotLoaded = errors.New("auth manager: credential is not loaded")

// markResultTransition captures the registry side effects derived from a result transition.
type markResultTransition struct {
	shouldResumeModel  bool
	shouldSuspendModel bool
	suspendReason      string
	clearModelQuota    bool
	setModelQuota      bool
}

// MarkResult records a downstream execution result and updates auth cooldown state.
func (m *Manager) MarkResult(ctx context.Context, result Result) error {
	// Keep validation before state changes so failures leave existing data intact.
	if m == nil || (strings.TrimSpace(result.AuthID) == "" && strings.TrimSpace(result.AuthIndex) == "") {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	transition := markResultTransition{}
	transitionVersion := int64(0)
	var authSnapshot *Auth
	var localAccountTransition *Auth
	skipResultPersist := false
	localOnlyDisabledQuota := false
	localAvailabilityBefore := availabilityFingerprintValue{}
	disableCooling := false
	resultModel := canonicalModelKey(result.Model)
	if resultModel == "" {
		return nil
	}
	resultAuthID := m.resultAuthID(result)
	if resultAuthID == "" {
		return ErrAuthNotLoaded
	}
	now := time.Now()

	unlockUpdate := m.updateLocks.lock(resultAuthID)
	m.mu.Lock()
	auth := m.resultAuthLocked(result)
	if auth == nil || auth.ID != resultAuthID {
		m.mu.Unlock()
		unlockUpdate()
		return ErrAuthNotLoaded
	}
	if result.Provider == "" {
		result.Provider = auth.Provider
	}
	reg := registry.GetGlobalRegistry()
	resultModel = publishedResultModelKey(reg, auth, resultModel)
	var mutator StateMutator
	stateMutatorAvailable := false
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	wireError := result.Error
	evaluateResultErrorCode := func(target *Auth) {
		result.Error = wireError
		if result.Success || wireError == nil || wireError.Code != "" {
			return
		}
		if action, matched := matchRequestScopedErrorActionForResult(target, wireError, cfg); matched {
			result.Error = cloneError(wireError)
			result.Error.Code = sdk.RequestScopedActionCode(action)
		}
	}
	evaluateResultErrorCode(auth)
	disableCooling = m.quotaCooldownDisabledForAuth(auth)
	if isForceCooldownResultError(result.Error) {
		disableCooling = false
	}
	m.recordResultRequestStatsLocked(auth, result, now)
	if result.RequestScoped() || m.resultObservationStale(auth, result, publishedModelStateKey(auth, resultModel)) {
		// Count the request failure without publishing a stale credential snapshot
		// or adopting shared availability state through the status-based paths.
		// The local model state never runs ahead of the persisted one, so a
		// locally fenced result is also fenced in the database.
		m.mu.Unlock()
		unlockUpdate()
		return nil
	}
	migratedModelState := migratePublishedModelState(auth, resultModel)
	resultModel = publishedModelStateKey(auth, resultModel)
	localOnlyDisabledQuota = statusCodeFromResult(result.Error) == http.StatusTooManyRequests &&
		!isModelSupportResultError(result.Error) &&
		disableCooling &&
		disabledQuotaStateAlreadyApplied(auth, resultModel)
	if localOnlyDisabledQuota {
		localAvailabilityBefore = availabilityFingerprint(auth, resultModel)
	}
	if stateMutator, ok := m.store.(StateMutator); ok {
		stateMutatorAvailable = true
		if migratedModelState || m.resultNeedsGlobalTransition(auth, result, resultModel, now, disableCooling) {
			mutator = stateMutator
		}
	}
	if mutator != nil && !result.Success && result.CredentialScope {
		localAccountTransition = auth.Clone()
	}
	wasRefreshDisabled := authRefreshDisabled(auth)
	wasTOSSkipped := m.shouldSkipAntigravityTOSRefresh(auth)
	// A locally clean token-versioned success has no state to clear. Drop its
	// transition rather than enqueue a stale row or read the database per success;
	// cluster events reconcile any newer authoritative state.
	if mutator == nil && !(stateMutatorAvailable && isTokenVersionedSuccessResult(result)) {
		transition = m.applyResultTransition(auth, result, resultModel, now, disableCooling)
		if localOnlyDisabledQuota {
			localAvailabilityAfter := availabilityFingerprint(auth, resultModel)
			// With cooling disabled, advancing a local observation alone must not
			// enqueue a full auth save or publish a reload event.
			localAvailabilityBefore.modelObservedAt, localAvailabilityAfter.modelObservedAt = time.Time{}, time.Time{}
			skipResultPersist = localAvailabilityAfter == localAvailabilityBefore
		}
		authSnapshot = auth.Clone()
	}
	m.mu.Unlock()
	unlockUpdate()

	if mutator != nil {
		// Apply the transition against the persisted auth so concurrent quota
		// results reported to other Home nodes cannot clobber the shared state.
		effectiveResultModel := resultModel
		persisted, errMutate := mutator.MutateAuthState(ctx, resultAuthID, func(persisted *Auth) StateMutation {
			evaluateResultErrorCode(persisted)
			effectiveDisableCooling := m.quotaCooldownDisabledForAuth(persisted)
			if isForceCooldownResultError(result.Error) {
				effectiveDisableCooling = false
			}
			effectiveResultModel = publishedResultModelKey(reg, persisted, resultModel)
			migratedPersistedModelState := migratePublishedModelState(persisted, effectiveResultModel)
			effectiveResultModel = publishedModelStateKey(persisted, effectiveResultModel)
			wasRefreshDisabled = authRefreshDisabled(persisted)
			if m.shouldSkipAntigravityTOSRefresh(persisted) {
				wasTOSSkipped = true
			}
			previousLayers := persisted.CredentialCooldowns
			previousObserved := persisted.CredentialObservedAt
			before := availabilityFingerprint(persisted, effectiveResultModel)
			baseVersion := persisted.StateVersion
			carriedLocalFailures := false
			if !result.RequestScoped() && !m.resultObservationStale(persisted, result, effectiveResultModel) {
				carriedLocalFailures = m.carryLocalIndependentCooldowns(persisted, localAccountTransition, now, effectiveDisableCooling)
			}
			transition = m.applyResultTransition(persisted, result, effectiveResultModel, now, effectiveDisableCooling)
			after := availabilityFingerprint(persisted, effectiveResultModel)
			layersChanged := !equalSchedulingCooldowns(previousLayers, persisted.CredentialCooldowns)
			changed := migratedPersistedModelState || carriedLocalFailures || layersChanged || previousObserved != persisted.CredentialObservedAt || after != before
			if baseVersion > 0 {
				transitionVersion = baseVersion
				if changed {
					transitionVersion++
				}
			}
			if !changed {
				return StateMutationUnchanged
			}
			// Peers read the authoritative fence before applying timestamped results.
			// Advancing it alone must not trigger a full credential reload per request.
			before.modelObservedAt, after.modelObservedAt = time.Time{}, time.Time{}
			if !migratedPersistedModelState && !carriedLocalFailures && !layersChanged && before == after {
				return StateMutationObservation
			}
			return StateMutationChanged
		})
		if errMutate != nil {
			return fmt.Errorf("auth manager: persist result transition for %s: %w", resultAuthID, errMutate)
		}
		if persisted == nil {
			return fmt.Errorf("auth manager: persisted result transition returned no auth for %s", resultAuthID)
		}
		if transitionVersion > 0 && persisted.StateVersion > transitionVersion {
			transition = markResultTransition{}
		}
		var adopted bool
		authSnapshot, adopted = m.adoptPersistedResultState(result, effectiveResultModel, persisted, now)
		if !adopted {
			transition = markResultTransition{}
		}
	} else if !skipResultPersist {
		persistAuthID, schedulePersist := m.stageResultPersist(ctx, authSnapshot)
		if schedulePersist {
			defer m.scheduleResultPersist(persistAuthID)
		}
	}

	m.RefreshSchedulerEntry(resultAuthID)
	if authSnapshot != nil {
		nowRefreshDisabled := authRefreshDisabled(authSnapshot)
		nowTOSSkipped := m.shouldSkipAntigravityTOSRefresh(authSnapshot)
		shouldReschedule := (!result.Success && (nowRefreshDisabled || nowTOSSkipped)) ||
			nowRefreshDisabled != wasRefreshDisabled ||
			(!nowRefreshDisabled && nowTOSSkipped != wasTOSSkipped)
		if shouldReschedule {
			m.queueRefreshReschedule(authSnapshot.ID)
		}
	}
	resultStatus := statusCodeFromResult(result.Error)
	if resultStatus == http.StatusTooManyRequests || isRequestErrorCooldownStatus(resultStatus) || isForceCooldownResultError(result.Error) {
		m.reconcileCoveredCooldownAfterResult(ctx, resultAuthID)
		return nil
	}
	if transition.clearModelQuota || transition.setModelQuota || transition.shouldResumeModel || transition.shouldSuspendModel {
		m.ReconcileRegistryModelStates(ctx, resultAuthID)
	}
	return nil
}

// applyResultTransition applies the result state machine to the provided auth
// and reports the derived registry side effects. The auth may be the manager's
// in-memory copy or a persisted copy loaded by a StateMutator; the function
// uses the caller's captured cooling policy and does not read manager state.
func (m *Manager) applyResultTransition(auth *Auth, result Result, resultModel string, now time.Time, disableCooling bool) markResultTransition {
	transition := markResultTransition{}
	if auth == nil {
		return transition
	}
	if isTokenVersionFencedResult(result) && AuthIsNewerThanObserved(auth, result.AccessTokenSHA256) {
		return transition
	}
	resultModel = publishedModelStateKey(auth, resultModel)
	if result.RequestScoped() || m.resultObservationStale(auth, result, resultModel) {
		return transition
	}
	preserveRefreshAcquisition := RefreshBlocksDispatch(auth)
	refreshStatus := auth.Status
	refreshStatusMessage := auth.StatusMessage
	refreshLastError := cloneError(auth.LastError)
	refreshNextRetryAfter := auth.NextRetryAfter
	refreshRuntimeBlocked := auth.RuntimeRefreshBlocked

	m.applySDKResult(auth, result, resultModel, now, disableCooling)
	if state := auth.ModelStates[resultModel]; state != nil {
		transition.setModelQuota = state.Quota.Exceeded
		transition.clearModelQuota = !state.Quota.Exceeded
		transition.shouldSuspendModel = state.Unavailable
		transition.shouldResumeModel = !state.Unavailable
	}
	if preserveRefreshAcquisition {
		auth.Status = refreshStatus
		auth.StatusMessage = refreshStatusMessage
		auth.LastError = refreshLastError
		auth.Unavailable = true
		auth.NextRetryAfter = refreshNextRetryAfter
		auth.RuntimeRefreshBlocked = refreshRuntimeBlocked
	}
	return transition
}

// carryLocalIndependentCooldowns transfers active, locally accumulated non-quota
// model cooldowns before an account transition wraps them. Restore the original
// SDK snapshots without reclassifying a failure or recalculating its deadline or
// backoff. The failure timestamp, not a diagnostic observation, controls precedence.
func (m *Manager) carryLocalIndependentCooldowns(persisted, local *Auth, now time.Time, disableCooling bool) bool {
	if local == nil || local.ID != persisted.ID || persisted.Disabled || persisted.Status == StatusDisabled ||
		(local.CredentialIdentityVersion != 0 && persisted.CredentialIdentityVersion != 0 &&
			local.CredentialIdentityVersion != persisted.CredentialIdentityVersion) {
		return false
	}
	localView := sdkSchedulingAuth(local, now, disableCooling)
	// Only carry independent model layers, never a local account-quota overlay.
	if localView.Quota.Reason == "credential_quota" {
		wrapped := sdk.CredentialCooldowns(localView, now, disableCooling)
		sdk.ReleaseCredentialQuota(localView, now)
		// Release stamps restored models with now. Carrying a shadow is not a
		// new failure, so retain its original execution timestamp for ordering.
		for _, record := range wrapped {
			if record.IndependentState == nil || !record.Quota.Exceeded ||
				(!record.CredentialQuotaPropagated && record.Quota.Reason != "credential_quota") {
				continue
			}
			if state := localView.ModelStates[record.Model]; state != nil {
				state.UpdatedAt = record.IndependentState.UpdatedAt
			}
		}
	}
	changed := false
	for _, record := range sdk.CredentialCooldowns(localView, now, disableCooling) {
		if record.Model == "" || record.UpdatedAt.IsZero() {
			continue
		}
		if record.Quota.Reason == "quota" || record.Quota.Reason == "credential_quota" || record.QuotaForceCooldownUntil.After(now) {
			// The shared snapshot owns every 429 layer. A newer independent
			// failure does not prove that a local quota survived a remote reset.
			if record.ForceCooldownUntil.Equal(record.QuotaForceCooldownUntil) {
				record.ForceCooldownUntil = time.Time{}
			}
			record.Quota, record.QuotaForceCooldownUntil, record.CooldownSignals = sdk.QuotaState{}, time.Time{}, nil
			record.NextRetryAfter = record.NonQuotaCooldownUntil
			if record.ForceCooldownUntil.After(record.NextRetryAfter) {
				record.NextRetryAfter = record.ForceCooldownUntil
			}
			if !record.NextRetryAfter.After(now) {
				continue
			}
		}
		source := local.ModelStates[publishedModelStateKey(local, record.Model)]
		model := publishedModelStateKey(persisted, record.Model)
		// Order the independent layer, not a quota diagnostic which may mask it.
		observation := Result{ObservedAt: record.UpdatedAt}
		if (disableCooling && !record.ForceCooldownUntil.After(now)) || m.resultObservationStale(persisted, observation, model) {
			continue
		}
		record.Model = model
		view := sdkSchedulingAuth(persisted, now, disableCooling)
		sdk.RestoreCredentialCooldowns(view, []sdk.CooldownStateRecord{record}, now, disableCooling)
		// Credential headers and Home reset fences remain authoritative.
		copySDKModelAvailability(persisted, view)
		persisted.CredentialCooldowns = sdk.CredentialCooldowns(view, now, disableCooling)
		state := persisted.ModelStates[model]
		if state != nil {
			state.UpdatedAt = record.UpdatedAt
		}
		markModelObserved(state, observation)
		if source != nil {
			markModelObserved(state, Result{ObservedAt: source.LastObservedAt})
		}
		changed = true
	}
	return changed
}

// RequestScoped reports failures which must not participate in credential feedback.
func (r Result) RequestScoped() bool {
	if r.Success || isForceCooldownResultError(r.Error) {
		return false
	}
	return sdk.IsRequestScopedFeedback(sdkError(r.Error))
}

// Account and model failures have independent event streams. A quota reset
// applies to both streams, including models first reported after the reset.
func (m *Manager) resultObservationStale(auth *Auth, result Result, resultModel string) bool {
	if auth == nil || result.ObservedAt.IsZero() {
		return false
	}
	credentialScope := result.CredentialScope && m.credentialResultPolicy(false).CredentialScopedFailure(auth.Provider, sdkError(result.Error), true)
	// A transient model-capacity 429 has a retry window but does not consume quota.
	quotaFailure := statusCodeFromResult(result.Error) == http.StatusTooManyRequests &&
		(credentialScope || result.Error.Code != sdk.ErrorCodeTransientRateLimit) && !sdk.SkipsCredentialCooldown(sdkError(result.Error))
	if quotaFailure && strings.EqualFold(auth.Provider, "devin") && !result.ObservedAt.After(auth.DevinQuotaObservedAt) &&
		(credentialScope || !(sdk.CredentialResultPolicy{DevinModelLevelCooling: true}).CredentialScopedFailure(auth.Provider, sdkError(result.Error), true)) {
		return true
	}
	if (quotaFailure || result.Success) && !result.ObservedAt.After(auth.QuotaResetAt) {
		return true
	}
	if credentialScope {
		return !result.ObservedAt.After(auth.CredentialObservedAt)
	}
	if result.Success && !result.ObservedAt.After(auth.CredentialObservedAt) {
		return true
	}
	state := auth.ModelStates[resultModel]
	// Only a quota report can reopen the cleared quota, and a success can
	// erase its reset marker. Order independent failures by LastObservedAt.
	if state != nil && (quotaFailure || result.Success) && !state.QuotaResetAt.IsZero() && !result.ObservedAt.After(state.QuotaResetAt) {
		return true
	}
	if result.Success && !result.StartedAt.IsZero() {
		if !result.StartedAt.After(auth.CredentialObservedAt) {
			if auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(result.ObservedAt) {
				return true
			}
			if hasActiveCredentialRetry(auth.CredentialCooldowns, result.ObservedAt) {
				return true
			}
		}
		if state != nil && state.Unavailable && state.NextRetryAfter.After(result.ObservedAt) && !result.StartedAt.After(state.LastObservedAt) {
			return true
		}
	}
	return state != nil && !state.LastObservedAt.IsZero() && !result.ObservedAt.After(state.LastObservedAt)
}

// markModelObserved advances the model's observation fence to the result event time.
func markModelObserved(state *ModelState, result Result) {
	if state == nil || result.ObservedAt.IsZero() {
		return
	}
	if result.ObservedAt.After(state.LastObservedAt) {
		state.LastObservedAt = result.ObservedAt.UTC()
	}
}

// resultNeedsGlobalTransition reports whether the result must be applied to
// the persisted auth through the store's StateMutator so the transition stays
// atomic across Home nodes. Unauthorized transitions must preserve credentials
// that may be refreshed concurrently, while quota (429) and clearing successes
// need shared availability state. Other failures stay on the local path.
// Clean successes stay database-free; in-window quota failures persist only
// their observation fence so a redelivery cannot reopen an expired window.
func (m *Manager) resultNeedsGlobalTransition(auth *Auth, result Result, resultModel string, now time.Time, disableCooling bool) bool {
	if auth == nil {
		return false
	}
	if result.Success {
		return authHasClearableAvailabilityState(auth, resultModel, now, result.eventTime(now))
	}
	statusCode := statusCodeFromResult(result.Error)
	if result.CredentialScope {
		return true
	}
	if statusCode == http.StatusUnauthorized {
		return true
	}
	if isForceCooldownResultError(result.Error) && statusCode != http.StatusTooManyRequests {
		return true
	}
	if statusCode != http.StatusTooManyRequests {
		return false
	}
	if isModelSupportResultError(result.Error) {
		return false
	}
	if disableCooling {
		// Apply disabled 429 transitions to the persisted full auth. Minimal
		// projections intentionally omit provider credentials and must never be
		// written back as complete auth snapshots.
		return !disabledQuotaStateAlreadyApplied(auth, resultModel)
	}
	state := auth.ModelStates[resultModel]
	quota := QuotaState{}
	if state != nil {
		quota = state.Quota
	}
	next, nextBackoffLevel := quotaCooldownAfterFailure(quota, now, result)
	if !authQuotaWindowOpen(auth, resultModel, now) {
		return true
	}
	return state == nil ||
		!state.NextRetryAfter.Equal(next) ||
		!state.Quota.NextRecoverAt.Equal(next) ||
		state.Quota.BackoffLevel != nextBackoffLevel ||
		result.ObservedAt.After(state.LastObservedAt)
}

// disabledQuotaStateAlreadyApplied reports whether a disabled-cooling 429 can
// update local diagnostics without changing persisted scheduling state.
func disabledQuotaStateAlreadyApplied(auth *Auth, resultModel string) bool {
	if auth == nil || resultModel == "" || auth.Status != StatusError ||
		auth.Unavailable || !auth.NextRetryAfter.IsZero() ||
		fingerprintQuota(auth.Quota) != fingerprintQuota(aggregateModelQuota(auth.ModelStates)) {
		return false
	}
	state := auth.ModelStates[resultModel]
	if state == nil {
		return false
	}
	return state.Status == StatusError &&
		!state.Unavailable &&
		state.NextRetryAfter.IsZero() &&
		state.QuotaResetAt.IsZero() &&
		!state.Quota.Exceeded &&
		state.Quota.Scope == quotaScopeModel &&
		state.Quota.Reason == "quota" &&
		state.Quota.NextRecoverAt.IsZero()
}

// reconcileCoveredCooldownAfterResult derives registry state from the current
// manager view after a covered result. This closes the race where an older
// result finishes after a config reload has already disabled and cleared cooling.
func (m *Manager) reconcileCoveredCooldownAfterResult(ctx context.Context, authID string) {
	if m == nil || strings.TrimSpace(authID) == "" {
		return
	}
	auth, ok := m.GetByID(authID)
	if !ok || auth == nil {
		return
	}
	if m.quotaCooldownDisabledForAuth(auth) && hasDisabledCooldownState(auth, time.Now()) {
		if errClear := m.ClearDisabledCooldownStates(ctx); errClear != nil {
			log.WithError(errClear).WithField("auth_id", authID).Warn("auth manager: failed to reconcile disabled cooldown after result")
		}
	}
	// Registry state is derived even when the local auth is already clean: an
	// older transition may have reached the registry after config reconciliation.
	m.ReconcileRegistryModelStates(ctx, authID)
}

// authQuotaWindowOpen reports whether the auth (or the given model state)
// already tracks an unexpired quota cooldown window at the observation time.
func authQuotaWindowOpen(auth *Auth, resultModel string, now time.Time) bool {
	if auth == nil || resultModel == "" {
		return false
	}
	state := auth.ModelStates[resultModel]
	return state != nil && state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now)
}

func hasActiveCredentialRetry(layers []sdk.CooldownStateRecord, at time.Time) bool {
	for _, layer := range layers {
		if layer.Model == "" && layer.CredentialRetryAfter.After(at) {
			return true
		}
	}
	return false
}

// authHasClearableAvailabilityState reports whether a success outcome would
// clear availability state that other Home nodes can observe.
func authHasClearableAvailabilityState(auth *Auth, resultModel string, now, eventAt time.Time) bool {
	if auth == nil || resultModel == "" || auth.Disabled || auth.Status == StatusDisabled {
		return false
	}
	if state := auth.ModelStates[resultModel]; state != nil {
		if state.Unavailable || state.Quota.Exceeded || !state.NextRetryAfter.IsZero() || state.Status == StatusError || !state.QuotaResetAt.IsZero() {
			return true
		}
	}
	// Apply a delayed success against the retry window at completion,
	// even if the window has expired by the time Home receives it.
	return hasActiveCredentialRetry(auth.CredentialCooldowns, eventAt) ||
		(auth.Status == StatusError && !hasModelError(auth, now))
}

// quotaFingerprint condenses the scheduling-relevant fields of a QuotaState.
type quotaFingerprint struct {
	exceeded    bool
	scope       string
	reason      string
	recoverUnix int64
	level       int
}

// availabilityFingerprintValue condenses the fields of an auth (and one model
// state) that determine scheduling availability, so state mutations can
// cheaply detect whether a transition changed anything worth persisting.
// Observation fences are included because they must survive cross-node replays.
// Volatile diagnostics such as LastError, StatusMessage, and UpdatedAt are excluded.
type availabilityFingerprintValue struct {
	status          Status
	disabled        bool
	unavailable     bool
	nextRetryUnix   int64
	quota           quotaFingerprint
	modelPresent    bool
	modelStatus     Status
	modelUnavail    bool
	modelRetryUnix  int64
	modelResetUnix  int64
	modelObservedAt time.Time
	modelQuota      quotaFingerprint
}

// fingerprintUnix normalizes a time for fingerprint comparison.
func fingerprintUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// fingerprintQuota builds a quota fingerprint.
func fingerprintQuota(quota QuotaState) quotaFingerprint {
	return quotaFingerprint{
		exceeded:    quota.Exceeded,
		scope:       quota.Scope,
		reason:      quota.Reason,
		recoverUnix: fingerprintUnix(quota.NextRecoverAt),
		level:       quota.BackoffLevel,
	}
}

// availabilityFingerprint builds the comparable availability view of an auth.
func availabilityFingerprint(auth *Auth, resultModel string) availabilityFingerprintValue {
	fp := availabilityFingerprintValue{}
	if auth == nil {
		return fp
	}
	fp.status = auth.Status
	fp.disabled = auth.Disabled
	fp.unavailable = auth.Unavailable
	fp.nextRetryUnix = fingerprintUnix(auth.NextRetryAfter)
	fp.quota = fingerprintQuota(auth.Quota)
	if resultModel != "" {
		if state := auth.ModelStates[resultModel]; state != nil {
			fp.modelPresent = true
			fp.modelStatus = state.Status
			fp.modelUnavail = state.Unavailable
			fp.modelRetryUnix = fingerprintUnix(state.NextRetryAfter)
			fp.modelResetUnix = fingerprintUnix(state.QuotaResetAt)
			fp.modelObservedAt = state.LastObservedAt
			fp.modelQuota = fingerprintQuota(state.Quota)
		}
	}
	return fp
}

// adoptPersistedCredentialLocked replaces persisted credential fields while
// retaining state that only exists in the local runtime. The caller must hold m.mu.
func (m *Manager) adoptPersistedCredentialLocked(local, persisted *Auth) {
	if m == nil || local == nil || persisted == nil {
		return
	}

	previousIndex := strings.TrimSpace(local.Index)
	localModelStates := local.ModelStates
	localStorage := local.Storage
	localRuntime := local.Runtime
	localFileName := local.FileName
	localSuccess := local.Success
	localFailed := local.Failed
	localRecentRequests := local.recentRequests
	localIndexAssigned := local.indexAssigned

	replacement := persisted.Clone()
	if strings.TrimSpace(replacement.Index) == "" {
		replacement.Index = local.Index
	}
	if strings.TrimSpace(replacement.FileName) == "" {
		replacement.FileName = localFileName
	}
	if replacement.Storage == nil {
		replacement.Storage = localStorage
	}
	if replacement.Runtime == nil {
		replacement.Runtime = localRuntime
	}
	replacement.ModelStates = localModelStates
	replacement.Success = localSuccess
	replacement.Failed = localFailed
	replacement.recentRequests = localRecentRequests
	replacement.indexAssigned = localIndexAssigned
	*local = *replacement

	nextIndex := strings.TrimSpace(local.Index)
	if previousIndex != "" && previousIndex != nextIndex {
		if indexed := m.indexAuth[previousIndex]; indexed == local {
			delete(m.indexAuth, previousIndex)
		}
	}
	if nextIndex != "" {
		if m.indexAuth == nil {
			m.indexAuth = make(map[string]*Auth)
		}
		m.indexAuth[nextIndex] = local
	}
}

// adoptPersistedResultState merges the authoritative persisted state produced
// by a StateMutator back into the manager's in-memory auth. The boolean reports
// whether that snapshot remained current enough to apply its registry effects.
func (m *Manager) adoptPersistedResultState(result Result, resultModel string, persisted *Auth, now time.Time) (*Auth, bool) {
	if persisted == nil {
		return nil, false
	}
	resultModel = publishedResultModelKey(registry.GetGlobalRegistry(), persisted, resultModel)
	migratePublishedModelState(persisted, resultModel)
	resultModel = publishedModelStateKey(persisted, resultModel)
	unlockUpdate := m.updateLocks.lock(persisted.ID)
	defer unlockUpdate()
	m.mu.Lock()
	defer m.mu.Unlock()
	local := m.auths[persisted.ID]
	if local == nil {
		return nil, false
	}
	if local.StateVersion > 0 && persisted.StateVersion > 0 && local.StateVersion > persisted.StateVersion {
		return local.Clone(), false
	}
	localRefreshBlocked := local.RuntimeRefreshBlocked ||
		(local.LastError != nil && strings.EqualFold(strings.TrimSpace(local.LastError.Code), refreshTransientErrorCode))
	adoptPersistedCredential := persisted.StateVersion > 0 && persisted.StateVersion > local.StateVersion
	if isTokenVersionFencedResult(result) {
		if AuthIsNewerThanObserved(local, result.AccessTokenSHA256) {
			return local.Clone(), false
		}
		if AuthIsNewerThanObserved(persisted, result.AccessTokenSHA256) {
			adoptPersistedCredential = true
		}
	}
	if adoptPersistedCredential {
		m.adoptPersistedCredentialLocked(local, persisted)
		local.ModelStates = mergePersistedCooldownModelStates(persisted.ModelStates, local.ModelStates)
	}
	local.CredentialCooldowns = sdk.CloneCredentialCooldowns(persisted.CredentialCooldowns)
	local.CredentialObservedAt = persisted.CredentialObservedAt
	local.DevinQuotaObservedAt = persisted.DevinQuotaObservedAt
	local.QuotaResetAt = persisted.QuotaResetAt
	if persisted.Quota.Reason == "credential_quota" {
		local.Quota = persisted.Quota
	}
	local.Disabled = persisted.Disabled
	local.UpdatedAt = persisted.UpdatedAt
	local.StateVersion = persisted.StateVersion
	local.LastRefreshError = cloneError(persisted.LastRefreshError)
	local.NextRefreshAfter = persisted.NextRefreshAfter
	migratePublishedModelState(local, resultModel)
	if state := persisted.ModelStates[resultModel]; state != nil {
		if local.ModelStates == nil {
			local.ModelStates = make(map[string]*ModelState)
		}
		local.ModelStates[resultModel] = state.Clone()
	} else if local.ModelStates != nil {
		delete(local.ModelStates, resultModel)
	}
	// Adopt the persisted spelling without retaining a second SDK-equivalent
	// cooldown. Merge by execution time so newer local failures still survive.
	for model, state := range local.ModelStates {
		if model != resultModel && strings.EqualFold(canonicalModelKey(model), canonicalModelKey(resultModel)) {
			current := local.ModelStates[resultModel]
			merged := MergePersistedModelState(current, state)
			if current != nil {
				markModelObserved(merged, Result{ObservedAt: current.LastObservedAt})
			}
			if state != nil {
				markModelObserved(merged, Result{ObservedAt: state.LastObservedAt})
			}
			local.ModelStates[resultModel] = merged
			delete(local.ModelStates, model)
		}
	}
	updateAggregatedAvailability(local, now)
	if persisted.Quota.Reason == "credential_quota" {
		local.Quota = persisted.Quota
		local.NextRetryAfter = persisted.NextRetryAfter
		local.Unavailable = persisted.Unavailable
	}
	persistedRefreshBlocked := RefreshBlocksDispatch(persisted)
	local.RuntimeRefreshBlocked = persistedRefreshBlocked
	if localRefreshBlocked && !persistedRefreshBlocked {
		local.StatusMessage = ""
		local.LastError = nil
		var latestModelError *ModelState
		for _, state := range local.ModelStates {
			if state == nil {
				continue
			}
			activeError := state.LastError != nil ||
				(state.Status == StatusError && state.Unavailable && (state.NextRetryAfter.IsZero() || state.NextRetryAfter.After(now)))
			if !activeError {
				continue
			}
			if latestModelError == nil || state.UpdatedAt.After(latestModelError.UpdatedAt) {
				latestModelError = state
			}
		}
		if latestModelError != nil {
			local.Status = StatusError
			local.StatusMessage = latestModelError.StatusMessage
			local.LastError = cloneError(latestModelError.LastError)
			if local.StatusMessage == "" && local.LastError != nil {
				local.StatusMessage = local.LastError.Message
			}
		}
	}
	// The persisted copy can report a clean active state even though this
	// node still tracks a model error that was never persisted (for example a
	// transient 5xx). Keep the local error view in that case.
	if persisted.Status != StatusActive || !hasModelError(local, now) {
		local.Status = persisted.Status
		local.StatusMessage = persisted.StatusMessage
		local.LastError = cloneError(persisted.LastError)
	}
	if persisted.Disabled || persisted.Status == StatusDisabled {
		local.Unavailable = true
	}
	if persistedRefreshBlocked {
		local.Unavailable = true
		local.NextRetryAfter = persisted.NextRetryAfter
	}
	return local.Clone(), true
}

// resultAuthLocked handles a result auth locked.
func isTokenVersionedSuccessResult(result Result) bool {
	_, validHash := normalizeSHA256Hex(result.AccessTokenSHA256)
	return validHash && result.Success
}

func isTokenVersionFencedResult(result Result) bool {
	_, validHash := normalizeSHA256Hex(result.AccessTokenSHA256)
	return validHash && (result.Success || statusCodeFromResult(result.Error) == http.StatusUnauthorized)
}

func (m *Manager) resultAuthLocked(result Result) *Auth {
	if m == nil {
		return nil
	}
	if id := strings.TrimSpace(result.AuthID); id != "" {
		return m.auths[id]
	}
	if index := strings.TrimSpace(result.AuthIndex); index != "" {
		return m.indexAuth[index]
	}
	return nil
}

func (m *Manager) resultAuthID(result Result) string {
	if m == nil {
		return ""
	}
	if id := strings.TrimSpace(result.AuthID); id != "" {
		return id
	}
	index := strings.TrimSpace(result.AuthIndex)
	if index == "" {
		return ""
	}
	m.mu.RLock()
	auth := m.indexAuth[index]
	authID := ""
	if auth != nil {
		authID = strings.TrimSpace(auth.ID)
	}
	m.mu.RUnlock()
	return authID
}

// quotaCooldownDisabledForAuth reports whether cooldown scheduling is disabled
// for this auth.
func (m *Manager) quotaCooldownDisabledForAuth(auth *Auth) bool {
	if auth != nil {
		if disabled := auth.DisableCoolingOverride(); disabled != nil {
			return *disabled
		}
	}
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	return cfg != nil && cfg.DisableCooling
}

// ensureModelState ensures a model state.
func ensureModelState(auth *Auth, model string) *ModelState {
	if auth == nil || model == "" {
		return nil
	}
	if auth.ModelStates == nil {
		auth.ModelStates = make(map[string]*ModelState)
	}
	if state, ok := auth.ModelStates[model]; ok && state != nil {
		return state
	}
	state := &ModelState{Status: StatusActive}
	auth.ModelStates[model] = state
	return state
}

// resetModelState resets a model state.
func resetModelState(state *ModelState, now time.Time) {
	if state == nil {
		return
	}
	state.Unavailable = false
	state.Status = StatusActive
	state.StatusMessage = ""
	state.NextRetryAfter = time.Time{}
	state.LastError = nil
	state.Quota = QuotaState{}
	state.UpdatedAt = now
}

// updateAggregatedAvailability updates an aggregated availability.
func updateAggregatedAvailability(auth *Auth, now time.Time) {
	// Keep validation before state changes so failures leave existing data intact.
	if auth == nil {
		return
	}
	if auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		auth.Unavailable = true
		auth.NextRetryAfter = auth.Quota.NextRecoverAt
		return
	}
	if len(auth.ModelStates) == 0 {
		clearAggregatedAvailability(auth)
		return
	}
	allUnavailable := true
	earliestRetry := time.Time{}
	hasState := false
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		hasState = true
		stateUnavailable := false
		if state.Status == StatusDisabled {
			stateUnavailable = true
		} else if state.Unavailable {
			if state.NextRetryAfter.IsZero() {
				stateUnavailable = false
			} else if state.NextRetryAfter.After(now) {
				stateUnavailable = true
				if earliestRetry.IsZero() || state.NextRetryAfter.Before(earliestRetry) {
					earliestRetry = state.NextRetryAfter
				}
			} else {
				state.Unavailable = false
				state.NextRetryAfter = time.Time{}
			}
		}
		if !stateUnavailable {
			allUnavailable = false
		}
	}
	if !hasState {
		clearAggregatedAvailability(auth)
		return
	}
	auth.Unavailable = allUnavailable
	if allUnavailable {
		auth.NextRetryAfter = earliestRetry
	} else {
		auth.NextRetryAfter = time.Time{}
	}
	auth.Quota = aggregateModelQuota(auth.ModelStates)
}

// aggregateModelQuota builds the credential-level quota view derived from all
// model states.
func aggregateModelQuota(states map[string]*ModelState) QuotaState {
	quotaExceeded := false
	quotaRecover := time.Time{}
	maxBackoffLevel := 0
	for _, state := range states {
		if state == nil || !state.Quota.Exceeded {
			continue
		}
		quotaExceeded = true
		if quotaRecover.IsZero() || (!state.Quota.NextRecoverAt.IsZero() && state.Quota.NextRecoverAt.Before(quotaRecover)) {
			quotaRecover = state.Quota.NextRecoverAt
		}
		if state.Quota.BackoffLevel > maxBackoffLevel {
			maxBackoffLevel = state.Quota.BackoffLevel
		}
	}
	if !quotaExceeded {
		return QuotaState{}
	}
	return QuotaState{
		Exceeded:      true,
		Scope:         quotaScopeModel,
		Reason:        "quota",
		NextRecoverAt: quotaRecover,
		BackoffLevel:  maxBackoffLevel,
	}
}

// clearAggregatedAvailability clears an aggregated availability.
func clearAggregatedAvailability(auth *Auth) {
	if auth == nil {
		return
	}
	auth.Unavailable = false
	auth.NextRetryAfter = time.Time{}
	auth.Quota = QuotaState{}
}

// hasModelError reports whether a model error still keeps the credential in
// error. Only errors inside their cooldown count; once the model can be
// requested again, its LastError remains model diagnostic history only.
func hasModelError(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	for _, state := range auth.ModelStates {
		if state != nil && state.Status == StatusError && state.NextRetryAfter.After(now) {
			return true
		}
	}
	return false
}

// cloneError clones an error.
func cloneError(err *Error) *Error {
	if err == nil {
		return nil
	}
	cloned := &Error{
		Code:       err.Code,
		Message:    err.Message,
		Diagnostic: err.Diagnostic,
		Retryable:  err.Retryable,
		HTTPStatus: err.HTTPStatus,
	}
	if err.Upstream != nil {
		cloned.Upstream = &UpstreamResponse{
			Status: err.Upstream.Status,
			Body:   append([]byte(nil), err.Upstream.Body...),
		}
	}
	return cloned
}

// statusCodeFromResult derives status code from result.
func statusCodeFromResult(err *Error) int {
	if err == nil {
		return 0
	}
	return err.StatusCode()
}

func isModelSupportResultError(err *Error) bool {
	return sdk.IsModelSupportFailure(sdkError(err))
}

// disableAuthAfterUnauthorized permanently disables a credential after a terminal refresh failure.
func disableAuthAfterUnauthorized(auth *Auth, state *ModelState, resultErr *Error, now time.Time) {
	if auth == nil {
		return
	}
	auth.Disabled = true
	auth.Unavailable = true
	auth.RuntimeRefreshBlocked = false
	auth.Status = StatusDisabled
	auth.StatusMessage = "unauthorized"
	auth.NextRetryAfter = time.Time{}
	auth.NextRefreshAfter = time.Time{}
	auth.LastRefreshError = nil
	auth.Quota = QuotaState{}
	auth.UpdatedAt = now
	if resultErr != nil {
		auth.LastError = cloneError(resultErr)
	} else if auth.LastError == nil {
		auth.LastError = &Error{Message: http.StatusText(http.StatusUnauthorized), HTTPStatus: http.StatusUnauthorized}
	}
	if state == nil {
		return
	}
	state.Unavailable = true
	state.Status = StatusDisabled
	state.StatusMessage = "unauthorized"
	state.NextRetryAfter = time.Time{}
	state.Quota = QuotaState{}
	state.UpdatedAt = now
	if resultErr != nil {
		state.LastError = cloneError(resultErr)
	} else if state.LastError == nil {
		state.LastError = &Error{Message: http.StatusText(http.StatusUnauthorized), HTTPStatus: http.StatusUnauthorized}
	}
}

// quotaCooldownAfterFailure uses the SDK deadline to keep no-op events off the shared store.
func quotaCooldownAfterFailure(quota QuotaState, now time.Time, r Result) (time.Time, int) {
	at := r.eventTime(now)
	return sdk.QuotaRecoveryWindow(sdkQuota(quota), at, r.retryHint(at))
}

func (r Result) eventTime(now time.Time) time.Time {
	if !r.ObservedAt.IsZero() && r.ObservedAt.Before(now) {
		return r.ObservedAt
	}
	return now
}

func (r Result) retryHint(now time.Time) *time.Duration {
	if r.ResetAt != nil && (strings.EqualFold(r.Provider, "codex") || strings.EqualFold(r.Provider, "antigravity")) {
		if delay := r.ResetAt.Sub(now); delay > 0 {
			return &delay
		}
	}
	if r.RetryAfter != nil && *r.RetryAfter >= 0 {
		return r.RetryAfter
	}
	return nil
}

// NewUsageResult creates a result from an upstream HTTP response.
func NewUsageResult(authIndex, provider, model string, statusCode int, body string) Result {
	return NewReportedResult(authIndex, provider, model, sdkusage.Failure{StatusCode: statusCode, Body: body})
}

// NewReportedResult consumes the execution outcome classified by the CPA SDK.
func NewReportedResult(authIndex, provider, model string, failure sdkusage.Failure) Result {
	statusCode := failure.StatusCode
	body := strings.TrimSpace(failure.Body)
	authIndex = strings.TrimSpace(authIndex)
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	if statusCode <= 0 {
		statusCode = http.StatusOK
	}
	if statusCode == http.StatusOK {
		return Result{
			AuthIndex: authIndex,
			Provider:  provider,
			Model:     model,
			Success:   true,
		}
	}
	message := body
	if message == "" {
		message = http.StatusText(statusCode)
	}
	if message == "" {
		message = fmt.Sprintf("request failed with status %d", statusCode)
	}
	retryAfter, resetAt := feedback.FailureRetryHints(provider, failure)
	return Result{
		AuthIndex:       authIndex,
		Provider:        provider,
		Model:           model,
		Success:         false,
		CredentialScope: failure.CredentialScope,
		RetryAfter:      retryAfter,
		ResetAt:         resetAt,
		Error: &Error{
			Code:       strings.TrimSpace(failure.Code),
			Message:    message,
			HTTPStatus: statusCode,
		},
	}
}

func isForceCooldownResultError(err *Error) bool {
	return err != nil && err.Code == ErrorCodeForceCooldown
}

func matchRequestScopedErrorActionForResult(auth *Auth, err *Error, cfg *config.Config) (string, bool) {
	if auth == nil || err == nil {
		return "", false
	}
	credential := &sdk.Auth{Provider: auth.Provider, Attributes: auth.Attributes, Metadata: auth.Metadata}
	var shared sdkconfig.Config
	if cfg != nil {
		shared.OAuthRequestScopedErrors = cfg.OAuthRequestScopedErrors
	}
	return sdk.MatchRequestScopedErrorAction(credential, err, &shared)
}
