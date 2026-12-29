package cluster

import (
	"context"
	"errors"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
	"gorm.io/gorm"
)

// SynthesizeOAuthPayload uses the same SDK parsing and UUID rules for both
// login paths. Only administrator uploads may use a plugin parser.
func SynthesizeOAuthPayload(cfg *config.Config, parser synthesizer.PluginAuthParser, raw []byte, fileUUID, originalFilename string) ([]*coreauth.Auth, error) {
	sctx := &synthesizer.SynthesisContext{
		Config:           cfg,
		Now:              time.Now().UTC(),
		IDGenerator:      synthesizer.NewStableIDGenerator(),
		ClusterMode:      true,
		PluginAuthParser: parser,
		UUIDForAuth:      func(*coreauth.Auth) string { return fileUUID },
	}
	auths, errSynthesize := synthesizer.SynthesizeAuthFile(sctx, fileUUID+".json", raw)
	if errSynthesize != nil {
		return nil, errSynthesize
	}
	ApplyOriginalAuthFileName(auths, originalFilename)
	return auths, nil
}

// UserCredential is an internal read model. Never serialize it as an API response.
type UserCredential struct {
	Auth             *coreauth.Auth          `json:"-"`
	Key              APIKeyRecord            `json:"-"`
	Quota            QuotaCredentialSnapshot `json:"-"`
	AccountID        string                  `json:"-"`
	ServiceAvailable bool
}

func (r *Repository) UserCredentials(ctx context.Context, userID uint, id string) ([]UserCredential, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	if userID == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	db = db.WithContext(contextOrBackground(ctx))
	query := db.Where("user_id = ?", userID)
	if id != "" {
		query = query.Where("uuid = ?", id)
	}
	var records []AuthRecord
	if errRows := query.Order("created_at DESC, uuid").Find(&records).Error; errRows != nil {
		return nil, errRows
	}
	if len(records) == 0 {
		if id != "" {
			return nil, gorm.ErrRecordNotFound
		}
		return []UserCredential{}, nil
	}
	ids := make([]string, len(records))
	for i := range records {
		ids[i] = records[i].UUID
	}
	snapshots, windows, errQuota := loadQuotaData(db, ids, true)
	if errQuota != nil {
		return nil, errQuota
	}
	var keys []APIKeyRecord
	if errKeys := db.Select("id", "auth_id", "api_key").Where("user_id = ? AND auth_id IN ?", userID, ids).Find(&keys).Error; errKeys != nil {
		return nil, errKeys
	}
	keyByID := make(map[string]APIKeyRecord, len(keys))
	for _, key := range keys {
		keyByID[*key.AuthID] = key
	}
	p, errProxy := userProxy(db, userID, ProxyBound, time.Time{})
	if errProxy != nil && !errors.Is(errProxy, ErrProxyUnavailable) {
		return nil, errProxy
	}
	items := make([]UserCredential, 0, len(records))
	now := time.Now().UTC()
	for i := range records {
		a, errAuth := RecordToAuth(&records[i])
		if errAuth != nil {
			return nil, errAuth
		}
		key := keyByID[a.ID]
		quota := quotaCredentialFromAuth(records[i], a, snapshots[a.ID], windows[a.ID], now)
		accountID := privateAccountID(a)
		if a.Provider == "antigravity" {
			// The SDK's pseudonymous binding is only for server-side comparisons.
			accountID = ""
		}
		items = append(items, UserCredential{Auth: a, Key: key, Quota: quota, AccountID: accountID,
			ServiceAvailable: p != nil && p.ProxyURL == a.ProxyURL && key.ID != 0 && !a.Disabled && a.Status != coreauth.StatusDisabled &&
				!coreauth.RefreshBlocksDispatch(a) && !a.Unavailable && !a.Quota.Exceeded})
	}
	return items, nil
}

func (r *Repository) UserCredentialKey(ctx context.Context, userID uint, id string) (*APIKeyRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var key APIKeyRecord
	errRead := db.WithContext(contextOrBackground(ctx)).Select("api_key.id, api_key.api_key").
		Joins("JOIN auth ON auth.uuid = api_key.auth_id AND auth.user_id = api_key.user_id AND auth.deleted_at IS NULL").
		Where("api_key.user_id = ? AND api_key.auth_id = ?", userID, id).Take(&key).Error
	return &key, errRead
}

func (r *Repository) ChangeUserCredential(ctx context.Context, userID uint, id string, disabled *bool) error {
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		var target AuthRecord
		if errGet := tx.Select("uuid").Where("uuid = ? AND user_id = ?", id, userID).Take(&target).Error; errGet != nil {
			return errGet
		}
		repo := NewRepository(tx)
		if disabled == nil {
			return repo.SoftDeleteAuth(ctx, id)
		}
		_, _, _, errChange := repo.MutateAuth(ctx, id, "update", func(a *coreauth.Auth) bool {
			if a.Disabled == *disabled {
				return false
			}
			a.SetCredentialDisabled(*disabled)
			a.UpdatedAt = now
			return true
		})
		return errChange
	})
}

// UserProxyInfo is only returned through authenticated v8 management APIs.
type UserProxyInfo struct {
	UserID          uint       `json:"user_id"`
	Username        string     `json:"username"`
	ProxyID         string     `json:"proxy_id"`
	ProxyName       string     `json:"proxy_name"`
	Status          string     `json:"status"`
	HealthStatus    string     `json:"health_status"`
	Enabled         bool       `json:"enabled"`
	CredentialCount int        `json:"credential_count"`
	ReservedUntil   *time.Time `json:"reserved_until,omitempty"`
}

func (r *Repository) UserProxyInfo(ctx context.Context, userID uint, proxyID string) (map[uint]UserProxyInfo, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	now, errNow := DatabaseNow(ctx, db)
	if errNow != nil {
		return nil, errNow
	}
	db = db.WithContext(contextOrBackground(ctx))
	counts := db.Model(&AuthRecord{}).Select("user_id, COUNT(*) AS total").Where("user_id IS NOT NULL").Group("user_id")
	if userID != 0 {
		counts = counts.Where("user_id = ?", userID)
	}
	query := db.Table(`"user" AS u`).
		Select(`u.id AS user_id, u.username, b.proxy_id, p.name AS proxy_name, b.status, b.reserved_until,
            p.health_status, p.enabled, COALESCE(a.total,0) AS credential_count`).
		Joins("LEFT JOIN user_proxy_binding b ON b.user_id = u.id AND (b.status <> ? OR b.reserved_until > ?)", ProxyReserved, now).
		Joins("LEFT JOIN proxy_pool p ON p.id = b.proxy_id AND p.deleted_at IS NULL").
		Joins("LEFT JOIN (?) a ON a.user_id = u.id", counts).
		Where("u.deleted_at IS NULL")
	if userID != 0 {
		query = query.Where("u.id = ?", userID)
	}
	if proxyID != "" {
		query = query.Where("b.proxy_id = ?", proxyID)
	}
	var rows []UserProxyInfo
	if errRead := query.Scan(&rows).Error; errRead != nil {
		return nil, errRead
	}
	result := make(map[uint]UserProxyInfo, len(rows))
	for _, row := range rows {
		result[row.UserID] = row
	}
	return result, nil
}

func (r *Repository) DedicatedKeyIDs(ctx context.Context) (map[string]uint, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var rows []APIKeyRecord
	if errRead := db.WithContext(contextOrBackground(ctx)).Select("id", "auth_id").Where("auth_id IS NOT NULL").Find(&rows).Error; errRead != nil {
		return nil, errRead
	}
	result := make(map[string]uint, len(rows))
	for _, key := range rows {
		result[*key.AuthID] = key.ID
	}
	return result, nil
}
