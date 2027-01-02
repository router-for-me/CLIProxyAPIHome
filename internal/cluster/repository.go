package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	appconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/node"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Repository struct {
	db                       *gorm.DB
	participationHints       atomic.Pointer[participationHints]
	publicCatalog            atomic.Pointer[publicCatalogSnapshot]
	pluginSyncConfig         atomic.Pointer[pluginSyncConfigSnapshot]
	cpaSnapshotMu            sync.Mutex
	sessionRootCacheMu       sync.RWMutex
	sessionRootCache         map[string]string
	usagePluginPending       sync.Map
	usagePluginAdmissionOnce sync.Once
	usagePluginAdmission     chan struct{}
}

type UpsertResult string

const (
	UpsertResultCreated   UpsertResult = "created"
	UpsertResultUpdated   UpsertResult = "updated"
	UpsertResultUnchanged UpsertResult = "unchanged"
	UpsertResultRestored  UpsertResult = "restored"
)

const clusterEventAdvisoryLockKey int64 = 749327842680272317

type APIKeyUpsertStats struct {
	Created        int
	Updated        int
	Unchanged      int
	Restored       int
	Removed        int
	RuntimeChanged bool
}

// Changed reports whether api key rows were mutated.
func (s APIKeyUpsertStats) Changed() bool {
	return s.Created != 0 || s.Updated != 0 || s.Restored != 0 || s.Removed != 0
}

// RequiresRuntimeRefresh reports whether the accepted API key set or its
// dispatch-affecting bindings changed.
func (s APIKeyUpsertStats) RequiresRuntimeRefresh() bool {
	return s.RuntimeChanged
}

// NewRepository creates a new repository.
func NewRepository(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// DialectName returns the repository database dialect.
func (r *Repository) DialectName() string {
	db, errDB := r.database()
	if errDB != nil || db.Dialector == nil {
		return ""
	}
	return db.Dialector.Name()
}

// AuthToRecord converts auth to record.
func AuthToRecord(auth *coreauth.Auth) (*AuthRecord, error) {
	// Normalize auth state before updating runtime indexes.
	if auth == nil {
		return nil, fmt.Errorf("auth is nil")
	}
	if auth.RuntimeProjection {
		return nil, coreauth.ErrRuntimeProjectionPersist
	}
	if strings.TrimSpace(auth.ID) == "" {
		return nil, fmt.Errorf("auth id is required")
	}
	if strings.TrimSpace(auth.Index) == "" {
		return nil, fmt.Errorf("auth index is required")
	}
	if auth.ID != auth.Index {
		return nil, fmt.Errorf("auth id %q and index %q must match", auth.ID, auth.Index)
	}

	// Config reconciliation and OAuth writes share the SDK's weight limits.
	if errWeight := sdk.ValidateAuthWeight(&sdk.Auth{Attributes: auth.Attributes, Metadata: auth.Metadata}); errWeight != nil {
		return nil, fmt.Errorf("%w: %w", ErrCredentialValidation, errWeight)
	}
	if options, ok := auth.Metadata["credential_options"].(map[string]any); ok {
		if errWeight := sdk.ValidateAuthWeight(&sdk.Auth{Metadata: options}); errWeight != nil {
			return nil, fmt.Errorf("%w: %w", ErrCredentialValidation, errWeight)
		}
	}

	rawJSON, errMarshal := json.Marshal(auth)
	if errMarshal != nil {
		return nil, errMarshal
	}

	record := &AuthRecord{
		UUID:                 auth.ID,
		UserID:               auth.OwnerUserID,
		ProxyID:              auth.PoolProxyID,
		OriginalProxyURL:     auth.OriginalProxyURL,
		AuthJSON:             JSONB(rawJSON),
		Version:              1,
		QuotaIdentityVersion: 1,
		ID:                   auth.ID,
		Index:                auth.Index,
		Provider:             auth.Provider,
		Label:                auth.Label,
		Prefix:               auth.Prefix,
		Status:               auth.Status,
		Disabled:             auth.Disabled,
		Unavailable:          auth.Unavailable,
		CreatedAt:            auth.CreatedAt,
		UpdatedAt:            auth.UpdatedAt,
	}

	if auth.OwnerUserID != nil {
		identity := privateIdentity(auth)
		if *auth.OwnerUserID == 0 || identity == "" {
			return nil, ErrPrivateCredential
		}
		record.PrivateIdentity = &identity
	}
	if auth.Attributes != nil {
		record.BaseURL = strings.TrimSpace(auth.Attributes["base_url"])
		record.APIKeyHash = hashValue(auth.Attributes["api_key"])
		record.CompatName = strings.TrimSpace(auth.Attributes["compat_name"])
		record.ProviderKey = strings.TrimSpace(auth.Attributes["provider_key"])
		record.ModelsHash = strings.TrimSpace(auth.Attributes["models_hash"])
	}
	record.LastRefreshedAt = timePtrOrNil(auth.LastRefreshedAt)
	record.NextRefreshAfter = timePtrOrNil(auth.NextRefreshAfter)
	record.NextRetryAfter = authNextRetryAfterTime(auth)

	return record, nil
}

// RecordToAuth records a to auth.
func RecordToAuth(record *AuthRecord) (*coreauth.Auth, error) {
	// Resolve credential context before calling upstream OAuth services.
	if record == nil {
		return nil, fmt.Errorf("auth record is nil")
	}
	if strings.TrimSpace(record.UUID) == "" {
		return nil, fmt.Errorf("auth record uuid is required")
	}
	if record.ID != record.UUID {
		return nil, fmt.Errorf("auth record id %q must match uuid %q", record.ID, record.UUID)
	}
	if record.Index != record.UUID {
		return nil, fmt.Errorf("auth record index %q must match uuid %q", record.Index, record.UUID)
	}

	auth := &coreauth.Auth{}
	if errUnmarshal := json.Unmarshal([]byte(record.AuthJSON), auth); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if auth.ID != record.UUID {
		return nil, fmt.Errorf("auth json id %q must match uuid %q", auth.ID, record.UUID)
	}
	coreauth.ReconcileLegacyFileAuthKind(auth)
	if auth.Metadata[appconfig.HomeCredentialConfigMetadataKey] != nil || strings.HasPrefix(auth.Attributes["source"], "config:") {
		if appconfig.CredentialUsesDefaultBaseURL(auth.Metadata) {
			if base := sdkconfig.DefaultCredentialBaseURL(auth.Provider); base == "" {
				delete(auth.Attributes, "base_url")
			} else {
				if auth.Attributes == nil {
					auth.Attributes = make(map[string]string)
				}
				auth.Attributes["base_url"] = base
			}
		}
		// Admission runs before dispatch, so it must see the same SDK options
		// even when the row was synthesized by an older Home.
		provider, options, errOptions := appconfig.CredentialExecutionOptions(auth.Provider, auth.Attributes, auth.Metadata)
		if errOptions != nil {
			return nil, errOptions
		}
		if len(options) > 0 {
			if auth.Attributes == nil {
				auth.Attributes = make(map[string]string)
			}
			if errApply := credentials.ApplyStoredOptions(provider, options, auth.Attributes, auth.Metadata); errApply != nil {
				return nil, fmt.Errorf("restore credential options: %w", errApply)
			}
		}
	} else {
		view := sdk.Auth{Provider: auth.Provider, ProxyURL: auth.ProxyURL, Attributes: auth.Attributes, Metadata: auth.Metadata}
		grants.RestoreOAuthRoutingMetadata(&view)
		auth.Attributes, auth.ProxyURL = view.Attributes, view.ProxyURL
	}
	auth.OwnerUserID = record.UserID
	auth.PoolProxyID = record.ProxyID
	auth.OriginalProxyURL = record.OriginalProxyURL
	if record.PrivateIdentity != nil && (auth.Provider == "kimi" || auth.Provider == "kimi-ai") {
		auth.PrivateGrantIdentity = *record.PrivateIdentity
	}
	auth.Index = record.Index
	auth.StateVersion = record.Version
	auth.CredentialIdentityVersion = quotaCredentialIdentityVersion(*record)

	return auth, nil
}

// UpsertAuth inserts or updates an auth.
func (r *Repository) UpsertAuth(ctx context.Context, auth *coreauth.Auth, op string) (*AuthRecord, error) {
	record, _, errUpsertAuth := r.UpsertAuthWithResult(ctx, auth, op)
	return record, errUpsertAuth
}

// UpsertAuthWithResult inserts or updates an auth and reports the mutation result.
func (r *Repository) UpsertAuthWithResult(ctx context.Context, auth *coreauth.Auth, op string) (*AuthRecord, UpsertResult, error) {
	return r.upsertAuthWithResult(ctx, auth, op, false)
}

// UpsertAuthPreservingDisabled preserves disabled state and leaves unchanged provider configurations intact.
func (r *Repository) UpsertAuthPreservingDisabled(ctx context.Context, auth *coreauth.Auth, op string) (*AuthRecord, error) {
	record, _, errUpsert := r.upsertAuthWithResult(ctx, auth, op, true)
	return record, errUpsert
}

func (r *Repository) upsertAuthWithResult(ctx context.Context, auth *coreauth.Auth, op string, preserveDisabled bool) (*AuthRecord, UpsertResult, error) {
	// Normalize auth state before updating runtime indexes.
	db, errDB := r.database()
	if errDB != nil {
		return nil, "", errDB
	}
	record, errRecord := AuthToRecord(auth)
	if errRecord != nil {
		return nil, "", errRecord
	}
	if strings.TrimSpace(op) == "" {
		op = "upsert"
	}

	ctx = contextOrBackground(ctx)
	result := UpsertResultUnchanged
	out := record
	errTransaction := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize public imports with self-service login on every node.
		publicWrite := record.UserID == nil && auth.StateVersion == 0
		_, checkCapacity, errCapacity := beginPublicProxyEdit(ctx, tx, publicWrite)
		if errCapacity != nil {
			return errCapacity
		}
		if publicWrite && auth.AuthKind() != coreauth.AuthKindAPIKey {
			if identity := privateIdentity(auth); identity != "" {
				if errConflict := checkCredentialConflict(tx, auth, identity); errConflict != nil {
					return errConflict
				}
			}
		}
		if strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
			if errSeed := seedCodexClaim(tx, auth.Metadata); errSeed != nil {
				return errSeed
			}
		}

		existing := AuthRecord{}
		query := tx.Unscoped().Where("uuid = ?", record.UUID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		errFirst := query.First(&existing).Error
		switch {
		case errors.Is(errFirst, gorm.ErrRecordNotFound):
			record.Version = 1
			record.QuotaIdentityVersion = 1
			if errCreate := tx.Create(record).Error; errCreate != nil {
				return errCreate
			}
			result = UpsertResultCreated
			out = record
		case errFirst != nil:
			return errFirst
		default:
			if !sameOptionalUint(existing.UserID, record.UserID) || (existing.UserID != nil && (existing.DeletedAt.Valid || !sameOptionalString(existing.PrivateIdentity, record.PrivateIdentity))) {
				return ErrPrivateCredential
			}
			if existing.UserID != nil {
				current, errDecode := RecordToAuth(&existing)
				if errDecode != nil {
					return errDecode
				}
				if auth.ProxyURL != current.ProxyURL || auth.PoolProxyID != existing.ProxyID || preserveDisabled {
					return ErrPrivateCredential
				}
			}
			if auth.StateVersion > 0 {
				switch {
				case existing.DeletedAt.Valid, existing.Version > auth.StateVersion:
					result = UpsertResultUnchanged
					out = &existing
					return nil
				case existing.Version < auth.StateVersion:
					return fmt.Errorf("auth state version %d is ahead of persisted version %d", auth.StateVersion, existing.Version)
				}
			}
			if preserveDisabled {
				current, errCurrent := RecordToAuth(&existing)
				if errCurrent != nil {
					return errCurrent
				}
				next := auth.Clone()
				if !existing.DeletedAt.Valid {
					currentConfig, nextConfig := make(map[string]any), make(map[string]any)
					if _, errApplyCurrent := ApplyCredentialConfigToRoot(currentConfig, []*coreauth.Auth{current}); errApplyCurrent != nil {
						return errApplyCurrent
					}
					if _, errApplyNext := ApplyCredentialConfigToRoot(nextConfig, []*coreauth.Auth{auth}); errApplyNext != nil {
						return errApplyNext
					}
					// Compare the actual configuration trees, not lossy Go/JSON projections.
					currentConfig, errCurrentTree := appconfig.NormalizeConfigRoot(currentConfig)
					if errCurrentTree != nil {
						return errCurrentTree
					}
					nextConfig, errNextTree := appconfig.NormalizeConfigRoot(nextConfig)
					if errNextTree != nil {
						return errNextTree
					}
					currentJSON, errCurrentJSON := json.Marshal(currentConfig)
					if errCurrentJSON != nil {
						return errCurrentJSON
					}
					nextJSON, errNextJSON := json.Marshal(nextConfig)
					if errNextJSON != nil {
						return errNextJSON
					}
					sameConfig, errCompare := semanticJSONEqual(currentJSON, nextJSON)
					if errCompare != nil {
						return errCompare
					}
					// A scope-only edit retains live cooldowns and timestamps. The normal
					// JSON comparison below also preserves the revision on a true no-op.
					if len(currentConfig) > 0 && sameConfig {
						next = current
						if scope := auth.Metadata[appconfig.HomeCredentialGroupMetadataKey]; scope != nil {
							if next.Metadata == nil {
								next.Metadata = make(map[string]any)
							}
							next.Metadata[appconfig.HomeCredentialGroupMetadataKey] = scope
						} else {
							delete(next.Metadata, appconfig.HomeCredentialGroupMetadataKey)
						}
					}
				}
				next.Disabled = current.Disabled
				next.Status = current.Status
				next.StatusMessage = current.StatusMessage
				preservedRecord, errRecordPreserved := AuthToRecord(next)
				if errRecordPreserved != nil {
					return errRecordPreserved
				}
				record = preservedRecord
			}
			if !existing.DeletedAt.Valid && existing.UserID == nil && existing.ProxyID != "" {
				// Provider/config reconciliation must not silently remove an assignment.
				current, errCurrent := RecordToAuth(&existing)
				if errCurrent != nil {
					return errCurrent
				}
				record.ProxyID, record.OriginalProxyURL = existing.ProxyID, existing.OriginalProxyURL
				if auth.StateVersion == 0 && auth.PoolProxyID == "" {
					record.OriginalProxyURL = auth.ProxyURL
				}
				next, errNext := RecordToAuth(record)
				if errNext != nil {
					return errNext
				}
				if next.ProxyURL != current.ProxyURL {
					setCredentialProxy(next, current.ProxyURL)
					encoded, errEncode := json.Marshal(next)
					if errEncode != nil {
						return errEncode
					}
					record.AuthJSON = JSONB(encoded)
				}
			}
			sameJSON, errJSONEqual := semanticJSONEqual([]byte(existing.AuthJSON), []byte(record.AuthJSON))
			if errJSONEqual != nil {
				return errJSONEqual
			}
			if !existing.DeletedAt.Valid && sameJSON && record.OriginalProxyURL == existing.OriginalProxyURL {
				result = UpsertResultUnchanged
				out = &existing
				return nil
			}
			identityChanged := existing.DeletedAt.Valid || quotaCredentialIdentityChanged(existing, *record)
			identityVersion := existing.QuotaIdentityVersion
			if identityVersion <= 0 {
				identityVersion = 1
			}
			if identityChanged {
				identityVersion++
			}
			record.Version = existing.Version + 1
			record.QuotaIdentityVersion = identityVersion
			record.DeletedAt = gorm.DeletedAt{}
			if errUpdate := tx.Unscoped().Select("*").Where("uuid = ?", record.UUID).Updates(record).Error; errUpdate != nil {
				return errUpdate
			}
			if identityChanged {
				if errDeleteSnapshot := tx.Where("credential_id = ?", record.UUID).Delete(&QuotaSnapshotRecord{}).Error; errDeleteSnapshot != nil {
					return errDeleteSnapshot
				}
				if errDeleteWindows := tx.Where("credential_id = ?", record.UUID).Delete(&QuotaWindowRecord{}).Error; errDeleteWindows != nil {
					return errDeleteWindows
				}
			}
			if existing.DeletedAt.Valid {
				result = UpsertResultRestored
			} else {
				result = UpsertResultUpdated
			}
			out = record
		}
		if errCheck := checkCapacity(); errCheck != nil {
			return errCheck
		}
		return appendEvent(tx, "auth", op, record.UUID, record.Version)
	})
	if errTransaction != nil {
		return nil, "", errTransaction
	}

	return out, result, nil
}

// GetAuth returns an auth.
func (r *Repository) GetAuth(ctx context.Context, uuid string) (*coreauth.Auth, *AuthRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, nil, errDB
	}

	record := &AuthRecord{}
	errFirst := db.WithContext(contextOrBackground(ctx)).Where("uuid = ?", uuid).First(record).Error
	if errFirst != nil {
		return nil, nil, errFirst
	}

	auth, errAuth := RecordToAuth(record)
	if errAuth != nil {
		return nil, nil, errAuth
	}
	return auth, record, nil
}

// WithAuthRefreshLock runs a short credential mutation under the database row lock.
// Deprecated: OAuth refresh network calls must use the lease flow instead.
func (r *Repository) WithAuthRefreshLock(ctx context.Context, uuid string, fn func(tx *Repository, auth *coreauth.Auth) (*coreauth.Auth, error)) (*coreauth.Auth, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return nil, fmt.Errorf("cluster auth uuid is required")
	}
	if fn == nil {
		return nil, fmt.Errorf("cluster auth refresh lock callback is nil")
	}

	var out *coreauth.Auth
	errTransaction := db.WithContext(contextOrBackground(ctx)).Transaction(func(txDB *gorm.DB) error {
		record := &AuthRecord{}
		query := txDB.Where("uuid = ?", uuid)
		if txDB.Dialector != nil && txDB.Dialector.Name() == "sqlite" {
			if errLock := txDB.Exec(`UPDATE "auth" SET "version" = "version" WHERE "uuid" = ?`, uuid).Error; errLock != nil {
				return errLock
			}
		} else {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if errFirst := query.First(record).Error; errFirst != nil {
			return errFirst
		}
		auth, errAuth := RecordToAuth(record)
		if errAuth != nil {
			return errAuth
		}
		auth.ID = uuid
		auth.Index = uuid
		refreshed, errRefresh := fn(&Repository{db: txDB}, auth)
		if errRefresh != nil {
			return errRefresh
		}
		out = refreshed
		return nil
	})
	if errTransaction != nil {
		return nil, errTransaction
	}
	return out, nil
}

// MutateAuth loads an auth row under a write lock, applies mutate to the
// decoded auth, and persists the result in the same transaction when mutate
// reports a change. Concurrent mutations from other Home nodes serialize on
// the row lock, which keeps read-modify-write transitions such as quota
// backoff escalation atomic across the cluster. The returned auth and record
// reflect the post-transaction row state.
func (r *Repository) MutateAuth(ctx context.Context, uuid string, op string, mutate func(auth *coreauth.Auth) bool) (*coreauth.Auth, *AuthRecord, bool, error) {
	if mutate == nil {
		return nil, nil, false, fmt.Errorf("cluster auth mutate callback is nil")
	}
	// Existing callers always publish changed credentials, including explicit
	// revision fences for resets and refresh operations.
	return r.mutateAuthState(ctx, uuid, op, func(auth *coreauth.Auth) coreauth.StateMutation {
		if mutate(auth) {
			return coreauth.StateMutationChanged
		}
		return coreauth.StateMutationUnchanged
	})
}

// mutateAuthState persists observation fences without issuing a reload event.
// Both kinds of writes advance the revision under the same auth row lock.
func (r *Repository) mutateAuthState(ctx context.Context, uuid string, op string, mutate func(auth *coreauth.Auth) coreauth.StateMutation) (*coreauth.Auth, *AuthRecord, bool, error) {
	// Keep validation before state changes so failures leave existing data intact.
	db, errDB := r.database()
	if errDB != nil {
		return nil, nil, false, errDB
	}
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return nil, nil, false, fmt.Errorf("cluster auth uuid is required")
	}
	if mutate == nil {
		return nil, nil, false, fmt.Errorf("cluster auth mutate callback is nil")
	}
	if strings.TrimSpace(op) == "" {
		op = "update"
	}

	var outAuth *coreauth.Auth
	var outRecord *AuthRecord
	changed := false
	ctx = contextOrBackground(ctx)
	errTransaction := db.WithContext(ctx).Transaction(func(txDB *gorm.DB) error {
		existing := &AuthRecord{}
		errFirst := txDB.Clauses(clause.Locking{Strength: "UPDATE"}).Where("uuid = ?", uuid).First(existing).Error
		if errFirst != nil {
			return errFirst
		}

		auth, errAuth := RecordToAuth(existing)
		if errAuth != nil {
			return errAuth
		}
		auth.ID = uuid
		auth.Index = uuid

		if op == "refresh-claim" && (existing.UserID != nil || existing.ProxyID != "") {
			if errProxy := NewRepository(txDB).CheckPrivateProxy(ctx, auth); errProxy != nil {
				return errProxy
			}
		}
		previousProxy := auth.ProxyURL
		mutation := mutate(auth)
		switch mutation {
		case coreauth.StateMutationUnchanged:
		case coreauth.StateMutationChanged, coreauth.StateMutationObservation:
			changed = true
		default:
			return fmt.Errorf("invalid auth state mutation: %d", mutation)
		}
		if !changed {
			outAuth = auth
			outRecord = existing
			return nil
		}

		record, errRecord := AuthToRecord(auth)
		if errRecord != nil {
			return errRecord
		}
		record.OriginalProxyURL = existing.OriginalProxyURL
		if existing.ProxyID != record.ProxyID || (existing.ProxyID != "" && auth.ProxyURL != previousProxy) {
			return ErrProxyUnavailable
		}
		if !sameOptionalUint(existing.UserID, record.UserID) || !sameOptionalString(existing.PrivateIdentity, record.PrivateIdentity) {
			return ErrPrivateCredential
		}
		identityChanged := quotaCredentialIdentityChanged(*existing, *record)
		record.QuotaIdentityVersion = quotaCredentialIdentityVersion(*existing)
		if identityChanged {
			record.QuotaIdentityVersion++
		}
		record.Version = existing.Version + 1
		auth.StateVersion = record.Version
		record.CreatedAt = existing.CreatedAt
		if errUpdate := txDB.Select("*").Where("uuid = ?", uuid).Updates(record).Error; errUpdate != nil {
			return errUpdate
		}
		if identityChanged {
			if errDeleteSnapshot := txDB.Where("credential_id = ?", uuid).Delete(&QuotaSnapshotRecord{}).Error; errDeleteSnapshot != nil {
				return errDeleteSnapshot
			}
			if errDeleteWindows := txDB.Where("credential_id = ?", uuid).Delete(&QuotaWindowRecord{}).Error; errDeleteWindows != nil {
				return errDeleteWindows
			}
		}
		outAuth = auth
		outRecord = record
		if mutation == coreauth.StateMutationObservation {
			return nil
		}
		return appendEvent(txDB, "auth", op, uuid, record.Version)
	})
	if errTransaction != nil {
		return nil, nil, false, errTransaction
	}
	return outAuth, outRecord, changed, nil
}

// ListAuthIndex returns an auth index.
func (r *Repository) ListAuthIndex(ctx context.Context) ([]AuthIndex, error) {
	// Normalize auth state before updating runtime indexes.
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}

	var records []AuthRecord
	if errFind := db.WithContext(contextOrBackground(ctx)).Order("id").Find(&records).Error; errFind != nil {
		return nil, errFind
	}

	out := make([]AuthIndex, 0, len(records))
	for i := range records {
		record := &records[i]
		auth, errAuth := RecordToAuth(record)
		if errAuth != nil {
			return nil, errAuth
		}
		out = append(out, authIndexFromRecord(record, auth))
	}
	return out, nil
}

// LiveClusterNodeByIPAndSecret handles a live cluster node by ip and secret.
func (r *Repository) LiveClusterNodeByIPAndSecret(ctx context.Context, ip string, secret string, cutoff time.Time) (*ClusterNodeRecord, error) {
	// Keep validation before state changes so failures leave existing data intact.
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return nil, nil
	}
	secretHash := nodeSecretHash(secret)
	if secretHash == "" {
		return nil, nil
	}
	if cutoff.IsZero() {
		cutoff = time.Now().UTC().Add(-defaultHeartbeatTimeout)
	}

	record := &ClusterNodeRecord{}
	errFirst := db.WithContext(contextOrBackground(ctx)).
		Where("ip = ? AND secret_hash = ? AND port > ? AND last_seen_at >= ?", ip, secretHash, 0, cutoff).
		Order("started_at ASC, port ASC").
		First(record).Error
	if errFirst != nil {
		if errors.Is(errFirst, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, errFirst
	}
	return record, nil
}

// listDiscoverableHomes advertises only the live process that published each
// address. A retired or fenced process can still have a fresh cluster heartbeat.
func (r *Repository) listDiscoverableHomes(ctx context.Context, cutoff time.Time) ([]ClusterNodeRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var nodes []ClusterNodeRecord
	errFind := liveHomeQuery(db.WithContext(contextOrBackground(ctx)), cutoff).
		Select("node.ip, node.port, node.client_count, node.started_at, node.last_seen_at").
		Where("node.port > 0 AND process.home_ip IS NOT NULL").Scan(&nodes).Error
	return nodes, errFind
}

// ListLiveClusterNodes returns live cluster nodes.
func (r *Repository) ListLiveClusterNodes(ctx context.Context, cutoff time.Time) ([]ClusterNodeRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	if cutoff.IsZero() {
		cutoff = time.Now().UTC().Add(-defaultHeartbeatTimeout)
	}

	var records []ClusterNodeRecord
	errFind := db.WithContext(contextOrBackground(ctx)).
		Where("port > ? AND last_seen_at >= ?", 0, cutoff).
		Order("client_count ASC, started_at ASC, ip ASC, port ASC").
		Find(&records).Error
	if errFind != nil {
		return nil, errFind
	}
	return records, nil
}

// ListClusterNodes returns known Home cluster nodes, optionally bounded by last seen time.
func (r *Repository) ListClusterNodes(ctx context.Context, cutoff time.Time) ([]ClusterNodeRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var records []ClusterNodeRecord
	query := db.WithContext(contextOrBackground(ctx)).Where("port > ?", 0)
	if !cutoff.IsZero() {
		query = query.Where("last_seen_at >= ?", cutoff)
	}
	errFind := query.Order("started_at ASC, ip ASC, port ASC").Find(&records).Error
	if errFind != nil {
		return nil, errFind
	}
	return records, nil
}

// ReplaceCPANodeSnapshot replaces the active CPA connection snapshot owned by one Home node.
func (r *Repository) ReplaceCPANodeSnapshot(ctx context.Context, homeIP string, homePort int, nodes []node.Node, seenAt time.Time) error {
	return r.replaceCPANodeSnapshot(ctx, HomeIncarnationID{IP: homeIP, Port: homePort}, nodes, seenAt, false)
}

// ReplaceCPANodeSnapshotForIncarnation writes a snapshot only for the active exact Home process incarnation.
func (r *Repository) ReplaceCPANodeSnapshotForIncarnation(ctx context.Context, home HomeIncarnationID, nodes []node.Node, seenAt time.Time) error {
	return r.replaceCPANodeSnapshot(ctx, home, nodes, seenAt, true)
}

func (r *Repository) replaceCPANodeSnapshot(ctx context.Context, home HomeIncarnationID, nodes []node.Node, seenAt time.Time, requireActiveIncarnation bool) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	// Heartbeats and RESP count updates share this Repository. Serialize the complete replacement
	// independently of the shared Home lifecycle lock, including its DELETE and CREATE statements.
	r.cpaSnapshotMu.Lock()
	defer r.cpaSnapshotMu.Unlock()
	home.IP = strings.TrimSpace(home.IP)
	if home.IP == "" {
		return fmt.Errorf("home ip is required")
	}
	if home.Port <= 0 {
		return fmt.Errorf("home port must be greater than 0")
	}
	if requireActiveIncarnation && home.StartedAt.IsZero() {
		return fmt.Errorf("Home incarnation is required")
	}
	if seenAt.IsZero() {
		seenAt = time.Now().UTC()
	} else {
		seenAt = seenAt.UTC()
	}

	records := make([]CPANodeRecord, 0, len(nodes))
	seenKeys := make(map[string]struct{}, len(nodes))
	for _, item := range nodes {
		key := cpaNodeKey(item)
		if key == "" {
			continue
		}
		if _, ok := seenKeys[key]; ok {
			continue
		}
		seenKeys[key] = struct{}{}
		clientCount := item.ClientCount
		connectedAt := item.Connected
		if connectedAt.IsZero() {
			connectedAt = seenAt
		} else {
			connectedAt = connectedAt.UTC()
		}
		if clientCount <= 0 && item.OpenConnections <= 0 && item.ActiveHandlers <= 0 {
			continue
		}
		records = append(records, CPANodeRecord{
			HomeIP:                 home.IP,
			HomePort:               home.Port,
			HomeStartedAt:          home.StartedAt,
			NodeKey:                key,
			NodeID:                 strings.TrimSpace(item.NodeID),
			ClientIP:               strings.TrimSpace(item.IP),
			ClientCount:            clientCount,
			CertificateFingerprint: strings.TrimSpace(item.CertificateFingerprint),
			OpenConnections:        item.OpenConnections,
			ActiveHandlers:         item.ActiveHandlers,
			LatestCancelRevision:   item.LatestCancelRevision,
			ConnectedAt:            connectedAt,
			LastSeenAt:             seenAt,
		})
	}

	return db.WithContext(contextOrBackground(ctx)).Transaction(func(tx *gorm.DB) error {
		if requireActiveIncarnation {
			if errHome := verifyActiveHomeIncarnation(tx, home); errHome != nil {
				return errHome
			}
		}
		if errDelete := tx.Where("home_ip = ? AND home_port = ? AND home_started_at = ?", home.IP, home.Port, home.StartedAt).Delete(&CPANodeRecord{}).Error; errDelete != nil {
			return errDelete
		}
		if len(records) == 0 {
			return nil
		}
		return tx.Create(&records).Error
	})
}

// DeleteExpiredCPANodeSnapshots removes derived snapshots after the retention window.
func (r *Repository) DeleteExpiredCPANodeSnapshots(ctx context.Context, retention time.Duration) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	if retention <= 0 {
		return fmt.Errorf("CPA node snapshot retention must be greater than 0")
	}
	return db.WithContext(contextOrBackground(ctx)).Transaction(func(tx *gorm.DB) error {
		now, errNow := DatabaseNow(ctx, tx)
		if errNow != nil {
			return errNow
		}
		return tx.Where("last_seen_at < ?", now.Add(-retention)).Delete(&CPANodeRecord{}).Error
	})
}

// ListActiveCPAMemberships returns the authoritative active CPA owners.
func (r *Repository) ListActiveCPAMemberships(ctx context.Context) ([]CPANodeMembershipRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var records []CPANodeMembershipRecord
	errFind := db.WithContext(contextOrBackground(ctx)).
		Where("state = ?", MembershipStateActive).
		Order("certificate_fingerprint ASC").
		Find(&records).Error
	if errFind != nil {
		return nil, errFind
	}
	return records, nil
}

// ListLiveCPANodes returns live CPA node snapshots reported by active Home nodes.
func (r *Repository) ListLiveCPANodes(ctx context.Context, cutoff time.Time) ([]CPANodeRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	if cutoff.IsZero() {
		cutoff = time.Now().UTC().Add(-defaultHeartbeatTimeout)
	}

	var records []CPANodeRecord
	errFind := db.WithContext(contextOrBackground(ctx)).
		Where("last_seen_at >= ?", cutoff).
		Order("connected_at ASC, client_ip ASC, node_id ASC, home_ip ASC, home_port ASC").
		Find(&records).Error
	if errFind != nil {
		return nil, errFind
	}
	return records, nil
}

// ListCPANodeSnapshots returns known CPA node snapshots, optionally bounded by last seen time.
func (r *Repository) ListCPANodeSnapshots(ctx context.Context, cutoff time.Time) ([]CPANodeRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}

	var records []CPANodeRecord
	query := db.WithContext(contextOrBackground(ctx))
	if !cutoff.IsZero() {
		query = query.Where("last_seen_at >= ?", cutoff)
	}
	errFind := query.Order("home_ip ASC, home_port ASC, connected_at ASC, client_ip ASC, node_id ASC").Find(&records).Error
	if errFind != nil {
		return nil, errFind
	}
	return records, nil
}

func cpaNodeKey(item node.Node) string {
	fingerprint := strings.TrimSpace(item.CertificateFingerprint)
	if fingerprint != "" {
		return "fingerprint:" + fingerprint
	}
	nodeID := strings.TrimSpace(item.NodeID)
	if nodeID != "" {
		return "node:" + nodeID
	}
	clientIP := strings.TrimSpace(item.IP)
	if clientIP == "" {
		return ""
	}
	return "ip:" + clientIP
}

// ListAuths loads active credentials, optionally limited to the supplied UUIDs.
func (r *Repository) ListAuths(ctx context.Context, ids ...string) ([]*coreauth.Auth, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}

	var records []AuthRecord
	query := db.WithContext(contextOrBackground(ctx)).Order("id")
	if len(ids) > 0 {
		query = query.Where("uuid IN ?", ids)
	}
	if errFind := query.Find(&records).Error; errFind != nil {
		return nil, errFind
	}

	auths := make([]*coreauth.Auth, 0, len(records))
	for _, record := range records {
		auth, errAuth := RecordToAuth(&record)
		if errAuth != nil {
			return nil, errAuth
		}
		auth.ID = record.UUID
		auth.Index = record.UUID
		auths = append(auths, auth)
	}
	return auths, nil
}

// SoftDeleteAuth handles a soft delete auth.
func (r *Repository) SoftDeleteAuth(ctx context.Context, uuid string) error {
	_, errDelete := r.SoftDeleteAuthWithVersion(ctx, uuid)
	return errDelete
}

// SoftDeleteAuthWithVersion soft-deletes an auth and returns its tombstone revision.
func (r *Repository) SoftDeleteAuthWithVersion(ctx context.Context, uuid string) (int64, error) {
	// Validate request inputs before mutating persisted state.
	db, errDB := r.database()
	if errDB != nil {
		return 0, errDB
	}

	ctx = contextOrBackground(ctx)
	deletedVersion := int64(0)
	errTransaction := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if errLock := lockAPIKeyMutationTransaction(tx); errLock != nil {
			return errLock
		}
		record := AuthRecord{}
		query := tx.Where("uuid = ?", uuid)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if errFirst := query.First(&record).Error; errFirst != nil {
			return errFirst
		}
		newVersion := record.Version + 1
		if errUpdate := tx.Model(&record).Update("version", newVersion).Error; errUpdate != nil {
			return errUpdate
		}
		record.Version = newVersion
		if errDelete := tx.Delete(&record).Error; errDelete != nil {
			return errDelete
		}
		if errDeleteSnapshot := tx.Where("credential_id = ?", uuid).Delete(&QuotaSnapshotRecord{}).Error; errDeleteSnapshot != nil {
			return errDeleteSnapshot
		}
		if errDeleteWindows := tx.Where("credential_id = ?", uuid).Delete(&QuotaWindowRecord{}).Error; errDeleteWindows != nil {
			return errDeleteWindows
		}
		if record.UserID != nil {
			if errKeys := tx.Where("auth_id = ?", uuid).Delete(&APIKeyRecord{}).Error; errKeys != nil {
				return errKeys
			}
			if errLogin := tx.Model(&OAuthSessionRecord{}).Where("user_id = ? AND auth_id = ? AND status IN ?", *record.UserID, uuid, activeUserLogins).Updates(map[string]any{"status": "cancelled", "data": nil}).Error; errLogin != nil {
				return errLogin
			}
			if errConfig := appendEvent(tx, "config", "upsert", configAPIKeysRootKey, time.Now().UnixNano()); errConfig != nil {
				return errConfig
			}
		}
		if errEvent := appendEvent(tx, "auth", "delete", record.UUID, record.Version); errEvent != nil {
			return errEvent
		}
		deletedVersion = record.Version
		return nil
	})
	if errTransaction != nil {
		return 0, errTransaction
	}
	return deletedVersion, nil
}

const configAPIKeysRootKey = "api-keys"

// normalizeAPIKeys normalizes API keys sourced from config.yaml.
func normalizeAPIKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		trimmedKey := strings.TrimSpace(key)
		if trimmedKey == "" {
			continue
		}
		if _, exists := seen[trimmedKey]; exists {
			continue
		}
		seen[trimmedKey] = struct{}{}
		normalized = append(normalized, trimmedKey)
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

// normalizeAPIKeysFromAny converts a config.yaml api-keys value into a normalized string slice.
func normalizeAPIKeysFromAny(value any) []string {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		return normalizeAPIKeys([]string{typed})
	case []string:
		return normalizeAPIKeys(typed)
	case []any:
		keys := make([]string, 0, len(typed))
		for _, item := range typed {
			str, ok := item.(string)
			if !ok {
				continue
			}
			keys = append(keys, str)
		}
		return normalizeAPIKeys(keys)
	default:
		return nil
	}
}

// replaceAPIKeysTx replaces the active API keys in the api_key table using soft deletes.
func replaceAPIKeysTx(ctx context.Context, tx *gorm.DB, keys []string) error {
	_, errReplace := replaceAPIKeysTxWithStats(ctx, tx, keys)
	return errReplace
}

// UpsertAPIKeys inserts or restores API keys without deleting keys missing from the input.
func (r *Repository) UpsertAPIKeys(ctx context.Context, keys []string) (APIKeyUpsertStats, error) {
	db, errDB := r.database()
	if errDB != nil {
		return APIKeyUpsertStats{}, errDB
	}

	ctx = contextOrBackground(ctx)
	var stats APIKeyUpsertStats
	errTransaction := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var errUpsertAPIKeys error
		stats, errUpsertAPIKeys = upsertAPIKeysTxWithStats(ctx, tx, keys)
		if errUpsertAPIKeys != nil {
			return errUpsertAPIKeys
		}
		deleteResult := tx.Delete(&ConfigRecord{}, "key = ?", configAPIKeysRootKey)
		if deleteResult.Error != nil {
			return deleteResult.Error
		}
		if !stats.Changed() && deleteResult.RowsAffected == 0 {
			return nil
		}
		return appendEvent(tx, "config", "upsert", configAPIKeysRootKey, time.Now().UTC().UnixNano())
	})
	return stats, errTransaction
}

// replaceAPIKeysTxWithStats replaces the active API keys in the api_key table using soft deletes.
func replaceAPIKeysTxWithStats(ctx context.Context, tx *gorm.DB, keys []string) (APIKeyUpsertStats, error) {
	// Normalize source data before building the derived payload.
	if tx == nil {
		return APIKeyUpsertStats{}, fmt.Errorf("database connection is nil")
	}
	if errLock := lockAPIKeyMutationTransaction(tx); errLock != nil {
		return APIKeyUpsertStats{}, errLock
	}
	keys = normalizeAPIKeys(keys)

	var existing []APIKeyRecord
	if errFind := tx.WithContext(contextOrBackground(ctx)).Unscoped().Order("id").Find(&existing).Error; errFind != nil {
		return APIKeyUpsertStats{}, errFind
	}

	stats := APIKeyUpsertStats{}
	existingByKey := make(map[string]*APIKeyRecord, len(existing))
	for i := range existing {
		record := &existing[i]
		key := strings.TrimSpace(record.APIKey)
		if key == "" {
			continue
		}
		existingByKey[key] = record
	}

	keep := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		keep[key] = struct{}{}
		if record := existingByKey[key]; record != nil {
			if record.IsPrivate() && record.DeletedAt.Valid {
				return APIKeyUpsertStats{}, ErrPrivateCredential
			}
			if record.DeletedAt.Valid {
				if errRestore := tx.WithContext(contextOrBackground(ctx)).Unscoped().
					Model(&APIKeyRecord{}).
					Where("id = ?", record.ID).
					Updates(map[string]any{"deleted_at": nil}).Error; errRestore != nil {
					return APIKeyUpsertStats{}, errRestore
				}
				stats.Restored++
			} else {
				stats.Unchanged++
			}
			continue
		}
		if errCreate := insertAPIKey(tx.WithContext(contextOrBackground(ctx)), &APIKeyRecord{APIKey: key, Channels: emptyAPIKeyChannelsJSON(), ModelGroups: emptyAPIKeyModelGroupsJSON()}); errCreate != nil {
			return APIKeyUpsertStats{}, errCreate
		}
		stats.Created++
	}

	for _, record := range existing {
		key := strings.TrimSpace(record.APIKey)
		if key == "" {
			continue
		}
		if _, ok := keep[key]; ok || record.IsPrivate() {
			continue
		}
		if record.DeletedAt.Valid {
			continue
		}
		if errDelete := tx.WithContext(contextOrBackground(ctx)).Delete(&APIKeyRecord{}, "id = ?", record.ID).Error; errDelete != nil {
			return APIKeyUpsertStats{}, errDelete
		}
		stats.Removed++
	}
	return stats, nil
}

// upsertAPIKeysTxWithStats inserts or restores API keys without deleting missing keys.
func upsertAPIKeysTxWithStats(ctx context.Context, tx *gorm.DB, keys []string) (APIKeyUpsertStats, error) {
	// Normalize source data before building the derived payload.
	if tx == nil {
		return APIKeyUpsertStats{}, fmt.Errorf("database connection is nil")
	}
	if errLock := lockAPIKeyMutationTransaction(tx); errLock != nil {
		return APIKeyUpsertStats{}, errLock
	}
	keys = normalizeAPIKeys(keys)
	stats := APIKeyUpsertStats{}
	for _, key := range keys {
		record := APIKeyRecord{}
		errFirst := tx.WithContext(contextOrBackground(ctx)).Unscoped().Where("api_key = ?", key).First(&record).Error
		switch {
		case errors.Is(errFirst, gorm.ErrRecordNotFound):
			if errCreate := insertAPIKey(tx.WithContext(contextOrBackground(ctx)), &APIKeyRecord{APIKey: key, Channels: emptyAPIKeyChannelsJSON(), ModelGroups: emptyAPIKeyModelGroupsJSON()}); errCreate != nil {
				return APIKeyUpsertStats{}, errCreate
			}
			stats.Created++
		case errFirst != nil:
			return APIKeyUpsertStats{}, errFirst
		case record.IsPrivate() && record.DeletedAt.Valid:
			return APIKeyUpsertStats{}, ErrPrivateCredential
		case record.DeletedAt.Valid:
			if errRestore := tx.WithContext(contextOrBackground(ctx)).Unscoped().
				Model(&APIKeyRecord{}).
				Where("id = ?", record.ID).
				Updates(map[string]any{"deleted_at": nil}).Error; errRestore != nil {
				return APIKeyUpsertStats{}, errRestore
			}
			stats.Restored++
		default:
			stats.Unchanged++
		}
	}
	return stats, nil
}

// UpsertConfigValue inserts or updates a config value.
func (r *Repository) UpsertConfigValue(ctx context.Context, key string, value any) error {
	_, errUpsertConfigValue := r.UpsertConfigValueWithResult(ctx, key, value)
	return errUpsertConfigValue
}

// UpsertConfigValueWithResult inserts or updates a config value and reports the mutation result.
func (r *Repository) UpsertConfigValueWithResult(ctx context.Context, key string, value any) (UpsertResult, error) {
	// Normalize source data before building the derived payload.
	db, errDB := r.database()
	if errDB != nil {
		return "", errDB
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", fmt.Errorf("config key is required")
	}

	if key == configAPIKeysRootKey {
		ctx = contextOrBackground(ctx)
		apiKeys := normalizeAPIKeysFromAny(value)
		result := UpsertResultUnchanged
		errTransaction := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			stats, errReplace := replaceAPIKeysTxWithStats(ctx, tx, apiKeys)
			if errReplace != nil {
				return errReplace
			}
			deleteResult := tx.Delete(&ConfigRecord{}, "key = ?", configAPIKeysRootKey)
			if deleteResult.Error != nil {
				return deleteResult.Error
			}
			if !stats.Changed() && deleteResult.RowsAffected == 0 {
				result = UpsertResultUnchanged
				return nil
			}
			result = apiKeyStatsResult(stats)
			if result == UpsertResultUnchanged {
				result = UpsertResultUpdated
			}
			return appendEvent(tx, "config", "upsert", configAPIKeysRootKey, time.Now().UTC().UnixNano())
		})
		return result, errTransaction
	}

	rawJSON, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return "", errMarshal
	}

	ctx = contextOrBackground(ctx)
	result := UpsertResultUnchanged
	errTransaction := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Snapshot mutations take this lock before reading config. Legacy edits
		// must join that order before reading the shared OAuth provider scope.
		if errLock := lockAPIKeyMutationTransaction(tx); errLock != nil {
			return errLock
		}
		// Every SQLite config upsert needs a write lock before its first read,
		// including non-OAuth roots, to avoid upgrading a stale WAL snapshot.
		if tx.Dialector != nil && tx.Dialector.Name() == "sqlite" {
			if _, errGate := lockConcurrencyActivationGate(tx); errGate != nil {
				return errGate
			}
		}
		if appconfig.IsOAuthProviderRoot(key) {
			var scoped ConfigRecord
			errScope := tx.Where("key = ?", "oauth").First(&scoped).Error
			if errScope != nil && !errors.Is(errScope, gorm.ErrRecordNotFound) {
				return errScope
			}
			if errScope == nil {
				var oauth any
				if errDecode := json.Unmarshal(scoped.Value, &oauth); errDecode != nil {
					return errDecode
				}
				next, changed, errUpdate := appconfig.UpdateOAuthScope(oauth, key, value)
				if errUpdate != nil {
					return errUpdate
				}
				if changed {
					if errSave := NewRepository(tx).UpsertConfigValue(ctx, "oauth", next); errSave != nil {
						return errSave
					}
				}
			}
		}
		_, checkCapacity, errCapacity := beginPublicProxyEdit(ctx, tx, key == "requests" || key == "proxy-url")
		if errCapacity != nil {
			return errCapacity
		}
		record := ConfigRecord{}
		errFirst := tx.Where("key = ?", key).First(&record).Error
		switch {
		case errors.Is(errFirst, gorm.ErrRecordNotFound):
			record = ConfigRecord{Key: key, Value: JSONB(rawJSON), Version: 1}
			if errCreate := tx.Create(&record).Error; errCreate != nil {
				return errCreate
			}
			result = UpsertResultCreated
		case errFirst != nil:
			return errFirst
		default:
			sameJSON, errJSONEqual := semanticJSONEqual([]byte(record.Value), rawJSON)
			if errJSONEqual != nil {
				return errJSONEqual
			}
			if sameJSON {
				result = UpsertResultUnchanged
				return nil
			}
			record.Value = JSONB(rawJSON)
			record.Version++
			if errSave := tx.Save(&record).Error; errSave != nil {
				return errSave
			}
			result = UpsertResultUpdated
		}
		if errCheck := checkCapacity(); errCheck != nil {
			return errCheck
		}
		return appendEvent(tx, "config", "upsert", key, record.Version)
	})
	return result, errTransaction
}

// apiKeyStatsResult maps API key mutation stats to an upsert result.
func apiKeyStatsResult(stats APIKeyUpsertStats) UpsertResult {
	switch {
	case stats.Created != 0:
		return UpsertResultCreated
	case stats.Restored != 0:
		return UpsertResultRestored
	case stats.Updated != 0:
		return UpsertResultUpdated
	case stats.Removed != 0:
		return UpsertResultUpdated
	default:
		return UpsertResultUnchanged
	}
}

// semanticJSONEqual compares JSON values after decoding so storage formatting is ignored.
func semanticJSONEqual(left []byte, right []byte) (bool, error) {
	if bytes.Equal(left, right) {
		return true, nil
	}
	var leftValue any
	if errUnmarshalLeft := json.Unmarshal(left, &leftValue); errUnmarshalLeft != nil {
		return false, fmt.Errorf("unmarshal left json: %w", errUnmarshalLeft)
	}
	var rightValue any
	if errUnmarshalRight := json.Unmarshal(right, &rightValue); errUnmarshalRight != nil {
		return false, fmt.Errorf("unmarshal right json: %w", errUnmarshalRight)
	}
	return reflect.DeepEqual(leftValue, rightValue), nil
}

// ReplaceConfigSnapshot handles a replace config snapshot.
func (r *Repository) ReplaceConfigSnapshot(ctx context.Context, values map[string]any) error {
	nodeHeartbeatTimeout, errTimeout := r.lifecycleConfigNodeHeartbeatTimeout(ctx)
	if errTimeout != nil {
		return errTimeout
	}
	return r.ReplaceConfigSnapshotWithLifecycleConfig(ctx, nodeHeartbeatTimeout, values)
}

// ReplaceConfigSnapshotWithLifecycleConfig replaces a snapshot after applying its lifecycle configuration.
func (r *Repository) ReplaceConfigSnapshotWithLifecycleConfig(ctx context.Context, nodeHeartbeatTimeout time.Duration, values map[string]any) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	ctx = contextOrBackground(ctx)
	return withConcurrencyTransaction(ctx, db, func(tx *gorm.DB) error {
		// Preserve the global lock order: API keys, activation gate, credentials, events.
		if errLock := lockAPIKeyMutationTransaction(tx); errLock != nil {
			return errLock
		}
		gate, errGate := lockConcurrencyActivationGate(tx)
		if errGate != nil {
			return errGate
		}
		return r.replaceConfigSnapshotWithLockedActivationGateTx(ctx, tx, nodeHeartbeatTimeout, gate, values)
	})
}

func (r *Repository) replaceConfigSnapshotWithLockedActivationGateTx(ctx context.Context, tx *gorm.DB, nodeHeartbeatTimeout time.Duration, gate *ConcurrencyActivationGateRecord, values map[string]any) error {
	submitted := values
	values, errNormalize := appconfig.NormalizeConfigRoot(values)
	if errNormalize != nil {
		return errNormalize
	}
	lifecycleValue, lifecycleProvided := values["credential-concurrency"]
	var nextLifecycle appconfig.CredentialConcurrencyConfig
	if lifecycleProvided {
		var errConfig error
		nextLifecycle, errConfig = credentialConcurrencyConfigFromValue(lifecycleValue)
		if errConfig != nil {
			return errConfig
		}
	}

	if lifecycleProvided {
		if _, _, errUpdate := updateLifecycleConfigTx(ctx, tx, nodeHeartbeatTimeout, nextLifecycle); errUpdate != nil {
			return errUpdate
		}
	} else if _, errEnsure := ensureLifecycleConfigTx(tx, nodeHeartbeatTimeout); errEnsure != nil {
		return errEnsure
	}
	batchCtx, checkCapacity, errCapacity := beginPublicProxyEdit(ctx, tx, true)
	if errCapacity != nil {
		return errCapacity
	}
	if errReconcile := r.reconcileConfigSnapshotProviderAuthsTx(batchCtx, tx, values, submitted); errReconcile != nil {
		return mapCredentialConcurrencyOrphan(errReconcile)
	}
	if errImportPolicies := r.importCredentialConcurrencyPoliciesWithLockedActivationGateTx(ctx, tx, gate, values); errImportPolicies != nil {
		return errImportPolicies
	}
	apiKeys, clean, errPrepare := prepareConfigSnapshotReplace(values)
	if errPrepare != nil {
		return errPrepare
	}
	if errReplace := replaceConfigSnapshotTx(ctx, tx, apiKeys, clean); errReplace != nil {
		return errReplace
	}
	return checkCapacity()
}

func prepareConfigSnapshotReplace(values map[string]any) ([]string, map[string]json.RawMessage, error) {
	if _, errSecret := normalizeConfigRootSecrets(values); errSecret != nil {
		return nil, nil, errSecret
	}
	apiKeys := normalizeAPIKeysFromAny(values[configAPIKeysRootKey])
	clean := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if key == configAPIKeysRootKey || key == "credential-concurrency" || key == credentialConcurrencyPoliciesRootKey {
			continue
		}
		rawJSON, errMarshal := json.Marshal(value)
		if errMarshal != nil {
			return nil, nil, errMarshal
		}
		clean[key] = rawJSON
	}
	return apiKeys, clean, nil
}

func replaceConfigSnapshotTx(ctx context.Context, tx *gorm.DB, apiKeys []string, clean map[string]json.RawMessage) error {
	if tx == nil {
		return fmt.Errorf("database connection is nil")
	}
	if errReplaceAPIKeys := replaceAPIKeysTx(ctx, tx, apiKeys); errReplaceAPIKeys != nil {
		return errReplaceAPIKeys
	}

	var existing []ConfigRecord
	if errFind := tx.Find(&existing).Error; errFind != nil {
		return errFind
	}

	seen := make(map[string]struct{}, len(clean))
	eventVersion := int64(0)
	for key, rawJSON := range clean {
		seen[key] = struct{}{}
		record := ConfigRecord{}
		errFirst := tx.Where("key = ?", key).First(&record).Error
		switch {
		case errors.Is(errFirst, gorm.ErrRecordNotFound):
			record = ConfigRecord{Key: key, Value: JSONB(rawJSON), Version: 1}
			if errCreate := tx.Create(&record).Error; errCreate != nil {
				return errCreate
			}
		case errFirst != nil:
			return errFirst
		default:
			record.Value = JSONB(rawJSON)
			record.Version++
			if errSave := tx.Save(&record).Error; errSave != nil {
				return errSave
			}
		}
		if record.Version > eventVersion {
			eventVersion = record.Version
		}
	}

	for _, record := range existing {
		if _, ok := seen[record.Key]; ok {
			continue
		}
		nextVersion := record.Version + 1
		if errDelete := tx.Delete(&ConfigRecord{}, "key = ?", record.Key).Error; errDelete != nil {
			return errDelete
		}
		if nextVersion > eventVersion {
			eventVersion = nextVersion
		}
	}
	if eventVersion == 0 {
		eventVersion = 1
	}
	return appendEvent(tx, "config", "replace", "config", eventVersion)
}

// LoadConfigSnapshot loads a config snapshot.
func (r *Repository) LoadConfigSnapshot(ctx context.Context) (map[string]json.RawMessage, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}

	var records []ConfigRecord
	if errFind := db.WithContext(contextOrBackground(ctx)).Find(&records).Error; errFind != nil {
		return nil, errFind
	}

	var apiKeyRecords []APIKeyRecord
	if errFind := db.WithContext(contextOrBackground(ctx)).Where("auth_id IS NULL AND NOT private_pool").Order("id").Find(&apiKeyRecords).Error; errFind != nil {
		return nil, errFind
	}
	keys := make([]string, 0, len(apiKeyRecords))
	for _, record := range apiKeyRecords {
		keys = append(keys, record.APIKey)
	}
	return configSnapshotFromRecords(records, keys)
}

func configSnapshotFromRecords(records []ConfigRecord, keys []string) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(records)+1)
	for _, record := range records {
		if strings.TrimSpace(record.Key) == configAPIKeysRootKey {
			continue
		}
		out[record.Key] = json.RawMessage(record.Value)
	}

	if keys = normalizeAPIKeys(keys); len(keys) > 0 {
		rawJSON, errMarshal := json.Marshal(keys)
		if errMarshal != nil {
			return nil, errMarshal
		}
		out[configAPIKeysRootKey] = rawJSON
	}
	return out, nil
}

// AppendEvent appends an event.
func (r *Repository) AppendEvent(ctx context.Context, scope, op, entity string, version int64) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	return db.WithContext(contextOrBackground(ctx)).Transaction(func(tx *gorm.DB) error {
		return appendEvent(tx, scope, op, entity, version)
	})
}

// MaxEventID handles a max event id.
func (r *Repository) MaxEventID(ctx context.Context) (int64, error) {
	db, errDB := r.database()
	if errDB != nil {
		return 0, errDB
	}
	var maxID int64
	if errScan := db.WithContext(contextOrBackground(ctx)).Model(&ClusterEventRecord{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID).Error; errScan != nil {
		return 0, errScan
	}
	return maxID, nil
}

// database handles a database.
func (r *Repository) database() (*gorm.DB, error) {
	if r == nil {
		return nil, fmt.Errorf("cluster repository is nil")
	}
	if r.db == nil {
		return nil, fmt.Errorf("cluster repository database is nil")
	}
	return r.db, nil
}

// appendEvent appends an event.
func appendEvent(db *gorm.DB, scope, op, entity string, version int64) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	if errLock := lockClusterEventTransaction(db); errLock != nil {
		return errLock
	}
	event := ClusterEventRecord{
		Scope:      scope,
		Op:         op,
		EntityUUID: entity,
		Version:    version,
		CreatedAt:  time.Now().UTC(),
	}
	return db.Create(&event).Error
}

func lockClusterEventTransaction(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	if db.Dialector == nil || db.Dialector.Name() != "postgres" {
		return nil
	}
	// Keep event ID allocation serialized until commit so watchers cannot skip a later-committing lower ID.
	return db.Exec("SELECT pg_advisory_xact_lock(?)", clusterEventAdvisoryLockKey).Error
}

// contextOrBackground handles a context or background.
func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// timePtrOrNil handles a time ptr or nil.
func timePtrOrNil(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	utcValue := value.UTC()
	return &utcValue
}

func authNextRetryAfterTime(auth *coreauth.Auth) *time.Time {
	if auth == nil {
		return nil
	}
	var earliest time.Time
	remember := func(value time.Time) {
		if value.IsZero() {
			return
		}
		value = value.UTC()
		if earliest.IsZero() || value.Before(earliest) {
			earliest = value
		}
	}
	remember(auth.NextRetryAfter)
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		remember(state.NextRetryAfter)
	}
	return timePtrOrNil(earliest)
}

// hashValue reports whether h value is present.
func hashValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
