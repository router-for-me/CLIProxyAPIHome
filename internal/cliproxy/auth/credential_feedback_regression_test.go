package auth

import (
	"errors"
	"net/http"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestLegacySessionParent(t *testing.T) {
	for _, header := range []string{"Session-Id", "Session_id", "Thread-Id", "Thread_id", "X-Conversation-Id", "X-Thread-Id"} {
		t.Run(header, func(t *testing.T) {
			ctx := t.Context()
			s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &FillFirstSelector{}})
			defer s.Stop()
			a := &Auth{ID: "a", Provider: "codex", Status: StatusActive}
			b := &Auth{ID: "b", Provider: "codex", Status: StatusActive}
			parent := Options{Headers: http.Header{header: {"parent"}}}
			if got, err := s.Pick(ctx, "codex", "m", parent, []*Auth{b}); err != nil || got != b {
				t.Fatalf("bind parent: %v %v", got, err)
			}
			child := Options{Headers: http.Header{header: {"child"}, "X-Parent-Session-Id": {"parent"}}}
			if got, err := s.Pick(ctx, "codex", "m", child, []*Auth{a, b}); err != nil || got != b {
				t.Fatalf("parent inheritance: %v %v", got, err)
			}
		})
	}
}

func TestLegacySessionParentPrecedence(t *testing.T) {
	for _, tc := range []struct{ header, parentHeader, prefix string }{
		{"Session-Id", "X-Codex-Parent-Thread-Id", "codex:"},
		{"Session_id", "X-Codex-Parent-Thread-Id", "codex:"},
		{"Thread-Id", "X-Codex-Parent-Thread-Id", "codex:"},
		{"Thread_id", "X-Codex-Parent-Thread-Id", "codex:"},
		{"X-Conversation-Id", "X-Parent-Conversation-Id", "conv:"},
		{"X-Thread-Id", "X-Parent-Thread-Id", "thread:"},
	} {
		t.Run(tc.header, func(t *testing.T) {
			headers := http.Header{tc.header: {"child"}, "X-Parent-Session-Id": {"slot:canonical-parent"}}
			_, parent := extractSessionIDs(headers, nil, nil)
			if parent != "slot:canonical-parent" {
				t.Fatalf("canonical forwarded parent = %q", parent)
			}
			headers[tc.parentHeader] = []string{"explicit"}
			_, parent = extractSessionIDs(headers, nil, nil)
			if parent != tc.prefix+"explicit" {
				t.Fatalf("explicit parent replaced by generic header: %q", parent)
			}
		})
	}
}

func TestAccountTransitionPersistenceFailureIsReturned(t *testing.T) {
	a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, RuntimeProjection: true}
	storeErr := errors.New("credential database unavailable")
	store := &fakeMutatorStore{persisted: a.Clone(), mutateErr: storeErr}
	m := NewManager(store, nil, nil)
	t.Cleanup(m.Shutdown)
	registerDispatchTestModel(t, a.ID, a.Provider, "model")
	if _, errRegister := m.Register(WithSkipPersist(t.Context()), a); errRegister != nil {
		t.Fatal(errRegister)
	}
	savesBefore := store.saveCount()
	at := time.Now().Add(-time.Minute)
	if errMark := m.MarkResult(t.Context(), Result{AuthID: a.ID, Model: "model", ObservedAt: at, Error: &Error{HTTPStatus: http.StatusForbidden}}); errMark != nil {
		t.Fatal(errMark)
	}
	quota := quotaResult(a.ID, "model")
	quota.CredentialScope, quota.ObservedAt = true, at.Add(time.Second)
	errMark := m.MarkResult(t.Context(), quota)
	if !errors.Is(errMark, storeErr) {
		t.Fatalf("MarkResult error = %v, want database failure", errMark)
	}
	current, _ := m.GetByID(a.ID)
	state := current.ModelStates["model"]
	if state == nil || state.LastError.HTTPStatus != http.StatusForbidden || current.Quota.Exceeded || store.saveCount() != savesBefore {
		t.Fatal("failed shared transition was replaced with a local or background save")
	}
}

func TestCarryLocalForbiddenCooldownsRespectsSharedState(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	now := at.Add(time.Minute)
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	local := &Auth{ID: "local-forbidden", Provider: "codex", Status: StatusActive, CredentialIdentityVersion: 1}
	m.applyResultTransition(local, Result{AuthID: local.ID, Model: "model", ObservedAt: at,
		Error: &Error{HTTPStatus: http.StatusForbidden}}, "model", at, false)
	for _, tc := range []struct {
		name    string
		prepare func(*Auth)
		carry   bool
	}{
		{"missing model", func(*Auth) {}, true},
		{"newer success", func(a *Auth) {
			m.applyResultTransition(a, Result{AuthID: a.ID, Model: "model", Success: true, ObservedAt: at.Add(time.Second)}, "model", now, false)
		}, false},
		{"newer failure", func(a *Auth) {
			m.applyResultTransition(a, Result{AuthID: a.ID, Model: "model", ObservedAt: at.Add(time.Second),
				Error: &Error{HTTPStatus: http.StatusNotFound}}, "model", now, false)
		}, false},
		{"older model quota", func(a *Auth) {
			q := quotaResult(a.ID, "model")
			delay := time.Hour
			q.ObservedAt, q.RetryAfter = at.Add(-time.Second), &delay
			m.applyResultTransition(a, q, "model", now, false)
		}, true},
		{"quota reset retains independent failure", func(a *Auth) {
			a.QuotaResetAt = now
			a.ModelStates = map[string]*ModelState{"model": {Status: StatusActive, QuotaResetAt: now}}
		}, true},
		{"changed identity", func(a *Auth) { a.CredentialIdentityVersion++ }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			persisted := &Auth{ID: local.ID, Provider: local.Provider, Status: StatusActive, CredentialIdentityVersion: 1}
			tc.prepare(persisted)
			before := persisted.Clone()
			if got := m.carryLocalIndependentCooldowns(persisted, local, now, false); got != tc.carry {
				t.Fatalf("carried local failure = %t, want %t", got, tc.carry)
			}
			if tc.carry {
				state := persisted.ModelStates["model"]
				if state == nil || state.LastError == nil || state.LastError.HTTPStatus != http.StatusForbidden ||
					!state.LastObservedAt.Equal(at) || !state.QuotaResetAt.Equal(before.QuotaResetAt) {
					t.Fatalf("incorrect independent state: %+v", state)
				}
				if prior := before.ModelStates["model"]; prior != nil && prior.Quota.Exceeded && !state.Quota.Exceeded {
					t.Fatal("carrying an independent failure dropped an existing quota")
				}
			}
		})
	}
}

func TestAdoptPersistedModelCaseVariantsPreservesNewerLocalState(t *testing.T) {
	for _, tc := range []struct {
		name       string
		newer      bool
		duplicate  bool
		diagnostic bool
	}{
		{name: "older failure"},
		{name: "newer failure", newer: true},
		{name: "multiple variants", newer: true, duplicate: true},
		{name: "later diagnostic only", diagnostic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now().UTC().Add(-time.Minute)
			m := NewManager(nil, nil, nil)
			t.Cleanup(m.Shutdown)
			a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, StateVersion: 1}
			failedAt := at.Add(time.Second)
			if tc.newer {
				failedAt = at.Add(3 * time.Second)
			}
			m.applyResultTransition(a, Result{Model: "metered", ObservedAt: failedAt,
				Error: &Error{HTTPStatus: http.StatusForbidden}}, "metered", failedAt, false)
			if tc.duplicate {
				older := a.ModelStates["metered"].Clone()
				older.UpdatedAt, older.LastObservedAt = at, at
				a.ModelStates["METERED"] = older
			}
			if tc.diagnostic {
				diagnosticAt := at.Add(4 * time.Second)
				m.applyResultTransition(a, Result{Model: "metered", ObservedAt: diagnosticAt,
					Error: &Error{HTTPStatus: 499}}, "metered", diagnosticAt, false)
			}
			if _, errRegister := m.Register(WithSkipPersist(t.Context()), a); errRegister != nil {
				t.Fatal(errRegister)
			}
			succeededAt := at.Add(2 * time.Second)
			persisted := &Auth{ID: a.ID, Provider: a.Provider, Status: StatusActive, StateVersion: 2,
				ModelStates: map[string]*ModelState{"Metered": {Status: StatusActive, UpdatedAt: succeededAt, LastObservedAt: succeededAt}},
			}
			adopted, current := m.adoptPersistedResultState(Result{AuthID: a.ID, Model: "metered", Success: true,
				ObservedAt: succeededAt}, "metered", persisted, at.Add(5*time.Second))
			if !current || adopted == nil || len(adopted.ModelStates) != 1 || adopted.ModelStates["Metered"] == nil {
				t.Fatalf("case variants were not consolidated: %+v", adopted)
			}
			if blocked, _, _ := isAuthBlockedForModel(adopted, "metered", at.Add(5*time.Second)); blocked != tc.newer {
				t.Fatalf("blocked = %t, want newer local failure = %t", blocked, tc.newer)
			}
			if tc.diagnostic && !adopted.ModelStates["Metered"].LastObservedAt.Equal(at.Add(4*time.Second)) {
				t.Fatal("consolidation discarded the newer diagnostic observation fence")
			}
		})
	}
}

func TestEqualSchedulingCooldownsPreservesRealChanges(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	quota := sdk.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Hour)}
	base := []sdk.CooldownStateRecord{{
		AuthID: "quota", Model: "model", Quota: quota, NextRetryAfter: quota.NextRecoverAt,
		LastError: &sdk.Error{HTTPStatus: http.StatusTooManyRequests, Message: "original response"},
		IndependentState: &sdk.ModelState{Status: sdk.StatusError, Quota: quota, StatusMessage: "original response",
			LastError: &sdk.Error{HTTPStatus: http.StatusTooManyRequests, Message: "original response"}},
	}}
	for _, tc := range []struct {
		name  string
		edit  func(*sdk.CooldownStateRecord)
		equal bool
	}{
		{"quota text", func(r *sdk.CooldownStateRecord) { r.LastError.Message = "updated response" }, true},
		{"shadow text", func(r *sdk.CooldownStateRecord) {
			r.IndependentState.StatusMessage = "updated response"
			r.IndependentState.LastError.Message = "updated response"
		}, true},
		{"deadline", func(r *sdk.CooldownStateRecord) { r.NextRetryAfter = r.NextRetryAfter.Add(time.Minute) }, false},
		{"force provenance", func(r *sdk.CooldownStateRecord) { r.QuotaForceCooldownUntil = now.Add(time.Minute) }, false},
		{"independent failure", func(r *sdk.CooldownStateRecord) { r.IndependentNonQuotaCooldownUntil = now.Add(time.Minute) }, false},
		{"classification", func(r *sdk.CooldownStateRecord) { r.LastError.Code = ErrorCodeForceCooldown }, false},
		{"status", func(r *sdk.CooldownStateRecord) { r.LastError.HTTPStatus = http.StatusForbidden }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := sdk.CloneCredentialCooldowns(base)
			tc.edit(&updated[0])
			before := sdk.CloneCredentialCooldowns(updated)
			if got := equalSchedulingCooldowns(base, updated); got != tc.equal {
				t.Fatalf("scheduling equality = %t, want %t", got, tc.equal)
			}
			if base[0].LastError.Message != "original response" || !sdk.EqualCredentialCooldowns(before, updated) {
				t.Fatal("comparison modified its inputs")
			}
		})
	}
}

func TestLegacyClient400DoesNotCool(t *testing.T) {
	ctx := t.Context()
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	a := &Auth{ID: t.Name(), Provider: "openai-compatible-review", Status: StatusActive}
	const model = "fixture"
	registerDispatchTestAuth(t, m, a, model)
	r := NewUsageResult(a.ID, a.Provider, model, 400, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Too many input tokens"}}`)
	r.AuthID = a.ID
	r.ObservedAt = time.Now().Add(-time.Second)
	if err := m.MarkResult(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dispatch(ctx, []string{a.Provider}, model, Options{}); err != nil {
		t.Fatalf("healthy credential unavailable after request-scoped 400: %v", err)
	}
}

func TestStaleSuccessDifferentCasingLeavesCooldown(t *testing.T) {
	ctx := t.Context()
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	const route, alias, model = "primary-alias", "secondary-alias", "metered"
	a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "fake"}, Metadata: map[string]any{
		homeConfigModelsMetadataKey: []map[string]any{{"id": route, "name": model}, {"id": alias, "name": "Metered"}},
	}}
	registerDispatchTestAuth(t, m, a, route, alias)
	if d, err := m.Dispatch(ctx, []string{a.Provider}, alias, Options{}); err != nil || d.UpstreamModel != "Metered" {
		t.Fatalf("case-variant route: %v %v", d, err)
	}
	at := time.Now().Add(-time.Minute)
	q := quotaResult(a.ID, model)
	delay := time.Hour
	q.ObservedAt, q.RetryAfter = at, &delay
	if err := m.MarkResult(ctx, q); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dispatch(ctx, []string{a.Provider}, route, Options{}); err == nil {
		t.Fatal("quota cooldown missing")
	}
	if err := m.MarkResult(ctx, Result{AuthID: a.ID, Model: "Metered", Success: true, ObservedAt: at.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dispatch(ctx, []string{a.Provider}, route, Options{}); err == nil {
		t.Fatal("stale success cleared model quota cooldown")
	}
}

func TestExpiredCooldownDoesNotBreakBindingOnRetryExclusion(t *testing.T) {
	ctx := t.Context()
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
	const model = "m"
	registerDispatchTestAuth(t, m, a, model)
	at := time.Now().Add(-time.Second)
	r := Result{AuthID: a.ID, Model: model, ObservedAt: at, Error: &Error{HTTPStatus: 403, Message: "forbidden"}}
	if err := m.MarkResult(ctx, r); err != nil {
		t.Fatal(err)
	}
	current, _ := m.GetByID(a.ID)
	future := at.Add(time.Hour)
	if blocked, _, _ := isAuthBlockedForModel(current, model, future); blocked {
		t.Fatal("expected expired state to be available")
	}
	if sessionAffinityQuotaBlocked(current, model, future) {
		t.Fatal("expired 403 still makes Home treat a temporarily excluded credential as permanently rebindable")
	}
}

func TestExpiredCooldownRetryDoesNotMoveBinding(t *testing.T) {
	ctx := t.Context()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &FillFirstSelector{}, RebindOn: "quota"})
	defer selector.Stop()
	m := NewManager(nil, selector, nil)
	t.Cleanup(m.Shutdown)
	a := &Auth{ID: "retry-a", Provider: "codex", Status: StatusActive, Metadata: map[string]any{"request_retry": 0}}
	b := &Auth{ID: "retry-b", Provider: "codex", Status: StatusActive, Metadata: map[string]any{"request_retry": 1}}
	const model = "m"
	registerDispatchTestAuth(t, m, a, model)
	registerDispatchTestAuth(t, m, b, model)
	opts := Options{Headers: http.Header{"X-Session-Id": {"bound"}}}
	if d, err := m.Dispatch(ctx, []string{"codex"}, model, opts); err != nil || d.Auth.ID != a.ID {
		t.Fatalf("initial dispatch: %v %v", d, err)
	}
	clock := time.Now().Add(-time.Hour)
	prior, _ := m.GetByID(a.ID)
	m.applyResultTransition(prior, Result{AuthID: a.ID, Model: model, ObservedAt: clock, Error: &Error{HTTPStatus: 403, Message: "forbidden"}}, model, clock, false)
	if _, err := m.Update(ctx, prior); err != nil {
		t.Fatal(err)
	}
	opts.Metadata = map[string]any{RequestRetryRoundMetadataKey: 1}
	if d, err := m.Dispatch(ctx, []string{"codex"}, model, opts); err != nil || d.Auth.ID != b.ID {
		t.Fatalf("retry dispatch: %v %v", d, err)
	}
	opts.Metadata = nil
	if d, err := m.Dispatch(ctx, []string{"codex"}, model, opts); err != nil || d.Auth.ID != a.ID {
		t.Fatalf("new turn selected fallback after temporary retry exclusion: %v %v", d, err)
	}
}
