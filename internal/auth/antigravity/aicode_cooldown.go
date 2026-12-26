package antigravity

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	// AICodeScopeCooldown is Hub 2.36.0's exact 1 hour (3600s) cooldown window for
	// credentials whose refresh grant lacks the auth/aicode scope.
	AICodeScopeCooldown = 1 * time.Hour

	// AICodeCooldownCapacity bounds the in-memory cooldown map size.
	AICodeCooldownCapacity = 1024
)

// AICodeGrantKey builds the canonical grant-scoped key shared between Home model
// probing, RESP token minting, and quota collection so a cooldown armed in one
// subsystem immediately suppresses /token calls in the other.
func AICodeGrantKey(authID, refreshToken, accessToken string) string {
	id := strings.TrimSpace(authID)
	grant := strings.TrimSpace(refreshToken)
	prefix := "refresh:"
	if grant == "" {
		grant = strings.TrimSpace(accessToken)
		prefix = "token:"
	}
	if id == "" && grant == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(grant))
	return fmt.Sprintf("%q|%s%x", id, prefix, sum)
}

// AICodeExchangeGuard pins an in-flight /token exchange against concurrent scope
// cooldown activation. If MarkScopeMissing runs while the exchange is in flight,
// the guard is invalidated so CommitExchange atomically discards the minted token.
type AICodeExchangeGuard struct {
	registry    *AICodeCooldownRegistry
	grantKey    string
	generation  uint64
	invalidated bool
	closed      bool
}

// Generation returns the cooldown generation captured when this exchange began
// or committed. Callers may safely read it inside CommitExchange's onCommit
// callback without re-acquiring the registry mutex.
func (g *AICodeExchangeGuard) Generation() uint64 {
	if g == nil {
		return 0
	}
	return g.generation
}

// AICodeCooldownRegistry coordinates shared grant-scoped 1h AICode scope cooldowns
// and pinned in-flight exchange guards across Home and Quota subsystems.
type AICodeCooldownRegistry struct {
	mu          sync.Mutex
	capacity    int
	cooldowns   map[string]time.Time
	generations map[string]uint64
	nextGen     uint64
	resetGen    uint64
	inFlight    map[string]map[*AICodeExchangeGuard]struct{}
	nextHookID  uint64
	evictHooks  map[uint64]func(grantKey string)
}

// NewAICodeCooldownRegistry constructs a bounded cooldown registry.
func NewAICodeCooldownRegistry(capacity int) *AICodeCooldownRegistry {
	if capacity <= 0 {
		capacity = AICodeCooldownCapacity
	}
	return &AICodeCooldownRegistry{
		capacity:    capacity,
		cooldowns:   make(map[string]time.Time),
		generations: make(map[string]uint64),
		inFlight:    make(map[string]map[*AICodeExchangeGuard]struct{}),
		evictHooks:  make(map[uint64]func(grantKey string)),
	}
}

var defaultAICodeCooldownRegistry = NewAICodeCooldownRegistry(AICodeCooldownCapacity)

// DefaultAICodeCooldown returns the process-wide shared cooldown registry used by
// both internal/home and internal/quota.
func DefaultAICodeCooldown() *AICodeCooldownRegistry {
	return defaultAICodeCooldownRegistry
}

// ResetAICodeCooldownForTest clears all cooldown entries and in-flight guards on
// the process-wide shared registry for isolated unit tests.
func ResetAICodeCooldownForTest() {
	defaultAICodeCooldownRegistry.Reset()
}

// RegisterEvictHook registers a callback invoked under the registry lock whenever
// MarkScopeMissing runs for a grantKey (preserving strict lock order: registry -> cache).
// The returned function idempotently unregisters the callback.
func (r *AICodeCooldownRegistry) RegisterEvictHook(fn func(grantKey string)) func() {
	if r == nil || fn == nil {
		return func() {}
	}
	r.mu.Lock()
	if r.evictHooks == nil {
		r.evictHooks = make(map[uint64]func(grantKey string))
	}
	r.nextHookID++
	id := r.nextHookID
	r.evictHooks[id] = fn
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.evictHooks, id)
		r.mu.Unlock()
	}
}

func (r *AICodeCooldownRegistry) generationLocked(grantKey string) uint64 {
	if gen, ok := r.generations[grantKey]; ok {
		return gen
	}
	return r.resetGen
}

// Generation returns the monotonically increasing cooldown generation for grantKey.
// Any cached AICode token whose recorded generation differs from Generation(grantKey)
// predates a scope-cooldown activation (or registry reset) and MUST be discarded.
func (r *AICodeCooldownRegistry) Generation(grantKey string) uint64 {
	if r == nil || grantKey == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.generationLocked(grantKey)
}

// Reset clears all cooldown entries, advances the baseline generation so any
// pre-reset cached tokens fail generation checks, and invalidates in-flight guards.
func (r *AICodeCooldownRegistry) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, guards := range r.inFlight {
		for guard := range guards {
			guard.invalidated = true
		}
	}
	r.cooldowns = make(map[string]time.Time)
	r.generations = make(map[string]uint64)
	r.nextGen++
	r.resetGen = r.nextGen
	r.inFlight = make(map[string]map[*AICodeExchangeGuard]struct{})
}

func (r *AICodeCooldownRegistry) isActiveLocked(grantKey string, now time.Time) bool {
	if grantKey == "" {
		return false
	}
	until, ok := r.cooldowns[grantKey]
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	delete(r.cooldowns, grantKey)
	return false
}

// IsActive reports whether grantKey is currently inside its 1h scope cooldown window.
func (r *AICodeCooldownRegistry) IsActive(grantKey string, now time.Time) bool {
	if r == nil || grantKey == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isActiveLocked(grantKey, now)
}

// MarkScopeMissing arms an exact 1h cooldown computed from failure time now,
// advances the cooldown generation for grantKey, invalidates every in-flight
// exchange guard for grantKey, and runs eviction hooks.
func (r *AICodeCooldownRegistry) MarkScopeMissing(grantKey string, now time.Time) {
	if r == nil || grantKey == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generations == nil {
		r.generations = make(map[string]uint64)
	}
	if _, exists := r.generations[grantKey]; !exists && len(r.generations) >= r.capacity {
		// Keep generation tracking bounded while failing closed: raising resetGen
		// invalidates every pre-existing token generation rather than dropping a
		// cooldown bump for an active credential.
		r.nextGen++
		r.resetGen = r.nextGen
		r.generations = make(map[string]uint64)
	}
	r.nextGen++
	r.generations[grantKey] = r.nextGen
	if guards := r.inFlight[grantKey]; len(guards) > 0 {
		for guard := range guards {
			guard.invalidated = true
		}
	}
	for _, hook := range r.evictHooks {
		hook(grantKey)
	}
	if _, exists := r.cooldowns[grantKey]; !exists && len(r.cooldowns) >= r.capacity {
		for k, until := range r.cooldowns {
			if !now.Before(until) {
				delete(r.cooldowns, k)
			}
		}
		if len(r.cooldowns) >= r.capacity {
			var evictKey string
			var evictUntil time.Time
			for k, until := range r.cooldowns {
				if evictKey == "" || until.Before(evictUntil) || (until.Equal(evictUntil) && k < evictKey) {
					evictKey = k
					evictUntil = until
				}
			}
			if evictKey != "" {
				delete(r.cooldowns, evictKey)
			}
		}
	}
	r.cooldowns[grantKey] = now.Add(AICodeScopeCooldown)
}

// BeginExchange checks whether grantKey is cooled down and, if not, pins a new
// in-flight guard that MarkScopeMissing will invalidate if cooldown fires concurrently.
func (r *AICodeCooldownRegistry) BeginExchange(grantKey string, now time.Time) (*AICodeExchangeGuard, bool) {
	if r == nil || grantKey == "" {
		return nil, true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.isActiveLocked(grantKey, now) {
		return nil, false
	}
	guard := &AICodeExchangeGuard{
		registry:   r,
		grantKey:   grantKey,
		generation: r.generationLocked(grantKey),
	}
	guards := r.inFlight[grantKey]
	if guards == nil {
		guards = make(map[*AICodeExchangeGuard]struct{})
		r.inFlight[grantKey] = guards
	}
	guards[guard] = struct{}{}
	return guard, true
}

// CommitExchange atomically releases guard, checks that neither guard.invalidated
// nor an active cooldown is set at commit time now, and runs onCommit inside the
// same lock. If invalidated or cooled down, onCommit is skipped and false is returned.
func (r *AICodeCooldownRegistry) CommitExchange(guard *AICodeExchangeGuard, now time.Time, onCommit func()) bool {
	if r == nil || guard == nil {
		if onCommit != nil {
			onCommit()
		}
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unregisterLocked(guard)
	if guard.invalidated || r.isActiveLocked(guard.grantKey, now) {
		return false
	}
	guard.generation = r.generationLocked(guard.grantKey)
	if onCommit != nil {
		onCommit()
	}
	return true
}

// ReleaseExchange removes an un-committed guard from the in-flight table.
func (r *AICodeCooldownRegistry) ReleaseExchange(guard *AICodeExchangeGuard) {
	if r == nil || guard == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unregisterLocked(guard)
}

func (r *AICodeCooldownRegistry) unregisterLocked(guard *AICodeExchangeGuard) {
	if guard == nil || guard.closed {
		return
	}
	guard.closed = true
	if guards := r.inFlight[guard.grantKey]; guards != nil {
		delete(guards, guard)
		if len(guards) == 0 {
			delete(r.inFlight, guard.grantKey)
		}
	}
}

// Len returns the number of stored cooldown entries (for diagnostics and tests).
func (r *AICodeCooldownRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.cooldowns)
}

// Contains reports whether grantKey currently has a raw cooldown map entry (for tests).
func (r *AICodeCooldownRegistry) Contains(grantKey string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.cooldowns[grantKey]
	return ok
}
