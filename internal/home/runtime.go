package home

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	cpasdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	copilotauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	sdkpluginhost "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginstore"
	"github.com/router-for-me/CLIProxyAPIHome/internal/access"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/concurrency"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	homeerrors "github.com/router-for-me/CLIProxyAPIHome/internal/errors"
	"github.com/router-for-me/CLIProxyAPIHome/internal/managementasset"
	"github.com/router-for-me/CLIProxyAPIHome/internal/node"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/util"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type Runtime struct {
	stateApplyMu sync.Mutex
	cfgMu        sync.RWMutex
	cfg          *config.Config

	authDir    string
	configPath string

	configSubsMu    sync.Mutex
	nextConfigSubID uint64
	configSubs      map[uint64]func(payload []byte) error

	accessManager           *access.Manager
	coreManager             *coreauth.Manager
	pluginHost              *sdkpluginhost.Host
	pluginSyncMu            sync.Mutex
	pluginStoreSync         map[string]pluginStoreSyncState
	pluginStoreAuthResolver func(context.Context) ([]pluginstore.ResolvedAuthConfig, error)
	pluginSyncConfigLoader  func(context.Context) (*config.Config, error)
	pluginSyncNodeActive    func(context.Context, string, string) (bool, error)
	pluginSyncHTTPClient    pluginstore.HTTPDoer

	localExecutorCatalogMu     sync.Mutex
	localExecutorStopped       bool
	localExecutorReadRevision  atomic.Uint64
	localExecutorConfig        *config.Config
	localExecutorCatalogs      map[string]*localExecutorCatalog
	localExecutorCatalogLoader localExecutorCatalogLoader
	localExecutorArtifactMu    sync.Mutex
	localExecutorWorkers       map[string]int

	clusterAdapter       ClusterAdapter
	sessionAffinityStore coreauth.SessionAffinityStore
	concurrencyAdmitter  ConcurrencyAdmitter
	clusterRefresh       func(context.Context, string, string) ([]byte, error)
	originalStore        coreauth.Store

	cancel context.CancelFunc

	copilotMu       sync.RWMutex
	copilotAccounts map[string]copilotAccountModels
	copilotProbes   map[string]*copilotAccountIdentity
	copilotWake     chan struct{}
	copilotDone     chan struct{}

	antigravityProbeMu        sync.Mutex
	antigravityProbeWg        sync.WaitGroup
	antigravityAccountProbes  map[string]map[*antigravityAccountProbe]struct{}
	antigravityRefreshPending map[string]*antigravityModelRefreshRequest
	antigravityPersistActive  map[string]*antigravityHintPersistRequest
	antigravityPersistPending map[string]*antigravityHintPersistRequest
	antigravityRefreshWake    chan struct{}
	antigravityContext        context.Context
	antigravityCancel         context.CancelFunc

	fileWatcher interface{ Stop() error }

	// schedulerHost replaces pluginHost's scheduling surface in tests.
	schedulerHost schedulerHost
}

func (r *Runtime) SetPluginStoreAuthResolver(resolver func(context.Context) ([]pluginstore.ResolvedAuthConfig, error)) {
	if r == nil {
		return
	}
	r.pluginStoreAuthResolver = resolver
}

func (r *Runtime) resolvePluginStoreAuth(ctx context.Context) ([]pluginstore.ResolvedAuthConfig, error) {
	if r == nil || r.pluginStoreAuthResolver == nil {
		return nil, nil
	}
	return r.pluginStoreAuthResolver(ctx)
}

func (r *Runtime) SetPluginSyncConfigLoader(loader func(context.Context) (*config.Config, error)) {
	if r == nil {
		return
	}
	r.pluginSyncConfigLoader = loader
}

func (r *Runtime) pluginSyncConfig(ctx context.Context) (*config.Config, error) {
	if r == nil {
		return nil, nil
	}
	if r.pluginSyncConfigLoader != nil {
		return r.pluginSyncConfigLoader(ctx)
	}
	return r.Config(), nil
}

func (r *Runtime) SetPluginSyncNodeActive(check func(context.Context, string, string) (bool, error)) {
	if r == nil {
		return
	}
	r.pluginSyncNodeActive = check
}

func (r *Runtime) PluginSyncNodeActive(ctx context.Context, nodeID string, fingerprint string) (bool, error) {
	if r == nil || r.pluginSyncNodeActive == nil {
		return false, nil
	}
	return r.pluginSyncNodeActive(ctx, strings.TrimSpace(nodeID), strings.TrimSpace(fingerprint))
}

// ConcurrencyAdmissionRequest identifies a dispatch request for atomic admission.
type ConcurrencyAdmissionRequest struct {
	CredentialID    string
	Model           string
	Fingerprint     string
	ConnectedAt     time.Time
	Controlled      bool
	ProtocolVersion int
	// SessionAffinity must be committed atomically with admission. On conflict,
	// return coreauth.ErrSessionAffinityConflict without consuming a slot.
	SessionAffinity *coreauth.SessionAffinityCommit
}

// ConcurrencyAdmissionResult describes the credential and model admitted by the limiter.
type ConcurrencyAdmissionResult struct {
	Accounted    bool
	CredentialID string
	Model        string
}

// ConcurrencyAdmitter atomically reserves a credential concurrency slot.
type ConcurrencyAdmitter interface {
	AdmitCredentialConcurrency(context.Context, ConcurrencyAdmissionRequest) (ConcurrencyAdmissionResult, error)
}

// ConcurrencyAdmitterFunc adapts a function to ConcurrencyAdmitter.
type ConcurrencyAdmitterFunc func(context.Context, ConcurrencyAdmissionRequest) (ConcurrencyAdmissionResult, error)

func (f ConcurrencyAdmitterFunc) AdmitCredentialConcurrency(ctx context.Context, req ConcurrencyAdmissionRequest) (ConcurrencyAdmissionResult, error) {
	return f(ctx, req)
}

// DispatchResponsePreparer prebuilds both dispatch response variants before admission.
type DispatchResponsePreparer func(*DispatchResult) (unaccounted []byte, accounted []byte, err error)

// DispatchConcurrencyContext carries the request's entry protocol and admission context.
type DispatchConcurrencyContext struct {
	callerAPIKey       string
	EntryProtocol      string
	Stream             bool
	RequestID          string
	TraceID            string
	ExecutionSessionID string
	RequestedModel     string
	SessionAliases     []string
	Fingerprint        string
	ConnectedAt        time.Time
	Controlled         bool
	ProtocolVersion    int
	// RetryRound carries the zero-based CPA request retry round.
	RetryRound int
	// RetryRoundPresent distinguishes an explicit wire retry_round=0 from an
	// omitted field used by legacy CPA nodes.
	RetryRoundPresent bool
	PrepareResponse   DispatchResponsePreparer
}

type ClusterAdapter interface {
	Enabled() bool
	LoadAuthIndex(ctx context.Context) error
	ListMinimalAuths() []*coreauth.Auth
	GetFullAuth(ctx context.Context, uuid string) (*coreauth.Auth, error)
	LoadConfigYAML(ctx context.Context) ([]byte, error)
}

type clusterAuthStateObserver interface {
	ObservedAuthState(uuid string) (version int64, active bool)
}

type clusterUsageStore interface {
	StoreUsagePayload(ctx context.Context, payload string, receivedAt time.Time) (bool, error)
}

type appLogStore interface {
	StoreAppLogPayload(ctx context.Context, clientIP string, payload string) error
}

type KVGetResult struct {
	Value []byte
	Found bool
}

type kvStore interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, ttl time.Duration, mode string) (bool, error)
	KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error)
	KVDel(ctx context.Context, keys []string) (int64, error)
	KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error)
	KVTTL(ctx context.Context, key string) (int64, error)
	KVIncrBy(ctx context.Context, key string, delta int64) (int64, error)
	KVMGet(ctx context.Context, keys []string) ([]KVGetResult, error)
	KVMSet(ctx context.Context, pairs map[string][]byte) error
}

type pluginStatusStore interface {
	ReplacePluginStatus(ctx context.Context, nodeType string, status node.PluginTaskStatus) error
	ListPendingPluginTasks(ctx context.Context, nodeType string, nodeID string) ([]node.PluginTask, error)
}

type channelScopedAuthStore interface {
	AllowedAuthIDsForAPIKey(ctx context.Context, apiKey string) ([]string, error)
}

type modelScopedAuthStore interface {
	AllowedModelIDsForAPIKey(ctx context.Context, apiKey string) ([]string, error)
}

type apiKeyScopedDispatchStore interface {
	AllowedDispatchIDsForAPIKey(ctx context.Context, apiKey string) ([]string, []string, error)
}

type apiKeyModelScopedDispatchStore interface {
	AllowedDispatchIDsForAPIKeyModel(ctx context.Context, apiKey string, modelID string) ([]string, []string, error)
}

type apiKeyModelAccessStore interface {
	ModelAccessForAPIKey(ctx context.Context, apiKey string) (*coreauth.ModelAccess, error)
}

// NewRuntime creates a new runtime.
func NewRuntime(cfg *config.Config) (*Runtime, error) {
	// Keep validation before state changes so failures leave existing data intact.
	if cfg == nil {
		return nil, fmt.Errorf("home runtime: config is nil")
	}

	resolvedAuthDir, errResolveAuthDir := util.ResolveAuthDir(cfg.AuthDir)
	if errResolveAuthDir != nil {
		return nil, errResolveAuthDir
	}
	if strings.TrimSpace(resolvedAuthDir) != "" {
		cfg.AuthDir = resolvedAuthDir
	}

	store := coreauth.GetTokenStore()
	if dirSetter, ok := store.(interface{ SetBaseDir(string) }); ok {
		dirSetter.SetBaseDir(cfg.AuthDir)
	}

	selector := selectorFromConfig(cfg, nil)
	coreManager := coreauth.NewManager(store, selector, nil)
	coreManager.SetRoundTripperProvider(newDefaultRoundTripperProvider())
	coreManager.SetConfig(cfg)
	coreManager.SetOAuthModelAlias(cfg.OAuthModelAlias)
	pluginHost := newPluginHostForRuntime()

	accessManager := access.NewManager()

	runtime := &Runtime{
		cfg:             cfg,
		authDir:         cfg.AuthDir,
		accessManager:   accessManager,
		coreManager:     coreManager,
		pluginHost:      pluginHost,
		originalStore:   store,
		copilotWake:     make(chan struct{}, 1),
		copilotAccounts: make(map[string]copilotAccountModels),
	}
	coreManager.SetPluginAuthRefresher(runtime)
	coreManager.SetPluginScheduler(runtime)
	runtime.refreshAccessProviders()
	return runtime, nil
}

// SetConcurrencyAdmitter sets the admission backend used for concurrency-aware dispatch.
func (r *Runtime) SetConcurrencyAdmitter(admitter ConcurrencyAdmitter) {
	if r == nil {
		return
	}
	r.concurrencyAdmitter = admitter
}

// SetClusterAdapter sets a cluster adapter.
func (r *Runtime) SetClusterAdapter(adapter ClusterAdapter) {
	if r == nil {
		return
	}
	r.clusterAdapter = adapter
	r.sessionAffinityStore = nil
	if adapter != nil && adapter.Enabled() {
		if provider, ok := adapter.(interface {
			SessionAffinityStore() coreauth.SessionAffinityStore
		}); ok {
			r.sessionAffinityStore = provider.SessionAffinityStore()
		}
	}
	if admitter, ok := adapter.(ConcurrencyAdmitter); ok {
		r.concurrencyAdmitter = admitter
	} else {
		r.concurrencyAdmitter = nil
	}
	r.refreshAccessProviders()
	if r.coreManager != nil {
		if adapter != nil && adapter.Enabled() {
			r.coreManager.SetFullAuthResolver(adapter)
			if store, ok := adapter.(coreauth.Store); ok {
				r.coreManager.SetStore(store)
			}
		} else {
			r.coreManager.SetFullAuthResolver(nil)
			r.coreManager.SetStore(r.originalStore)
		}
		r.coreManager.SetSelector(selectorFromConfig(r.Config(), r.sessionAffinityStore))
	}
}

// SetClusterRefreshHandler sets a cluster refresh handler.
func (r *Runtime) SetClusterRefreshHandler(handler func(context.Context, string, string) ([]byte, error)) {
	if r == nil {
		return
	}
	r.clusterRefresh = handler
}

// Start starts the process.
func (r *Runtime) Start(ctx context.Context, configPath string) error {
	// Keep validation before state changes so failures leave existing data intact.
	if r == nil {
		return fmt.Errorf("home runtime: runtime is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	configPath = strings.TrimSpace(configPath)
	if configPath != "" {
		configPath = filepath.Clean(configPath)
		if !filepath.IsAbs(configPath) {
			if abs, errAbs := filepath.Abs(configPath); errAbs == nil {
				configPath = abs
			}
		}
	}

	r.cfgMu.Lock()
	r.configPath = configPath
	r.cfgMu.Unlock()

	runCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.localExecutorCatalogMu.Lock()
	r.localExecutorStopped = false
	r.localExecutorCatalogMu.Unlock()
	r.cfgMu.Lock()
	if r.antigravityCancel != nil {
		r.antigravityCancel()
	}
	r.antigravityContext, r.antigravityCancel = runCtx, cancel
	r.cfgMu.Unlock()

	if !r.clusterAutoRefreshGated() && strings.TrimSpace(r.authDir) != "" {
		if errEnsureAuthDir := os.MkdirAll(r.authDir, 0o755); errEnsureAuthDir != nil {
			return fmt.Errorf("home runtime: ensure auth dir: %w", errEnsureAuthDir)
		}
	}

	registry.StartModelCatalogUpdaters(runCtx, r.Config().Models)
	cpasdkauth.StartAntigravityVersionUpdater(runCtx)
	go r.runAntigravityModelRefresh(runCtx)
	r.registerModelRefreshCallback()
	managementasset.SetCurrentConfig(r.cfg)
	managementasset.StartAutoUpdater(context.Background(), configPath)

	if errPluginSync := r.syncPluginStoreManifests(runCtx, r.Config()); errPluginSync != nil {
		return errPluginSync
	}
	r.reconcilePluginArtifacts(runCtx, nil, r.Config())
	r.applyPluginConfig(runCtx, r.Config())

	if errLoad := r.loadAuths(runCtx); errLoad != nil {
		return errLoad
	}

	r.copilotDone = make(chan struct{})
	go r.runCopilotDiscovery(runCtx, r.copilotDone)

	clusterMode := r.clusterAutoRefreshGated()
	if clusterMode {
		log.Infof("core auth auto-refresh waiting for cluster master")
	} else {
		r.StartAutoRefresh(context.Background())
	}

	if clusterMode {
		log.Infof("hot reload file watcher disabled in cluster mode")
	} else {
		if errWatch := r.startFileWatcher(runCtx, configPath); errWatch != nil {
			return errWatch
		}
	}

	return nil
}

// Stop stops the process.
func (r *Runtime) Stop() {
	if r == nil {
		return
	}
	r.localExecutorCatalogMu.Lock()
	r.localExecutorStopped = true
	r.localExecutorReadRevision.Add(1)
	for _, catalog := range r.localExecutorCatalogs {
		catalog.cancel()
	}
	clear(r.localExecutorCatalogs)
	r.localExecutorCatalogMu.Unlock()
	r.cfgMu.Lock()
	antigravityCancel := r.antigravityCancel
	r.antigravityCancel = nil
	stoppedCtx, stopAntigravity := context.WithCancel(context.Background())
	stopAntigravity()
	r.antigravityContext = stoppedCtx
	r.cfgMu.Unlock()
	if antigravityCancel != nil {
		antigravityCancel()
	}
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	if r.copilotDone != nil {
		<-r.copilotDone
		r.copilotDone = nil
	}
	if r.fileWatcher != nil {
		_ = r.fileWatcher.Stop()
		r.fileWatcher = nil
	}
	if r.pluginHost != nil {
		r.pluginHost.ShutdownAll()
	}
	r.StopAutoRefresh()
	r.cancelStaleAntigravityProbes("")
	r.WaitAntigravityProbes()
	if r.coreManager != nil {
		r.coreManager.Shutdown()
	}
}

// StartAutoRefresh starts an auto refresh.
func (r *Runtime) StartAutoRefresh(ctx context.Context) {
	if r == nil || r.coreManager == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	interval := 15 * time.Minute
	r.coreManager.StartAutoRefresh(ctx, interval)
	log.Infof("core auth auto-refresh started (interval=%s)", interval)
}

// StopAutoRefresh stops an auto refresh.
func (r *Runtime) StopAutoRefresh() {
	if r == nil || r.coreManager == nil {
		return
	}
	r.coreManager.StopAutoRefresh()
}

// clusterAutoRefreshGated handles a cluster auto refresh gated.
func (r *Runtime) clusterAutoRefreshGated() bool {
	return r != nil && r.clusterAdapter != nil && r.clusterAdapter.Enabled()
}

// Config handles a config.
func (r *Runtime) Config() *config.Config {
	if r == nil {
		return nil
	}
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	return r.cfg
}

// CoreManager handles a core manager.
func (r *Runtime) CoreManager() *coreauth.Manager {
	if r == nil {
		return nil
	}
	return r.coreManager
}

// RefreshNow refreshes refresh now.
func (r *Runtime) RefreshNow(ctx context.Context, authIndex string) ([]byte, error) {
	return r.RefreshNowObserved(ctx, authIndex, "")
}

// RefreshNowObserved refreshes unless Home already replaced the observed token.
func (r *Runtime) RefreshNowObserved(ctx context.Context, authIndex, observedAccessTokenSHA256 string) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("home runtime: runtime is nil")
	}
	if r.clusterRefresh != nil {
		return r.clusterRefresh(ctx, authIndex, observedAccessTokenSHA256)
	}
	return r.RefreshNowLocalObserved(ctx, authIndex, observedAccessTokenSHA256)
}

// RefreshNowLocal refreshes refresh now local.
func (r *Runtime) RefreshNowLocal(ctx context.Context, authIndex string) ([]byte, error) {
	return r.RefreshNowLocalObserved(ctx, authIndex, "")
}

// RefreshNowLocalObserved refreshes a local credential unless it is already newer.
func (r *Runtime) RefreshNowLocalObserved(ctx context.Context, authIndex, observedAccessTokenSHA256 string) ([]byte, error) {
	if r == nil || r.coreManager == nil {
		return nil, fmt.Errorf("home runtime: runtime not ready")
	}
	updated, errRefresh := r.coreManager.RefreshNowObserved(ctx, authIndex, observedAccessTokenSHA256)
	if errRefresh != nil {
		return nil, errRefresh
	}
	if updated != nil && updated.Provider == "copilot" {
		r.publishCopilotModels(updated.ID)
	}
	return BuildRefreshPayload(updated, r.Config())
}

// UpdateAuthInMemory updates an auth in memory.
func (r *Runtime) UpdateAuthInMemory(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if r == nil || r.coreManager == nil {
		return nil, fmt.Errorf("home runtime: runtime not ready")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	update := auth
	if auth != nil && r.clusterAdapter != nil && r.clusterAdapter.Enabled() {
		failClosedUpdate := auth.Disabled || auth.Status == coreauth.StatusDisabled || coreauth.RefreshBlocksDispatch(auth)
		latest, errLatest := r.clusterAdapter.GetFullAuth(ctx, auth.ID)
		if errLatest != nil {
			if !failClosedUpdate {
				observer, okObserver := r.clusterAdapter.(clusterAuthStateObserver)
				if !okObserver {
					return nil, fmt.Errorf("home runtime: load authoritative auth %s: %w", auth.ID, errLatest)
				}
				observedVersion, observedActive := observer.ObservedAuthState(auth.ID)
				if !observedActive || observedVersion > auth.StateVersion {
					return nil, fmt.Errorf("home runtime: load authoritative auth %s at observed version %d: %w", auth.ID, observedVersion, errLatest)
				}
			}
		} else if latest == nil && !failClosedUpdate {
			return nil, fmt.Errorf("home runtime: authoritative auth %s is unavailable", auth.ID)
		} else if latest != nil && latest.StateVersion > auth.StateVersion {
			update = latest
		}
	}
	if update != nil {
		if current, ok := r.coreManager.GetByID(update.ID); ok && current != nil &&
			!current.Disabled && current.Status != coreauth.StatusDisabled &&
			!update.Disabled && update.Status != coreauth.StatusDisabled {
			update = update.Clone()
			coreauth.MergePersistedCredentialFeedback(update, current, time.Now())
		}
	}
	applied, errUpdate := r.coreManager.Update(coreauth.WithSkipPersist(ctx), update)
	if errUpdate == nil && applied != nil && applied.Provider == "copilot" {
		r.publishCopilotModels(applied.ID)
	}
	return applied, errUpdate
}

// RefreshClusterAuthIndex refreshes refresh cluster auth index.
func (r *Runtime) RefreshClusterAuthIndex(ctx context.Context, uuid string) error {
	if r == nil || r.clusterAdapter == nil {
		return nil
	}
	refresher, ok := r.clusterAdapter.(interface {
		RefreshAuthIndex(context.Context, string) error
	})
	if !ok || refresher == nil {
		return nil
	}
	return refresher.RefreshAuthIndex(ctx, uuid)
}

// PersistClusterUsagePayload stores a cluster usage payload with its trusted
// receive time. It reports whether the cluster store handled the payload and
// whether the payload was newly inserted (false when deduplicated).
func (r *Runtime) PersistClusterUsagePayload(ctx context.Context, payload string, receivedAt time.Time) (persisted bool, inserted bool, err error) {
	if r == nil || r.clusterAdapter == nil || !r.clusterAdapter.Enabled() {
		return false, false, nil
	}
	store, ok := r.clusterAdapter.(clusterUsageStore)
	if !ok || store == nil {
		return false, false, fmt.Errorf("cluster usage store is unavailable")
	}
	// Acknowledge usage only after its database transaction commits. A failed
	// write must reach the sender, not disappear from an in-memory queue.
	inserted, errStore := store.StoreUsagePayload(ctx, payload, receivedAt)
	if errStore != nil {
		return false, false, errStore
	}
	return true, inserted, nil
}

// PersistAppLogPayload stores a CPA app log payload in the runtime database.
func (r *Runtime) PersistAppLogPayload(ctx context.Context, clientIP string, payload string) (bool, error) {
	if r == nil || r.clusterAdapter == nil || !r.clusterAdapter.Enabled() {
		return false, nil
	}
	store, ok := r.clusterAdapter.(appLogStore)
	if !ok || store == nil {
		return false, fmt.Errorf("app log store is unavailable")
	}
	return true, store.StoreAppLogPayload(ctx, clientIP, payload)
}

// KVGet returns an active KV value from the cluster store.
func (r *Runtime) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	store, errStore := r.kvStore()
	if errStore != nil {
		return nil, false, errStore
	}
	return store.KVGet(ctx, key)
}

// KVSet writes a KV value to the cluster store.
func (r *Runtime) KVSet(ctx context.Context, key string, value []byte, ttl time.Duration, mode string) (bool, error) {
	store, errStore := r.kvStore()
	if errStore != nil {
		return false, errStore
	}
	return store.KVSet(ctx, key, value, ttl, mode)
}

// KVCompareAndSwap writes a KV value to the cluster store only when the active
// state matches the expected state.
func (r *Runtime) KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error) {
	store, errStore := r.kvStore()
	if errStore != nil {
		return false, errStore
	}
	return store.KVCompareAndSwap(ctx, key, expected, expectedExists, value, ttl)
}

// KVDel deletes active KV values from the cluster store.
func (r *Runtime) KVDel(ctx context.Context, keys []string) (int64, error) {
	store, errStore := r.kvStore()
	if errStore != nil {
		return 0, errStore
	}
	return store.KVDel(ctx, keys)
}

// KVExpire updates a KV value TTL in the cluster store.
func (r *Runtime) KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	store, errStore := r.kvStore()
	if errStore != nil {
		return false, errStore
	}
	return store.KVExpire(ctx, key, ttl)
}

// KVTTL returns a Redis-compatible KV TTL from the cluster store.
func (r *Runtime) KVTTL(ctx context.Context, key string) (int64, error) {
	store, errStore := r.kvStore()
	if errStore != nil {
		return 0, errStore
	}
	return store.KVTTL(ctx, key)
}

// KVIncrBy increments a KV integer in the cluster store.
func (r *Runtime) KVIncrBy(ctx context.Context, key string, delta int64) (int64, error) {
	store, errStore := r.kvStore()
	if errStore != nil {
		return 0, errStore
	}
	return store.KVIncrBy(ctx, key, delta)
}

// KVMGet returns KV values in request order from the cluster store.
func (r *Runtime) KVMGet(ctx context.Context, keys []string) ([]KVGetResult, error) {
	store, errStore := r.kvStore()
	if errStore != nil {
		return nil, errStore
	}
	return store.KVMGet(ctx, keys)
}

// KVMSet atomically writes KV values to the cluster store.
func (r *Runtime) KVMSet(ctx context.Context, pairs map[string][]byte) error {
	store, errStore := r.kvStore()
	if errStore != nil {
		return errStore
	}
	return store.KVMSet(ctx, pairs)
}

func (r *Runtime) kvStore() (kvStore, error) {
	if r == nil || r.clusterAdapter == nil || !r.clusterAdapter.Enabled() {
		return nil, fmt.Errorf("kv store unavailable")
	}
	store, ok := r.clusterAdapter.(kvStore)
	if !ok || store == nil {
		return nil, fmt.Errorf("kv store unavailable")
	}
	return store, nil
}

// ReplacePluginStatus stores the latest plugin status report in the cluster store.
func (r *Runtime) ReplacePluginStatus(ctx context.Context, nodeType string, status node.PluginTaskStatus) error {
	if r == nil || r.clusterAdapter == nil || !r.clusterAdapter.Enabled() {
		return fmt.Errorf("plugin status store unavailable")
	}
	store, ok := r.clusterAdapter.(pluginStatusStore)
	if !ok || store == nil {
		return fmt.Errorf("plugin status store unavailable")
	}
	return store.ReplacePluginStatus(ctx, nodeType, status)
}

// ListPendingPluginTasks returns pending plugin tasks for a node.
func (r *Runtime) ListPendingPluginTasks(ctx context.Context, nodeType string, nodeID string) ([]node.PluginTask, error) {
	if r == nil || r.clusterAdapter == nil || !r.clusterAdapter.Enabled() {
		return nil, fmt.Errorf("plugin task store unavailable")
	}
	store, ok := r.clusterAdapter.(pluginStatusStore)
	if !ok || store == nil {
		return nil, fmt.Errorf("plugin task store unavailable")
	}
	return store.ListPendingPluginTasks(ctx, nodeType, nodeID)
}

// BuildRefreshPayload builds a build refresh payload.
func BuildRefreshPayload(updated *coreauth.Auth, cfg *config.Config) ([]byte, error) {
	// Resolve credential context before calling upstream OAuth services.
	if updated == nil {
		return nil, fmt.Errorf("auth manager: auth not found")
	}
	auth, errSanitize := SanitizeAuthForDownstream(updated, cfg)
	if errSanitize != nil {
		return nil, errSanitize
	}
	if auth == nil {
		return nil, fmt.Errorf("auth manager: auth not found")
	}
	authJSON, errMarshal := json.Marshal(auth)
	if errMarshal != nil {
		return nil, errMarshal
	}

	authIndex := strings.TrimSpace(auth.EnsureIndex())
	if authIndex == "" {
		return nil, fmt.Errorf("auth manager: auth not found")
	}
	authJSON, errSetAuthIndex := sjson.SetBytes(authJSON, "auth_index", authIndex)
	if errSetAuthIndex != nil {
		return nil, errSetAuthIndex
	}

	out := []byte("{}")
	out, _ = sjson.SetBytes(out, "auth_index", authIndex)
	out, _ = sjson.SetRawBytes(out, "auth", authJSON)
	return out, nil
}

// Authenticate validates request credentials and returns the access result.
func (r *Runtime) Authenticate(ctx context.Context, headers http.Header) (*access.Result, *access.AuthError) {
	return r.authenticateRequest(ctx, headers)
}

// AuthenticateHTTPRequest validates request credentials from a complete HTTP request.
func (r *Runtime) AuthenticateHTTPRequest(ctx context.Context, req *http.Request) (*access.Result, *access.AuthError) {
	return r.authenticateHTTPRequest(ctx, req)
}

// ReloadAuths handles a reload auths.
func (r *Runtime) ReloadAuths(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.stateApplyMu.Lock()
	defer r.stateApplyMu.Unlock()
	return r.loadAuths(coreauth.WithSkipPersist(ctx))
}

// loadAuths loads an auths.
func (r *Runtime) loadAuths(ctx context.Context) error {
	// Normalize auth state before updating runtime indexes.
	if r == nil || r.coreManager == nil {
		return nil
	}
	if r.clusterAdapter != nil && r.clusterAdapter.Enabled() {
		if errLoad := r.loadClusterAuths(ctx, r.clusterAdapter); errLoad != nil {
			return errLoad
		}
		return r.clearDisabledCooldowns(ctx)
	}

	r.cfgMu.RLock()
	cfg := r.cfg
	authDir := r.authDir
	r.cfgMu.RUnlock()
	if cfg == nil {
		return fmt.Errorf("home runtime: config is nil")
	}

	now := time.Now()
	sctx := &synthesizer.SynthesisContext{
		Config:           cfg,
		AuthDir:          authDir,
		Now:              now,
		IDGenerator:      synthesizer.NewStableIDGenerator(),
		PluginAuthParser: r,
	}

	ctxSkipPersist := coreauth.WithSkipPersist(ctx)

	fileSynth := synthesizer.NewFileSynthesizer()
	fileAuths, errFile := fileSynth.Synthesize(sctx)
	if errFile != nil {
		return fmt.Errorf("home runtime: synthesize auth files: %w", errFile)
	}

	configSynth := synthesizer.NewConfigSynthesizer()
	configAuths, errCfg := configSynth.Synthesize(sctx)
	if errCfg != nil {
		return fmt.Errorf("home runtime: synthesize config auths: %w", errCfg)
	}

	desired := make(map[string]*coreauth.Auth, len(fileAuths)+len(configAuths))
	for _, a := range fileAuths {
		if a == nil || strings.TrimSpace(a.ID) == "" {
			continue
		}
		desired[a.ID] = a
		r.applyCoreAuthAddOrUpdate(ctxSkipPersist, a)
	}
	for _, a := range configAuths {
		if a == nil || strings.TrimSpace(a.ID) == "" {
			continue
		}
		desired[a.ID] = a
		r.applyCoreAuthAddOrUpdate(ctxSkipPersist, a)
	}

	removed := 0
	current := r.coreManager.List()
	for _, a := range current {
		if a == nil || strings.TrimSpace(a.ID) == "" {
			continue
		}
		if _, ok := desired[a.ID]; ok {
			continue
		}
		r.applyCoreAuthRemove(ctxSkipPersist, a.ID)
		removed++
	}

	log.Infof("loaded auths (files=%d config=%d removed=%d)", len(fileAuths), len(configAuths), removed)
	return r.clearDisabledCooldowns(ctx)
}

func (r *Runtime) clearDisabledCooldowns(ctx context.Context) error {
	if r == nil || r.coreManager == nil {
		return nil
	}
	if errClear := r.coreManager.ClearDisabledCooldownStates(ctx); errClear != nil {
		log.WithError(errClear).Warn("home runtime: failed to persist cleared cooldown states; local scheduling state is already clear")
	}
	return nil
}

type DispatchResult struct {
	SelectionID    string
	Model          string
	AccessToken    string
	BaseURL        string
	APIKey         string
	RequestRetry   int
	ForceMapping   bool
	OriginalAlias  string
	ModelInfo      *DispatchModelInfo
	CopilotCatalog *copilotauth.CatalogSnapshot

	AuthID   string
	Provider string

	Auth                  *coreauth.Auth
	Concurrency           ConcurrencyAdmissionResult
	UnaccountedReply      []byte
	AccountedReply        []byte
	AdmissionFenceFailure error
}

// DispatchModelInfo carries the selected model capabilities needed by CPA at execution time.
type DispatchModelInfo struct {
	ID                         string                       `json:"id"`
	Type                       string                       `json:"type,omitempty"`
	InputTokenLimit            int                          `json:"inputTokenLimit,omitempty"`
	OutputTokenLimit           int                          `json:"outputTokenLimit,omitempty"`
	ContextLength              int                          `json:"context_length,omitempty"`
	MaxCompletionTokens        int                          `json:"max_completion_tokens,omitempty"`
	Thinking                   *registry.ThinkingSupport    `json:"thinking,omitempty"`
	NativeCapabilities         *registry.NativeCapabilities `json:"native_capabilities,omitempty"`
	SupportsDecisions          bool                         `json:"supports_decisions,omitempty"`
	SupportConfigurationUpdate bool                         `json:"support_configuration_update"`
	UserDefined                bool                         `json:"user_defined"`
}

// DispatchForAPIKey processes dispatch with API-key channel restrictions.
func (r *Runtime) DispatchForAPIKey(ctx context.Context, reqModel string, headers http.Header, apiKey string) (*DispatchResult, error) {
	return r.dispatchForAPIKey(ctx, reqModel, headers, apiKey, "", nil, "", DispatchConcurrencyContext{})
}

// DispatchForAPIKeyWithConcurrency performs dispatch and atomic admission for
// a RESP request while applying retry-round exclusions and an optional pinned
// credential constraint.
func (r *Runtime) DispatchForAPIKeyWithConcurrency(ctx context.Context, reqModel string, headers http.Header, apiKey string, credentialPolicy string, excludedAuthIDs []string, pinnedAuthID string, concurrencyCtx DispatchConcurrencyContext) (*DispatchResult, error) {
	return r.dispatchForAPIKey(ctx, reqModel, headers, apiKey, credentialPolicy, excludedAuthIDs, pinnedAuthID, concurrencyCtx)
}

func (r *Runtime) dispatchForAPIKey(ctx context.Context, reqModel string, headers http.Header, apiKey string, credentialPolicy string, excludedAuthIDs []string, pinnedAuthID string, concurrencyCtx DispatchConcurrencyContext) (*DispatchResult, error) {
	opts := coreauth.Options{Stream: concurrencyCtx.Stream}
	if headers != nil {
		opts.Headers = headers.Clone()
	}
	allowedAuthIDs, allowedModelIDs, errAllowed := r.allowedDispatchIDsForAPIKey(ctx, apiKey, reqModel)
	if errAllowed != nil {
		return nil, r.withModelAliasHint(ctx, errAllowed, reqModel, apiKey)
	}
	if concurrencyCtx.EntryProtocol != decisionsProtocol {
		if dedicated := r.copilotDecisionsOnlyAccounts(reqModel); len(dedicated) > 0 {
			excludedAuthIDs = append(slices.Clone(excludedAuthIDs), dedicated...)
		}
	}
	metadata := make(map[string]any)
	for key, value := range map[string]string{
		"request_id": concurrencyCtx.RequestID, "trace_id": concurrencyCtx.TraceID,
		"execution_session_id":             concurrencyCtx.ExecutionSessionID,
		coreauth.RequestedModelMetadataKey: concurrencyCtx.RequestedModel,
		"node_kind":                        headers.Get("X-Node-Kind"),
		"canonical_session_id":             coreauth.NormalizeExplicitID(headers.Get("X-Session-ID")),
		"parent_session_id":                coreauth.NormalizeExplicitID(headers.Get("X-Parent-Session-ID")),
	} {
		if value != "" {
			metadata[key] = value
		}
	}
	if allowedAuthIDs != nil {
		metadata[coreauth.AllowedAuthIDsMetadataKey] = allowedAuthIDs
	}
	if pinnedAuthID = strings.TrimSpace(pinnedAuthID); pinnedAuthID != "" {
		metadata[coreauth.PinnedAuthIDMetadataKey] = pinnedAuthID
	}
	if allowedModelIDs != nil {
		metadata[coreauth.AllowedModelIDsMetadataKey] = allowedModelIDs
	}
	if credentialPolicy = strings.TrimSpace(credentialPolicy); credentialPolicy != "" {
		metadata[coreauth.CredentialPolicyMetadataKey] = credentialPolicy
	}
	if concurrencyCtx.RetryRoundPresent || concurrencyCtx.RetryRound > 0 {
		metadata[coreauth.RequestRetryRoundMetadataKey] = concurrencyCtx.RetryRound
	}
	if len(excludedAuthIDs) > 0 {
		metadata[coreauth.ExcludedAuthIDsMetadataKey] = append([]string(nil), excludedAuthIDs...)
	}
	if len(concurrencyCtx.SessionAliases) > 0 {
		metadata[coreauth.SessionAliasesMetadataKey] = append([]string(nil), concurrencyCtx.SessionAliases...)
	}
	if len(metadata) > 0 {
		opts.Metadata = metadata
	}
	// CPA reports the original request as the usage alias, falling back to the route.
	alias := cmp.Or(strings.TrimSpace(concurrencyCtx.RequestedModel), reqModel)
	checkPrice, errPolicy := r.dispatchPriceCheck(ctx, apiKey, alias)
	if errPolicy != nil {
		return nil, errPolicy
	}
	opts.CheckTarget = checkPrice
	concurrencyCtx.callerAPIKey = apiKey
	result, errDispatch := r.dispatchWithOptions(ctx, reqModel, opts, concurrencyCtx)
	return result, r.withModelAliasHint(ctx, errDispatch, reqModel, apiKey)
}

func (r *Runtime) dispatchWithOptions(ctx context.Context, reqModel string, opts coreauth.Options, concurrencyCtx DispatchConcurrencyContext) (*DispatchResult, error) {
	if !utf8.ValidString(reqModel) {
		return nil, &coreauth.Error{
			Code:    homeerrors.TypeModelNotFound,
			Message: fmt.Sprintf(homeerrors.MessageModelDoesNotExistFmt, "requested model"),
		}
	}

	// Build the candidate view before applying availability rules.
	if r == nil || r.coreManager == nil {
		return nil, fmt.Errorf("home runtime: core manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var providers []string
	decisions := concurrencyCtx.EntryProtocol == decisionsProtocol
	if decisions {
		allowedIDs, _ := opts.Metadata[coreauth.AllowedAuthIDsMetadataKey].([]string)
		modelIDs, _ := opts.Metadata[coreauth.AllowedModelIDsMetadataKey].([]string)
		accounts := r.decisionsAccounts(reqModel, coreauth.NewModelAccess(allowedIDs, modelIDs, nil))
		if len(accounts) == 0 {
			return nil, &coreauth.Error{Code: homeerrors.TypeModelNotFound, Message: "no account supports /v1/decisions for the requested model"}
		}
		ids := make([]string, 0, len(accounts))
		for _, account := range accounts {
			ids = append(ids, account.ID)
			if !slices.Contains(providers, account.Provider) {
				providers = append(providers, account.Provider)
			}
		}
		metadata := make(map[string]any, len(opts.Metadata)+1)
		maps.Copy(metadata, opts.Metadata)
		metadata[coreauth.AllowedAuthIDsMetadataKey] = ids
		opts.Metadata = metadata
	} else {
		providers = r.availableProviderKeys()
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("home runtime: no providers available")
	}
	for _, provider := range providers {
		if provider != "antigravity" {
			continue
		}
		until, errPause := r.AntigravityTOSPauseDeadline(ctx)
		if errPause != nil {
			return nil, fmt.Errorf("read Antigravity pool pause: %w", errPause)
		}
		if until.After(time.Now()) {
			// Keep the provider scope stable for session affinity; only fence candidates.
			opts.ExcludedProviders = append(append([]string(nil), opts.ExcludedProviders...), "antigravity")
			if len(providers) == 1 {
				return nil, &coreauth.Error{Code: "antigravity_tos_pause", Message: "Antigravity credential pool is paused", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
			}
		}
		break
	}

	if !decisions && !r.supportsRequestedModel(reqModel) {
		trimmedModel := strings.TrimSpace(reqModel)
		if trimmedModel == "" {
			trimmedModel = "requested model"
		}
		return nil, &coreauth.Error{
			Code:    homeerrors.TypeModelNotFound,
			Message: fmt.Sprintf(homeerrors.MessageModelDoesNotExistFmt, trimmedModel),
		}
	}

	// Database-backed admissions commit the binding and concurrency counter in
	// one transaction. Local/custom stores are committed separately below, but
	// weighted reservations always remain owned by dispatch until admission ends.
	opts.SessionAffinity = &coreauth.SessionAffinitySelection{}
	defer func() { opts.SessionAffinity.Finish(false) }()
	var lastCandidateError error
	var capacityRetryError error
	var capacityRetryDelay time.Duration
	var errUnpriced *coreauth.Error
	if checkPrice := opts.CheckTarget; checkPrice != nil {
		type priceTarget struct{ provider, model string }
		prices := make(map[priceTarget]bool)
		opts.CheckTarget = func(provider, model string) (bool, error) {
			target := priceTarget{provider, strings.ToLower(model)}
			if allowed, known := prices[target]; known {
				return allowed, nil
			}
			allowed, errPrice := checkPrice(target.provider, target.model)
			if errPrice != nil {
				return false, errPrice
			}
			prices[target] = allowed
			if !allowed && errUnpriced == nil {
				errUnpriced = &coreauth.Error{
					Code:    homeerrors.TypeModelNotFound,
					Message: fmt.Sprintf(homeerrors.MessageModelPriceNotConfiguredFmt, reqModel),
				}
				opts.ExcludeTarget = func(provider, model string) bool {
					priced, checked := prices[priceTarget{provider, strings.ToLower(model)}]
					return checked && !priced
				}
			}
			return allowed, nil
		}
	}
	var admissionErrorsByCredential map[string]error
	excludeCandidate := func(id, model string, err error) {
		// Preserve the rejection for a never-rebind session.
		if admissionErrorsByCredential == nil {
			admissionErrorsByCredential = make(map[string]error)
		}
		admissionErrorsByCredential[id] = err
		if opts.Metadata == nil {
			opts.Metadata = make(map[string]any)
		}
		excluded := coreauth.ExcludedConcurrencyCandidate{CredentialID: id, Model: model}
		opts.Metadata[coreauth.ExcludedConcurrencyCandidatesMetadataKey] = append(slices.Clone(concurrencyExcludedCandidates(opts)), excluded)
	}
	for {
		opts.SessionAffinity.Reset()
		if errContext := ctx.Err(); errContext != nil {
			return nil, errContext
		}
		decision, errDispatch := r.coreManager.Dispatch(ctx, providers, reqModel, opts)
		if errDispatch != nil {
			// A recoverable admission failure may clear sooner than the remaining
			// pool's cooldown. Only compare typed cooldowns; never mask rejection,
			// protocol incompatibility, cancellation, or another dispatch failure.
			var cooldown interface {
				ErrorCode() string
				RetryAfter() *time.Duration
			}
			if capacityRetryError != nil && errors.As(errDispatch, &cooldown) && cooldown.ErrorCode() == "model_cooldown" {
				if delay := cooldown.RetryAfter(); delay != nil && capacityRetryDelay < *delay {
					return nil, capacityRetryError
				}
			}
			if dispatchErr, ok := errDispatch.(*coreauth.Error); ok {
				switch dispatchErr.Code {
				case "auth_not_found", "auth_unavailable":
					if lastCandidateError != nil {
						return nil, lastCandidateError
					}
					// A priced target may be eligible again when CPA resets the round.
					if dispatchErr.Code == "auth_not_found" && errUnpriced != nil {
						return nil, errUnpriced
					}
				case "session_auth_unavailable":
					if admissionErr := admissionErrorsByCredential[dispatchErr.BoundCredentialID()]; admissionErr != nil {
						return nil, admissionErr
					}
				}
			}
			return nil, errDispatch
		}
		if decision == nil || decision.Auth == nil {
			return nil, fmt.Errorf("home runtime: dispatch returned nil auth")
		}

		auth := decision.Auth
		if auth.OwnerUserID != nil {
			verifier, ok := r.clusterAdapter.(interface {
				VerifyPrivateDispatch(context.Context, string, *coreauth.Auth) error
			})
			if !ok || concurrencyCtx.callerAPIKey == "" {
				return nil, &coreauth.Error{Code: "auth_unavailable", Message: "Credential unavailable", HTTPStatus: http.StatusServiceUnavailable}
			}
			if errVerify := verifier.VerifyPrivateDispatch(ctx, concurrencyCtx.callerAPIKey, auth); errVerify != nil {
				return nil, errVerify
			}
		} else if guard, ok := r.clusterAdapter.(interface {
			VerifyPublicDispatch(context.Context, *coreauth.Auth) error
		}); ok {
			if errVerify := guard.VerifyPublicDispatch(ctx, auth); errVerify != nil {
				return nil, errVerify
			}
		} else if auth.PoolProxyID != "" {
			return nil, &coreauth.Error{Code: "auth_unavailable", Message: "Credential unavailable", HTTPStatus: http.StatusServiceUnavailable}
		}
		upstreamModel := strings.TrimSpace(decision.UpstreamModel)
		if upstreamModel == "" {
			upstreamModel = strings.TrimSpace(reqModel)
		}
		concurrencyModel, validConcurrencyModel := concurrency.ValidCanonicalConcurrencyModelKey(upstreamModel)
		if !validConcurrencyModel {
			return nil, fmt.Errorf("home runtime: invalid canonical concurrency model key")
		}
		var modelInfo *DispatchModelInfo
		var copilotCatalog *copilotauth.CatalogSnapshot
		if decision.Provider == copilotauth.Provider {
			modelInfo, copilotCatalog = r.copilotDispatchModel(decision, reqModel, decisions, time.Now())
			if modelInfo == nil {
				r.wakeCopilotDiscovery()
			}
		} else {
			modelInfo = dispatchModelInfoForAuth(auth.ID, upstreamModel, reqModel)
		}
		// Recheck the selected route in case its publication changed during credential lookup.
		if (decision.Provider == copilotauth.Provider && modelInfo == nil) || (decisions && (modelInfo == nil || !modelInfo.SupportsDecisions)) {
			if opts.Metadata == nil {
				opts.Metadata = make(map[string]any)
			}
			excluded, _ := opts.Metadata[coreauth.ExcludedAuthIDsMetadataKey].([]string)
			opts.Metadata[coreauth.ExcludedAuthIDsMetadataKey] = append(slices.Clone(excluded), auth.ID)
			continue
		}
		if opts.CheckTarget != nil {
			allowed, errPrice := opts.CheckTarget(decision.Provider, coreauth.CanonicalModelID(upstreamModel))
			if errPrice != nil {
				return nil, errPrice
			}
			if !allowed {
				excludeCandidate(auth.ID, "", errUnpriced)
				continue
			}
		}
		accessToken := extractAccessToken(auth)
		baseURL := ""
		apiKey := ""
		if auth.Attributes != nil {
			baseURL = strings.TrimSpace(auth.Attributes["base_url"])
			apiKey = strings.TrimSpace(auth.Attributes["api_key"])
		}
		result := &DispatchResult{
			SelectionID: decision.SelectionID,
			Model:       upstreamModel, AccessToken: accessToken, BaseURL: baseURL, APIKey: apiKey,
			RequestRetry: decision.RequestRetry,
			ForceMapping: decision.ForceMapping, OriginalAlias: decision.OriginalAlias,
			ModelInfo: modelInfo, CopilotCatalog: copilotCatalog,
			AuthID: auth.ID, Provider: decision.Provider, Auth: auth.Clone(),
			Concurrency: ConcurrencyAdmissionResult{CredentialID: auth.ID, Model: concurrencyModel},
		}
		if concurrencyCtx.PrepareResponse != nil {
			unaccounted, accounted, errPrepare := concurrencyCtx.PrepareResponse(result)
			if errPrepare != nil {
				return nil, errPrepare
			}
			result.UnaccountedReply = unaccounted
			result.AccountedReply = accounted
		}
		var binding *coreauth.SessionAffinityCommit
		if opts.SessionAffinity != nil {
			binding = opts.SessionAffinity.Commit
		}
		// Local/custom stores cannot participate in the database admission
		// transaction. Commit their binding before admission instead.
		if binding != nil && r.concurrencyAdmitter != nil && opts.SessionAffinity.Store != r.sessionAffinityStore {
			swapped, errSwap := opts.SessionAffinity.Store.CompareAndSwapSessionBinding(ctx, *binding)
			if errSwap != nil {
				return nil, fmt.Errorf("commit session affinity binding: %w", errSwap)
			}
			if !swapped {
				continue
			}
			binding = nil
		}
		if r.concurrencyAdmitter != nil {
			admission, errAdmit := r.concurrencyAdmitter.AdmitCredentialConcurrency(ctx, ConcurrencyAdmissionRequest{
				CredentialID: auth.ID, Model: concurrencyModel, Fingerprint: concurrencyCtx.Fingerprint,
				ConnectedAt: concurrencyCtx.ConnectedAt, Controlled: concurrencyCtx.Controlled, ProtocolVersion: concurrencyCtx.ProtocolVersion,
				SessionAffinity: binding,
			})
			if errAdmit != nil {
				if errors.Is(errAdmit, coreauth.ErrSessionAffinityConflict) {
					continue
				}
				admissionType := concurrencyAdmissionErrorType(errAdmit)
				if !concurrencyCandidateIneligible(admissionType) {
					return nil, errAdmit
				}
				if admissionType == "credential_concurrency_exceeded" || admissionType == "credential_model_concurrency_exceeded" {
					var delay *time.Duration
					var timed interface{ RetryAfter() *time.Duration }
					if errors.As(errAdmit, &timed) {
						delay = timed.RetryAfter()
					}
					if delay == nil || *delay <= 0 {
						retryDelay := time.Duration(r.ConcurrencyRetryAfterMS(0)) * time.Millisecond
						errAdmit = &concurrencyRetryError{error: errAdmit, retryAfter: retryDelay}
						delay = &retryDelay
					}
					if capacityRetryError == nil || *delay < capacityRetryDelay {
						capacityRetryError, capacityRetryDelay = errAdmit, *delay
					}
				}
				lastCandidateError = errAdmit
				excludedModel := ""
				if admissionType == "credential_model_concurrency_exceeded" {
					excludedModel = concurrencyModel
				}
				excludeCandidate(auth.ID, excludedModel, errAdmit)
				continue
			}
			if strings.TrimSpace(admission.CredentialID) != auth.ID || admission.Model != concurrencyModel {
				if !admission.Accounted {
					return nil, fmt.Errorf("home runtime: concurrency admission result mismatch")
				}
				opts.SessionAffinity.Finish(true)
				result.Concurrency.Accounted = true
				result.AdmissionFenceFailure = fmt.Errorf("home runtime: concurrency admission result mismatch")
				return result, nil
			}
			result.Concurrency = admission
		} else if binding != nil {
			swapped, errSwap := opts.SessionAffinity.Store.CompareAndSwapSessionBinding(ctx, *binding)
			if errSwap != nil {
				return nil, fmt.Errorf("commit session affinity binding: %w", errSwap)
			}
			if !swapped {
				continue
			}
		}
		opts.SessionAffinity.Finish(true)
		return result, nil
	}
}

func concurrencyCandidateIneligible(admissionType string) bool {
	switch admissionType {
	case "credential_concurrency_exceeded", "credential_model_concurrency_exceeded", "concurrency_protocol_required":
		return true
	default:
		return false
	}
}

func concurrencyAdmissionErrorType(errAdmission error) string {
	type typedAdmissionError interface{ ConcurrencyType() string }
	var typed typedAdmissionError
	if errors.As(errAdmission, &typed) {
		return strings.TrimSpace(typed.ConcurrencyType())
	}
	return ""
}

func concurrencyExcludedCandidates(opts coreauth.Options) []coreauth.ExcludedConcurrencyCandidate {
	if opts.Metadata == nil {
		return nil
	}
	candidates, _ := opts.Metadata[coreauth.ExcludedConcurrencyCandidatesMetadataKey].([]coreauth.ExcludedConcurrencyCandidate)
	return candidates
}

// ModelAccessForAPIKey resolves listing permissions without selecting credentials.
func (r *Runtime) ModelAccessForAPIKey(ctx context.Context, apiKey string) (*coreauth.ModelAccess, error) {
	if r == nil {
		return nil, fmt.Errorf("home runtime: runtime is nil")
	}
	if r.clusterAdapter == nil {
		return nil, nil
	}
	store, ok := r.clusterAdapter.(apiKeyModelAccessStore)
	if !ok || store == nil {
		return nil, fmt.Errorf("home runtime: model access policy unavailable")
	}
	policy, errPolicy := store.ModelAccessForAPIKey(ctx, strings.TrimSpace(apiKey))
	if errPolicy != nil {
		return nil, errPolicy
	}
	if policy == nil {
		return nil, fmt.Errorf("home runtime: model access policy unavailable")
	}
	return policy, nil
}

func (r *Runtime) allowedAuthIDsForAPIKey(ctx context.Context, apiKey string) ([]string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || r == nil || r.clusterAdapter == nil {
		return nil, nil
	}
	store, ok := r.clusterAdapter.(channelScopedAuthStore)
	if !ok || store == nil {
		return nil, nil
	}
	return store.AllowedAuthIDsForAPIKey(ctx, apiKey)
}

type dispatchPricingStore interface {
	DispatchPriceCheck(ctx context.Context, apiKey, alias string) (func(provider, model string) (bool, error), error)
}

func (r *Runtime) dispatchPriceCheck(ctx context.Context, apiKey, alias string) (func(provider, model string) (bool, error), error) {
	apiKey = strings.TrimSpace(apiKey)
	if r == nil || apiKey == "" {
		return nil, nil
	}
	store, ok := r.clusterAdapter.(dispatchPricingStore)
	if !ok {
		return nil, nil
	}
	return store.DispatchPriceCheck(ctx, apiKey, alias)
}

func (r *Runtime) allowedDispatchIDsForAPIKey(ctx context.Context, apiKey string, modelID string) ([]string, []string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || r == nil || r.clusterAdapter == nil {
		return nil, nil, nil
	}
	modelID = coreauth.CanonicalModelID(modelID)
	if store, ok := r.clusterAdapter.(apiKeyModelScopedDispatchStore); ok && store != nil {
		return store.AllowedDispatchIDsForAPIKeyModel(ctx, apiKey, modelID)
	}
	if store, ok := r.clusterAdapter.(apiKeyScopedDispatchStore); ok && store != nil {
		return store.AllowedDispatchIDsForAPIKey(ctx, apiKey)
	}

	allowedAuthIDs, errAuthIDs := r.allowedAuthIDsForAPIKey(ctx, apiKey)
	if errAuthIDs != nil {
		return nil, nil, errAuthIDs
	}
	var allowedModelIDs []string
	if store, ok := r.clusterAdapter.(modelScopedAuthStore); ok && store != nil {
		modelIDs, errModelIDs := store.AllowedModelIDsForAPIKey(ctx, apiKey)
		if errModelIDs != nil {
			return nil, nil, errModelIDs
		}
		allowedModelIDs = modelIDs
	}
	return allowedAuthIDs, allowedModelIDs, nil
}

// withModelAliasHint preserves the original lookup error and adds only aliases
// visible to this API key. Policy failures omit the optional hint.
func (r *Runtime) withModelAliasHint(ctx context.Context, err error, reqModel, apiKey string) error {
	if err == nil || r == nil || r.coreManager == nil {
		return err
	}
	var rejection *coreauth.SchedulerRejectError
	if errors.As(err, &rejection) {
		return err
	}
	authErr, structured := err.(*coreauth.Error)
	code := ""
	if structured {
		if authErr == nil || authErr.Upstream != nil {
			return err
		}
		code = authErr.Code
	} else {
		code, _ = homeerrors.SplitRedisErrorMessage(err.Error())
	}
	if code != homeerrors.TypeAuthNotFound && code != homeerrors.TypeModelNotFound {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	policy, errPolicy := r.ModelAccessForAPIKey(ctx, apiKey)
	if errPolicy != nil {
		return err
	}
	hint := coreauth.ModelAliasHint(reqModel, r.coreManager.AliasesForUpstreamModel(reqModel, policy))
	if hint == "" {
		return err
	}
	if !structured {
		return fmt.Errorf("%w; %s", err, hint)
	}
	annotated := *authErr
	annotated.Message = strings.TrimSpace(annotated.Message) + "; " + hint
	return &annotated
}

// supportsRequestedModel handles a supports requested model.
func (r *Runtime) supportsRequestedModel(model string) bool {
	if r == nil {
		return false
	}
	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		return false
	}
	modelKey := coreauth.CanonicalModelID(trimmedModel)
	if modelKey == "" {
		modelKey = trimmedModel
	}
	if registry.LookupModelInfo(modelKey) != nil {
		return true
	}
	if modelKey == trimmedModel {
		return false
	}
	// A catalog may publish a literal suffixed alias without its base name.
	return registry.GetGlobalRegistry().GetModelInfo(trimmedModel, "") != nil
}

// AddToken stores a credential JSON blob into the auth directory and schedules it for use.
// It returns the created (or existing) auth file name under auth-dir.
func (r *Runtime) AddToken(ctx context.Context, rawJSON string) (string, error) {
	// Resolve credential context before calling upstream OAuth services.
	if r == nil {
		return "", fmt.Errorf("home runtime: runtime is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rawJSON = strings.TrimSpace(rawJSON)
	if rawJSON == "" {
		return "", fmt.Errorf("home runtime: empty token json")
	}
	if !gjson.Valid(rawJSON) {
		return "", fmt.Errorf("home runtime: invalid token json")
	}

	r.cfgMu.RLock()
	cfg := r.cfg
	authDir := r.authDir
	r.cfgMu.RUnlock()
	if cfg == nil {
		return "", fmt.Errorf("home runtime: config is nil")
	}
	if strings.TrimSpace(authDir) == "" {
		return "", fmt.Errorf("home runtime: auth-dir is empty")
	}

	tokenType := strings.TrimSpace(gjson.Get(rawJSON, "type").String())
	if tokenType == "" {
		return "", fmt.Errorf("home runtime: token json missing type")
	}

	sum := sha256.Sum256([]byte(rawJSON))
	token := hex.EncodeToString(sum[:8])
	baseName := strings.ToLower(tokenType) + "-" + token + ".json"
	fullPath := filepath.Join(authDir, baseName)

	// Synthesize before touching the auth dir so an invalid payload never leaves a file behind.
	auths, errSynthesize := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
		Config:           cfg,
		AuthDir:          authDir,
		Now:              time.Now(),
		IDGenerator:      synthesizer.NewStableIDGenerator(),
		PluginAuthParser: r,
	}, fullPath, []byte(rawJSON))
	if errSynthesize != nil {
		return "", fmt.Errorf("home runtime: parse token json: %w", errSynthesize)
	}

	if errMk := os.MkdirAll(authDir, 0o755); errMk != nil {
		return "", fmt.Errorf("home runtime: create auth dir: %w", errMk)
	}

	if _, errStat := os.Stat(fullPath); errStat != nil {
		if !os.IsNotExist(errStat) {
			return "", fmt.Errorf("home runtime: stat auth file: %w", errStat)
		}
		if errWrite := os.WriteFile(fullPath, []byte(rawJSON), 0o600); errWrite != nil {
			return "", fmt.Errorf("home runtime: write auth file: %w", errWrite)
		}
	}

	ctxSkipPersist := coreauth.WithSkipPersist(ctx)
	for _, auth := range auths {
		r.applyCoreAuthAddOrUpdate(ctxSkipPersist, auth)
	}
	return baseName, nil
}

func (r *Runtime) refreshAccessProviders() {
	if r == nil || r.accessManager == nil {
		return
	}
	providers := access.RegisteredProviders()
	if provider := r.clusterAccessProvider(); provider != nil {
		providers = append(providers, provider)
	}
	r.accessManager.SetProviders(providers)
}

func (r *Runtime) clusterAccessProvider() access.Provider {
	if r == nil || r.clusterAdapter == nil || !r.clusterAdapter.Enabled() {
		return nil
	}
	validator, ok := r.clusterAdapter.(apiKeyValidator)
	if !ok || validator == nil {
		return nil
	}
	return newClusterAPIKeyAccessProvider(validator)
}

// authenticateRequest handles an authenticate request.
func (r *Runtime) authenticateRequest(ctx context.Context, headers http.Header) (*access.Result, *access.AuthError) {
	if r == nil || r.accessManager == nil {
		return nil, access.NewNoCredentialsError()
	}
	if ctx == nil {
		ctx = context.Background()
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/", nil)
	if errReq != nil {
		return nil, access.NewNoCredentialsError()
	}
	if headers != nil {
		req.Header = headers.Clone()
	}

	return r.authenticateHTTPRequest(ctx, req)
}

func (r *Runtime) authenticateHTTPRequest(ctx context.Context, req *http.Request) (*access.Result, *access.AuthError) {
	if r == nil || r.accessManager == nil {
		return nil, access.NewNoCredentialsError()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, access.NewNoCredentialsError()
	}
	return r.accessManager.Authenticate(ctx, req)
}
