package cluster

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/node"
	"gorm.io/gorm"
)

const (
	homeConfigModelsMetadataKey           = "home_config_models"
	antigravityCapabilityHintsMetadataKey = "antigravity_capability_hints"
)

type RuntimeAdapter struct {
	repo      *Repository
	index     map[string]AuthIndex
	versions  map[string]int64
	fullCache map[string]*coreauth.Auth
	homeIP    string
	homePort  int
	mu        sync.RWMutex
}

// NewRuntimeAdapter creates a new runtime adapter.
func NewRuntimeAdapter(repo *Repository, homeIP string, homePort ...int) *RuntimeAdapter {
	port := 0
	if len(homePort) > 0 && homePort[0] > 0 {
		port = homePort[0]
	}
	return &RuntimeAdapter{
		repo:      repo,
		index:     make(map[string]AuthIndex),
		versions:  make(map[string]int64),
		fullCache: make(map[string]*coreauth.Auth),
		homeIP:    strings.TrimSpace(homeIP),
		homePort:  port,
	}
}

// SetHomePort updates the advertised Home port used for future usage records.
func (a *RuntimeAdapter) SetHomePort(port int) {
	if a == nil || port <= 0 {
		return
	}
	a.mu.Lock()
	a.homePort = port
	a.mu.Unlock()
}

// Enabled handles an enabled.
func (a *RuntimeAdapter) Enabled() bool {
	return a != nil && a.repo != nil
}

// LoadIndex loads an index.
func (a *RuntimeAdapter) LoadIndex(ctx context.Context) error {
	// Validate input data before converting it into runtime state.
	if !a.Enabled() {
		return fmt.Errorf("cluster runtime adapter is disabled")
	}
	indexes, errIndexes := a.repo.ListAuthIndex(ctx)
	if errIndexes != nil {
		return errIndexes
	}
	next := make(map[string]AuthIndex, len(indexes))
	nextVersions := make(map[string]int64, len(indexes))
	for _, item := range indexes {
		uuid := strings.TrimSpace(item.UUID)
		if uuid == "" {
			continue
		}
		item.UUID = uuid
		item.ID = uuid
		item.Index = uuid
		item.Attributes = cloneStringMap(item.Attributes)
		item.ModelMetadata = cloneModelMetadata(item.ModelMetadata)
		item.ModelStates = cloneModelStateMap(item.ModelStates)
		item.DisableCooling = cloneOptionalBool(item.DisableCooling)
		next[uuid] = item
		nextVersions[uuid] = item.Version
	}

	a.mu.Lock()
	for uuid, knownVersion := range a.versions {
		loadedVersion, loaded := nextVersions[uuid]
		current, active := a.index[uuid]
		switch {
		case !loaded, knownVersion > loadedVersion:
			nextVersions[uuid] = knownVersion
			if active {
				current.Attributes = cloneStringMap(current.Attributes)
				current.ModelMetadata = cloneModelMetadata(current.ModelMetadata)
				current.ModelStates = cloneModelStateMap(current.ModelStates)
				next[uuid] = current
			} else {
				delete(next, uuid)
			}
		case knownVersion == loadedVersion && !active:
			// Equal-version active data cannot supersede a deletion tombstone.
			delete(next, uuid)
		}
	}
	a.index = next
	a.versions = nextVersions
	a.fullCache = make(map[string]*coreauth.Auth)
	a.mu.Unlock()
	return nil
}

// LoadAuthIndex loads an auth index.
func (a *RuntimeAdapter) LoadAuthIndex(ctx context.Context) error {
	return a.LoadIndex(ctx)
}

// LoadConfigYAML loads a config yaml.
func (a *RuntimeAdapter) LoadConfigYAML(ctx context.Context) ([]byte, error) {
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	_, payload, errConfig := a.repo.LoadConfigAsRuntimeConfig(ctx)
	if errConfig != nil {
		return nil, errConfig
	}
	return payload, nil
}

// StoreUsagePayload stores an usage payload with its trusted Home receive time
// and reports whether it was newly inserted (false when deduplicated).
func (a *RuntimeAdapter) StoreUsagePayload(ctx context.Context, payload string, receivedAt time.Time) (bool, error) {
	if !a.Enabled() {
		return false, fmt.Errorf("cluster runtime adapter is disabled")
	}
	a.mu.RLock()
	metadata := UsageRuntimeMetadata{
		HomeIP:     a.homeIP,
		HomePort:   a.homePort,
		ReceivedAt: receivedAt,
	}
	a.mu.RUnlock()
	_, inserted, errAppend := a.repo.AppendUsageWithRuntimeOutcome(ctx, payload, metadata)
	return inserted, errAppend
}

// DeliverPluginUsage fences pending delivery and persists its completion marker.
func (a *RuntimeAdapter) DeliverPluginUsage(ctx context.Context, payload string, deliver func() error) error {
	if !a.Enabled() {
		return fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.DeliverPluginUsage(ctx, payload, deliver)
}

// StoreAppLogPayload stores a CPA app log payload.
func (a *RuntimeAdapter) StoreAppLogPayload(ctx context.Context, clientIP string, payload string) error {
	if !a.Enabled() {
		return fmt.Errorf("cluster runtime adapter is disabled")
	}
	_, errAppend := a.repo.AppendAppLog(ctx, clientIP, a.homeIP, payload)
	return errAppend
}

// KVGet returns an active KV value.
func (a *RuntimeAdapter) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if !a.Enabled() {
		return nil, false, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVGet(ctx, key)
}

// KVSet writes a KV value.
func (a *RuntimeAdapter) KVSet(ctx context.Context, key string, value []byte, ttl time.Duration, mode string) (bool, error) {
	if !a.Enabled() {
		return false, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVSet(ctx, key, value, ttl, KVSetMode(strings.ToLower(strings.TrimSpace(mode))))
}

// KVCompareAndSwap writes a KV value only when the active state matches the expected state.
func (a *RuntimeAdapter) KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error) {
	if !a.Enabled() {
		return false, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVCompareAndSwap(ctx, key, expected, expectedExists, value, ttl)
}

// KVDel deletes active KV values.
func (a *RuntimeAdapter) KVDel(ctx context.Context, keys []string) (int64, error) {
	if !a.Enabled() {
		return 0, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVDel(ctx, keys)
}

// KVExpire updates a KV TTL.
func (a *RuntimeAdapter) KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if !a.Enabled() {
		return false, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVExpire(ctx, key, ttl)
}

// KVTTL returns a Redis-compatible KV TTL.
func (a *RuntimeAdapter) KVTTL(ctx context.Context, key string) (int64, error) {
	if !a.Enabled() {
		return 0, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVTTL(ctx, key)
}

// KVIncrBy increments a KV integer.
func (a *RuntimeAdapter) KVIncrBy(ctx context.Context, key string, delta int64) (int64, error) {
	if !a.Enabled() {
		return 0, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVIncrBy(ctx, key, delta)
}

// KVMGet returns KV values in request order.
func (a *RuntimeAdapter) KVMGet(ctx context.Context, keys []string) ([]home.KVGetResult, error) {
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	results, errMGet := a.repo.KVMGet(ctx, keys)
	if errMGet != nil {
		return nil, errMGet
	}
	out := make([]home.KVGetResult, 0, len(results))
	for _, result := range results {
		out = append(out, home.KVGetResult{Value: result.Value, Found: result.Found})
	}
	return out, nil
}

// KVMSet atomically writes KV values.
func (a *RuntimeAdapter) KVMSet(ctx context.Context, pairs map[string][]byte) error {
	if !a.Enabled() {
		return fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVMSet(ctx, pairs)
}

// KVPurgeExpired deletes expired KV rows.
func (a *RuntimeAdapter) KVPurgeExpired(ctx context.Context, now time.Time, limit int) (int64, error) {
	if !a.Enabled() {
		return 0, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.KVPurgeExpired(ctx, now, limit)
}

// ReplacePluginStatus stores the latest plugin status report for a node.
func (a *RuntimeAdapter) ReplacePluginStatus(ctx context.Context, nodeType string, status node.PluginTaskStatus) error {
	if !a.Enabled() {
		return fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.ReplacePluginStatus(ctx, nodeType, status)
}

// ListPendingPluginTasks returns plugin tasks that the node has not acked yet.
func (a *RuntimeAdapter) ListPendingPluginTasks(ctx context.Context, nodeType string, nodeID string) ([]node.PluginTask, error) {
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.ListPendingPluginTasks(ctx, nodeType, nodeID)
}

// AllowedAuthIDsForAPIKey returns auth IDs allowed by API-key channel bindings.
func (a *RuntimeAdapter) AllowedAuthIDsForAPIKey(ctx context.Context, apiKey string) ([]string, error) {
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.AllowedAuthIDsForAPIKey(ctx, apiKey)
}

// AllowedDispatchIDsForAPIKey returns auth and model IDs allowed by API-key bindings.
func (a *RuntimeAdapter) AllowedDispatchIDsForAPIKey(ctx context.Context, apiKey string) ([]string, []string, error) {
	if !a.Enabled() {
		return nil, nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.AllowedDispatchIDsForAPIKey(ctx, apiKey)
}

// AllowedDispatchIDsForAPIKeyModel returns auth and model IDs after applying model-specific channel bindings.
func (a *RuntimeAdapter) AllowedDispatchIDsForAPIKeyModel(ctx context.Context, apiKey string, modelID string) ([]string, []string, error) {
	if !a.Enabled() {
		return nil, nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.AllowedDispatchIDsForAPIKeyModel(ctx, apiKey, modelID)
}

// AllowedUsageIDsForAPIKeyModel resolves completed-usage permissions without billing admission.
func (a *RuntimeAdapter) AllowedUsageIDsForAPIKeyModel(ctx context.Context, apiKey string, modelID string) ([]string, []string, error) {
	if !a.Enabled() {
		return nil, nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.AllowedUsageIDsForAPIKeyModel(ctx, apiKey, modelID)
}

// ModelAccessForAPIKey loads the credential/model policy used by model listings.
func (a *RuntimeAdapter) ModelAccessForAPIKey(ctx context.Context, apiKey string) (*coreauth.ModelAccess, error) {
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.ModelAccessForAPIKey(ctx, apiKey)
}

// AllowedModelIDsForAPIKey returns model IDs allowed by API-key model group bindings.
func (a *RuntimeAdapter) AllowedModelIDsForAPIKey(ctx context.Context, apiKey string) ([]string, error) {
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.AllowedModelIDsForAPIKey(ctx, apiKey)
}

// ValidateAPIKey reports whether an API key is active in the cluster database.
func (a *RuntimeAdapter) ValidateAPIKey(ctx context.Context, apiKey string) (bool, error) {
	if !a.Enabled() {
		return false, fmt.Errorf("cluster runtime adapter is disabled")
	}
	return a.repo.ValidateAPIKey(ctx, apiKey)
}

// List returns the available entries.
func (a *RuntimeAdapter) List(ctx context.Context) ([]*coreauth.Auth, error) {
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	auths, errAuths := a.repo.ListAuths(ctx)
	if errAuths != nil {
		return nil, errAuths
	}
	for _, auth := range auths {
		normalizeAuthUUID(auth)
	}
	return auths, nil
}

// Save stores save.
func (a *RuntimeAdapter) Save(ctx context.Context, auth *coreauth.Auth) (string, error) {
	id, stateVersion, errSave := a.SaveWithStateVersion(ctx, auth)
	if errSave == nil && auth != nil && stateVersion > 0 {
		auth.StateVersion = stateVersion
	}
	return id, errSave
}

// SaveWithStateVersion stores auth and returns the accepted persisted revision.
// A zero revision means the snapshot was stale and intentionally ignored.
func (a *RuntimeAdapter) SaveWithStateVersion(ctx context.Context, auth *coreauth.Auth) (string, int64, error) {
	// Prepare filesystem state before committing the write.
	if !a.Enabled() {
		return "", 0, fmt.Errorf("cluster runtime adapter is disabled")
	}
	auth = normalizeAuthUUID(auth)
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return "", 0, fmt.Errorf("cluster auth uuid is required")
	}
	saveAuth := auth.Clone()
	knownVersion, active := a.authStateMarker(auth.ID)
	if saveAuth.StateVersion <= 0 && knownVersion > 0 {
		if !active {
			return auth.ID, 0, nil
		}
		saveAuth.StateVersion = knownVersion
	}
	record, result, errRecord := a.repo.UpsertAuthWithResult(ctx, saveAuth, "update")
	if errRecord != nil {
		return "", 0, errRecord
	}
	if record == nil {
		return "", 0, fmt.Errorf("cluster auth save returned no record")
	}
	if record.DeletedAt.Valid {
		a.RemoveAuthIndexVersion(auth.ID, record.Version)
		return auth.ID, 0, nil
	}
	if result == UpsertResultUnchanged && saveAuth.StateVersion > 0 && record.Version > saveAuth.StateVersion {
		if errRefresh := a.RefreshAuthIndex(ctx, auth.ID); errRefresh != nil {
			return "", 0, errRefresh
		}
		return auth.ID, 0, nil
	}

	saveAuth.StateVersion = record.Version
	saveAuth.CredentialIdentityVersion = quotaCredentialIdentityVersion(*record)
	auth.CredentialIdentityVersion = saveAuth.CredentialIdentityVersion
	a.cacheAuthSnapshot(auth.ID, record, saveAuth)
	return auth.ID, record.Version, nil
}

// MutateAuthState implements coreauth.StateMutator. It applies mutate to the
// persisted auth row under the cluster write lock so availability transitions
// stay atomic across Home nodes, then refreshes the local index and cache.
func (a *RuntimeAdapter) MutateAuthState(ctx context.Context, id string, mutate func(auth *coreauth.Auth) coreauth.StateMutation) (*coreauth.Auth, error) {
	// Keep validation before state changes so failures leave existing data intact.
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	uuid := strings.TrimSpace(id)
	if uuid == "" {
		return nil, fmt.Errorf("cluster auth uuid is required")
	}
	auth, record, changed, errMutate := a.repo.mutateAuthState(ctx, uuid, "update", mutate)
	if errors.Is(errMutate, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("%w: %w", coreauth.ErrAuthNotFound, errMutate)
	}
	if errMutate != nil {
		return nil, errMutate
	}
	if auth == nil {
		return nil, nil
	}
	if !changed {
		// Advance the known revision without caching the returned full snapshot.
		// This fences an older changed mutation that may still be in flight.
		if !a.observeAuthSnapshot(uuid, record, auth) {
			return a.GetFullAuth(ctx, uuid)
		}
		return auth, nil
	}
	if !a.cacheAuthSnapshot(uuid, record, auth) {
		return a.GetFullAuth(ctx, uuid)
	}
	return auth, nil
}

// cacheAuthSnapshot installs a database snapshot only when it is not older
// than the newest auth revision already observed by this runtime.
func (a *RuntimeAdapter) cacheAuthSnapshot(uuid string, record *AuthRecord, auth *coreauth.Auth) bool {
	if a == nil || auth == nil {
		return false
	}
	item := authIndexFromRecord(record, auth)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.authSnapshotSupersededLocked(uuid, item.Version) {
		return false
	}
	a.storeAuthIndexLocked(uuid, item)
	if a.fullCache == nil {
		a.fullCache = make(map[string]*coreauth.Auth)
	}
	cached := auth.Clone()
	cached.StateVersion = item.Version
	cached.RuntimeDisableCooling = cloneOptionalBool(item.DisableCooling)
	a.fullCache[uuid] = cached
	return true
}

// observeAuthSnapshot advances the known active revision and invalidates full
// auth data without allowing an equal-version tombstone to be resurrected.
func (a *RuntimeAdapter) observeAuthSnapshot(uuid string, record *AuthRecord, auth *coreauth.Auth) bool {
	if a == nil || auth == nil {
		return false
	}
	item := authIndexFromRecord(record, auth)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.authSnapshotSupersededLocked(uuid, item.Version) {
		return false
	}
	a.storeAuthIndexLocked(uuid, item)
	if a.fullCache != nil {
		delete(a.fullCache, uuid)
	}
	return true
}

func (a *RuntimeAdapter) authSnapshotSupersededLocked(uuid string, version int64) bool {
	knownVersion := a.versions[uuid]
	if knownVersion > version {
		return true
	}
	_, active := a.index[uuid]
	return knownVersion > 0 && knownVersion == version && !active
}

func (a *RuntimeAdapter) storeAuthIndexLocked(uuid string, item AuthIndex) {
	if a.index == nil {
		a.index = make(map[string]AuthIndex)
	}
	if a.versions == nil {
		a.versions = make(map[string]int64)
	}
	item.Attributes = cloneStringMap(item.Attributes)
	item.ModelMetadata = cloneModelMetadata(item.ModelMetadata)
	item.ModelStates = cloneModelStateMap(item.ModelStates)
	item.DisableCooling = cloneOptionalBool(item.DisableCooling)
	a.index[uuid] = item
	a.versions[uuid] = item.Version
}

// Delete handles delete.
func (a *RuntimeAdapter) Delete(ctx context.Context, id string) error {
	if !a.Enabled() {
		return fmt.Errorf("cluster runtime adapter is disabled")
	}
	uuid := strings.TrimSpace(id)
	if uuid == "" {
		return fmt.Errorf("cluster auth uuid is required")
	}
	deletedVersion, errDelete := a.repo.SoftDeleteAuthWithVersion(ctx, uuid)
	if errDelete != nil {
		return errDelete
	}
	a.RemoveAuthIndexVersion(uuid, deletedVersion)
	return nil
}

// RefreshAuthIndex refreshes refresh auth index.
func (a *RuntimeAdapter) RefreshAuthIndex(ctx context.Context, uuid string) error {
	// Resolve credential context before calling upstream OAuth services.
	if !a.Enabled() {
		return fmt.Errorf("cluster runtime adapter is disabled")
	}
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return fmt.Errorf("cluster auth uuid is required")
	}

	observedVersion, observedActive := a.authStateMarker(uuid)
	auth, record, errAuth := a.repo.GetAuth(ctx, uuid)
	if errAuth != nil {
		if errors.Is(errAuth, gorm.ErrRecordNotFound) {
			a.removeAuthIndexIfUnchanged(uuid, observedVersion, observedActive)
			return nil
		}
		return errAuth
	}

	a.observeAuthSnapshot(uuid, record, auth)
	return nil
}

// normalizeAuthUUID normalizes an auth uuid.
func normalizeAuthUUID(auth *coreauth.Auth) *coreauth.Auth {
	if auth == nil {
		return nil
	}
	uuid := strings.TrimSpace(auth.ID)
	if uuid == "" {
		uuid = strings.TrimSpace(auth.Index)
	}
	auth.ID = uuid
	auth.Index = uuid
	return auth
}

// ApplyEvent updates apply event.
func (a *RuntimeAdapter) ApplyEvent(ctx context.Context, event ClusterEventRecord) error {
	if !strings.EqualFold(strings.TrimSpace(event.Scope), "auth") {
		return nil
	}
	uuid := strings.TrimSpace(event.EntityUUID)
	if uuid == "" {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(event.Op), "delete") {
		a.RemoveAuthIndexVersion(uuid, event.Version)
		return nil
	}
	return a.RefreshAuthIndex(ctx, uuid)
}

// RemoveAuthIndex removes an auth index while retaining its known revision.
func (a *RuntimeAdapter) RemoveAuthIndex(uuid string) {
	a.RemoveAuthIndexVersion(uuid, 0)
}

// RemoveAuthIndexVersion records a deletion tombstone before evicting auth data.
func (a *RuntimeAdapter) RemoveAuthIndexVersion(uuid string, version int64) {
	if a == nil {
		return
	}
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	knownVersion := a.versions[uuid]
	if version <= 0 {
		version = knownVersion
	}
	if version < knownVersion {
		return
	}
	if a.versions == nil {
		a.versions = make(map[string]int64)
	}
	a.versions[uuid] = version
	if a.index != nil {
		delete(a.index, uuid)
	}
	if a.fullCache != nil {
		delete(a.fullCache, uuid)
	}
}

func (a *RuntimeAdapter) authStateMarker(uuid string) (int64, bool) {
	if a == nil {
		return 0, false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	version := a.versions[uuid]
	_, active := a.index[uuid]
	return version, active
}

// ObservedAuthState returns the newest auth revision and active state known to this runtime.
func (a *RuntimeAdapter) ObservedAuthState(uuid string) (int64, bool) {
	return a.authStateMarker(strings.TrimSpace(uuid))
}

func (a *RuntimeAdapter) removeAuthIndexIfUnchanged(uuid string, observedVersion int64, observedActive bool) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	currentVersion := a.versions[uuid]
	_, currentActive := a.index[uuid]
	if currentVersion != observedVersion || currentActive != observedActive {
		return false
	}
	if a.versions == nil {
		a.versions = make(map[string]int64)
	}
	a.versions[uuid] = observedVersion
	if a.index != nil {
		delete(a.index, uuid)
	}
	if a.fullCache != nil {
		delete(a.fullCache, uuid)
	}
	return true
}

// GetFullAuth returns a full auth.
func (a *RuntimeAdapter) GetFullAuth(ctx context.Context, uuid string) (*coreauth.Auth, error) {
	// Normalize auth state before updating runtime indexes.
	if !a.Enabled() {
		return nil, fmt.Errorf("cluster runtime adapter is disabled")
	}
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return nil, fmt.Errorf("cluster auth uuid is required")
	}

	for {
		a.mu.RLock()
		if cached := a.fullCache[uuid]; cached != nil {
			a.mu.RUnlock()
			return cached.Clone(), nil
		}
		observedVersion := a.versions[uuid]
		_, observedActive := a.index[uuid]
		a.mu.RUnlock()

		auth, record, errAuth := a.repo.GetAuth(ctx, uuid)
		if errAuth != nil {
			if errors.Is(errAuth, gorm.ErrRecordNotFound) {
				if !a.removeAuthIndexIfUnchanged(uuid, observedVersion, observedActive) {
					continue
				}
				return nil, coreauth.ErrFullAuthNotFound
			}
			return nil, errAuth
		}
		if auth == nil {
			return nil, nil
		}
		auth.ID = uuid
		auth.Index = uuid
		auth.RuntimeRefreshBlocked = coreauth.RefreshBlocksDispatch(auth)

		item := authIndexFromRecord(record, auth)
		a.mu.Lock()
		if a.authSnapshotSupersededLocked(uuid, item.Version) {
			a.mu.Unlock()
			if ctx != nil {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
				}
			}
			continue
		}
		a.storeAuthIndexLocked(uuid, item)
		if a.fullCache == nil {
			a.fullCache = make(map[string]*coreauth.Auth)
		}
		cached := auth.Clone()
		cached.StateVersion = item.Version
		cached.RuntimeDisableCooling = cloneOptionalBool(item.DisableCooling)
		a.fullCache[uuid] = cached
		a.mu.Unlock()
		return cached.Clone(), nil
	}
}

// InvalidateFullAuth invalidates a full auth.
func (a *RuntimeAdapter) InvalidateFullAuth(uuid string) {
	if a == nil {
		return
	}
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return
	}
	a.mu.Lock()
	if a.fullCache != nil {
		delete(a.fullCache, uuid)
	}
	a.mu.Unlock()
}

// ListMinimalAuths returns a minimal auths.
func (a *RuntimeAdapter) ListMinimalAuths() []*coreauth.Auth {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	keys := make([]string, 0, len(a.index))
	for uuid := range a.index {
		keys = append(keys, uuid)
	}
	sort.Strings(keys)
	out := make([]*coreauth.Auth, 0, len(keys))
	for _, uuid := range keys {
		item := a.index[uuid]
		out = append(out, authFromIndex(item))
	}
	a.mu.RUnlock()
	return out
}

// authIndexFromRecord derives auth index from record.
func authIndexFromRecord(record *AuthRecord, auth *coreauth.Auth) AuthIndex {
	// Normalize auth state before updating runtime indexes.
	item := AuthIndex{}
	disableCooling := cloneOptionalBool(auth.DisableCoolingOverride())
	if record != nil {
		item.UUID = strings.TrimSpace(record.UUID)
		item.Version = record.Version
		item.ID = item.UUID
		item.Index = item.UUID
		item.Provider = record.Provider
		item.Label = record.Label
		item.Prefix = record.Prefix
		item.Status = record.Status
		item.Disabled = record.Disabled
		item.Unavailable = record.Unavailable
		item.BaseURL = record.BaseURL
		item.ModelsHash = record.ModelsHash
	}
	if auth != nil {
		item.CredentialIdentityVersion = auth.CredentialIdentityVersion
		if item.UUID == "" {
			item.UUID = strings.TrimSpace(auth.ID)
			item.ID = item.UUID
			item.Index = item.UUID
		}
		item.Status = auth.Status
		item.Disabled = auth.Disabled
		item.Unavailable = auth.Unavailable
		item.ProxyURL = strings.TrimSpace(auth.ProxyURL)
		item.RefreshBlocked = coreauth.RefreshBlocksDispatch(auth)
		view := sdk.Auth{Provider: auth.Provider, Attributes: auth.Attributes, Metadata: auth.Metadata, NextRefreshAfter: auth.NextRefreshAfter}
		auth.Renewal.Restore(&view)
		item.NextRefreshAfter = view.NextRefreshAfter
		item.SessionExpiry = view.SessionTokenExpiry()
		item.NextRetryAfter = auth.NextRetryAfter
		item.CredentialCooldowns = auth.CredentialCooldowns
		item.CredentialObservedAt = auth.CredentialObservedAt
		item.DevinQuotaObservedAt = auth.DevinQuotaObservedAt
		item.QuotaResetAt = auth.QuotaResetAt
		item.Quota = auth.Quota
		item.ModelStates = auth.ModelStates
		item.Attributes = cloneStringMap(auth.Attributes)
		if item.Attributes[sdk.AttributeAuthKind] != "" && sdk.IsCodexUseSIWC(&view) {
			item.Attributes[sdk.AttributeAuthKind] = sdk.AuthKindOAuth
		}
		item.ModelMetadata = modelMetadataFromAuth(auth)
		item.DisableCooling = disableCooling
		if item.Version == 0 {
			item.Version = auth.StateVersion
		}
	}
	return item
}

// authFromIndex derives auth from index.
func authFromIndex(item AuthIndex) *coreauth.Auth {
	// Normalize auth state before updating runtime indexes.
	uuid := strings.TrimSpace(item.UUID)
	if uuid == "" {
		uuid = strings.TrimSpace(item.ID)
	}
	attrs := cloneStringMap(item.Attributes)
	if attrs == nil {
		attrs = make(map[string]string)
	}
	if item.BaseURL != "" {
		if _, ok := attrs["base_url"]; !ok {
			attrs["base_url"] = item.BaseURL
		}
	}
	if item.ModelsHash != "" {
		if _, ok := attrs["models_hash"]; !ok {
			attrs["models_hash"] = item.ModelsHash
		}
	}
	metadata := cloneModelMetadata(item.ModelMetadata)
	return &coreauth.Auth{
		ID:                    uuid,
		Index:                 uuid,
		StateVersion:          item.Version,
		Provider:              item.Provider,
		Label:                 item.Label,
		Prefix:                item.Prefix,
		Status:                item.Status,
		Disabled:              item.Disabled,
		Unavailable:           item.Unavailable,
		ProxyURL:              item.ProxyURL,
		RuntimeProjection:     true,
		RuntimeRefreshBlocked: item.RefreshBlocked,
		RuntimeSessionExpiry:  item.SessionExpiry,
		NextRefreshAfter:      item.NextRefreshAfter,
		NextRetryAfter:        item.NextRetryAfter,
		CredentialCooldowns:   item.CredentialCooldowns,
		CredentialObservedAt:  item.CredentialObservedAt,
		DevinQuotaObservedAt:  item.DevinQuotaObservedAt,
		QuotaResetAt:          item.QuotaResetAt,
		Quota:                 item.Quota,
		ModelStates:           cloneModelStateMap(item.ModelStates),
		Attributes:            attrs,
		Metadata:              metadata,
		RuntimeDisableCooling: cloneOptionalBool(item.DisableCooling),

		CredentialIdentityVersion: item.CredentialIdentityVersion,
	}
}

// modelMetadataFromAuth keeps only Home-owned metadata needed for minimal
// runtime scheduling and model registration.
func modelMetadataFromAuth(auth *coreauth.Auth) map[string]any {
	if auth == nil {
		return nil
	}
	metadata := make(map[string]any, 4)
	// Keep inferred kinds available without changing the attributes that
	// model probes compare with the full credential.
	if strings.TrimSpace(auth.Attributes[sdk.AttributeAuthKind]) == "" {
		if kind := auth.AuthKind(); kind != "" {
			metadata[sdk.AttributeAuthKind] = kind
		}
	}
	// Plugin-specific kinds such as setup_token can depend on the file's
	// explicit metadata even when the plugin supplies its own attribute.
	if kind, _ := auth.Metadata[sdk.AttributeAuthKind].(string); strings.TrimSpace(kind) != "" && auth.Attributes[sdk.AttributeAuthKind] != "" {
		metadata[sdk.AttributeAuthKind] = strings.TrimSpace(kind)
	}
	if raw, ok := auth.Metadata[homeConfigModelsMetadataKey]; ok && raw != nil {
		metadata[homeConfigModelsMetadataKey] = raw
	}
	if raw, ok := auth.Metadata[antigravityCapabilityHintsMetadataKey]; ok && raw != nil {
		metadata[antigravityCapabilityHintsMetadataKey] = cloneMetadataValue(raw)
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		if value, exists := auth.Metadata["aicode_scope_granted"]; exists {
			granted, _ := value.(bool)
			metadata["aicode_scope_granted"] = granted
		}
		for _, key := range []string{"project_id", "projectId", "project", "base_url", "user_agent", "auth_mode", "authMode"} {
			if s, ok := auth.Metadata[key].(string); ok && strings.TrimSpace(s) != "" {
				metadata[key] = strings.TrimSpace(s)
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "copilot") {
		for _, key := range []string{"base_url", "account_id"} {
			if value, ok := auth.Metadata[key].(string); ok {
				metadata[key] = value
			}
		}
		if expiry, ok := auth.ExpirationTime(); ok {
			metadata["expired"] = expiry.UTC().Format(time.RFC3339Nano)
		}
		if grant := auth.CopilotGrantFingerprint(); grant != "" {
			metadata[coreauth.CopilotGrantFingerprintKey] = grant
		}
	}
	if requestRetry, ok := auth.RequestRetryOverride(); ok {
		metadata["request_retry"] = requestRetry
	}
	if rules, exists := auth.Metadata["request_scoped_errors"]; exists && rules != nil {
		metadata["request_scoped_errors"] = cloneMetadataValue(rules)
	} else if rules, exists := auth.Metadata["request-scoped-errors"]; exists && rules != nil {
		metadata["request_scoped_errors"] = cloneMetadataValue(rules)
	}
	if sdk.AuthWebsocketsEnabled(&sdk.Auth{Attributes: auth.Attributes, Metadata: auth.Metadata}) {
		metadata["websockets"] = true
	}
	if weight, exists := auth.Metadata["weight"]; exists {
		metadata["weight"] = weight
	}
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

// cloneModelStateMap clones a per-model state map.
func cloneModelStateMap(in map[string]*coreauth.ModelState) map[string]*coreauth.ModelState {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]*coreauth.ModelState, len(in))
	for key, state := range in {
		out[key] = state.Clone()
	}
	return out
}

func cloneOptionalBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// cloneModelMetadata clones model metadata.
func cloneModelMetadata(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = cloneMetadataValue(value)
	}
	return out
}

func cloneMetadataValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			out[k] = cloneMetadataValue(v)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, v := range typed {
			out[i] = cloneMetadataValue(v)
		}
		return out
	case []string:
		return append([]string(nil), typed...)
	default:
		return value
	}
}

// cloneStringMap clones a string map.
func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
