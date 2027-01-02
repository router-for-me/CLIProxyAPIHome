package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	"gorm.io/gorm"
)

// Restrict the previously resolved channel/model intersection. A non-nil empty
// slice must survive every step: a nil allowlist means unrestricted access.
func (r *Repository) credentialAccess(ctx context.Context, db *gorm.DB, key *APIKeyRecord, allowed []string, usage bool) ([]string, error) {
	if key.IsPrivate() {
		if key.ChannelsRemoved || key.ModelGroupsRemoved || key.UserID == nil || *key.UserID == 0 || (allowed != nil && len(allowed) == 0) {
			return []string{}, nil
		}
		var ids []string
		if key.AuthID != nil {
			if key.PrivatePool || strings.TrimSpace(*key.AuthID) == "" {
				return []string{}, nil
			}
			ids = []string{*key.AuthID}
		} else {
			// Resolve membership on every request. The scheduler handles model
			// support, cooldowns, quotas and retries within this set.
			query := db.WithContext(ctx).Model(&AuthRecord{}).Where("user_id = ?", *key.UserID)
			if !usage {
				query = query.Where("disabled = ? AND status <> ?", false, coreauth.StatusDisabled)
			}
			if errIDs := query.Order("uuid").Pluck("uuid", &ids).Error; errIDs != nil {
				return nil, errIDs
			}
		}
		scoped := intersectAllowedAuthIDs(allowed, ids)
		if !usage && len(scoped) > 0 {
			// Each credential has an independent exit. A failed proxy must not
			// hide healthy members of the same private pool.
			var live []string
			query := privateKeyProxies(db.WithContext(ctx), key.APIKey, *key.UserID).
				Where("proxy_pool.enabled = ? AND proxy_pool.health_status IN ?", true, []string{ProxyPoolTestResultUntested, ProxyPoolTestResultPassed})
			if errLive := query.Order("a.uuid").Pluck("a.uuid", &live).Error; errLive != nil {
				return nil, errLive
			}
			scoped = intersectAllowedAuthIDs(scoped, live)
			if len(scoped) == 0 {
				return nil, ErrProxyUnavailable
			}
		}
		return scoped, nil
	}
	if (!key.hasPrivateAuth && !key.hasPublicProxy) || (allowed != nil && len(allowed) == 0) {
		return allowed, nil
	}
	var ids []string
	var errIDs error
	if key.hasPublicProxy && !usage {
		// Recheck health on each request, independently of the catalog cache.
		ids = []string{}
		errIDs = db.WithContext(ctx).Model(&AuthRecord{}).
			Where("user_id IS NULL AND (proxy_id = '' OR proxy_id IN (?))",
				db.Model(&ProxyPoolRecord{}).Select("id").Where("enabled = ? AND health_status IN ?", true, []string{ProxyPoolTestResultUntested, ProxyPoolTestResultPassed})).
			Order("uuid").Pluck("uuid", &ids).Error
	} else {
		ids, errIDs = r.publicCredentialIDs(db.WithContext(ctx))
	}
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

func privateKeyProxies(db *gorm.DB, key string, userID uint) *gorm.DB {
	return db.Model(&ProxyPoolRecord{}).
		Joins("JOIN auth a ON a.proxy_id = proxy_pool.id AND a.deleted_at IS NULL AND a.disabled = ? AND a.status <> ?", false, coreauth.StatusDisabled).
		Joins(`JOIN "user" u ON u.id=a.user_id AND u.deleted_at IS NULL AND u.disabled = ?`, false).
		Joins(`JOIN api_key k ON k.user_id = a.user_id AND k.deleted_at IS NULL
			AND ((NOT k.private_pool AND k.auth_id = a.uuid) OR (k.private_pool AND k.auth_id IS NULL))`).
		Where("k.api_key = ? AND k.user_id = ?", key, userID)
}

func privateKeyProxy(db *gorm.DB, key string, userID uint, authID string) (*ProxyPoolRecord, error) {
	var p ProxyPoolRecord
	errFind := privateKeyProxies(db, key, userID).Where("a.uuid = ?", authID).Take(&p).Error
	if errFind != nil && !errors.Is(errFind, gorm.ErrRecordNotFound) {
		return nil, errFind
	}
	if errFind != nil || !p.Available() {
		return nil, ErrProxyUnavailable
	}
	return &p, nil
}

// VerifyPublicDispatch rejects an old unassigned cache entry while an initial
// administrator assignment is propagating to another Home. An installation
// without managed public credentials needs no additional dispatch query.
func (a *RuntimeAdapter) VerifyPublicDispatch(ctx context.Context, auth *coreauth.Auth) error {
	if !a.Enabled() || auth == nil || auth.OwnerUserID != nil {
		return ErrProxyUnavailable
	}
	if auth.PoolProxyID != "" {
		return a.repo.CheckPrivateProxy(ctx, auth)
	}
	ctx = contextOrBackground(ctx)
	if cache, _ := ctx.Value(apiKeyRequestCacheContextKey{}).(*apiKeyRequestCache); cache != nil {
		cache.mu.Lock()
		unmanaged := cache.repo == a.repo && !cache.record.hasPublicProxy && !cache.record.IsPrivate()
		cache.mu.Unlock()
		if unmanaged {
			return nil
		}
	}
	// Runtime-only providers may have no database row. A persisted override,
	// private owner or tombstone conflicts with an unassigned public snapshot.
	var conflicts int64
	if errCheck := a.repo.db.WithContext(ctx).Unscoped().Model(&AuthRecord{}).
		Where("uuid = ? AND (user_id IS NOT NULL OR proxy_id <> '' OR deleted_at IS NOT NULL)", auth.ID).
		Count(&conflicts).Error; errCheck != nil || conflicts != 0 {
		return ErrProxyUnavailable
	}
	return nil
}

// VerifyPrivateDispatch is the last check before preparing the existing RESP
// payload. It reads the live binding independently of the request's key cache.
func (a *RuntimeAdapter) VerifyPrivateDispatch(ctx context.Context, key string, auth *coreauth.Auth) error {
	if auth == nil || auth.OwnerUserID == nil || !a.Enabled() {
		return ErrProxyUnavailable
	}
	p, errProxy := privateKeyProxy(a.repo.db.WithContext(ctx), key, *auth.OwnerUserID, auth.ID)
	if errProxy != nil || p.ID != auth.PoolProxyID ||
		proxyutil.NormalizeURL(p.ProxyURL) != proxyutil.NormalizeURL(auth.ProxyURL) {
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
