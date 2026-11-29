package auth

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
)

// ErrSessionAffinityConflict asks dispatch to re-read a concurrently changed binding.
var ErrSessionAffinityConflict = errors.New("session affinity binding changed")

// SessionBinding is an authoritative snapshot, including expired bindings.
// Revisions are opaque and must never be reused after deletion or expiration.
type SessionBinding struct {
	AuthID    string
	Revision  string
	ExpiresAt time.Time
}

// SessionAffinityCommit conditionally renews or replaces a binding.
type SessionAffinityCommit struct {
	Key              string
	ExpectedRevision string
	// ExpiredAt guards a cold selection based on an expired snapshot against
	// a concurrent renewal that keeps the same credential revision.
	ExpiredAt time.Time
	AuthID    string
	TTL       time.Duration
	// SessionKey and Provider record a successful selection for cross-model
	// inheritance (Guardian and Antigravity). SessionKey hashes the session without
	// its model or provider. Empty metadata keeps ordinary model-scoped affinity.
	SessionKey string
	Provider   string
	// AliasSessionKeys optionally indexes alternative session identifiers (such as
	// Antigravity labels.cascade_id when distinct from sessionId) onto the same
	// credential so cross-node subagent lookups by parent_cascade_id resolve the
	// parent's latest binding without schema changes.
	AliasSessionKeys []string
	// EnforceSessionAuth guards a cold-start or cross-model commit against racing
	// with another model binding for the same session. When true, the commit
	// conflicts if any live binding for EnforceSessionProvider (defaulting to
	// Provider) across EnforceSessionKey (defaulting to SessionKey) and
	// EnforceAliasSessionKeys (defaulting to AliasSessionKeys) already points to
	// a credential other than AuthID and ExpectedSessionAuthID.
	EnforceSessionAuth      bool
	EnforceSessionProvider  string
	EnforceSessionKey       string
	EnforceAliasSessionKeys []string
	ExpectedSessionAuthID   string
}

// EnforceSessionTarget returns the normalized provider and sorted, deduplicated
// session keys that must be checked when EnforceSessionAuth is enabled.
func (c SessionAffinityCommit) EnforceSessionTarget() (string, []string) {
	if !c.EnforceSessionAuth {
		return "", nil
	}
	provider := strings.TrimSpace(c.EnforceSessionProvider)
	if provider == "" {
		provider = strings.TrimSpace(c.Provider)
	}
	primary := c.EnforceSessionKey
	if primary == "" {
		primary = c.SessionKey
	}
	aliases := c.EnforceAliasSessionKeys
	if len(aliases) == 0 {
		aliases = c.AliasSessionKeys
	}
	if provider == "" || (primary == "" && len(aliases) == 0) {
		return "", nil
	}
	seen := make(map[string]struct{}, 1+len(aliases))
	keys := make([]string, 0, 1+len(aliases))
	if primary != "" {
		seen[primary] = struct{}{}
		keys = append(keys, primary)
	}
	for _, alias := range aliases {
		if alias == "" {
			continue
		}
		if _, exists := seen[alias]; exists {
			continue
		}
		seen[alias] = struct{}{}
		keys = append(keys, alias)
	}
	sort.Strings(keys)
	return provider, keys
}

// SessionAffinityAliasKey derives a 64-character hex storage key for an alias
// session index row without colliding with model-scoped bindings or counter rows.
func SessionAffinityAliasKey(aliasSessionKey, provider string) string {
	return sessionBindingKey("__alias__", aliasSessionKey, provider)
}

// SessionAffinityStore provides authoritative reads and atomic conditional writes.
// A missing binding has an empty revision. Expired bindings retain their revision
// until deleted so stale writers cannot overwrite a newer binding.
type SessionAffinityStore interface {
	LoadSessionBinding(context.Context, string) (SessionBinding, error)
	// LoadLatestSessionBinding returns the latest live selection across models
	// on the supplied real credential providers, without renewing its lease.
	LoadLatestSessionBinding(context.Context, string, []string) (SessionBinding, error)
	CompareAndSwapSessionBinding(context.Context, SessionAffinityCommit) (bool, error)
}

// SessionAffinitySelection defers binding changes until dispatch is prepared and
// admitted. Each dispatch attempt owns its selection; selectors must not share it.
type SessionAffinitySelection struct {
	Store       SessionAffinityStore
	Commit      *SessionAffinityCommit
	reservation *weightedReservation
}

// Reset releases any pending reservation before clearing selection metadata.
// It is safe to call repeatedly, including with a nil selection.
func (s *SessionAffinitySelection) Reset() {
	if s == nil {
		return
	}
	s.Finish(false)
	*s = SessionAffinitySelection{}
}

// Finish confirms weighted credit after successful binding/admission, or releases
// it on failure/retry. Dispatch must finish each selection before discarding it.
// It is safe to call repeatedly, including with a nil selection.
func (s *SessionAffinitySelection) Finish(committed bool) {
	if s != nil {
		s.reservation.finish(committed)
		s.reservation = nil
	}
}
