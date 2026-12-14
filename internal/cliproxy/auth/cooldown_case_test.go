package auth

import (
	"testing"
	"time"
)

func TestClearQuotaCooldownResolvesCaseVariantAlias(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		name := "model quota"
		if wrapped {
			name = "account-wrapped model quota"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, RuntimeProjection: true,
				Attributes: map[string]string{"api_key": "fixture-key"},
				Metadata: map[string]any{homeConfigModelsMetadataKey: []map[string]any{
					{"id": "route-one", "name": "gpt-5"},
					{"id": "route-two", "name": "GPT-5"},
					{"id": "other", "name": "other"},
				}},
			}
			store := &fakeMutatorStore{persisted: a.Clone()}
			m := NewManager(store, nil, nil)
			t.Cleanup(m.Shutdown)
			registerDispatchTestModel(t, a.ID, a.Provider, "route-one", "route-two", "other")
			if _, errRegister := m.Register(WithSkipPersist(ctx), a); errRegister != nil {
				t.Fatal(errRegister)
			}
			at := time.Now().UTC().Add(-time.Minute)
			quota := quotaResult(a.ID, "GPT-5")
			delay := 2 * time.Hour
			quota.ObservedAt, quota.RetryAfter = at, &delay
			if errMark := m.MarkResult(ctx, quota); errMark != nil {
				t.Fatal(errMark)
			}
			if _, errDispatch := m.Dispatch(ctx, []string{a.Provider}, "route-one", Options{}); errDispatch == nil {
				t.Fatal("case-equivalent route did not inherit the model quota")
			}
			if wrapped {
				quota.Model, quota.CredentialScope, quota.ObservedAt = "other", true, at.Add(time.Second)
				if errMark := m.MarkResult(ctx, quota); errMark != nil {
					t.Fatal(errMark)
				}
			}
			before := store.persistedSnapshot()
			reset, errClear := m.ClearQuotaCooldown(ctx, a.ID, "route-one")
			if errClear != nil {
				t.Fatal(errClear)
			}
			if !reset.Cleared || reset.Model != "gpt-5" || len(reset.ClearedModels) != 1 || reset.ClearedModels[0] != "GPT-5" {
				t.Fatalf("case-variant alias reset = %+v, want the stored GPT-5 key cleared", reset)
			}
			// A differently cased, delayed report must hit the same reset fence.
			delayedQuota := quotaResult(a.ID, "gpt-5")
			delayedQuota.ObservedAt, delayedQuota.RetryAfter = at, &delay
			if errMark := m.MarkResult(ctx, delayedQuota); errMark != nil {
				t.Fatal(errMark)
			}
			saved := store.persistedSnapshot()
			state := saved.ModelStates["GPT-5"]
			if state == nil || state.QuotaResetAt.IsZero() {
				t.Fatalf("stored model reset fence is missing: %+v", state)
			}
			if wrapped {
				if !saved.Quota.Exceeded || saved.Quota.Reason != "credential_quota" || !saved.Quota.NextRecoverAt.Equal(before.Quota.NextRecoverAt) {
					t.Fatal("named model reset cleared or changed the account quota")
				}
				found := false
				for _, record := range saved.CredentialCooldowns {
					if record.Model == "GPT-5" {
						found = true
						if record.IndependentState != nil && record.IndependentState.Quota.Exceeded {
							t.Fatal("named model reset left the wrapped quota active")
						}
					}
				}
				if !found {
					t.Fatal("named model reset removed the account wrapper record")
				}
				if _, errDispatch := m.Dispatch(ctx, []string{a.Provider}, "route-one", Options{}); errDispatch == nil {
					t.Fatal("model reset bypassed the active account quota")
				}
				if all, errClearAll := m.ClearQuotaCooldown(ctx, a.ID, ""); errClearAll != nil || !all.Cleared {
					t.Fatalf("account reset = %+v, error = %v", all, errClearAll)
				}
			} else if state.Unavailable || state.Quota.Exceeded || !state.NextRetryAfter.IsZero() {
				t.Fatalf("named model reset left the quota active: %+v", state)
			}
			for route, upstream := range map[string]string{"route-one": "gpt-5", "route-two": "GPT-5"} {
				decision, errDispatch := m.Dispatch(ctx, []string{a.Provider}, route, Options{})
				if errDispatch != nil {
					t.Fatalf("route %q remains blocked after reset: %v", route, errDispatch)
				}
				if decision.UpstreamModel != upstream {
					t.Fatalf("route %q changed its public mapping: got %q, want %q", route, decision.UpstreamModel, upstream)
				}
			}
		})
	}
}
