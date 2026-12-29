package home

import (
	"context"
	"strings"
	"sync"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	log "github.com/sirupsen/logrus"
)

// applyCoreAuthAddOrUpdate applies a core auth add or update.
func (r *Runtime) applyCoreAuthAddOrUpdate(ctx context.Context, auth *coreauth.Auth) {
	// Normalize auth state before updating runtime indexes.
	if r == nil || r.coreManager == nil || auth == nil || auth.ID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	auth = auth.Clone()

	op := "register"
	var err error
	var applied *coreauth.Auth
	existing, _ := r.coreManager.GetByID(auth.ID)
	if existing != nil {
		auth.CreatedAt = existing.CreatedAt
		if !existing.Disabled && existing.Status != coreauth.StatusDisabled && !auth.Disabled && auth.Status != coreauth.StatusDisabled {
			// A newer database revision owns the refresh schedule, including
			// a cleared backoff. Keep a local pending worker on same-revision reloads.
			if auth.StateVersion <= existing.StateVersion {
				auth.LastRefreshedAt = existing.LastRefreshedAt
				auth.NextRefreshAfter = existing.NextRefreshAfter
			}
			coreauth.MergePersistedCredentialFeedback(auth, existing, time.Now())
		}
		op = "update"
		applied, err = r.coreManager.Update(ctx, auth)
	} else {
		applied, err = r.coreManager.Register(ctx, auth)
	}
	if err != nil {
		log.Errorf("failed to %s auth %s: %v", op, auth.ID, err)
		current, ok := r.coreManager.GetByID(auth.ID)
		if !ok || current == nil || current.Disabled {
			if !ok || current == nil || !strings.EqualFold(strings.TrimSpace(current.Provider), "antigravity") {
				clearAntigravityPendingGrantVerification(auth.ID)
			}
			registry.GetGlobalRegistry().UnregisterClient(auth.ID)
			return
		}
		auth = current
	} else if applied != nil {
		auth = applied
	}

	if existing != nil && !strings.EqualFold(strings.TrimSpace(existing.Provider), strings.TrimSpace(auth.Provider)) {
		auth = r.pruneStaleAuthModels(auth.ID)
		if auth == nil {
			return
		}
	}
	r.registerModelsForAuth(auth)
	r.coreManager.ReconcileRegistryModelStates(ctx, auth.ID)
	r.coreManager.RefreshSchedulerEntry(auth.ID)
}

// ApplyClusterAuth reconciles one already refreshed index entry. Read the
// projection under the same lock used by full reloads to avoid stale events.
func (r *Runtime) ApplyClusterAuth(ctx context.Context, id string) error {
	if r == nil || r.coreManager == nil {
		return nil
	}
	store, ok := r.clusterAdapter.(interface{ MinimalAuth(string) *coreauth.Auth })
	if !ok || id == "" {
		return r.ReloadAuths(ctx)
	}
	r.stateApplyMu.Lock()
	defer r.stateApplyMu.Unlock()
	ctx = coreauth.WithSkipPersist(ctx)
	if auth := store.MinimalAuth(id); auth != nil {
		r.applyCoreAuthAddOrUpdate(ctx, auth)
	} else {
		r.applyCoreAuthRemove(ctx, id)
	}
	return r.clearDisabledCooldowns(ctx)
}

// loadClusterAuths reconciles all credentials after startup or a config reload.
func (r *Runtime) loadClusterAuths(ctx context.Context, adapter ClusterAdapter) error {
	// Normalize auth state before updating runtime indexes.
	if r == nil || r.coreManager == nil || adapter == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errLoadIndex := adapter.LoadAuthIndex(ctx); errLoadIndex != nil {
		return errLoadIndex
	}

	auths := adapter.ListMinimalAuths()
	desired := make(map[string]*coreauth.Auth, len(auths))
	ctxSkipPersist := coreauth.WithSkipPersist(ctx)
	for _, auth := range auths {
		if auth == nil || strings.TrimSpace(auth.ID) == "" {
			continue
		}
		auth.ID = strings.TrimSpace(auth.ID)
		auth.Index = auth.ID
		desired[auth.ID] = auth
		r.applyCoreAuthAddOrUpdate(ctxSkipPersist, auth)
	}

	removed := 0
	current := r.coreManager.List()
	for _, auth := range current {
		if auth == nil || strings.TrimSpace(auth.ID) == "" {
			continue
		}
		if _, ok := desired[auth.ID]; ok {
			continue
		}
		r.applyCoreAuthRemove(ctxSkipPersist, auth.ID)
		removed++
	}

	log.Infof("loaded cluster auth index (auths=%d removed=%d)", len(desired), removed)
	return nil
}

func (r *Runtime) registerModelRefreshCallback() {
	// Independent catalog updaters must not register an older snapshot last.
	var refreshMu sync.Mutex
	registry.SetModelRefreshCallback(func(changedProviders []string) {
		refreshMu.Lock()
		defer refreshMu.Unlock()

		if r == nil || r.coreManager == nil || len(changedProviders) == 0 {
			return
		}

		providerSet := make(map[string]bool, len(changedProviders))
		for _, p := range changedProviders {
			providerSet[strings.ToLower(strings.TrimSpace(p))] = true
		}

		auths := r.coreManager.List()
	refreshedLoop:
		for _, item := range auths {
			if item == nil || item.ID == "" {
				continue
			}
			auth, ok := r.coreManager.GetByID(item.ID)
			if !ok || auth == nil || auth.Disabled {
				continue
			}
			provider := strings.ToLower(strings.TrimSpace(auth.Provider))
			if !providerSet[provider] {
				continue
			}
			r.registerModelsForAuth(auth)
			r.coreManager.ReconcileRegistryModelStates(context.Background(), auth.ID)
			r.coreManager.RefreshSchedulerEntry(auth.ID)
			continue refreshedLoop
		}
	})
}

// applyCoreAuthRemove applies a core auth remove.
func (r *Runtime) applyCoreAuthRemove(ctx context.Context, authID string) {
	if r == nil || r.coreManager == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}

	// Best-effort logging context before deletion.
	provider := ""
	label := ""
	if auth, ok := r.coreManager.GetByID(authID); ok && auth != nil {
		provider = strings.TrimSpace(auth.Provider)
		label = strings.TrimSpace(auth.Label)
	}

	if errDel := r.coreManager.Delete(ctx, authID); errDel != nil {
		log.Errorf("failed to delete auth %s: %v", authID, errDel)
	}
	r.cancelStaleAntigravityProbes(authID)
	if r.pruneStaleAuthModels(authID) != nil {
		return
	}

	if provider != "" {
		log.Infof("auth removed (auth=%s provider=%s label=%s)", authID, provider, label)
	} else {
		log.Infof("auth removed (auth=%s)", authID)
	}
}

// availableProviderKeys handles an available provider keys.
func (r *Runtime) availableProviderKeys() []string {
	// Build the candidate view before applying availability rules.
	if r == nil || r.coreManager == nil {
		return nil
	}

	auths := r.coreManager.List()
	seen := make(map[string]struct{}, len(auths))
	out := make([]string, 0, len(auths))
	for _, auth := range auths {
		if auth == nil || auth.Disabled {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(auth.Provider))
		if provider == "" {
			continue
		}
		if _, ok := seen[provider]; ok {
			continue
		}
		seen[provider] = struct{}{}
		out = append(out, provider)
	}
	return out
}

func extractAccessToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return sdk.AntigravityAccessToken(auth.AntigravityCredential())
	}

	if auth.Metadata == nil {
		if auth.AuthKind() == coreauth.AuthKindAPIKey && auth.Attributes != nil {
			return strings.TrimSpace(auth.Attributes["api_key"])
		}
		return ""
	}

	if v, ok := auth.Metadata["access_token"].(string); ok {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}

	for _, nestedKey := range []string{"token", "Token"} {
		raw, ok := auth.Metadata[nestedKey]
		if !ok || raw == nil {
			continue
		}
		switch tokenMap := raw.(type) {
		case map[string]any:
			if v, ok := tokenMap["access_token"].(string); ok {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		case map[string]string:
			if v, ok := tokenMap["access_token"]; ok {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey {
		if auth.Attributes != nil {
			if key := strings.TrimSpace(auth.Attributes["api_key"]); key != "" {
				return key
			}
		}
		for _, key := range []string{"api_key", "apiKey"} {
			if v, ok := auth.Metadata[key].(string); ok {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}
