package auth

import (
	"strconv"
	"strings"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// DevinSessionToken resolves the credential used in the quota probe's request body.
func DevinSessionToken(a *Auth) string {
	return sdk.DevinSessionToken(a.storedCredential())
}

// DevinQuotaRevalidationDue evaluates the CPA refresh schedule using the last
// collector attempt without marking the credential's OAuth grant refreshed.
func DevinQuotaRevalidationDue(a *Auth, lastProbe, now time.Time) bool {
	if a == nil || !strings.EqualFold(a.Provider, "devin") || a.Disabled || a.Status == StatusDisabled || RefreshBlocksDispatch(a) {
		return false
	}
	view := sdkPublicAuth(a)
	if lastProbe.After(view.LastRefreshedAt) {
		view.LastRefreshedAt = lastProbe
	}
	view.Quota.ObservedAt = a.DevinQuotaObservedAt
	next, active := sdk.DevinQuotaRevalidateAt(view, now)
	return active && !next.After(now)
}

func (m *Manager) needsDevinQuotaRescope(a *Auth, now time.Time) bool {
	if a == nil || !m.credentialResultPolicy(false).DevinModelLevelCooling || RefreshBlocksDispatch(a) {
		return false
	}
	view := sdkSchedulingBase(a)
	return sdk.HasDevinCredentialQuota(&view, now)
}

func rescopeDevinQuota(a *Auth, now time.Time) bool {
	view := sdkSchedulingAuth(a, now, false)
	if !sdk.RescopeDevinCredentialQuotaForModelCooling(view, now) {
		return false
	}
	// The model that supplied the exhausted observation now owns its fence.
	for model, s := range view.ModelStates {
		if old := a.ModelStates[model]; old != nil && s != nil && s.Quota.Exceeded && s.Quota.Reason == "quota" {
			markModelObserved(old, Result{ObservedAt: old.UpdatedAt})
		}
	}
	copySDKAvailability(a, view, now, false)
	a.UpdatedAt = now
	return true
}

// RecoverDevinQuota applies an accepted probe to the latest credential row.
// The start of the probe, not its completion, fences concurrent failures.
func RecoverDevinQuota(a *Auth, probeStarted, now time.Time, daily, weekly float64) bool {
	if a == nil || a.Disabled || a.Status == StatusDisabled || RefreshBlocksDispatch(a) {
		return false
	}
	prior := sdkSchedulingAuth(a, now, false)
	prior.Quota.ObservedAt = a.DevinQuotaObservedAt
	if !a.CredentialObservedAt.IsZero() {
		prior.UpdatedAt = a.CredentialObservedAt
	}
	for model, s := range prior.ModelStates {
		if old := a.ModelStates[model]; old != nil && s != nil && old.LastObservedAt.After(s.UpdatedAt) {
			s.UpdatedAt = old.LastObservedAt
		}
	}
	observed := prior.Clone()
	observed.Quota.ObservedAt = probeStarted
	observed.Quota.Signals = map[string]string{
		"daily_quota_remaining_percent":  strconv.FormatFloat(daily, 'f', -1, 64),
		"weekly_quota_remaining_percent": strconv.FormatFloat(weekly, 'f', -1, 64),
	}
	if !sdk.ApplyDevinQuotaRestoration(observed, prior, now) {
		return false
	}
	copySDKAvailability(a, observed, now, false)
	a.DevinQuotaObservedAt, a.UpdatedAt = probeStarted, now
	return true
}
