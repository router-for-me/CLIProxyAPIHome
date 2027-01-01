package cluster

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrCredentialUUIDMappingRequired = errors.New("credential uuid mapping required")
	ErrCredentialValidation          = errors.New("credential validation failed")
	ErrCredentialIdentityConflict    = errors.New("credential identity conflict")
)

// CredentialReferenceChecker reports whether another store still references a credential.
type CredentialReferenceChecker interface {
	HasCredentialReferences(context.Context, *gorm.DB, string) (bool, error)
}

// ListAuthsUnscoped lists active and soft-deleted credentials for identity checks.
func (r *Repository) ListAuthsUnscoped(ctx context.Context, tx *gorm.DB) ([]*coreauth.Auth, error) {
	db := tx
	if db == nil {
		var errDB error
		db, errDB = r.database()
		if errDB != nil {
			return nil, errDB
		}
	}

	var records []AuthRecord
	if errFind := db.WithContext(contextOrBackground(ctx)).Unscoped().Order("id").Find(&records).Error; errFind != nil {
		return nil, errFind
	}
	auths := make([]*coreauth.Auth, 0, len(records))
	for i := range records {
		auth, errAuth := RecordToAuth(&records[i])
		if errAuth != nil {
			return nil, errAuth
		}
		auth.ID = records[i].UUID
		auth.Index = records[i].UUID
		auths = append(auths, auth)
	}
	return auths, nil
}

// configuredEndpointSource excludes the resolved SDK default from the identity
// of an implicit endpoint. An explicit URL stays distinct even when it happened
// to equal a previous default and both keys shared the same source hash.
func configuredEndpointSource(auth *coreauth.Auth) string {
	if auth == nil || auth.Attributes["compat_name"] != "" || sdkconfig.DefaultCredentialBaseURL(auth.Provider) == "" ||
		!strings.HasPrefix(auth.Attributes["source"], "config:") || strings.TrimSpace(auth.Attributes["api_key"]) == "" {
		return ""
	}
	base := strings.TrimSpace(auth.Attributes["base_url"])
	if config.CredentialUsesDefaultBaseURL(auth.Metadata) {
		base = ""
	} else if base == "" {
		return ""
	}
	source, _ := synthesizer.NewStableIDGenerator().Next("configured-endpoint", auth.Attributes["api_key"], base)
	return source
}

// ReuseGeneratedProviderCredentialIDs maps generated IDs back to existing provider credentials.
// Match the configured endpoint before falling back to historical source hashes.
func ReuseGeneratedProviderCredentialIDs(existing, next []*coreauth.Auth) {
	existingBySource := make(map[string][]*coreauth.Auth, len(existing))
	for _, auth := range existing {
		if auth == nil || auth.Attributes == nil || strings.TrimSpace(auth.ID) == "" {
			continue
		}
		source := strings.TrimSpace(auth.Attributes["source"])
		if source == "" {
			continue
		}
		key := auth.Provider + "\x00" + source
		existingBySource[key] = append(existingBySource[key], auth)
		if endpoint := configuredEndpointSource(auth); endpoint != "" {
			alias := auth.Provider + "\x00" + endpoint
			existingBySource[alias] = append(existingBySource[alias], auth)
			existingBySource[alias+"\x00"+source] = append(existingBySource[alias+"\x00"+source], auth)
		}
		if legacySource := synthesizer.LegacyGeminiConfigSource(auth); legacySource == source {
			currentSource := synthesizer.GeminiConfigSource(auth)
			if currentSource != "" && currentSource != source {
				currentKey := auth.Provider + "\x00" + currentSource
				existingBySource[currentKey] = append(existingBySource[currentKey], auth)
			}
		}
	}

	claimed := make(map[string]struct{}, len(next))
	reused := make(map[*coreauth.Auth]struct{}, len(next))
	for _, auth := range next {
		if auth == nil || auth.Attributes == nil || auth.Attributes["provider_credential_id_generated"] == "true" {
			continue
		}
		if id := strings.TrimSpace(auth.ID); id != "" {
			claimed[id] = struct{}{}
		}
	}
	claim := func(auth *coreauth.Auth, source string) {
		if auth == nil || auth.Attributes == nil || source == "" || auth.Attributes["provider_credential_id_generated"] != "true" {
			return
		}
		if _, done := reused[auth]; done {
			return
		}
		for _, previous := range existingBySource[auth.Provider+"\x00"+source] {
			if previous == nil {
				continue
			}
			if _, used := claimed[previous.ID]; used {
				continue
			}
			auth.ID = previous.ID
			auth.Index = previous.ID
			auth.Attributes["cluster_uuid"] = previous.ID
			delete(auth.Attributes, "provider_credential_id_generated")
			claimed[previous.ID] = struct{}{}
			reused[auth] = struct{}{}
			return
		}
	}

	// First preserve exact matches, including collision suffixes. Only then
	// reuse an endpoint whose effective URL or collision suffix has changed.
	for _, auth := range next {
		if endpoint := configuredEndpointSource(auth); endpoint != "" {
			claim(auth, endpoint+"\x00"+strings.TrimSpace(auth.Attributes["source"]))
		}
	}
	for _, auth := range next {
		claim(auth, configuredEndpointSource(auth))
	}
	for _, auth := range next {
		if auth != nil && auth.Attributes != nil {
			claim(auth, strings.TrimSpace(auth.Attributes["source"]))
		}
	}
	for _, auth := range next {
		claim(auth, synthesizer.LegacyGeminiConfigSource(auth))
	}
}

// ReconcileProviderAuths atomically updates one provider config credential set.
func (r *Repository) ReconcileProviderAuths(ctx context.Context, key string, next []*coreauth.Auth, checker CredentialReferenceChecker) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	ctx = contextOrBackground(ctx)
	if checker == nil {
		checker = ConcurrencyCredentialReferenceChecker{}
	}
	return withConcurrencyTransaction(ctx, db, func(tx *gorm.DB) error {
		batchCtx, checkCapacity, errCapacity := beginPublicProxyEdit(ctx, tx, true)
		if errCapacity != nil {
			return errCapacity
		}
		if _, errGate := lockConcurrencyActivationGate(tx); errGate != nil {
			return errGate
		}
		if errReconcile := r.reconcileProviderAuthsWithLockedActivationGateTx(batchCtx, tx, key, next, checker); errReconcile != nil {
			return mapCredentialConcurrencyOrphan(errReconcile)
		}
		return checkCapacity()
	})
}

func (r *Repository) reconcileProviderAuthsWithLockedActivationGateTx(ctx context.Context, tx *gorm.DB, key string, next []*coreauth.Auth, checker CredentialReferenceChecker) error {
	if tx == nil {
		return fmt.Errorf("database connection is nil")
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("%w: provider config key is required", ErrCredentialValidation)
	}
	existing, errList := r.ListAuthsUnscoped(ctx, tx)
	if errList != nil {
		return errList
	}
	existingByID := make(map[string]*coreauth.Auth, len(existing))
	for _, auth := range existing {
		if auth != nil {
			existingByID[auth.ID] = auth
		}
	}

	nextIDs := make(map[string]struct{}, len(next))
	for _, auth := range next {
		if auth == nil || auth.ID == "" || auth.ID != auth.Index {
			return fmt.Errorf("%w: provider credential id is required and must match index", ErrCredentialValidation)
		}
		parsed, errUUID := uuid.Parse(auth.ID)
		if errUUID != nil || parsed.String() != auth.ID {
			return fmt.Errorf("%w: provider credential id must be a canonical UUID", ErrCredentialValidation)
		}
		if CredentialConfigKey(auth) != key {
			return fmt.Errorf("%w: credential does not belong to provider config key %s", ErrCredentialValidation, key)
		}
		if _, duplicate := nextIDs[auth.ID]; duplicate {
			return fmt.Errorf("%w: duplicate provider credential id: %s", ErrCredentialIdentityConflict, auth.ID)
		}
		if previous := existingByID[auth.ID]; previous != nil && (CredentialConfigKey(previous) != key || previous.Provider != auth.Provider) {
			return fmt.Errorf("%w: provider credential id belongs to another auth: %s", ErrCredentialIdentityConflict, auth.ID)
		}
		nextIDs[auth.ID] = struct{}{}
	}

	providerIDs := make([]string, 0, len(existing))
	for _, auth := range existing {
		if CredentialConfigKey(auth) == key {
			providerIDs = append(providerIDs, auth.ID)
		}
	}
	activeByID, errLock := lockProviderAuthsForReconciliationTx(ctx, tx, providerIDs)
	if errLock != nil {
		return errLock
	}

	for _, auth := range existing {
		if CredentialConfigKey(auth) != key {
			continue
		}
		if _, active := activeByID[auth.ID]; !active {
			continue
		}
		if _, kept := nextIDs[auth.ID]; kept {
			continue
		}
		if checker != nil {
			referenced, errReferences := checker.HasCredentialReferences(ctx, tx, auth.ID)
			if errReferences != nil {
				return errReferences
			}
			if referenced {
				return fmt.Errorf("%w: %s", ErrCredentialUUIDMappingRequired, auth.ID)
			}
		}
		if errRetire := retireProviderAuthTx(ctx, tx, auth.ID); errRetire != nil {
			return errRetire
		}
	}

	txRepo := NewRepository(tx)
	for _, auth := range next {
		if auth == nil {
			continue
		}
		delete(auth.Attributes, "provider_credential_id_generated")
		if _, errUpsert := txRepo.UpsertAuthPreservingDisabled(ctx, auth, "upsert"); errUpsert != nil {
			return errUpsert
		}
	}
	return nil
}

func (r *Repository) lockAllProviderAuthsForReconciliationTx(ctx context.Context, tx *gorm.DB) error {
	existing, errList := r.ListAuthsUnscoped(ctx, tx)
	if errList != nil {
		return errList
	}
	credentialIDs := make([]string, 0, len(existing))
	for _, auth := range existing {
		if CredentialConfigKey(auth) != "" {
			credentialIDs = append(credentialIDs, auth.ID)
		}
	}
	_, errLock := lockProviderAuthsForReconciliationTx(ctx, tx, credentialIDs)
	return errLock
}

func lockProviderAuthsForReconciliationTx(ctx context.Context, tx *gorm.DB, credentialIDs []string) (map[string]struct{}, error) {
	activeByID := make(map[string]struct{}, len(credentialIDs))
	if len(credentialIDs) == 0 {
		return activeByID, nil
	}
	sort.Strings(credentialIDs)
	locked := make([]AuthRecord, 0, len(credentialIDs))
	if errFind := tx.WithContext(contextOrBackground(ctx)).Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).Where("uuid IN ?", credentialIDs).Order("uuid ASC").Find(&locked).Error; errFind != nil {
		return nil, errFind
	}
	for _, record := range locked {
		if !record.DeletedAt.Valid {
			activeByID[record.UUID] = struct{}{}
		}
	}
	return activeByID, nil
}

// RetireProviderAuth soft-deletes a provider credential without removing related state.
func (r *Repository) RetireProviderAuth(ctx context.Context, credentialID string) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	ctx = contextOrBackground(ctx)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return retireProviderAuthTx(ctx, tx, credentialID)
	})
}

func retireProviderAuthTx(ctx context.Context, tx *gorm.DB, credentialID string) error {
	record := AuthRecord{}
	if errFirst := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("uuid = ?", credentialID).First(&record).Error; errFirst != nil {
		return errFirst
	}
	record.Version++
	if errUpdate := tx.Model(&record).Update("version", record.Version).Error; errUpdate != nil {
		return errUpdate
	}
	if errDelete := tx.Delete(&record).Error; errDelete != nil {
		return errDelete
	}
	return appendEvent(tx, "auth", "delete", record.UUID, record.Version)
}

func mapCredentialConcurrencyOrphan(err error) error {
	if errors.Is(err, ErrCredentialUUIDMappingRequired) {
		return fmt.Errorf("%w: %w", ErrCredentialConcurrencyOrphan, err)
	}
	return err
}
