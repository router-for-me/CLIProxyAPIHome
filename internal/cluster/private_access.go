package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"gorm.io/gorm"
)

// Restrict the previously resolved channel/model intersection. A non-nil empty
// slice must survive every step: a nil allowlist means unrestricted access.
func (r *Repository) credentialAccess(ctx context.Context, db *gorm.DB, key *APIKeyRecord, allowed []string, usage bool) ([]string, error) {
	if key.AuthID != nil {
		if key.ChannelsRemoved || key.ModelGroupsRemoved || key.UserID == nil || *key.UserID == 0 || strings.TrimSpace(*key.AuthID) == "" {
			return []string{}, nil
		}
		scoped := intersectAllowedAuthIDs(allowed, []string{*key.AuthID})
		if len(scoped) == 0 {
			return scoped, nil
		}
		if !usage {
			if _, errProxy := privateKeyProxy(db.WithContext(ctx), key.APIKey, *key.UserID, *key.AuthID); errProxy != nil {
				return nil, errProxy
			}
		}
		return scoped, nil
	}
	if !key.hasPrivateAuth || (allowed != nil && len(allowed) == 0) {
		return allowed, nil
	}
	// Materialize the public set only in installations with private credentials.
	// Deleted private rows still fence stale projections on other nodes.
	ids, errIDs := r.publicCredentialIDs(db.WithContext(ctx))
	if errIDs != nil {
		return nil, errIDs
	}
	if allowed == nil {
		return slices.Clone(ids), nil
	}
	return slices.DeleteFunc(allowed, func(id string) bool {
		_, found := slices.BinarySearch(ids, id)
		return !found
	}), nil
}

func privateKeyProxy(db *gorm.DB, key string, userID uint, authID string) (*ProxyPoolRecord, error) {
	var p ProxyPoolRecord
	errFind := db.Joins("JOIN user_proxy_binding b ON b.proxy_id = proxy_pool.id AND b.status = ?", ProxyBound).
		Joins(`JOIN "user" u ON u.id = b.user_id AND u.deleted_at IS NULL AND u.disabled = ?`, false).
		Joins("JOIN auth a ON a.user_id = b.user_id AND a.deleted_at IS NULL AND a.disabled = ? AND a.status <> ?", false, coreauth.StatusDisabled).
		Joins("JOIN api_key k ON k.user_id = b.user_id AND k.auth_id = a.uuid AND k.deleted_at IS NULL").
		Where("k.api_key = ? AND k.user_id = ? AND a.uuid = ?", key, userID, authID).Take(&p).Error
	if errFind != nil && !errors.Is(errFind, gorm.ErrRecordNotFound) {
		return nil, errFind
	}
	if errFind != nil || !p.Available() {
		return nil, ErrProxyUnavailable
	}
	return &p, nil
}

// VerifyPrivateDispatch is the last check before preparing the existing RESP
// payload. It reads the live binding independently of the request's key cache.
func (a *RuntimeAdapter) VerifyPrivateDispatch(ctx context.Context, key string, auth *coreauth.Auth) error {
	if auth == nil || auth.OwnerUserID == nil || !a.Enabled() {
		return ErrProxyUnavailable
	}
	p, errProxy := privateKeyProxy(a.repo.db.WithContext(ctx), key, *auth.OwnerUserID, auth.ID)
	if errProxy != nil || p.ProxyURL != auth.ProxyURL {
		return ErrProxyUnavailable
	}
	return nil
}

// PublicCatalogIDs returns an unrestricted set for legacy installations only.
// Include tombstones in the existence check to fence stale registrations.
func (r *Repository) PublicCatalogIDs(ctx context.Context) ([]string, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	db = db.WithContext(contextOrBackground(ctx))
	var hasPrivate bool
	if errQuery := db.Raw("SELECT EXISTS (SELECT 1 FROM auth WHERE user_id IS NOT NULL)").Scan(&hasPrivate).Error; errQuery != nil || !hasPrivate {
		return nil, errQuery
	}
	ids, errIDs := r.publicCredentialIDs(db)
	return slices.Clone(ids), errIDs
}

type publicCatalogSnapshot struct {
	revision uint
	ids      []string
}

// The indexed event watermark changes in the same transaction as the auth
// rows. Snapshots without an event history must not reuse a cached revision.
func (r *Repository) publicCredentialIDs(db *gorm.DB) ([]string, error) {
	var revision uint
	if errRead := db.Model(&ClusterEventRecord{}).Where("scope = ?", "auth").
		Select("COALESCE(MAX(id), 0)").Scan(&revision).Error; errRead != nil {
		return nil, errRead
	}
	if cached := r.publicCatalog.Load(); revision != 0 && cached != nil && cached.revision == revision {
		return cached.ids, nil
	}
	ids := make([]string, 0)
	if errFind := db.Model(&AuthRecord{}).Where("user_id IS NULL").Pluck("uuid", &ids).Error; errFind != nil {
		return nil, errFind
	}
	slices.Sort(ids)
	r.publicCatalog.Store(&publicCatalogSnapshot{revision: revision, ids: ids})
	return ids, nil
}
