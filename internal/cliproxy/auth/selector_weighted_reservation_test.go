package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestWeightedSessionAffinitySelectionReset(t *testing.T) {
	var absent *SessionAffinitySelection
	absent.Reset()
	var empty SessionAffinitySelection
	empty.Reset()
	empty.Reset()

	for _, committed := range []bool{false, true} {
		name := "pending"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			weighted := &WeightedRoundRobinSelector{}
			auths := []*Auth{{ID: "a", Attributes: map[string]string{"weight": "3"}}, {ID: "b"}}
			key := "codex:model"
			_, reservation := weighted.reserve(key, auths, "a")
			t.Cleanup(func() { reservation.finish(false) })
			store := NewSessionCache(time.Hour)
			t.Cleanup(store.Stop)
			selection := &SessionAffinitySelection{
				Store: store, Commit: &SessionAffinityCommit{Key: "binding", AuthID: "a"}, reservation: reservation,
			}
			if committed {
				selection.Finish(true)
			}
			// Reset must not release credit owned by another in-flight request.
			_, other := weighted.reserve(key, auths, "b")
			t.Cleanup(func() { other.finish(false) })
			selection.Reset()
			selection.Reset()
			selection.Finish(true)
			if selection.Store != nil || selection.Commit != nil || selection.reservation != nil {
				t.Fatalf("reset retained selection metadata: %#v", selection)
			}
			other.finish(false)
			if committed {
				assertWeightedCharges(t, weighted, key, auths, "a")
			} else {
				assertWeightedCharges(t, weighted, key, auths)
			}

		})
	}
}

type weightedReservationResolver struct {
	auths map[string]*Auth
	err   error
}

func (r *weightedReservationResolver) GetFullAuth(_ context.Context, id string) (*Auth, error) {
	return r.auths[id], r.err
}

func TestWeightedReservationManagerReleasesRejectedCandidates(t *testing.T) {
	for _, mode := range []string{"resolver-failure", "missing-auth", "revalidation"} {
		t.Run(mode, func(t *testing.T) {
			weighted := &WeightedRoundRobinSelector{}
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: weighted})
			t.Cleanup(selector.Stop)
			manager := NewManager(nil, selector, nil)
			a := &Auth{ID: "reservation-manager-a", Provider: "codex", Status: StatusActive}
			b := &Auth{ID: "reservation-manager-b", Provider: "codex", Status: StatusActive}
			registerDispatchTestAuth(t, manager, a, "model")
			registerDispatchTestAuth(t, manager, b, "model")
			resolver := &weightedReservationResolver{auths: map[string]*Auth{b.ID: b}}
			failure := errors.New("full auth unavailable")
			if mode == "resolver-failure" {
				resolver.err = failure
			} else if mode == "revalidation" {
				full := a.Clone()
				full.Disabled = true
				resolver.auths[a.ID] = full
			}
			manager.SetFullAuthResolver(resolver)
			selection := &SessionAffinitySelection{}
			t.Cleanup(func() { selection.Finish(false) })
			decision, errDispatch := manager.Dispatch(t.Context(), []string{"codex"}, "model", Options{
				Headers: http.Header{"X-Session-ID": {"manager"}}, SessionAffinity: selection,
			})
			if mode == "resolver-failure" {
				if !errors.Is(errDispatch, failure) || decision != nil {
					t.Fatalf("resolution=%v, %v", decision, errDispatch)
				}
			} else if errDispatch != nil || decision == nil || decision.Auth.ID != b.ID {
				t.Fatalf("reselection=%v, %v", decision, errDispatch)
			}
			selection.Finish(false)
			assertWeightedCharges(t, weighted, "codex:model", []*Auth{a, b})

		})
	}
}
