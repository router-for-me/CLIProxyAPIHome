package auth

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestSDKCooldownRecordsRebaseOnlyMatchingModelEnvelope(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
	m.applyResultTransition(a, Result{Model: "model", ObservedAt: at,
		Error: &Error{HTTPStatus: http.StatusForbidden, Code: ErrorCodeForceCooldown}}, "model", at, false)
	quota := quotaResult(a.ID, "model")
	delay := 45 * time.Minute
	quota.ObservedAt, quota.RetryAfter, quota.CredentialScope = at.Add(time.Second), &delay, true
	m.applyResultTransition(a, quota, "model", quota.ObservedAt, false)
	original := sdk.CloneCredentialCooldowns(a.CredentialCooldowns)
	for _, changed := range []bool{false, true} {
		candidate := a.Clone()
		if changed {
			candidate.ModelStates["model"].UpdatedAt = at.Add(2 * time.Second)
			candidate.ModelStates["model"].LastError = &Error{HTTPStatus: http.StatusInternalServerError}
		}
		found := false
		for _, record := range sdkCooldownRecords(candidate) {
			if record.Model != "model" {
				continue
			}
			found = true
			want := at
			if changed {
				want = quota.ObservedAt
			}
			if !record.UpdatedAt.Equal(want) || record.IndependentState == nil || record.IndependentState.LastError == nil ||
				record.IndependentState.LastError.HTTPStatus != http.StatusForbidden {
				t.Fatalf("SDK envelope changed the wrong timestamp or lost the independent force: %+v; changed public fields=%t", record, changed)
			}
		}
		if !found {
			t.Fatal("model envelope is missing")
		}
		if !reflect.DeepEqual(candidate.CredentialCooldowns, original) {
			t.Fatal("SDK projection mutated the stored cooldown records")
		}
	}
}

func TestAccountQuotaCopyPreservesModelObservationTime(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
	m.applyResultTransition(a, Result{Model: "free", ObservedAt: at,
		Error: &Error{HTTPStatus: http.StatusForbidden}}, "free", at, false)
	original := a.ModelStates["free"].Clone()
	if !original.UpdatedAt.Equal(at) {
		t.Fatal("model failure did not advance its own execution timestamp")
	}
	quota := quotaResult(a.ID, "metered")
	delay := 2 * time.Minute
	quota.ObservedAt, quota.RetryAfter, quota.CredentialScope = at.Add(time.Second), &delay, true
	m.applyResultTransition(a, quota, "metered", quota.ObservedAt, false)
	if reporter := a.ModelStates["metered"]; reporter == nil || !reporter.UpdatedAt.IsZero() || !reporter.LastObservedAt.IsZero() {
		t.Fatalf("account reporter acquired a model observation: %+v", reporter)
	}
	state := a.ModelStates["free"]
	if !state.UpdatedAt.Equal(at) || !state.LastObservedAt.Equal(at) {
		t.Fatalf("account quota changed the model observation time: updated=%v observed=%v", state.UpdatedAt, state.LastObservedAt)
	}
	resetAt := at.Add(2 * time.Second)
	view := sdkSchedulingAuth(a, resetAt, false)
	if !sdk.ReleaseCredentialQuota(view, resetAt) {
		t.Fatal("fixture has no account quota to release")
	}
	copySDKAvailability(a, view, resetAt, false)
	state = a.ModelStates["free"]
	if !state.UpdatedAt.Equal(at) || !state.LastObservedAt.Equal(at) || !state.NextRetryAfter.Equal(original.NextRetryAfter) {
		t.Fatalf("account release changed the independent model time or deadline: %+v", state)
	}
	succeededAt := at.Add(3 * time.Second)
	m.applyResultTransition(a, Result{Model: "free", ObservedAt: succeededAt, Success: true}, "free", succeededAt, false)
	state = a.ModelStates["free"]
	if !state.UpdatedAt.Equal(succeededAt) || !state.LastObservedAt.Equal(succeededAt) || state.Unavailable {
		t.Fatalf("new model success did not advance its own observation: %+v", state)
	}
	legacyAt := at.Add(4 * time.Second)
	m.applyResultTransition(a, Result{Model: "free", Error: &Error{HTTPStatus: http.StatusForbidden}}, "free", legacyAt, false)
	state = a.ModelStates["free"]
	if !state.UpdatedAt.Equal(legacyAt) || !state.LastObservedAt.Equal(succeededAt) || !state.Unavailable {
		t.Fatalf("legacy model feedback lost its execution timestamp or changed the observation fence: %+v", state)
	}
}
