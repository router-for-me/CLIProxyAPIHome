package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	appconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
	"gopkg.in/yaml.v3"
	"gorm.io/gorm"
)

type pluginSyncConfigSnapshot struct {
	inputs map[string][sha256.Size]byte
	config *appconfig.Config
}

// LoadPluginSyncConfig returns a read-only snapshot of the current store settings,
// route policies and download proxy. Every call checks the database for changes.
func (r *Repository) LoadPluginSyncConfig(ctx context.Context) (*appconfig.Config, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	previous := r.pluginSyncConfig.Load()
	var records []ConfigRecord
	if errFind := db.WithContext(contextOrBackground(ctx)).Select("key", "value").
		Where("key IN ?", []string{"plugins", "oauth-model-alias", "oauth-excluded-models", "proxy-url"}).Find(&records).Error; errFind != nil {
		return nil, errFind
	}
	// Compare the actual row contents so deletes and restores are visible even
	// when a row version is reused. Do not retain unprojected store credentials.
	inputs := make(map[string][sha256.Size]byte, len(records))
	for _, record := range records {
		inputs[record.Key] = sha256.Sum256(record.Value)
	}
	if cached := r.pluginSyncConfig.Load(); cached != nil && maps.Equal(cached.inputs, inputs) {
		return cached.config, nil
	}
	root := make(map[string]any, len(records))
	for _, record := range records {
		var value any
		if errDecode := json.Unmarshal(record.Value, &value); errDecode != nil {
			return nil, errDecode
		}
		root[record.Key] = value
	}
	if errProject := projectPluginAuthConfig(root, 0); errProject != nil {
		return nil, errProject
	}
	cfg, _, errConfig := RuntimeConfigFromRoot(root)
	if errConfig != nil {
		return nil, errConfig
	}
	r.pluginSyncConfig.CompareAndSwap(previous, &pluginSyncConfigSnapshot{inputs: inputs, config: cfg})
	return cfg, nil
}

// LoadConfigAsRuntimeConfig loads a config as runtime config.
func (r *Repository) LoadConfigAsRuntimeConfig(ctx context.Context) (*appconfig.Config, []byte, error) {
	// Normalize source data before building the derived payload.
	snapshot, errSnapshot := r.LoadConfigSnapshot(ctx)
	if errSnapshot != nil {
		return nil, nil, errSnapshot
	}
	root, errRoot := ConfigRootFromSnapshot(snapshot)
	if errRoot != nil {
		return nil, nil, errRoot
	}
	lifecycleConfig, errLifecycle := r.LifecycleConfig(ctx)
	if errLifecycle != nil {
		return nil, nil, errLifecycle
	}
	observationBarrierRevision, errBarrier := r.concurrencyObservationBarrierRevision(ctx)
	if errBarrier != nil {
		return nil, nil, errBarrier
	}
	lifecycleConfig.ObservationBarrierRevision = observationBarrierRevision
	root["credential-concurrency"] = lifecycleConfig
	secretChanged, errSecret := normalizeConfigRootSecrets(root)
	if errSecret != nil {
		return nil, nil, errSecret
	}
	authRevision, errAuthRevision := r.PluginStoreAuthRevision(ctx)
	if errAuthRevision != nil {
		return nil, nil, errAuthRevision
	}
	if errProject := projectPluginAuthConfig(root, authRevision); errProject != nil {
		return nil, nil, errProject
	}
	cfg, payload, errConfig := RuntimeConfigFromRoot(root)
	if errConfig != nil {
		return nil, nil, errConfig
	}
	if secretChanged {
		if errUpsert := r.UpsertConfigValue(ctx, "remote-management", root["remote-management"]); errUpsert != nil {
			return nil, nil, errUpsert
		}
	}
	return cfg, payload, nil
}

func (r *Repository) reconcileConfigSnapshotProviderAuthsTx(ctx context.Context, tx *gorm.DB, values, submitted map[string]any) error {
	if tx == nil {
		return fmt.Errorf("database connection is nil")
	}
	if errLock := r.lockAllProviderAuthsForReconciliationTx(ctx, tx); errLock != nil {
		return errLock
	}
	explicitKeys := explicitProviderCredentialConfigKeys(values)
	if len(explicitKeys) == 0 {
		return nil
	}
	cfg, _, errConfig := RuntimeConfigFromRoot(submitted)
	if errConfig != nil {
		return errConfig
	}
	sctx := &synthesizer.SynthesisContext{
		Config:      cfg,
		Now:         time.Now().UTC(),
		IDGenerator: synthesizer.NewStableIDGenerator(),
	}
	auths, errSynthesize := synthesizer.NewConfigSynthesizer().Synthesize(sctx)
	if errSynthesize != nil {
		return errSynthesize
	}
	existing, errExisting := NewRepository(tx).ListAuths(ctx)
	if errExisting != nil {
		return errExisting
	}
	ReuseGeneratedProviderCredentialIDs(existing, auths)
	exported := make(map[string]any, len(explicitKeys))
	if _, errApply := ApplyCredentialConfigToRoot(exported, auths); errApply != nil {
		return errApply
	}
	for key := range explicitKeys {
		if value, exists := exported[key]; exists {
			values[key] = value
		}
		next := providerAuthsForConfigKey(auths, key)
		if errReconcile := r.reconcileProviderAuthsWithLockedActivationGateTx(ctx, tx, key, next, ConcurrencyCredentialReferenceChecker{}); errReconcile != nil {
			return errReconcile
		}
	}
	return nil
}

func explicitProviderCredentialConfigKeys(values map[string]any) map[string]struct{} {
	explicit := make(map[string]struct{})
	for _, key := range providerCredentialConfigKeys {
		if _, exists := values[key]; exists {
			explicit[key] = struct{}{}
		}
	}
	return explicit
}

func providerAuthsForConfigKey(auths []*coreauth.Auth, key string) []*coreauth.Auth {
	next := make([]*coreauth.Auth, 0, len(auths))
	for _, auth := range auths {
		if isProviderAuthForConfigKey(auth, key) {
			next = append(next, auth)
		}
	}
	return next
}

// ConfigRootFromSnapshot derives config root from snapshot.
func ConfigRootFromSnapshot(snapshot map[string]json.RawMessage) (map[string]any, error) {
	root := make(map[string]any, len(snapshot))
	for key, raw := range snapshot {
		if isClusterCredentialConfigKey(key) || strings.TrimSpace(key) == credentialConcurrencyPoliciesRootKey {
			continue
		}
		var value any
		if len(raw) > 0 {
			if errUnmarshal := json.Unmarshal(raw, &value); errUnmarshal != nil {
				return nil, errUnmarshal
			}
		}
		root[key] = value
	}
	return root, nil
}

// RuntimeConfigFromRoot derives runtime config from root.
func RuntimeConfigFromRoot(root map[string]any) (*appconfig.Config, []byte, error) {
	// Normalize before inspecting roots, including v8 imports and snapshots.
	groups, _ := root["api-keys"].(map[string]any)
	var errNormalize error
	root, errNormalize = appconfig.NormalizeConfigRoot(root)
	if errNormalize != nil {
		return nil, nil, errNormalize
	}
	if _, exists := root["port"]; !exists {
		rootWithDefaultPort := make(map[string]any, len(root)+1)
		for key, value := range root {
			rootWithDefaultPort[key] = value
		}
		rootWithDefaultPort["port"] = appconfig.DefaultCPAPort
		root = rootWithDefaultPort
	}
	if _, errSecret := normalizeConfigRootSecrets(root); errSecret != nil {
		return nil, nil, errSecret
	}
	data, errMarshal := yaml.Marshal(root)
	if errMarshal != nil {
		return nil, nil, errMarshal
	}
	cfg := &appconfig.Config{Port: appconfig.DefaultCPAPort}
	cfg.CredentialConcurrency = appconfig.DefaultCredentialConcurrencyConfig()
	cfg.CredentialInFlight = appconfig.DefaultCredentialInFlightConfig()
	cfg.RemoteManagement.PanelGitHubRepository = appconfig.DefaultPanelGitHubRepository
	source := data
	if len(groups) > 0 {
		// Keep the flat runtime payload, but decode credential ownership from the V8 input.
		scoped := maps.Clone(root)
		appconfig.SetV8CredentialGroups(scoped, groups)
		var errScope error
		source, errScope = yaml.Marshal(scoped)
		if errScope != nil {
			return nil, nil, errScope
		}
	}
	if errUnmarshal := yaml.Unmarshal(source, cfg); errUnmarshal != nil {
		return nil, nil, errUnmarshal
	}
	if errValidate := cfg.CredentialInFlight.Validate(); errValidate != nil {
		return nil, nil, errValidate
	}
	if errValidate := appconfig.ValidateCredentialConcurrencyConfig(cfg.CredentialConcurrency); errValidate != nil {
		return nil, nil, errValidate
	}
	if errNormalizeIDs := cfg.NormalizeProviderCredentialIDs(); errNormalizeIDs != nil {
		return nil, nil, errNormalizeIDs
	}
	cfg.NormalizePluginsConfig()
	if cfg.Port <= 0 {
		cfg.Port = appconfig.DefaultCPAPort
	}
	cfg.NormalizeUserEmailConfig()
	cfg.NormalizeTrustedProxies()
	if errTrustedProxies := appconfig.ValidateTrustedProxies(cfg.TrustedProxies); errTrustedProxies != nil {
		return nil, nil, errTrustedProxies
	}
	cfg.SanitizeGeminiKeys()
	cfg.SanitizeInteractionsKeys()
	cfg.SanitizeVertexCompatKeys()
	cfg.SanitizeCodexKeys()
	cfg.SanitizeXAIKeys()
	cfg.SanitizeMetaKeys()
	cfg.SanitizeClaudeKeys()
	cfg.SanitizeOpenAICompatibility()
	cfg.SanitizeOAuthModelAlias()
	if cfg.RemoteManagement.PanelGitHubRepository == "" {
		cfg.RemoteManagement.PanelGitHubRepository = appconfig.DefaultPanelGitHubRepository
	}
	appconfig.ForceHomeRuntimeConfig(cfg)
	return cfg, data, nil
}

func projectPluginAuthConfig(root map[string]any, authRevision int64) error {
	if root == nil {
		return nil
	}
	var plugins map[string]any
	if rawPlugins, exists := root["plugins"]; exists && rawPlugins != nil {
		current, okPlugins := rawPlugins.(map[string]any)
		if !okPlugins {
			return fmt.Errorf("plugins config must be a mapping")
		}
		plugins = make(map[string]any, len(current))
		for key, value := range current {
			plugins[key] = value
		}
	}
	if plugins == nil && authRevision <= 0 {
		return nil
	}
	if plugins == nil {
		plugins = map[string]any{}
	}
	delete(plugins, "store-auth")
	delete(plugins, "sync-revision")
	if authRevision > 0 {
		plugins["auth-revision"] = authRevision
	} else {
		delete(plugins, "auth-revision")
	}
	root["plugins"] = plugins
	return nil
}

// normalizeConfigRootSecrets normalizes a config root secrets.
func normalizeConfigRootSecrets(root map[string]any) (bool, error) {
	// Normalize source data before building the derived payload.
	if len(root) == 0 {
		return false, nil
	}
	rawRemoteManagement, ok := root["remote-management"]
	if !ok || rawRemoteManagement == nil {
		return false, nil
	}
	remoteManagement, ok := rawRemoteManagement.(map[string]any)
	if !ok {
		return false, nil
	}
	rawSecret, ok := remoteManagement["secret-key"]
	if !ok || rawSecret == nil {
		return false, nil
	}
	secret, ok := rawSecret.(string)
	if !ok {
		return false, nil
	}
	normalizedSecret, changed, errNormalizeSecret := appconfig.NormalizeRemoteManagementSecret(secret)
	if errNormalizeSecret != nil {
		return false, errNormalizeSecret
	}
	if !changed {
		return false, nil
	}
	remoteManagement["secret-key"] = normalizedSecret
	root["remote-management"] = remoteManagement
	return true, nil
}

// isClusterCredentialConfigKey reports whether cluster credential config key.
func isClusterCredentialConfigKey(key string) bool {
	switch strings.TrimSpace(key) {
	case "auth-dir", "credential-concurrency", "gemini-api-key", "interactions-api-key", "vertex-api-key", "codex-api-key", "xai-api-key", "meta-api-key", "claude-api-key", "openai-compatibility":
		return true
	default:
		return false
	}
}

// MutateConfigSnapshot applies a management edit to the current database view in one transaction.
// The callback must only transform its input; network and runtime reloads happen after commit.
func (r *Repository) MutateConfigSnapshot(ctx context.Context, nodeHeartbeatTimeout time.Duration, mutate func(map[string]any) (map[string]any, error)) error {
	if mutate == nil {
		return fmt.Errorf("config mutation callback is nil")
	}
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	ctx = contextOrBackground(ctx)
	return withConcurrencyTransaction(ctx, db, func(tx *gorm.DB) error {
		if errLock := lockAPIKeyMutationTransaction(tx); errLock != nil {
			return errLock
		}
		gate, errGate := lockConcurrencyActivationGate(tx)
		if errGate != nil {
			return errGate
		}
		// SQLite's activation-gate insert already holds the write lock. PostgreSQL
		// also needs to serialize legacy config upserts, including newly added roots.
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			if errLock := tx.Exec("LOCK TABLE config IN SHARE ROW EXCLUSIVE MODE").Error; errLock != nil {
				return errLock
			}
		}
		lifecycle, errLifecycle := ensureLifecycleConfigTx(tx, nodeHeartbeatTimeout)
		if errLifecycle != nil {
			return errLifecycle
		}
		if errLock := r.lockAllProviderAuthsForReconciliationTx(ctx, tx); errLock != nil {
			return errLock
		}
		txRepo := NewRepository(tx)
		snapshot, errSnapshot := txRepo.LoadConfigSnapshot(ctx)
		if errSnapshot != nil {
			return errSnapshot
		}
		root, errRoot := ConfigRootFromSnapshot(snapshot)
		if errRoot != nil {
			return errRoot
		}
		root["credential-concurrency"], errRoot = lifecycleConfigFromRecord(lifecycle)
		if errRoot != nil {
			return errRoot
		}
		auths, errAuths := txRepo.ListAuths(ctx)
		if errAuths != nil {
			return errAuths
		}
		if errApply := ApplyV8CredentialConfigToRoot(root, auths); errApply != nil {
			return errApply
		}
		values, errMutate := mutate(root)
		if errMutate != nil {
			return errMutate
		}
		return r.replaceConfigSnapshotWithLockedActivationGateTx(ctx, tx, nodeHeartbeatTimeout, gate, values)
	})
}
