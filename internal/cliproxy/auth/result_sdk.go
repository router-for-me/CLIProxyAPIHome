package auth

import (
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
		Status:         sdk.Status(state.Status),
		StatusMessage:  state.StatusMessage,
		Unavailable:    unavailable,
		NextRetryAfter: state.NextRetryAfter,
		LastError:      diagnostic,
		Quota:          sdkQuota(state.Quota),
		UpdatedAt:      state.UpdatedAt,
		LastObservedAt: state.LastObservedAt,
		QuotaResetAt:   state.QuotaResetAt,
	}
}
