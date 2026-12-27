package auth

import (
	"maps"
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
		ID:                   a.ID,
		Index:                a.Index,
		Provider:             a.Provider,
		Prefix:               a.Prefix,
		Status:               sdk.Status(a.Status),
		Disabled:             a.Disabled,
		Unavailable:          a.Unavailable,
		StatusMessage:        a.StatusMessage,
		LastError:            sdkError(a.LastError),
		NextRetryAfter:       a.NextRetryAfter,
		LastRefreshedAt:      a.LastRefreshedAt,
		UpdatedAt:            a.UpdatedAt,
		CredentialObservedAt: a.CredentialObservedAt,
		QuotaResetAt:         a.QuotaResetAt,
		NextRefreshAfter:     a.NextRefreshAfter,
		Attributes:           a.Attributes,
		Quota:                sdkQuota(a.Quota),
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
		Status:            sdk.Status(state.Status),
		StatusMessage:     state.StatusMessage,
		Unavailable:       unavailable,
		NextRetryAfter:    state.NextRetryAfter,
		LastError:         diagnostic,
		Quota:             sdkQuota(state.Quota),
		UpdatedAt:         state.UpdatedAt,
		LastObservedAt:    state.LastObservedAt,
		QuotaResetAt:      state.QuotaResetAt,
		QuotaResetFenceAt: state.QuotaResetFenceAt,
	}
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
	sdk.RestoreProjectedCredentialCooldowns(out, a.CredentialCooldowns, now, disableCooling)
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

func (r Result) sdkResult(id, model string, at time.Time) sdk.Result {
	return sdk.Result{AuthID: id, Model: model, Provider: r.Provider, Success: r.Success,
		Error: sdkError(r.Error), CredentialScope: r.CredentialScope, RetryAfter: r.retryHint(at),
		StartedAt: r.StartedAt.UTC(), ObservedAt: r.ObservedAt.UTC(), SkipQuotaObservation: true}
}

func (m *Manager) applySDKResult(a *Auth, r Result, model string, now time.Time, disableCooling bool) sdk.CredentialFeedback {
	at := r.eventTime(now)
	rescoped := !disableCooling && m.needsDevinQuotaRescope(a, at) && rescopeDevinQuota(a, at)
	s := sdkSchedulingAuth(a, at, disableCooling)
	s.Metadata = maps.Clone(a.Metadata)
	effect := sdk.ApplyCredentialFeedback(s, r.sdkResult(a.ID, model, at), at, m.credentialResultPolicy(disableCooling))
	if rescoped {
		effect.SchedulingChanged, effect.RequiresAuthority = true, true
	}
	if !a.RuntimeProjection {
		a.Metadata = s.Metadata
	}
	a.CredentialObservedAt = s.CredentialObservedAt
	if effect.RecheckRefresh {
		a.NextRefreshAfter = s.NextRefreshAfter
	}
	copySDKAvailability(a, s, now, disableCooling)
	a.UpdatedAt = now
	return effect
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
// headers. Execution, observation and reset timestamps come from the SDK.
func copySDKModelAvailability(a *Auth, s *sdk.Auth) {
	for id, x := range s.ModelStates {
		if x == nil {
			continue
		}
		y := ensureModelState(a, id)
		y.UpdatedAt, y.LastObservedAt, y.QuotaResetAt = x.UpdatedAt, x.LastObservedAt, x.QuotaResetAt
		y.QuotaResetFenceAt = x.QuotaResetFenceAt
		y.Status = Status(x.Status)
		y.StatusMessage = x.StatusMessage
		y.Unavailable = x.Unavailable
		y.NextRetryAfter = x.NextRetryAfter
		y.LastError = homeError(x.LastError, y.LastError)
		y.Quota = homeQuota(x.Quota)
	}
}
