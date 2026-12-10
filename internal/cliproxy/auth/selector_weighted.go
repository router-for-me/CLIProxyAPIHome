package auth

import (
	"context"
	"strings"
	"sync"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// weightedAccountingPoolKey carries the manager-validated pre-pin pool. It affects
// accounting only; the selector still receives pin-filtered selection candidates.
type weightedAccountingPoolKey struct{}

// WeightedRoundRobinSelector provides smooth weighted round-robin selection.
type WeightedRoundRobinSelector struct {
	selector   sdk.WeightedRoundRobinSelector
	usageMu    sync.Mutex
	usageSeen  map[[32]byte]struct{}
	usageOrder [][32]byte
	usageNext  int
}

// weightedReservation separates speculative credit from committed, clamped credit.
// Releasing one request must never undo accounting committed by another request.
type weightedReservation struct{ finishReservation func(bool) }

func (r *weightedReservation) finish(committed bool) {
	if r != nil && r.finishReservation != nil {
		r.finishReservation(committed)
	}
}
func authWeight(auth *Auth) int64 {
	if auth == nil {
		return sdk.CandidateWeight(nil)
	}
	return sdk.CandidateWeight(&sdk.Auth{Attributes: auth.Attributes, Metadata: auth.Metadata})
}

func positiveWeightAuths(auths []*Auth) []*Auth {
	weightedCandidates := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if authWeight(auth) > 0 {
			weightedCandidates = append(weightedCandidates, auth)
		}
	}
	return weightedCandidates
}

// Pick selects the next available auth using smooth weighted round-robin.
func (s *WeightedRoundRobinSelector) Pick(ctx context.Context, provider, model string, opts Options, auths []*Auth) (*Auth, error) {
	available, errAvailable := getAvailableAuths(positiveWeightAuths(filterConcurrencyExcludedAuths(auths, model, opts)), provider, model, time.Now())
	if errAvailable != nil {
		return nil, errAvailable
	}
	picked, reservation, errReserve := s.reserveForRequest(ctx, weightedStateKey(provider, model, opts), model, opts, available, auths, nil, time.Now())
	if errReserve != nil {
		return nil, errReserve
	}
	if opts.SessionAffinity != nil {
		opts.SessionAffinity.reservation = reservation
	} else {
		reservation.finish(true)
	}
	return picked, nil
}

func weightedStateKey(provider, model string, opts Options) string {
	if requested, ok := opts.Metadata[RequestedModelMetadataKey].(string); ok && strings.TrimSpace(requested) != "" {
		model = requested
	}
	return provider + ":" + canonicalModelKey(model)
}

func (weighted *WeightedRoundRobinSelector) reserveForRequest(ctx context.Context, weightedKey, model string, opts Options, available, bindingCandidates []*Auth, selected *Auth, now time.Time) (*Auth, *weightedReservation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	authID := ""
	pool := available
	if accountingAuths, ok := ctx.Value(weightedAccountingPoolKey{}).([]*Auth); ok {
		pinnedID := pinnedAuthIDFromOptions(opts)
		if selected == nil {
			candidates := bindingCandidates
			if len(candidates) == 0 {
				candidates = available
			}
			for _, auth := range candidates {
				if auth != nil && auth.ID == pinnedID {
					selected = auth
					break
				}
			}
		}
		if selected == nil || selected.ID != pinnedID || authWeight(selected) <= 0 {
			return nil, nil, &Error{Code: "auth_unavailable", Message: "pinned auth is not available for weighted accounting"}
		}
		authID = selected.ID
		priority := authPriority(selected)
		pool = nil
		for _, auth := range positiveWeightAuths(filterConcurrencyExcludedAuths(accountingAuths, model, opts)) {
			if blocked, _, _ := isAuthBlockedForModel(auth, model, now); blocked {
				continue
			}
			if authPriority(auth) == priority {
				pool = append(pool, auth)
			}
		}
	} else if selected != nil {
		authID = selected.ID
		// Sticky traffic only charges available peers in its own priority
		// tier, never credentials competing in a higher-priority pool.
		pool = nil
		priority := authPriority(selected)
		for _, auth := range bindingCandidates {
			if authPriority(auth) == priority {
				pool = append(pool, auth)
			}
		}
	}
	picked, reservation := weighted.reserve(weightedKey, pool, authID)
	if picked == nil {
		return nil, nil, &Error{Code: "auth_unavailable", Message: "no auth available with positive weight"}
	}
	return picked, reservation, nil
}

// reserve leaves the SDK's charge pending until Home commits the database transaction.
func (s *WeightedRoundRobinSelector) reserve(route string, pool []*Auth, bound string) (*Auth, *weightedReservation) {
	candidates := make([]*sdk.Auth, 0, len(pool))
	for _, a := range pool {
		if a != nil {
			candidate := &sdk.Auth{ID: a.ID, Attributes: a.Attributes, Metadata: a.Metadata}
			if a.CredentialIdentityVersion > 0 {
				candidate.RegistrationEpoch = uint64(a.CredentialIdentityVersion)
			}
			if a.StateVersion > 0 {
				candidate.Generation = uint64(a.StateVersion)
			}
			candidates = append(candidates, candidate)
		}
	}
	id, finish := s.selector.ReserveCandidates(route, candidates, bound)
	if finish == nil {
		return nil, nil
	}
	for _, a := range pool {
		if a != nil && a.ID == id {
			return a, &weightedReservation{finishReservation: finish}
		}
	}
	finish(false)
	return nil, nil
}

func isWeightedSelector(selector Selector) bool {
	switch current := selector.(type) {
	case *WeightedRoundRobinSelector:
		return true
	case *SessionAffinitySelector:
		return isWeightedSelector(current.fallback)
	default:
		return false
	}
}
