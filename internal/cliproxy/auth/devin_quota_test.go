package auth

import (
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

func TestDevinQuotaProbePreservesIndependentMeteredModelQuota(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	const model = "metered"
	a := &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive}
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	long, short := 4*time.Hour, time.Hour
	own := Result{AuthID: a.ID, Provider: a.Provider, Model: model, ObservedAt: at, RetryAfter: &long, Error: &Error{HTTPStatus: 429, Message: "model rate limit"}}
	account := Result{AuthID: a.ID, Provider: a.Provider, Model: model, ObservedAt: at.Add(time.Second), CredentialScope: true, RetryAfter: &short, Error: &Error{HTTPStatus: 429, Message: "weekly usage quota exhausted"}}
	m.applyResultTransition(a, own, model, at, false)
	m.applyResultTransition(a, account, model, account.ObservedAt, false)
	now := at.Add(time.Minute)
	if !rescopeDevinQuota(a, now) || !RecoverDevinQuota(a, now, now, 65, 83) {
		t.Fatal("expected rescope and recovery")
	}
	if b, _, until := isAuthBlockedForModel(a, model, now); !b || !until.Equal(at.Add(long)) {
		t.Fatalf("after probe: blocked=%v until=%v, want independent quota until %v", b, until, at.Add(long))
	}
	if b, _, _ := isAuthBlockedForModel(a, "free", now); b {
		t.Fatal("model quota blocked a sibling")
	}
}

func TestDevinModelPolicyUnwrapsOnlyPropagatedCooldowns(t *testing.T) {
	ctx := t.Context()
	key := &Auth{ID: t.Name(), Index: t.Name(), Provider: "devin", Status: StatusActive}
	store := &fakeMutatorStore{persisted: key.Clone()}
	m := NewManager(store, nil, nil)
	t.Cleanup(m.Shutdown)
	const metered, guard, free = "metered", "guarded", "free"
	registerDispatchTestAuth(t, m, key, metered, guard, free)
	at := time.Now().UTC().Add(-time.Minute)
	delay := 6 * time.Hour
	for _, r := range []Result{
		{Model: guard, ObservedAt: at, Error: &Error{HTTPStatus: 403, Code: ErrorCodeForceCooldown, Message: "forbidden"}},
		{Model: metered, ObservedAt: at.Add(time.Second), CredentialScope: true, RetryAfter: &delay, Error: &Error{HTTPStatus: 429, Message: "daily usage quota exhausted"}},
	} {
		r.AuthID = key.ID
		if err := m.MarkResult(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Dispatch(ctx, []string{key.Provider}, free, Options{}); err == nil {
		t.Fatal("sibling was not blocked by account quota")
	}
	m.SetConfig(&config.Config{CredentialRules: sdk.CredentialResultPolicy{DevinModelLevelCooling: true}})
	if _, err := m.Dispatch(ctx, []string{key.Provider}, free, Options{}); err != nil {
		t.Fatalf("sibling still blocked after switch: %v", err)
	}
	if err := m.ClearDisabledCooldownStates(ctx); err != nil {
		t.Fatal(err)
	}
	saved := store.persistedSnapshot()
	now := time.Now().UTC()
	for model, want := range map[string]time.Time{metered: at.Add(time.Second + delay), guard: at.Add(30 * time.Minute), free: {}} {
		blocked, _, until := isAuthBlockedForModel(saved, model, now)
		if blocked != !want.IsZero() || !until.Equal(want) {
			t.Errorf("%s blocked=%v until %v, want %v", model, blocked, until, want)
		}
	}
	if !DevinQuotaRevalidationDue(saved, now.Add(-time.Hour), now) || DevinQuotaRevalidationDue(saved, now.Add(-time.Minute), now) {
		t.Fatal("incorrect revalidation cadence")
	}
	if RecoverDevinQuota(saved, at, now, 65, 83) {
		t.Fatal("stale probe released quota")
	}
	if !RecoverDevinQuota(saved, now, now, 65, 83) {
		t.Fatal("fresh observation did not release daily quota")
	}
	if blocked, _, _ := isAuthBlockedForModel(saved, metered, now); blocked {
		t.Fatal("metered model not restored")
	}
	if blocked, _, until := isAuthBlockedForModel(saved, guard, now); !blocked || !until.Equal(at.Add(30*time.Minute)) {
		t.Fatal("probe cleared independent 403")
	}
	if DevinQuotaRevalidationDue(saved, time.Time{}, now) {
		t.Fatal("healthy quota scheduled for revalidation")
	}
}
