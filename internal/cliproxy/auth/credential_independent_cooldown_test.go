package auth

import (
	"net/http"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCarryIndependentCooldownStripsQuotaLayers(t *testing.T) {
	for _, tc := range []struct {
		name        string
		independent bool
		forceQuota  bool
	}{
		{name: "quota only"},
		{name: "forced quota only", forceQuota: true},
		{name: "independent cooldown masked by quota", independent: true},
		{name: "independent cooldown masked by forced quota", independent: true, forceQuota: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, disableCooling := range []bool{false, true} {
				at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
				m := NewManager(nil, nil, nil)
				t.Cleanup(m.Shutdown)
				local := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
				var independentDeadline time.Time
				if tc.independent {
					failedAt := at.Add(-time.Second)
					m.applyResultTransition(local, Result{Model: "model", ObservedAt: failedAt,
						Error: &Error{HTTPStatus: http.StatusInternalServerError}}, "model", failedAt, false)
					independentDeadline = local.ModelStates["model"].NextRetryAfter
				}
				quota := quotaResult(local.ID, "model")
				delay := time.Hour
				quota.ObservedAt, quota.RetryAfter = at, &delay
				if tc.forceQuota {
					quota.Error.Code = ErrorCodeForceCooldown
				}
				m.applyResultTransition(local, quota, "model", at, false)
				source := sdk.CloneCredentialCooldowns(local.CredentialCooldowns)
				resetAt := at.Add(time.Second)
				persisted := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive, QuotaResetAt: resetAt,
					ModelStates: map[string]*ModelState{"model": {Status: StatusActive, QuotaResetAt: resetAt}},
				}
				wantCarry := tc.independent && !disableCooling
				if carried := m.carryLocalIndependentCooldowns(persisted, local, at.Add(2*time.Second), disableCooling); carried != wantCarry {
					t.Fatalf("carried = %t, want %t; disable cooling = %t", carried, wantCarry, disableCooling)
				}
				state := persisted.ModelStates["model"]
				if wantCarry {
					if !state.Unavailable || !state.NextRetryAfter.Equal(independentDeadline) || !state.QuotaResetAt.Equal(resetAt) {
						t.Fatalf("independent cooldown or reset fence changed: %+v; deadline %v", state, independentDeadline)
					}
				} else if state.Unavailable || !state.NextRetryAfter.IsZero() {
					t.Fatalf("quota-only or disabled-cooling state was carried: %+v", state)
				}
				if state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() {
					t.Fatalf("carry restored a quota after reset: %+v", state.Quota)
				}
				for _, record := range persisted.CredentialCooldowns {
					if !record.ForceCooldownUntil.IsZero() || !record.QuotaForceCooldownUntil.IsZero() {
						t.Fatal("carry restored a force deadline derived from quota")
					}
				}
				if !sdk.EqualCredentialCooldowns(source, local.CredentialCooldowns) {
					t.Fatal("carry modified the source snapshot")
				}
			}
		})
	}
}
