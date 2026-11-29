package home

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

func init() {
	coreauth.RegisterAntigravityEnumScopeResolver(antigravityModelEnumScope)
}

const (
	antigravityModelEnumScopeAttribute   = "antigravity_model_enum_scope"
	antigravityModelEnumKeyPrefix        = "antigravity:model-enums:v1:"
	antigravityModelEnumSequenceKey      = "antigravity:model-enum-probe-sequence:v1"
	antigravityModelEnumTTL              = 7 * 24 * time.Hour
	antigravityModelEnumMaxSnapshotBytes = 2 << 20
)

func antigravityModelEnumScope(auth *coreauth.Auth) string {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") || auth.ID == "" || auth.RuntimeProjection {
		return ""
	}
	grantFP := antigravityAuthGrantFingerprint(auth)
	if grantFP == "" {
		return ""
	}
	// The durable identity version changes on a same-ID restoration; a domain-separated
	// refresh grant fingerprint isolates credential replacements without fencing out
	// ordinary access-token rotations.
	identity := fmt.Sprintf("%q/%d/%q/%q/%q/%q", auth.ID, max(auth.CredentialIdentityVersion, 1), auth.CreatedAt.UTC().Format(time.RFC3339Nano), antigravityProjectID(auth), effectiveAntigravityV1InternalEndpoint(auth), grantFP)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
}

func antigravityModelEnumKVKey(authID, scope string) string {
	return fmt.Sprintf("%s%x:%s", antigravityModelEnumKeyPrefix, sha256.Sum256([]byte(authID)), scope)
}

func antigravityModelProbeKey(cacheKey, enumScope, tokenOrGrant string) string {
	return cacheKey + fmt.Sprintf("/%s/%x", enumScope, sha256.Sum256([]byte(tokenOrGrant)))
}

type antigravityModelEnumPublication struct {
	// Zero means reservation failed and a new probe must reserve its own
	// version. Do not keep the unversioned catalog for publication.
	version                int64
	models                 map[string]string
	thinkingGroups         map[string]map[string]int
	thinkingWebSearch      map[string]bool
	deprecatedReroutes     map[string]string
	deprecatedEnums        map[string]string
	aicodeExperiences      map[string]string
	aicodeSurfaceConfig    *antigravityAICodeSurfaceConfig
	aicodeUserTier         string
	aicodeUserTierEndpoint string
	aicodeExperimentFlags  map[string]bool
	aicodeFlagsLoaded      bool
	routeFingerprint       string
}

// Home nodes allocate a shared version before making the upstream request.
// A process-local revision or wall time cannot order overlapping probes.
func (r *Runtime) reserveAntigravityModelEnumVersion(ctx context.Context, scope string) (version int64, enabled bool) {
	if scope == "" || ctx.Err() != nil {
		return 0, false
	}
	store, errStore := r.kvStore()
	if errStore != nil {
		return 0, false
	}
	version, errIncr := store.KVIncrBy(ctx, antigravityModelEnumSequenceKey, 1)
	if errIncr != nil || version <= 0 {
		return 0, true
	}
	return version, true
}

func (r *Runtime) publishAntigravityModelEnums(ctx context.Context, authID, cacheKey string, entry antigravityCapabilityCacheEntry) {
	pending := entry.pendingEnum
	if pending == nil || pending.version == 0 ||
		!r.storeAntigravityModelEnums(ctx, authID, entry.hints.modelEnumScope, pending) {
		return
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	current := antigravityCapabilityCache[cacheKey]
	if current.pendingEnum == pending {
		current.pendingEnum = nil
		antigravityCapabilityCache[cacheKey] = current
	}
}

// storeAntigravityModelEnums reports completion, including when a newer
// snapshot has already been published by another node.
func (r *Runtime) storeAntigravityModelEnums(ctx context.Context, authID, scope string, snapshot *antigravityModelEnumPublication) bool {
	if scope == "" || ctx.Err() != nil {
		return false
	}
	store, errStore := r.kvStore()
	if errStore != nil {
		return false
	}
	key := antigravityModelEnumKVKey(authID, scope)
	if snapshot == nil {
		// Keep the last success for an actively probed credential, without
		// retaining abandoned scopes forever or rewriting the snapshot.
		kept, errExpire := store.KVExpire(ctx, key, antigravityModelEnumTTL)
		return kept && errExpire == nil
	}
	if snapshot.version <= 0 {
		return false
	}
	previous, found, errGet := store.KVGet(ctx, key)
	if errGet == nil {
		if found && ojson.GetBytes(previous, "version").Int() >= snapshot.version {
			return true
		}
		models := snapshot.models
		if models == nil {
			models = make(map[string]string)
		}
		aicode := normalizeAntigravityAICodeCatalogMetadata(&antigravityAICodeCatalogMetadata{
			Experiences:      snapshot.aicodeExperiences,
			SurfaceConfig:    snapshot.aicodeSurfaceConfig,
			UserTier:         snapshot.aicodeUserTier,
			UserTierEndpoint: snapshot.aicodeUserTierEndpoint,
			ExperimentFlags:  snapshot.aicodeExperimentFlags,
			FlagsLoaded:      snapshot.aicodeFlagsLoaded,
			RouteFingerprint: snapshot.routeFingerprint,
		})
		doc := ojson.NewDocString("{}")
		if errSet := doc.Set("scope", scope); errSet != nil {
			return false
		}
		if errSet := doc.Set("version", snapshot.version); errSet != nil {
			return false
		}
		if errSet := doc.Set("models", models); errSet != nil {
			return false
		}
		if len(snapshot.thinkingGroups) > 0 {
			if errSet := doc.Set("thinkingGroups", snapshot.thinkingGroups); errSet != nil {
				return false
			}
			if len(snapshot.thinkingWebSearch) > 0 {
				if errSet := doc.Set("thinkingWebSearch", snapshot.thinkingWebSearch); errSet != nil {
					return false
				}
			}
		}
		if len(snapshot.deprecatedReroutes) > 0 {
			if errSet := doc.Set("deprecatedReroutes", snapshot.deprecatedReroutes); errSet != nil {
				return false
			}
		}
		if len(snapshot.deprecatedEnums) > 0 {
			if errSet := doc.Set("deprecatedEnums", snapshot.deprecatedEnums); errSet != nil {
				return false
			}
		}
		if len(aicode.Experiences) > 0 {
			if errSet := doc.Set("aicodeExperiences", aicode.Experiences); errSet != nil {
				return false
			}
		}
		if !aicode.SurfaceConfig.isEmpty() {
			if errSet := doc.Set("aicodeSurfaceConfig", aicode.SurfaceConfig); errSet != nil {
				return false
			}
		}
		if aicode.UserTier != "" {
			if errSet := doc.Set("aicodeUserTier", aicode.UserTier); errSet != nil {
				return false
			}
			if aicode.UserTierEndpoint != "" {
				if errSet := doc.Set("aicodeUserTierEndpoint", aicode.UserTierEndpoint); errSet != nil {
					return false
				}
			}
		}
		if len(aicode.ExperimentFlags) > 0 {
			if errSet := doc.Set("aicodeExperimentFlags", aicode.ExperimentFlags); errSet != nil {
				return false
			}
		}
		if aicode.FlagsLoaded {
			if errSet := doc.Set("aicodeFlagsLoaded", true); errSet != nil {
				return false
			}
		}
		if aicode.RouteFingerprint != "" {
			if errSet := doc.Set("routeFingerprint", aicode.RouteFingerprint); errSet != nil {
				return false
			}
		}
		payload := doc.Bytes()
		if len(payload) > antigravityModelEnumMaxSnapshotBytes {
			log.Warnf("antigravity model enum snapshot exceeds max size (%d > %d bytes); keeping existing KV snapshot", len(payload), antigravityModelEnumMaxSnapshotBytes)
			return false
		}
		swapped, errSwap := store.KVCompareAndSwap(ctx, key, previous, found, payload, antigravityModelEnumTTL)
		if errSwap == nil {
			// On contention, let the next scan recheck the winning version.
			return swapped
		}
	}
	if ctx.Err() == nil {
		log.Warn("antigravity model enum snapshot write failed")
	}
	return false
}

func parseAntigravityAICodeMetadataFromOJSON(snapshot ojson.Result) antigravityAICodeCatalogMetadata {
	var experiences map[string]string
	if expRes := snapshot.Get("aicodeExperiences"); expRes.IsObject() {
		expRes.ForEach(func(k, v ojson.Result) bool {
			if v.Type == ojson.String {
				normKey := strings.ToLower(strings.TrimSpace(k.Str))
				val := strings.TrimSpace(v.Str)
				if normKey != "" && len(normKey) <= antigravityMaxModelIDBytes && val != "" && len(val) <= antigravityMaxModelIDBytes {
					if experiences == nil {
						experiences = make(map[string]string)
					}
					experiences[strings.Clone(normKey)] = strings.Clone(val)
				}
			}
			return true
		})
	}
	var userTier string
	if tierRes := snapshot.Get("aicodeUserTier"); tierRes.Type == ojson.String {
		userTier = strings.Clone(strings.TrimSpace(tierRes.Str))
	}
	var userTierEndpoint string
	if userTier != "" {
		if epRes := snapshot.Get("aicodeUserTierEndpoint"); epRes.Type == ojson.String {
			trimmedEP := strings.TrimRight(strings.TrimSpace(epRes.Str), "/")
			if trimmedEP != "" && len(trimmedEP) <= antigravityModelEnumMaxURLBytes {
				userTierEndpoint = antigravityAICodeEndpointFingerprint(trimmedEP)
			}
		}
	}
	var flags map[string]bool
	if flagsRes := snapshot.Get("aicodeExperimentFlags"); flagsRes.IsObject() {
		flagsRes.ForEach(func(k, v ojson.Result) bool {
			if v.Type == ojson.True || v.Type == ojson.False {
				trimmedKey := strings.TrimSpace(k.Str)
				if trimmedKey != "" && len(trimmedKey) <= antigravityMaxModelIDBytes {
					if flags == nil {
						flags = make(map[string]bool)
					}
					flags[strings.Clone(trimmedKey)] = v.Type == ojson.True
				}
			}
			return true
		})
	}
	var routeFP string
	if fpRes := snapshot.Get("routeFingerprint"); fpRes.Type == ojson.String {
		trimmedFP := strings.TrimSpace(fpRes.Str)
		if len(trimmedFP) <= antigravityMaxModelIDBytes {
			routeFP = strings.Clone(trimmedFP)
		}
	}
	var surfaceConfig *antigravityAICodeSurfaceConfig
	if sc, okSC := parseAntigravityAICodeSurfaceConfig(snapshot.Get("aicodeSurfaceConfig")); okSC {
		surfaceConfig = sc
	}
	return antigravityAICodeCatalogMetadata{
		Experiences:      experiences,
		SurfaceConfig:    surfaceConfig,
		UserTier:         userTier,
		UserTierEndpoint: userTierEndpoint,
		ExperimentFlags:  flags,
		FlagsLoaded:      snapshot.Get("aicodeFlagsLoaded").Type == ojson.True,
		RouteFingerprint: routeFP,
	}
}

func (r *Runtime) lookupAntigravityKVAICodeMetadata(ctx context.Context, auth *coreauth.Auth) (meta antigravityAICodeCatalogMetadata, matched bool, kvActive bool) {
	if r == nil || auth == nil || auth.ID == "" {
		return antigravityAICodeCatalogMetadata{}, false, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return antigravityAICodeCatalogMetadata{}, false, false
	}
	scope := antigravityModelEnumScope(auth)
	if scope == "" {
		return antigravityAICodeCatalogMetadata{}, false, false
	}
	store, errStore := r.kvStore()
	if errStore != nil {
		return antigravityAICodeCatalogMetadata{}, false, false
	}
	key := antigravityModelEnumKVKey(auth.ID, scope)
	raw, found, errGet := store.KVGet(ctx, key)
	if errGet != nil || !found || len(raw) == 0 || len(raw) > antigravityModelEnumMaxSnapshotBytes || !ojson.ValidBytes(raw) {
		return antigravityAICodeCatalogMetadata{}, false, true
	}
	root := ojson.ParseBytes(raw)
	if !root.IsObject() || root.Get("scope").Str != scope || !root.Get("models").IsObject() {
		return antigravityAICodeCatalogMetadata{}, false, true
	}
	return parseAntigravityAICodeMetadataFromOJSON(root), true, true
}

// LookupAntigravityAICodeFlags returns a defensive copy of the credential's verified
// AICode Mendel experiment flags and whether v1alpha flags have been loaded for the
// active credential grant and route fingerprint. It never makes upstream network calls.
func (r *Runtime) LookupAntigravityAICodeFlags(ctx context.Context, auth *coreauth.Auth) (flags map[string]bool, loaded bool) {
	if r == nil || auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled ||
		!strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return nil, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeAuth := auth
	if (probeAuth.RuntimeProjection || antigravityAuthGrantFingerprint(probeAuth) == "") && strings.TrimSpace(probeAuth.ID) != "" {
		if r.clusterAdapter != nil && r.clusterAdapter.Enabled() {
			if full, errFull := r.clusterAdapter.GetFullAuth(ctx, probeAuth.ID); errFull == nil && full != nil {
				probeAuth = full
			}
		} else if r.coreManager != nil {
			if current, ok := r.coreManager.GetByID(probeAuth.ID); ok && current != nil {
				probeAuth = current
			}
		}
	}
	if probeAuth == nil || probeAuth.Disabled || probeAuth.Status == coreauth.StatusDisabled {
		return nil, false
	}
	activeGrantFP := antigravityAuthGrantFingerprint(probeAuth)
	if activeGrantFP == "" {
		return nil, false
	}

	cfg := r.Config()
	aicodeMode := resolveAntigravityAICodeMode(cfg)
	expectedSnapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(probeAuth, aicodeMode)
	proxyURL := r.antigravityModelFetchProxyURLWithConfig(probeAuth, cfg)
	userAgent := resolveAntigravityModelUserAgent(probeAuth)
	expectedRouteFP := antigravityCapabilityRouteFingerprintWithAICode(probeAuth, proxyURL, userAgent, aicodeMode)
	cacheKey := r.antigravityCapabilityKeyForRoute(probeAuth, effectiveAntigravityV1InternalEndpoint(probeAuth), proxyURL, userAgent, aicodeMode)

	// 1. Check in-memory capability cache.
	antigravityCapabilityMu.RLock()
	entry, exists := antigravityCapabilityCache[cacheKey]
	antigravityCapabilityMu.RUnlock()
	if exists && entry.hints.AICodeFlagsLoaded &&
		strings.TrimSpace(entry.hints.grantFingerprint) == activeGrantFP &&
		strings.TrimSpace(entry.hints.routeFingerprint) == expectedRouteFP &&
		(entry.snapshotRouteFingerprint == "" || entry.snapshotRouteFingerprint == expectedSnapshotRouteFP) {
		return maps.Clone(entry.hints.AICodeExperimentFlags), true
	}

	// 2. Check shared KV snapshot (scope isolates auth ID, identity version, endpoint, and grant).
	if meta, matched, kvActive := r.lookupAntigravityKVAICodeMetadata(ctx, probeAuth); matched {
		if meta.FlagsLoaded && strings.TrimSpace(meta.RouteFingerprint) == expectedSnapshotRouteFP {
			return maps.Clone(meta.ExperimentFlags), true
		}
		if kvActive && strings.TrimSpace(meta.RouteFingerprint) == expectedSnapshotRouteFP {
			return nil, false
		}
	}

	// 3. Fallback to persisted capability hints on the credential metadata when KV has no matching snapshot.
	endpoint := effectiveAntigravityV1InternalEndpoint(probeAuth)
	if persisted, okPersisted := parsePersistedAntigravityCapabilityHints(probeAuth.Metadata, antigravityProjectID(probeAuth), endpoint); okPersisted {
		if persisted.AICodeFlagsLoaded &&
			strings.TrimSpace(persisted.grantFingerprint) == activeGrantFP &&
			strings.TrimSpace(persisted.routeFingerprint) == expectedRouteFP {
			return maps.Clone(persisted.AICodeExperimentFlags), true
		}
	}

	return nil, false
}
