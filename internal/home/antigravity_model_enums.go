package home

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	moegojson "github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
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
	return antigravityModelEnumScopeForMode(auth, "")
}

func antigravityModelEnumScopeForMode(auth *coreauth.Auth, mode string) string {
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
	// Business entries are policy-dependent, unlike the legacy consumer scope.
	if isAntigravityBusinessAuth(auth) {
		base, explicit := resolveAntigravityAICodeProbeBaseURL(auth)
		identity += fmt.Sprintf("/business/%q/%q/%t/%q", extractAntigravityAuthMode(auth), base, explicit, resolveAntigravityAICodeQuotaProject(auth))
	}
	if mode == config.AntigravityAICodeEndpointModeV1Alpha || mode == config.AntigravityAICodeEndpointModeAuto {
		identity += "/catalog-route/" + antigravitySnapshotRouteFingerprintForMode(auth, mode)
	}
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
	version                                    int64
	models                                     map[string]string
	thinkingGroups                             map[string]map[string]int
	thinkingWebSearch                          map[string]bool
	deprecatedReroutes                         map[string]string
	deprecatedEnums                            map[string]string
	adaptiveThinkingModels                     []string
	thoughtCirculationModels                   []string
	deferredToolLoadingModels                  []string
	tieredModelIDs                             antigravityTieredModelIDs
	midConversationDeveloperInstructionsModels []string
	modelThinkingLevels                        map[string]string
	aicodeExperiences                          map[string]string
	aicodeSurfaceConfig                        *antigravityAICodeSurfaceConfig
	aicodeUserTier                             string
	aicodeUserTierEndpoint                     string
	aicodeExperimentFlags                      map[string]bool
	aicodeFlagsLoaded                          bool
	routeFingerprint                           string
	catalogEndpoint                            string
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

type antigravityKVPublishResult struct {
	completed          bool
	superseded         bool
	winningVersion     int64
	winningMeta        antigravityAICodeCatalogMetadata
	hasWinningSnapshot bool
}

// publishAntigravityModelEnums publishes a pending model-enum snapshot to KV.
// When KV already holds a newer snapshot (superseded), it reconciles the local
// in-memory cache entry with the winning KV AICode metadata and marks the
// superseded revision as persisted so stale local hints are not persisted back
// to credential storage. When another local caller already reconciled or
// replaced the pending publication, it returns the current reconciled cached
// hints. When KV reconciliation fails transiently, it returns hints with
// unconfirmed AICode metadata cleared so callers never expose unconfirmed
// AICode metadata as finalized.
func (r *Runtime) publishAntigravityModelEnums(ctx context.Context, authID, cacheKey string, entry antigravityCapabilityCacheEntry) (antigravityModelCapabilityHints, bool) {
	pending := entry.pendingEnum
	if pending == nil {
		return antigravityModelCapabilityHints{}, false
	}
	reconciledCurrentLocked := func(current antigravityCapabilityCacheEntry) antigravityModelCapabilityHints {
		if strings.TrimSpace(entry.hints.grantFingerprint) != "" &&
			strings.TrimSpace(current.hints.grantFingerprint) != "" &&
			strings.TrimSpace(current.hints.grantFingerprint) != strings.TrimSpace(entry.hints.grantFingerprint) {
			return antigravityModelCapabilityHints{}
		}
		return sanitizedAntigravityCapabilityHints(current)
	}
	var res antigravityKVPublishResult
	if pending.version > 0 {
		res = r.storeAntigravityModelEnumsWithResult(ctx, authID, entry.hints.modelEnumScope, pending)
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	current := antigravityCapabilityCache[cacheKey]
	if current.pendingEnum != pending {
		return reconciledCurrentLocked(current), true
	}
	if !res.completed {
		return sanitizedAntigravityCapabilityHints(current), true
	}
	current.pendingEnum = nil
	current.pendingAICodeKVStrip = nil
	current.aicodeUnconfirmed = false
	current.revocationExpectedHints = nil
	current.revocationExpectedRevision = 0
	if res.superseded {
		// Do not enqueue persistence for stale local hints that were superseded by KV.
		if current.hints.revision > current.persistedRevision {
			current.persistedRevision = current.hints.revision
		}
		entryRouteFP := strings.TrimSpace(current.snapshotRouteFingerprint)
		if entryRouteFP == "" {
			entryRouteFP = strings.TrimSpace(pending.routeFingerprint)
		}
		winningRouteFP := strings.TrimSpace(res.winningMeta.RouteFingerprint)
		sameRoute := res.hasWinningSnapshot && entryRouteFP != "" && winningRouteFP == entryRouteFP
		if sameRoute {
			if res.winningMeta.isEmpty() {
				if res.winningMeta.catalogDenied {
					current.hints = antigravityEmptyCatalog(current.hints)
					current.expiresAt = time.Time{}
				}
				_ = current.hints.clearAICodeMetadata()
				current.aicodeMetadataRevoked = true
				current.revokedFromKV = true
				current.revokedKVVersion = res.winningVersion
				current.kvVersion = res.winningVersion
			} else {
				current.hints.applyAICodeMetadata(res.winningMeta)
				current.hints.aicodeKVVersion = res.winningVersion
				current.aicodeMetadataRevoked = false
				current.revokedFromKV = false
				current.revokedKVVersion = 0
				current.kvVersion = res.winningVersion
				current.hydratedFromPersisted = true
			}
		} else if current.hints.hasAICodeMetadata() {
			// Superseded by a newer KV snapshot on another route or without route metadata:
			// strip unverified stale local AICode metadata and defer to KV.
			_ = current.hints.clearAICodeMetadata()
			current.aicodeMetadataRevoked = true
			current.revokedFromKV = true
			current.revokedKVVersion = res.winningVersion
			current.kvVersion = res.winningVersion
		} else if res.winningVersion > current.kvVersion {
			current.kvVersion = res.winningVersion
		}
	} else {
		if pending.version > current.kvVersion {
			current.kvVersion = pending.version
		}
		if current.hints.hasAICodeMetadata() && current.kvVersion > 0 {
			current.hints.aicodeKVVersion = current.kvVersion
		} else if !current.hints.hasAICodeMetadata() {
			current.hints.aicodeKVVersion = 0
		}
		if current.aicodeMetadataRevoked && pending.version > current.revokedKVVersion {
			current.revokedKVVersion = pending.version
		}
	}
	antigravityCapabilityCache[cacheKey] = current
	return sanitizedAntigravityCapabilityHints(current), true
}

// storeAntigravityModelEnums reports completion, including when a newer
// snapshot has already been published by another node.
func (r *Runtime) storeAntigravityModelEnums(ctx context.Context, authID, scope string, snapshot *antigravityModelEnumPublication) bool {
	return r.storeAntigravityModelEnumsWithResult(ctx, authID, scope, snapshot).completed
}

// storeAntigravityModelEnumsWithResult writes the versioned snapshot to KV and
// distinguishes a successful publish from being superseded by a newer KV version.
func (r *Runtime) storeAntigravityModelEnumsWithResult(ctx context.Context, authID, scope string, snapshot *antigravityModelEnumPublication) antigravityKVPublishResult {
	if scope == "" || ctx.Err() != nil {
		return antigravityKVPublishResult{}
	}
	store, errStore := r.kvStore()
	if errStore != nil {
		return antigravityKVPublishResult{}
	}
	key := antigravityModelEnumKVKey(authID, scope)
	if snapshot == nil {
		// Keep the last success for an actively probed credential, without
		// retaining abandoned scopes forever or rewriting the snapshot.
		kept, errExpire := store.KVExpire(ctx, key, antigravityModelEnumTTL)
		return antigravityKVPublishResult{completed: kept && errExpire == nil}
	}
	if snapshot.version <= 0 {
		return antigravityKVPublishResult{}
	}
	const maxCASAttempts = 4
	previous, found, errGet := store.KVGet(ctx, key)
	if errGet != nil {
		if ctx.Err() == nil {
			log.Warn("antigravity model enum snapshot write failed")
		}
		return antigravityKVPublishResult{}
	}
	var payload []byte
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		if found {
			existingVersion := ojson.GetBytes(previous, "version").Int()
			if existingVersion > snapshot.version {
				return parseWinningAntigravityKVSnapshot(scope, previous, existingVersion)
			}
			if existingVersion == snapshot.version {
				if payload == nil {
					var okPayload bool
					payload, okPayload = buildAntigravityModelEnumSnapshotPayload(scope, snapshot)
					if !okPayload {
						// KV already holds a snapshot at existingVersion == snapshot.version; an
						// oversized or unmarshalable local candidate cannot match the stored KV
						// snapshot, so treat it as superseded and adopt the winning KV snapshot.
						return parseWinningAntigravityKVSnapshot(scope, previous, existingVersion)
					}
				}
				if antigravityKVSnapshotMatchesPublication(scope, previous, snapshot, payload) {
					return antigravityKVPublishResult{completed: true}
				}
				return parseWinningAntigravityKVSnapshot(scope, previous, existingVersion)
			}
		}
		if payload == nil {
			var okPayload bool
			payload, okPayload = buildAntigravityModelEnumSnapshotPayload(scope, snapshot)
			if !okPayload {
				return antigravityKVPublishResult{}
			}
		}
		swapped, errSwap := store.KVCompareAndSwap(ctx, key, previous, found, payload, antigravityModelEnumTTL)
		if errSwap != nil {
			if ctx.Err() == nil {
				log.Warn("antigravity model enum snapshot write failed")
			}
			return antigravityKVPublishResult{}
		}
		if swapped {
			return antigravityKVPublishResult{completed: true}
		}
		// CAS conflict (!swapped): re-read KV immediately to inspect the winning
		// snapshot so a concurrent higher-version publish or revocation is adopted
		// instead of falling through as unconfirmed, and retry CAS if KV advanced
		// to a strictly lower version.
		nextPrevious, nextFound, errReGet := store.KVGet(ctx, key)
		if errReGet != nil {
			if ctx.Err() == nil {
				log.Warn("antigravity model enum snapshot write failed")
			}
			return antigravityKVPublishResult{}
		}
		if nextFound {
			existingVersion := ojson.GetBytes(nextPrevious, "version").Int()
			if existingVersion > snapshot.version {
				return parseWinningAntigravityKVSnapshot(scope, nextPrevious, existingVersion)
			}
			if existingVersion == snapshot.version {
				if antigravityKVSnapshotMatchesPublication(scope, nextPrevious, snapshot, payload) {
					return antigravityKVPublishResult{completed: true}
				}
				return parseWinningAntigravityKVSnapshot(scope, nextPrevious, existingVersion)
			}
		}
		if nextFound == found && bytes.Equal(nextPrevious, previous) {
			// Spurious/unchanged CAS mismatch: defer to the next scan rather than spinning.
			return antigravityKVPublishResult{}
		}
		previous, found = nextPrevious, nextFound
	}
	return antigravityKVPublishResult{}
}

func antigravityKVSnapshotMatchesPublication(scope string, raw []byte, snapshot *antigravityModelEnumPublication, payload []byte) bool {
	if snapshot == nil || len(raw) == 0 || len(raw) > antigravityModelEnumMaxSnapshotBytes || !ojson.ValidBytes(raw) {
		return false
	}
	if len(payload) > 0 && bytes.Equal(raw, payload) {
		return true
	}
	root := ojson.ParseBytes(raw)
	if !root.IsObject() || root.Get("scope").Str != scope || root.Get("version").Int() != snapshot.version || !root.Get("models").IsObject() {
		return false
	}
	if len(payload) == 0 {
		return false
	}
	var existingVal any
	if errExisting := moegojson.Unmarshal(raw, &existingVal); errExisting != nil {
		return false
	}
	var desiredVal any
	if errDesired := moegojson.Unmarshal(payload, &desiredVal); errDesired != nil {
		return false
	}
	canonExisting, errCanonExisting := moegojson.Marshal(existingVal)
	if errCanonExisting != nil {
		return false
	}
	canonDesired, errCanonDesired := moegojson.Marshal(desiredVal)
	if errCanonDesired != nil {
		return false
	}
	return bytes.Equal(canonExisting, canonDesired)
}

func parseWinningAntigravityKVSnapshot(scope string, raw []byte, version int64) antigravityKVPublishResult {
	res := antigravityKVPublishResult{
		completed:      true,
		superseded:     true,
		winningVersion: version,
	}
	if len(raw) > 0 && len(raw) <= antigravityModelEnumMaxSnapshotBytes && ojson.ValidBytes(raw) {
		root := ojson.ParseBytes(raw)
		if root.IsObject() && root.Get("scope").Str == scope && root.Get("models").IsObject() {
			res.winningMeta = parseAntigravityAICodeMetadataFromOJSON(root)
			res.hasWinningSnapshot = true
		}
	}
	return res
}

func buildAntigravityModelEnumSnapshotPayload(scope string, snapshot *antigravityModelEnumPublication) ([]byte, bool) {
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
		return nil, false
	}
	if errSet := doc.Set("version", snapshot.version); errSet != nil {
		return nil, false
	}
	if errSet := doc.Set("models", models); errSet != nil {
		return nil, false
	}
	if len(snapshot.thinkingGroups) > 0 {
		if errSet := doc.Set("thinkingGroups", snapshot.thinkingGroups); errSet != nil {
			return nil, false
		}
		if len(snapshot.thinkingWebSearch) > 0 {
			if errSet := doc.Set("thinkingWebSearch", snapshot.thinkingWebSearch); errSet != nil {
				return nil, false
			}
		}
	}
	if len(snapshot.deprecatedReroutes) > 0 {
		if errSet := doc.Set("deprecatedReroutes", snapshot.deprecatedReroutes); errSet != nil {
			return nil, false
		}
	}
	if len(snapshot.deprecatedEnums) > 0 {
		if errSet := doc.Set("deprecatedEnums", snapshot.deprecatedEnums); errSet != nil {
			return nil, false
		}
	}
	for _, field := range []struct {
		key string
		ids []string
	}{
		{"adaptiveThinkingModelIds", snapshot.adaptiveThinkingModels},
		{"thoughtCirculationModelIds", snapshot.thoughtCirculationModels},
		{"deferredToolLoadingModelIds", snapshot.deferredToolLoadingModels},
	} {
		if len(field.ids) != 0 {
			if errSet := doc.Set(field.key, field.ids); errSet != nil {
				return nil, false
			}
		}
	}
	if !snapshot.tieredModelIDs.isEmpty() {
		if errSet := doc.Set("tieredModelIds", snapshot.tieredModelIDs); errSet != nil {
			return nil, false
		}
	}
	if len(snapshot.midConversationDeveloperInstructionsModels) > 0 {
		if errSet := doc.Set("midConversationDeveloperInstructionsModelIds", snapshot.midConversationDeveloperInstructionsModels); errSet != nil {
			return nil, false
		}
	}
	if len(snapshot.modelThinkingLevels) > 0 {
		if errSet := doc.Set("modelThinkingLevels", snapshot.modelThinkingLevels); errSet != nil {
			return nil, false
		}
	}
	if len(aicode.Experiences) > 0 {
		if errSet := doc.Set("aicodeExperiences", aicode.Experiences); errSet != nil {
			return nil, false
		}
	}
	if !aicode.SurfaceConfig.isEmpty() {
		if errSet := doc.Set("aicodeSurfaceConfig", aicode.SurfaceConfig); errSet != nil {
			return nil, false
		}
	}
	if aicode.UserTier != "" {
		if errSet := doc.Set("aicodeUserTier", aicode.UserTier); errSet != nil {
			return nil, false
		}
		if aicode.UserTierEndpoint != "" {
			if errSet := doc.Set("aicodeUserTierEndpoint", aicode.UserTierEndpoint); errSet != nil {
				return nil, false
			}
		}
	}
	if len(aicode.ExperimentFlags) > 0 {
		if errSet := doc.Set("aicodeExperimentFlags", aicode.ExperimentFlags); errSet != nil {
			return nil, false
		}
	}
	if aicode.FlagsLoaded {
		if errSet := doc.Set("aicodeFlagsLoaded", true); errSet != nil {
			return nil, false
		}
	}
	if aicode.RouteFingerprint != "" {
		if errSet := doc.Set("routeFingerprint", aicode.RouteFingerprint); errSet != nil {
			return nil, false
		}
	}
	if fp := snapshot.catalogEndpoint; isAntigravityEndpointFingerprint(fp) {
		if errSet := doc.Set("catalogEndpoint", fp); errSet != nil {
			return nil, false
		}
	}
	payload := doc.Bytes()
	if len(payload) > antigravityModelEnumMaxSnapshotBytes {
		log.Warnf("antigravity model enum snapshot exceeds max size (%d > %d bytes); keeping existing KV snapshot", len(payload), antigravityModelEnumMaxSnapshotBytes)
		return nil, false
	}
	return payload, true
}

// stripAntigravityKVAICodeMetadata removes stale AICode control-plane fields from
// a KV snapshot (or writes an authoritative stripped tombstone when the key is
// missing) at the caller's pre-probe reserved sequence version while retaining
// previously published non-AICode v1internal models and capability metadata.
// It never retroactively reserves a version when version <= 0; callers without a
// valid pre-probe version receive a retryable error so a subsequent fresh probe
// can reserve a new version before probing upstream.
func (r *Runtime) stripAntigravityKVAICodeMetadata(ctx context.Context, authID, scope string, version int64, routeFP string, fallbackModels map[string]string) error {
	return r.revokeAntigravityKV(ctx, authID, &antigravityAICodeKVStripPending{
		scope: scope, version: version, routeFingerprint: routeFP, models: fallbackModels,
	})
}

func (r *Runtime) revokeAntigravityKV(ctx context.Context, authID string, pending *antigravityAICodeKVStripPending) error {
	scope, version, routeFP, fallbackModels := pending.scope, pending.version, pending.routeFingerprint, pending.models
	if scope == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return errCtx
	}
	store, errStore := r.kvStore()
	if errStore != nil {
		return nil
	}
	if version <= 0 {
		return fmt.Errorf("antigravity kv aicode strip: pre-probe snapshot version is required")
	}
	key := antigravityModelEnumKVKey(authID, scope)
	previous, found, errGet := store.KVGet(ctx, key)
	if errGet != nil {
		return fmt.Errorf("antigravity kv aicode strip: read snapshot: %w", errGet)
	}
	if found && ojson.GetBytes(previous, "version").Int() >= version {
		return nil
	}
	var doc *ojson.Doc
	if pending.catalogDenied || !found || len(previous) == 0 || !ojson.ValidBytes(previous) || !ojson.ParseBytes(previous).IsObject() {
		// Persist an authoritative stripped tombstone snapshot at version so older
		// in-flight publications (version < this revocation) are rejected by CAS.
		doc = ojson.NewDocString("{}")
		if errSet := doc.Set("scope", scope); errSet != nil {
			return fmt.Errorf("antigravity kv aicode strip: set scope: %w", errSet)
		}
		models := fallbackModels
		if pending.catalogDenied || models == nil {
			models = make(map[string]string)
		}
		if pending.catalogDenied {
			if errSet := doc.Set("catalogDenied", true); errSet != nil {
				return fmt.Errorf("antigravity kv aicode strip: set catalog denial: %w", errSet)
			}
		}
		if errSet := doc.Set("models", models); errSet != nil {
			return fmt.Errorf("antigravity kv aicode strip: set models: %w", errSet)
		}
	} else {
		doc = ojson.NewDoc(previous)
		if ojson.GetBytes(previous, "scope").Str != scope {
			if errSet := doc.Set("scope", scope); errSet != nil {
				return fmt.Errorf("antigravity kv aicode strip: set scope: %w", errSet)
			}
		}
		if !ojson.GetBytes(previous, "models").IsObject() {
			models := fallbackModels
			if models == nil {
				models = make(map[string]string)
			}
			if errSet := doc.Set("models", models); errSet != nil {
				return fmt.Errorf("antigravity kv aicode strip: set models: %w", errSet)
			}
		}
	}
	if errSet := doc.Set("version", version); errSet != nil {
		return fmt.Errorf("antigravity kv aicode strip: set version: %w", errSet)
	}
	if trimmedRouteFP := strings.TrimSpace(routeFP); trimmedRouteFP != "" {
		if errSet := doc.Set("routeFingerprint", trimmedRouteFP); errSet != nil {
			return fmt.Errorf("antigravity kv aicode strip: set routeFingerprint: %w", errSet)
		}
	}
	for _, field := range []string{
		"aicodeExperiences",
		"aicodeSurfaceConfig",
		"aicodeUserTier",
		"aicodeUserTierEndpoint",
		"aicodeExperimentFlags",
		"aicodeFlagsLoaded",
	} {
		_ = doc.Delete(field)
	}
	payload := doc.Bytes()
	if len(payload) > antigravityModelEnumMaxSnapshotBytes {
		return fmt.Errorf("antigravity kv aicode strip: snapshot exceeds max size (%d > %d bytes)", len(payload), antigravityModelEnumMaxSnapshotBytes)
	}
	swapped, errSwap := store.KVCompareAndSwap(ctx, key, previous, found, payload, antigravityModelEnumTTL)
	if errSwap != nil {
		return fmt.Errorf("antigravity kv aicode strip: compare-and-swap: %w", errSwap)
	}
	if !swapped {
		return fmt.Errorf("antigravity kv aicode strip: compare-and-swap conflict")
	}
	return nil
}

func (r *Runtime) retryPendingAntigravityKVAICodeStrip(ctx context.Context, authID, cacheKey string, entry antigravityCapabilityCacheEntry) bool {
	pending := entry.pendingAICodeKVStrip
	if pending == nil {
		return true
	}
	if errStrip := r.revokeAntigravityKV(ctx, authID, pending); errStrip != nil {
		if ctx == nil || ctx.Err() == nil {
			log.Warnf("antigravity kv aicode strip failed for auth %s (will retry): %v", authID, errStrip)
		}
		return false
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	current := antigravityCapabilityCache[cacheKey]
	if current.pendingAICodeKVStrip == pending {
		current.pendingAICodeKVStrip = nil
		if current.aicodeMetadataRevoked && pending.version > current.revokedKVVersion {
			current.revokedKVVersion = pending.version
		}
		if pending.version > current.kvVersion {
			current.kvVersion = pending.version
		}
		antigravityCapabilityCache[cacheKey] = current
	}
	return true
}

func parseAntigravityKVModelCapabilityExtensions(snapshot ojson.Result) (map[string]struct{}, map[string]string) {
	var midConv map[string]struct{}
	if midRes := snapshot.Get("midConversationDeveloperInstructionsModelIds"); midRes.IsArray() {
		for _, item := range midRes.Array() {
			if item.Type == ojson.String {
				if norm := normalizeAntigravityFetchedModelID(item.Str); norm != "" {
					if midConv == nil {
						midConv = make(map[string]struct{})
					}
					midConv[norm] = struct{}{}
				}
			}
		}
	}
	var thinkingLevels map[string]string
	if lvlRes := snapshot.Get("modelThinkingLevels"); lvlRes.IsObject() {
		lvlRes.ForEach(func(k, v ojson.Result) bool {
			if v.Type == ojson.String {
				normKey := normalizeAntigravityFetchedModelID(k.Str)
				normVal := normalizeAntigravityThinkingLevel(v.Str)
				if normKey != "" && normVal != "" {
					if thinkingLevels == nil {
						thinkingLevels = make(map[string]string)
					}
					thinkingLevels[strings.Clone(normKey)] = strings.Clone(normVal)
				}
			}
			return true
		})
	}
	return midConv, thinkingLevels
}

func sortedAntigravityModelIDSlice(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for id := range set {
		if norm := normalizeAntigravityFetchedModelID(id); norm != "" {
			out = append(out, norm)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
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
		catalogDenied:    snapshot.Get("catalogDenied").Type == ojson.True,
	}
}

func (r *Runtime) lookupAntigravityKVAICodeMetadata(ctx context.Context, auth *coreauth.Auth) (meta antigravityAICodeCatalogMetadata, version int64, matched bool, kvActive bool) {
	if r == nil || auth == nil || auth.ID == "" {
		return antigravityAICodeCatalogMetadata{}, 0, false, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return antigravityAICodeCatalogMetadata{}, 0, false, false
	}
	scope := antigravityModelEnumScopeForMode(auth, resolveAntigravityAICodeMode(r.Config()))
	if scope == "" {
		return antigravityAICodeCatalogMetadata{}, 0, false, false
	}
	store, errStore := r.kvStore()
	if errStore != nil {
		return antigravityAICodeCatalogMetadata{}, 0, false, false
	}
	key := antigravityModelEnumKVKey(auth.ID, scope)
	raw, found, errGet := store.KVGet(ctx, key)
	if errGet != nil || !found || len(raw) == 0 || len(raw) > antigravityModelEnumMaxSnapshotBytes || !ojson.ValidBytes(raw) {
		return antigravityAICodeCatalogMetadata{}, 0, false, true
	}
	root := ojson.ParseBytes(raw)
	if !root.IsObject() || root.Get("scope").Str != scope || !root.Get("models").IsObject() {
		return antigravityAICodeCatalogMetadata{}, 0, false, true
	}
	return parseAntigravityAICodeMetadataFromOJSON(root), root.Get("version").Int(), true, true
}

func (r *Runtime) refreshAntigravityCachedAICodeFromKV(cacheKey, activeGrantFP, expectedRouteFP, expectedSnapshotRouteFP string, expectedRevision uint64, kvVersion int64, meta antigravityAICodeCatalogMetadata) {
	if cacheKey == "" || meta.isEmpty() {
		return
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	current, exists := antigravityCapabilityCache[cacheKey]
	if !exists || current.hints.revision != expectedRevision || current.pendingAICodeKVStrip != nil || current.pendingEnum != nil {
		return
	}
	if current.kvVersion > 0 && kvVersion <= current.kvVersion {
		return
	}
	if current.aicodeMetadataRevoked && kvVersion <= current.revokedKVVersion {
		return
	}
	if strings.TrimSpace(current.hints.grantFingerprint) != activeGrantFP ||
		strings.TrimSpace(current.hints.routeFingerprint) != expectedRouteFP ||
		(current.snapshotRouteFingerprint != "" && current.snapshotRouteFingerprint != expectedSnapshotRouteFP) {
		return
	}
	current.hints.applyAICodeMetadata(meta)
	current.hints.aicodeKVVersion = kvVersion
	current.aicodeUnconfirmed = false
	current.aicodeMetadataRevoked = false
	current.revokedFromKV = false
	current.revokedKVVersion = 0
	current.revocationExpectedHints = nil
	current.revocationExpectedRevision = 0
	if kvVersion > current.kvVersion {
		current.kvVersion = kvVersion
	}
	current.hydratedFromPersisted = true
	if expectedSnapshotRouteFP != "" {
		current.snapshotRouteFingerprint = expectedSnapshotRouteFP
	}
	// Advance revision and mark persistedRevision current so any older queued
	// revocation strip write-back immediately fails its revision guard.
	newRevision := antigravityProbeSequence.Add(1)
	if current.appliedRevision == expectedRevision {
		current.appliedRevision = newRevision
	}
	current.hints.revision = newRevision
	current.persistedRevision = newRevision
	antigravityCapabilityCache[cacheKey] = current
}

func (r *Runtime) revokeAntigravityCachedAICodeFromKV(ctx context.Context, auth *coreauth.Auth, cacheKey, endpoint, activeGrantFP, expectedRouteFP, expectedSnapshotRouteFP string, kvVersion int64) {
	if r == nil || cacheKey == "" {
		return
	}
	var (
		shouldPersist    bool
		persistHints     antigravityModelCapabilityHints
		expectedPreStrip *antigravityModelCapabilityHints
	)
	func() {
		antigravityCapabilityMu.Lock()
		defer antigravityCapabilityMu.Unlock()
		current, exists := antigravityCapabilityCache[cacheKey]
		if !exists || current.pendingAICodeKVStrip != nil || current.pendingEnum != nil {
			return
		}
		if strings.TrimSpace(current.hints.grantFingerprint) != activeGrantFP ||
			strings.TrimSpace(current.hints.routeFingerprint) != expectedRouteFP ||
			(current.snapshotRouteFingerprint != "" && current.snapshotRouteFingerprint != expectedSnapshotRouteFP) {
			return
		}
		newerRevocation := kvVersion > current.kvVersion || (current.aicodeMetadataRevoked && kvVersion > current.revokedKVVersion)
		if !newerRevocation {
			return
		}
		preStrip := current.hints.clone()
		stripped := current.hints.clearAICodeMetadata()
		current.aicodeUnconfirmed = false
		current.aicodeMetadataRevoked = true
		current.revokedFromKV = true
		if kvVersion > current.revokedKVVersion {
			current.revokedKVVersion = kvVersion
		}
		if kvVersion > current.kvVersion {
			current.kvVersion = kvVersion
		}
		if trimmedSnapshotFP := strings.TrimSpace(expectedSnapshotRouteFP); trimmedSnapshotFP != "" {
			current.snapshotRouteFingerprint = trimmedSnapshotFP
		}
		oldRevision := current.hints.revision
		newRevision := antigravityProbeSequence.Add(1)
		current.hints.revision = newRevision
		if current.appliedRevision == oldRevision {
			current.appliedRevision = newRevision
		}
		if stripped {
			preStripCopy := preStrip.clone()
			current.revocationExpectedHints = &preStripCopy
			current.revocationExpectedRevision = newRevision
		} else if current.persistedRevision < oldRevision &&
			current.revocationExpectedHints != nil &&
			current.revocationExpectedRevision == oldRevision {
			current.revocationExpectedRevision = newRevision
		} else {
			current.revocationExpectedHints = nil
			current.revocationExpectedRevision = 0
		}
		if (stripped || current.persistedRevision < oldRevision) && current.hints.ModelIDs != nil {
			shouldPersist = true
			persistHints = current.hints.clone()
			if current.revocationExpectedHints != nil && current.revocationExpectedRevision == newRevision {
				expectedCopy := current.revocationExpectedHints.clone()
				expectedPreStrip = &expectedCopy
			}
		} else if current.persistedRevision == oldRevision {
			current.persistedRevision = newRevision
		}
		antigravityCapabilityCache[cacheKey] = current
	}()
	if shouldPersist && auth != nil {
		r.queueAntigravityHintPersistenceWithExpected(context.WithoutCancel(ctx), auth, cacheKey, endpoint, persistHints, expectedPreStrip)
	}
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
	if antigravityCatalogKnownDenied(probeAuth, cfg, aicodeMode) {
		return nil, false
	}
	expectedSnapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(probeAuth, aicodeMode)
	proxyURL := r.antigravityModelFetchProxyURLWithConfig(probeAuth, cfg)
	userAgent := resolveAntigravityModelUserAgent(probeAuth)
	expectedRouteFP := antigravityCapabilityRouteFingerprintWithAICode(probeAuth, proxyURL, userAgent, aicodeMode)
	cacheKey := r.antigravityCapabilityKeyForRoute(probeAuth, effectiveAntigravityV1InternalEndpoint(probeAuth), proxyURL, userAgent, aicodeMode)

	// 1. Check in-memory capability cache.
	enumScope := antigravityModelEnumScopeForMode(probeAuth, aicodeMode)
	antigravityCapabilityMu.RLock()
	entry, exists := antigravityCapabilityCache[cacheKey]
	antigravityCapabilityMu.RUnlock()
	var hydratedFlags map[string]bool
	var hasHydratedFlags bool
	var entryRevoked bool
	var allowKVSupersedeRevocation bool
	var revokedKVVersion int64
	var entryKVVersion int64
	var entryRevision uint64
	if exists {
		if entry.pendingAICodeKVStrip != nil &&
			entry.pendingAICodeKVStrip.scope == enumScope &&
			(entry.pendingAICodeKVStrip.routeFingerprint == "" || entry.pendingAICodeKVStrip.routeFingerprint == expectedSnapshotRouteFP) {
			return nil, false
		}
		grantRouteMatch := strings.TrimSpace(entry.hints.grantFingerprint) == activeGrantFP &&
			strings.TrimSpace(entry.hints.routeFingerprint) == expectedRouteFP &&
			(entry.snapshotRouteFingerprint == "" || entry.snapshotRouteFingerprint == expectedSnapshotRouteFP)
		if grantRouteMatch {
			if entry.aicodeMetadataRevoked {
				if entry.pendingEnum != nil {
					return nil, false
				}
				if !entry.revokedFromKV && !entry.hydratedFromPersisted && entry.revokedKVVersion <= 0 {
					return nil, false
				}
				entryRevoked = true
				allowKVSupersedeRevocation = true
				revokedKVVersion = entry.revokedKVVersion
				entryKVVersion = entry.kvVersion
				entryRevision = entry.hints.revision
			} else if entry.pendingEnum != nil || entry.aicodeUnconfirmed {
				// Unconfirmed AICode metadata must not be treated as finalized prior to KV reconciliation.
			} else if entry.hints.AICodeFlagsLoaded {
				if !entry.hydratedFromPersisted {
					return maps.Clone(entry.hints.AICodeExperimentFlags), true
				}
				hydratedFlags = maps.Clone(entry.hints.AICodeExperimentFlags)
				hasHydratedFlags = true
				entryKVVersion = entry.kvVersion
				entryRevision = entry.hints.revision
			} else if entry.hydratedFromPersisted {
				entryKVVersion = entry.kvVersion
				entryRevision = entry.hints.revision
			}
		}
	}

	// 2. Check shared KV snapshot (scope isolates auth ID, identity version, endpoint, and grant).
	if meta, kvVersion, matched, kvActive := r.lookupAntigravityKVAICodeMetadata(ctx, probeAuth); matched {
		if strings.TrimSpace(meta.RouteFingerprint) == expectedSnapshotRouteFP {
			if meta.FlagsLoaded {
				if !allowKVSupersedeRevocation || kvVersion > revokedKVVersion {
					if allowKVSupersedeRevocation || (hasHydratedFlags && kvVersion > entryKVVersion) {
						r.refreshAntigravityCachedAICodeFromKV(cacheKey, activeGrantFP, expectedRouteFP, expectedSnapshotRouteFP, entryRevision, kvVersion, meta)
					}
					return maps.Clone(meta.ExperimentFlags), true
				}
				return nil, false
			}
			if kvActive {
				endpoint := effectiveAntigravityV1InternalEndpoint(probeAuth)
				if meta.catalogDenied && kvVersion > 0 {
					r.applyAntigravityKVCatalogDenial(ctx, probeAuth, endpoint, cacheKey, expectedRouteFP, expectedSnapshotRouteFP, enumScope, activeGrantFP, aicodeMode, kvVersion)
				} else if meta.isEmpty() {
					r.revokeAntigravityCachedAICodeFromKV(ctx, probeAuth, cacheKey, endpoint, activeGrantFP, expectedRouteFP, expectedSnapshotRouteFP, kvVersion)
				}
				return nil, false
			}
		}
	}

	if entryRevoked {
		// Never fall back to persisted credential metadata after a verified revocation.
		return nil, false
	}

	// 2b. When KV has no matching same-route snapshot (e.g. KV disabled or snapshot missing),
	// serve persisted-hydrated in-memory flags if available.
	if hasHydratedFlags {
		return hydratedFlags, true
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
