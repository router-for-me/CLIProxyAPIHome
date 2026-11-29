package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SessionAffinityRecord stores bindings and internal per-session counters.
// Counter rows have a namespaced key and empty credential, revision, session and
// provider fields. Their lease covers all bindings in the session. Revisions
// fence binding changes; selection sequences order accepted selections.
type SessionAffinityRecord struct {
	Key               string    `gorm:"column:key;type:varchar(64);primaryKey"`
	CredentialID      string    `gorm:"column:credential_id;not null"`
	Revision          string    `gorm:"column:revision;type:varchar(36);not null"`
	ExpiresAt         time.Time `gorm:"column:expires_at;not null;index:idx_session_affinity_expires;index:idx_session_affinity_counter_expires,where:credential_id = '';index:idx_session_affinity_binding_expires,where:credential_id <> ''"`
	SessionKey        string    `gorm:"column:session_key;type:varchar(64);not null;default:'';index:idx_session_affinity_latest,priority:1,where:credential_id <> ''"`
	Provider          string    `gorm:"column:provider;not null;default:'';index:idx_session_affinity_latest,priority:2"`
	SelectionSequence int64     `gorm:"column:selection_sequence;not null;default:0;index:idx_session_affinity_latest,priority:3,sort:desc"`
}

// sessionAffinitySequenceKey keeps internal counters separate from 64-character
// binding keys while retaining a full digest within the existing varchar(64).
func sessionAffinitySequenceKey(sessionKey string) string {
	digest := sha256.Sum256([]byte(sessionKey))
	return "seq:" + base64.RawURLEncoding.EncodeToString(digest[:])
}

func (SessionAffinityRecord) TableName() string {
	return "session_affinity"
}

// SessionAffinityStore exposes the authoritative store without caching bindings
// in the adapter. Every Home must observe conditional rebindings immediately.
func (a *RuntimeAdapter) SessionAffinityStore() coreauth.SessionAffinityStore {
	return a.repo
}

func (r *Repository) LoadSessionBinding(ctx context.Context, key string) (coreauth.SessionBinding, error) {
	db, errDB := r.database()
	if errDB != nil {
		return coreauth.SessionBinding{}, errDB
	}
	var record SessionAffinityRecord
	errFind := db.WithContext(contextOrBackground(ctx)).Where("key = ? AND credential_id <> ''", key).Take(&record).Error
	if errors.Is(errFind, gorm.ErrRecordNotFound) {
		return coreauth.SessionBinding{}, nil
	}
	if errFind != nil {
		return coreauth.SessionBinding{}, errFind
	}
	return coreauth.SessionBinding{AuthID: record.CredentialID, Revision: record.Revision, ExpiresAt: record.ExpiresAt}, nil
}

func (r *Repository) LoadLatestSessionBinding(ctx context.Context, sessionKey string, providers []string) (coreauth.SessionBinding, error) {
	if sessionKey == "" || len(providers) == 0 {
		return coreauth.SessionBinding{}, nil
	}
	db, errDB := r.database()
	if errDB != nil {
		return coreauth.SessionBinding{}, errDB
	}
	// Keep the database clock in the query rather than adding a network round trip.
	// SQLite datetime values may have offsets, so compare normalized instants.
	livePredicate := "julianday(expires_at) > julianday('now')"
	if db.Dialector.Name() == "postgres" {
		livePredicate = "expires_at > (SELECT clock_timestamp())"
	}
	var record SessionAffinityRecord
	errFind := db.WithContext(contextOrBackground(ctx)).
		Where("session_key = ? AND provider IN ? AND selection_sequence > 0 AND credential_id <> ''", sessionKey, providers).
		Where(livePredicate).
		Order("selection_sequence DESC").Take(&record).Error
	if errors.Is(errFind, gorm.ErrRecordNotFound) {
		return coreauth.SessionBinding{}, nil
	}
	if errFind != nil {
		return coreauth.SessionBinding{}, errFind
	}
	return coreauth.SessionBinding{AuthID: record.CredentialID, Revision: record.Revision, ExpiresAt: record.ExpiresAt}, nil
}

var errSessionAffinityTxRollback = errors.New("rollback session affinity conflict")

func normalizedSessionAliasKeys(commit coreauth.SessionAffinityCommit) ([]string, error) {
	if len(commit.AliasSessionKeys) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(commit.AliasSessionKeys))
	aliases := make([]string, 0, len(commit.AliasSessionKeys))
	for _, aliasKey := range commit.AliasSessionKeys {
		if aliasKey == "" || aliasKey == commit.SessionKey {
			continue
		}
		if len(aliasKey) != 64 || commit.Provider == "" {
			return nil, fmt.Errorf("invalid session alias metadata")
		}
		if _, exists := seen[aliasKey]; exists {
			continue
		}
		seen[aliasKey] = struct{}{}
		aliases = append(aliases, aliasKey)
	}
	sort.Strings(aliases)
	return aliases, nil
}

func normalizedSessionEnforceTarget(commit coreauth.SessionAffinityCommit) (string, []string, error) {
	if !commit.EnforceSessionAuth {
		return "", nil, nil
	}
	provider, keys := commit.EnforceSessionTarget()
	if provider == "" || len(keys) == 0 {
		return "", nil, nil
	}
	for _, key := range keys {
		if len(key) != 64 {
			return "", nil, fmt.Errorf("invalid session enforce metadata")
		}
	}
	return provider, keys, nil
}

func (r *Repository) CompareAndSwapSessionBinding(ctx context.Context, commit coreauth.SessionAffinityCommit) (bool, error) {
	db, errDB := r.database()
	if errDB != nil {
		return false, errDB
	}
	if db.Dialector.Name() == "postgres" && (commit.SessionKey == "" || commit.ExpectedRevision != "") && !commit.EnforceSessionAuth && len(commit.AliasSessionKeys) == 0 {
		// Only tracked cold bindings, session-guarded commits, or alias writes need
		// a multi-statement transaction.
		return compareAndSwapSessionBindingTx(db.WithContext(contextOrBackground(ctx)), commit)
	}
	var swapped bool
	errTransaction := withConcurrencyTransaction(ctx, db, func(tx *gorm.DB) error {
		var errSwap error
		swapped, errSwap = compareAndSwapSessionBindingTx(tx, commit)
		if errSwap != nil {
			return errSwap
		}
		if !swapped {
			return errSessionAffinityTxRollback
		}
		return nil
	})
	if errors.Is(errTransaction, errSessionAffinityTxRollback) {
		return false, nil
	}
	return swapped && errTransaction == nil, errTransaction
}

// compareAndSwapSessionBindingTx conditionally commits a binding and its selection
// order in the caller's transaction. Rejected admission rolls both changes back.
func compareAndSwapSessionBindingTx(tx *gorm.DB, commit coreauth.SessionAffinityCommit) (bool, error) {
	if len(commit.Key) != 64 || commit.AuthID == "" || commit.TTL <= 0 {
		return false, fmt.Errorf("invalid session affinity commit")
	}
	if (commit.SessionKey != "" || commit.Provider != "") && (len(commit.SessionKey) != 64 || commit.Provider == "") {
		return false, fmt.Errorf("invalid session selection metadata")
	}
	aliasKeys, errAliases := normalizedSessionAliasKeys(commit)
	if errAliases != nil {
		return false, errAliases
	}
	enforceProvider, enforceKeys, errEnforce := normalizedSessionEnforceTarget(commit)
	if errEnforce != nil {
		return false, errEnforce
	}
	if tx.Dialector.Name() == "postgres" {
		return compareAndSwapPostgresSessionBindingTx(tx, commit, aliasKeys, enforceProvider, enforceKeys)
	}
	now, errNow := DatabaseNow(tx.Statement.Context, tx)
	if errNow != nil {
		return false, errNow
	}
	if commit.EnforceSessionAuth && enforceProvider != "" && len(enforceKeys) > 0 {
		for _, enforceKey := range enforceKeys {
			var latest SessionAffinityRecord
			errLatest := tx.Where("session_key = ? AND provider = ? AND selection_sequence > 0 AND credential_id <> ''", enforceKey, enforceProvider).
				Where("julianday(expires_at) > julianday('now')").
				Order("selection_sequence DESC").Take(&latest).Error
			if errLatest != nil && !errors.Is(errLatest, gorm.ErrRecordNotFound) {
				return false, errLatest
			}
			if latest.CredentialID != "" && latest.CredentialID != commit.AuthID && latest.CredentialID != commit.ExpectedSessionAuthID {
				return false, nil
			}
		}
	}
	record := SessionAffinityRecord{
		Key: commit.Key, CredentialID: commit.AuthID,
		Revision: uuid.NewString(), ExpiresAt: now.Add(commit.TTL),
	}
	var result *gorm.DB
	if commit.ExpectedRevision == "" {
		result = tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoNothing: true}).Create(&record)
	} else {
		query := tx.Model(&SessionAffinityRecord{}).Where("key = ? AND revision = ?", commit.Key, commit.ExpectedRevision)
		if !commit.ExpiredAt.IsZero() {
			query = query.Where("expires_at = ?", commit.ExpiredAt.UTC())
		}
		updates := map[string]any{
			"credential_id": record.CredentialID,
			// Concurrent renewals of the same credential do not invalidate each
			// other; rebinds, expired claims, and recreations change it.
			"revision":   gorm.Expr("CASE WHEN credential_id = ? AND expires_at > ? THEN revision ELSE ? END", record.CredentialID, now, record.Revision),
			"expires_at": record.ExpiresAt,
		}
		if commit.SessionKey == "" {
			updates["session_key"], updates["provider"], updates["selection_sequence"] = "", "", 0
		}
		// Tracked selections update their index once below, not to zero and back.
		result = query.Updates(updates)
	}
	if result.Error != nil || result.RowsAffected != 1 {
		return false, result.Error
	}
	if commit.SessionKey == "" {
		return true, nil
	}
	// The upsert holds a per-session row lock until admission commits. It gives
	// different models/providers a common order without relying on node clocks.
	sequence := SessionAffinityRecord{Key: sessionAffinitySequenceKey(commit.SessionKey), SelectionSequence: 1, ExpiresAt: record.ExpiresAt}
	errSequence := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "key"}},
		DoUpdates: clause.Assignments(map[string]any{
			"selection_sequence": gorm.Expr("session_affinity.selection_sequence + 1"),
			"expires_at":         gorm.Expr("CASE WHEN session_affinity.expires_at > ? THEN session_affinity.expires_at ELSE ? END", record.ExpiresAt, record.ExpiresAt),
		}),
	}, clause.Returning{}).Create(&sequence).Error
	if errSequence != nil {
		return false, errSequence
	}
	errSelection := tx.Model(&SessionAffinityRecord{}).Where("key = ?", commit.Key).Updates(map[string]any{
		"session_key": commit.SessionKey, "provider": commit.Provider, "selection_sequence": sequence.SelectionSequence,
	}).Error
	if errSelection != nil {
		return false, errSelection
	}
	for _, aliasSessionKey := range aliasKeys {
		aliasSequence := SessionAffinityRecord{Key: sessionAffinitySequenceKey(aliasSessionKey), SelectionSequence: 1, ExpiresAt: record.ExpiresAt}
		errAliasSeq := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "key"}},
			DoUpdates: clause.Assignments(map[string]any{
				"selection_sequence": gorm.Expr("session_affinity.selection_sequence + 1"),
				"expires_at":         gorm.Expr("CASE WHEN session_affinity.expires_at > ? THEN session_affinity.expires_at ELSE ? END", record.ExpiresAt, record.ExpiresAt),
			}),
		}, clause.Returning{}).Create(&aliasSequence).Error
		if errAliasSeq != nil {
			return false, errAliasSeq
		}
		aliasRecord := SessionAffinityRecord{
			Key:               coreauth.SessionAffinityAliasKey(aliasSessionKey, commit.Provider),
			CredentialID:      commit.AuthID,
			Revision:          uuid.NewString(),
			ExpiresAt:         record.ExpiresAt,
			SessionKey:        aliasSessionKey,
			Provider:          commit.Provider,
			SelectionSequence: aliasSequence.SelectionSequence,
		}
		errAlias := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "key"}},
			DoUpdates: clause.Assignments(map[string]any{
				"credential_id":      aliasRecord.CredentialID,
				"revision":           aliasRecord.Revision,
				"expires_at":         aliasRecord.ExpiresAt,
				"session_key":        aliasRecord.SessionKey,
				"provider":           aliasRecord.Provider,
				"selection_sequence": aliasRecord.SelectionSequence,
			}),
		}).Create(&aliasRecord).Error
		if errAlias != nil {
			return false, errAlias
		}
	}
	return true, nil
}

// PurgeExpiredSessionBindings deletes bounded batches of bindings and counters,
// returning the number of deleted bindings, without racing renewals.
func (r *Repository) PurgeExpiredSessionBindings(ctx context.Context, now time.Time, limit int) (int64, error) {
	db, errDB := r.database()
	if errDB != nil {
		return 0, errDB
	}
	if limit <= 0 {
		return 0, nil
	}
	db = db.WithContext(contextOrBackground(ctx))
	// Keep the two deletes separate: a single delete could lock a counter before
	// its binding and deadlock with a dispatch holding locks in the reverse order.
	keys := db.Model(&SessionAffinityRecord{}).Select("key").Where("credential_id <> '' AND expires_at <= ?", now.UTC()).Order("expires_at").Limit(limit)
	result := db.Where("key IN (?) AND credential_id <> '' AND expires_at <= ?", keys, now.UTC()).Delete(&SessionAffinityRecord{})
	if result.Error != nil {
		return result.RowsAffected, result.Error
	}
	sequenceKeys := db.Model(&SessionAffinityRecord{}).Select("key").Where("credential_id = '' AND expires_at <= ?", now.UTC()).Order("expires_at").Limit(limit)
	errPurge := db.Where("key IN (?) AND credential_id = '' AND expires_at <= ?", sequenceKeys, now.UTC()).Delete(&SessionAffinityRecord{}).Error
	return result.RowsAffected, errPurge
}
