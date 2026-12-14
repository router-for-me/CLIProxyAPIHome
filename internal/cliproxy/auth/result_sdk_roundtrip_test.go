package auth

import (
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Public Home state and the SDK cooldown records must reconstruct the same
// independent model failure after a quota overlay is removed.
func TestCredentialFeedbackProjectionRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		modelQuota, accountQuota bool
	}{
		{"model", true, false},
		{"account", false, true},
		{"model and account", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
			m := NewManager(nil, nil, nil)
			a := &Auth{ID: "account", Provider: "codex", Status: StatusActive}
			failure := Result{Model: "free", ObservedAt: at, Error: &Error{
				Code: sdk.ErrorCodeForceCooldown, HTTPStatus: http.StatusForbidden, Message: "forbidden",
			}}
			m.applySDKResult(a, failure, failure.Model, at, false)
			original := a.ModelStates["free"].Clone()
			delay := time.Hour
			quota := Result{Error: &Error{Code: sdk.ErrorCodeForceCooldown, HTTPStatus: http.StatusTooManyRequests}, RetryAfter: &delay}
			if tc.modelQuota {
				quota.Model, quota.ObservedAt = "free", at.Add(time.Second)
				m.applySDKResult(a, quota, quota.Model, quota.ObservedAt, false)
			}
			if tc.accountQuota {
				quota.Model, quota.CredentialScope, quota.ObservedAt = "metered", true, at.Add(2*time.Second)
				m.applySDKResult(a, quota, quota.Model, quota.ObservedAt, false)
			}
			data, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			var row Auth
			if err = json.Unmarshal(data, &row); err != nil {
				t.Fatal(err)
			}
			now := at.Add(3 * time.Second)
			projected := sdkSchedulingAuth(&row, now, false)
			if tc.accountQuota && !projected.CredentialObservedAt.Equal(quota.ObservedAt) {
				t.Fatal("lost account observation time")
			}
			if tc.modelQuota {
				sdk.ResetCredentialQuota(projected, []string{"free"}, now)
			}
			sdk.ResetCredentialQuota(projected, nil, now.Add(time.Second))
			got := projected.ModelStates["free"]
			if got == nil || !got.Unavailable || got.LastError == nil || got.LastError.HTTPStatus != http.StatusForbidden || got.LastError.Code != sdk.ErrorCodeForceCooldown || !got.NextRetryAfter.Equal(original.NextRetryAfter) {
				t.Fatalf("independent failure after reset = %+v, want original 403 until %v", got, original.NextRetryAfter)
			}
		})
	}
}

// Exercise the complete client/server error range so changes to the SDK's
// retry status set are detected without maintaining a second copy here.
func TestCredentialSDKRetryRoundStatus(t *testing.T) {
	now := time.Unix(100, 0)
	state := &ModelState{Unavailable: true, NextRetryAfter: now.Add(time.Minute)}
	a := &Auth{ModelStates: map[string]*ModelState{"model": state}}
	var eligible []int
	for status := 400; status < 600; status++ {
		state.LastError = &Error{HTTPStatus: status}
		want := sdk.CredentialRetryRoundStateEligible(&sdk.Error{HTTPStatus: status}, false)
		got := isDispatchRetryRoundCooldown(a, "model", now)
		if got != want {
			t.Errorf("HTTP %d: Home eligibility %t, SDK %t", status, got, want)
		}
		if got {
			eligible = append(eligible, status)
		}
	}
	t.Logf("retryable HTTP statuses %v", eligible)
	state.LastError = nil
	state.Quota.Exceeded = true
	if !isDispatchRetryRoundCooldown(a, "model", now) || isDispatchRetryRoundCooldown(a, "model", state.NextRetryAfter) {
		t.Fatal("quota-only retry must stop at the cooldown boundary")
	}
}
