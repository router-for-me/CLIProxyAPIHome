package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/logging"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	log "github.com/sirupsen/logrus"
)

const (
	refreshCheckInterval       = 5 * time.Second
	refreshMaxConcurrency      = 16
	refreshPendingBackoff      = time.Minute
	refreshFailureBackoff      = 5 * time.Minute
	refreshAuthErrorCode       = "authentication_error"
	refreshAuthErrorMsg        = "credential unauthorized"
	refreshTransientErrorCode  = "refresh_temporarily_unavailable"
	refreshTransientErrorMsg   = "credential refresh temporarily unavailable"
	refreshUnsupportedCode     = "refresh_unsupported"
	refreshUnsupportedMsg      = "credential does not support refresh"
	refreshProviderCallTimeout = 25 * time.Second
	// refreshIneffectiveBackoff throttles refresh attempts when the refresh completes
	// successfully but the auth still evaluates as needing refresh (e.g. token expiry
	// wasn't updated). Without this guard, the auto-refresh loop can tight-loop and
	// burn CPU at idle.
	refreshIneffectiveBackoff        = 30 * time.Second
	defaultResultPersistWorkers      = 16
	defaultResultPersistTimeout      = 10 * time.Second
	defaultResultPersistRetryBackoff = 5 * time.Second
)

// RefreshEvaluator allows runtime state to override refresh decisions.
type RefreshEvaluator interface {
	ShouldRefresh(now time.Time, auth *Auth) bool
}

type FullAuthResolver interface {
	GetFullAuth(ctx context.Context, uuid string) (*Auth, error)
}

var (
	ErrFullAuthNotFound   = errors.New("full auth not found")
	ErrRefreshUnsupported = &Error{
		Code:       refreshUnsupportedCode,
		Message:    refreshUnsupportedMsg,
		HTTPStatus: http.StatusServiceUnavailable,
	}
)

type authUpdateLock struct {
	mu   sync.Mutex
	refs int
}

// authUpdateLocks serializes publication and persistence for one auth ID while
// allowing unrelated credentials to proceed independently.
type authUpdateLocks struct {
	mu      sync.Mutex
	entries map[string]*authUpdateLock
}

func (l *authUpdateLocks) lock(authID string) func() {
	authID = strings.TrimSpace(authID)
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*authUpdateLock)
	}
	entry := l.entries[authID]
	if entry == nil {
		entry = &authUpdateLock{}
		l.entries[authID] = entry
	}
	entry.refs++
	l.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 && l.entries[authID] == entry {
			delete(l.entries, authID)
		}
		l.mu.Unlock()
	}
}

// Manager orchestrates auth lifecycle, selection, and persistence for CLIProxyAPIHome.
//
// This is intentionally narrower than CPA's full execution manager: it only supports
// registering/updating auths, scheduling selection (Dispatch), and background refresh.
type Manager struct {
	store    Store
	selector Selector

	mu              sync.RWMutex
	updateLocks     authUpdateLocks
	auths           map[string]*Auth
	indexAuth       map[string]*Auth
	scheduler       *authScheduler
	modelAliasHints modelAliasHintIndex
	usageStats      usageRequestStatsCache

	oauthModelAlias atomic.Value
	runtimeConfig   atomic.Value

	rtProvider         RoundTripperProvider
	fullResolver       FullAuthResolver
	pluginRefresher    PluginAuthRefresher
	pluginScheduler    PluginScheduler
	autoRefreshHandler func(context.Context, *Auth) error

	refreshCancel context.CancelFunc
	refreshLoop   *authAutoRefreshLoop

	resultPersistMu           sync.Mutex
	resultPersistOnce         sync.Once
	resultPersistCond         *sync.Cond
	resultPersistCtx          context.Context
	resultPersistCancel       context.CancelFunc
	resultPersistWG           sync.WaitGroup
	resultPersistClosed       bool
	resultPersistPending      map[string]*Auth
	resultPersistActive       map[string]struct{}
	resultPersistQueue        []string
	resultPersistRetryTimers  map[string]*time.Timer
	resultPersistWorkers      int
	resultPersistTimeout      time.Duration
	resultPersistRetryBackoff time.Duration
	cooldownFencePending      map[string]struct{}
}

// NewManager creates a new manager.
func NewManager(store Store, selector Selector, _ any) *Manager {
	if selector == nil {
		selector = &RoundRobinSelector{}
	}
	resultPersistCtx, resultPersistCancel := context.WithCancel(context.Background())
	mgr := &Manager{
		store:                     store,
		selector:                  selector,
		auths:                     make(map[string]*Auth),
		indexAuth:                 make(map[string]*Auth),
		resultPersistCtx:          resultPersistCtx,
		resultPersistCancel:       resultPersistCancel,
		resultPersistPending:      make(map[string]*Auth),
		resultPersistActive:       make(map[string]struct{}),
		resultPersistRetryTimers:  make(map[string]*time.Timer),
		resultPersistWorkers:      defaultResultPersistWorkers,
		resultPersistTimeout:      defaultResultPersistTimeout,
		resultPersistRetryBackoff: defaultResultPersistRetryBackoff,
		cooldownFencePending:      make(map[string]struct{}),
	}
	mgr.resultPersistCond = sync.NewCond(&mgr.resultPersistMu)
	mgr.runtimeConfig.Store(&internalconfig.Config{})
	// atomic.Value requires non-nil initial value.
	mgr.oauthModelAlias.Store(&sdk.OAuthModelAliasTable{})
	mgr.scheduler = newAuthScheduler(
		selector,
		func(auth *Auth, routeModel string) string {
			return mgr.resolveDispatchModel(auth, routeModel).Model
		},
		mgr.effectiveAvailabilityAuth,
	)
	return mgr
}

// SetAutoRefreshHandler routes background refresh through the cluster lock owner.
func (m *Manager) SetAutoRefreshHandler(handler func(context.Context, *Auth) error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.autoRefreshHandler = handler
	m.mu.Unlock()
}

// SetRoundTripperProvider sets a round tripper provider.
func (m *Manager) SetRoundTripperProvider(p RoundTripperProvider) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.rtProvider = p
	m.mu.Unlock()
}

// AuthRoundTripper returns the transport configured for a credential.
func (m *Manager) AuthRoundTripper(auth *Auth) http.RoundTripper {
	m.mu.RLock()
	p := m.rtProvider
	m.mu.RUnlock()
	if p == nil || auth == nil {
		return nil
	}
	return p.RoundTripperFor(auth)
}

// SetFullAuthResolver sets a full auth resolver.
func (m *Manager) SetFullAuthResolver(resolver FullAuthResolver) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.fullResolver = resolver
	m.mu.Unlock()
}

// SetStore sets a store.
func (m *Manager) SetStore(store Store) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.store = store
	m.mu.Unlock()
}

// SetConfig sets a config.
func (m *Manager) SetConfig(cfg *internalconfig.Config) {
	if m == nil {
		return
	}
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	m.mu.Lock()
	previousCfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	m.runtimeConfig.Store(cfg)
	loop := m.refreshLoop
	var rescheduleIDs []string
	if loop != nil {
		loop.resizeWorkers(m.refreshWorkers())
		if skipAntigravityTOSRefreshEnabled(previousCfg) != skipAntigravityTOSRefreshEnabled(cfg) {
			for id, auth := range m.auths {
				if auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
					rescheduleIDs = append(rescheduleIDs, id)
				}
			}
		}
	}
	m.mu.Unlock()
	for _, id := range rescheduleIDs {
		loop.queueReschedule(id)
	}
	if m.scheduler != nil {
		m.scheduler.resetModelShards()
	}
}

// SetSelector sets a selector.
func (m *Manager) SetSelector(selector Selector) {
	if m == nil {
		return
	}
	if selector == nil {
		selector = &RoundRobinSelector{}
	}

	m.mu.Lock()
	prev := m.selector
	m.selector = selector
	scheduler := m.scheduler
	m.mu.Unlock()

	if scheduler != nil {
		scheduler.setSelector(selector)
	}
	if stoppable, ok := prev.(StoppableSelector); ok {
		stoppable.Stop()
	}
}

// Register wires package handlers into the provided registry.
func (m *Manager) Register(ctx context.Context, auth *Auth) (*Auth, error) {
	// Keep validation before state changes so failures leave existing data intact.
	if m == nil {
		return nil, fmt.Errorf("auth manager: nil manager")
	}
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return nil, fmt.Errorf("auth manager: missing auth id")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	now := time.Now().UTC()
	next := auth.Clone()
	if next.CreatedAt.IsZero() {
		next.CreatedAt = now
	}
	next.UpdatedAt = now
	next.EnsureIndex()

	unlockUpdate := m.updateLocks.lock(next.ID)
	defer unlockUpdate()
	m.mu.Lock()
	if m.auths == nil {
		m.auths = make(map[string]*Auth)
	}
	if m.indexAuth == nil {
		m.indexAuth = make(map[string]*Auth)
	}
	if _, exists := m.auths[next.ID]; exists {
		m.mu.Unlock()
		return nil, fmt.Errorf("auth manager: auth already exists")
	}
	m.mu.Unlock()

	accepted, errPersist := m.persistLocked(ctx, next, false)
	if errPersist != nil || !accepted {
		if errPersist != nil {
			return nil, errPersist
		}
		return m.adoptAuthoritativeAuthLocked(ctx, next.ID)
	}

	m.mu.Lock()
	m.auths[next.ID] = next
	if idx := strings.TrimSpace(next.Index); idx != "" {
		m.indexAuth[idx] = next
	}
	m.mu.Unlock()

	m.scheduler.upsertAuth(next)
	m.queueRefreshReschedule(next.ID)
	return next.Clone(), nil
}

// Delete handles delete.
func (m *Manager) Delete(ctx context.Context, id string) error {
	// Validate request inputs before mutating persisted state.
	if m == nil {
		return fmt.Errorf("auth manager: nil manager")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("auth manager: missing auth id")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	unlockUpdate := m.updateLocks.lock(id)
	defer unlockUpdate()
	m.mu.RLock()
	auth, ok := m.auths[id]
	if !ok {
		m.mu.RUnlock()
		return fmt.Errorf("auth manager: auth not found")
	}
	m.mu.RUnlock()

	if !shouldSkipPersist(ctx) && m.store != nil {
		if errDelete := m.store.Delete(ctx, id); errDelete != nil {
			return errDelete
		}
	}

	m.mu.Lock()
	if auth != nil {
		idx := strings.TrimSpace(auth.Index)
		if idx != "" {
			if cur, ok := m.indexAuth[idx]; ok && cur != nil && cur.ID == auth.ID {
				delete(m.indexAuth, idx)
			}
		}
	}
	delete(m.auths, id)
	loop := m.refreshLoop
	m.mu.Unlock()
	m.modelAliasHints.replace(id, nil)

	if m.scheduler != nil {
		m.scheduler.removeAuth(id)
	}
	if loop != nil {
		loop.remove(id)
	}
	if invalidator, ok := m.selector.(interface{ InvalidateAuth(string) }); ok {
		invalidator.InvalidateAuth(id)
	}
	return nil
}

// PublishIfRegistrationCurrent runs publish under the per-auth update lock only
// when the auth record still exists and matches predicate.
func (m *Manager) PublishIfRegistrationCurrent(id string, matches func(current *Auth) bool, publish func() bool) bool {
	if m == nil || publish == nil {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	unlockUpdate := m.updateLocks.lock(id)
	defer unlockUpdate()
	m.mu.RLock()
	current, exists := m.auths[id]
	if current != nil {
		current = current.Clone()
	}
	m.mu.RUnlock()
	if !exists || current == nil || (matches != nil && !matches(current)) {
		return false
	}
	return publish()
}

// Update updates the value.
func (m *Manager) Update(ctx context.Context, auth *Auth) (*Auth, error) {
	updated, _, errUpdate := m.updateWithAcceptance(ctx, auth)
	return updated, errUpdate
}

// MutateByID atomically reads, validates/mutates, persists, and commits the auth
// record for id under the per-auth update lock so concurrent updates cannot
// interleave between the guard check and persistence. The mutate callback
// receives a clone of the current auth record and returns (changed, err);
// returning changed=false or a non-nil error leaves storage and memory untouched.
func (m *Manager) MutateByID(ctx context.Context, id string, mutate func(current *Auth) (bool, error)) (*Auth, bool, error) {
	if m == nil {
		return nil, false, fmt.Errorf("auth manager: nil manager")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false, fmt.Errorf("auth manager: missing auth id")
	}
	if mutate == nil {
		return nil, false, fmt.Errorf("auth manager: nil mutate callback")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlockUpdate := m.updateLocks.lock(id)
	defer unlockUpdate()

	m.mu.RLock()
	current, ok := m.auths[id]
	if !ok || current == nil {
		m.mu.RUnlock()
		return nil, false, fmt.Errorf("auth manager: auth not found")
	}
	candidate := current.Clone()
	if current.Attributes != nil && len(current.Attributes) == 0 {
		candidate.Attributes = make(map[string]string)
	}
	clonedMetadata, errClone := deepCloneMetadataMap(current.Metadata)
	currentID := current.ID
	m.mu.RUnlock()
	if errClone != nil {
		return nil, false, fmt.Errorf("auth manager: clone metadata: %w", errClone)
	}
	candidate.Metadata = clonedMetadata

	changed, errMutate := mutate(candidate)
	if errMutate != nil {
		return nil, false, errMutate
	}
	if !changed {
		m.mu.RLock()
		var snapshot *Auth
		if latest := m.auths[id]; latest != nil {
			snapshot = latest.Clone()
		}
		m.mu.RUnlock()
		return snapshot, false, nil
	}
	candidate.ID = currentID
	return m.applyUpdateLocked(ctx, candidate)
}

var metadataCloneTimeType = reflect.TypeOf(time.Time{})

type metadataCloneVisitKey struct {
	ptr    uintptr
	typ    reflect.Type
	length int
}

func deepCloneMetadataMap(in map[string]any) (map[string]any, error) {
	if in == nil {
		return nil, nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		cloned, errClone := deepCloneAny(value)
		if errClone != nil {
			return nil, fmt.Errorf("key %q: %w", key, errClone)
		}
		out[key] = cloned
	}
	return out, nil
}

func deepCloneAny(value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	switch typed := value.(type) {
	case string, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64, complex64, complex128,
		time.Time, json.Number:
		return value, nil
	case map[string]any:
		return deepCloneMetadataMap(typed)
	case []any:
		if typed == nil {
			return []any(nil), nil
		}
		out := make([]any, len(typed))
		for i, item := range typed {
			cloned, errClone := deepCloneAny(item)
			if errClone != nil {
				return nil, fmt.Errorf("index %d: %w", i, errClone)
			}
			out[i] = cloned
		}
		return out, nil
	case map[string]string:
		return maps.Clone(typed), nil
	case map[string]bool:
		return maps.Clone(typed), nil
	case []string:
		return slices.Clone(typed), nil
	case []byte:
		return slices.Clone(typed), nil
	default:
		cloned, errClone := deepCloneReflectValue(reflect.ValueOf(value), nil)
		if errClone != nil {
			return nil, errClone
		}
		return cloned.Interface(), nil
	}
}

func isImmutableReflectType(t reflect.Type) bool {
	if t == nil || t == metadataCloneTimeType {
		return true
	}
	switch t.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128,
		reflect.String:
		return true
	case reflect.Array:
		return isImmutableReflectType(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if !isImmutableReflectType(t.Field(i).Type) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func deepCloneReflectValue(rv reflect.Value, seen map[metadataCloneVisitKey]reflect.Value) (reflect.Value, error) {
	if !rv.IsValid() {
		return rv, nil
	}
	switch rv.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128,
		reflect.String:
		return rv, nil
	case reflect.Interface:
		if rv.IsNil() {
			return rv, nil
		}
		clonedElem, errClone := deepCloneReflectValue(rv.Elem(), seen)
		if errClone != nil {
			return reflect.Value{}, errClone
		}
		out := reflect.New(rv.Type()).Elem()
		if clonedElem.IsValid() {
			out.Set(clonedElem)
		}
		return out, nil
	case reflect.Map:
		if rv.IsNil() {
			return rv, nil
		}
		if rv.Len() == 0 {
			return reflect.MakeMap(rv.Type()), nil
		}
		key := metadataCloneVisitKey{ptr: rv.Pointer(), typ: rv.Type()}
		if seen == nil {
			seen = make(map[metadataCloneVisitKey]reflect.Value)
		} else if existing, ok := seen[key]; ok {
			return existing, nil
		}
		out := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		seen[key] = out
		iter := rv.MapRange()
		for iter.Next() {
			clonedKey, errKey := deepCloneReflectValue(iter.Key(), seen)
			if errKey != nil {
				return reflect.Value{}, errKey
			}
			clonedVal, errVal := deepCloneReflectValue(iter.Value(), seen)
			if errVal != nil {
				return reflect.Value{}, errVal
			}
			out.SetMapIndex(clonedKey, clonedVal)
		}
		return out, nil
	case reflect.Slice:
		if rv.IsNil() {
			return rv, nil
		}
		if rv.Len() == 0 {
			return reflect.MakeSlice(rv.Type(), 0, 0), nil
		}
		key := metadataCloneVisitKey{ptr: rv.Pointer(), typ: rv.Type(), length: rv.Len()}
		if seen == nil {
			seen = make(map[metadataCloneVisitKey]reflect.Value)
		} else if existing, ok := seen[key]; ok {
			return existing, nil
		}
		out := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
		seen[key] = out
		for i := 0; i < rv.Len(); i++ {
			clonedElem, errElem := deepCloneReflectValue(rv.Index(i), seen)
			if errElem != nil {
				return reflect.Value{}, errElem
			}
			out.Index(i).Set(clonedElem)
		}
		return out, nil
	case reflect.Array:
		out := reflect.New(rv.Type()).Elem()
		for i := 0; i < rv.Len(); i++ {
			clonedElem, errElem := deepCloneReflectValue(rv.Index(i), seen)
			if errElem != nil {
				return reflect.Value{}, errElem
			}
			out.Index(i).Set(clonedElem)
		}
		return out, nil
	case reflect.Pointer:
		if rv.IsNil() {
			return rv, nil
		}
		key := metadataCloneVisitKey{ptr: rv.Pointer(), typ: reflect.PointerTo(rv.Type().Elem())}
		if seen == nil {
			seen = make(map[metadataCloneVisitKey]reflect.Value)
		} else if existing, ok := seen[key]; ok {
			return existing.Convert(rv.Type()), nil
		}
		clonedPtr := reflect.New(rv.Type().Elem())
		seen[key] = clonedPtr
		clonedElem, errClone := deepCloneReflectValue(rv.Elem(), seen)
		if errClone != nil {
			return reflect.Value{}, errClone
		}
		clonedPtr.Elem().Set(clonedElem)
		return clonedPtr.Convert(rv.Type()), nil
	case reflect.Struct:
		if rv.Type() == metadataCloneTimeType {
			return rv, nil
		}
		out := reflect.New(rv.Type()).Elem()
		out.Set(rv)
		for i := 0; i < rv.NumField(); i++ {
			field := out.Field(i)
			if field.CanSet() {
				clonedField, errField := deepCloneReflectValue(rv.Field(i), seen)
				if errField != nil {
					return reflect.Value{}, errField
				}
				field.Set(clonedField)
				continue
			}
			fieldSpec := rv.Type().Field(i)
			if !isImmutableReflectType(fieldSpec.Type) {
				return reflect.Value{}, fmt.Errorf("cannot deep-clone struct %s with unexported mutable field %s (%s)", rv.Type(), fieldSpec.Name, fieldSpec.Type)
			}
		}
		return out, nil
	default:
		// Reject reflect.Chan, reflect.Func, reflect.UnsafePointer, and any other unsupported kinds.
		return reflect.Value{}, fmt.Errorf("cannot deep-clone unsupported type %s (%s)", rv.Type(), rv.Kind())
	}
}

func (m *Manager) updateWithAcceptance(ctx context.Context, auth *Auth) (*Auth, bool, error) {
	// Keep validation before state changes so failures leave existing data intact.
	if m == nil {
		return nil, false, fmt.Errorf("auth manager: nil manager")
	}
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return nil, false, fmt.Errorf("auth manager: missing auth id")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlockUpdate := m.updateLocks.lock(auth.ID)
	defer unlockUpdate()
	return m.applyUpdateLocked(ctx, auth)
}

// updateRefreshResult atomically verifies under the per-auth update lock that
// the credential has not been switched to API-key auth or another auth_kind
// before committing an in-flight OAuth refresh outcome.
func (m *Manager) updateRefreshResult(ctx context.Context, base, auth *Auth) (*Auth, bool, error) {
	if m == nil {
		return nil, false, fmt.Errorf("auth manager: nil manager")
	}
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return nil, false, fmt.Errorf("auth manager: missing auth id")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlockUpdate := m.updateLocks.lock(auth.ID)
	defer unlockUpdate()

	m.mu.RLock()
	current, ok := m.auths[auth.ID]
	var currentClone *Auth
	if ok && current != nil {
		currentClone = current.Clone()
	}
	m.mu.RUnlock()
	if !ok || currentClone == nil {
		return nil, false, fmt.Errorf("auth manager: auth not found")
	}
	if currentClone.AuthKind() == AuthKindAPIKey || (base != nil && currentClone.AuthKind() != base.AuthKind()) {
		return currentClone, false, nil
	}
	return m.applyUpdateLocked(ctx, auth)
}

func (m *Manager) applyUpdateLocked(ctx context.Context, auth *Auth) (*Auth, bool, error) {
	now := time.Now().UTC()

	m.mu.Lock()
	current, ok := m.auths[auth.ID]
	if !ok || current == nil {
		m.mu.Unlock()
		return nil, false, fmt.Errorf("auth manager: auth not found")
	}
	if auth.StateVersion > 0 && current.StateVersion > 0 && auth.StateVersion < current.StateVersion {
		currentSnapshot := current.Clone()
		m.mu.Unlock()
		return currentSnapshot, false, nil
	}
	next := auth.Clone()
	if strings.TrimSpace(next.FileName) == "" {
		next.FileName = current.FileName
	}
	if next.Storage == nil {
		next.Storage = current.Storage
	}
	if next.Runtime == nil {
		next.Runtime = current.Runtime
	}
	next.Success = current.Success
	next.Failed = current.Failed
	next.recentRequests = current.recentRequests
	next.indexAssigned = current.indexAssigned
	if next.CreatedAt.IsZero() {
		next.CreatedAt = current.CreatedAt
	}
	next.UpdatedAt = now
	next.EnsureIndex()
	m.mu.Unlock()

	accepted, errPersist := m.persistLocked(ctx, next, false)
	if errPersist != nil || !accepted {
		if errPersist != nil {
			return nil, false, errPersist
		}
		authoritative, errAuthoritative := m.adoptAuthoritativeAuthLocked(ctx, next.ID)
		if errAuthoritative != nil {
			return nil, false, errAuthoritative
		}
		return authoritative, false, nil
	}

	m.mu.Lock()
	latest := m.auths[next.ID]
	if latest == nil {
		m.mu.Unlock()
		return nil, false, fmt.Errorf("auth manager: auth not found")
	}
	if next.StateVersion > 0 && latest.StateVersion > next.StateVersion {
		latestSnapshot := latest.Clone()
		m.mu.Unlock()
		return latestSnapshot, false, nil
	}
	prevIndex := strings.TrimSpace(latest.Index)
	newIndex := strings.TrimSpace(next.Index)
	m.auths[next.ID] = next
	if m.indexAuth != nil {
		if prevIndex != "" && prevIndex != newIndex {
			if indexed := m.indexAuth[prevIndex]; indexed != nil && indexed.ID == next.ID {
				delete(m.indexAuth, prevIndex)
			}
		}
		if newIndex != "" {
			m.indexAuth[newIndex] = next
		}
	}
	m.mu.Unlock()
	m.scheduler.upsertAuth(next)
	m.queueRefreshReschedule(next.ID)
	return next.Clone(), true, nil
}

// persist persists the value.
func (m *Manager) persist(ctx context.Context, auth *Auth) error {
	if m == nil || auth == nil {
		return nil
	}
	unlockUpdate := m.updateLocks.lock(auth.ID)
	defer unlockUpdate()
	persisted := auth
	m.mu.RLock()
	if current := m.auths[auth.ID]; current != nil {
		persisted = current.Clone()
	} else {
		persisted = nil
	}
	m.mu.RUnlock()
	// Local runtime state from a projection is not a complete credential.
	if persisted != nil && persisted.RuntimeProjection {
		return nil
	}
	accepted, errPersist := m.persistLocked(ctx, persisted, true)
	if errPersist != nil || accepted {
		return errPersist
	}
	_, errAuthoritative := m.adoptAuthoritativeAuthLocked(ctx, auth.ID)
	return errAuthoritative
}

func (m *Manager) persistLocked(ctx context.Context, auth *Auth, synchronizeCurrent bool) (bool, error) {
	if m == nil {
		return true, nil
	}
	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	return m.persistWithStore(ctx, store, auth, synchronizeCurrent)
}

func (m *Manager) persistQueued(ctx context.Context, auth *Auth) error {
	if m == nil || auth == nil {
		return nil
	}
	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	if _, versioned := store.(StateVersionSaver); !versioned {
		return m.persist(ctx, auth)
	}

	unlockUpdate := m.updateLocks.lock(auth.ID)
	persisted := auth
	m.mu.RLock()
	if current := m.auths[auth.ID]; current != nil {
		persisted = current.Clone()
	} else {
		persisted = nil
	}
	m.mu.RUnlock()
	unlockUpdate()

	// An index reload may replace a full auth after its result was queued.
	if persisted != nil && persisted.RuntimeProjection {
		return nil
	}
	accepted, errPersist := m.persistWithStore(ctx, store, persisted, true)
	if errPersist != nil || accepted {
		return errPersist
	}
	_, errAuthoritative := m.adoptAuthoritativeAuth(ctx, auth.ID)
	return errAuthoritative
}

func (m *Manager) persistWithStore(ctx context.Context, store Store, auth *Auth, synchronizeCurrent bool) (bool, error) {
	if m == nil || store == nil || auth == nil {
		return true, nil
	}
	if shouldSkipPersist(ctx) {
		return true, nil
	}
	if auth.Attributes != nil {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(auth.Attributes["source"])), "config:") {
			return true, nil
		}
		if strings.EqualFold(strings.TrimSpace(auth.Attributes["runtime_only"]), "true") {
			return true, nil
		}
	}
	if auth.Disabled {
		// Keep disabled auth entries persisted to disk too, consistent with CPA.
	}
	if auth.RuntimeProjection {
		return false, ErrRuntimeProjectionPersist
	}
	if auth.Metadata == nil && auth.Storage == nil {
		return true, nil
	}
	if versionedStore, ok := store.(StateVersionSaver); ok {
		previousVersion := auth.StateVersion
		persisted := auth.Clone()
		_, stateVersion, errSave := versionedStore.SaveWithStateVersion(ctx, persisted)
		if errSave != nil {
			return false, errSave
		}
		if stateVersion <= 0 {
			return false, nil
		}
		auth.StateVersion = stateVersion
		auth.CredentialIdentityVersion = persisted.CredentialIdentityVersion
		if !synchronizeCurrent {
			return true, nil
		}
		m.mu.Lock()
		if current := m.auths[auth.ID]; current != nil {
			if current == auth || current.StateVersion == previousVersion {
				current.StateVersion = stateVersion
				current.CredentialIdentityVersion = persisted.CredentialIdentityVersion
			}
		}
		m.mu.Unlock()
		return true, nil
	}
	_, errSave := store.Save(ctx, auth)
	return errSave == nil, errSave
}

func (m *Manager) adoptAuthoritativeAuth(ctx context.Context, authID string) (*Auth, error) {
	if m == nil {
		return nil, fmt.Errorf("auth manager: nil manager")
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return nil, fmt.Errorf("auth manager: missing auth id")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlockUpdate := m.updateLocks.lock(authID)
	defer unlockUpdate()
	return m.adoptAuthoritativeAuthLocked(ctx, authID)
}

func (m *Manager) adoptAuthoritativeAuthLocked(ctx context.Context, authID string) (*Auth, error) {
	m.mu.RLock()
	resolver := m.fullResolver
	m.mu.RUnlock()
	if resolver == nil {
		return nil, fmt.Errorf("auth manager: authoritative resolver is unavailable after rejecting stale auth %s", authID)
	}

	authoritative, errResolve := resolver.GetFullAuth(ctx, authID)
	if errResolve != nil {
		if errors.Is(errResolve, ErrFullAuthNotFound) {
			m.removeAuthLocked(authID)
			m.reconcileRegistryModelStatesLocked(authID)
			return nil, fmt.Errorf("auth manager: authoritative auth %s no longer exists", authID)
		}
		return nil, fmt.Errorf("auth manager: load authoritative auth %s: %w", authID, errResolve)
	}
	if authoritative == nil {
		m.removeAuthLocked(authID)
		m.reconcileRegistryModelStatesLocked(authID)
		return nil, fmt.Errorf("auth manager: authoritative auth %s is unavailable", authID)
	}
	authoritative.ID = authID
	authoritative.EnsureIndex()

	m.mu.Lock()
	current := m.auths[authID]
	if current != nil && authoritative.StateVersion > 0 && current.StateVersion > authoritative.StateVersion {
		currentSnapshot := current.Clone()
		m.mu.Unlock()
		return currentSnapshot, nil
	}
	if authoritative.CreatedAt.IsZero() && current != nil {
		authoritative.CreatedAt = current.CreatedAt
	}
	previousIndex := ""
	if current != nil {
		previousIndex = strings.TrimSpace(current.Index)
		MergePersistedCredentialFeedback(authoritative, current, time.Now())
		m.adoptPersistedCredentialLocked(current, authoritative)
		current.ModelStates = authoritative.ModelStates
		authoritative = current
	}
	newIndex := strings.TrimSpace(authoritative.Index)
	if m.auths == nil {
		m.auths = make(map[string]*Auth)
	}
	if m.indexAuth == nil {
		m.indexAuth = make(map[string]*Auth)
	}
	m.auths[authID] = authoritative
	if previousIndex != "" && previousIndex != newIndex {
		if indexed := m.indexAuth[previousIndex]; indexed != nil && indexed.ID == authID {
			delete(m.indexAuth, previousIndex)
		}
	}
	if newIndex != "" {
		m.indexAuth[newIndex] = authoritative
	}
	m.mu.Unlock()
	m.scheduler.upsertAuth(authoritative)
	m.reconcileRegistryModelStatesLocked(authID)
	m.queueRefreshReschedule(authID)
	return authoritative.Clone(), nil
}

func (m *Manager) removeAuthLocked(authID string) {
	m.mu.Lock()
	auth := m.auths[authID]
	if auth != nil {
		if index := strings.TrimSpace(auth.Index); index != "" {
			if indexed := m.indexAuth[index]; indexed != nil && indexed.ID == authID {
				delete(m.indexAuth, index)
			}
		}
	}
	delete(m.auths, authID)
	loop := m.refreshLoop
	m.mu.Unlock()
	m.modelAliasHints.replace(authID, nil)
	if m.scheduler != nil {
		m.scheduler.removeAuth(authID)
	}
	if loop != nil {
		loop.remove(authID)
	}
	if invalidator, ok := m.selector.(interface{ InvalidateAuth(string) }); ok {
		invalidator.InvalidateAuth(authID)
	}
}

// enqueueResultPersist queues runtime result state for background persistence.
func (m *Manager) enqueueResultPersist(ctx context.Context, auth *Auth) {
	authID, schedule := m.stageResultPersist(ctx, auth)
	if schedule {
		m.scheduleResultPersist(authID)
	}
}

// stageResultPersist publishes the latest snapshot before scheduling database
// work so configuration fencing can observe it without racing the worker.
func (m *Manager) stageResultPersist(ctx context.Context, auth *Auth) (string, bool) {
	// Projection metadata is scheduling input, not permission to save a full
	// record. Shared transitions still use StateMutator on authoritative rows.
	if m == nil || m.store == nil || auth == nil || auth.RuntimeProjection {
		return "", false
	}
	if shouldSkipPersist(ctx) {
		return "", false
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return "", false
	}

	m.resultPersistMu.Lock()
	if m.resultPersistClosed {
		m.resultPersistMu.Unlock()
		return "", false
	}
	if m.resultPersistPending == nil {
		m.resultPersistPending = make(map[string]*Auth)
	}
	if m.resultPersistActive == nil {
		m.resultPersistActive = make(map[string]struct{})
	}
	if m.cooldownFencePending == nil {
		m.cooldownFencePending = make(map[string]struct{})
	}
	m.resultPersistPending[authID] = auth.Clone()
	_, active := m.resultPersistActive[authID]
	if !active {
		m.resultPersistActive[authID] = struct{}{}
	}
	m.resultPersistMu.Unlock()
	return authID, !active
}

func (m *Manager) scheduleResultPersist(authID string) {
	if m == nil || strings.TrimSpace(authID) == "" {
		return
	}
	m.startResultPersistWorkers()
	m.resultPersistMu.Lock()
	if m.resultPersistClosed {
		m.resultPersistMu.Unlock()
		return
	}
	if _, active := m.resultPersistActive[authID]; active && m.resultPersistPending[authID] != nil {
		m.resultPersistQueue = append(m.resultPersistQueue, authID)
		m.resultPersistCond.Signal()
	}
	m.resultPersistMu.Unlock()
}

func (m *Manager) startResultPersistWorkers() {
	if m == nil {
		return
	}
	m.resultPersistOnce.Do(func() {
		m.resultPersistMu.Lock()
		if m.resultPersistClosed {
			m.resultPersistMu.Unlock()
			return
		}
		if m.resultPersistCond == nil {
			m.resultPersistCond = sync.NewCond(&m.resultPersistMu)
		}
		workerCount := m.resultPersistWorkers
		if workerCount <= 0 {
			workerCount = defaultResultPersistWorkers
		}
		m.resultPersistWG.Add(workerCount)
		m.resultPersistMu.Unlock()

		for worker := 0; worker < workerCount; worker++ {
			go func() {
				defer m.resultPersistWG.Done()
				m.runResultPersistWorker()
			}()
		}
	})
}

// runResultPersistWorker persists queued snapshots while bounding database
// concurrency across auth IDs.
func (m *Manager) runResultPersistWorker() {
	for {
		m.resultPersistMu.Lock()
		for len(m.resultPersistQueue) == 0 && !m.resultPersistClosed {
			m.resultPersistCond.Wait()
		}
		if m.resultPersistClosed {
			m.resultPersistMu.Unlock()
			return
		}
		authID := m.resultPersistQueue[0]
		m.resultPersistQueue[0] = ""
		m.resultPersistQueue = m.resultPersistQueue[1:]
		auth := m.resultPersistPending[authID]
		if auth == nil {
			delete(m.resultPersistActive, authID)
			m.resultPersistMu.Unlock()
			continue
		}
		delete(m.resultPersistPending, authID)
		persistTimeout := m.resultPersistTimeout
		if persistTimeout <= 0 {
			persistTimeout = defaultResultPersistTimeout
		}
		retryBackoff := m.resultPersistRetryBackoff
		if retryBackoff <= 0 {
			retryBackoff = defaultResultPersistRetryBackoff
		}
		persistParent := m.resultPersistCtx
		if persistParent == nil {
			persistParent = context.Background()
		}
		m.resultPersistMu.Unlock()

		persistCtx, cancelPersist := context.WithTimeout(persistParent, persistTimeout)
		errPersist := m.persistQueued(persistCtx, auth)
		cancelPersist()
		if errPersist == nil {
			m.resultPersistMu.Lock()
			if m.resultPersistClosed {
				delete(m.resultPersistPending, authID)
				delete(m.resultPersistActive, authID)
				m.resultPersistMu.Unlock()
				continue
			}
			if m.resultPersistPending[authID] != nil {
				m.resultPersistQueue = append(m.resultPersistQueue, authID)
				m.resultPersistCond.Signal()
			} else {
				delete(m.resultPersistActive, authID)
			}
			m.resultPersistMu.Unlock()
			continue
		}

		m.resultPersistMu.Lock()
		if m.resultPersistClosed {
			delete(m.resultPersistPending, authID)
			delete(m.resultPersistActive, authID)
			m.resultPersistMu.Unlock()
			continue
		}
		if m.resultPersistPending[authID] == nil {
			m.resultPersistPending[authID] = auth
		}
		retryAuthID := authID
		var retryTimer *time.Timer
		retryTimer = time.AfterFunc(retryBackoff, func() {
			m.resultPersistMu.Lock()
			defer m.resultPersistMu.Unlock()
			if current := m.resultPersistRetryTimers[retryAuthID]; current != retryTimer {
				return
			}
			delete(m.resultPersistRetryTimers, retryAuthID)
			if m.resultPersistClosed {
				return
			}
			if _, active := m.resultPersistActive[retryAuthID]; !active {
				return
			}
			if m.resultPersistPending[retryAuthID] == nil {
				delete(m.resultPersistActive, retryAuthID)
				return
			}
			m.resultPersistQueue = append(m.resultPersistQueue, retryAuthID)
			m.resultPersistCond.Signal()
		})
		if m.resultPersistRetryTimers == nil {
			m.resultPersistRetryTimers = make(map[string]*time.Timer)
		}
		if previous := m.resultPersistRetryTimers[retryAuthID]; previous != nil {
			previous.Stop()
		}
		m.resultPersistRetryTimers[retryAuthID] = retryTimer
		m.resultPersistMu.Unlock()

		log.WithFields(log.Fields{
			"auth":        authID,
			"retry_after": retryBackoff,
		}).WithError(errPersist).Warn("auth manager: background result persistence failed")
	}
}

// flushResultPersistQueue schedules queued auth IDs that have no active work.
// It is kept as a recovery hook for callers that restore queue state directly.
func (m *Manager) flushResultPersistQueue() {
	if m == nil {
		return
	}
	m.startResultPersistWorkers()
	m.resultPersistMu.Lock()
	if m.resultPersistClosed {
		m.resultPersistMu.Unlock()
		return
	}
	if m.resultPersistActive == nil {
		m.resultPersistActive = make(map[string]struct{})
	}
	for authID := range m.resultPersistPending {
		if _, active := m.resultPersistActive[authID]; active {
			continue
		}
		m.resultPersistActive[authID] = struct{}{}
		m.resultPersistQueue = append(m.resultPersistQueue, authID)
		m.resultPersistCond.Signal()
	}
	m.resultPersistMu.Unlock()
}

// List returns the available entries.
func (m *Manager) List() []*Auth {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Auth, 0, len(m.auths))
	for _, a := range m.auths {
		if a == nil {
			continue
		}
		out = append(out, a.Clone())
	}
	return out
}

// CredentialEnabled checks routing eligibility without copying the credential.
func (m *Manager) CredentialEnabled(id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a := m.auths[id]
	return a != nil && !a.Disabled && a.Status != StatusDisabled
}

// ListByProvider returns snapshots only for credentials from the specified provider.
func (m *Manager) ListByProvider(provider string) []*Auth {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*Auth
	for _, auth := range m.auths {
		if auth != nil && auth.Provider == provider {
			out = append(out, auth.Clone())
		}
	}
	return out
}

// GetByID returns a by id.
func (m *Manager) GetByID(id string) (*Auth, bool) {
	if m == nil {
		return nil, false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false
	}
	m.mu.RLock()
	a := m.auths[id]
	m.mu.RUnlock()
	if a == nil {
		return nil, false
	}
	return a.Clone(), true
}

// GetByIndex returns a by index.
func (m *Manager) GetByIndex(index string) (*Auth, bool) {
	if m == nil {
		return nil, false
	}
	index = strings.TrimSpace(index)
	if index == "" {
		return nil, false
	}
	m.mu.RLock()
	a := m.indexAuth[index]
	m.mu.RUnlock()
	if a == nil {
		return nil, false
	}
	return a.Clone(), true
}

// RefreshSchedulerEntry refreshes refresh scheduler entry.
func (m *Manager) RefreshSchedulerEntry(authID string) {
	if m == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}

	unlockUpdate := m.updateLocks.lock(authID)
	defer unlockUpdate()
	m.mu.RLock()
	scheduler := m.scheduler
	auth := m.auths[authID]
	if auth != nil {
		auth = auth.Clone()
	}
	m.mu.RUnlock()
	if scheduler == nil {
		return
	}
	if auth == nil {
		scheduler.removeAuth(authID)
		return
	}
	scheduler.upsertAuth(auth)
}

// ReconcileRegistryModelStates aligns the derived model registry with the
// authoritative scheduler state held by this Home instance.
func (m *Manager) ReconcileRegistryModelStates(_ context.Context, authID string) {
	if m == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}

	// Keep registry effects ordered with publication for this auth. A result or
	// cooldown mutation may finish after a newer Update or Delete, so derive the
	// registry state from the current manager snapshot.
	unlockUpdate := m.updateLocks.lock(authID)
	defer unlockUpdate()
	m.reconcileRegistryModelStatesLocked(authID)
}

func (m *Manager) reconcileRegistryModelStatesLocked(authID string) {
	m.mu.RLock()
	auth := m.auths[authID]
	if auth != nil {
		auth = auth.Clone()
	}
	m.mu.RUnlock()
	if auth == nil {
		registry.GetGlobalRegistry().UnregisterClient(authID)
		return
	}

	modelRegistry := registry.GetGlobalRegistry()
	if auth.Disabled || auth.Status == StatusDisabled {
		// Disabled credentials have no registry binding. Reconciling their sparse
		// model states would attach ghost availability state to another client.
		modelRegistry.UnregisterClient(auth.ID)
		return
	}

	// Registry IDs are client-visible route models, while execution state is
	// keyed by the credential-specific upstream model. Keep both so aliases and
	// credential prefixes reconcile against the same state used by Dispatch.
	now := time.Now()
	authForAvailability := m.effectiveAvailabilityAuth(auth, now)
	models := make(map[string]string, len(authForAvailability.ModelStates))
	for model := range authForAvailability.ModelStates {
		if model = canonicalModelKey(model); model != "" {
			models[model] = model
		}
	}
	for _, model := range modelRegistry.GetModelsForClient(auth.ID) {
		if model == nil {
			continue
		}
		registryModel := strings.TrimSpace(model.ID)
		if registryModel == "" {
			continue
		}
		stateModel := canonicalModelKey(registryModel)
		if resolved := m.resolveDispatchModel(authForAvailability, registryModel); resolved.Key != "" {
			stateModel = resolved.Key
		}
		models[registryModel] = stateModel
	}

	for registryModel, stateModel := range models {
		stateModel, blocked, reason, _ := dispatchModelBlockStatus(authForAvailability, stateModel, registryModel, now)
		if blocked && reason == blockReasonCooldown {
			modelRegistry.SetModelQuotaExceeded(auth.ID, registryModel)
		} else {
			modelRegistry.ClearModelQuotaExceeded(auth.ID, registryModel)
		}

		if !blocked || !shouldSuspendRegistryModel(authForAvailability, stateModel, reason) {
			modelRegistry.ResumeClientModel(auth.ID, registryModel)
			continue
		}
		suspendReason := "unavailable"
		switch reason {
		case blockReasonCooldown:
			suspendReason = "quota"
		case blockReasonDisabled:
			suspendReason = "disabled"
		default:
			if state := authForAvailability.ModelStates[stateModel]; state != nil && strings.TrimSpace(state.StatusMessage) != "" {
				suspendReason = strings.TrimSpace(state.StatusMessage)
			}
		}
		modelRegistry.SuspendClientModel(auth.ID, registryModel, suspendReason)
	}
}

func shouldSuspendRegistryModel(auth *Auth, model string, reason blockReason) bool {
	switch reason {
	case blockReasonCooldown, blockReasonDisabled:
		return true
	}
	if auth == nil {
		return false
	}
	state := auth.ModelStates[canonicalModelKey(model)]
	if state == nil {
		return false
	}
	if isModelSupportResultError(state.LastError) || isForceCooldownResultError(state.LastError) {
		return true
	}
	switch statusCodeFromResult(state.LastError) {
	case http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound:
		return true
	default:
		return false
	}
}

// ensureRequestedModelMetadata ensures a requested model metadata.
func ensureRequestedModelMetadata(opts Options, requestedModel string) Options {
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return opts
	}
	if opts.Metadata == nil {
		opts.Metadata = map[string]any{RequestedModelMetadataKey: requestedModel}
		return opts
	}
	if _, exists := opts.Metadata[RequestedModelMetadataKey]; !exists {
		opts.Metadata[RequestedModelMetadataKey] = requestedModel
	}
	return opts
}

// isBuiltInSelector reports whether built in selector.
func isBuiltInSelector(selector Selector) bool {
	switch selector.(type) {
	case *FillFirstSelector, *RoundRobinSelector:
		return true
	default:
		return false
	}
}

// selectionArgForSelector returns a selection arg for selector.
func selectionArgForSelector(selector Selector, routeModel string) string {
	if _, weighted := selector.(*WeightedRoundRobinSelector); weighted || isBuiltInSelector(selector) {
		return ""
	}
	return routeModel
}

type dispatchCandidate struct {
	auth             *Auth
	availabilityAuth *Auth
	providerKey      string
	upstreamModel    string
	upstreamKey      string
	forceMapping     bool
	originalAlias    string
}

type dispatchAvailabilitySummary struct {
	now             time.Time
	total           int
	cooldownCount   int
	earliest        time.Time
	requestRetry    int
	hasRequestRetry bool
}

func isDispatchRetryRoundCooldown(auth *Auth, model string, now time.Time) bool {
	if auth == nil || strings.TrimSpace(model) == "" || len(auth.ModelStates) == 0 {
		return false
	}
	state := auth.ModelStates[model]
	if state == nil {
		state = auth.ModelStates[canonicalModelKey(model)]
	}
	if state == nil || !state.Unavailable || state.NextRetryAfter.IsZero() || !state.NextRetryAfter.After(now) {
		return false
	}
	if state.LastError == nil {
		return state.Quota.Exceeded
	}
	switch statusCodeFromResult(state.LastError) {
	case http.StatusForbidden,
		http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func classifyDispatchAvailability(auth *Auth, blockedModel string, blocked bool, reason blockReason, next time.Time, now time.Time) (bool, blockReason, time.Time) {
	if !blocked {
		return true, blockReasonNone, time.Time{}
	}

	// Account quotas and retry windows also block models that have no failure
	// state of their own. Preserve their deadline so CPA can wait and retry.
	if reason == blockReasonCooldown && auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		return false, reason, next
	}
	if (reason == blockReasonCooldown || reason == blockReasonOther) && !RefreshBlocksDispatch(auth) &&
		hasActiveCredentialRetry(auth.CredentialCooldowns, now) {
		return false, blockReasonCooldown, next
	}

	// Dispatch retry rounds may wait for transient upstream failures without
	// exposing those failures as quota state to the model registry.
	retryRoundCooldown := isDispatchRetryRoundCooldown(auth, blockedModel, now)
	if reason == blockReasonCooldown && !retryRoundCooldown {
		reason = blockReasonOther
	} else if reason == blockReasonOther && retryRoundCooldown {
		reason = blockReasonCooldown
	}
	return false, reason, next
}

// dispatchModelBlockStatus preserves the upstream-first check and legacy route fallback.
// Published-route providers only check source state (including any legacy
// unqualified source key) so rebinding an alias never inherits another source's cooldown.
// Returning the checked model lets diagnostics identify the state that blocks dispatch.
func dispatchModelBlockStatus(auth *Auth, resolvedModel, routeModel string, now time.Time) (string, bool, blockReason, time.Time) {
	keys := credentialModelKeys(auth, resolvedModel, routeModel)
	blockedModel := keys.Current
	blocked, reason, next := isAuthBlockedForModel(auth, blockedModel, now)
	if !blocked && keys.RouteFallback != "" {
		blockedModel = keys.RouteFallback
		blocked, reason, next = isAuthBlockedForModel(auth, blockedModel, now)
	}
	return blockedModel, blocked, reason, next
}

func dispatchAvailabilityForModel(auth *Auth, resolvedModel, routeModel string, now time.Time) (bool, blockReason, time.Time) {
	blockedModel, blocked, reason, next := dispatchModelBlockStatus(auth, resolvedModel, routeModel, now)
	return classifyDispatchAvailability(auth, blockedModel, blocked, reason, next, now)
}

func (m *Manager) buildDispatchCandidate(auth *Auth, providerKey, routeModel, credentialPolicy string, now time.Time) (dispatchCandidate, bool, blockReason, time.Time) {
	authForResolution := auth
	if auth != nil && strings.TrimSpace(auth.Provider) == "" {
		normalizedProvider := strings.ToLower(strings.TrimSpace(providerKey))
		if normalizedProvider != "" && normalizedProvider != "mixed" {
			authCopy := *auth
			authCopy.Provider = normalizedProvider
			authForResolution = &authCopy
		}
	}
	if !credentialPolicyAllows(credentialPolicy, authForResolution) {
		return dispatchCandidate{}, false, blockReasonOther, time.Time{}
	}
	resolved := m.resolveDispatchModel(authForResolution, routeModel)
	if strings.TrimSpace(resolved.Model) == "" {
		return dispatchCandidate{}, false, blockReasonOther, time.Time{}
	}
	authForAvailability := m.effectiveAvailabilityAuth(auth, now)
	available, reason, next := dispatchAvailabilityForModel(authForAvailability, resolved.Key, routeModel, now)
	if !available {
		return dispatchCandidate{}, false, reason, next
	}
	return dispatchCandidate{
		auth:             auth,
		availabilityAuth: authForAvailability,
		providerKey:      providerKey,
		upstreamModel:    resolved.Model,
		upstreamKey:      resolved.Key,
		forceMapping:     resolved.ForceMapping,
		originalAlias:    resolved.OriginalAlias,
	}, true, blockReasonNone, time.Time{}
}

// effectiveAvailabilityAuth applies the current cooling policy to a scheduling
// view without mutating the full credential returned to the executor. This
// keeps disable-cooling effective even while persisted cleanup is retrying.
func (m *Manager) effectiveAvailabilityAuth(auth *Auth, now time.Time) *Auth {
	if auth == nil {
		return nil
	}
	if m.quotaCooldownDisabledForAuth(auth) {
		if !hasDisabledCooldownState(auth, now) {
			return auth
		}
	} else if !m.needsDevinQuotaRescope(auth, now) {
		return auth
	}
	effective := auth.Clone()
	m.applyCoolingPolicy(effective, now)
	return effective
}

func dispatchUnavailableError(routeModel, provider string, total int, cooldownCount int, earliest time.Time, now time.Time) error {
	if total == 0 {
		return &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	if cooldownCount == total && !earliest.IsZero() {
		providerForError := provider
		if providerForError == "mixed" {
			providerForError = ""
		}
		resetIn := earliest.Sub(now)
		if resetIn < 0 {
			resetIn = 0
		}
		return newModelCooldownError(routeModel, providerForError, resetIn)
	}
	return &Error{Code: "auth_unavailable", Message: "no auth available"}
}

// useSchedulerFastPath reports whether use scheduler fast path.
func (m *Manager) useSchedulerFastPath() bool {
	if m == nil || m.scheduler == nil {
		return false
	}
	m.mu.RLock()
	selector := m.selector
	m.mu.RUnlock()
	return isBuiltInSelector(selector)
}

// Dispatch processes dispatch.
func (m *Manager) Dispatch(ctx context.Context, providers []string, requestedModel string, opts Options) (*DispatchDecision, error) {
	selectionReturned := false
	defer func() {
		if !selectionReturned {
			opts.SessionAffinity.Finish(false)
		}
	}()
	// Build the candidate view before applying availability rules.
	if m == nil {
		return nil, &Error{Code: "provider_not_found", Message: "manager is nil"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	normalizedProviders := normalizeProviderKeys(providers)
	if len(normalizedProviders) == 0 {
		return nil, &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	// Home session bindings have a stable cross-provider scope. Keep it
	// separate from the current provider set used for selection and accounting.
	opts.SessionAffinityScope = "mixed"
	providerForSelector := "mixed"
	if len(normalizedProviders) == 1 {
		providerForSelector = normalizedProviders[0]
	}
	requestedProviders := normalizedProviders
	if len(opts.ExcludedProviders) > 0 {
		excluded := normalizeProviderKeys(opts.ExcludedProviders)
		eligible := make([]string, 0, len(normalizedProviders))
		for _, provider := range normalizedProviders {
			if !containsProvider(excluded, provider) {
				eligible = append(eligible, provider)
			}
		}
		normalizedProviders = eligible
	}
	if len(normalizedProviders) == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no provider available"}
	}
	providers = normalizedProviders

	routeModel := strings.TrimSpace(requestedModel)
	opts = ensureRequestedModelMetadata(opts, routeModel)
	defaultRequestRetry := 0
	if cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config); cfg != nil && cfg.RequestRetry > 0 {
		defaultRequestRetry = cfg.RequestRetry
	}
	opts = withRequestRetryDispatchMetadata(opts, requestRetryRoundFromOptions(opts), defaultRequestRetry)
	retryRound := requestRetryRoundFromOptions(opts)
	credentialPolicy := credentialPolicyFromOptions(opts)
	if normalizedPolicy, okPolicy := sdk.NormalizeCredentialPolicy(credentialPolicy); !okPolicy {
		return nil, &Error{Code: "unsupported_credential_policy", Message: "unsupported credential policy " + strconv.Quote(credentialPolicy)}
	} else {
		credentialPolicy = normalizedPolicy
	}
	allowedModelIDs := allowedModelIDsFromOptions(opts)
	excludedAuthIDs := excludedAuthIDsFromOptions(opts)
	routeKey := canonicalModelKey(routeModel)
	if !modelAllowedByID(routeKey, allowedModelIDs) {
		return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	// Admission exclusions fence this attempt, not the request's future retry rounds.
	// Keep API-key, model, pin, provider and credential-policy restrictions intact.
	retryBudgetOpts := opts
	if len(excludedConcurrencyCandidatesFromOptions(opts)) > 0 {
		retryBudgetOpts.Metadata = cloneAnyMap(opts.Metadata)
		delete(retryBudgetOpts.Metadata, ExcludedConcurrencyCandidatesMetadataKey)
	}
	retrySummary := m.summarizeDispatchAvailability(providers, routeModel, retryBudgetOpts, nil, defaultRequestRetry)
	requestRetry := retrySummary.requestRetry
	if !retrySummary.hasRequestRetry || requestRetry < 0 {
		requestRetry = 0
	}

	if !m.hasPluginScheduler() && m.useSchedulerFastPath() {
		tried := cloneAuthIDSet(excludedAuthIDs)
		for {
			auth, providerKey, errPick := m.scheduler.pickMixed(ctx, providers, routeModel, opts, tried)
			if errPick != nil {
				return nil, m.finalizeDispatchUnavailableError(errPick, providers, routeModel, opts, excludedAuthIDs, tried, nil, defaultRequestRetry)
			}
			if auth == nil {
				return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
			}
			tried[auth.ID] = struct{}{}

			fullAuth, okFull, errFull := m.resolveFullDispatchAuth(ctx, auth)
			if errFull != nil {
				return nil, errFull
			}
			if !okFull {
				continue
			}

			fullProviderKey := strings.ToLower(strings.TrimSpace(fullAuth.Provider))
			if fullProviderKey == "" {
				fullProviderKey = providerKey
			}
			fullCandidate, okCandidate, _, _ := m.buildDispatchCandidate(fullAuth, fullProviderKey, routeModel, credentialPolicy, time.Now())
			if !okCandidate || !sdk.RequestRetryRoundAllowed(fullAuth, retryRound, defaultRequestRetry) || concurrencyCandidateExcluded(opts, fullAuth.ID, fullCandidate.upstreamKey) {
				continue
			}
			upstream := strings.TrimSpace(fullCandidate.upstreamModel)
			if upstream == "" {
				upstream = routeModel
			}
			return &DispatchDecision{
				Auth:          fullAuth.Clone(),
				Provider:      fullProviderKey,
				UpstreamModel: upstream,
				RequestRetry:  requestRetry,
				PooledModels:  false,
				ForceMapping:  fullCandidate.forceMapping,
				OriginalAlias: fullCandidate.originalAlias,
			}, nil
		}
	}

	allowPinnedAccounting := !m.hasPluginScheduler()
	unpinnedAllowedAuthIDs := unpinnedAllowedAuthIDsFromOptions(opts)
	allowedAuthIDs := allowedAuthIDsFromOptions(opts)
	pinnedAuthID := pinnedAuthIDFromOptions(opts)
	registryRef := registry.GetGlobalRegistry()

	tried := cloneAuthIDSet(excludedAuthIDs)
	for {
		opts.SessionAffinity.Reset()
		now := time.Now()
		m.mu.RLock()
		selector := m.selector
		affinity, _ := selector.(*SessionAffinitySelector)
		pluginScheduler := m.pluginScheduler
		// Match CPA eligibility before priority scoping, independently of plugin accounting.
		weighted := isWeightedSelector(selector)
		trackPinnedAccounting := pinnedAuthID != "" && allowPinnedAccounting && weighted
		dispatchCandidates := make([]dispatchCandidate, 0, len(m.auths))
		availableAuths := make([]*Auth, 0, len(m.auths))
		var transientAuthIDs map[string]struct{}
		if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity.rebindMode(routeModel) == "quota" {
			transientAuthIDs = make(map[string]struct{})
		}
		var accountingAuths []*Auth
		if trackPinnedAccounting {
			accountingAuths = make([]*Auth, 0, len(m.auths))
		}
		totalCandidates := 0
		cooldownCount := 0
		var earliest time.Time
		for _, candidate := range m.auths {
			if candidate == nil || candidate.Disabled {
				continue
			}
			if weighted && authWeight(candidate) <= 0 {
				continue
			}
			if !authAllowedByID(candidate.ID, unpinnedAllowedAuthIDs) {
				continue
			}
			if !trackPinnedAccounting && !authAllowedByID(candidate.ID, allowedAuthIDs) {
				continue
			}
			providerKey := strings.ToLower(strings.TrimSpace(candidate.Provider))
			if providerKey == "" {
				continue
			}
			if !containsProvider(requestedProviders, providerKey) {
				continue
			}
			// Published credentials resolve the exact route against their own catalog below.
			if routeKey != "" && !sdk.UsesPublishedCredentialModels(providerKey) && (registryRef == nil || !registryRef.ClientSupportsModel(candidate.ID, routeKey)) {
				continue
			}
			pinnedAllowed := authAllowedByID(candidate.ID, allowedAuthIDs)
			if transientAuthIDs != nil && pinnedAllowed && credentialPolicyAllows(credentialPolicy, candidate) {
				resolved := m.resolveDispatchModel(candidate, routeModel)
				if resolved.Model != "" {
					availabilityAuth := m.effectiveAvailabilityAuth(candidate, now)
					blockedModel, _, _, _ := dispatchModelBlockStatus(availabilityAuth, resolved.Key, routeModel, now)
					if !sessionAffinityQuotaBlocked(ctx, availabilityAuth, blockedModel, now, opts.Headers) {
						transientAuthIDs[candidate.ID] = struct{}{}
					}
				}
			}
			// Pool pauses constrain selection, not protection of a healthy binding.
			if !containsProvider(normalizedProviders, providerKey) {
				continue
			}
			// Retry limits constrain this attempt, not the session binding lifetime.
			if !sdk.RequestRetryRoundAllowed(candidate, retryRound, defaultRequestRetry) {
				continue
			}
			if _, excluded := tried[strings.TrimSpace(candidate.ID)]; excluded {
				continue
			}
			if pinnedAllowed {
				totalCandidates++
			}
			dispatchCandidate, okCandidate, reason, next := m.buildDispatchCandidate(candidate, providerKey, routeModel, credentialPolicy, now)
			if !okCandidate {
				if pinnedAllowed && reason == blockReasonCooldown {
					cooldownCount++
					if !next.IsZero() && (earliest.IsZero() || next.Before(earliest)) {
						earliest = next
					}
				}
				continue
			}
			if concurrencyCandidateExcluded(opts, candidate.ID, dispatchCandidate.upstreamKey) {
				continue
			}
			// Pinning restricts selection, not the eligible pool used for accounting.
			if trackPinnedAccounting {
				accountingAuths = append(accountingAuths, dispatchCandidate.availabilityAuth)
			}
			if !pinnedAllowed {
				continue
			}
			dispatchCandidates = append(dispatchCandidates, dispatchCandidate)
			availableAuths = append(availableAuths, dispatchCandidate.availabilityAuth)
		}
		m.mu.RUnlock()

		if len(availableAuths) == 0 {
			if affinity != nil && affinity.rebindMode(routeModel) == "never" {
				bound, errBinding := affinity.activeNeverBinding(ctx, opts, selectionArgForSelector(selector, routeModel), requestedProviders...)
				if errBinding != nil {
					return nil, errBinding
				}
				if bound != "" {
					return nil, sessionAuthUnavailableError(bound)
				}
			}
			errUnavailable := dispatchUnavailableError(routeModel, providerForSelector, totalCandidates, cooldownCount, earliest, now)
			return nil, m.finalizeDispatchUnavailableError(errUnavailable, normalizedProviders, routeModel, opts, excludedAuthIDs, tried, nil, defaultRequestRetry)
		}

		opts.candidatesPrevalidated = true
		selectorBaseCtx := context.WithValue(ctx, sessionAffinityRequestedProvidersKey{}, requestedProviders)
		var auth *Auth
		var pluginExcluded map[string]struct{}
		var delegated bool
		if pluginScheduler != nil {
			pluginAuth, excluded, delegateBuiltin, errPluginPick := m.pickViaPluginScheduler(selectorBaseCtx, pluginScheduler, providerForSelector, normalizedProviders, routeModel, opts, tried, availableAuths, affinity)
			if errPluginPick != nil {
				return nil, errPluginPick
			}
			auth, pluginExcluded, delegated = pluginAuth, excluded, delegateBuiltin
		}

		if auth == nil {
			var builtinCandidates []*Auth
			if len(pluginExcluded) > 0 {
				availableAuths = filterPluginExcludedAuths(availableAuths, pluginExcluded)
				weightedFallback := !delegated && isWeightedSelector(selector)
				if weightedFallback {
					availableAuths = positiveWeightAuths(availableAuths)
				}
				if len(availableAuths) == 0 {
					bound, errBinding := affinity.activeNeverBinding(ctx, opts, selectionArgForSelector(selector, routeModel), requestedProviders...)
					if errBinding != nil {
						return nil, errBinding
					}
					if bound != "" {
						return nil, sessionAuthUnavailableError(bound)
					}
					// The plugin sees only ready credentials. Re-scan with the fallback's
					// weight rules for this pick.
					opts.positiveWeightOnly = weightedFallback
					errUnavailable := &Error{Code: "auth_not_found", Message: "no auth available"}
					return nil, m.finalizeDispatchUnavailableError(errUnavailable, normalizedProviders, routeModel, opts, excludedAuthIDs, tried, pluginExcluded, defaultRequestRetry)
				}
				builtinCandidates = availableAuths
			}
			if isBuiltInSelector(selector) && len(excludedConcurrencyCandidatesFromOptions(opts)) == 0 {
				builtinAuth, handledBuiltin, errBuiltinPick := m.pickViaBuiltinScheduler(ctx, schedulerStrategyCurrent, providerForSelector, normalizedProviders, routeModel, opts, tried, builtinCandidates)
				if errBuiltinPick != nil {
					return nil, errBuiltinPick
				}
				if handledBuiltin {
					auth = builtinAuth
				}
			}
			if auth == nil {
				selectorCtx := selectorBaseCtx
				if transientAuthIDs != nil {
					selectorCtx = context.WithValue(selectorCtx, sessionAffinityTransientAuthIDsKey{}, transientAuthIDs)
				}
				if len(accountingAuths) > 0 {
					selectorCtx = context.WithValue(selectorCtx, weightedAccountingPoolKey{}, accountingAuths)
				}
				var errPick error
				auth, errPick = selector.Pick(selectorCtx, providerForSelector, selectionArgForSelector(selector, routeModel), opts, availableAuths)
				if errPick != nil {
					return nil, errPick
				}
			}
		}
		if auth == nil {
			return nil, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
		}
		if _, excluded := pluginExcluded[auth.ID]; excluded {
			return nil, &Error{Code: "auth_unavailable", Message: "selector returned auth outside candidates"}
		}
		var selectedCandidate dispatchCandidate
		foundCandidate := false
		for _, candidate := range dispatchCandidates {
			if candidate.auth != nil && candidate.auth.ID == auth.ID {
				selectedCandidate = candidate
				foundCandidate = true
				break
			}
		}
		if !foundCandidate {
			return nil, &Error{Code: "auth_unavailable", Message: "selector returned auth outside candidates"}
		}
		tried[auth.ID] = struct{}{}

		// Selectors operate on the effective availability view, while execution
		// must still resolve the original full credential snapshot.
		fullAuth, okFull, errFull := m.resolveFullDispatchAuth(ctx, selectedCandidate.auth)
		if errFull != nil {
			return nil, errFull
		}
		if !okFull || !sdk.RequestRetryRoundAllowed(fullAuth, retryRound, defaultRequestRetry) {
			continue
		}

		providerKey := strings.ToLower(strings.TrimSpace(fullAuth.Provider))
		if providerKey == "" {
			providerKey = selectedCandidate.providerKey
		}
		if providerKey == "" {
			providerKey = providerForSelector
		}
		fullCandidate, okCandidate, _, _ := m.buildDispatchCandidate(fullAuth, providerKey, routeModel, credentialPolicy, time.Now())
		if !okCandidate || concurrencyCandidateExcluded(opts, fullAuth.ID, fullCandidate.upstreamKey) {
			continue
		}
		upstream := strings.TrimSpace(fullCandidate.upstreamModel)
		if upstream == "" {
			upstream = routeModel
		}
		selectionReturned = true
		selectionID, _ := opts.Metadata["selection_id"].(string)
		return &DispatchDecision{
			SelectionID:   selectionID,
			Auth:          fullAuth.Clone(),
			Provider:      providerKey,
			UpstreamModel: upstream,
			RequestRetry:  requestRetry,
			PooledModels:  false,
			ForceMapping:  fullCandidate.forceMapping,
			OriginalAlias: fullCandidate.originalAlias,
		}, nil
	}
}

func (m *Manager) summarizeDispatchAvailability(providers []string, routeModel string, opts Options, excludedAuthIDs map[string]struct{}, defaultRequestRetry int) dispatchAvailabilitySummary {
	if m != nil && m.scheduler != nil && !opts.positiveWeightOnly && !m.hasPluginScheduler() && m.useSchedulerFastPath() {
		return m.scheduler.summarizeDispatchAvailability(providers, routeModel, opts, excludedAuthIDs, defaultRequestRetry)
	}
	return m.scanDispatchAvailability(providers, routeModel, opts, excludedAuthIDs, defaultRequestRetry)
}

func (m *Manager) scanDispatchAvailability(providers []string, routeModel string, opts Options, excludedAuthIDs map[string]struct{}, defaultRequestRetry int) dispatchAvailabilitySummary {
	summary := dispatchAvailabilitySummary{now: time.Now()}
	if m == nil {
		return summary
	}
	normalizedProviders := normalizeProviderKeys(providers)
	if len(normalizedProviders) == 0 {
		return summary
	}
	routeKey := canonicalModelKey(routeModel)
	allowedAuthIDs := allowedAuthIDsFromOptions(opts)
	allowedModelIDs := allowedModelIDsFromOptions(opts)
	if !modelAllowedByID(routeKey, allowedModelIDs) {
		return summary
	}
	credentialPolicy := credentialPolicyFromOptions(opts)
	registryRef := registry.GetGlobalRegistry()
	retryRound := requestRetryRoundFromOptions(opts)

	hasConcurrencyExclusions := len(excludedConcurrencyCandidatesFromOptions(opts)) > 0
	m.mu.RLock()
	weighted := isWeightedSelector(m.selector)
	for _, candidate := range m.auths {
		if candidate == nil || candidate.Disabled || candidate.Status == StatusDisabled {
			continue
		}
		if (opts.positiveWeightOnly || weighted) && authWeight(candidate) <= 0 {
			continue
		}
		if !sdk.RequestRetryRoundAllowed(candidate, retryRound, defaultRequestRetry) {
			continue
		}
		if _, excluded := excludedAuthIDs[strings.TrimSpace(candidate.ID)]; excluded {
			continue
		}
		if !authAllowedByID(candidate.ID, allowedAuthIDs) {
			continue
		}
		providerKey := strings.ToLower(strings.TrimSpace(candidate.Provider))
		if providerKey == "" || !containsProvider(normalizedProviders, providerKey) {
			continue
		}
		if routeKey != "" && !sdk.UsesPublishedCredentialModels(providerKey) && (registryRef == nil || !registryRef.ClientSupportsModel(candidate.ID, routeKey)) {
			continue
		}
		if !credentialPolicyAllows(credentialPolicy, candidate) {
			continue
		}
		resolved := m.resolveDispatchModel(candidate, routeModel)
		if strings.TrimSpace(resolved.Model) == "" || (hasConcurrencyExclusions && concurrencyCandidateExcluded(opts, candidate.ID, resolved.Key)) {
			continue
		}
		authForAvailability := m.effectiveAvailabilityAuth(candidate, summary.now)
		available, reason, next := dispatchAvailabilityForModel(authForAvailability, resolved.Key, routeModel, summary.now)
		if !available && reason != blockReasonCooldown {
			continue
		}
		summary.total++
		retryLimit := sdk.EffectiveRequestRetryLimit(candidate, defaultRequestRetry)
		if !summary.hasRequestRetry || retryLimit > summary.requestRetry {
			summary.requestRetry = retryLimit
		}
		summary.hasRequestRetry = true
		if available {
			continue
		}
		summary.cooldownCount++
		if !next.IsZero() && (summary.earliest.IsZero() || next.Before(summary.earliest)) {
			summary.earliest = next
		}
	}
	m.mu.RUnlock()
	return summary
}

func (m *Manager) finalizeDispatchUnavailableError(errDispatch error, providers []string, routeModel string, opts Options, roundExcludedAuthIDs, triedAuthIDs, pluginExcludedAuthIDs map[string]struct{}, defaultRequestRetry int) error {
	if m == nil {
		return errDispatch
	}
	// Retry-round forecasts are only valid after candidate-pool exhaustion.
	// In particular, a canceled broad-allowlist scan has no availability result.
	switch exhausted := errDispatch.(type) {
	case *modelCooldownError:
	case *Error:
		if exhausted.Code != "auth_not_found" && exhausted.Code != "auth_unavailable" {
			return errDispatch
		}
	default:
		return errDispatch
	}

	var summary dispatchAvailabilitySummary
	hasSummary := false
	if len(roundExcludedAuthIDs) > 0 {
		// A failed selection with round exclusions marks the end of the current
		// credential round. Classify the error against the next round, where CPA
		// resets those exclusions, so retry timing reflects the credentials that
		// will actually be eligible then.
		nextRound := requestRetryRoundFromOptions(opts)
		if requestRetryRoundMetadataPresent(opts) {
			nextRound++
		}
		nextRoundOpts := withRequestRetryDispatchMetadata(opts, nextRound, defaultRequestRetry)
		// The next pick runs the plugin again. Neither its exclusions nor its
		// current fallback strategy are a restriction on that round.
		nextRoundOpts.positiveWeightOnly = false
		summary = m.summarizeDispatchAvailability(providers, routeModel, nextRoundOpts, nil, defaultRequestRetry)
		provider := "mixed"
		if normalizedProviders := normalizeProviderKeys(providers); len(normalizedProviders) == 1 {
			provider = normalizedProviders[0]
		}
		errDispatch = dispatchUnavailableError(routeModel, provider, summary.total, summary.cooldownCount, summary.earliest, summary.now)
		hasSummary = true
	}

	if !hasSummary {
		ineligible := triedAuthIDs
		if len(pluginExcludedAuthIDs) > 0 {
			ineligible = cloneAuthIDSet(triedAuthIDs)
			for id := range pluginExcludedAuthIDs {
				ineligible[id] = struct{}{}
			}
		}
		summary = m.summarizeDispatchAvailability(providers, routeModel, opts, ineligible, defaultRequestRetry)
		if len(pluginExcludedAuthIDs) > 0 || (summary.total > 0 && summary.cooldownCount == summary.total && !summary.earliest.IsZero()) {
			provider := "mixed"
			if normalizedProviders := normalizeProviderKeys(providers); len(normalizedProviders) == 1 {
				provider = normalizedProviders[0]
			}
			errDispatch = dispatchUnavailableError(routeModel, provider, summary.total, summary.cooldownCount, summary.earliest, summary.now)
		}
	}

	var cooldownErr *modelCooldownError
	if !errors.As(errDispatch, &cooldownErr) || cooldownErr == nil {
		return errDispatch
	}
	if summary.hasRequestRetry {
		cooldownErr.requestRetry = summary.requestRetry
		cooldownErr.hasRequestRetry = true
	}
	return errDispatch
}

// resolveFullDispatchAuth resolves a full dispatch auth.
func (m *Manager) resolveFullDispatchAuth(ctx context.Context, auth *Auth) (*Auth, bool, error) {
	// Build the candidate view before applying availability rules.
	if auth == nil {
		return nil, false, nil
	}
	m.mu.RLock()
	resolver := m.fullResolver
	m.mu.RUnlock()
	if resolver == nil {
		return auth, true, nil
	}

	uuid := strings.TrimSpace(auth.ID)
	if uuid == "" {
		return nil, false, nil
	}
	fullAuth, errFull := resolver.GetFullAuth(ctx, uuid)
	if errFull != nil {
		if errors.Is(errFull, ErrFullAuthNotFound) {
			return nil, false, nil
		}
		return nil, false, errFull
	}
	if fullAuth == nil || fullAuth.Disabled || fullAuth.Status == StatusDisabled {
		return nil, false, nil
	}
	fullAuth.ID = uuid
	fullAuth.Index = uuid
	return fullAuth, true, nil
}

// resolveFullRefreshAuth resolves a full refresh auth.
func (m *Manager) resolveFullRefreshAuth(ctx context.Context, auth *Auth) (*Auth, bool, error) {
	// Resolve credential context before calling upstream OAuth services.
	if auth == nil {
		return nil, false, nil
	}
	m.mu.RLock()
	resolver := m.fullResolver
	m.mu.RUnlock()
	if resolver == nil {
		return auth, true, nil
	}

	uuid := strings.TrimSpace(auth.ID)
	if uuid == "" {
		return nil, false, nil
	}
	fullAuth, errFull := resolver.GetFullAuth(ctx, uuid)
	if errFull != nil {
		if errors.Is(errFull, ErrFullAuthNotFound) {
			return nil, false, nil
		}
		return nil, false, errFull
	}
	if fullAuth == nil || fullAuth.Disabled || fullAuth.Status == StatusDisabled {
		return nil, false, nil
	}
	fullAuth.ID = uuid
	fullAuth.Index = uuid
	return fullAuth, true, nil
}

// executionModelCandidates handles an execution model candidates.
func (m *Manager) executionModelCandidates(auth *Auth, routeModel string) []string {
	resolved := m.resolveDispatchModel(auth, routeModel)
	if strings.TrimSpace(resolved.Model) == "" {
		return nil
	}
	return []string{resolved.Model}
}

// shouldRefresh reports whether should refresh.
func (m *Manager) shouldRefresh(a *Auth, now time.Time) bool {
	// Resolve credential context before calling upstream OAuth services.
	if authRefreshDisabled(a) || a.AuthKind() == AuthKindAPIKey || m.shouldSkipAntigravityTOSRefresh(a) {
		return false
	}
	if !a.NextRefreshAfter.IsZero() && now.Before(a.NextRefreshAfter) {
		return false
	}
	if evaluator, ok := a.Runtime.(RefreshEvaluator); ok && evaluator != nil {
		return evaluator.ShouldRefresh(now, a)
	}
	builtInRefresh := authSupportsBuiltInRefresh(a)
	if builtInRefresh && accessTokenForFingerprint(a) == "" {
		return true
	}

	lastRefresh := a.LastRefreshedAt
	if lastRefresh.IsZero() {
		if ts, ok := authLastRefreshTimestamp(a); ok {
			lastRefresh = ts
		}
	}

	expiry, hasExpiry := a.ExpirationTime()

	if interval := authPreferredInterval(a); interval > 0 {
		if hasExpiry && !expiry.IsZero() {
			if !expiry.After(now) {
				return true
			}
			if expiry.Sub(now) <= interval {
				return true
			}
		}
		if lastRefresh.IsZero() {
			return true
		}
		return now.Sub(lastRefresh) >= interval
	}

	provider := strings.ToLower(a.Provider)
	lead := ProviderRefreshLead(provider, a.Runtime)
	if lead == nil {
		return false
	}
	if *lead <= 0 {
		if hasExpiry && !expiry.IsZero() {
			return now.After(expiry)
		}
		return false
	}
	if hasExpiry && !expiry.IsZero() {
		return expiry.Sub(now) <= *lead
	}
	if builtInRefresh {
		// Unknown expiry alone does not make a usable access token refresh-due.
		return false
	}
	if !lastRefresh.IsZero() {
		return now.Sub(lastRefresh) >= *lead
	}
	return true
}

// ShouldRefreshCredential reports whether the credential is due for refresh.
func (m *Manager) ShouldRefreshCredential(auth *Auth, now time.Time) bool {
	if m == nil || auth == nil {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return m.shouldRefresh(auth, now.UTC())
}

// authRefreshDisabled reports whether auth should be absent from auto-refresh scheduling.
func authRefreshDisabled(auth *Auth) bool {
	return auth == nil || auth.Disabled || auth.Status == StatusDisabled
}

func skipAntigravityTOSRefreshEnabled(cfg *internalconfig.Config) bool {
	return cfg != nil && cfg.Antigravity.SkipRefreshOnTOSViolation
}

func (m *Manager) skipAntigravityTOSRefresh() bool {
	if m == nil {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return skipAntigravityTOSRefreshEnabled(cfg)
}

const (
	antigravityTOSDisabledReasonKey = "disabled_reason"
	antigravityTOSDisabledReason    = "TOS_VIOLATION"
	antigravityTOSViolationMetaKey  = "tos_violation"
	antigravityTOSAppealURLMetaKey  = "tos_appeal_url"
	antigravityTOSAppealTextMetaKey = "tos_appeal_url_text"
)

func metaBoolValue(meta map[string]any, key string) bool {
	if meta == nil {
		return false
	}
	switch value := meta[key].(type) {
	case bool:
		return value
	case string:
		return strings.EqualFold(strings.TrimSpace(value), "true")
	default:
		return false
	}
}

// isStructuredAntigravityTOSPayload reports whether raw contains a structured
// Google RPC 403 PERMISSION_DENIED error (HTTP 403 or gRPC code 7) carrying
// a google.rpc.ErrorInfo detail with reason=TOS_VIOLATION. Non-403 HTTP
// statuses and unstructured text mentioning "TOS_VIOLATION" return false.
func isStructuredAntigravityTOSPayload(httpStatus int, raw string) bool {
	if httpStatus != 0 && httpStatus != http.StatusForbidden {
		return false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if idx := strings.IndexAny(trimmed, "{["); idx > 0 {
		trimmed = strings.TrimSpace(trimmed[idx:])
	}
	if !ojson.Valid(trimmed) {
		return false
	}
	if strings.HasPrefix(trimmed, "[") {
		first := ojson.Get(trimmed, "0")
		if !first.Exists() || !first.IsObject() || first.Raw == "" {
			return false
		}
		trimmed = first.Raw
	}
	errObj := ojson.Get(trimmed, "error")
	if !errObj.Exists() || !errObj.IsObject() {
		return false
	}
	codeRes := errObj.Get("code")
	if !codeRes.Exists() || codeRes.Type != ojson.Number {
		return false
	}
	rpcCode := int(codeRes.Int())
	if (rpcCode != http.StatusForbidden && rpcCode != 7) || float64(rpcCode) != codeRes.Float() {
		return false
	}
	statusRes := errObj.Get("status")
	if !statusRes.Exists() || statusRes.Type != ojson.String {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(statusRes.String()), "PERMISSION_DENIED") {
		return false
	}
	details := errObj.Get("details")
	if !details.Exists() || !details.IsArray() {
		return false
	}
	matched := false
	details.ForEach(func(_, detail ojson.Result) bool {
		if !detail.IsObject() {
			return true
		}
		if strings.TrimSpace(detail.Get("@type").String()) != "type.googleapis.com/google.rpc.ErrorInfo" {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(detail.Get("reason").String()), antigravityTOSDisabledReason) {
			matched = true
			return false
		}
		return true
	})
	return matched
}

// HasAntigravityTOSViolation reports whether an Antigravity credential is
// currently suspended or in error due to 403 TOS_VIOLATION. Classification
// relies strictly on explicit persisted metadata, canonical tos_violation
// error/status markers, or a structured Google RPC 403 PERMISSION_DENIED
// ErrorInfo payload with reason=TOS_VIOLATION.
func HasAntigravityTOSViolation(auth *Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return false
	}
	isDisabled := auth.Disabled || auth.Status == StatusDisabled
	if !isDisabled && auth.Status == StatusActive {
		return false
	}
	if strings.EqualFold(metaStringValue(auth.Metadata, antigravityTOSDisabledReasonKey), antigravityTOSDisabledReason) ||
		metaBoolValue(auth.Metadata, antigravityTOSViolationMetaKey) {
		return true
	}
	if isDisabled {
		if metaStringValue(auth.Metadata, antigravityTOSAppealURLMetaKey) != "" || metaStringValue(auth.Metadata, antigravityTOSAppealTextMetaKey) != "" {
			return true
		}
	}
	lastErrHTTPStatus := 0
	if auth.LastError != nil {
		lastErrHTTPStatus = auth.LastError.HTTPStatus
		if strings.EqualFold(strings.TrimSpace(auth.LastError.Code), "tos_violation") && (lastErrHTTPStatus == 0 || lastErrHTTPStatus == http.StatusForbidden) {
			return true
		}
		if isStructuredAntigravityTOSPayload(lastErrHTTPStatus, auth.LastError.Message) {
			return true
		}
	}
	statusMsg := strings.TrimSpace(auth.StatusMessage)
	if strings.EqualFold(statusMsg, "tos_violation") && (lastErrHTTPStatus == 0 || lastErrHTTPStatus == http.StatusForbidden) {
		return true
	}
	if isStructuredAntigravityTOSPayload(lastErrHTTPStatus, statusMsg) {
		return true
	}
	return false
}

func hasAntigravityTOSViolation(auth *Auth) bool {
	return HasAntigravityTOSViolation(auth)
}

func clearTOSViolationMetadata(auth *Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	changed := false
	if strings.EqualFold(metaStringValue(auth.Metadata, antigravityTOSDisabledReasonKey), antigravityTOSDisabledReason) {
		delete(auth.Metadata, antigravityTOSDisabledReasonKey)
		changed = true
	}
	for _, key := range []string{antigravityTOSViolationMetaKey, antigravityTOSAppealURLMetaKey, antigravityTOSAppealTextMetaKey} {
		if _, exists := auth.Metadata[key]; exists {
			delete(auth.Metadata, key)
			changed = true
		}
	}
	return changed
}

func (m *Manager) shouldSkipAntigravityTOSRefresh(auth *Auth) bool {
	if !m.skipAntigravityTOSRefresh() {
		return false
	}
	return hasAntigravityTOSViolation(auth)
}

// ApplyRefreshFailureState backs off credential acquisition after a transient
// refresh failure. A known-valid Antigravity access token remains dispatchable
// outside the request safety window while Home retries the refresh.
func ApplyRefreshFailureState(auth *Auth, errRefresh error, now time.Time) *Error {
	if auth == nil || errRefresh == nil {
		return nil
	}
	if isTerminalRefreshAuthError(errRefresh) {
		refreshFailure := newUnauthorizedRefreshErrorFrom(errRefresh)
		disableAuthAfterUnauthorized(auth, nil, refreshFailure, now)
		return refreshFailure
	}

	wasRefreshBlocked := RefreshBlocksDispatch(auth) && isRefreshAcquisitionState(auth)
	retryAt := now.Add(refreshFailureBackoff)
	safeAntigravityToken := antigravityTokenSafeForDispatch(auth, now)
	if safeAntigravityToken {
		expiresAt, _ := auth.ExpirationTime()
		if safetyDeadline := expiresAt.Add(-refreshFailureBackoff); safetyDeadline.Before(retryAt) {
			retryAt = safetyDeadline
		}
	}
	refreshFailure := newTransientRefreshErrorFrom(errRefresh)
	if refreshFailure.Diagnostic != "" && !strings.Contains(refreshFailure.Diagnostic, "retry_at=") {
		refreshFailure.Diagnostic = logging.SafeDiagnosticForLog(refreshFailure.Diagnostic + " retry_at=" + retryAt.UTC().Format(time.RFC3339Nano))
	}
	auth.LastRefreshError = cloneError(refreshFailure)
	auth.NextRefreshAfter = retryAt
	if safeAntigravityToken {
		if wasRefreshBlocked {
			clearRefreshDispatchBlock(auth, now)
		}
		if !hasHigherPriorityExecutionError(auth, now) {
			auth.LastError = cloneError(refreshFailure)
			auth.StatusMessage = ""
			if !auth.Disabled && auth.Status != StatusDisabled {
				auth.Status = StatusActive
			}
		}
		auth.UpdatedAt = now
		return refreshFailure
	}

	auth.LastError = cloneError(refreshFailure)
	auth.NextRetryAfter = retryAt
	auth.Unavailable = true
	auth.RuntimeRefreshBlocked = true
	auth.Status = StatusError
	auth.StatusMessage = refreshFailure.Message
	auth.UpdatedAt = now
	return refreshFailure
}

func antigravityTokenSafeForDispatch(auth *Auth, now time.Time) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") || accessTokenForFingerprint(auth) == "" {
		return false
	}
	if isUnauthorizedAuthState(auth) {
		return false
	}
	for _, state := range auth.ModelStates {
		if isUnauthorizedModelState(state) {
			return false
		}
	}
	expiresAt, okExpiry := auth.ExpirationTime()
	return okExpiry && expiresAt.After(now.Add(refreshFailureBackoff))
}

func hasHigherPriorityExecutionError(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	if auth.Unavailable || hasModelError(auth, now) {
		return true
	}
	return auth.LastError != nil && !isRefreshAcquisitionState(auth)
}

// ClearAPIKeyRefreshBlock clears OAuth refresh-acquisition dispatch blocks on an
// API-key credential while preserving manual disable state, active quota cooldowns,
// and non-refresh execution errors.
func ClearAPIKeyRefreshBlock(auth *Auth, now time.Time) {
	if auth == nil || auth.AuthKind() != AuthKindAPIKey {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	matchingRefreshLastErr := auth.LastRefreshError != nil && auth.LastError != nil &&
		auth.LastError.Code == auth.LastRefreshError.Code &&
		auth.LastError.Message == auth.LastRefreshError.Message
	auth.NextRefreshAfter = time.Time{}
	auth.LastRefreshError = nil
	if isRefreshAcquisitionState(auth) || matchingRefreshLastErr {
		wasDisabled := auth.Disabled
		prevStatus := auth.Status
		if matchingRefreshLastErr {
			auth.LastError = nil
		}
		if wasDisabled || prevStatus == StatusDisabled {
			auth.Disabled = false
			auth.Status = StatusActive
		}
		clearRefreshDispatchBlock(auth, now)
		if wasDisabled || prevStatus == StatusDisabled {
			auth.Disabled = wasDisabled
			auth.Status = StatusDisabled
		}
	}
}

func clearRefreshDispatchBlock(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	legacyCredentialQuota := hasLegacyCredentialQuota(auth)
	preserveCredentialQuota := legacyCredentialQuota && auth.Quota.NextRecoverAt.After(now)
	preservedQuota := auth.Quota
	errorMirroredByModel := authErrorMirroredByModel(auth)
	clearExpiredQuotaError := legacyCredentialQuota && !preserveCredentialQuota && auth.LastError != nil && statusCodeFromResult(auth.LastError) == http.StatusTooManyRequests && !errorMirroredByModel
	preserveNonRefreshError := auth.LastError != nil && !isRefreshAcquisitionError(auth.LastError) && !clearExpiredQuotaError && !errorMirroredByModel
	preservedStatus := auth.Status
	preservedStatusMessage := auth.StatusMessage
	preservedLastError := cloneError(auth.LastError)
	preservedUnavailable := auth.Unavailable
	preservedRetryAfter := auth.NextRetryAfter

	auth.RuntimeRefreshBlocked = false
	if isRefreshAcquisitionError(auth.LastError) || clearExpiredQuotaError {
		auth.LastError = nil
		auth.StatusMessage = ""
	}
	updateAggregatedAvailability(auth, now)
	if preserveCredentialQuota {
		auth.Quota = preservedQuota
	}
	modelError := latestModelErrorState(auth, now)
	switch {
	case auth.Disabled || auth.Status == StatusDisabled:
		auth.Status = StatusDisabled
		auth.Unavailable = true
	case preserveCredentialQuota:
		auth.Status = StatusError
		if preserveNonRefreshError {
			auth.StatusMessage = preservedStatusMessage
			auth.LastError = preservedLastError
			if auth.StatusMessage == "" {
				auth.StatusMessage = preservedLastError.Message
			}
		} else {
			quotaMessage := strings.TrimSpace(preservedQuota.Reason)
			if quotaMessage == "" {
				quotaMessage = "quota exceeded"
			}
			auth.StatusMessage = quotaMessage
			auth.LastError = &Error{
				Message:    quotaMessage,
				Retryable:  true,
				HTTPStatus: http.StatusTooManyRequests,
			}
		}
		auth.Unavailable = true
		auth.NextRetryAfter = preservedQuota.NextRecoverAt
	case preserveNonRefreshError:
		auth.Status = preservedStatus
		auth.StatusMessage = preservedStatusMessage
		auth.LastError = preservedLastError
		auth.Unavailable = preservedUnavailable
		auth.NextRetryAfter = preservedRetryAfter
	case modelError != nil:
		auth.Status = StatusError
		auth.StatusMessage = modelError.StatusMessage
		auth.LastError = cloneError(modelError.LastError)
		if auth.StatusMessage == "" && auth.LastError != nil {
			auth.StatusMessage = auth.LastError.Message
		}
	default:
		auth.Status = StatusActive
		auth.StatusMessage = ""
	}
}

func latestModelErrorState(auth *Auth, now time.Time) *ModelState {
	if auth == nil {
		return nil
	}
	var latest *ModelState
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		activeError := state.LastError != nil ||
			(state.Status == StatusError && state.Unavailable && (state.NextRetryAfter.IsZero() || state.NextRetryAfter.After(now)))
		if !activeError {
			continue
		}
		if latest == nil || state.UpdatedAt.After(latest.UpdatedAt) {
			latest = state
		}
	}
	return latest
}

// ApplyUnsupportedRefreshBackoff clears credential-level refresh blocking while
// backing off further refresh attempts for an unsupported credential.
func ApplyUnsupportedRefreshBackoff(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	auth.NextRefreshAfter = now.Add(refreshFailureBackoff)
	refreshFailure := cloneError(ErrRefreshUnsupported)
	refreshFailure.Diagnostic = unsupportedRefreshDiagnostic(auth)
	auth.LastRefreshError = cloneError(refreshFailure)
	clearRefreshDispatchBlock(auth, now)
	if !hasHigherPriorityExecutionError(auth, now) {
		auth.LastError = cloneError(refreshFailure)
		auth.StatusMessage = ""
	}
	auth.UpdatedAt = now
}

func unsupportedRefreshDiagnostic(auth *Auth) string {
	provider := "unknown"
	if auth != nil {
		if value := strings.ToLower(strings.TrimSpace(auth.Provider)); value != "" {
			provider = value
		}
	}
	reason := "no_refresh_handler"
	switch provider {
	case "codex", "claude", "kimi", "kimi-ai", "antigravity", "xai", "copilot":
		if auth == nil || strings.TrimSpace(metaStringValue(auth.Metadata, "refresh_token")) == "" {
			reason = "missing_refresh_token"
		}
	}
	return logging.SafeDiagnosticForLog(fmt.Sprintf("credential refresh unsupported: provider=%s reason=%s", provider, reason))
}

// RefreshRetryBackoffOpen reports whether provider refresh calls are currently
// backed off. This state is intentionally ignored by request selection.
func RefreshRetryBackoffOpen(auth *Auth, now time.Time) bool {
	return auth != nil && auth.NextRefreshAfter.After(now)
}

// RefreshBlocksDispatch reports whether a credential-level refresh failure
// must prevent request selection. Unsupported refresh remains refresh-only
// backoff and must not be promoted to a dispatch block.
func RefreshBlocksDispatch(auth *Auth) bool {
	if auth == nil || !auth.Unavailable {
		return false
	}
	if auth.RuntimeRefreshBlocked {
		return true
	}
	return auth.LastError != nil && strings.EqualFold(strings.TrimSpace(auth.LastError.Code), refreshTransientErrorCode)
}

func newTransientRefreshError() *Error {
	return &Error{
		Code:       refreshTransientErrorCode,
		Message:    refreshTransientErrorMsg,
		Retryable:  true,
		HTTPStatus: http.StatusServiceUnavailable,
	}
}

// newTransientRefreshErrorFrom preserves diagnostics returned by a built-in
// provider refresh implementation.
func newTransientRefreshErrorFrom(errRefresh error) *Error {
	result := newTransientRefreshError()
	result.Diagnostic = refreshErrorDiagnostic(errRefresh)
	var authErr *Error
	if errors.As(errRefresh, &authErr) && authErr != nil && authErr.Upstream != nil {
		result.Upstream = &UpstreamResponse{
			Status: authErr.Upstream.Status,
			Body:   append([]byte(nil), authErr.Upstream.Body...),
		}
		return result
	}
	copyUpstreamResponse(result, errRefresh)
	return result
}

// NewTransientRefreshError returns a generic refresh acquisition error.
func NewTransientRefreshError() error {
	return newTransientRefreshError()
}

// newUnauthorizedRefreshError returns the fixed wire error for failed forced refresh.
func newUnauthorizedRefreshError() *Error {
	return &Error{
		Code:       refreshAuthErrorCode,
		Message:    refreshAuthErrorMsg,
		HTTPStatus: http.StatusUnauthorized,
	}
}

// newUnauthorizedRefreshErrorFrom preserves a built-in provider response.
func newUnauthorizedRefreshErrorFrom(errRefresh error) *Error {
	result := newUnauthorizedRefreshError()
	result.Diagnostic = refreshErrorDiagnostic(errRefresh)
	var authErr *Error
	if errors.As(errRefresh, &authErr) && authErr != nil && authErr.Upstream != nil {
		result.Upstream = &UpstreamResponse{
			Status: authErr.Upstream.Status,
			Body:   append([]byte(nil), authErr.Upstream.Body...),
		}
		return result
	}
	copyUpstreamResponse(result, errRefresh)
	return result
}

func refreshErrorDiagnostic(errRefresh error) string {
	if errRefresh == nil {
		return ""
	}
	var authErr *Error
	if errors.As(errRefresh, &authErr) && authErr != nil {
		if diagnostic := logging.SafeDiagnosticForLog(authErr.Diagnostic); diagnostic != "" {
			return diagnostic
		}
		if authErr.Upstream != nil {
			return fmt.Sprintf("credential refresh upstream response: status=%d", authErr.Upstream.Status)
		}
	}
	var providerErr *providerRefreshError
	if errors.As(errRefresh, &providerErr) && providerErr != nil {
		return logging.SafeDiagnosticForLog(providerErr.Diagnostic())
	}
	return logging.SafeErrorDiagnostic(errRefresh)
}

func logCredentialRefreshFailure(ctx context.Context, auth *Auth, refreshFailures ...error) {
	if auth == nil {
		return
	}
	failure := auth.LastError
	if len(refreshFailures) > 0 && refreshFailures[0] != nil {
		var structured *Error
		if errors.As(refreshFailures[0], &structured) && structured != nil {
			failure = structured
		}
	}
	if failure == nil {
		return
	}
	fields := log.Fields{
		"auth":             auth.ID,
		"code":             failure.Code,
		"diagnostic":       logging.SafeDiagnosticForLog(failure.Diagnostic),
		"provider":         auth.Provider,
		"proxy_configured": strings.TrimSpace(auth.ProxyURL) != "",
		"stage":            "credential_refresh",
	}
	if !auth.NextRefreshAfter.IsZero() {
		fields["retry_at"] = auth.NextRefreshAfter.UTC().Format(time.RFC3339Nano)
	}
	if expiresAt, okExpiry := auth.ExpirationTime(); okExpiry {
		fields["token_expires_at"] = expiresAt.UTC().Format(time.RFC3339Nano)
	}
	fields["dispatch_blocked"] = RefreshBlocksDispatch(auth)
	logEntryWithRequestID(ctx).WithFields(fields).Warn("credential refresh failed")
}

func copyUpstreamResponse(target *Error, errRefresh error) bool {
	if target == nil || errRefresh == nil {
		return false
	}
	type upstreamResponseError interface {
		StatusCode() int
		ResponseBody() []byte
	}
	var upstream upstreamResponseError
	if !errors.As(errRefresh, &upstream) || upstream == nil {
		return false
	}
	target.Upstream = &UpstreamResponse{
		Status: upstream.StatusCode(),
		Body:   append([]byte(nil), upstream.ResponseBody()...),
	}
	return true
}

// isTerminalRefreshAuthError reports whether retrying the same refresh token
// cannot restore the credential. Generic HTTP 401 responses are not enough:
// proxies and provider edges can return them for transient failures.
func hasNonTerminalRefreshHTTPStatus(err error) bool {
	if err == nil {
		return false
	}
	if scErr, okSC := err.(interface{ StatusCode() int }); okSC {
		if sc := scErr.StatusCode(); sc == http.StatusRequestTimeout || sc == http.StatusTooManyRequests {
			return true
		}
	}
	if single, okSingle := err.(interface{ Unwrap() error }); okSingle {
		if hasNonTerminalRefreshHTTPStatus(single.Unwrap()) {
			return true
		}
	}
	if multi, okMulti := err.(interface{ Unwrap() []error }); okMulti {
		for _, child := range multi.Unwrap() {
			if hasNonTerminalRefreshHTTPStatus(child) {
				return true
			}
		}
	}
	return false
}

func isTerminalRefreshAuthError(errRefresh error) bool {
	if errRefresh == nil || errors.Is(errRefresh, context.Canceled) || errors.Is(errRefresh, context.DeadlineExceeded) {
		return false
	}
	// Hub 2.36.0 protection: HTTP 408 Request Timeout and HTTP 429 Too Many Requests
	// must never classify as terminal credential revocation regardless of body text.
	if hasNonTerminalRefreshHTTPStatus(errRefresh) {
		return false
	}
	var authErr *Error
	if errors.As(errRefresh, &authErr) && authErr != nil {
		if authErr.HTTPStatus == http.StatusRequestTimeout || authErr.HTTPStatus == http.StatusTooManyRequests {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(authErr.Code)) {
		case refreshAuthErrorCode:
			return strings.EqualFold(strings.TrimSpace(authErr.Message), refreshAuthErrorMsg)
		case "invalid_grant", "refresh_token_expired", "refresh_token_revoked", "refresh_token_reused":
			return true
		}
	}
	type oauthResponseDiagnostics interface {
		OAuthError() string
		Code() string
		ErrorDescription() string
		Message() string
		Detail() string
	}
	var upstream oauthResponseDiagnostics
	if errors.As(errRefresh, &upstream) && upstream != nil {
		if scErr, okSC := upstream.(interface{ StatusCode() int }); okSC {
			if sc := scErr.StatusCode(); sc == http.StatusRequestTimeout || sc == http.StatusTooManyRequests {
				return false
			}
		}
		code := strings.ToLower(strings.TrimSpace(upstream.OAuthError()))
		if code == "" {
			code = strings.ToLower(strings.TrimSpace(upstream.Code()))
		}
		switch code {
		case "invalid_grant", "refresh_token_expired", "refresh_token_revoked", "refresh_token_reused":
			return true
		}
		return isTerminalOAuthRefreshDescription(strings.Join([]string{upstream.ErrorDescription(), upstream.Message(), upstream.Detail()}, " "))
	}
	raw := strings.ToLower(errRefresh.Error())
	return strings.Contains(raw, "invalid_grant") ||
		strings.Contains(raw, "refresh_token_expired") ||
		strings.Contains(raw, "refresh_token_revoked") ||
		strings.Contains(raw, "refresh_token_reused") ||
		isTerminalOAuthRefreshDescription(raw)
}

func authSupportsBuiltInRefresh(auth *Auth) bool {
	if auth == nil || auth.AuthKind() == AuthKindAPIKey {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "codex", "claude", "kimi", "kimi-ai", "antigravity", "xai", "copilot":
		return metaStringValue(auth.Metadata, "refresh_token") != ""
	case "meta":
		return extractMetaDCAToken(auth) != ""
	default:
		return false
	}
}

func withRefreshProviderTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, refreshProviderCallTimeout)
}

// AuthIsNewerThanObserved reports whether Home stores a different access token
// from the one used by the failed downstream attempt.
func AuthIsNewerThanObserved(auth *Auth, observedAccessTokenSHA256 string) bool {
	observedHash, okObserved := normalizeSHA256Hex(observedAccessTokenSHA256)
	currentHash, okCurrent := normalizeSHA256Hex(AccessTokenSHA256(auth))
	return okObserved && okCurrent && currentHash != observedHash
}

// CanUseObservedTokenAfterRefreshFailure reports whether a downstream caller
// can safely keep using the exact Antigravity token it observed when refresh
// fails. This compatibility path never accepts terminal or canceled refreshes.
func CanUseObservedTokenAfterRefreshFailure(auth *Auth, observedAccessTokenSHA256 string, errRefresh error, now time.Time) bool {
	if authRefreshDisabled(auth) || errRefresh == nil ||
		errors.Is(errRefresh, context.Canceled) || errors.Is(errRefresh, context.DeadlineExceeded) ||
		isTerminalRefreshAuthError(errRefresh) ||
		(auth.LastError != nil && isTerminalRefreshAuthError(auth.LastError)) ||
		!antigravityTokenSafeForDispatch(auth, now) {
		return false
	}
	observedHash, okObserved := normalizeSHA256Hex(observedAccessTokenSHA256)
	currentHash, okCurrent := normalizeSHA256Hex(AccessTokenSHA256(auth))
	return okObserved && okCurrent && observedHash == currentHash
}

func normalizeSHA256Hex(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != sha256.Size*2 {
		return "", false
	}
	if _, errDecode := hex.DecodeString(value); errDecode != nil {
		return "", false
	}
	return value, true
}

// AccessTokenSHA256 fingerprints an OAuth token without exposing it.
func AccessTokenSHA256(auth *Auth) string {
	accessToken := accessTokenForFingerprint(auth)
	if accessToken == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(accessToken))
	return hex.EncodeToString(digest[:])
}

func accessTokenForFingerprint(auth *Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	for _, key := range []string{"access_token", "accessToken"} {
		if value, ok := auth.Metadata[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	for _, key := range []string{"token", "Token"} {
		switch token := auth.Metadata[key].(type) {
		case map[string]any:
			for _, tokenKey := range []string{"access_token", "accessToken"} {
				if value, ok := token[tokenKey].(string); ok && strings.TrimSpace(value) != "" {
					return strings.TrimSpace(value)
				}
			}
		case map[string]string:
			for _, tokenKey := range []string{"access_token", "accessToken"} {
				if value := strings.TrimSpace(token[tokenKey]); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

// ApplyRefreshPendingState opens refresh-only backoff without changing request availability.
func ApplyRefreshPendingState(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	auth.NextRefreshAfter = now.Add(refreshPendingBackoff)
	auth.UpdatedAt = now
}

// markRefreshPending handles a mark refresh pending.
func (m *Manager) markRefreshPending(id string, now time.Time) bool {
	unlockUpdate := m.updateLocks.lock(id)
	defer unlockUpdate()
	m.mu.Lock()
	auth, ok := m.auths[id]
	if !ok || auth == nil {
		m.mu.Unlock()
		return false
	}
	if !m.shouldRefresh(auth, now) {
		m.mu.Unlock()
		return false
	}
	ApplyRefreshPendingState(auth, now)
	m.auths[id] = auth
	m.mu.Unlock()
	return true
}

// authPreferredInterval handles an auth preferred interval.
func authPreferredInterval(a *Auth) time.Duration {
	if a == nil {
		return 0
	}
	if d := durationFromMetadata(a.Metadata, "refresh_interval_seconds", "refreshIntervalSeconds", "refresh_interval", "refreshInterval"); d > 0 {
		return d
	}
	if d := durationFromAttributes(a.Attributes, "refresh_interval_seconds", "refreshIntervalSeconds", "refresh_interval", "refreshInterval"); d > 0 {
		return d
	}
	return 0
}

// durationFromMetadata derives duration from metadata.
func durationFromMetadata(meta map[string]any, keys ...string) time.Duration {
	if len(meta) == 0 {
		return 0
	}
	for _, key := range keys {
		if val, ok := meta[key]; ok {
			if dur := parseDurationValue(val); dur > 0 {
				return dur
			}
		}
	}
	return 0
}

// durationFromAttributes derives duration from attributes.
func durationFromAttributes(attrs map[string]string, keys ...string) time.Duration {
	if len(attrs) == 0 {
		return 0
	}
	for _, key := range keys {
		if val, ok := attrs[key]; ok {
			if dur := parseDurationString(val); dur > 0 {
				return dur
			}
		}
	}
	return 0
}

// parseDurationValue parses a duration value.
func parseDurationValue(val any) time.Duration {
	// Validate input data before converting it into runtime state.
	switch v := val.(type) {
	case time.Duration:
		if v <= 0 {
			return 0
		}
		return v
	case int:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case int32:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case int64:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint32:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint64:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case float32:
		if v <= 0 {
			return 0
		}
		return time.Duration(float64(v) * float64(time.Second))
	case float64:
		if v <= 0 {
			return 0
		}
		return time.Duration(v * float64(time.Second))
	case json.Number:
		if i, err := v.Int64(); err == nil {
			if i <= 0 {
				return 0
			}
			return time.Duration(i) * time.Second
		}
		if f, err := v.Float64(); err == nil && f > 0 {
			return time.Duration(f * float64(time.Second))
		}
	case string:
		return parseDurationString(v)
	}
	return 0
}

// parseDurationString parses a duration string.
func parseDurationString(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if dur, err := time.ParseDuration(s); err == nil && dur > 0 {
		return dur
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	return 0
}

// authLastRefreshTimestamp handles an auth last refresh timestamp.
func authLastRefreshTimestamp(a *Auth) (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if a.Metadata != nil {
		if ts, ok := lookupMetadataTime(a.Metadata, "last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"); ok {
			return ts, true
		}
	}
	if a.Attributes != nil {
		for _, key := range []string{"last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"} {
			if val := strings.TrimSpace(a.Attributes[key]); val != "" {
				if ts, ok := parseTimeValue(val); ok {
					return ts, true
				}
			}
		}
	}
	return time.Time{}, false
}

// lookupMetadataTime handles a lookup metadata time.
func lookupMetadataTime(meta map[string]any, keys ...string) (time.Time, bool) {
	for _, key := range keys {
		if val, ok := meta[key]; ok {
			if ts, ok1 := parseTimeValue(val); ok1 {
				return ts, true
			}
		}
	}
	return time.Time{}, false
}

// queueRefreshReschedule queues a refresh reschedule.
func (m *Manager) queueRefreshReschedule(authID string) {
	if m == nil || authID == "" {
		return
	}
	m.mu.RLock()
	loop := m.refreshLoop
	m.mu.RUnlock()
	if loop == nil {
		return
	}
	loop.queueReschedule(authID)
}

// StartAutoRefresh starts an auto refresh.
func (m *Manager) StartAutoRefresh(parent context.Context, interval time.Duration) {
	// Resolve credential context before calling upstream OAuth services.
	if m == nil {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	if interval <= 0 {
		interval = refreshCheckInterval
	}

	// Publish the replacement atomically with respect to stop and reconfiguration.
	m.mu.Lock()
	if m.refreshCancel != nil {
		m.refreshCancel()
	}
	ctx, cancelCtx := context.WithCancel(parent)
	loop := newAuthAutoRefreshLoop(m, interval, m.refreshWorkers())
	m.refreshCancel = cancelCtx
	m.refreshLoop = loop
	m.mu.Unlock()

	loop.rebuild(time.Now())
	go loop.run(ctx)
}

// StopAutoRefresh stops an auto refresh.
func (m *Manager) StopAutoRefresh() {
	m.stopAutoRefresh(false)
}

// Shutdown stops background auth work and releases selector resources.
func (m *Manager) Shutdown() {
	m.stopAutoRefresh(true)
	m.stopResultPersistWorkers()
}

func (m *Manager) stopResultPersistWorkers() {
	if m == nil {
		return
	}
	m.resultPersistMu.Lock()
	if m.resultPersistClosed {
		m.resultPersistMu.Unlock()
		m.resultPersistWG.Wait()
		return
	}
	m.resultPersistClosed = true
	cancelPersist := m.resultPersistCancel
	for authID, retryTimer := range m.resultPersistRetryTimers {
		if retryTimer != nil {
			retryTimer.Stop()
		}
		delete(m.resultPersistRetryTimers, authID)
	}
	clear(m.resultPersistPending)
	clear(m.resultPersistActive)
	clear(m.cooldownFencePending)
	m.resultPersistQueue = nil
	if m.resultPersistCond != nil {
		m.resultPersistCond.Broadcast()
	}
	m.resultPersistMu.Unlock()

	if cancelPersist != nil {
		cancelPersist()
	}
	m.resultPersistWG.Wait()
}

func (m *Manager) refreshWorkers() int {
	workers := refreshMaxConcurrency
	if m != nil {
		if cfg, ok := m.runtimeConfig.Load().(*internalconfig.Config); ok && cfg != nil && cfg.AuthAutoRefreshWorkers > 0 {
			workers = cfg.AuthAutoRefreshWorkers
		}
	}
	return workers
}

// stopAutoRefresh stops an auto refresh.
func (m *Manager) stopAutoRefresh(stopSelector bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.refreshCancel
	m.refreshCancel = nil
	m.refreshLoop = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if !stopSelector {
		return
	}
	if stoppable, ok := m.selector.(StoppableSelector); ok {
		stoppable.Stop()
	}
}

// RefreshNow forces a best-effort credential refresh for the given auth.
// It updates the in-memory record and persists it when enabled.
func (m *Manager) RefreshNow(ctx context.Context, authIndex string) (*Auth, error) {
	return m.RefreshNowObserved(ctx, authIndex, "")
}

// RefreshNowObserved refreshes unless Home already replaced the access token
// observed by the downstream attempt that received a 401.
func (m *Manager) RefreshNowObserved(ctx context.Context, authIndex, observedAccessTokenSHA256 string) (*Auth, error) {
	if m == nil {
		return nil, fmt.Errorf("auth manager: nil manager")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	authIndex = strings.TrimSpace(authIndex)
	if authIndex == "" {
		return nil, fmt.Errorf("auth manager: missing auth index")
	}

	m.mu.RLock()
	requested := m.indexAuth[authIndex]
	targetIndex := authIndex
	target := m.indexAuth[targetIndex]
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	m.mu.RUnlock()
	if requested == nil || target == nil {
		return nil, fmt.Errorf("auth manager: auth not found")
	}
	fullTarget, okFull, errFull := m.resolveFullRefreshAuth(ctx, target)
	if errFull != nil {
		return nil, errFull
	}
	if !okFull {
		return nil, fmt.Errorf("auth manager: auth not found")
	}
	target = fullTarget
	if authRefreshDisabled(target) {
		if target.LastError != nil && strings.EqualFold(strings.TrimSpace(target.LastError.Code), refreshAuthErrorCode) {
			return nil, cloneError(target.LastError)
		}
		return nil, newUnauthorizedRefreshError()
	}
	if AuthIsNewerThanObserved(target, observedAccessTokenSHA256) {
		return target.Clone(), nil
	}
	now := time.Now().UTC()
	if RefreshRetryBackoffOpen(target, now) {
		errRefresh := NewTransientRefreshError()
		if target.LastRefreshError != nil {
			errRefresh = cloneError(target.LastRefreshError)
		} else if isRefreshAcquisitionState(target) && target.LastError != nil {
			errRefresh = cloneError(target.LastError)
		}
		if CanUseObservedTokenAfterRefreshFailure(target, observedAccessTokenSHA256, errRefresh, now) {
			return target.Clone(), nil
		}
		return nil, errRefresh
	}
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}

	refreshCtx, cancelRefresh := withRefreshProviderTimeout(ctx)
	var (
		updated              *Auth
		handledPluginRefresh bool
		errRefresh           error
	)
	if target.AuthKind() == AuthKindAPIKey {
		cancelRefresh()
		return nil, cloneError(ErrRefreshUnsupported)
	}
	refreshAttempted := false
	updated, handledPluginRefresh, errRefresh = m.refreshViaPlugin(refreshCtx, target)
	refreshAttempted = handledPluginRefresh
	if !handledPluginRefresh {
		refreshAttempted = authSupportsBuiltInRefresh(target)
		if refreshAttempted {
			updated, errRefresh = refreshCredential(refreshCtx, cfg, target.Clone(), m.AuthRoundTripper(target))
		}
	}
	cancelRefresh()
	now = time.Now().UTC()
	if errRefresh != nil {
		if errors.Is(errRefresh, context.Canceled) || ctx.Err() != nil {
			return nil, errRefresh
		}
		snapshot := target.Clone()
		refreshFailure := ApplyRefreshFailureState(snapshot, errRefresh, now)
		logCredentialRefreshFailure(ctx, snapshot, refreshFailure)
		updatedPersisted, accepted, errUpdate := m.updateRefreshResult(ctx, target, snapshot)
		if errUpdate != nil {
			return nil, errUpdate
		}
		if !accepted && updatedPersisted != nil && (updatedPersisted.AuthKind() == AuthKindAPIKey || updatedPersisted.AuthKind() != target.AuthKind()) {
			return updatedPersisted, nil
		}
		if authRefreshDisabled(updatedPersisted) {
			if updatedPersisted.LastError != nil && strings.EqualFold(strings.TrimSpace(updatedPersisted.LastError.Code), refreshAuthErrorCode) {
				return nil, cloneError(updatedPersisted.LastError)
			}
			return nil, newUnauthorizedRefreshError()
		}
		if !authRefreshDisabled(updatedPersisted) && AuthIsNewerThanObserved(updatedPersisted, observedAccessTokenSHA256) {
			return updatedPersisted, nil
		}
		persistedFailure := refreshFailure
		if updatedPersisted.LastRefreshError != nil {
			persistedFailure = cloneError(updatedPersisted.LastRefreshError)
		}
		if CanUseObservedTokenAfterRefreshFailure(updatedPersisted, observedAccessTokenSHA256, persistedFailure, now) {
			return updatedPersisted, nil
		}
		return nil, cloneError(persistedFailure)
	}
	if !refreshAttempted {
		snapshot := target.Clone()
		ApplyUnsupportedRefreshBackoff(snapshot, now)
		updatedPersisted, accepted, errUpdate := m.updateRefreshResult(ctx, target, snapshot)
		if errUpdate != nil {
			return nil, errUpdate
		}
		if !accepted && updatedPersisted != nil && (updatedPersisted.AuthKind() == AuthKindAPIKey || updatedPersisted.AuthKind() != target.AuthKind()) {
			return updatedPersisted, nil
		}
		if authRefreshDisabled(updatedPersisted) {
			if updatedPersisted.LastError != nil && strings.EqualFold(strings.TrimSpace(updatedPersisted.LastError.Code), refreshAuthErrorCode) {
				return nil, cloneError(updatedPersisted.LastError)
			}
			return nil, newUnauthorizedRefreshError()
		}
		if !authRefreshDisabled(updatedPersisted) && AuthIsNewerThanObserved(updatedPersisted, observedAccessTokenSHA256) {
			return updatedPersisted, nil
		}
		persistedFailure := snapshot.LastRefreshError
		if updatedPersisted.LastRefreshError != nil {
			persistedFailure = cloneError(updatedPersisted.LastRefreshError)
		}
		if CanUseObservedTokenAfterRefreshFailure(updatedPersisted, observedAccessTokenSHA256, persistedFailure, now) {
			return updatedPersisted, nil
		}
		return nil, cloneError(persistedFailure)
	}
	if updated == nil {
		updated = target.Clone()
	}
	if updated.Runtime == nil {
		updated.Runtime = target.Runtime
	}
	applyRefreshSuccessState(updated, now)
	if m.shouldRefresh(updated, now) {
		updated.NextRefreshAfter = now.Add(refreshIneffectiveBackoff)
	}
	updatedPersisted, refreshAccepted, errUpdate := m.updateRefreshResult(ctx, target, updated)
	if errUpdate != nil {
		return nil, errUpdate
	}
	if !refreshAccepted && updatedPersisted != nil && (updatedPersisted.AuthKind() == AuthKindAPIKey || updatedPersisted.AuthKind() != target.AuthKind()) {
		return updatedPersisted, nil
	}
	if authRefreshDisabled(updatedPersisted) {
		if updatedPersisted.LastError != nil && strings.EqualFold(strings.TrimSpace(updatedPersisted.LastError.Code), refreshAuthErrorCode) {
			return nil, cloneError(updatedPersisted.LastError)
		}
		return nil, newUnauthorizedRefreshError()
	}
	if !refreshAccepted && !AuthIsNewerThanObserved(updatedPersisted, AccessTokenSHA256(target)) {
		return nil, NewTransientRefreshError()
	}
	modelsToResume := refreshedUnauthorizedModels(target, updatedPersisted)
	resumeRefreshedModels(updated.ID, modelsToResume)
	if targetIndex != authIndex {
		refreshed, ok := m.GetByIndex(authIndex)
		if !ok || refreshed == nil {
			return nil, fmt.Errorf("auth manager: auth not found")
		}
		return refreshed, nil
	}
	return updatedPersisted, nil
}

// RefreshAuthCredential refreshes a full auth value without updating memory or persistence.
func (m *Manager) RefreshAuthCredential(ctx context.Context, target *Auth) (*Auth, error) {
	if m == nil {
		return nil, fmt.Errorf("auth manager: nil manager")
	}
	if target == nil {
		return nil, fmt.Errorf("auth manager: auth not found")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.RLock()
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	m.mu.RUnlock()
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}

	refreshCtx, cancelRefresh := withRefreshProviderTimeout(ctx)
	var (
		updated              *Auth
		handledPluginRefresh bool
		errRefresh           error
	)
	if target.AuthKind() == AuthKindAPIKey {
		cancelRefresh()
		return target.Clone(), cloneError(ErrRefreshUnsupported)
	}
	refreshAttempted := false
	updated, handledPluginRefresh, errRefresh = m.refreshViaPlugin(refreshCtx, target)
	refreshAttempted = handledPluginRefresh
	if !handledPluginRefresh {
		refreshAttempted = authSupportsBuiltInRefresh(target)
		if refreshAttempted {
			updated, errRefresh = refreshCredential(refreshCtx, cfg, target.Clone(), m.AuthRoundTripper(target))
		}
	}
	cancelRefresh()
	now := time.Now().UTC()
	if errRefresh != nil {
		if errors.Is(errRefresh, context.Canceled) || ctx.Err() != nil {
			return target.Clone(), errRefresh
		}
		snapshot := target.Clone()
		refreshFailure := ApplyRefreshFailureState(snapshot, errRefresh, now)
		logCredentialRefreshFailure(ctx, snapshot, refreshFailure)
		return snapshot, cloneError(refreshFailure)
	}
	if !refreshAttempted {
		snapshot := target.Clone()
		ApplyUnsupportedRefreshBackoff(snapshot, now)
		return snapshot, cloneError(snapshot.LastRefreshError)
	}
	if updated == nil {
		updated = target.Clone()
	}
	if updated.Runtime == nil {
		updated.Runtime = target.Runtime
	}
	applyRefreshSuccessState(updated, now)
	if m.shouldRefresh(updated, now) {
		updated.NextRefreshAfter = now.Add(refreshIneffectiveBackoff)
	}
	return updated, nil
}

// refreshAuth refreshes an auth and returns a resolved snapshot when no
// provider refresh is needed.
func (m *Manager) refreshAuth(ctx context.Context, authID string) *Auth {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return nil
	}

	m.mu.RLock()
	current := m.auths[authID]
	autoRefreshHandler := m.autoRefreshHandler
	m.mu.RUnlock()
	if current == nil {
		return nil
	}
	fullCurrent, okFull, errFull := m.resolveFullRefreshAuth(ctx, current)
	if errFull != nil {
		logEntryWithRequestID(ctx).Warnf("auth refresh full auth lookup failed | auth=%s err=%v", authID, errFull)
		return nil
	}
	if !okFull {
		return nil
	}
	current = fullCurrent
	now := time.Now().UTC()
	if !m.shouldRefresh(current, now) {
		return current.Clone()
	}

	if autoRefreshHandler != nil {
		if errRefresh := autoRefreshHandler(ctx, current.Clone()); errRefresh != nil {
			switch {
			case errors.Is(errRefresh, context.Canceled), errors.Is(errRefresh, context.DeadlineExceeded):
				log.Debugf("auth refresh canceled | auth=%s provider=%s", authID, current.Provider)
			case errors.Is(errRefresh, ErrRefreshUnsupported):
				log.Debugf("auth refresh unsupported | auth=%s provider=%s", authID, current.Provider)
			default:
				logEntryWithRequestID(ctx).WithFields(log.Fields{
					"auth":       authID,
					"diagnostic": refreshErrorDiagnostic(errRefresh),
					"provider":   current.Provider,
				}).Warn("auth refresh failed")
			}
		}
		return nil
	}

	beforeRefresh := current.Clone()
	updated, errRefresh := m.RefreshAuthCredential(ctx, current)
	if errRefresh != nil {
		if updated != nil {
			if _, _, errUpdate := m.updateRefreshResult(ctx, beforeRefresh, updated); errUpdate != nil {
				logEntryWithRequestID(ctx).Warnf("auth refresh failure state update failed | auth=%s provider=%s err=%v", authID, current.Provider, errUpdate)
			}
		}
		return nil
	}
	updatedPersisted, accepted, errUpdate := m.updateRefreshResult(ctx, beforeRefresh, updated)
	if errUpdate != nil {
		logEntryWithRequestID(ctx).Warnf("auth refresh state update failed | auth=%s provider=%s err=%v", authID, current.Provider, errUpdate)
		return nil
	}
	if !accepted {
		return nil
	}
	resumeRefreshedModels(updatedPersisted.ID, refreshedUnauthorizedModels(beforeRefresh, updatedPersisted))
	return nil
}

// ApplyRefreshSuccessState clears refresh errors and unauthorized execution state.
func ApplyRefreshSuccessState(auth *Auth, now time.Time) []string {
	return applyRefreshSuccessState(auth, now)
}

// applyRefreshSuccessState clears only refresh errors and unauthorized execution state.
func applyRefreshSuccessState(auth *Auth, now time.Time) []string {
	if auth == nil {
		return nil
	}
	wasDisabled := auth.Disabled || auth.Status == StatusDisabled
	clearUnauthorizedAuth := isUnauthorizedAuthState(auth)
	clearRefreshAcquisition := isRefreshAcquisitionState(auth)
	clearExpiredCredentialQuota := hasLegacyCredentialQuota(auth) && !auth.Quota.NextRecoverAt.After(now)

	auth.LastRefreshedAt = now
	auth.NextRefreshAfter = time.Time{}
	auth.LastRefreshError = nil
	auth.UpdatedAt = now
	if clearUnauthorizedAuth {
		auth.NextRetryAfter = time.Time{}
		auth.Unavailable = false
		auth.LastError = nil
		auth.StatusMessage = ""
	}

	resumed := make([]string, 0)
	for model, state := range auth.ModelStates {
		if !isUnauthorizedModelState(state) {
			continue
		}
		if resetUnauthorizedModelStateAfterRefresh(state, now) {
			resumed = append(resumed, model)
		}
	}
	if clearRefreshAcquisition || clearUnauthorizedAuth || clearExpiredCredentialQuota || len(resumed) > 0 {
		clearRefreshDispatchBlock(auth, now)
	}
	if wasDisabled {
		auth.Status = StatusDisabled
		auth.Unavailable = true
	}
	return resumed
}

func resetUnauthorizedModelStateAfterRefresh(state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	quota := state.Quota
	resetModelState(state, now)
	if quota.Exceeded && quota.NextRecoverAt.After(now) {
		state.Status = StatusError
		state.StatusMessage = strings.TrimSpace(quota.Reason)
		state.Unavailable = true
		state.NextRetryAfter = quota.NextRecoverAt
		state.Quota = quota
		return false
	}
	return true
}

func isRefreshAcquisitionState(auth *Auth) bool {
	if auth == nil {
		return false
	}
	return auth.RuntimeRefreshBlocked || isRefreshAcquisitionError(auth.LastError)
}

func isRefreshAcquisitionError(authErr *Error) bool {
	if authErr == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(authErr.Code)) {
	case refreshTransientErrorCode, refreshUnsupportedCode, ErrorCodeRefreshOutcomeUnknown:
		return true
	default:
		return false
	}
}

func isUnauthorizedAuthState(auth *Auth) bool {
	if auth == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(auth.StatusMessage), "unauthorized") {
		return true
	}
	return auth.LastError != nil && (auth.LastError.StatusCode() == http.StatusUnauthorized || strings.EqualFold(strings.TrimSpace(auth.LastError.Code), "unauthorized"))
}

func isUnauthorizedModelState(state *ModelState) bool {
	if state == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(state.StatusMessage), "unauthorized") {
		return true
	}
	return state.LastError != nil && (state.LastError.StatusCode() == http.StatusUnauthorized || strings.EqualFold(strings.TrimSpace(state.LastError.Code), "unauthorized"))
}

func refreshedUnauthorizedModels(before, after *Auth) []string {
	if before == nil || after == nil {
		return nil
	}
	models := make([]string, 0)
	for model, state := range before.ModelStates {
		if !isUnauthorizedModelState(state) {
			continue
		}
		if next := after.ModelStates[model]; next == nil || !isUnauthorizedModelState(next) {
			models = append(models, model)
		}
	}
	return models
}

func resumeRefreshedModels(authID string, models []string) {
	for _, model := range models {
		registry.GetGlobalRegistry().ResumeClientModel(authID, model)
	}
}

// logEntryWithRequestID returns a logrus entry with request_id field if available in context.
func logEntryWithRequestID(ctx context.Context) *log.Entry {
	if ctx == nil {
		return log.NewEntry(log.StandardLogger())
	}
	if reqID := logging.GetRequestID(ctx); reqID != "" {
		return log.WithField("request_id", reqID)
	}
	return log.NewEntry(log.StandardLogger())
}
