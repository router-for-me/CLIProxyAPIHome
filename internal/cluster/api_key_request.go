package cluster

import (
	"context"
	"sync"

	"gorm.io/gorm"
)

type apiKeyRequestCacheContextKey struct{}

type apiKeyRequestCache struct {
	mu     sync.Mutex
	repo   *Repository
	record APIKeyRecord
}

// WithAPIKeyRequestCache shares the authenticated key row with access resolution.
// Call once per request, never on a connection or a long-lived runtime context.
// Billing and group permissions are deliberately not cached.
func WithAPIKeyRequestCache(ctx context.Context) context.Context {
	return context.WithValue(contextOrBackground(ctx), apiKeyRequestCacheContextKey{}, &apiKeyRequestCache{})
}

func (r *Repository) findAPIKeyForAccess(ctx context.Context, db *gorm.DB, apiKey string) (APIKeyRecord, error) {
	ctx = contextOrBackground(ctx)
	if errContext := ctx.Err(); errContext != nil {
		return APIKeyRecord{}, errContext
	}
	cache, _ := ctx.Value(apiKeyRequestCacheContextKey{}).(*apiKeyRequestCache)
	if cache != nil {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.repo == r && cache.record.APIKey == apiKey {
			return cache.record, nil
		}
	}

	var row struct {
		APIKeyRecord
		HasPrivate     bool
		HasPublicProxy bool
	}
	if errFirst := db.WithContext(ctx).Model(&APIKeyRecord{}).
		Select("api_key.*, EXISTS (SELECT 1 FROM auth WHERE user_id IS NOT NULL) AS has_private, EXISTS (SELECT 1 FROM auth WHERE user_id IS NULL AND proxy_id > '' AND deleted_at IS NULL) AS has_public_proxy").
		Where("api_key.api_key = ?", apiKey).
		Where(`api_key.user_id IS NULL OR EXISTS (SELECT 1 FROM "user" u WHERE u.id = api_key.user_id AND u.disabled = ? AND u.deleted_at IS NULL)`, false).
		Take(&row).Error; errFirst != nil {
		return APIKeyRecord{}, errFirst
	}
	record := row.APIKeyRecord
	record.hasPrivateAuth = row.HasPrivate
	record.hasPublicProxy = row.HasPublicProxy
	if cache != nil {
		cache.repo = r
		cache.record = record
	}
	return record, nil
}
