package cluster

import (
	"context"
	"slices"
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
	var proxies []ProxyPoolRecord
	if errProxies := db.Where("id IN (?)", db.Model(&AuthRecord{}).Select("proxy_id").Where("uuid IN ?", ids)).Find(&proxies).Error; errProxies != nil {
		return nil, errProxies
	}
	available := make(map[string]string)
	for i := range proxies {
		if proxies[i].Available() {
			available[proxies[i].ID] = proxies[i].ProxyURL
		}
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
			ServiceAvailable: a.ProxyURL != "" && available[records[i].ProxyID] == a.ProxyURL && key.ID != 0 && a.CredentialAvailable(now)})
	}
	return items, nil
}

func (r *Repository) UserPrivatePoolKey(ctx context.Context, userID uint) (*APIKeyRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var key APIKeyRecord
	errRead := db.WithContext(contextOrBackground(ctx)).
		Where("user_id = ? AND private_pool AND auth_id IS NULL", userID).Take(&key).Error
	return &key, errRead
}

func (r *Repository) UserCredentialKey(ctx context.Context, userID uint, id string) (*APIKeyRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var key APIKeyRecord
	errRead := db.WithContext(contextOrBackground(ctx)).Select("api_key.id, api_key.api_key, api_key.auth_id").
		Joins("JOIN auth ON auth.uuid = api_key.auth_id AND auth.user_id = api_key.user_id AND auth.deleted_at IS NULL").
		Where("api_key.user_id = ? AND api_key.auth_id = ? AND NOT api_key.private_pool", userID, id).Take(&key).Error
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

// ProxyAssignment represents one credential or new authorization in the management API.
type ProxyAssignment struct {
	CredentialID  string     `json:"credential_id,omitempty"`
	ProxyID       string     `json:"proxy_id"`
	ProxyName     string     `json:"proxy_name"`
	Status        string     `json:"status"`
	HealthStatus  string     `json:"health_status"`
	Enabled       bool       `json:"enabled"`
	ReservedUntil *time.Time `json:"reserved_until,omitempty"`
}

type UserProxyInfo struct {
	Assignments     []ProxyAssignment `json:"assignments" gorm:"-"`
	UserID          uint              `json:"user_id"`
	Username        string            `json:"username"`
	ProxyID         string            `json:"proxy_id"`
	ProxyName       string            `json:"proxy_name"`
	Status          string            `json:"status"`
	HealthStatus    string            `json:"health_status"`
	Enabled         bool              `json:"enabled"`
	CredentialCount int               `json:"credential_count"`
	ReservedUntil   *time.Time        `json:"reserved_until,omitempty"`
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
	owners := db.Table(`"user" AS u`).Select("u.id AS user_id, u.username, b.proxy_id, b.status, p.name AS proxy_name, p.health_status, p.enabled").
		Joins("LEFT JOIN user_proxy_binding b ON b.user_id=u.id").
		Joins("LEFT JOIN proxy_pool p ON p.id=b.proxy_id AND p.deleted_at IS NULL").Where("u.deleted_at IS NULL")
	if userID != 0 {
		owners = owners.Where("u.id = ?", userID)
	}
	var rows []UserProxyInfo
	if errRead := owners.Scan(&rows).Error; errRead != nil {
		return nil, errRead
	}
	result := make(map[uint]UserProxyInfo, len(rows))
	for _, row := range rows {
		row.Assignments = []ProxyAssignment{}
		if row.Status == ProxyBound {
			row.Status = "preferred"
		}
		result[row.UserID] = row
	}
	// Keep a single binding summary for old clients only when it is unambiguous.
	credentials := db.Model(&AuthRecord{}).Select("user_id, uuid AS credential_id, proxy_id, NULL AS reserved_until").Where("user_id IS NOT NULL")
	reservations := db.Model(&OAuthSessionRecord{}).Select("user_id, '' AS credential_id, proxy_id, expires_at AS reserved_until").
		Where("user_id IS NOT NULL AND auth_id = '' AND status IN ? AND expires_at > ?", activeUserLogins, now)
	if userID != 0 {
		credentials = credentials.Where("user_id = ?", userID)
		reservations = reservations.Where("user_id = ?", userID)
	}
	var bindings []struct {
		UserID          uint
		ProxyAssignment `gorm:"embedded"`
	}
	query := db.Table("(? UNION ALL ?) AS b", credentials, reservations).
		Select("b.*, p.name AS proxy_name, p.health_status, p.enabled").
		Joins("LEFT JOIN proxy_pool p ON p.id=b.proxy_id AND p.deleted_at IS NULL").
		Order("b.user_id, b.credential_id, b.proxy_id, b.reserved_until")
	if errBindings := query.Scan(&bindings).Error; errBindings != nil {
		return nil, errBindings
	}
	for _, b := range bindings {
		info, ok := result[b.UserID]
		if !ok {
			continue
		}
		item := b.ProxyAssignment
		if item.CredentialID == "" {
			item.Status = ProxyReserved
		} else {
			info.CredentialCount++
			item.Status = ProxyBound
			if item.ProxyID == "" {
				item.Status = ProxyUnbound
			}
		}
		if len(info.Assignments) == 0 {
			info.ProxyID, info.ProxyName, info.Status = item.ProxyID, item.ProxyName, item.Status
			info.HealthStatus, info.Enabled, info.ReservedUntil = item.HealthStatus, item.Enabled, item.ReservedUntil
		} else if info.ProxyID != item.ProxyID || info.Status != item.Status {
			info.Status = "mixed"
			info.ProxyID, info.ProxyName, info.HealthStatus, info.Enabled, info.ReservedUntil = "", "", "", false, nil
		} else if item.ReservedUntil != nil && (info.ReservedUntil == nil || info.ReservedUntil.Before(*item.ReservedUntil)) {
			info.ReservedUntil = item.ReservedUntil
		}
		info.Assignments = append(info.Assignments, item)
		result[b.UserID] = info
	}
	if proxyID != "" {
		for id, info := range result {
			if info.ProxyID != proxyID && !slices.ContainsFunc(info.Assignments, func(b ProxyAssignment) bool { return b.ProxyID == proxyID }) {
				delete(result, id)
			}
		}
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
