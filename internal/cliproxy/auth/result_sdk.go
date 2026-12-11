package auth

import (
	"maps"
	"slices"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

func sdkError(e *Error) *sdk.Error {
	if e == nil {
		return nil
	}
	code := e.Code
	if code == "" && e.HTTPStatus == 499 {
		// Older Home rows and CPA feedback represented client disconnects by status alone.
		code = sdk.ErrorCodeConnectionLifecycle
	}
	return &sdk.Error{Code: code, Message: e.Message, HTTPStatus: e.HTTPStatus, Retryable: e.Retryable}
}

func homeError(e *sdk.Error, prior *Error) *Error {
	if e == nil {
		return nil
	}
	if prior != nil && sdkError(prior).Code == e.Code && prior.Message == e.Message && prior.HTTPStatus == e.HTTPStatus && prior.Retryable == e.Retryable {
		return prior
	}
	return &Error{Code: e.Code, Message: e.Message, HTTPStatus: e.HTTPStatus, Retryable: e.Retryable}
}

func sdkQuota(q QuotaState) sdk.QuotaState {
	return sdk.QuotaState{Exceeded: q.Exceeded, Reason: q.Reason, NextRecoverAt: q.NextRecoverAt, BackoffLevel: q.BackoffLevel}
}

func homeQuota(q sdk.QuotaState) QuotaState {
	v := QuotaState{Exceeded: q.Exceeded, Reason: q.Reason, NextRecoverAt: q.NextRecoverAt, BackoffLevel: q.BackoffLevel}
	if q.Exceeded || q.Reason != "" {
		v.Scope = quotaScopeModel
		if q.Reason == "credential_quota" {
			v.Scope = "credential"
		}
	}
	return v
}

// sdkSchedulingBase exposes only scheduling state. Token acquisition and row
// revisions remain owned by Home; an SDK credential is never used as a DB row.
func sdkSchedulingBase(a *Auth) sdk.Auth {
	out := sdk.Auth{
		ID:              a.ID,
		Index:           a.Index,
		Provider:        a.Provider,
		Prefix:          a.Prefix,
		Status:          sdk.Status(a.Status),
		Disabled:        a.Disabled,
		Unavailable:     a.Unavailable,
		StatusMessage:   a.StatusMessage,
		LastError:       sdkError(a.LastError),
		NextRetryAfter:  a.NextRetryAfter,
		LastRefreshedAt: a.LastRefreshedAt,
		UpdatedAt:       a.UpdatedAt,
		Attributes:      a.Attributes,
		Quota:           sdkQuota(a.Quota),
	}
	if len(a.CredentialCooldowns) == 0 && a.Quota.Scope == "credential" && a.Quota.Reason != "credential_quota" && a.Quota.Exceeded {
		// Before credential-scoped feedback Home stored these aggregates for display.
		out.Unavailable = false
		out.NextRetryAfter = time.Time{}
		out.Quota = sdk.QuotaState{}
	}
	return out
}

func sdkModelState(state *ModelState) *sdk.ModelState {
	diagnostic := sdkError(state.LastError)
	unavailable := state.Unavailable
	if unavailable && state.Status != StatusDisabled && state.NextRetryAfter.IsZero() && !state.Quota.Exceeded && state.Quota.NextRecoverAt.IsZero() {
		// Earlier Home versions kept the unavailable flag on ordinary HTTP errors
		// even when no cooldown applied. These rows remained eligible for dispatch.
		legacyHTTPError := state.Status == StatusError && diagnostic != nil && diagnostic.Code == "" && diagnostic.HTTPStatus > 0
		if legacyHTTPError || sdk.SkipsCredentialCooldown(diagnostic) {
			unavailable = false
		}
	}
	return &sdk.ModelState{
		Status:         sdk.Status(state.Status),
		StatusMessage:  state.StatusMessage,
		Unavailable:    unavailable,
		NextRetryAfter: state.NextRetryAfter,
		LastError:      diagnostic,
		Quota:          sdkQuota(state.Quota),
		UpdatedAt:      state.UpdatedAt,
	}
}

func sdkCooldownRecords(a *Auth) []sdk.CooldownStateRecord {
	records := a.CredentialCooldowns
	// Management or an older peer may revise a model deadline without updating its SDK snapshot.
	stale := func(record sdk.CooldownStateRecord) bool {
		state := a.ModelStates[record.Model]
		return record.Model != "" && state != nil && !record.NextRetryAfter.Equal(state.NextRetryAfter)
	}
	cloned := false
	if slices.ContainsFunc(records, stale) {
		records = slices.DeleteFunc(slices.Clone(records), stale)
		cloned = true
	}
	for i, record := range records {
		state := a.ModelStates[record.Model]
		if record.Model == "" || state == nil || !state.Unavailable || state.Status == StatusDisabled || state.UpdatedAt.IsZero() || state.UpdatedAt.Equal(record.UpdatedAt) {
			continue
		}
		// Rebase the SDK envelope only when its public fields still match.
		// Otherwise an account timestamp makes the SDK mistake its reporting
		// model's outer 429 for a newer independent model layer on restore.
		projected := record
		projected.Quota = sdkQuota(state.Quota)
		projected.LastError = sdkError(state.LastError)
		if !sdk.EqualCredentialCooldowns([]sdk.CooldownStateRecord{record}, []sdk.CooldownStateRecord{projected}) {
			continue
		}
		if !cloned {
			records = slices.Clone(records)
			cloned = true
		}
		records[i].UpdatedAt = state.UpdatedAt
	}
	return records
}

// equalSchedulingCooldowns excludes quota response text from publication decisions.
// Providers may report a decreasing relative delay beside an unchanged absolute
// reset. Codes, deadlines, independent failures, and force provenance still count.
func equalSchedulingCooldowns(a, b []sdk.CooldownStateRecord) bool {
	left, right := sdk.CloneCredentialCooldowns(a), sdk.CloneCredentialCooldowns(b)
	for _, records := range [][]sdk.CooldownStateRecord{left, right} {
		for i := range records {
			r := &records[i]
			if r.Quota.Exceeded && r.LastError != nil && r.LastError.HTTPStatus == 429 &&
				!sdk.IsModelSupportFailure(r.LastError) && !sdk.SkipsCredentialCooldown(r.LastError) {
				r.LastError.Message = ""
			}
			if state := r.IndependentState; state != nil && state.Quota.Exceeded &&
				state.LastError != nil && state.LastError.HTTPStatus == 429 &&
				!sdk.IsModelSupportFailure(state.LastError) && !sdk.SkipsCredentialCooldown(state.LastError) {
				if state.StatusMessage == state.LastError.Message {
					state.StatusMessage = ""
				}
				state.LastError.Message = ""
			}
		}
	}
	return sdk.EqualCredentialCooldowns(left, right)
}

func sdkPublicAuth(a *Auth) *sdk.Auth {
	out := sdkSchedulingBase(a)
	if len(a.ModelStates) > 0 {
		out.ModelStates = make(map[string]*sdk.ModelState, len(a.ModelStates))
		for model, state := range a.ModelStates {
			if state != nil {
				out.ModelStates[model] = sdkModelState(state)
			}
		}
	}
	return &out
}

func sdkSchedulingAuth(a *Auth, now time.Time, disableCooling bool) *sdk.Auth {
	if a == nil {
		return nil
	}
	out := sdkPublicAuth(a)
	sdk.RestoreCredentialCooldowns(out, sdkCooldownRecords(a), now, disableCooling)
	return out
}

func (m *Manager) credentialResultPolicy(disableCooling bool) sdk.CredentialResultPolicy {
	var policy sdk.CredentialResultPolicy
	if cfg, _ := m.runtimeConfig.Load().(*config.Config); cfg != nil {
		policy = cfg.CredentialRules
	}
	policy.DisableCooling = disableCooling
	return policy
}

func (m *Manager) applySDKResult(a *Auth, r Result, model string, now time.Time, disableCooling bool) {
	model = publishedModelStateKey(a, model)
	at := r.eventTime(now)
	if !disableCooling && m.needsDevinQuotaRescope(a, at) {
		rescopeDevinQuota(a, at)
	}
	s := sdkSchedulingAuth(a, at, disableCooling)
	s.Metadata = maps.Clone(a.Metadata)
	if !r.Success && r.Error != nil && sdk.SkipsCredentialCooldown(sdkError(r.Error)) {
		state := ensureModelState(a, model)
		if !state.Unavailable {
			state.LastError = cloneError(r.Error)
			state.StatusMessage = r.Error.Message
			state.UpdatedAt = at
		}
		markModelObserved(state, r)
		return
	}
	hadCredentialRetry := r.Success && !r.ObservedAt.IsZero() &&
		hasActiveCredentialRetry(a.CredentialCooldowns, at) &&
		hasActiveCredentialRetry(sdk.CredentialCooldowns(s, at, disableCooling), at)
	outcome := sdk.Result{
		AuthID:               a.ID,
		Provider:             r.Provider,
		CredentialScope:      r.CredentialScope,
		Model:                model,
		Success:              r.Success,
		Error:                sdkError(r.Error),
		SkipQuotaObservation: true,
	}
	outcome.RetryAfter = r.retryHint(at)
	credentialScope := sdk.ApplyCredentialResult(s, outcome, at, m.credentialResultPolicy(disableCooling))
	// Only a success that clears the account retry orders later credential feedback.
	clearedCredentialRetry := hadCredentialRetry && !hasActiveCredentialRetry(sdk.CredentialCooldowns(s, at, disableCooling), at)
	if (credentialScope || clearedCredentialRetry) && r.ObservedAt.After(a.CredentialObservedAt) {
		a.CredentialObservedAt = r.ObservedAt.UTC()
	}
	if !a.RuntimeProjection {
		a.Metadata = s.Metadata
	}
	copySDKAvailability(a, s, now, disableCooling)
	if !credentialScope {
		if state := s.ModelStates[model]; state != nil {
			a.ModelStates[model].UpdatedAt = state.UpdatedAt
		}
	}
	// Older rows kept expired LastError values for the operator's history.
	// Clear a mirrored summary after recovery while preserving that model history.
	if r.Success && !a.Disabled && !a.Unavailable && a.Status == StatusError && authErrorMirroredByModel(a) && !hasModelError(a, now) {
		a.LastError = nil
		a.StatusMessage = ""
		a.Status = StatusActive
	}
	if y := a.ModelStates[model]; !credentialScope && y != nil {
		// An older independent failure may inherit an active account quota. It
		// must not retire the model reset marker and let a late 429 reopen it.
		if (r.Success || y.Quota.Exceeded) && (r.ObservedAt.IsZero() || r.ObservedAt.After(y.QuotaResetAt)) {
			y.QuotaResetAt = time.Time{}
		}
		markModelObserved(y, r)
	}
	a.UpdatedAt = now
}

func copySDKAvailability(a *Auth, s *sdk.Auth, now time.Time, disableCooling bool) {
	a.Disabled = s.Disabled
	a.Status = Status(s.Status)
	a.StatusMessage = s.StatusMessage
	a.LastError = homeError(s.LastError, a.LastError)
	a.Unavailable = s.Unavailable
	a.NextRetryAfter = s.NextRetryAfter
	a.Quota = homeQuota(s.Quota)
	copySDKModelAvailability(a, s)
	a.CredentialCooldowns = sdk.CredentialCooldowns(s, now, disableCooling)
}

// copySDKModelAvailability transfers model layers without replacing credential
// headers or Home-owned observation and reset fences. Account wrapping and
// release are not model observations; callers stamp actual model executions.
func copySDKModelAvailability(a *Auth, s *sdk.Auth) {
	for id, x := range s.ModelStates {
		if x == nil {
			continue
		}
		y := ensureModelState(a, id)
		y.Status = Status(x.Status)
		y.StatusMessage = x.StatusMessage
		y.Unavailable = x.Unavailable
		y.NextRetryAfter = x.NextRetryAfter
		y.LastError = homeError(x.LastError, y.LastError)
		y.Quota = homeQuota(x.Quota)
	}
}
