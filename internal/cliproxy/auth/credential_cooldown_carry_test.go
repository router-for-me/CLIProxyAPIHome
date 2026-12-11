package auth

import (
	"net/http"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestReviewWrapped403DoesNotOverrideNewerSharedSuccess(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	store := &fakeMutatorStore{}
	m := NewManager(store, nil, nil)
	t.Cleanup(m.Shutdown)
	local := &Auth{ID: t.Name(), Provider: "antigravity", Status: StatusActive, StateVersion: 1, RuntimeProjection: true}
	m.applyResultTransition(local, Result{Model: "metered", ObservedAt: at,
		Error: &Error{HTTPStatus: http.StatusForbidden}}, "metered", at, false)
	quota := quotaResult(local.ID, "free")
	delay := time.Hour
	quota.CredentialScope, quota.ObservedAt, quota.RetryAfter = true, at.Add(time.Second), &delay
	m.applyResultTransition(local, quota, "free", quota.ObservedAt, false)

	// Simulate a peer's quota reset and later model success, without delivering
	// that shared state to the node which still holds the wrapped 403.
	shared := local.Clone()
	resetAt := at.Add(2 * time.Second)
	view := sdkSchedulingAuth(shared, resetAt, false)
	if !sdk.ReleaseCredentialQuota(view, resetAt) {
		t.Fatal("fixture did not clear the account quota")
	}
	copySDKAvailability(shared, view, resetAt, false)
	shared.QuotaResetAt = resetAt
	succeededAt := at.Add(3 * time.Second)
	m.applyResultTransition(shared, Result{Model: "metered", ObservedAt: succeededAt, Success: true}, "metered", succeededAt, false)
	shared.StateVersion++
	store.persisted = shared
	registerDispatchTestModel(t, local.ID, local.Provider, "metered", "free")
	if _, errRegister := m.Register(WithSkipPersist(t.Context()), local); errRegister != nil {
		t.Fatal(errRegister)
	}
	if state := shared.ModelStates["metered"]; state == nil || state.Unavailable || state.LastError != nil {
		t.Fatalf("fixture did not persist a successful model: %+v", state)
	}
	failedAt := time.Now().UTC()
	if errMark := m.MarkResult(t.Context(), Result{AuthID: local.ID, Model: "free", CredentialScope: true,
		ObservedAt: failedAt, Error: &Error{HTTPStatus: http.StatusServiceUnavailable}}); errMark != nil {
		t.Fatal(errMark)
	}
	state := store.persistedSnapshot().ModelStates["metered"]
	if state == nil {
		t.Fatal("successful model state disappeared")
	}
	if state.Unavailable || !state.NextRetryAfter.IsZero() || state.LastError != nil || !state.LastObservedAt.Equal(succeededAt) {
		t.Fatalf("old wrapped 403 resurrected over shared success: updated=%s observed=%s retry=%s last=%+v",
			state.UpdatedAt, state.LastObservedAt, state.NextRetryAfter, state.LastError)
	}
	if errMark := m.MarkResult(t.Context(), Result{AuthID: local.ID, Model: "free", ObservedAt: failedAt.Add(time.Second), Success: true}); errMark != nil {
		t.Fatal(errMark)
	}
	if _, errDispatch := m.Dispatch(t.Context(), []string{local.Provider}, "metered", Options{}); errDispatch != nil {
		t.Fatalf("successful model remains blocked after the sibling retry clears: %v", errDispatch)
	}
}

func TestCarryWrappedIndependentKeepsOriginalTimestamp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		code     string
		message  string
		attempts int
	}{
		{name: "payment required", status: http.StatusPaymentRequired, attempts: 1},
		{name: "not found", status: http.StatusNotFound, attempts: 1},
		{name: "internal server error", status: http.StatusInternalServerError, attempts: 1},
		{name: "ordinary forbidden", status: http.StatusForbidden, attempts: 1},
		{name: "forced", status: http.StatusForbidden, code: ErrorCodeForceCooldown, attempts: 1},
		{name: "cloudflare", status: http.StatusForbidden, message: "cloudflare challenge", attempts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			m := NewManager(nil, nil, nil)
			t.Cleanup(m.Shutdown)
			local := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
			for i := range tc.attempts {
				failedAt := at.Add(time.Duration(2+i) * time.Second)
				m.applyResultTransition(local, Result{Model: "model", ObservedAt: failedAt,
					Error: &Error{HTTPStatus: tc.status, Code: tc.code, Message: tc.message}}, "model", failedAt, false)
			}
			original := local.ModelStates["model"].Clone()
			quota := quotaResult(local.ID, "sibling")
			delay := time.Hour
			quota.CredentialScope, quota.ObservedAt, quota.RetryAfter = true, at.Add(4*time.Second), &delay
			m.applyResultTransition(local, quota, "sibling", quota.ObservedAt, false)
			diagnosticAt := at.Add(4500 * time.Millisecond)
			m.applyResultTransition(local, Result{Model: "model", ObservedAt: diagnosticAt,
				Error: &Error{HTTPStatus: 499}}, "model", diagnosticAt, false)
			sourceRecords := sdk.CloneCredentialCooldowns(local.CredentialCooldowns)

			persisted := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive}
			succeededAt := at.Add(time.Second)
			m.applyResultTransition(persisted, Result{Model: "model", ObservedAt: succeededAt, Success: true}, "model", succeededAt, false)
			if !m.carryLocalIndependentCooldowns(persisted, local, at.Add(5*time.Second), false) {
				t.Fatal("genuinely newer wrapped independent cooldown was not carried")
			}
			state := persisted.ModelStates["model"]
			if state == nil || !state.UpdatedAt.Equal(original.UpdatedAt) || !state.LastObservedAt.Equal(diagnosticAt) ||
				!state.NextRetryAfter.Equal(original.NextRetryAfter) || state.Quota != original.Quota ||
				state.LastError == nil || state.LastError.HTTPStatus != tc.status || state.LastError.Code != tc.code {
				t.Fatalf("wrapped independent cooldown lost its original timestamp, deadline, or backoff: %+v, want %+v", state, original)
			}
			if !sdk.EqualCredentialCooldowns(sourceRecords, local.CredentialCooldowns) {
				t.Fatal("carrying a wrapped failure modified the source snapshot")
			}
		})
	}
}

func TestCarryLocalForbiddenKeepsOriginalDeadline(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	local := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
	m.applyResultTransition(local, Result{AuthID: local.ID, Model: "model", ObservedAt: at,
		Error: &Error{HTTPStatus: http.StatusForbidden}}, "model", at, false)
	original := local.ModelStates["model"].Clone()
	diagnosticAt := at.Add(5 * time.Minute)
	m.applyResultTransition(local, Result{AuthID: local.ID, Model: "model", ObservedAt: diagnosticAt,
		Error: &Error{HTTPStatus: 499}}, "model", diagnosticAt, false)
	if !local.ModelStates["model"].LastObservedAt.Equal(diagnosticAt) || !local.ModelStates["model"].UpdatedAt.Equal(original.UpdatedAt) {
		t.Fatal("diagnostic fixture must advance the observation fence without changing the cooldown")
	}
	persisted := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive}
	now := diagnosticAt.Add(time.Minute)
	if !m.carryLocalIndependentCooldowns(persisted, local, now, false) {
		t.Fatal("active local 403 was not carried")
	}
	state := persisted.ModelStates["model"]
	if state == nil || !state.NextRetryAfter.Equal(original.NextRetryAfter) || !state.UpdatedAt.Equal(original.UpdatedAt) || !state.LastObservedAt.Equal(diagnosticAt) {
		t.Fatalf("carry changed the original cooldown or observation fence: %+v", state)
	}
	view := sdkSchedulingAuth(persisted, now, false)
	if !view.ModelStates["model"].NextRetryAfter.Equal(original.NextRetryAfter) {
		t.Fatal("SDK snapshot restored a different cooldown deadline")
	}

	// A shared success after the failure outranks a later diagnostic-only fence.
	shared := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive}
	succeededAt := at.Add(time.Minute)
	m.applyResultTransition(shared, Result{AuthID: shared.ID, Model: "model", ObservedAt: succeededAt, Success: true}, "model", succeededAt, false)
	if m.carryLocalIndependentCooldowns(shared, local, now, false) || shared.ModelStates["model"].Unavailable {
		t.Fatal("diagnostic-only feedback resurrected a failure cleared by a newer shared success")
	}
}

func TestCarryLocalForbiddenHonorsQuotaReset(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	local := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
	quota := quotaResult(local.ID, "model")
	delay := time.Hour
	quota.ObservedAt, quota.RetryAfter = at.Add(-time.Minute), &delay
	m.applyResultTransition(local, quota, "model", quota.ObservedAt, false)
	m.applyResultTransition(local, Result{AuthID: local.ID, Model: "model", ObservedAt: at,
		Error: &Error{HTTPStatus: http.StatusForbidden}}, "model", at, false)
	resetAt := at.Add(time.Minute)
	persisted := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive, QuotaResetAt: resetAt,
		ModelStates: map[string]*ModelState{"model": {Status: StatusActive, QuotaResetAt: resetAt}},
	}
	if !m.carryLocalIndependentCooldowns(persisted, local, resetAt, false) {
		t.Fatal("quota reset discarded an independent 403")
	}
	state := persisted.ModelStates["model"]
	if state == nil || state.Quota.Exceeded || !state.NextRetryAfter.Equal(at.Add(30*time.Minute)) || !state.QuotaResetAt.Equal(resetAt) {
		t.Fatalf("carried 403 resurrected a reset quota or changed the independent deadline: %+v", state)
	}
	view := sdkSchedulingAuth(persisted, resetAt, false)
	if view.ModelStates["model"].Quota.Exceeded {
		t.Fatal("SDK snapshot resurrected a reset quota")
	}
}

func TestCarryLocalForbiddenKeepsAuthoritativeQuotaDeadline(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	local := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
	quota := quotaResult(local.ID, "model")
	oldDelay := 2 * time.Hour
	quota.ObservedAt, quota.RetryAfter = at, &oldDelay
	m.applyResultTransition(local, quota, "model", at, false)
	forbiddenAt := at.Add(2 * time.Minute)
	m.applyResultTransition(local, Result{AuthID: local.ID, Model: "model", ObservedAt: forbiddenAt,
		Error: &Error{HTTPStatus: http.StatusForbidden}}, "model", forbiddenAt, false)
	originalRecords := sdk.CloneCredentialCooldowns(local.CredentialCooldowns)

	// The current shared quota is newer than the local quota, but its expiry
	// is shorter. The later 403 must not make the old local quota authoritative.
	persisted := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive}
	sharedDelay := 45 * time.Minute
	quota.ObservedAt, quota.RetryAfter = at.Add(time.Minute), &sharedDelay
	m.applyResultTransition(persisted, quota, "model", quota.ObservedAt, false)
	sharedQuota := persisted.ModelStates["model"].Quota
	if !m.carryLocalIndependentCooldowns(persisted, local, forbiddenAt, false) {
		t.Fatal("independent 403 was not carried")
	}
	state := persisted.ModelStates["model"]
	if state.Quota != sharedQuota || !state.NextRetryAfter.Equal(sharedQuota.NextRecoverAt) ||
		state.LastError == nil || state.LastError.HTTPStatus != http.StatusForbidden {
		t.Fatalf("carrying a 403 overwrote the authoritative quota deadline: %+v", state)
	}
	if !sdk.EqualCredentialCooldowns(originalRecords, local.CredentialCooldowns) {
		t.Fatal("transferring the cooldown modified the local source snapshot")
	}
}

func TestCarryLocalForbiddenRespectsDisabledCooling(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	for _, force := range []bool{false, true} {
		local := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
		failure := &Error{HTTPStatus: http.StatusForbidden}
		if force {
			failure.Code = ErrorCodeForceCooldown
		}
		m.applyResultTransition(local, Result{AuthID: local.ID, Model: "model", ObservedAt: at, Error: failure}, "model", at, false)
		persisted := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive}
		if got := m.carryLocalIndependentCooldowns(persisted, local, at.Add(time.Minute), true); got != force {
			t.Fatalf("carry with cooling disabled = %v, force = %v", got, force)
		}
	}
}

func TestSessionRebindOverridesUseExactModelNames(t *testing.T) {
	s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{RebindOn: "any", RebindOnModels: []string{"gpt-*", " GPT-5 "}})
	t.Cleanup(s.Stop)
	for _, tc := range []struct{ model, mode string }{
		{"gpt-4", "any"},
		{"gpt-5", "never"},
		{"GPT-5(high)", "never"},
	} {
		if got := s.rebindMode(tc.model); got != tc.mode {
			t.Fatalf("rebindMode(%q) = %q, want %q", tc.model, got, tc.mode)
		}
	}
}

func TestCarryLocalCloudflareKeepsBackoff(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	local := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
	for i := range 2 {
		observedAt := at.Add(time.Duration(i) * time.Second)
		m.applyResultTransition(local, Result{AuthID: local.ID, Model: "model", ObservedAt: observedAt,
			Error: &Error{HTTPStatus: http.StatusForbidden, Message: "cloudflare challenge"}}, "model", observedAt, false)
	}
	original := local.ModelStates["model"].Clone()
	if original.Quota.BackoffLevel < 2 {
		t.Fatalf("fixture did not accumulate Cloudflare backoff: %+v", original.Quota)
	}
	persisted := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive}
	now := at.Add(2 * time.Second)
	if !m.carryLocalIndependentCooldowns(persisted, local, now, false) {
		t.Fatal("active local Cloudflare cooldown was not carried")
	}
	state := persisted.ModelStates["model"]
	if state == nil || state.Quota != original.Quota || !state.NextRetryAfter.Equal(original.NextRetryAfter) || !state.UpdatedAt.Equal(original.UpdatedAt) {
		t.Fatalf("carry changed Cloudflare backoff or deadline: %+v, want %+v", state, original)
	}

	// Account quota wrapping and restoration must keep the transferred SDK layers.
	quota := quotaResult(local.ID, "sibling")
	delay := time.Hour
	quota.CredentialScope, quota.ObservedAt, quota.RetryAfter = true, now, &delay
	m.applyResultTransition(persisted, quota, "sibling", now, false)
	view := sdkSchedulingAuth(persisted, now, false)
	if !sdk.ReleaseCredentialQuota(view, now) {
		t.Fatal("account quota was not released")
	}
	copySDKAvailability(persisted, view, now, false)
	state = persisted.ModelStates["model"]
	if state.Quota != original.Quota || !state.NextRetryAfter.Equal(original.NextRetryAfter) {
		t.Fatalf("account quota restoration changed the carried Cloudflare cooldown: %+v", state)
	}
}
