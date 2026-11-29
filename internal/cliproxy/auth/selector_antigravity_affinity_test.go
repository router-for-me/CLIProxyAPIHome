package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func boolPtr(v bool) *bool {
	return &v
}

func TestSessionAffinityAntigravityCrossModelStaysOnSameAuth(t *testing.T) {
	for _, strategy := range []string{"fill-first", "round-robin", "weighted-round-robin"} {
		for _, subagentEnabled := range []bool{true, false} {
			name := strategy + "/subagent-enabled"
			if !subagentEnabled {
				name = strategy + "/subagent-disabled"
			}
			t.Run(name, func(t *testing.T) {
				store := NewSessionCache(time.Hour)
				t.Cleanup(store.Stop)

				var fallback Selector = &FillFirstSelector{}
				switch strategy {
				case "round-robin":
					fallback = &RoundRobinSelector{}
				case "weighted-round-robin":
					fallback = &WeightedRoundRobinSelector{}
				}
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Store:            store,
					Fallback:         fallback,
					TTL:              time.Hour,
					SubagentAffinity: boolPtr(subagentEnabled),
				})

				authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
				authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
				authClaude := &Auth{ID: "claude-1", Provider: "claude", Status: StatusActive}

				opts := Options{Headers: http.Header{"X-Session-ID": {"agy:orch-session-1"}}}
				// Bind turn 1 specifically to ag-b (non-first candidate so a cache miss on
				// fill-first / round-robin / weighted cold pick would choose ag-a or claude-1).
				picked1, err1 := selector.Pick(t.Context(), "antigravity", "gemini-4-carbon-high", opts, []*Auth{authB})
				if err1 != nil || picked1 == nil || picked1.ID != authB.ID {
					t.Fatalf("turn 1 pick = (%v, %v), want %q", picked1, err1, authB.ID)
				}

				// Turn 2 switches to gemini-4-hydrogen-high; must stay pinned to ag-b.
				picked2, err2 := selector.Pick(t.Context(), "antigravity", "gemini-4-hydrogen-high", opts, []*Auth{authA, authB})
				if err2 != nil || picked2 == nil || picked2.ID != authB.ID {
					t.Fatalf("turn 2 pick(gemini-4-hydrogen-high) = (%v, %v), want %q", picked2, err2, authB.ID)
				}

				// Verify the new (session, model) binding was persisted cleanly.
				primary, _ := extractSessionIDs(opts.Headers, nil, nil)
				persisted, errLoad := store.LoadSessionBinding(t.Context(), sessionBindingKey("antigravity", primary, "gemini-4-hydrogen-high"))
				if errLoad != nil || persisted.AuthID != authB.ID {
					t.Fatalf("persisted hydrogen binding = (%+v, %v), want %q", persisted, errLoad, authB.ID)
				}

				// Turn 3 switches to mixed candidate pool containing antigravity and claude.
				mixedAuths := []*Auth{authClaude, authA, authB}
				picked3, err3 := selector.Pick(t.Context(), "mixed", "claude-sonnet-5-5-high", opts, mixedAuths)
				if err3 != nil || picked3 == nil || picked3.ID != authB.ID {
					t.Fatalf("turn 3 pick(mixed claude-sonnet-5-5-high) = (%v, %v), want %q", picked3, err3, authB.ID)
				}

				// Selection tracking must have recorded antigravity even when SubagentAffinity=false.
				latest, errLatest := store.LoadLatestSessionBinding(t.Context(), sessionBindingKey("", primary, ""), []string{"antigravity"})
				if errLatest != nil || latest.AuthID != authB.ID {
					t.Fatalf("LoadLatestSessionBinding() = (%+v, %v), want %q", latest, errLatest, authB.ID)
				}
			})
		}
	}
}

func TestSessionAffinityAntigravityCrossModelRebindPolicies(t *testing.T) {
	t.Run("rebindOn=never refuses failover on cross-model switch when bound auth is unavailable", func(t *testing.T) {
		store := NewSessionCache(time.Hour)
		t.Cleanup(store.Stop)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Store:    store,
			Fallback: &FillFirstSelector{},
			TTL:      time.Hour,
			RebindOn: "never",
		})

		authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
		authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
		opts := Options{Headers: http.Header{"X-Session-ID": {"agy:never-session"}}}

		picked1, err1 := selector.Pick(t.Context(), "antigravity", "gemini-4-carbon-high", opts, []*Auth{authA, authB})
		if err1 != nil || picked1 == nil || picked1.ID != authA.ID {
			t.Fatalf("turn 1 pick = (%v, %v), want %q", picked1, err1, authA.ID)
		}

		// Mark authA unavailable on the new model; rebindOn=never must refuse failover.
		blockedA := &Auth{
			ID:       "ag-a",
			Provider: "antigravity",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				"gemini-4-hydrogen-high": {
					Unavailable:    true,
					NextRetryAfter: time.Now().Add(time.Hour),
					LastError:      &Error{HTTPStatus: http.StatusTooManyRequests},
				},
			},
		}
		picked2, err2 := selector.Pick(t.Context(), "antigravity", "gemini-4-hydrogen-high", opts, []*Auth{blockedA, authB})
		if picked2 != nil || err2 == nil {
			t.Fatalf("turn 2 pick with rebindOn=never = (%v, %v), want (nil, session_auth_unavailable)", picked2, err2)
		}
		var authErr *Error
		if !errors.As(err2, &authErr) || authErr.Code != "session_auth_unavailable" {
			t.Fatalf("turn 2 err = %v, want code session_auth_unavailable", err2)
		}

		// Also refuse failover when all candidates are blocked.
		blockedB := &Auth{
			ID:       "ag-b",
			Provider: "antigravity",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				"gemini-4-hydrogen-high": {
					Unavailable:    true,
					NextRetryAfter: time.Now().Add(time.Hour),
					LastError:      &Error{HTTPStatus: http.StatusTooManyRequests},
				},
			},
		}
		picked3, err3 := selector.Pick(t.Context(), "antigravity", "gemini-4-hydrogen-high", opts, []*Auth{blockedA, blockedB})
		if picked3 != nil || err3 == nil {
			t.Fatalf("turn 3 all-blocked pick with rebindOn=never = (%v, %v), want (nil, session_auth_unavailable)", picked3, err3)
		}
		authErr = nil
		if !errors.As(err3, &authErr) || authErr.Code != "session_auth_unavailable" {
			t.Fatalf("turn 3 err = %v, want code session_auth_unavailable", err3)
		}
	})

	t.Run("rebindOn=quota preserves binding on transient error and rebinds on quota exhaustion", func(t *testing.T) {
		store := NewSessionCache(time.Hour)
		t.Cleanup(store.Stop)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Store:    store,
			Fallback: &FillFirstSelector{},
			TTL:      time.Hour,
			RebindOn: "quota",
		})

		authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
		authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
		opts := Options{Headers: http.Header{"X-Session-ID": {"agy:quota-session"}}}

		picked1, err1 := selector.Pick(t.Context(), "antigravity", "gemini-4-carbon-high", opts, []*Auth{authA, authB})
		if err1 != nil || picked1 == nil || picked1.ID != authA.ID {
			t.Fatalf("turn 1 pick = (%v, %v), want %q", picked1, err1, authA.ID)
		}

		// Transient 500 on gemini-4-hydrogen-high: fail over to authB for this request,
		// but preserve authA as the session binding without committing authB.
		transientA := &Auth{
			ID:       "ag-a",
			Provider: "antigravity",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				"gemini-4-hydrogen-high": {
					Unavailable:    true,
					NextRetryAfter: time.Now().Add(time.Hour),
					LastError:      &Error{HTTPStatus: http.StatusInternalServerError},
				},
			},
		}
		picked2, err2 := selector.Pick(t.Context(), "antigravity", "gemini-4-hydrogen-high", opts, []*Auth{transientA, authB})
		if err2 != nil || picked2 == nil || picked2.ID != authB.ID {
			t.Fatalf("turn 2 transient failover pick = (%v, %v), want %q", picked2, err2, authB.ID)
		}

		primary, _ := extractSessionIDs(opts.Headers, nil, nil)
		// Latest antigravity binding must still be authA, and hydrogen key must not be bound to authB.
		latest, errLatest := store.LoadLatestSessionBinding(t.Context(), sessionBindingKey("", primary, ""), []string{"antigravity"})
		if errLatest != nil || latest.AuthID != authA.ID {
			t.Fatalf("latest after transient failover = (%+v, %v), want %q", latest, errLatest, authA.ID)
		}
		hydrogenBinding, errHydrogen := store.LoadSessionBinding(t.Context(), sessionBindingKey("antigravity", primary, "gemini-4-hydrogen-high"))
		if errHydrogen != nil || hydrogenBinding.AuthID != "" {
			t.Fatalf("transient failover unexpectedly persisted binding: (%+v, %v)", hydrogenBinding, errHydrogen)
		}

		// Once authA recovers, the session returns to authA on gemini-4-hydrogen-high.
		picked3, err3 := selector.Pick(t.Context(), "antigravity", "gemini-4-hydrogen-high", opts, []*Auth{authB, authA})
		if err3 != nil || picked3 == nil || picked3.ID != authA.ID {
			t.Fatalf("turn 3 recovered pick = (%v, %v), want %q", picked3, err3, authA.ID)
		}

		// Quota 429 on claude-sonnet-5-5-high: permanently rebinds to authB and updates latest.
		quotaA := &Auth{
			ID:       "ag-a",
			Provider: "antigravity",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				"claude-sonnet-5-5-high": {
					Unavailable:    true,
					NextRetryAfter: time.Now().Add(time.Hour),
					Quota:          QuotaState{Exceeded: true, NextRecoverAt: time.Now().Add(time.Hour)},
					LastError:      &Error{HTTPStatus: http.StatusTooManyRequests},
				},
			},
		}
		picked4, err4 := selector.Pick(t.Context(), "antigravity", "claude-sonnet-5-5-high", opts, []*Auth{quotaA, authB})
		if err4 != nil || picked4 == nil || picked4.ID != authB.ID {
			t.Fatalf("turn 4 quota failover pick = (%v, %v), want %q", picked4, err4, authB.ID)
		}
		latestAfterQuota, errAfterQuota := store.LoadLatestSessionBinding(t.Context(), sessionBindingKey("", primary, ""), []string{"antigravity"})
		if errAfterQuota != nil || latestAfterQuota.AuthID != authB.ID {
			t.Fatalf("latest after quota rebind = (%+v, %v), want %q", latestAfterQuota, errAfterQuota, authB.ID)
		}
	})

	t.Run("manager mixed dispatch with rebindOn=never honors cross-model antigravity binding when antigravity auth is filtered out", func(t *testing.T) {
		ctx := t.Context()
		store := NewSessionCache(time.Hour)
		t.Cleanup(store.Stop)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Store:    store,
			Fallback: &FillFirstSelector{},
			TTL:      time.Hour,
			RebindOn: "never",
		})
		manager := NewManager(nil, selector, nil)
		manager.SetConfig(&config.Config{})

		agA := &Auth{ID: "mgr-ag-a", Provider: "antigravity", Status: StatusActive}
		claude1 := &Auth{ID: "mgr-claude-1", Provider: "claude", Status: StatusActive}
		for _, candidate := range []*Auth{agA, claude1} {
			if _, errRegister := manager.Register(ctx, candidate); errRegister != nil {
				t.Fatal(errRegister)
			}
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(candidate.ID) })
		}
		registry.GetGlobalRegistry().RegisterClient(agA.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-4-carbon-high"},
			{ID: "claude-sonnet-5-5-high"},
		})
		registry.GetGlobalRegistry().RegisterClient(claude1.ID, "claude", []*registry.ModelInfo{
			{ID: "claude-sonnet-5-5-high"},
		})

		opts1 := Options{Headers: http.Header{"X-Session-ID": {"agy:mgr-never"}}, SessionAffinity: &SessionAffinitySelection{}}
		d1, err1 := manager.Dispatch(ctx, []string{"antigravity"}, "gemini-4-carbon-high", opts1)
		if err1 != nil || d1 == nil || d1.Auth.ID != agA.ID {
			t.Fatalf("dispatch 1 = (%+v, %v), want %q", d1, err1, agA.ID)
		}
		if opts1.SessionAffinity.Commit == nil {
			t.Fatal("dispatch 1 did not stage session affinity commit")
		}
		if swapped, errSwap := store.CompareAndSwapSessionBinding(ctx, *opts1.SessionAffinity.Commit); errSwap != nil || !swapped {
			t.Fatalf("commit 1 = (%t, %v)", swapped, errSwap)
		}
		opts1.SessionAffinity.Finish(true)

		// Put agA into cooldown for claude-sonnet-5-5-high so availableAuths only contains claude1.
		if errMark := manager.MarkResult(ctx, Result{
			AuthID:   agA.ID,
			Provider: "antigravity",
			Model:    "claude-sonnet-5-5-high",
			Error:    &Error{HTTPStatus: http.StatusTooManyRequests},
		}); errMark != nil {
			t.Fatal(errMark)
		}

		opts2 := Options{Headers: http.Header{"X-Session-ID": {"agy:mgr-never"}}, SessionAffinity: &SessionAffinitySelection{}}
		d2, err2 := manager.Dispatch(ctx, []string{"antigravity", "claude"}, "claude-sonnet-5-5-high", opts2)
		if d2 != nil || err2 == nil {
			t.Fatalf("dispatch 2 mixed failover = (%+v, %v), want session_auth_unavailable error", d2, err2)
		}
		var authErr *Error
		if !errors.As(err2, &authErr) || authErr.Code != "session_auth_unavailable" {
			t.Fatalf("dispatch 2 err = %v, want code session_auth_unavailable", err2)
		}
	})
}

func TestSessionAffinityAntigravitySubagentCrossModelInheritance(t *testing.T) {
	for _, inputMode := range []string{"headers", "cascade-payload"} {
		for _, subagentEnabled := range []bool{true, false} {
			name := inputMode + "/subagent-enabled"
			if !subagentEnabled {
				name = inputMode + "/subagent-disabled"
			}
			t.Run(name, func(t *testing.T) {
				store := NewSessionCache(time.Hour)
				t.Cleanup(store.Stop)
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Store:            store,
					Fallback:         &FillFirstSelector{},
					TTL:              time.Hour,
					SubagentAffinity: boolPtr(subagentEnabled),
				})

				authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
				authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}

				var parentOpts, childOpts Options
				if inputMode == "headers" {
					parentOpts = Options{Headers: http.Header{"X-Session-ID": {"session:c-root"}}}
					childOpts = Options{Headers: http.Header{
						"X-Session-ID":        {"session:c-child"},
						"X-Parent-Session-ID": {"session:c-root"},
					}}
				} else {
					parentOpts = Options{
						OriginalRequest: []byte(`{"requestType":"agent","request":{"labels":{"cascade_id":"c-root","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"root"}]}]}}`),
					}
					childOpts = Options{
						OriginalRequest: []byte(`{"requestType":"custom_agent","request":{"labels":{"cascade_id":"c-child","parent_cascade_id":"c-root","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"worker"}]}]}}`),
					}
				}

				// Bind parent on gemini-4-carbon-high to authB (non-first candidate).
				parentPicked, errParent := selector.Pick(t.Context(), "antigravity", "gemini-4-carbon-high", parentOpts, []*Auth{authB})
				if errParent != nil || parentPicked == nil || parentPicked.ID != authB.ID {
					t.Fatalf("parent pick = (%v, %v), want %q", parentPicked, errParent, authB.ID)
				}

				// custom_agent subagent switches to gemini-4-hydrogen-high.
				wantChild := authA.ID
				if subagentEnabled {
					wantChild = authB.ID
				}
				childPicked, errChild := selector.Pick(t.Context(), "antigravity", "gemini-4-hydrogen-high", childOpts, []*Auth{authA, authB})
				if errChild != nil || childPicked == nil || childPicked.ID != wantChild {
					t.Fatalf("subagent pick(gemini-4-hydrogen-high) = (%v, %v), want %q", childPicked, errChild, wantChild)
				}

				// Subsequent turn by the same subagent switching to claude-sonnet-5-5-high
				// must stay on its bound auth even without parent header.
				childFollowup := childOpts
				if inputMode == "headers" {
					childFollowup = Options{Headers: http.Header{"X-Session-ID": {"session:c-child"}}}
				}
				childPicked2, errChild2 := selector.Pick(t.Context(), "antigravity", "claude-sonnet-5-5-high", childFollowup, []*Auth{authA, authB})
				if errChild2 != nil || childPicked2 == nil || childPicked2.ID != wantChild {
					t.Fatalf("subagent followup pick(claude-sonnet-5-5-high) = (%v, %v), want %q", childPicked2, errChild2, wantChild)
				}
			})
		}
	}
}

func TestSessionAffinityAntigravityStoreFailurePropagates(t *testing.T) {
	cache := NewSessionCache(time.Hour)
	t.Cleanup(cache.Stop)
	failure := errors.New("shared antigravity lookup unavailable")
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Store: &guardianFailingStore{SessionAffinityStore: cache, failure: failure},
	})
	opts := Options{Headers: http.Header{"X-Session-ID": {"agy:store-fail"}}}
	picked, errPick := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", opts, []*Auth{{ID: "ag-a", Provider: "antigravity", Status: StatusActive}})
	if picked != nil || !errors.Is(errPick, failure) {
		t.Fatalf("lookup failure = (%v, %v), want error %v", picked, errPick, failure)
	}
}

type barrierSessionAffinityStore struct {
	SessionAffinityStore
	onSwap func(commit SessionAffinityCommit)
}

func (s *barrierSessionAffinityStore) CompareAndSwapSessionBinding(ctx context.Context, commit SessionAffinityCommit) (bool, error) {
	if s.onSwap != nil {
		s.onSwap(commit)
	}
	return s.SessionAffinityStore.CompareAndSwapSessionBinding(ctx, commit)
}

func TestSessionAffinityAntigravityParentSessionAndCascadeIDInheritance(t *testing.T) {
	store := NewSessionCache(time.Hour)
	t.Cleanup(store.Stop)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Store:            store,
		Fallback:         &FillFirstSelector{},
		TTL:              time.Hour,
		SubagentAffinity: boolPtr(true),
	})

	authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}

	// Parent carries both sessionId=S and labels.cascade_id=C (S != C).
	parentOpts := Options{
		OriginalRequest: []byte(`{"requestType":"agent","request":{"sessionId":"sess-S","labels":{"cascade_id":"casc-C","root_cascade_id":"casc-C"},"contents":[{"role":"user","parts":[{"text":"root"}]}]}}`),
	}
	pickedParent, errParent := selector.Pick(t.Context(), "antigravity", "gemini-pro-orchestrator", parentOpts, []*Auth{authB})
	if errParent != nil || pickedParent == nil || pickedParent.ID != authB.ID {
		t.Fatalf("parent pick = (%v, %v), want %q", pickedParent, errParent, authB.ID)
	}

	// Child subagent references parent via labels.parent_cascade_id=C on another model.
	childOpts := Options{
		OriginalRequest: []byte(`{"requestType":"custom_agent","request":{"sessionId":"sess-child","labels":{"cascade_id":"casc-child","parent_cascade_id":"casc-C","root_cascade_id":"casc-C"},"contents":[{"role":"user","parts":[{"text":"worker"}]}]}}`),
	}
	pickedChild, errChild := selector.Pick(t.Context(), "antigravity", "gemini-flash-worker-agy", childOpts, []*Auth{authA, authB})
	if errChild != nil || pickedChild == nil || pickedChild.ID != authB.ID {
		t.Fatalf("child subagent pick = (%v, %v), want %q", pickedChild, errChild, authB.ID)
	}
}

func TestSessionAffinityAntigravityConcurrentColdStartDifferentModelsConverge(t *testing.T) {
	cache := NewSessionCache(time.Hour)
	t.Cleanup(cache.Stop)

	var arrived atomic.Int32
	barrier := make(chan struct{})
	var firstAuths sync.Map
	store := &barrierSessionAffinityStore{
		SessionAffinityStore: cache,
		onSwap: func(commit SessionAffinityCommit) {
			if _, loaded := firstAuths.LoadOrStore(commit.Key, commit.AuthID); !loaded {
				if arrived.Add(1) == 2 {
					close(barrier)
				}
				<-barrier
			}
		},
	}

	authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}

	selectorA := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Store:    store,
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
	})
	selectorB := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Store:    store,
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
	})
	// Advance selectorB's cursor for model B so its cold pick selects authB while selectorA selects authA.
	_, _ = selectorB.fallback.Pick(t.Context(), "antigravity", "gemini-flash-worker-agy", Options{}, []*Auth{authA, authB})

	opts := Options{Headers: http.Header{"X-Session-ID": {"agy:cold-race"}}}
	results := make([]string, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		picked, errPick := selectorA.Pick(t.Context(), "antigravity", "gemini-pro-orchestrator", opts, []*Auth{authA, authB})
		errs[0] = errPick
		if picked != nil {
			results[0] = picked.ID
		}
	}()
	go func() {
		defer wg.Done()
		picked, errPick := selectorB.Pick(t.Context(), "antigravity", "gemini-flash-worker-agy", opts, []*Auth{authA, authB})
		errs[1] = errPick
		if picked != nil {
			results[1] = picked.ID
		}
	}()
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent picks failed: err0=%v err1=%v", errs[0], errs[1])
	}
	if results[0] == "" || results[0] != results[1] {
		t.Fatalf("concurrent cold-start models split accounts: model1=%q model2=%q", results[0], results[1])
	}
}

func TestManagerDispatchAntigravityNeverModeAllQuotaCooledReturnsSessionAuthUnavailable(t *testing.T) {
	ctx := t.Context()
	store := NewSessionCache(time.Hour)
	t.Cleanup(store.Stop)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Store:    store,
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
		RebindOn: "never",
	})
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&config.Config{})

	agA := &Auth{ID: "never-all-cooled-a", Provider: "antigravity", Status: StatusActive}
	agB := &Auth{ID: "never-all-cooled-b", Provider: "antigravity", Status: StatusActive}
	for _, candidate := range []*Auth{agA, agB} {
		if _, errRegister := manager.Register(ctx, candidate); errRegister != nil {
			t.Fatal(errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(candidate.ID, "antigravity", []*registry.ModelInfo{
			{ID: "gemini-pro-orchestrator"},
			{ID: "gemini-flash-worker-agy"},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(candidate.ID) })
	}

	boundOpts := Options{
		Headers:         http.Header{"X-Session-ID": {"agy:never-all-cooled"}},
		SessionAffinity: &SessionAffinitySelection{},
	}
	d1, err1 := manager.Dispatch(ctx, []string{"antigravity"}, "gemini-pro-orchestrator", boundOpts)
	if err1 != nil || d1 == nil || d1.Auth.ID != agA.ID {
		t.Fatalf("dispatch 1 = (%+v, %v), want %q", d1, err1, agA.ID)
	}
	if boundOpts.SessionAffinity.Commit == nil {
		t.Fatal("dispatch 1 did not stage session affinity commit")
	}
	if swapped, errSwap := store.CompareAndSwapSessionBinding(ctx, *boundOpts.SessionAffinity.Commit); errSwap != nil || !swapped {
		t.Fatalf("commit 1 = (%t, %v)", swapped, errSwap)
	}
	boundOpts.SessionAffinity.Finish(true)

	// Put ALL candidates into quota cooldown for the switched model (zero concurrency exclusions).
	for _, id := range []string{agA.ID, agB.ID} {
		if errMark := manager.MarkResult(ctx, Result{
			AuthID:   id,
			Provider: "antigravity",
			Model:    "gemini-flash-worker-agy",
			Error:    &Error{HTTPStatus: http.StatusTooManyRequests},
		}); errMark != nil {
			t.Fatal(errMark)
		}
	}

	// Bound session switching models under rebindOn=never must receive session_auth_unavailable.
	switchOpts := Options{
		Headers:         http.Header{"X-Session-ID": {"agy:never-all-cooled"}},
		SessionAffinity: &SessionAffinitySelection{},
	}
	d2, err2 := manager.Dispatch(ctx, []string{"antigravity"}, "gemini-flash-worker-agy", switchOpts)
	var authErr *Error
	if d2 != nil || !errors.As(err2, &authErr) || authErr.Code != "session_auth_unavailable" || authErr.BoundCredentialID() != agA.ID {
		t.Fatalf("bound dispatch on all-cooled switched model = (%+v, %v), want session_auth_unavailable for %q", d2, err2, agA.ID)
	}

	// An unbound session on the same all-cooled pool must still receive model_cooldown.
	unboundOpts := Options{
		Headers:         http.Header{"X-Session-ID": {"agy:unbound-all-cooled"}},
		SessionAffinity: &SessionAffinitySelection{},
	}
	d3, err3 := manager.Dispatch(ctx, []string{"antigravity"}, "gemini-flash-worker-agy", unboundOpts)
	var cooldown *modelCooldownError
	if d3 != nil || !errors.As(err3, &cooldown) || cooldown.ErrorCode() != "model_cooldown" {
		t.Fatalf("unbound dispatch on all-cooled pool = (%+v, %v), want model_cooldown", d3, err3)
	}
}

func TestSessionAffinityAntigravityConcurrentAliasCommitConflictConverges(t *testing.T) {
	cache := NewSessionCache(time.Hour)
	t.Cleanup(cache.Stop)

	authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}

	model1Committed := make(chan struct{})
	model2Preselected := make(chan struct{})
	var model2Swaps atomic.Int32
	model2Key := sessionBindingKey("antigravity", "session:sess-S", "gemini-flash-worker-agy")

	store := &barrierSessionAffinityStore{
		SessionAffinityStore: cache,
		onSwap: func(commit SessionAffinityCommit) {
			if commit.Key == model2Key && model2Swaps.Add(1) == 1 {
				// Model 2 pre-selected authB for S with alias C before Model 1 committed C -> authA.
				close(model2Preselected)
				<-model1Committed
			}
		},
	}

	selector1 := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Store:    store,
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
	})
	selector2 := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Store:    store,
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
	})
	// Advance selector2 so its cold pick selects authB while selector1 selects authA.
	_, _ = selector2.fallback.Pick(t.Context(), "antigravity", "gemini-flash-worker-agy", Options{}, []*Auth{authA, authB})

	opts1 := Options{Headers: http.Header{"X-Session-ID": {"session:casc-C"}}}
	opts2 := Options{
		Headers:  http.Header{"X-Session-ID": {"session:sess-S"}},
		Metadata: map[string]any{SessionAliasesMetadataKey: []string{"session:casc-C"}},
	}

	var (
		res1, res2 *Auth
		err1, err2 error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		res2, err2 = selector2.Pick(t.Context(), "antigravity", "gemini-flash-worker-agy", opts2, []*Auth{authA, authB})
	}()
	go func() {
		defer wg.Done()
		<-model2Preselected
		res1, err1 = selector1.Pick(t.Context(), "antigravity", "gemini-pro-orchestrator", opts1, []*Auth{authA, authB})
		close(model1Committed)
	}()
	wg.Wait()

	if err1 != nil || err2 != nil || res1 == nil || res2 == nil {
		t.Fatalf("picks failed: res1=(%v, %v) res2=(%v, %v)", res1, err1, res2, err2)
	}
	if res1.ID != authA.ID {
		t.Fatalf("model1 pick = %q, want %q", res1.ID, authA.ID)
	}
	if res2.ID != authA.ID {
		t.Fatalf("model2 pick = %q, want %q (must conflict on alias C and converge)", res2.ID, authA.ID)
	}
	if model2Swaps.Load() < 2 {
		t.Fatalf("expected model2 to conflict on alias C and retry, got %d swap attempts", model2Swaps.Load())
	}
}

func TestSessionAffinityAntigravityMixedPoolConcurrentColdStartNeverRebind(t *testing.T) {
	for _, subagentEnabled := range []bool{true, false} {
		name := "subagent-enabled"
		if !subagentEnabled {
			name = "subagent-disabled"
		}
		t.Run(name+"/converges_to_antigravity_A", func(t *testing.T) {
			cache := NewSessionCache(time.Hour)
			t.Cleanup(cache.Stop)

			// Use an ID for Claude that sorts before Antigravity under FillFirst so
			// cold start deterministically pre-selects Claude B.
			authA := &Auth{ID: "z-ag-a", Provider: "antigravity", Status: StatusActive}
			authB := &Auth{ID: "claude-b", Provider: "claude", Status: StatusActive}

			model1Committed := make(chan struct{})
			model2Preselected := make(chan struct{})
			var model2Swaps atomic.Int32
			model2Key := sessionBindingKey("mixed", "agy:mixed-cold-never", "claude-sonnet-5-5-high")

			store := &barrierSessionAffinityStore{
				SessionAffinityStore: cache,
				onSwap: func(commit SessionAffinityCommit) {
					if commit.Key == model2Key && model2Swaps.Add(1) == 1 {
						// Model 2 pre-selected Claude B before Model 1 committed Antigravity A.
						if commit.AuthID != authB.ID {
							t.Errorf("expected model2 cold pre-selection %q, got %q", authB.ID, commit.AuthID)
						}
						if !commit.EnforceSessionAuth {
							t.Error("expected EnforceSessionAuth=true when mixed pool contains Antigravity candidates")
						}
						close(model2Preselected)
						<-model1Committed
					}
				},
			}

			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Store:            store,
				Fallback:         &FillFirstSelector{},
				TTL:              time.Hour,
				RebindOn:         "never",
				SubagentAffinity: boolPtr(subagentEnabled),
			})
			opts := Options{Headers: http.Header{"X-Session-ID": {"agy:mixed-cold-never"}}}

			var (
				res1, res2 *Auth
				err1, err2 error
				wg         sync.WaitGroup
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				// Put Claude B first so FillFirst cold-start pre-selects Claude B.
				res2, err2 = selector.Pick(t.Context(), "mixed", "claude-sonnet-5-5-high", opts, []*Auth{authB, authA})
			}()
			go func() {
				defer wg.Done()
				<-model2Preselected
				res1, err1 = selector.Pick(t.Context(), "antigravity", "gemini-pro-orchestrator", opts, []*Auth{authA})
				close(model1Committed)
			}()
			wg.Wait()

			if err1 != nil || err2 != nil || res1 == nil || res2 == nil {
				t.Fatalf("mixed concurrent picks failed: res1=(%v, %v) res2=(%v, %v)", res1, err1, res2, err2)
			}
			if res1.ID != authA.ID || res2.ID != authA.ID {
				t.Fatalf("mixed pool split accounts under rebindOn=never: model1=%q model2=%q, want both %q", res1.ID, res2.ID, authA.ID)
			}
			if model2Swaps.Load() < 2 {
				t.Fatalf("expected model2 to conflict and retry onto Antigravity A, got %d swaps", model2Swaps.Load())
			}
		})

		t.Run(name+"/refuses_claude_B_when_antigravity_A_unavailable", func(t *testing.T) {
			cache := NewSessionCache(time.Hour)
			t.Cleanup(cache.Stop)

			authA := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
			blockedA := &Auth{
				ID:       "ag-a",
				Provider: "antigravity",
				Status:   StatusActive,
				ModelStates: map[string]*ModelState{
					"claude-sonnet-5-5-high": {
						Unavailable:    true,
						NextRetryAfter: time.Now().Add(time.Hour),
						LastError:      &Error{HTTPStatus: http.StatusTooManyRequests},
					},
				},
			}
			authB := &Auth{ID: "claude-b", Provider: "claude", Status: StatusActive}

			model1Committed := make(chan struct{})
			model2Preselected := make(chan struct{})
			var model2Swaps atomic.Int32
			model2Key := sessionBindingKey("mixed", "agy:mixed-cold-never-blocked", "claude-sonnet-5-5-high")

			store := &barrierSessionAffinityStore{
				SessionAffinityStore: cache,
				onSwap: func(commit SessionAffinityCommit) {
					if commit.Key == model2Key && model2Swaps.Add(1) == 1 {
						close(model2Preselected)
						<-model1Committed
					}
				},
			}

			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Store:            store,
				Fallback:         &FillFirstSelector{},
				TTL:              time.Hour,
				RebindOn:         "never",
				SubagentAffinity: boolPtr(subagentEnabled),
			})
			opts := Options{Headers: http.Header{"X-Session-ID": {"agy:mixed-cold-never-blocked"}}}

			var (
				res1, res2 *Auth
				err1, err2 error
				wg         sync.WaitGroup
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				res2, err2 = selector.Pick(t.Context(), "mixed", "claude-sonnet-5-5-high", opts, []*Auth{authB, blockedA})
			}()
			go func() {
				defer wg.Done()
				<-model2Preselected
				res1, err1 = selector.Pick(t.Context(), "antigravity", "gemini-pro-orchestrator", opts, []*Auth{authA})
				close(model1Committed)
			}()
			wg.Wait()

			if err1 != nil || res1 == nil || res1.ID != authA.ID {
				t.Fatalf("model1 pick = (%v, %v), want %q", res1, err1, authA.ID)
			}
			var authErr *Error
			if res2 != nil || !errors.As(err2, &authErr) || authErr.Code != "session_auth_unavailable" || authErr.BoundCredentialID() != authA.ID {
				t.Fatalf("model2 pick = (%v, %v), want session_auth_unavailable for %q", res2, err2, authA.ID)
			}
		})
	}
}
