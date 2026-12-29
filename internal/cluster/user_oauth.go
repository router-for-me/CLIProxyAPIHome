package cluster

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrAccountConflict   = errors.New("account already linked or does not match this credential")
	ErrPrivateCredential = errors.New("private credential association cannot be changed")
)

var activeUserLogins = []string{"starting", "pending", "exchanging"}

// BeginUserOAuth persists a reservation before the SDK performs any upstream work.
func (r *Repository) BeginUserOAuth(ctx context.Context, userID uint, provider, state, authID string) (*OAuthSessionRecord, string, error) {
	var session *OAuthSessionRecord
	var raw string
	errTx := r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		var owner UserRecord
		if errUser := tx.Select("id").Where("id = ? AND disabled = ?", userID, false).Take(&owner).Error; errUser != nil {
			return errUser
		}
		if authID != "" {
			var target AuthRecord
			if errTarget := tx.Select("uuid").Where("uuid = ? AND user_id = ? AND provider = ?", authID, userID, provider).Take(&target).Error; errTarget != nil {
				return errTarget
			}
		}
		created, errCreate := NewOAuthSessionRecord(provider, state, nil, now)
		if errCreate != nil {
			return errCreate
		}
		session = created
		session.UserID, session.AuthID, session.Status = &userID, authID, "starting"
		var b UserProxyBinding
		if errBinding := tx.Where("user_id = ?", userID).Limit(1).Find(&b).Error; errBinding != nil {
			return errBinding
		}
		if b.UserID == 0 || (b.Status == ProxyReserved && (b.ReservedUntil == nil || !b.ReservedUntil.After(now))) {
			// A lost binding cannot silently redirect existing credentials to a new exit.
			var count int64
			if errCount := tx.Model(&AuthRecord{}).Where("user_id = ?", userID).Count(&count).Error; errCount != nil {
				return errCount
			}
			if count > 0 {
				return ErrProxyUnavailable
			}
			p, errPick := selectUserProxy(tx, now, "")
			if errPick != nil {
				return errPick
			}
			b.UserID, b.ProxyID, b.Status = userID, p.ID, ProxyReserved
			raw = p.ProxyURL
		} else {
			p, errGet := userProxy(tx, userID, ProxyReserved, now)
			if errGet != nil {
				return errGet
			}
			raw = p.ProxyURL
		}
		if b.Status == ProxyReserved {
			if b.ReservedUntil == nil || b.ReservedUntil.Before(session.ExpiresAt) {
				b.ReservedUntil = &session.ExpiresAt
			}
			if errSave := tx.Save(&b).Error; errSave != nil {
				return errSave
			}
		}
		session.ProxyID = b.ProxyID
		return tx.Create(session).Error
	})
	if errTx != nil {
		return nil, "", errTx
	}
	return session, raw, nil
}

func (r *Repository) PrepareUserOAuth(ctx context.Context, userID uint, state string, data map[string]any) error {
	raw, errMarshal := json.Marshal(data)
	if errMarshal != nil {
		return errMarshal
	}
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		result := tx.Model(&OAuthSessionRecord{}).Where("user_id = ? AND state = ? AND status = ? AND expires_at > ?", userID, state, "starting", now).
			Updates(map[string]any{"status": "pending", "data": JSONB(raw)})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrOAuthSessionNotPending
		}
		return nil
	})
}

func (r *Repository) UserOAuthStatus(ctx context.Context, userID uint, state string) (*OAuthSessionRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var s OAuthSessionRecord
	if errGet := db.WithContext(contextOrBackground(ctx)).Select("provider", "status", "auth_id", "expires_at", "error").
		Where("user_id = ? AND state = ?", userID, state).Take(&s).Error; errGet != nil {
		return nil, errGet
	}
	now, errTime := DatabaseNow(ctx, db)
	if errTime != nil {
		return nil, errTime
	}
	if !s.ExpiresAt.After(now) {
		return nil, gorm.ErrRecordNotFound
	}
	return &s, nil
}

func userLogin(tx *gorm.DB, userID uint, state, status string, now time.Time) (*OAuthSessionRecord, *ProxyPoolRecord, error) {
	var s OAuthSessionRecord
	if errGet := tx.Where("user_id = ? AND state = ? AND expires_at > ?", userID, state, now).Take(&s).Error; errGet != nil {
		return nil, nil, errGet
	}
	if s.Status != status {
		return nil, nil, ErrOAuthSessionNotPending
	}
	p, errProxy := userProxy(tx, userID, ProxyReserved, now)
	if errProxy != nil {
		return nil, nil, errProxy
	}
	if p.ID != s.ProxyID {
		return nil, nil, ErrProxyUnavailable
	}
	return &s, p, nil
}

// ClaimUserOAuth admits exactly one code exchange, even across different nodes.
func (r *Repository) ClaimUserOAuth(ctx context.Context, userID uint, state string) (*OAuthSessionRecord, string, error) {
	var session *OAuthSessionRecord
	var raw string
	errTx := r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		s, p, errLogin := userLogin(tx, userID, state, "pending", now)
		if errLogin != nil {
			return errLogin
		}
		session, raw = s, p.ProxyURL
		result := tx.Model(&OAuthSessionRecord{}).Where("state = ? AND status = ?", state, "pending").Updates(map[string]any{"status": "exchanging", "data": nil})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrOAuthSessionNotPending
		}
		return nil
	})
	return session, raw, errTx
}

func (r *Repository) FinishUserOAuth(ctx context.Context, userID uint, state string, cancel bool) error {
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		var s OAuthSessionRecord
		if errGet := tx.Select("state", "status").Where("user_id = ? AND state = ?", userID, state).Take(&s).Error; errGet != nil {
			return errGet
		}
		status := "error"
		if cancel {
			status = "cancelled"
		}
		result := tx.Model(&OAuthSessionRecord{}).Where("state = ? AND user_id = ? AND status IN ?", state, userID, activeUserLogins).Updates(map[string]any{"status": status, "data": nil})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil
		}
		// The longest live session determines the reservation expiry.
		var last OAuthSessionRecord
		if errLast := tx.Select("expires_at").Where("user_id = ? AND status IN ? AND expires_at > ?", userID, activeUserLogins, now).
			Order("expires_at DESC").Limit(1).Find(&last).Error; errLast != nil {
			return errLast
		}
		query := tx.Where("user_id = ? AND status = ?", userID, ProxyReserved)
		if last.ExpiresAt.IsZero() {
			return query.Delete(&UserProxyBinding{}).Error
		}
		return query.Model(&UserProxyBinding{}).Update("reserved_until", last.ExpiresAt).Error
	})
}

func cancelUserLogins(tx *gorm.DB, userID uint, now time.Time) error {
	if errUpdate := tx.Model(&OAuthSessionRecord{}).Where("user_id = ? AND status IN ?", userID, activeUserLogins).
		Updates(map[string]any{"status": "cancelled", "data": nil, "updated_at": now}).Error; errUpdate != nil {
		return errUpdate
	}
	return tx.Where("user_id = ? AND status = ?", userID, ProxyReserved).Delete(&UserProxyBinding{}).Error
}

func cancelProxyLogins(tx *gorm.DB, proxyIDs []string, now time.Time) error {
	if errUpdate := tx.Model(&OAuthSessionRecord{}).Where("proxy_id IN ? AND user_id IS NOT NULL AND status IN ?", proxyIDs, activeUserLogins).
		Updates(map[string]any{"status": "cancelled", "data": nil, "updated_at": now}).Error; errUpdate != nil {
		return errUpdate
	}
	return tx.Where("proxy_id IN ? AND status = ?", proxyIDs, ProxyReserved).Delete(&UserProxyBinding{}).Error
}

func (r *Repository) PurgeUserOAuth(ctx context.Context, _ time.Time, limit int) (int64, error) {
	var count int64
	errTx := r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		states := tx.Model(&OAuthSessionRecord{}).Select("state").Where("user_id IS NOT NULL AND expires_at <= ?", now).Limit(limit)
		result := tx.Where("state IN (?)", states).Delete(&OAuthSessionRecord{})
		if result.Error != nil {
			return result.Error
		}
		count = result.RowsAffected
		active := tx.Model(&OAuthSessionRecord{}).Select("1").
			Where("user_id = user_proxy_binding.user_id AND proxy_id = user_proxy_binding.proxy_id AND status IN ? AND expires_at > ?", activeUserLogins, now)
		return tx.Where("status = ? AND (reserved_until IS NULL OR reserved_until <= ? OR NOT EXISTS (?))", ProxyReserved, now, active).Delete(&UserProxyBinding{}).Error
	})
	return count, errTx
}

func privateIdentity(auth *coreauth.Auth) string {
	if id := auth.CodexAccountID(); id != "" {
		return hashValue(strings.ToLower(strings.TrimSpace(auth.Provider) + "\x00" + id))
	}
	return ""
}

// Legacy public rows have no private identity. Compare only the provider's
// stable account ID and never use filenames, labels or a client-provided UUID.
func checkAccountIdentity(tx *gorm.DB, auth *coreauth.Auth, reauthorizing bool, now time.Time) error {
	identity := privateIdentity(auth)
	if identity == "" {
		return ErrAccountConflict
	}
	if reauthorizing {
		var prior AuthRecord
		if errLoad := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("uuid = ? AND user_id = ? AND provider = ?", auth.ID, *auth.OwnerUserID, auth.Provider).Take(&prior).Error; errLoad != nil {
			return errLoad
		}
		if prior.PrivateIdentity == nil || *prior.PrivateIdentity != identity {
			return ErrAccountConflict
		}
		previous, errDecode := RecordToAuth(&prior)
		if errDecode != nil {
			return errDecode
		}
		oldEmail, _ := previous.Metadata["email"].(string)
		newEmail, _ := auth.Metadata["email"].(string)
		if oldEmail != "" && !strings.EqualFold(oldEmail, newEmail) {
			return ErrAccountConflict
		}
		// Use the same renewal rules as a token refresh. Authentication errors
		// can clear, but independent quota and execution cooldowns must survive.
		if prior.Disabled {
			auth.SetCredentialDisabled(true)
		}
		merged, replaced := coreauth.MergeRefreshOutcome(previous, previous, auth, nil, now)
		if replaced {
			return ErrAccountConflict
		}
		*auth = *merged
		return nil
	}
	var count int64
	// Match CodexAccountID's precedence for pre-ownership public credentials.
	var fields []string
	for _, name := range []string{"account_id", "accountId", "chatgpt_account_id", "chatgptAccountId"} {
		field := "json_extract(auth_json, '$.metadata." + name + "')"
		if tx.Dialector.Name() == "postgres" {
			field = "auth_json -> 'metadata' ->> '" + name + "'"
		}
		fields = append(fields, "NULLIF(trim("+field+"), '')")
	}
	accountExpr := "lower(COALESCE(" + strings.Join(fields, ", ") + "))"
	if errFind := tx.Model(&AuthRecord{}).Where("provider = ? AND (private_identity = ? OR (user_id IS NULL AND "+accountExpr+" = ?))", auth.Provider, identity, strings.ToLower(auth.CodexAccountID())).Count(&count).Error; errFind != nil {
		return errFind
	}
	if count > 0 {
		return ErrAccountConflict
	}
	return nil
}

func (r *Repository) CompleteUserOAuth(ctx context.Context, userID uint, state string, auth *coreauth.Auth, key string) error {
	if auth == nil || auth.ID == "" || userID == 0 {
		return ErrPrivateCredential
	}
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		s, p, errLogin := userLogin(tx, userID, state, "exchanging", now)
		if errLogin != nil {
			return errLogin
		}
		if auth.Provider != s.Provider || (s.AuthID != "" && s.AuthID != auth.ID) {
			return ErrAccountConflict
		}
		if s.AuthID == "" && strings.TrimSpace(key) == "" {
			return ErrPrivateCredential
		}
		if errLock := lockAPIKeyMutationTransaction(tx); errLock != nil {
			return errLock
		}
		auth.OwnerUserID = &userID
		setCredentialProxy(auth, p.ProxyURL)
		if errCheck := checkAccountIdentity(tx, auth, s.AuthID != "", now); errCheck != nil {
			return errCheck
		}
		bound := tx.Model(&UserProxyBinding{}).Where("user_id = ? AND proxy_id = ?", userID, p.ID).Updates(map[string]any{"status": ProxyBound, "reserved_until": nil})
		if bound.Error != nil {
			return bound.Error
		}
		if bound.RowsAffected != 1 {
			return ErrProxyUnavailable
		}
		if _, errSave := NewRepository(tx).UpsertAuth(ctx, auth, "upsert"); errSave != nil {
			return errSave
		}
		if s.AuthID == "" {
			entry := APIKeyRecord{AuthID: &auth.ID, UserID: &userID, APIKey: key, Channels: emptyAPIKeyChannelsJSON(), ModelGroups: emptyAPIKeyModelGroupsJSON()}
			if errKey := tx.Create(&entry).Error; errKey != nil {
				return errKey
			}
			if errEvent := appendEvent(tx, "config", "upsert", configAPIKeysRootKey, now.UnixNano()); errEvent != nil {
				return errEvent
			}
		}
		return tx.Model(s).Updates(map[string]any{"status": "complete", "auth_id": auth.ID, "completed_at": now, "expires_at": now.Add(oauthCompletedSessionTTL), "data": nil}).Error
	})
}
