package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

type weightedAffinityRetryStore struct {
	SessionAffinityStore
	failures int
	winner   string
	err      error
}

func (s *weightedAffinityRetryStore) CompareAndSwapSessionBinding(ctx context.Context, commit SessionAffinityCommit) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	if s.failures > 0 {
		s.failures--
		if s.winner != "" {
			commit.AuthID = s.winner
			if _, errSwap := s.SessionAffinityStore.CompareAndSwapSessionBinding(ctx, commit); errSwap != nil {
				return false, errSwap
			}
		}
		return false, nil
	}
	return s.SessionAffinityStore.CompareAndSwapSessionBinding(ctx, commit)
}

func TestWeightedSessionAffinityCASAccounting(t *testing.T) {
	failure := errors.New("binding write failed")
	for _, tc := range []struct {
		name     string
		failures int
		winner   string
		err      error
		wantAuth string
	}{
		{name: "retry cold selection", failures: 3, wantAuth: "a"},
		{name: "concurrent winner", failures: 1, winner: "b", wantAuth: "b"},
		{name: "failed commit", err: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewSessionCache(time.Hour)
			t.Cleanup(cache.Stop)
			store := &weightedAffinityRetryStore{SessionAffinityStore: cache, failures: tc.failures, winner: tc.winner, err: tc.err}
			weighted := &WeightedRoundRobinSelector{}
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: weighted, Store: store})
			picked, errPick := selector.Pick(t.Context(), "codex", "model", Options{Headers: http.Header{"X-Session-ID": {"cas"}}},
				[]*Auth{{ID: "a", Attributes: map[string]string{"weight": "3"}}, {ID: "b"}})
			if tc.err != nil {
				if !errors.Is(errPick, tc.err) || picked != nil {
					t.Fatalf("pick=%v err=%v, want commit failure", picked, errPick)
				}
			} else if errPick != nil || picked == nil || picked.ID != tc.wantAuth {
				t.Fatalf("pick=%v err=%v, want %s", picked, errPick, tc.wantAuth)
			}
			assertWeightedCharges(t, weighted, "codex:model", []*Auth{{ID: "a", Attributes: map[string]string{"weight": "3"}}, {ID: "b"}}, tc.wantAuth)

		})
	}
}

func TestWeightedSessionAffinityDefersAccounting(t *testing.T) {
	for _, source := range []string{"cold", "sticky", "parent"} {
		t.Run(source, func(t *testing.T) {
			weighted := &WeightedRoundRobinSelector{}
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: weighted})
			t.Cleanup(selector.Stop)
			opts := Options{Headers: http.Header{"X-Session-ID": {"session"}}, SessionAffinity: &SessionAffinitySelection{}}

			if source != "cold" {
				parent := "session"
				if source == "parent" {
					parent = "parent"
					opts.Headers.Set("X-Parent-Session-ID", parent)
				}
				id, _ := extractSessionIDs(http.Header{"X-Session-ID": {parent}}, nil, nil)
				selector.cache.Set(sessionBindingKey("codex", id, "model"), "b")

			}
			auths := []*Auth{{ID: "a", Attributes: map[string]string{"weight": "3"}}, {ID: "b"}}
			// Release the first selection, as admission must do on failure.
			for attempt := range 2 {
				picked, errPick := selector.Pick(t.Context(), "codex", "model", opts, auths)
				if errPick != nil || picked == nil || opts.SessionAffinity.reservation == nil {
					t.Fatalf("pick=%v err=%v, missing deferred accounting", picked, errPick)
				}
				if attempt == 0 {
					opts.SessionAffinity.Finish(false)
				}

			}
			if swapped, errSwap := selector.store.CompareAndSwapSessionBinding(t.Context(), *opts.SessionAffinity.Commit); errSwap != nil || !swapped {
				t.Fatalf("commit=%t err=%v", swapped, errSwap)
			}
			charged := opts.SessionAffinity.Commit.AuthID
			opts.SessionAffinity.Finish(true)
			opts.SessionAffinity.Finish(true)
			opts.SessionAffinity.Finish(false)
			assertWeightedCharges(t, weighted, "codex:model", auths, charged)

		})
	}
}

func TestWeightedSessionAffinitySharesEligibleModelCredits(t *testing.T) {
	weighted := &WeightedRoundRobinSelector{}
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: weighted})
	t.Cleanup(selector.Stop)
	auths := []*Auth{
		{ID: "a", Attributes: map[string]string{"weight": "3", "priority": "1"}},
		{ID: "b", Attributes: map[string]string{"priority": "1"}},
		{ID: "lower-priority", Attributes: map[string]string{"weight": "100"}},
		{ID: "zero", Attributes: map[string]string{"weight": "0", "priority": "2"}},
		{ID: "cooldown", Attributes: map[string]string{"priority": "2"}, ModelStates: map[string]*ModelState{
			"upstream": {Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour)},
		}},
	}
	opts := Options{Headers: http.Header{"X-Session-ID": {"alias"}}, Metadata: map[string]any{RequestedModelMetadataKey: "requested"}}
	id, _ := extractSessionIDs(opts.Headers, nil, nil)
	selector.cache.Set(sessionBindingKey("codex", id, "upstream"), "b")
	picked, errPick := selector.Pick(t.Context(), "codex", "upstream", opts, auths)
	if errPick != nil || picked == nil || picked.ID != "b" {
		t.Fatalf("sticky pick=%v err=%v", picked, errPick)
	}
	if _, errOther := weighted.Pick(t.Context(), "other", "", opts, auths[:2]); errOther != nil {
		t.Fatal(errOther)
	}
	assertWeightedCharges(t, weighted, "codex:requested", auths[:2], "b")
}

// Confirm committed charges through subsequent dispatch decisions. Pending,
// duplicated, leaked or mis-scoped charges change the sequence.
func assertWeightedCharges(t *testing.T, got *WeightedRoundRobinSelector, route string, pool []*Auth, charged ...string) {
	t.Helper()
	var want WeightedRoundRobinSelector
	for _, id := range charged {
		if id != "" {
			_, r := want.reserve(route, pool, id)
			r.finish(true)
		}
	}
	for i := 0; i < 24; i++ {
		actual, ra := got.reserve(route, pool, "")
		expected, re := want.reserve(route, pool, "")
		if actual == nil || expected == nil || actual.ID != expected.ID {
			t.Fatalf("pick %d after %v: got %v want %v", i, charged, actual, expected)
		}
		ra.finish(true)
		re.finish(true)
	}
}
