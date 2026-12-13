package home

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	moegojson "github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	agauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

// AntigravityRequestUserAgent returns the Antigravity Hub User-Agent using
// Home's Hub 2.39.0 floor (cl=1038497264) so OAuth and probe requests stay
// aligned even when go.mod pins an older SDK release.
func AntigravityRequestUserAgent(configured string) string {
	return defaultAntigravityModelUserAgent(configured)
}

var (
	// ErrAntigravityAICodeScopeInsufficient indicates the credential cannot mint
	// a downscoped auth/aicode token due to missing refresh_token, missing scope,
	// or an active scope-insufficient cooldown.
	ErrAntigravityAICodeScopeInsufficient = errors.New("antigravity aicode scope insufficient")

	// ErrInvalidAntigravityAICodeToken indicates a successful exchange without
	// a usable access token or lifetime, not an authorization denial.
	ErrInvalidAntigravityAICodeToken = errors.New("aicode token exchange returned an invalid access token or lifetime")

	// ErrAntigravityAICodePolicyDenied marks an explicit upstream refusal.
	ErrAntigravityAICodePolicyDenied = errors.New("aicode token denied by upstream policy")

	// ErrAntigravityAICodeAuthNotFound indicates the requested auth_index does not
	// resolve to an active Antigravity credential.
	ErrAntigravityAICodeAuthNotFound = errors.New("antigravity aicode auth not found")

	// ErrAntigravityAICodeAuthMismatch indicates the credential currently stored at
	// auth_index no longer matches the dispatched grant identity or observed access token.
	ErrAntigravityAICodeAuthMismatch = errors.New("antigravity aicode credential mismatch")
)

const (
	antigravityCapabilityCacheTTL  = registry.ModelsRefreshInterval
	antigravityCapabilityRetryBase = time.Minute
	antigravityCapabilityRetryMax  = 30 * time.Minute
	antigravityRefreshScanInterval = time.Minute
	antigravityProbeMaxWorkers     = 4
)

type antigravityAICodeKVStripPending struct {
	scope            string
	routeFingerprint string
	version          int64
	models           map[string]string
	catalogDenied    bool
}

type antigravityCapabilityCacheEntry struct {
	hints                      antigravityModelCapabilityHints
	expiresAt                  time.Time
	lastUsed                   time.Time
	probeRevision              uint64
	appliedRevision            uint64
	persistedRevision          uint64
	snapshotRouteFingerprint   string
	pending                    bool
	pendingEnum                *antigravityModelEnumPublication
	pendingAICodeKVStrip       *antigravityAICodeKVStripPending
	aicodeUnconfirmed          bool
	aicodeMetadataRevoked      bool
	hydratedFromPersisted      bool
	revokedFromKV              bool
	revokedKVVersion           int64
	kvVersion                  int64
	revocationExpectedHints    *antigravityModelCapabilityHints
	revocationExpectedRevision uint64
}

type antigravityAICodeProbeTokenEntry struct {
	accessToken string
	expiresAt   time.Time
	cooldownGen uint64
}

type antigravityAICodeProbeOutcome int

const (
	antigravityAICodeProbeSkipped antigravityAICodeProbeOutcome = iota
	antigravityAICodeProbeSuccess
	antigravityAICodeProbeTransientError
	antigravityAICodeProbeScopeCooldown
	antigravityAICodeProbeCatalogInvalid
	antigravityAICodeProbeUnsupported
	antigravityAICodeProbeStrictDenial
)

type antigravityAICodeLicenseOutcome int

const (
	antigravityAICodeLicenseNotAttempted antigravityAICodeLicenseOutcome = iota
	antigravityAICodeLicenseSuccess
	antigravityAICodeLicenseTransientError
)

type antigravityFailureState struct {
	failures    uint8
	lastFailure time.Time
	nextRetry   time.Time
}

func nextAntigravityFailure(previous antigravityFailureState, now time.Time, randomInt64N func(int64) int64) antigravityFailureState {
	if now.Sub(previous.lastFailure) > 2*antigravityCapabilityCacheTTL {
		previous.failures = 0
	}
	failures := min(previous.failures, 4) + 1
	window := min(2*antigravityCapabilityRetryBase<<(failures-1), antigravityCapabilityRetryMax)
	half := window / 2
	delay := half + time.Duration(randomInt64N(int64(half)+1))
	return antigravityFailureState{failures: failures, lastFailure: now, nextRetry: now.Add(delay)}
}

var (
	antigravityNowFunc                     = time.Now
	antigravityModelUserAgent              = defaultAntigravityModelUserAgent
	antigravityCapabilityMu                sync.RWMutex
	antigravityCapabilityCache             = make(map[string]antigravityCapabilityCacheEntry)
	antigravityAuthFailureCache            = make(map[string]antigravityFailureState)
	antigravityPendingGrantVerification    = make(map[string]string)
	antigravityCapabilityGroup             singleflight.Group
	antigravityProbeSequence               atomic.Uint64
	antigravityProbeSlots                  = make(chan struct{}, antigravityProbeMaxWorkers)
	antigravityAICodeMu                    sync.Mutex
	antigravityAICodeTokenCache            = make(map[string]antigravityAICodeProbeTokenEntry)
	antigravityAICodeTokenGroup            = &singleflight.Group{}
	antigravityAICodeTokenWaiterJoinedHook atomic.Pointer[func(string)]
	antigravityPersistBeforeCoreMutateHook atomic.Pointer[func(string)]
)

func init() {
	agauth.DefaultAICodeCooldown().RegisterEvictHook(func(grantKey string) {
		antigravityAICodeMu.Lock()
		delete(antigravityAICodeTokenCache, grantKey)
		antigravityAICodeMu.Unlock()
	})
}

type antigravityModelCapabilityHints struct {
	WebSearchModelIDs map[string]struct{}
	// Nil means unknown; an empty non-nil set is an authoritative empty catalog.
	ModelIDs       map[string]struct{}
	modelEnumScope string
	revision       uint64

	// DeprecatedModelReroutes maps normalized deprecated model IDs to replacement model IDs.
	DeprecatedModelReroutes map[string]string
	// DeprecatedModelEnums maps normalized deprecated model IDs to replacement model enum strings.
	DeprecatedModelEnums map[string]string

	// ModelDetails capability sets parsed from v1internal and v1alpha responses.
	AdaptiveThinkingModelIDs                     map[string]struct{}
	ThoughtCirculationModelIDs                   map[string]struct{}
	DeferredToolLoadingModelIDs                  map[string]struct{}
	MidConversationDeveloperInstructionsModelIDs map[string]struct{}
	ModelThinkingLevels                          map[string]string
	TieredModelIDs                               antigravityTieredModelIDs

	// Descriptors and explicit denials come only from a successful catalog probe.
	catalogModels       map[string]*ModelInfo
	unavailableModelIDs map[string]struct{}

	// AICode v1alpha control-plane metadata.
	AICodeExperiences      map[string]string
	AICodeSurfaceConfig    *antigravityAICodeSurfaceConfig
	AICodeUserTier         string
	AICodeUserTierEndpoint string
	AICodeExperimentFlags  map[string]bool
	AICodeFlagsLoaded      bool
	aicodeKVVersion        int64

	routeFingerprint string
	grantFingerprint string

	// Catalog fields are only retained for the pending KV publication.
	catalogEndpoint   string
	modelEnums        map[string]string
	thinkingGroups    map[string]map[string]int
	thinkingWebSearch map[string]bool
}

func (h antigravityModelCapabilityHints) clone() antigravityModelCapabilityHints {
	return antigravityModelCapabilityHints{
		WebSearchModelIDs:           maps.Clone(h.WebSearchModelIDs),
		ModelIDs:                    maps.Clone(h.ModelIDs),
		modelEnumScope:              h.modelEnumScope,
		catalogEndpoint:             h.catalogEndpoint,
		revision:                    h.revision,
		DeprecatedModelReroutes:     maps.Clone(h.DeprecatedModelReroutes),
		DeprecatedModelEnums:        maps.Clone(h.DeprecatedModelEnums),
		AdaptiveThinkingModelIDs:    maps.Clone(h.AdaptiveThinkingModelIDs),
		ThoughtCirculationModelIDs:  maps.Clone(h.ThoughtCirculationModelIDs),
		DeferredToolLoadingModelIDs: maps.Clone(h.DeferredToolLoadingModelIDs),
		MidConversationDeveloperInstructionsModelIDs: maps.Clone(h.MidConversationDeveloperInstructionsModelIDs),
		ModelThinkingLevels:                          maps.Clone(h.ModelThinkingLevels),
		TieredModelIDs:                               h.TieredModelIDs.clone(),
		catalogModels:                                maps.Clone(h.catalogModels),
		unavailableModelIDs:                          maps.Clone(h.unavailableModelIDs),
		AICodeExperiences:                            maps.Clone(h.AICodeExperiences),
		AICodeSurfaceConfig:                          h.AICodeSurfaceConfig.clone(),
		AICodeUserTier:                               strings.Clone(h.AICodeUserTier),
		AICodeUserTierEndpoint:                       strings.Clone(h.AICodeUserTierEndpoint),
		AICodeExperimentFlags:                        maps.Clone(h.AICodeExperimentFlags),
		AICodeFlagsLoaded:                            h.AICodeFlagsLoaded,
		aicodeKVVersion:                              h.aicodeKVVersion,
		routeFingerprint:                             strings.Clone(h.routeFingerprint),
		grantFingerprint:                             strings.Clone(h.grantFingerprint),
	}
}

func (h antigravityModelCapabilityHints) hasAICodeMetadata() bool {
	return h.AICodeFlagsLoaded ||
		len(h.AICodeExperiences) > 0 ||
		!h.AICodeSurfaceConfig.isEmpty() ||
		strings.TrimSpace(h.AICodeUserTier) != "" ||
		len(h.AICodeExperimentFlags) > 0
}

func (h *antigravityModelCapabilityHints) clearAICodeMetadata() bool {
	if h == nil {
		return false
	}
	cleared := h.hasAICodeMetadata() || strings.TrimSpace(h.AICodeUserTierEndpoint) != ""
	h.AICodeExperiences = nil
	h.AICodeSurfaceConfig = nil
	h.AICodeUserTier = ""
	h.AICodeUserTierEndpoint = ""
	h.AICodeExperimentFlags = nil
	h.AICodeFlagsLoaded = false
	h.aicodeKVVersion = 0
	return cleared
}

func (h *antigravityModelCapabilityHints) applyAICodeMetadata(meta antigravityAICodeCatalogMetadata) {
	if h == nil {
		return
	}
	norm := normalizeAntigravityAICodeCatalogMetadata(&meta)
	h.AICodeExperiences = maps.Clone(norm.Experiences)
	h.AICodeSurfaceConfig = norm.SurfaceConfig.clone()
	h.AICodeUserTier = strings.Clone(norm.UserTier)
	h.AICodeUserTierEndpoint = strings.Clone(norm.UserTierEndpoint)
	h.AICodeExperimentFlags = maps.Clone(norm.ExperimentFlags)
	h.AICodeFlagsLoaded = norm.FlagsLoaded
}

func (h antigravityModelCapabilityHints) resolveDeprecatedModel(modelID string) (newModelID, newModelEnum string, ok bool) {
	startNorm := normalizeAntigravityFetchedModelID(modelID)
	if startNorm == "" || len(h.DeprecatedModelReroutes) == 0 {
		return "", "", false
	}
	currentNorm := startNorm
	visited := map[string]struct{}{startNorm: {}}
	resolvedID := ""
	resolvedEnum := ""
	for {
		target, exists := h.DeprecatedModelReroutes[currentNorm]
		if !exists {
			break
		}
		target = strings.TrimSpace(target)
		targetNorm := normalizeAntigravityFetchedModelID(target)
		if targetNorm == "" {
			return "", "", false
		}
		if _, seen := visited[targetNorm]; seen {
			return "", "", false
		}
		visited[targetNorm] = struct{}{}
		resolvedID = strings.Clone(target)
		if enum := strings.TrimSpace(h.DeprecatedModelEnums[currentNorm]); enum != "" {
			resolvedEnum = strings.Clone(enum)
		} else {
			resolvedEnum = ""
		}
		currentNorm = targetNorm
	}
	if resolvedID == "" {
		return "", "", false
	}
	if resolvedEnum == "" && len(h.modelEnums) > 0 {
		if enum := strings.TrimSpace(h.modelEnums[resolvedID]); enum != "" {
			resolvedEnum = strings.Clone(enum)
		} else if enumNorm := strings.TrimSpace(h.modelEnums[currentNorm]); enumNorm != "" {
			resolvedEnum = strings.Clone(enumNorm)
		}
	}
	return resolvedID, resolvedEnum, true
}

type antigravityModelRefreshRequest struct {
	ctx      context.Context
	auth     *coreauth.Auth
	provider string
}

type antigravityHintPersistRequest struct {
	ctx                    context.Context
	auth                   *coreauth.Auth
	routeKey               string
	endpoint               string
	hints                  antigravityModelCapabilityHints
	revocationWriteBack    bool
	revocationKVVersion    int64
	expectedPersistedHints *antigravityModelCapabilityHints
	cancel                 context.CancelFunc
}

func sanitizedAntigravityCapabilityHints(entry antigravityCapabilityCacheEntry) antigravityModelCapabilityHints {
	out := entry.hints.clone()
	if entry.pendingEnum != nil || entry.pendingAICodeKVStrip != nil || entry.aicodeUnconfirmed {
		_ = out.clearAICodeMetadata()
	}
	return out
}

type antigravityAccountProbe struct {
	auth      *coreauth.Auth
	routeKey  string
	flightKey string
	token     string
	cancel    context.CancelFunc
}

func resetAntigravityCapabilityCache() {
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache = make(map[string]antigravityCapabilityCacheEntry)
	antigravityAuthFailureCache = make(map[string]antigravityFailureState)
	antigravityPendingGrantVerification = make(map[string]string)
	antigravityCapabilityMu.Unlock()
	resetAntigravityAICodeProbeCaches()
}

func antigravityPendingGrantAuthID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return strings.TrimSpace(auth.ID)
}

func markAntigravityPendingGrantVerificationLocked(authID, grantFP string) {
	id := strings.TrimSpace(authID)
	if id == "" {
		return
	}
	fp := strings.TrimSpace(grantFP)
	if existing, ok := antigravityPendingGrantVerification[id]; ok && fp == "" && existing != "" {
		return
	}
	antigravityPendingGrantVerification[id] = fp
}

func clearAntigravityPendingGrantVerificationLocked(authID, grantFP string) {
	id := strings.TrimSpace(authID)
	if id == "" {
		return
	}
	if pendingFP, ok := antigravityPendingGrantVerification[id]; ok {
		if pendingFP == "" || grantFP == "" || pendingFP == strings.TrimSpace(grantFP) {
			delete(antigravityPendingGrantVerification, id)
		}
	}
}

func clearAntigravityPendingGrantVerification(authID string) {
	id := strings.TrimSpace(authID)
	if id == "" {
		return
	}
	antigravityCapabilityMu.Lock()
	delete(antigravityPendingGrantVerification, id)
	antigravityCapabilityMu.Unlock()
}

func currentAntigravityAICodeTokenGroup() *singleflight.Group {
	antigravityAICodeMu.Lock()
	defer antigravityAICodeMu.Unlock()
	if antigravityAICodeTokenGroup == nil {
		antigravityAICodeTokenGroup = &singleflight.Group{}
	}
	return antigravityAICodeTokenGroup
}

func resetAntigravityAICodeProbeCaches() {
	agauth.ResetAICodeCooldownForTest()
	antigravityAICodeMu.Lock()
	antigravityAICodeTokenCache = make(map[string]antigravityAICodeProbeTokenEntry)
	antigravityAICodeTokenGroup = &singleflight.Group{}
	antigravityAICodeMu.Unlock()
}

func extractAntigravityRefreshToken(auth *coreauth.Auth) string {
	if auth == nil || auth.Metadata == nil || auth.AuthKind() == coreauth.AuthKindAPIKey {
		return ""
	}
	for _, key := range []string{"refresh_token", "refreshToken"} {
		if raw, ok := auth.Metadata[key].(string); ok {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				return trimmed
			}
		}
	}
	for _, nestedKey := range []string{"token", "Token"} {
		raw, ok := auth.Metadata[nestedKey]
		if !ok || raw == nil {
			continue
		}
		switch tokenMap := raw.(type) {
		case map[string]any:
			for _, key := range []string{"refresh_token", "refreshToken"} {
				if v, okStr := tokenMap[key].(string); okStr {
					if trimmed := strings.TrimSpace(v); trimmed != "" {
						return trimmed
					}
				}
			}
		case map[string]string:
			for _, key := range []string{"refresh_token", "refreshToken"} {
				if trimmed := strings.TrimSpace(tokenMap[key]); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func resolveAntigravityAICodeMode(cfg *config.Config) string {
	if envVal := strings.TrimSpace(os.Getenv("USE_AICODE")); envVal != "" {
		if b, errParse := strconv.ParseBool(envVal); errParse == nil {
			if b {
				return config.AntigravityAICodeEndpointModeV1Alpha
			}
			return config.AntigravityAICodeEndpointModeV1Internal
		}
	}
	if cfg != nil {
		switch strings.ToLower(strings.TrimSpace(cfg.Antigravity.AICodeEndpointMode)) {
		case config.AntigravityAICodeEndpointModeAuto:
			return config.AntigravityAICodeEndpointModeAuto
		case config.AntigravityAICodeEndpointModeV1Alpha:
			return config.AntigravityAICodeEndpointModeV1Alpha
		}
	}
	return config.AntigravityAICodeEndpointModeV1Internal
}

// antigravityAdminEndpointCandidates keeps credential metadata out of the bearer destination.
func antigravityAdminEndpointCandidates(auth *coreauth.Auth, keys ...string) []string {
	if auth == nil {
		return nil
	}
	var out []string
	for _, key := range keys {
		for raw := range strings.SplitSeq(auth.Attributes[key], ",") {
			if endpoint := normalizeAntigravityAdminEndpoint(raw); endpoint != "" && !slices.Contains(out, endpoint) {
				out = append(out, endpoint)
			}
		}
	}
	return out
}

func resolveAntigravityCustomAICodeBaseURL(auth *coreauth.Auth) (string, bool) {
	for _, endpoint := range antigravityAdminEndpointCandidates(auth, "base_url", "baseUrl", "base_urls", "baseUrls") {
		if validated, ok := validateAntigravityCustomAICodeBaseURL(endpoint); ok {
			return validated, true
		}
	}
	return "", false
}

func resolveAntigravityExplicitAICodeBaseURL(auth *coreauth.Auth) (baseURL string, explicit bool) {
	if endpoint := normalizeAntigravityAdminEndpoint(os.Getenv("AICODE_ENDPOINT_URL")); endpoint != "" {
		return endpoint, true
	}
	return resolveAntigravityCustomAICodeBaseURL(auth)
}

func resolveAntigravityAICodeProbeBaseURL(auth *coreauth.Auth) (baseURL string, hasExplicitBaseURL bool) {
	if explicitBase, explicit := resolveAntigravityExplicitAICodeBaseURL(auth); explicit {
		return explicitBase, true
	}
	return strings.TrimRight(strings.TrimSpace(antigravityAICodeProdEndpoint), "/"), false
}

func effectiveAntigravityV1InternalBaseURLs(auth *coreauth.Auth) []string {
	aicodeTargetURL, _ := resolveAntigravityAICodeProbeBaseURL(auth)
	filtered := filterAntigravityNonAICodeBaseURLs(antigravityModelBaseURLs(auth), aicodeTargetURL, antigravityModelDefaultBaseURL)
	if len(filtered) > 0 {
		return filtered
	}
	return []string{strings.TrimRight(strings.TrimSpace(antigravityModelDefaultBaseURL), "/")}
}

func effectiveAntigravityV1InternalEndpoint(auth *coreauth.Auth) string {
	if urls := effectiveAntigravityV1InternalBaseURLs(auth); len(urls) > 0 {
		return urls[0]
	}
	return strings.TrimRight(strings.TrimSpace(antigravityModelDefaultBaseURL), "/")
}

func antigravitySnapshotRouteFingerprintForMode(auth *coreauth.Auth, aicodeMode string) string {
	mode := strings.TrimSpace(aicodeMode)
	if mode == "" {
		mode = config.AntigravityAICodeEndpointModeV1Internal
	}
	if mode == config.AntigravityAICodeEndpointModeV1Internal {
		sum := sha256.Sum256([]byte(fmt.Sprintf("mode=%q", mode)))
		return fmt.Sprintf("%x", sum)
	}
	explicitBase, explicit := resolveAntigravityExplicitAICodeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeQuotaProject(auth)
	sum := sha256.Sum256([]byte(fmt.Sprintf("mode=%q|base=%q|explicit=%t|quota=%q", mode, explicitBase, explicit, quotaProject)))
	return fmt.Sprintf("%x", sum)
}

func antigravityCapabilityRouteFingerprint(proxyURL, userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q/%q", strings.TrimSpace(proxyURL), userAgent)))
	return fmt.Sprintf("%x", sum)
}

func antigravityCapabilityRouteFingerprintWithAICode(auth *coreauth.Auth, proxyURL, userAgent, aicodeMode string) string {
	if aicodeMode == "" || aicodeMode == config.AntigravityAICodeEndpointModeV1Internal {
		return antigravityCapabilityRouteFingerprint(proxyURL, userAgent)
	}
	aicodeBaseURL, explicit := resolveAntigravityAICodeProbeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeQuotaProject(auth)
	return antigravityCapabilityRouteFingerprint(fmt.Sprintf("%s|aicode=%s|%s|%t|%s", proxyURL, aicodeMode, aicodeBaseURL, explicit, quotaProject), userAgent)
}

func isCrossRouteAICodePersistedHints(persisted antigravityModelCapabilityHints, expectedRouteFP, aicodeMode string) bool {
	persistedRouteFP := strings.TrimSpace(persisted.routeFingerprint)
	expectedRouteFP = strings.TrimSpace(expectedRouteFP)
	if persistedRouteFP == "" || expectedRouteFP == "" || persistedRouteFP == expectedRouteFP {
		return false
	}
	isAICodeActive := aicodeMode != "" && aicodeMode != config.AntigravityAICodeEndpointModeV1Internal
	return isAICodeActive || persisted.hasAICodeMetadata()
}

func hasExplicitAntigravityAICodeScopeDenial(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	if value, exists := auth.Metadata["aicode_scope_granted"]; exists {
		granted, _ := value.(bool)
		return !granted
	}
	return false
}

func antigravityCatalogKnownDenied(auth *coreauth.Auth, cfg *config.Config, mode string) bool {
	if auth == nil || (mode != config.AntigravityAICodeEndpointModeAuto && mode != config.AntigravityAICodeEndpointModeV1Alpha) {
		return false
	}
	if skipAntigravityAICodeProbeForTOS(auth, cfg) || hasExplicitAntigravityAICodeScopeDenial(auth) {
		return true
	}
	refreshToken := extractAntigravityRefreshToken(auth)
	if refreshToken == "" {
		return mode == config.AntigravityAICodeEndpointModeV1Alpha
	}
	return isAntigravityAICodeScopeCooldown(antigravityAICodeProbeCredentialKey(auth, refreshToken), antigravityNowFunc())
}

func skipAntigravityAICodeProbeForTOS(auth *coreauth.Auth, cfg *config.Config) bool {
	return cfg != nil && cfg.Antigravity.SkipRefreshOnTOSViolation && coreauth.HasAntigravityTOSViolation(auth)
}

func antigravityAICodeProbeCredentialKey(auth *coreauth.Auth, refreshToken string) string {
	if auth == nil {
		return ""
	}
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return ""
	}
	return agauth.AICodeGrantKey(auth.ID, refreshToken, "")
}

func isAntigravityAICodeScopeCooldown(credKey string, now time.Time) bool {
	return agauth.DefaultAICodeCooldown().IsActive(credKey, now)
}

func markAntigravityAICodeScopeInsufficient(credKey string, now time.Time) {
	if credKey == "" {
		return
	}
	if now.IsZero() {
		now = antigravityNowFunc()
	}
	agauth.DefaultAICodeCooldown().MarkScopeMissing(credKey, now)
}

func evictAntigravityAICodeToken(credKey string) {
	if credKey == "" {
		return
	}
	antigravityAICodeMu.Lock()
	delete(antigravityAICodeTokenCache, credKey)
	antigravityAICodeMu.Unlock()
}

func cachedAntigravityAICodeToken(credKey string, now time.Time) (string, time.Time, bool) {
	if credKey == "" {
		return "", time.Time{}, false
	}
	currentGen := agauth.DefaultAICodeCooldown().Generation(credKey)
	antigravityAICodeMu.Lock()
	defer antigravityAICodeMu.Unlock()
	entry, ok := antigravityAICodeTokenCache[credKey]
	if !ok || entry.accessToken == "" {
		return "", time.Time{}, false
	}
	if entry.cooldownGen != currentGen {
		delete(antigravityAICodeTokenCache, credKey)
		return "", time.Time{}, false
	}
	if entry.expiresAt.After(now.Add(antigravityAICodeTokenRefreshBuffer)) {
		return entry.accessToken, entry.expiresAt, true
	}
	delete(antigravityAICodeTokenCache, credKey)
	return "", time.Time{}, false
}

func storeAntigravityAICodeToken(credKey, token string, expiresAt, now time.Time) {
	if credKey == "" || token == "" {
		return
	}
	storeAntigravityAICodeTokenWithGeneration(credKey, token, expiresAt, now, agauth.DefaultAICodeCooldown().Generation(credKey))
}

func storeAntigravityAICodeTokenWithGeneration(credKey, token string, expiresAt, now time.Time, cooldownGen uint64) {
	if credKey == "" || token == "" {
		return
	}
	antigravityAICodeMu.Lock()
	defer antigravityAICodeMu.Unlock()
	if _, exists := antigravityAICodeTokenCache[credKey]; !exists && len(antigravityAICodeTokenCache) >= antigravityAICodeProbeCacheCapacity {
		for k, entry := range antigravityAICodeTokenCache {
			if !entry.expiresAt.After(now) {
				delete(antigravityAICodeTokenCache, k)
			}
		}
		if len(antigravityAICodeTokenCache) >= antigravityAICodeProbeCacheCapacity {
			var evictKey string
			var evictExp time.Time
			for k, entry := range antigravityAICodeTokenCache {
				if evictKey == "" || entry.expiresAt.Before(evictExp) || (entry.expiresAt.Equal(evictExp) && k < evictKey) {
					evictKey = k
					evictExp = entry.expiresAt
				}
			}
			if evictKey != "" {
				delete(antigravityAICodeTokenCache, evictKey)
			}
		}
	}
	antigravityAICodeTokenCache[credKey] = antigravityAICodeProbeTokenEntry{
		accessToken: strings.Clone(token),
		expiresAt:   expiresAt,
		cooldownGen: cooldownGen,
	}
}

func antigravityAICodeTokenSHA256Hex(token string) string {
	sum := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", sum)
}

func isValidAntigravitySHA256Hex(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func antigravityAICodeTokenMatchesSHA256(token, expectedSHA256 string) bool {
	expected := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if token == "" || !isValidAntigravitySHA256Hex(expected) {
		return false
	}
	actual := antigravityAICodeTokenSHA256Hex(token)
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

// evictAntigravityAICodeTokenIfMatches conditionally evicts the cached AICode
// token ONLY when rejectedSHA256 is a valid 64-char hex SHA-256 matching the
// currently cached token in constant time. Empty or malformed fingerprints NEVER
// evict a valid cached token.
func evictAntigravityAICodeTokenIfMatches(credKey, rejectedSHA256 string, now time.Time) (string, time.Time, bool) {
	if credKey == "" {
		return "", time.Time{}, false
	}
	expected := strings.ToLower(strings.TrimSpace(rejectedSHA256))
	validExpected := isValidAntigravitySHA256Hex(expected)
	currentGen := agauth.DefaultAICodeCooldown().Generation(credKey)
	antigravityAICodeMu.Lock()
	defer antigravityAICodeMu.Unlock()
	entry, ok := antigravityAICodeTokenCache[credKey]
	if !ok || entry.accessToken == "" {
		return "", time.Time{}, false
	}
	if entry.cooldownGen != currentGen {
		delete(antigravityAICodeTokenCache, credKey)
		return "", time.Time{}, false
	}
	if !entry.expiresAt.After(now.Add(antigravityAICodeTokenRefreshBuffer)) {
		delete(antigravityAICodeTokenCache, credKey)
		return "", time.Time{}, false
	}
	if validExpected && antigravityAICodeTokenMatchesSHA256(entry.accessToken, expected) {
		delete(antigravityAICodeTokenCache, credKey)
		return "", time.Time{}, false
	}
	return entry.accessToken, entry.expiresAt, true
}

func isStrictAntigravityAICodeSingleScope(scopeNode ojson.Result) bool {
	if !scopeNode.Exists() || scopeNode.Type != ojson.String {
		return false
	}
	scopes := strings.Fields(scopeNode.Str)
	return len(scopes) == 1 && scopes[0] == agauth.AICodeScope
}

func acquireAntigravityAICodeAccessToken(ctx context.Context, credKey, refreshToken, proxyURL string) (string, antigravityAICodeHTTPStatus, error) {
	token, _, status, errAcquire := ensureAntigravityAICodeAccessTokenWithForceRefresh(ctx, credKey, refreshToken, proxyURL, false, "")
	return token, status, errAcquire
}

func ensureAntigravityAICodeAccessToken(ctx context.Context, credKey, refreshToken, proxyURL string) (string, time.Time, antigravityAICodeHTTPStatus, error) {
	return ensureAntigravityAICodeAccessTokenWithForceRefresh(ctx, credKey, refreshToken, proxyURL, false, "")
}

type aicodeTokenFlightResult struct {
	token       string
	scope       string
	expiresAt   time.Time
	status      antigravityAICodeHTTPStatus
	mintedFresh bool
}

func ensureAntigravityAICodeAccessTokenWithForceRefresh(ctx context.Context, credKey, refreshToken, proxyURL string, forceRefresh bool, rejectedAICodeTokenSHA256 string) (string, time.Time, antigravityAICodeHTTPStatus, error) {
	rejectedSHA256 := strings.ToLower(strings.TrimSpace(rejectedAICodeTokenSHA256))
	hasValidRejected := forceRefresh && isValidAntigravitySHA256Hex(rejectedSHA256)

	for attempt := 0; attempt < 2; attempt++ {
		now := antigravityNowFunc()
		if isAntigravityAICodeScopeCooldown(credKey, now) {
			return "", time.Time{}, antigravityAICodeHTTPStatusScopeInsufficient, fmt.Errorf("aicode scope cooldown active")
		}
		if forceRefresh {
			if tok, expAt, stillFresh := evictAntigravityAICodeTokenIfMatches(credKey, rejectedSHA256, now); stillFresh {
				return tok, expAt, antigravityAICodeHTTPStatusSuccess, nil
			}
		} else if tok, expAt, ok := cachedAntigravityAICodeToken(credKey, now); ok {
			return tok, expAt, antigravityAICodeHTTPStatusSuccess, nil
		}
		if ctx == nil {
			ctx = context.Background()
		}
		if errCtx := ctx.Err(); errCtx != nil {
			return "", time.Time{}, antigravityAICodeHTTPStatusTransientError, errCtx
		}

		sfCh := currentAntigravityAICodeTokenGroup().DoChan(credKey, func() (any, error) {
			flightNow := antigravityNowFunc()
			if isAntigravityAICodeScopeCooldown(credKey, flightNow) {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode scope cooldown active")
			}
			if forceRefresh {
				if tok, expAt, stillFresh := evictAntigravityAICodeTokenIfMatches(credKey, rejectedSHA256, flightNow); stillFresh {
					return aicodeTokenFlightResult{token: tok, scope: agauth.AICodeScope, expiresAt: expAt, status: antigravityAICodeHTTPStatusSuccess, mintedFresh: false}, nil
				}
			} else if tok, expAt, ok := cachedAntigravityAICodeToken(credKey, flightNow); ok {
				return aicodeTokenFlightResult{token: tok, scope: agauth.AICodeScope, expiresAt: expAt, status: antigravityAICodeHTTPStatusSuccess, mintedFresh: false}, nil
			}

			guard, okBegin := agauth.DefaultAICodeCooldown().BeginExchange(credKey, flightNow)
			if !okBegin {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode scope cooldown active")
			}
			defer agauth.DefaultAICodeCooldown().ReleaseExchange(guard)

			client, cleanup, errClient := newAntigravityProbeHTTPClient(proxyURL)
			if errClient != nil {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("build aicode token client: %w", errClient)
			}
			defer cleanup()

			form := url.Values{}
			form.Set("grant_type", "refresh_token")
			form.Set("refresh_token", refreshToken)
			form.Set("client_id", agauth.ClientID)
			form.Set("client_secret", agauth.ClientSecret)
			form.Set("scope", agauth.AICodeScope)

			tokenCtx, cancelToken := context.WithTimeout(ctx, antigravityAICodeTokenRequestTimeout)
			defer cancelToken()

			httpReq, errReq := http.NewRequestWithContext(tokenCtx, http.MethodPost, antigravityAICodeTokenEndpoint, strings.NewReader(form.Encode()))
			if errReq != nil {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("create aicode token request: %w", errReq)
			}
			httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

			// Count exchange latency and host suspension against the grant lifetime.
			requestedAt := antigravityNowFunc().Round(0)
			resp, errHTTP := client.Do(httpReq)
			if errHTTP != nil {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("execute aicode token request: %w", errHTTP)
			}
			defer func() {
				if errClose := resp.Body.Close(); errClose != nil {
					log.Errorf("antigravity aicode token exchange: close body error: %v", errClose)
				}
			}()

			bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, antigravityAICodeTokenMaxResponseBytes+1))
			if errRead != nil || len(bodyBytes) > antigravityAICodeTokenMaxResponseBytes {
				status := classifyAntigravityAICodeHTTPStatus(resp.StatusCode, 0, "", false)
				if resp.StatusCode == http.StatusPaymentRequired {
					status = antigravityAICodeHTTPStatusStrictDenial
				}
				return aicodeTokenFlightResult{status: status}, fmt.Errorf("read aicode token response failed")
			}
			if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
				if (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden) &&
					isAntigravityAICodeScopeError(resp.StatusCode, bodyBytes) {
					markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
					return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode token exchange rejected for missing scope")
				}
				rpcErr, hasRPC := parseAntigravityGoogleRPCError(bodyBytes)
				status := classifyAntigravityAICodeProbeStatus(resp.StatusCode, rpcErr, hasRPC, bodyBytes)
				if status != antigravityAICodeHTTPStatusStrictDenial && hasRPC && strings.EqualFold(rpcErr.Status, "invalid_grant") {
					status = antigravityAICodeHTTPStatusUnauthorized
				}
				return aicodeTokenFlightResult{status: status}, fmt.Errorf("aicode token exchange failed with status %d", resp.StatusCode)
			}
			if rpcErr, hasRPC := parseAntigravityGoogleRPCError(bodyBytes); hasRPC {
				status := classifyAntigravityAICodeProbeStatus(resp.StatusCode, rpcErr, true, bodyBytes)
				if status == antigravityAICodeHTTPStatusScopeInsufficient {
					markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
					return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode token exchange in-band scope error")
				}
				return aicodeTokenFlightResult{status: status}, fmt.Errorf("aicode token exchange in-band error: %s", rpcErr.summary())
			}
			if !ojson.ValidBytes(bodyBytes) {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("aicode token exchange returned invalid JSON")
			}
			parsed := ojson.ParseBytes(bodyBytes)
			if !parsed.IsObject() {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("aicode token exchange returned non-object JSON")
			}
			// Read grant fields once so a second spelling of a JSON name cannot
			// alter the token, scope, expiry, or error interpretation.
			fields := make(map[string]ojson.Result, 4)
			duplicate := false
			parsed.ForEach(func(key, value ojson.Result) bool {
				switch key.Str {
				case "access_token", "expires_in", "scope", "error":
					if _, duplicate = fields[key.Str]; duplicate {
						return false
					}
					fields[key.Str] = value
				}
				return true
			})
			if duplicate {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, ErrInvalidAntigravityAICodeToken
			}
			accessTokenNode := fields["access_token"]
			accessToken := ""
			if accessTokenNode.Exists() && accessTokenNode.Type == ojson.String {
				accessToken = strings.TrimSpace(accessTokenNode.Str)
			}
			if errNode := fields["error"]; errNode.Exists() && errNode.Type != ojson.Null {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("aicode token exchange returned an in-band error payload")
			}
			lifetime := fields["expires_in"]
			expiresIn, errParse := strconv.ParseInt(lifetime.Raw, 10, 64)
			if accessToken == "" || lifetime.Type != ojson.Number || errParse != nil || expiresIn <= 0 {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, ErrInvalidAntigravityAICodeToken
			}
			if !isStrictAntigravityAICodeSingleScope(fields["scope"]) {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode token exchange failed strict single-scope gate")
			}
			if expiresIn > antigravityAICodeMaxTokenExpiresInSeconds {
				expiresIn = antigravityAICodeMaxTokenExpiresInSeconds
			}
			expiresAt := requestedAt.Add(time.Duration(expiresIn) * time.Second)
			commitNow := antigravityNowFunc().Round(0)
			if !expiresAt.After(commitNow) {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, ErrInvalidAntigravityAICodeToken
			}
			repeatedRejected := hasValidRejected && antigravityAICodeTokenMatchesSHA256(accessToken, rejectedSHA256)
			// Atomically verify the pinned in-flight guard and commit the cache write under one lock.
			// If cooldown activated mid-flight, discard the token (neither cache nor return success).
			committed := agauth.DefaultAICodeCooldown().CommitExchange(guard, commitNow, func() {
				if !repeatedRejected {
					storeAntigravityAICodeTokenWithGeneration(credKey, accessToken, expiresAt, commitNow, guard.Generation())
				}
			})
			if !committed {
				return aicodeTokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode scope cooldown activated during token exchange")
			}
			return aicodeTokenFlightResult{
				token:       strings.Clone(accessToken),
				scope:       agauth.AICodeScope,
				expiresAt:   expiresAt,
				status:      antigravityAICodeHTTPStatusSuccess,
				mintedFresh: true,
			}, nil
		})
		if hookPtr := antigravityAICodeTokenWaiterJoinedHook.Load(); hookPtr != nil && *hookPtr != nil {
			(*hookPtr)(credKey)
		}
		sfRes := <-sfCh
		rawRes, errDo := sfRes.Val, sfRes.Err
		res, ok := rawRes.(aicodeTokenFlightResult)
		if !ok {
			return "", time.Time{}, antigravityAICodeHTTPStatusTransientError, errDo
		}
		if errDo != nil {
			return "", time.Time{}, res.status, errDo
		}
		// Per-waiter validation: evaluate EACH waiter's own rejected_aicode_token_sha256.
		if hasValidRejected && antigravityAICodeTokenMatchesSHA256(res.token, rejectedSHA256) {
			evictAntigravityAICodeTokenIfMatches(credKey, rejectedSHA256, antigravityNowFunc())
			if !res.mintedFresh && attempt == 0 {
				// Shared flight served a cached token matching this waiter's rejection; retry once fresh.
				continue
			}
			return "", time.Time{}, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode force refresh returned unchanged rejected token")
		}
		return res.token, res.expiresAt, res.status, nil
	}
	return "", time.Time{}, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode force refresh returned unchanged rejected token")
}

func (r *Runtime) resolveFullAntigravityAuthByIndex(ctx context.Context, authIndex string) (*coreauth.Auth, error) {
	if r == nil || r.coreManager == nil {
		return nil, fmt.Errorf("home runtime: runtime not ready")
	}
	authIndex = strings.TrimSpace(authIndex)
	if authIndex == "" {
		return nil, ErrAntigravityAICodeAuthNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}

	candidate, okCandidate := r.coreManager.GetByIndex(authIndex)
	if !okCandidate || candidate == nil {
		candidate, okCandidate = r.coreManager.GetByID(authIndex)
	}

	var auth *coreauth.Auth
	if r.clusterAdapter != nil && r.clusterAdapter.Enabled() {
		lookupID := authIndex
		if okCandidate && candidate != nil && strings.TrimSpace(candidate.ID) != "" {
			lookupID = strings.TrimSpace(candidate.ID)
		}
		fullAuth, errFull := r.clusterAdapter.GetFullAuth(ctx, lookupID)
		if errFull != nil {
			if errors.Is(errFull, coreauth.ErrFullAuthNotFound) {
				return nil, ErrAntigravityAICodeAuthNotFound
			}
			return nil, fmt.Errorf("load full antigravity auth: %w", errFull)
		}
		if fullAuth == nil {
			return nil, ErrAntigravityAICodeAuthNotFound
		}
		if okCandidate && candidate != nil && candidate.StateVersion >= fullAuth.StateVersion &&
			(candidate.Disabled || candidate.Status == coreauth.StatusDisabled) {
			return nil, ErrAntigravityAICodeAuthNotFound
		}
		auth = fullAuth
	} else {
		if !okCandidate || candidate == nil {
			return nil, ErrAntigravityAICodeAuthNotFound
		}
		auth = candidate
	}

	if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled {
		return nil, ErrAntigravityAICodeAuthNotFound
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return nil, ErrAntigravityAICodeAuthNotFound
	}
	return auth, nil
}

// AntigravityAICodeTokenResult carries a minted downscoped auth/aicode access
// token, its remaining TTL in seconds, granted scope, and the credential binding verified by Home.
type AntigravityAICodeTokenResult struct {
	AccessToken               string
	ExpiresIn                 int
	Scope                     string
	VerifiedGrantScope        string
	VerifiedAccessTokenSHA256 string
}

// MintAntigravityAICodeToken resolves an active Antigravity credential by authIndex,
// enforces mandatory grant identity or observed access-token binding so a replaced
// credential never mints another account's token, and returns a short-lived
// downscoped auth/aicode access token along with its remaining TTL in seconds and
// echoed verified binding without exposing refresh tokens or writing to KV.
func (r *Runtime) MintAntigravityAICodeToken(ctx context.Context, authIndex, expectedGrantScope, observedAccessTokenSHA256 string) (AntigravityAICodeTokenResult, error) {
	return r.MintAntigravityAICodeTokenWithForceRefresh(ctx, authIndex, expectedGrantScope, observedAccessTokenSHA256, false, "")
}

// MintAntigravityAICodeTokenWithForceRefresh behaves like MintAntigravityAICodeToken
// and additionally supports conditional eviction of a rejected AICode token identified
// by rejectedAICodeTokenSHA256 when forceRefresh is true.
func (r *Runtime) MintAntigravityAICodeTokenWithForceRefresh(ctx context.Context, authIndex, expectedGrantScope, observedAccessTokenSHA256 string, forceRefresh bool, rejectedAICodeTokenSHA256 string) (AntigravityAICodeTokenResult, error) {
	if r == nil || r.coreManager == nil {
		return AntigravityAICodeTokenResult{}, fmt.Errorf("home runtime: runtime not ready")
	}
	authIndex = strings.TrimSpace(authIndex)
	if authIndex == "" {
		return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeAuthNotFound
	}
	expectedGrantScope = strings.TrimSpace(expectedGrantScope)
	observedAccessTokenSHA256 = strings.ToLower(strings.TrimSpace(observedAccessTokenSHA256))
	if expectedGrantScope == "" && observedAccessTokenSHA256 == "" {
		return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeAuthMismatch
	}
	auth, errResolve := r.resolveFullAntigravityAuthByIndex(ctx, authIndex)
	if errResolve != nil {
		return AntigravityAICodeTokenResult{}, errResolve
	}
	var verifiedGrantScope string
	var verifiedAccessTokenSHA256 string
	if expectedGrantScope != "" {
		currentGrantScope := strings.TrimSpace(coreauth.AntigravitySignatureGrantIdentity(auth))
		if currentGrantScope == "" || subtle.ConstantTimeCompare([]byte(currentGrantScope), []byte(expectedGrantScope)) != 1 {
			return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeAuthMismatch
		}
		verifiedGrantScope = currentGrantScope
	} else {
		currentAccessTokenSHA256 := strings.ToLower(strings.TrimSpace(coreauth.AccessTokenSHA256(auth)))
		if currentAccessTokenSHA256 == "" || subtle.ConstantTimeCompare([]byte(currentAccessTokenSHA256), []byte(observedAccessTokenSHA256)) != 1 {
			return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeAuthMismatch
		}
		verifiedAccessTokenSHA256 = currentAccessTokenSHA256
	}
	cfg := r.Config()
	if skipAntigravityAICodeProbeForTOS(auth, cfg) {
		return AntigravityAICodeTokenResult{}, ErrAntigravityAICodePolicyDenied
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey {
		return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeScopeInsufficient
	}
	refreshToken := extractAntigravityRefreshToken(auth)
	if refreshToken == "" || hasExplicitAntigravityAICodeScopeDenial(auth) {
		return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeScopeInsufficient
	}
	credKey := antigravityAICodeProbeCredentialKey(auth, refreshToken)
	if isAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()) {
		return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeScopeInsufficient
	}

	proxyURL := r.antigravityModelFetchProxyURLWithConfig(auth, cfg)
	token, expiresAt, tokStatus, errTok := ensureAntigravityAICodeAccessTokenWithForceRefresh(ctx, credKey, refreshToken, proxyURL, forceRefresh, rejectedAICodeTokenSHA256)
	if errTok != nil || tokStatus != antigravityAICodeHTTPStatusSuccess {
		switch tokStatus {
		case antigravityAICodeHTTPStatusScopeInsufficient:
			return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeScopeInsufficient
		case antigravityAICodeHTTPStatusStrictDenial:
			return AntigravityAICodeTokenResult{}, ErrAntigravityAICodePolicyDenied
		}
		if errTok != nil {
			return AntigravityAICodeTokenResult{}, errTok
		}
		return AntigravityAICodeTokenResult{}, fmt.Errorf("antigravity aicode token acquisition failed")
	}
	remainingSeconds := int(expiresAt.Sub(antigravityNowFunc().Round(0)) / time.Second)
	if strings.TrimSpace(token) == "" || expiresAt.IsZero() || remainingSeconds <= 0 {
		return AntigravityAICodeTokenResult{}, ErrInvalidAntigravityAICodeToken
	}
	if remainingSeconds > antigravityAICodeMaxTokenExpiresInSeconds {
		remainingSeconds = antigravityAICodeMaxTokenExpiresInSeconds
	}
	return AntigravityAICodeTokenResult{
		AccessToken:               token,
		ExpiresIn:                 remainingSeconds,
		Scope:                     agauth.AICodeScope,
		VerifiedGrantScope:        verifiedGrantScope,
		VerifiedAccessTokenSHA256: verifiedAccessTokenSHA256,
	}, nil
}

// SetAntigravityAICodeTokenEndpointForTest overrides the OAuth token endpoint used
// for Antigravity auth/aicode token exchanges in cross-package tests.
func SetAntigravityAICodeTokenEndpointForTest(endpoint string) func() {
	prev := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = endpoint
	return func() {
		antigravityAICodeTokenEndpoint = prev
	}
}

// SetAntigravityNowFuncForTest overrides the clock used by Antigravity AICode token
// caching and cooldown checks in cross-package tests.
func SetAntigravityNowFuncForTest(fn func() time.Time) func() {
	prev := antigravityNowFunc
	if fn != nil {
		antigravityNowFunc = fn
	}
	return func() {
		antigravityNowFunc = prev
	}
}

// ResetAntigravityAICodeProbeCachesForTest clears in-memory Antigravity AICode token
// and scope-cooldown caches for isolated cross-package tests.
func ResetAntigravityAICodeProbeCachesForTest() {
	resetAntigravityAICodeProbeCaches()
}

func extractAntigravityAuthMode(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return agauth.ResolveAuthMode(auth.Attributes, auth.Metadata)
}

func resolveAntigravityModelUserAgent(auth *coreauth.Auth) string {
	configured := ""
	if auth != nil {
		if auth.Attributes != nil {
			configured = strings.TrimSpace(auth.Attributes["user_agent"])
		}
		if configured == "" && auth.Metadata != nil {
			if raw, ok := auth.Metadata["user_agent"].(string); ok {
				configured = strings.TrimSpace(raw)
			}
		}
	}
	return antigravityModelUserAgent(configured)
}

func antigravityProjectID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		for _, key := range []string{"project_id", "projectId", "project"} {
			if raw, ok := auth.Metadata[key].(string); ok {
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	if auth.Attributes != nil {
		for _, key := range []string{"project_id", "projectId", "project"} {
			if trimmed := strings.TrimSpace(auth.Attributes[key]); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// antigravityCapabilityKey isolates catalogs by account, project, route, proxy, and client fingerprint.
func (r *Runtime) antigravityCapabilityKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return r.antigravityCapabilityKeyWithConfig(auth, r.Config())
}

func (r *Runtime) antigravityCapabilityKeyWithConfig(auth *coreauth.Auth, cfg *config.Config) string {
	if auth == nil {
		return ""
	}
	return r.antigravityCapabilityKeyForRoute(
		auth,
		effectiveAntigravityV1InternalEndpoint(auth),
		r.antigravityModelFetchProxyURLWithConfig(auth, cfg),
		resolveAntigravityModelUserAgent(auth),
		resolveAntigravityAICodeMode(cfg),
	)
}

func (r *Runtime) antigravityCapabilityKeyForRoute(auth *coreauth.Auth, endpoint, proxy, userAgent, aicodeMode string) string {
	includeGrant := r == nil || r.clusterAdapter == nil || !r.clusterAdapter.Enabled()
	baseKey := antigravityCapabilityKeyForRoute(auth, endpoint, proxy, userAgent, includeGrant)
	if authMode := extractAntigravityAuthMode(auth); authMode != "" {
		baseKey += fmt.Sprintf("|auth_mode=%q", authMode)
	}
	if aicodeMode == "" || aicodeMode == config.AntigravityAICodeEndpointModeV1Internal {
		return baseKey
	}
	aicodeBaseURL, explicit := resolveAntigravityAICodeProbeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeQuotaProject(auth)
	return fmt.Sprintf("%s|aicode=%s|%q|%t|%q", baseKey, aicodeMode, aicodeBaseURL, explicit, quotaProject)
}

func antigravityCapabilityKeyForRoute(auth *coreauth.Auth, endpoint, proxy, userAgent string, includeGrant bool) string {
	project := antigravityProjectID(auth)
	identity := ""
	idVersion := int64(1)
	grantFP := ""
	if auth != nil {
		identity = strings.TrimSpace(auth.ID)
		idVersion = max(auth.CredentialIdentityVersion, 1)
		if includeGrant {
			grantFP = antigravityAuthGrantFingerprint(auth)
		}
		if identity == "" {
			token := extractAccessToken(auth)
			if token == "" {
				token = antigravityAuthGrantFingerprint(auth)
			}
			identity = fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
		}
	}
	return fmt.Sprintf("%q/%d/%q/%q/%q/%q/%q", identity, idVersion, grantFP, project, strings.TrimRight(strings.TrimSpace(endpoint), "/"), strings.TrimSpace(proxy), strings.TrimSpace(userAgent))
}

func (r *Runtime) cachedAntigravityHints(auth *coreauth.Auth) antigravityModelCapabilityHints {
	hints, _ := r.cachedAntigravityHintsWithStatus(context.Background(), auth)
	return hints
}

func (r *Runtime) cachedAntigravityHintsWithStatus(ctx context.Context, auth *coreauth.Auth) (antigravityModelCapabilityHints, bool) {
	if auth == nil {
		return antigravityModelCapabilityHints{}, false
	}
	cfg := r.Config()
	aicodeMode := resolveAntigravityAICodeMode(cfg)
	endpoint := effectiveAntigravityV1InternalEndpoint(auth)
	proxyURL := r.antigravityModelFetchProxyURLWithConfig(auth, cfg)
	userAgent := resolveAntigravityModelUserAgent(auth)
	key := r.antigravityCapabilityKeyForRoute(auth, endpoint, proxyURL, userAgent, aicodeMode)
	routeFP := antigravityCapabilityRouteFingerprintWithAICode(auth, proxyURL, userAgent, aicodeMode)
	return r.cachedAntigravityHintsForKeyWithStatus(ctx, auth, endpoint, routeFP, key, aicodeMode)
}

func (r *Runtime) resolveAntigravityGrantAuth(ctx context.Context, auth *coreauth.Auth) *coreauth.Auth {
	if auth == nil {
		return nil
	}
	if !auth.RuntimeProjection && antigravityAuthGrantFingerprint(auth) != "" {
		return auth
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if r != nil && r.clusterAdapter != nil && r.clusterAdapter.Enabled() && strings.TrimSpace(auth.ID) != "" {
		if full, errFull := r.clusterAdapter.GetFullAuth(ctx, auth.ID); errFull == nil && full != nil {
			return full
		}
	}
	if auth.RuntimeProjection && r != nil && r.coreManager != nil && auth.ID != "" {
		if current, ok := r.coreManager.GetByID(auth.ID); ok && current != nil && !current.RuntimeProjection && antigravityAuthGrantFingerprint(current) != "" {
			return current
		}
	}
	return auth
}

func antigravityCapabilityEntryMismatchesGrant(entry antigravityCapabilityCacheEntry, activeGrantFP, enumScope string) bool {
	if activeGrantFP != "" && strings.TrimSpace(entry.hints.grantFingerprint) != "" && strings.TrimSpace(entry.hints.grantFingerprint) != activeGrantFP {
		return true
	}
	if enumScope != "" && strings.TrimSpace(entry.hints.modelEnumScope) != "" && strings.TrimSpace(entry.hints.modelEnumScope) != enumScope {
		return true
	}
	return false
}

func antigravityCapabilityEntryUnverifiedGrant(entry antigravityCapabilityCacheEntry, activeGrantFP string) bool {
	if activeGrantFP != "" {
		return false
	}
	return strings.TrimSpace(entry.hints.grantFingerprint) != "" || strings.TrimSpace(entry.hints.modelEnumScope) != ""
}

func (r *Runtime) cachedAntigravityHintsForKey(auth *coreauth.Auth, endpoint, routeFP, key, aicodeMode string) antigravityModelCapabilityHints {
	hints, _ := r.cachedAntigravityHintsForKeyWithStatus(context.Background(), auth, endpoint, routeFP, key, aicodeMode)
	return hints
}

func (r *Runtime) cachedAntigravityHintsForKeyWithStatus(ctx context.Context, auth *coreauth.Auth, endpoint, routeFP, key, aicodeMode string) (antigravityModelCapabilityHints, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	grantAuth := r.resolveAntigravityGrantAuth(ctx, auth)
	authID := antigravityPendingGrantAuthID(grantAuth)
	if authID == "" {
		authID = antigravityPendingGrantAuthID(auth)
	}
	activeGrantFP := antigravityAuthGrantFingerprint(grantAuth)
	enumScope := antigravityModelEnumScopeForMode(grantAuth, aicodeMode)

	snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(grantAuth, aicodeMode)
	if aicodeMode != config.AntigravityAICodeEndpointModeV1Internal {
		r.adoptAntigravityKVCatalogDenial(ctx, grantAuth, endpoint, key, routeFP, snapshotRouteFP, enumScope, activeGrantFP, aicodeMode)
	}

	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	_, pendingGrant := antigravityPendingGrantVerification[authID]
	antigravityCapabilityMu.RUnlock()

	if antigravityCapabilityEntryUnverifiedGrant(entry, activeGrantFP) {
		// Fail closed whenever a tokenless auth cannot verify a cached grant or scope.
		return antigravityModelCapabilityHints{}, true
	}
	if antigravityCatalogKnownDenied(grantAuth, r.Config(), aicodeMode) {
		return antigravityEmptyCatalog(entry.hints), false
	}
	mismatched := antigravityCapabilityEntryMismatchesGrant(entry, activeGrantFP, enumScope)
	if entry.hints.ModelIDs != nil && !mismatched && !pendingGrant {
		return sanitizedAntigravityCapabilityHints(entry), false
	}
	persisted, ok, persistedMismatched := r.persistedAntigravityHintsForAuth(grantAuth, endpoint, routeFP, aicodeMode)
	kvAICodeRevoked := false
	var kvRevokedVersion int64
	if ok && persisted.hasAICodeMetadata() {
		kvAICodeRevoked, kvRevokedVersion = r.isAntigravityKVAICodeRevokedForRoute(ctx, grantAuth, snapshotRouteFP)
		if kvAICodeRevoked && persisted.aicodeKVVersion > 0 && kvRevokedVersion > 0 && persisted.aicodeKVVersion > kvRevokedVersion {
			kvAICodeRevoked = false
			kvRevokedVersion = 0
		}
	}
	var (
		resultHints      antigravityModelCapabilityHints
		resultEvicted    bool
		shouldPersist    bool
		persistHints     antigravityModelCapabilityHints
		expectedPreStrip *antigravityModelCapabilityHints
	)
	func() {
		antigravityCapabilityMu.Lock()
		defer antigravityCapabilityMu.Unlock()
		current := antigravityCapabilityCache[key]
		if antigravityCapabilityEntryUnverifiedGrant(current, activeGrantFP) {
			resultEvicted = true
			return
		}
		_, pendingGrant = antigravityPendingGrantVerification[authID]
		if antigravityCapabilityEntryMismatchesGrant(current, activeGrantFP, enumScope) {
			mismatched = true
			if !current.pending {
				delete(antigravityCapabilityCache, key)
			}
		}
		if current.hints.ModelIDs != nil && !mismatched && !pendingGrant {
			resultHints = sanitizedAntigravityCapabilityHints(current)
			return
		}
		if persistedMismatched {
			mismatched = true
		}
		if mismatched || pendingGrant {
			if ok && activeGrantFP != "" && strings.TrimSpace(persisted.grantFingerprint) == activeGrantFP {
				var (
					preStrip antigravityModelCapabilityHints
					stripped bool
				)
				entry, preStrip, stripped = seedAntigravityCapabilityCacheLocked(key, persisted, routeFP, snapshotRouteFP, aicodeMode, activeGrantFP, enumScope, kvAICodeRevoked, kvRevokedVersion)
				if entry.hints.ModelIDs != nil {
					clearAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
					resultHints = sanitizedAntigravityCapabilityHints(entry)
					if stripped {
						shouldPersist = true
						persistHints = resultHints.clone()
						preStripCopy := preStrip.clone()
						expectedPreStrip = &preStripCopy
					}
					return
				}
			}
			markAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
			resultEvicted = true
			return
		}
		if !ok {
			return
		}
		var (
			preStrip antigravityModelCapabilityHints
			stripped bool
		)
		entry, preStrip, stripped = seedAntigravityCapabilityCacheLocked(key, persisted, routeFP, snapshotRouteFP, aicodeMode, activeGrantFP, enumScope, kvAICodeRevoked, kvRevokedVersion)
		resultHints = sanitizedAntigravityCapabilityHints(entry)
		if stripped && entry.hints.ModelIDs != nil {
			shouldPersist = true
			persistHints = resultHints.clone()
			preStripCopy := preStrip.clone()
			expectedPreStrip = &preStripCopy
		}
	}()
	if shouldPersist {
		r.queueAntigravityHintPersistenceWithExpected(context.WithoutCancel(ctx), grantAuth, key, endpoint, persistHints, expectedPreStrip)
	}
	return resultHints, resultEvicted
}

func antigravityEmptyCatalog(previous antigravityModelCapabilityHints) antigravityModelCapabilityHints {
	return antigravityModelCapabilityHints{
		ModelIDs: make(map[string]struct{}), revision: previous.revision,
		routeFingerprint: previous.routeFingerprint, modelEnumScope: previous.modelEnumScope, grantFingerprint: previous.grantFingerprint,
	}
}

// adoptAntigravityKVCatalogDenial prevents restart or another node's cache from
// restoring a catalog that was explicitly denied for the same scoped route.
func (r *Runtime) adoptAntigravityKVCatalogDenial(ctx context.Context, auth *coreauth.Auth, endpoint, key, routeFP, snapshotRouteFP, scope, grant, mode string) {
	if key == "" || scope == "" || grant == "" {
		return
	}
	meta, version, matched, _ := r.lookupAntigravityKVAICodeMetadata(ctx, auth)
	if matched && meta.catalogDenied && version > 0 && meta.RouteFingerprint == snapshotRouteFP {
		r.applyAntigravityKVCatalogDenial(ctx, auth, endpoint, key, routeFP, snapshotRouteFP, scope, grant, mode, version)
	}
}

func (r *Runtime) applyAntigravityKVCatalogDenial(ctx context.Context, auth *coreauth.Auth, endpoint, key, routeFP, snapshotRouteFP, scope, grant, mode string, version int64) {
	persisted, hasPersisted, _ := r.persistedAntigravityHintsForAuth(auth, endpoint, routeFP, mode)
	antigravityCapabilityMu.Lock()
	entry := antigravityCapabilityCache[key]
	if antigravityCapabilityEntryMismatchesGrant(entry, grant, scope) {
		entry = antigravityCapabilityCacheEntry{}
	}
	if entry.kvVersion >= version || (entry.pendingEnum != nil && entry.pendingEnum.version > version) ||
		(entry.pendingAICodeKVStrip != nil && entry.pendingAICodeKVStrip.version > version) {
		antigravityCapabilityMu.Unlock()
		return
	}
	entry.hints = antigravityModelCapabilityHints{
		ModelIDs: make(map[string]struct{}), revision: antigravityProbeSequence.Add(1),
		routeFingerprint: routeFP, modelEnumScope: scope, grantFingerprint: grant,
	}
	entry.snapshotRouteFingerprint = snapshotRouteFP
	entry.pendingEnum, entry.pendingAICodeKVStrip = nil, nil
	entry.aicodeUnconfirmed, entry.hydratedFromPersisted = false, false
	entry.aicodeMetadataRevoked, entry.revokedFromKV = true, true
	entry.kvVersion, entry.revokedKVVersion = version, version
	entry.expiresAt = time.Time{}
	entry.lastUsed = antigravityNowFunc()
	entry.revocationExpectedHints, entry.revocationExpectedRevision = nil, 0
	// Clear the stale credential snapshot too, even if the KV tombstone later expires.
	// The expected snapshot and revision prevent overwriting a newer publication.
	shouldPersist := hasPersisted && persisted.grantFingerprint == grant && persisted.routeFingerprint == routeFP &&
		persisted.aicodeKVVersion <= version && (len(persisted.ModelIDs) != 0 || persisted.hasAICodeMetadata())
	if shouldPersist {
		entry.revocationExpectedHints = &persisted
		entry.revocationExpectedRevision = entry.hints.revision
	}
	clearAntigravityPendingGrantVerificationLocked(antigravityPendingGrantAuthID(auth), grant)
	antigravityCapabilityCache[key] = entry
	antigravityCapabilityMu.Unlock()
	if shouldPersist {
		r.queueAntigravityHintPersistenceWithExpected(context.WithoutCancel(ctx), auth, key, endpoint, entry.hints, &persisted)
	}
}

func (r *Runtime) isAntigravityKVAICodeRevokedForRoute(ctx context.Context, auth *coreauth.Auth, expectedSnapshotRouteFP string) (bool, int64) {
	expectedSnapshotRouteFP = strings.TrimSpace(expectedSnapshotRouteFP)
	if r == nil || auth == nil || expectedSnapshotRouteFP == "" {
		return false, 0
	}
	meta, version, matched, kvActive := r.lookupAntigravityKVAICodeMetadata(ctx, auth)
	if kvActive && matched && strings.TrimSpace(meta.RouteFingerprint) == expectedSnapshotRouteFP && meta.isEmpty() {
		return true, version
	}
	return false, 0
}

func seedAntigravityCapabilityCacheLocked(cacheKey string, persisted antigravityModelCapabilityHints, expectedRouteFP, snapshotRouteFP, aicodeMode, activeGrantFP, enumScope string, aicodeRevoked bool, revokedKVVersion int64) (antigravityCapabilityCacheEntry, antigravityModelCapabilityHints, bool) {
	entry := antigravityCapabilityCache[cacheKey]
	unverified := antigravityCapabilityEntryUnverifiedGrant(entry, activeGrantFP)
	mismatched := antigravityCapabilityEntryMismatchesGrant(entry, activeGrantFP, enumScope)
	if entry.hints.ModelIDs != nil && !mismatched && !unverified {
		var preStrip antigravityModelCapabilityHints
		stripped := false
		if entry.hydratedFromPersisted && aicodeRevoked && !entry.aicodeMetadataRevoked {
			preStrip = entry.hints.clone()
			stripped = entry.hints.clearAICodeMetadata()
			entry.aicodeUnconfirmed = false
			entry.aicodeMetadataRevoked = true
			entry.revokedFromKV = true
			entry.revokedKVVersion = revokedKVVersion
			if revokedKVVersion > entry.kvVersion {
				entry.kvVersion = revokedKVVersion
			}
			if trimmedSnapshotFP := strings.TrimSpace(snapshotRouteFP); trimmedSnapshotFP != "" {
				entry.snapshotRouteFingerprint = trimmedSnapshotFP
			}
			if aicodeMode != "" && aicodeMode != config.AntigravityAICodeEndpointModeV1Internal {
				entry.expiresAt = time.Time{}
			}
			if stripped {
				if entry.hints.modelEnumScope == "" {
					entry.hints.modelEnumScope = enumScope
				}
				if entry.hints.routeFingerprint == "" {
					entry.hints.routeFingerprint = expectedRouteFP
				}
				if entry.hints.grantFingerprint == "" {
					entry.hints.grantFingerprint = activeGrantFP
				}
				entry.hints.revision = antigravityProbeSequence.Add(1)
				preStripCopy := preStrip.clone()
				entry.revocationExpectedHints = &preStripCopy
				entry.revocationExpectedRevision = entry.hints.revision
			} else {
				entry.revocationExpectedHints = nil
				entry.revocationExpectedRevision = 0
			}
			antigravityCapabilityCache[cacheKey] = entry
		}
		return entry, preStrip, stripped
	}
	if unverified {
		return antigravityCapabilityCacheEntry{}, antigravityModelCapabilityHints{}, false
	}
	if mismatched {
		entry = antigravityCapabilityCacheEntry{}
		delete(antigravityCapabilityCache, cacheKey)
	}
	if isCrossRouteAICodePersistedHints(persisted, expectedRouteFP, aicodeMode) {
		return entry, antigravityModelCapabilityHints{}, false
	}
	seeded := persisted.clone()
	var preStrip antigravityModelCapabilityHints
	stripped := false
	entry.aicodeUnconfirmed = false
	if aicodeRevoked {
		preStrip = seeded.clone()
		stripped = seeded.clearAICodeMetadata()
		entry.aicodeMetadataRevoked = true
		entry.revokedFromKV = true
		entry.revokedKVVersion = revokedKVVersion
		entry.kvVersion = revokedKVVersion
	} else {
		entry.aicodeMetadataRevoked = false
		entry.revokedFromKV = false
		entry.revokedKVVersion = 0
		entry.kvVersion = seeded.aicodeKVVersion
	}
	if trimmedSnapshotFP := strings.TrimSpace(snapshotRouteFP); trimmedSnapshotFP != "" {
		entry.snapshotRouteFingerprint = trimmedSnapshotFP
	}
	if stripped {
		if seeded.modelEnumScope == "" {
			seeded.modelEnumScope = enumScope
		}
		if seeded.routeFingerprint == "" {
			seeded.routeFingerprint = expectedRouteFP
		}
		if seeded.grantFingerprint == "" {
			seeded.grantFingerprint = activeGrantFP
		}
	}
	seeded.revision = antigravityProbeSequence.Add(1)
	entry.hints = seeded
	if stripped {
		// Leave persistedRevision behind hints.revision so callers enqueue persistence
		// of the stripped hints back to credential storage.
		entry.persistedRevision = 0
		preStripCopy := preStrip.clone()
		entry.revocationExpectedHints = &preStripCopy
		entry.revocationExpectedRevision = seeded.revision
	} else {
		entry.persistedRevision = seeded.revision
		entry.revocationExpectedHints = nil
		entry.revocationExpectedRevision = 0
	}
	entry.hydratedFromPersisted = true
	if aicodeMode != "" && aicodeMode != config.AntigravityAICodeEndpointModeV1Internal && !seeded.AICodeFlagsLoaded {
		entry.expiresAt = time.Time{}
	}
	entry.lastUsed = antigravityNowFunc()
	antigravityCapabilityCache[cacheKey] = entry
	return entry, preStrip, stripped
}

func persistedAntigravityHintsGrantFingerprint(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	rawMap, ok := metadata[antigravityPersistedHintsMetaKey].(map[string]any)
	if !ok || rawMap == nil {
		return ""
	}
	if grantFP, okGrant := rawMap["grant_fingerprint"].(string); okGrant {
		return strings.TrimSpace(grantFP)
	}
	return ""
}

func (r *Runtime) persistedAntigravityHintsForAuth(auth *coreauth.Auth, endpoint, expectedRouteFP, aicodeMode string) (antigravityModelCapabilityHints, bool, bool) {
	if auth == nil {
		return antigravityModelCapabilityHints{}, false, false
	}
	var current *coreauth.Auth
	if r != nil && r.coreManager != nil && auth.ID != "" {
		var exists bool
		current, exists = r.coreManager.GetByID(auth.ID)
		if !exists || current == nil || current.Disabled || current.Status == coreauth.StatusDisabled {
			return antigravityModelCapabilityHints{}, false, false
		}
	}
	project := antigravityProjectID(auth)
	if project == "" && current != nil {
		project = antigravityProjectID(current)
	}
	activeGrantFP := antigravityAuthGrantFingerprint(auth)
	checkMetadata := func(metadata map[string]any) (antigravityModelCapabilityHints, bool, bool) {
		if hints, ok := parsePersistedAntigravityCapabilityHints(metadata, project, endpoint); ok {
			if persistedGrant := strings.TrimSpace(hints.grantFingerprint); persistedGrant != "" {
				if activeGrantFP == "" || persistedGrant != activeGrantFP {
					return antigravityModelCapabilityHints{}, false, true
				}
			}
			if !isCrossRouteAICodePersistedHints(hints, expectedRouteFP, aicodeMode) {
				return hints, true, false
			}
			return antigravityModelCapabilityHints{}, false, false
		}
		if persistedGrant := persistedAntigravityHintsGrantFingerprint(metadata); persistedGrant != "" {
			if activeGrantFP == "" || persistedGrant != activeGrantFP {
				return antigravityModelCapabilityHints{}, false, true
			}
		}
		return antigravityModelCapabilityHints{}, false, false
	}
	if hints, ok, mismatched := checkMetadata(auth.Metadata); ok || mismatched {
		return hints, ok, mismatched
	}
	if current != nil {
		hints, ok, mismatched := checkMetadata(current.Metadata)
		if ok {
			return hints, true, false
		}
		if mismatched && persistedAntigravityHintsGrantFingerprint(auth.Metadata) == "" {
			return antigravityModelCapabilityHints{}, false, true
		}
	}
	return antigravityModelCapabilityHints{}, false, false
}

func persistedAntigravityHintsEqual(existingRaw any, desired map[string]any) bool {
	if existingRaw == nil {
		return false
	}
	existingJSON, errExisting := moegojson.Marshal(existingRaw)
	if errExisting != nil {
		return false
	}
	desiredJSON, errDesired := moegojson.Marshal(desired)
	if errDesired != nil {
		return false
	}
	return bytes.Equal(existingJSON, desiredJSON)
}

func (r *Runtime) resolveAntigravityProbeAuth(ctx context.Context, auth *coreauth.Auth) *coreauth.Auth {
	if auth == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resolved := auth
	if r != nil && r.coreManager != nil && auth.ID != "" {
		if current, ok := r.coreManager.GetByID(auth.ID); ok && current != nil {
			resolved = current
		}
	}
	if !resolved.RuntimeProjection && (extractAccessToken(resolved) != "" || extractAntigravityRefreshToken(resolved) != "") {
		return resolved
	}
	if r != nil && r.clusterAdapter != nil && r.clusterAdapter.Enabled() && strings.TrimSpace(auth.ID) != "" {
		if full, errFull := r.clusterAdapter.GetFullAuth(ctx, auth.ID); errFull == nil && full != nil {
			return full
		}
	}
	return resolved
}

func (r *Runtime) fetchAntigravityModelCapabilityHintsForAuth(ctx context.Context, auth *coreauth.Auth) antigravityModelCapabilityHints {
	_, hints := r.fetchAntigravityModelCapabilityHints(ctx, auth)
	return hints
}

func (r *Runtime) lookupVerifiedPriorAICodeMetadata(ctx context.Context, auth *coreauth.Auth, cacheKey, expectedRouteFP, expectedSnapshotRouteFP string) (antigravityAICodeCatalogMetadata, bool) {
	if auth == nil {
		return antigravityAICodeCatalogMetadata{}, false
	}
	activeGrantFP := antigravityAuthGrantFingerprint(auth)
	if activeGrantFP == "" {
		return antigravityAICodeCatalogMetadata{}, false
	}
	cfg := r.Config()
	mode := resolveAntigravityAICodeMode(cfg)
	if antigravityCatalogKnownDenied(auth, cfg, mode) {
		return antigravityAICodeCatalogMetadata{}, false
	}
	enumScope := antigravityModelEnumScopeForMode(auth, mode)
	var hydratedMeta antigravityAICodeCatalogMetadata
	var hasHydratedMeta bool
	var entryRevoked bool
	var allowKVSupersedeRevocation bool
	var revokedKVVersion int64
	var entryKVVersion int64
	var entryRevision uint64
	if cacheKey != "" {
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[cacheKey]
		cachedHints := entry.hints.clone()
		cachedSnapshotRouteFP := entry.snapshotRouteFingerprint
		pendingStrip := entry.pendingAICodeKVStrip
		pendingEnum := entry.pendingEnum
		aicodeUnconfirmed := entry.aicodeUnconfirmed
		revoked := entry.aicodeMetadataRevoked
		hydratedFromPersisted := entry.hydratedFromPersisted
		revokedFromKV := entry.revokedFromKV
		cachedRevokedKVVersion := entry.revokedKVVersion
		cachedKVVersion := entry.kvVersion
		antigravityCapabilityMu.RUnlock()

		if pendingStrip != nil &&
			pendingStrip.scope == enumScope &&
			(pendingStrip.routeFingerprint == "" || pendingStrip.routeFingerprint == expectedSnapshotRouteFP) {
			return antigravityAICodeCatalogMetadata{}, false
		}
		grantRouteMatch := strings.TrimSpace(cachedHints.grantFingerprint) == activeGrantFP &&
			strings.TrimSpace(cachedHints.routeFingerprint) == expectedRouteFP &&
			(cachedSnapshotRouteFP == "" || cachedSnapshotRouteFP == expectedSnapshotRouteFP)
		if grantRouteMatch {
			if revoked {
				if pendingEnum != nil {
					return antigravityAICodeCatalogMetadata{}, false
				}
				if !revokedFromKV && !hydratedFromPersisted && cachedRevokedKVVersion <= 0 {
					return antigravityAICodeCatalogMetadata{}, false
				}
				entryRevoked = true
				allowKVSupersedeRevocation = true
				revokedKVVersion = cachedRevokedKVVersion
				entryKVVersion = cachedKVVersion
				entryRevision = cachedHints.revision
			} else if pendingEnum != nil || aicodeUnconfirmed {
				// Do not treat unconfirmed local AICode metadata as verified prior metadata.
			} else if cachedHints.hasAICodeMetadata() {
				meta := normalizeAntigravityAICodeCatalogMetadata(&antigravityAICodeCatalogMetadata{
					Experiences:      cachedHints.AICodeExperiences,
					SurfaceConfig:    cachedHints.AICodeSurfaceConfig,
					UserTier:         cachedHints.AICodeUserTier,
					UserTierEndpoint: cachedHints.AICodeUserTierEndpoint,
					ExperimentFlags:  cachedHints.AICodeExperimentFlags,
					FlagsLoaded:      cachedHints.AICodeFlagsLoaded,
					RouteFingerprint: expectedSnapshotRouteFP,
				})
				if !hydratedFromPersisted {
					return meta, true
				}
				hydratedMeta = meta
				hasHydratedMeta = true
				entryKVVersion = cachedKVVersion
				entryRevision = cachedHints.revision
			} else if hydratedFromPersisted {
				entryKVVersion = cachedKVVersion
				entryRevision = cachedHints.revision
			}
		}
	}
	if meta, kvVersion, matched, kvActive := r.lookupAntigravityKVAICodeMetadata(ctx, auth); matched {
		if strings.TrimSpace(meta.RouteFingerprint) == expectedSnapshotRouteFP {
			if !meta.isEmpty() {
				if !allowKVSupersedeRevocation || kvVersion > revokedKVVersion {
					if allowKVSupersedeRevocation || (hasHydratedMeta && kvVersion > entryKVVersion) {
						r.refreshAntigravityCachedAICodeFromKV(cacheKey, activeGrantFP, expectedRouteFP, expectedSnapshotRouteFP, entryRevision, kvVersion, meta)
					}
					return meta, true
				}
				return antigravityAICodeCatalogMetadata{}, false
			}
			if kvActive {
				// Authoritative KV snapshot for this route has already been stripped of AICode
				// metadata; sync local cache and never fall through to stale persisted metadata.
				r.revokeAntigravityCachedAICodeFromKV(ctx, auth, cacheKey, effectiveAntigravityV1InternalEndpoint(auth), activeGrantFP, expectedRouteFP, expectedSnapshotRouteFP, kvVersion)
				return antigravityAICodeCatalogMetadata{}, false
			}
		}
	}
	if entryRevoked {
		return antigravityAICodeCatalogMetadata{}, false
	}
	if hasHydratedMeta {
		return hydratedMeta, true
	}
	endpoint := effectiveAntigravityV1InternalEndpoint(auth)
	if persisted, okPersisted := parsePersistedAntigravityCapabilityHints(auth.Metadata, antigravityProjectID(auth), endpoint); okPersisted && persisted.hasAICodeMetadata() {
		if strings.TrimSpace(persisted.grantFingerprint) == activeGrantFP &&
			strings.TrimSpace(persisted.routeFingerprint) == expectedRouteFP {
			return normalizeAntigravityAICodeCatalogMetadata(&antigravityAICodeCatalogMetadata{
				Experiences:      persisted.AICodeExperiences,
				SurfaceConfig:    persisted.AICodeSurfaceConfig,
				UserTier:         persisted.AICodeUserTier,
				UserTierEndpoint: persisted.AICodeUserTierEndpoint,
				ExperimentFlags:  persisted.AICodeExperimentFlags,
				FlagsLoaded:      persisted.AICodeFlagsLoaded,
				RouteFingerprint: expectedSnapshotRouteFP,
			}), true
		}
	}
	return antigravityAICodeCatalogMetadata{}, false
}

func (r *Runtime) probeAntigravityAICodeControlPlane(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, mode, proxyURL, userAgent string) (*antigravityAICodeConfigResponse, *antigravityAICodeLicensesResponse, string, antigravityAICodeProbeOutcome, antigravityAICodeLicenseOutcome) {
	if skipAntigravityAICodeProbeForTOS(auth, cfg) || hasExplicitAntigravityAICodeScopeDenial(auth) {
		return nil, nil, "", antigravityAICodeProbeStrictDenial, antigravityAICodeLicenseNotAttempted
	}
	if auth == nil {
		return nil, nil, "", antigravityAICodeProbeSkipped, antigravityAICodeLicenseNotAttempted
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey {
		if mode == config.AntigravityAICodeEndpointModeV1Alpha {
			return nil, nil, "", antigravityAICodeProbeStrictDenial, antigravityAICodeLicenseNotAttempted
		}
		return nil, nil, "", antigravityAICodeProbeSkipped, antigravityAICodeLicenseNotAttempted
	}
	refreshToken := extractAntigravityRefreshToken(auth)
	if refreshToken == "" {
		if mode == config.AntigravityAICodeEndpointModeV1Alpha {
			return nil, nil, "", antigravityAICodeProbeStrictDenial, antigravityAICodeLicenseNotAttempted
		}
		return nil, nil, "", antigravityAICodeProbeSkipped, antigravityAICodeLicenseNotAttempted
	}
	credKey := antigravityAICodeProbeCredentialKey(auth, refreshToken)
	if isAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()) {
		return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
	}

	aicodeToken, tokStatus, errTok := acquireAntigravityAICodeAccessToken(ctx, credKey, refreshToken, proxyURL)
	if errTok != nil || tokStatus != antigravityAICodeHTTPStatusSuccess || aicodeToken == "" {
		if tokStatus == antigravityAICodeHTTPStatusScopeInsufficient {
			return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
		}
		if isAntigravityAICodeProbeDenial(tokStatus) {
			return nil, nil, "", antigravityAICodeProbeStrictDenial, antigravityAICodeLicenseNotAttempted
		}
		log.Warnf("antigravity aicode probe: downscoped token acquisition failed: %v", errTok)
		return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
	}

	baseURL, hasExplicitBaseURL := resolveAntigravityAICodeProbeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeQuotaProject(auth)
	authMode := extractAntigravityAuthMode(auth)

	classifyFailure := func(status antigravityAICodeHTTPStatus, stage string, errVal error) antigravityAICodeProbeOutcome {
		log.Warnf("antigravity aicode probe: %s failed: %v", stage, errVal)
		switch status {
		case antigravityAICodeHTTPStatusScopeInsufficient:
			markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
			return antigravityAICodeProbeScopeCooldown
		case antigravityAICodeHTTPStatusUnsupported:
			return antigravityAICodeProbeUnsupported
		case antigravityAICodeHTTPStatusInvalidPayload:
			return antigravityAICodeProbeCatalogInvalid
		case antigravityAICodeHTTPStatusUnauthorized:
			evictAntigravityAICodeToken(credKey)
		}
		if isAntigravityAICodeProbeDenial(status) {
			return antigravityAICodeProbeStrictDenial
		}
		return antigravityAICodeProbeTransientError
	}

	cfgResp, cfgStatus, errCfg := fetchAntigravityAICodeConfigWithAuthMode(ctx, baseURL, proxyURL, aicodeToken, quotaProject, authMode, userAgent)
	if errCfg != nil || cfgStatus != antigravityAICodeHTTPStatusSuccess || cfgResp == nil {
		return nil, nil, "", classifyFailure(cfgStatus, "fetchConfig", errCfg), antigravityAICodeLicenseNotAttempted
	}

	resolvedBaseURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	// Prod/Preprod consistency protection: when prod enables preprod without an explicit
	// endpoint override, confirm and adopt config from the preprod endpoint.
	if preprodEnabled, _ := cfgResp.boolFlag(antigravityAICodeFlagUsePreprodEndpoint); !hasExplicitBaseURL && preprodEnabled {
		preprodBaseURL := strings.TrimRight(strings.TrimSpace(antigravityAICodePreprodEndpoint), "/")
		preprodResp, preprodStatus, errPreprod := fetchAntigravityAICodeConfigWithAuthMode(ctx, preprodBaseURL, proxyURL, aicodeToken, quotaProject, authMode, userAgent)
		if errPreprod != nil || preprodStatus != antigravityAICodeHTTPStatusSuccess || preprodResp == nil {
			outcome := classifyFailure(preprodStatus, "preprod fetchConfig", errPreprod)
			if outcome == antigravityAICodeProbeUnsupported {
				// The primary endpoint already implements this protocol.
				outcome = antigravityAICodeProbeCatalogInvalid
			}
			return nil, nil, "", outcome, antigravityAICodeLicenseNotAttempted
		}
		if preprodStillEnabled, _ := preprodResp.boolFlag(antigravityAICodeFlagUsePreprodEndpoint); !preprodStillEnabled {
			log.Warn("antigravity aicode probe: contradictory prod/preprod flag state (preprod returned use-aicode-preprod-endpoint=false); treating as transient error")
			return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
		}
		cfgResp = preprodResp
		resolvedBaseURL = preprodBaseURL
	}

	// Enforce Hub 2.36.0's 4 fetchConfig catalog gates before accepting v1alpha config.
	if errGate := validateAntigravityAICodeConfigCatalog(cfgResp); errGate != nil {
		log.Warnf("antigravity aicode probe: fetchConfig failed catalog gates: %v", errGate)
		return nil, nil, "", antigravityAICodeProbeCatalogInvalid, antigravityAICodeLicenseNotAttempted
	}

	var licensesResp *antigravityAICodeLicensesResponse
	licenseOutcome := antigravityAICodeLicenseNotAttempted
	fetchLicensesFlag, _ := cfgResp.boolFlag(antigravityAICodeFlagUseFetchLicenses)
	if mode == config.AntigravityAICodeEndpointModeV1Alpha || fetchLicensesFlag {
		licResp, licStatus, errLic := fetchAntigravityAICodeLicensesWithAuthMode(ctx, resolvedBaseURL, proxyURL, aicodeToken, quotaProject, authMode, userAgent)
		if errLic != nil || licStatus != antigravityAICodeHTTPStatusSuccess || licResp == nil {
			outcome := classifyFailure(licStatus, "fetchLicenses", errLic)
			switch outcome {
			case antigravityAICodeProbeStrictDenial, antigravityAICodeProbeScopeCooldown, antigravityAICodeProbeCatalogInvalid:
				return nil, nil, "", outcome, antigravityAICodeLicenseNotAttempted
			default:
				// A missing optional license RPC is not evidence that fetchConfig is unsupported.
				licenseOutcome = antigravityAICodeLicenseTransientError
			}
		} else {
			licensesResp = licResp
			licenseOutcome = antigravityAICodeLicenseSuccess
		}
	}

	return cfgResp, licensesResp, resolvedBaseURL, antigravityAICodeProbeSuccess, licenseOutcome
}

func (r *Runtime) probeAntigravityModelCatalog(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, aicodeMode string, baseURLs []string, proxyURL, accessToken, userAgent, cacheKey, routeFP, snapshotRouteFP string) (antigravityModelCapabilityHints, antigravityProbeStatus, bool) {
	if antigravityCatalogKnownDenied(auth, cfg, aicodeMode) {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusAuthError, true
	}
	aicodeTargetURL, _ := resolveAntigravityAICodeProbeBaseURL(auth)
	v1internalURLs := filterAntigravityNonAICodeBaseURLs(baseURLs, aicodeTargetURL, antigravityModelDefaultBaseURL)

	var (
		v1internalHints  antigravityModelCapabilityHints
		v1internalStatus = antigravityProbeStatusTransientError
	)
	fetchV1Internal := func() {
		if len(v1internalURLs) > 0 && strings.TrimSpace(accessToken) != "" {
			v1internalHints, v1internalStatus = r.probeAntigravityModelCapabilityHints(ctx, auth, v1internalURLs, proxyURL, accessToken, userAgent)
			if v1internalStatus == antigravityProbeStatusSuccess {
				v1internalHints.catalogEndpoint = antigravityAICodeEndpointFingerprint(v1internalURLs[0])
			}
		}
		if !isAntigravityBusinessAuth(auth) {
			v1internalHints.removeBusinessCatalogModels()
		}
	}
	explicit := aicodeMode == config.AntigravityAICodeEndpointModeV1Alpha
	if !explicit {
		fetchV1Internal()
	}
	if (!explicit && aicodeMode != config.AntigravityAICodeEndpointModeAuto) || (ctx != nil && ctx.Err() != nil) {
		return v1internalHints, v1internalStatus, false
	}
	if v1internalStatus == antigravityProbeStatusAuthError {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusAuthError, true
	}

	cfgResp, licensesResp, resolvedAICodeEndpoint, aicodeOutcome, licenseOutcome := r.probeAntigravityAICodeControlPlane(ctx, auth, cfg, aicodeMode, proxyURL, userAgent)
	if antigravityCatalogKnownDenied(auth, cfg, aicodeMode) {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusAuthError, true
	}
	switch aicodeOutcome {
	case antigravityAICodeProbeStrictDenial, antigravityAICodeProbeScopeCooldown:
		return antigravityModelCapabilityHints{}, antigravityProbeStatusAuthError, true
	case antigravityAICodeProbeCatalogInvalid, antigravityAICodeProbeTransientError:
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError, false
	case antigravityAICodeProbeUnsupported:
		if explicit && (ctx == nil || ctx.Err() == nil) {
			fetchV1Internal()
		}
		if v1internalStatus == antigravityProbeStatusAuthError {
			return antigravityModelCapabilityHints{}, antigravityProbeStatusAuthError, true
		}
		if v1internalStatus != antigravityProbeStatusSuccess || v1internalHints.ModelIDs == nil {
			return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError, false
		}
		return v1internalHints, antigravityProbeStatusSuccess, true
	}
	if aicodeOutcome == antigravityAICodeProbeSuccess && cfgResp != nil {
		out := mergeAntigravityAICodeConfigIntoHints(antigravityModelCapabilityHints{}, cfgResp, licensesResp, true)
		autoV1Internal := false
		if !explicit {
			jetski, _ := cfgResp.boolFlag(antigravityAICodeFlagUseJetskiEndpoint)
			migration, _ := cfgResp.boolFlag(antigravityAICodeFlagEnableInferenceTrafficMigration)
			preprod, _ := cfgResp.boolFlag(antigravityAICodeFlagUsePreprodEndpoint)
			autoV1Internal = !jetski && !migration && !preprod
			if autoV1Internal {
				if v1internalStatus != antigravityProbeStatusSuccess || v1internalHints.ModelIDs == nil {
					return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError, false
				}
				alpha := out
				out = v1internalHints
				out.AICodeExperiences = alpha.AICodeExperiences
				out.AICodeSurfaceConfig = alpha.AICodeSurfaceConfig
				out.AICodeExperimentFlags = alpha.AICodeExperimentFlags
				out.AICodeFlagsLoaded = alpha.AICodeFlagsLoaded
				out.AICodeUserTier = alpha.AICodeUserTier
			}
		}
		if !isAntigravityBusinessAuth(auth) {
			out.removeBusinessCatalogModels()
		}
		resolvedEndpointFP := antigravityAICodeEndpointFingerprint(resolvedAICodeEndpoint)
		if !autoV1Internal {
			out.catalogEndpoint = resolvedEndpointFP
		}
		switch licenseOutcome {
		case antigravityAICodeLicenseSuccess:
			if strings.TrimSpace(out.AICodeUserTier) != "" {
				out.AICodeUserTierEndpoint = resolvedEndpointFP
			} else {
				out.AICodeUserTierEndpoint = ""
			}
		case antigravityAICodeLicenseTransientError:
			if resolvedEndpointFP != "" {
				if prevMeta, okPrev := r.lookupVerifiedPriorAICodeMetadata(ctx, auth, cacheKey, routeFP, snapshotRouteFP); okPrev {
					if priorTier := strings.TrimSpace(prevMeta.UserTier); priorTier != "" &&
						antigravityAICodeEndpointFingerprint(prevMeta.UserTierEndpoint) == resolvedEndpointFP {
						out.AICodeUserTier = strings.Clone(priorTier)
						out.AICodeUserTierEndpoint = resolvedEndpointFP
					}
				}
			}
		}
		return out, antigravityProbeStatusSuccess, false
	}

	// Auto mode can use v1internal without probing v1alpha when no refresh grant exists.
	return v1internalHints, v1internalStatus, false
}

func (r *Runtime) fetchAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth) (string, antigravityModelCapabilityHints) {
	cacheKey, hints, _ := r.fetchAntigravityModelCapabilityHintsWithStatus(ctx, auth)
	return cacheKey, hints
}

func (r *Runtime) fetchAntigravityModelCapabilityHintsWithStatus(ctx context.Context, auth *coreauth.Auth) (string, antigravityModelCapabilityHints, bool) {
	if auth == nil {
		return "", antigravityModelCapabilityHints{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeAuth := r.resolveAntigravityProbeAuth(ctx, auth)
	if probeAuth == nil {
		return "", antigravityModelCapabilityHints{}, false
	}
	cfg := r.Config()
	aicodeMode := resolveAntigravityAICodeMode(cfg)
	baseURLs := effectiveAntigravityV1InternalBaseURLs(probeAuth)
	effectiveEndpoint := baseURLs[0]
	proxyURL := r.antigravityModelFetchProxyURLWithConfig(probeAuth, cfg)
	userAgent := resolveAntigravityModelUserAgent(probeAuth)
	cacheKey := r.antigravityCapabilityKeyForRoute(probeAuth, effectiveEndpoint, proxyURL, userAgent, aicodeMode)
	routeFP := antigravityCapabilityRouteFingerprintWithAICode(probeAuth, proxyURL, userAgent, aicodeMode)
	snapshotRouteFP := antigravitySnapshotRouteFingerprintForMode(probeAuth, aicodeMode)
	authID := antigravityPendingGrantAuthID(probeAuth)
	if authID == "" {
		authID = antigravityPendingGrantAuthID(auth)
	}
	activeGrantFP := antigravityAuthGrantFingerprint(probeAuth)
	accessToken := extractAccessToken(probeAuth)
	refreshToken := extractAntigravityRefreshToken(probeAuth)
	enumScope := antigravityModelEnumScopeForMode(probeAuth, aicodeMode)
	canProbe := accessToken != "" || (aicodeMode != config.AntigravityAICodeEndpointModeV1Internal && refreshToken != "")
	if !canProbe || ctx.Err() != nil {
		hints, evicted := r.cachedAntigravityHintsForKeyWithStatus(ctx, probeAuth, effectiveEndpoint, routeFP, cacheKey, aicodeMode)
		return cacheKey, hints, evicted
	}
	tokenOrGrant := accessToken
	if tokenOrGrant == "" {
		tokenOrGrant = activeGrantFP
	}
	failureKey := antigravityModelProbeKey(cacheKey, enumScope, tokenOrGrant)
	var grantEvicted atomic.Bool
	lookup := func() (antigravityCapabilityCacheEntry, bool) {
		if aicodeMode != config.AntigravityAICodeEndpointModeV1Internal {
			r.adoptAntigravityKVCatalogDenial(ctx, probeAuth, effectiveEndpoint, cacheKey, routeFP, snapshotRouteFP, enumScope, activeGrantFP, aicodeMode)
		}
		knownDenied := antigravityCatalogKnownDenied(probeAuth, cfg, aicodeMode)
		persisted, hasPersisted, persistedMismatched := r.persistedAntigravityHintsForAuth(probeAuth, effectiveEndpoint, routeFP, aicodeMode)
		kvAICodeRevoked := false
		var kvRevokedVersion int64
		if hasPersisted && persisted.hasAICodeMetadata() {
			antigravityCapabilityMu.RLock()
			cachedEntry := antigravityCapabilityCache[cacheKey]
			antigravityCapabilityMu.RUnlock()
			if cachedEntry.hints.ModelIDs == nil || antigravityCapabilityEntryMismatchesGrant(cachedEntry, activeGrantFP, enumScope) {
				kvAICodeRevoked, kvRevokedVersion = r.isAntigravityKVAICodeRevokedForRoute(ctx, probeAuth, snapshotRouteFP)
				if kvAICodeRevoked && persisted.aicodeKVVersion > 0 && kvRevokedVersion > 0 && persisted.aicodeKVVersion > kvRevokedVersion {
					kvAICodeRevoked = false
					kvRevokedVersion = 0
				}
			}
		}
		var (
			entry            antigravityCapabilityCacheEntry
			canReuse         bool
			shouldPersist    bool
			persistHints     antigravityModelCapabilityHints
			expectedPreStrip *antigravityModelCapabilityHints
		)
		func() {
			antigravityCapabilityMu.Lock()
			defer antigravityCapabilityMu.Unlock()
			var exists bool
			entry, exists = antigravityCapabilityCache[cacheKey]
			_, pendingGrant := antigravityPendingGrantVerification[authID]
			grantMismatch := antigravityCapabilityEntryMismatchesGrant(entry, activeGrantFP, enumScope)
			if grantMismatch {
				grantEvicted.Store(true)
				delete(antigravityCapabilityCache, cacheKey)
				entry = antigravityCapabilityCacheEntry{}
				exists = false
				markAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
				pendingGrant = true
			} else if pendingGrant {
				grantEvicted.Store(true)
			} else if entry.hints.ModelIDs == nil && persistedMismatched {
				grantEvicted.Store(true)
				markAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
				pendingGrant = true
			}
			if entry.hints.ModelIDs == nil && hasPersisted {
				if !pendingGrant || (activeGrantFP != "" && strings.TrimSpace(persisted.grantFingerprint) == activeGrantFP) {
					var (
						preStrip antigravityModelCapabilityHints
						stripped bool
					)
					entry, preStrip, stripped = seedAntigravityCapabilityCacheLocked(cacheKey, persisted, routeFP, snapshotRouteFP, aicodeMode, activeGrantFP, enumScope, kvAICodeRevoked, kvRevokedVersion)
					if entry.hints.ModelIDs != nil {
						exists = true
						if pendingGrant {
							clearAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
							pendingGrant = false
						}
						if stripped {
							shouldPersist = true
							persistHints = entry.hints.clone()
							preStripCopy := preStrip.clone()
							expectedPreStrip = &preStripCopy
						}
					}
				}
			}
			now := antigravityNowFunc()
			if exists {
				entry.lastUsed = now
				antigravityCapabilityCache[cacheKey] = entry
			}
			routeMatch := entry.hints.routeFingerprint == "" || entry.hints.routeFingerprint == routeFP
			fresh := !pendingGrant && entry.hints.modelEnumScope == enumScope && routeMatch && now.Before(entry.expiresAt)
			if !fresh {
				// An expired or different scope's publication is not eligible for retry.
				entry.pendingEnum = nil
			}
			canReuse = (fresh && (entry.pendingEnum == nil || entry.pendingEnum.version > 0) && entry.pendingAICodeKVStrip == nil) || now.Before(antigravityAuthFailureCache[failureKey].nextRetry)
			if (len(entry.hints.ModelIDs) != 0 || entry.hints.hasAICodeMetadata()) && knownDenied {
				canReuse = false
			}
		}()
		if shouldPersist {
			r.queueAntigravityHintPersistenceWithExpected(context.WithoutCancel(ctx), probeAuth, cacheKey, effectiveEndpoint, persistHints, expectedPreStrip)
		}
		return entry, canReuse
	}
	if entry, cached := lookup(); cached {
		if entry.pendingAICodeKVStrip != nil {
			r.retryPendingAntigravityKVAICodeStrip(ctx, probeAuth.ID, cacheKey, entry)
			return cacheKey, sanitizedAntigravityCapabilityHints(entry), grantEvicted.Load()
		}
		if reconciledHints, reconciled := r.publishAntigravityModelEnums(ctx, probeAuth.ID, cacheKey, entry); reconciled {
			return cacheKey, reconciledHints, grantEvicted.Load()
		}
		return cacheKey, sanitizedAntigravityCapabilityHints(entry), grantEvicted.Load()
	}

	resultCh := antigravityCapabilityGroup.DoChan(failureKey, func() (any, error) {
		if entry, cached := lookup(); cached {
			if entry.pendingAICodeKVStrip != nil {
				r.retryPendingAntigravityKVAICodeStrip(ctx, probeAuth.ID, cacheKey, entry)
				return sanitizedAntigravityCapabilityHints(entry), nil
			}
			if reconciledHints, reconciled := r.publishAntigravityModelEnums(ctx, probeAuth.ID, cacheKey, entry); reconciled {
				return reconciledHints, nil
			}
			return sanitizedAntigravityCapabilityHints(entry), nil
		}
		probeCtx, finish, active := r.beginAntigravityAccountProbe(ctx, probeAuth, cacheKey, failureKey, accessToken)
		if !active {
			hints, evicted := r.cachedAntigravityHintsForKeyWithStatus(ctx, probeAuth, effectiveEndpoint, routeFP, cacheKey, aicodeMode)
			if evicted {
				grantEvicted.Store(true)
			}
			return hints, nil
		}
		defer finish()
		revision := antigravityProbeSequence.Add(1)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[cacheKey]
		if antigravityCapabilityEntryMismatchesGrant(entry, activeGrantFP, enumScope) {
			grantEvicted.Store(true)
			markAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
			entry = antigravityCapabilityCacheEntry{}
		}
		entry.probeRevision, entry.lastUsed, entry.pending = revision, antigravityNowFunc(), true
		antigravityCapabilityCache[cacheKey] = entry
		antigravityCapabilityMu.Unlock()
		defer func() {
			antigravityCapabilityMu.Lock()
			current := antigravityCapabilityCache[cacheKey]
			if current.probeRevision == revision {
				current.pending = false
				antigravityCapabilityCache[cacheKey] = current
			}
			antigravityCapabilityMu.Unlock()
		}()
		select {
		case antigravityProbeSlots <- struct{}{}:
		case <-probeCtx.Done():
			entry, _ := lookup()
			return sanitizedAntigravityCapabilityHints(entry), nil
		}
		defer func() { <-antigravityProbeSlots }()

		enumVersion, enumEnabled := r.reserveAntigravityModelEnumVersion(probeCtx, enumScope)
		hints, status, suppressAICodeMetadata := r.probeAntigravityModelCatalog(probeCtx, probeAuth, cfg, aicodeMode, baseURLs, proxyURL, accessToken, userAgent, cacheKey, routeFP, snapshotRouteFP)
		antigravityCapabilityMu.Lock()
		current := antigravityCapabilityCache[cacheKey]
		if probeCtx.Err() != nil || current.probeRevision != revision {
			mismatched := antigravityCapabilityEntryMismatchesGrant(current, activeGrantFP, enumScope)
			_, pendingGrant := antigravityPendingGrantVerification[authID]
			antigravityCapabilityMu.Unlock()
			if mismatched || pendingGrant {
				grantEvicted.Store(true)
				return antigravityModelCapabilityHints{}, nil
			}
			return sanitizedAntigravityCapabilityHints(current), nil
		}
		now := antigravityNowFunc()
		for key, other := range antigravityCapabilityCache {
			if key != cacheKey && !other.pending && other.pendingAICodeKVStrip == nil && now.Sub(other.lastUsed) > 2*antigravityCapabilityCacheTTL {
				delete(antigravityCapabilityCache, key)
			}
		}
		for key, failure := range antigravityAuthFailureCache {
			if now.Sub(failure.lastFailure) > 2*antigravityCapabilityCacheTTL {
				delete(antigravityAuthFailureCache, key)
			}
		}
		catalogDenied := status == antigravityProbeStatusAuthError && suppressAICodeMetadata
		if status == antigravityProbeStatusSuccess && hints.ModelIDs != nil {
			hints.revision = revision
			hints.modelEnumScope = enumScope
			hints.routeFingerprint = routeFP
			hints.grantFingerprint = activeGrantFP
			current.snapshotRouteFingerprint = snapshotRouteFP
			current.pendingEnum = nil
			if enumEnabled {
				current.pendingEnum = &antigravityModelEnumPublication{version: enumVersion}
				if enumVersion > 0 {
					modelsMap := hints.modelEnums
					if modelsMap == nil {
						modelsMap = make(map[string]string)
					}
					current.pendingEnum.models = modelsMap
					current.pendingEnum.thinkingGroups = hints.thinkingGroups
					current.pendingEnum.thinkingWebSearch = hints.thinkingWebSearch
					current.pendingEnum.deprecatedReroutes = maps.Clone(hints.DeprecatedModelReroutes)
					current.pendingEnum.deprecatedEnums = maps.Clone(hints.DeprecatedModelEnums)
					current.pendingEnum.adaptiveThinkingModels = sortedAntigravityModelIDSlice(hints.AdaptiveThinkingModelIDs)
					current.pendingEnum.thoughtCirculationModels = sortedAntigravityModelIDSlice(hints.ThoughtCirculationModelIDs)
					current.pendingEnum.deferredToolLoadingModels = sortedAntigravityModelIDSlice(hints.DeferredToolLoadingModelIDs)
					current.pendingEnum.tieredModelIDs = hints.TieredModelIDs.clone()
					current.pendingEnum.midConversationDeveloperInstructionsModels = sortedAntigravityModelIDSlice(hints.MidConversationDeveloperInstructionsModelIDs)
					current.pendingEnum.modelThinkingLevels = maps.Clone(hints.ModelThinkingLevels)
					current.pendingEnum.aicodeExperiences = maps.Clone(hints.AICodeExperiences)
					current.pendingEnum.aicodeSurfaceConfig = hints.AICodeSurfaceConfig.clone()
					current.pendingEnum.aicodeUserTier = strings.Clone(hints.AICodeUserTier)
					current.pendingEnum.aicodeUserTierEndpoint = antigravityAICodeEndpointFingerprint(hints.AICodeUserTierEndpoint)
					current.pendingEnum.aicodeExperimentFlags = maps.Clone(hints.AICodeExperimentFlags)
					current.pendingEnum.aicodeFlagsLoaded = hints.AICodeFlagsLoaded
					current.pendingEnum.routeFingerprint = snapshotRouteFP
					current.pendingEnum.catalogEndpoint = hints.catalogEndpoint
				}
			}
			hints.modelEnums = nil
			hints.thinkingGroups = nil
			hints.thinkingWebSearch = nil
			current.aicodeUnconfirmed = enumEnabled && hints.hasAICodeMetadata()
			current.aicodeMetadataRevoked = suppressAICodeMetadata
			current.hydratedFromPersisted = false
			current.revokedFromKV = false
			current.revokedKVVersion = 0
			current.kvVersion = 0
			current.revocationExpectedHints = nil
			current.revocationExpectedRevision = 0
			if hints.hasAICodeMetadata() || !enumEnabled {
				current.pendingAICodeKVStrip = nil
			}
			current.hints, current.expiresAt, current.lastUsed = hints.clone(), now.Add(antigravityCapabilityCacheTTL), now
			antigravityCapabilityCache[cacheKey] = current
			delete(antigravityAuthFailureCache, failureKey)
			clearAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
			antigravityCapabilityMu.Unlock()
			if reconciledHints, reconciled := r.publishAntigravityModelEnums(probeCtx, probeAuth.ID, cacheKey, current); reconciled {
				return reconciledHints, nil
			}
			return sanitizedAntigravityCapabilityHints(current), nil
		}
		antigravityAuthFailureCache[failureKey] = nextAntigravityFailure(antigravityAuthFailureCache[failureKey], now, rand.Int64N)
		retained := antigravityModelCapabilityHints{}
		var (
			pendingStrip         *antigravityAICodeKVStripPending
			persistRevokedHints  antigravityModelCapabilityHints
			shouldPersistRevoked bool
			retryExistingStrip   bool
		)
		if antigravityCapabilityEntryMismatchesGrant(current, activeGrantFP, enumScope) {
			grantEvicted.Store(true)
			markAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
			delete(antigravityCapabilityCache, cacheKey)
		} else if _, pendingGrant := antigravityPendingGrantVerification[authID]; pendingGrant {
			grantEvicted.Store(true)
		} else {
			if suppressAICodeMetadata {
				// Revoke stale AICode control-plane metadata even when v1internal returned 503.
				var fallbackModels map[string]string
				if current.pendingEnum != nil && len(current.pendingEnum.models) > 0 {
					fallbackModels = maps.Clone(current.pendingEnum.models)
				} else if current.pendingAICodeKVStrip != nil && len(current.pendingAICodeKVStrip.models) > 0 {
					fallbackModels = maps.Clone(current.pendingAICodeKVStrip.models)
				}
				if catalogDenied {
					current.hints = antigravityEmptyCatalog(current.hints)
					current.expiresAt = time.Time{}
					fallbackModels = nil
				}
				_ = current.hints.clearAICodeMetadata()
				current.pendingEnum = nil
				current.aicodeUnconfirmed = false
				current.aicodeMetadataRevoked = true
				current.hydratedFromPersisted = false
				current.revokedFromKV = false
				current.revokedKVVersion = 0
				current.revocationExpectedHints = nil
				current.revocationExpectedRevision = 0
				if snapshotRouteFP != "" {
					current.snapshotRouteFingerprint = snapshotRouteFP
				}
				if current.hints.ModelIDs != nil {
					// Increment hints revision so stripped metadata is persisted back to
					// credential metadata, clearing older persisted aicode* fields.
					current.hints.revision = revision
					if current.hints.modelEnumScope == "" {
						current.hints.modelEnumScope = enumScope
					}
					if current.hints.routeFingerprint == "" {
						current.hints.routeFingerprint = routeFP
					}
					if current.hints.grantFingerprint == "" {
						current.hints.grantFingerprint = activeGrantFP
					}
					shouldPersistRevoked = true
					persistRevokedHints = current.hints.clone()
				}
				if enumEnabled && enumScope != "" {
					if enumVersion > 0 {
						if current.pendingAICodeKVStrip == nil ||
							current.pendingAICodeKVStrip.scope != enumScope ||
							current.pendingAICodeKVStrip.routeFingerprint != snapshotRouteFP ||
							enumVersion > current.pendingAICodeKVStrip.version {
							pendingStrip = &antigravityAICodeKVStripPending{
								scope:            enumScope,
								routeFingerprint: snapshotRouteFP,
								version:          enumVersion,
								models:           fallbackModels,
								catalogDenied:    catalogDenied,
							}
							current.pendingAICodeKVStrip = pendingStrip
						} else {
							pendingStrip = current.pendingAICodeKVStrip
						}
					} else if current.pendingAICodeKVStrip != nil &&
						current.pendingAICodeKVStrip.version > 0 &&
						current.pendingAICodeKVStrip.scope == enumScope &&
						current.pendingAICodeKVStrip.routeFingerprint == snapshotRouteFP &&
						(!catalogDenied || current.pendingAICodeKVStrip.catalogDenied) {
						// Preserve an earlier valid pre-probe strip version rather than replacing it with 0.
						pendingStrip = current.pendingAICodeKVStrip
					} else {
						// No pre-probe version was reserved; record version 0 so we never
						// retroactively mint a higher version and instead re-probe after backoff.
						pendingStrip = &antigravityAICodeKVStripPending{
							scope:            enumScope,
							routeFingerprint: snapshotRouteFP,
							version:          0,
							models:           fallbackModels,
							catalogDenied:    catalogDenied,
						}
						current.pendingAICodeKVStrip = pendingStrip
					}
				}
				antigravityCapabilityCache[cacheKey] = current
			} else if current.pendingAICodeKVStrip != nil {
				retryExistingStrip = true
			}
			retained = sanitizedAntigravityCapabilityHints(current)
		}
		antigravityCapabilityMu.Unlock()
		if shouldPersistRevoked {
			r.queueAntigravityHintPersistence(context.WithoutCancel(ctx), probeAuth, cacheKey, effectiveEndpoint, persistRevokedHints)
		}
		if suppressAICodeMetadata {
			if pendingStrip != nil {
				r.retryPendingAntigravityKVAICodeStrip(probeCtx, probeAuth.ID, cacheKey, current)
			} else if errStrip := r.revokeAntigravityKV(probeCtx, probeAuth.ID, &antigravityAICodeKVStripPending{
				scope: enumScope, version: enumVersion, routeFingerprint: snapshotRouteFP, catalogDenied: catalogDenied,
			}); errStrip != nil {
				if probeCtx.Err() == nil {
					log.Warnf("antigravity kv aicode strip failed for auth %s: %v", probeAuth.ID, errStrip)
				}
			}
		} else if retryExistingStrip {
			r.retryPendingAntigravityKVAICodeStrip(probeCtx, probeAuth.ID, cacheKey, current)
		} else {
			r.storeAntigravityModelEnums(probeCtx, probeAuth.ID, enumScope, nil)
		}
		if status == antigravityProbeStatusSuccess && len(hints.WebSearchModelIDs) > 0 {
			retained.WebSearchModelIDs = hints.WebSearchModelIDs
		}
		return retained, nil
	})
	select {
	case <-ctx.Done():
		entry, _ := lookup()
		return cacheKey, sanitizedAntigravityCapabilityHints(entry), grantEvicted.Load()
	case result := <-resultCh:
		if result.Err != nil || result.Val == nil {
			entry, _ := lookup()
			return cacheKey, sanitizedAntigravityCapabilityHints(entry), grantEvicted.Load()
		}
		return cacheKey, result.Val.(antigravityModelCapabilityHints).clone(), grantEvicted.Load()
	}
}

func (r *Runtime) antigravityModelFetchProxyURL(auth *coreauth.Auth) string {
	var cfg *config.Config
	if r != nil {
		cfg = r.Config()
	}
	return r.antigravityModelFetchProxyURLWithConfig(auth, cfg)
}

func (r *Runtime) antigravityModelFetchProxyURLWithConfig(auth *coreauth.Auth, cfg *config.Config) string {
	if auth != nil {
		if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
			return proxyURL
		}
		if auth.Metadata != nil {
			if proxyURL, ok := auth.Metadata["proxy_url"].(string); ok {
				if trimmed := strings.TrimSpace(proxyURL); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.ProxyURL)
	}
	return ""
}

func antigravityModelBaseURLs(auth *coreauth.Auth) []string {
	if endpoints := antigravityAdminEndpointCandidates(auth, "base_urls", "baseUrls", "base_url", "baseUrl"); len(endpoints) != 0 {
		return endpoints
	}
	if endpoint := normalizeAntigravityAdminEndpoint(os.Getenv("ANTIGRAVITY_MODEL_ENDPOINT_URL")); endpoint != "" {
		return []string{endpoint}
	}
	return []string{antigravityModelDefaultBaseURL}
}

func applyAntigravityFetchedModelCapabilities(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	if len(models) == 0 || len(hints.WebSearchModelIDs) == 0 {
		return models
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := normalizeAntigravityFetchedModelID(model.ID)
		if _, ok := hints.WebSearchModelIDs[modelID]; !ok {
			continue
		}
		if model.NativeCapabilities != nil && model.NativeCapabilities.WebSearch != nil && !*model.NativeCapabilities.WebSearch {
			continue
		}
		var capabilities registry.NativeCapabilities
		if model.NativeCapabilities != nil {
			capabilities = *model.NativeCapabilities
		}
		enabled := true
		capabilities.WebSearch = &enabled
		model.NativeCapabilities = &capabilities
	}
	return models
}

func filterAntigravityModels(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	filtered := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model != nil {
			if _, ok := hints.ModelIDs[normalizeAntigravityFetchedModelID(model.ID)]; ok {
				filtered = append(filtered, model)
			}
		}
	}
	return filtered
}

func cloneAntigravityModelInfo(src *ModelInfo) *ModelInfo {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Providers = slices.Clone(src.Providers)
	cp.SupportedGenerationMethods = slices.Clone(src.SupportedGenerationMethods)
	cp.SupportedParameters = slices.Clone(src.SupportedParameters)
	cp.SupportedInputModalities = slices.Clone(src.SupportedInputModalities)
	cp.SupportedOutputModalities = slices.Clone(src.SupportedOutputModalities)
	if src.Thinking != nil {
		thinkingCopy := *src.Thinking
		thinkingCopy.Levels = slices.Clone(src.Thinking.Levels)
		thinkingCopy.Modes = slices.Clone(src.Thinking.Modes)
		cp.Thinking = &thinkingCopy
	}
	if src.NativeCapabilities != nil {
		capsCopy := *src.NativeCapabilities
		if src.NativeCapabilities.WebSearch != nil {
			ws := *src.NativeCapabilities.WebSearch
			capsCopy.WebSearch = &ws
		}
		cp.NativeCapabilities = &capsCopy
	}
	return &cp
}

func cloneAntigravityModelInfos(models []*ModelInfo) []*ModelInfo {
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if cloned := cloneAntigravityModelInfo(model); cloned != nil {
			out = append(out, cloned)
		}
	}
	return out
}

func setAntigravityModelWebSearch(model *ModelInfo, enabled bool) {
	if model == nil || !enabled {
		return
	}
	if model.NativeCapabilities != nil && model.NativeCapabilities.WebSearch != nil && !*model.NativeCapabilities.WebSearch {
		return
	}
	var capabilities registry.NativeCapabilities
	if model.NativeCapabilities != nil {
		capabilities = *model.NativeCapabilities
	}
	ws := true
	capabilities.WebSearch = &ws
	model.NativeCapabilities = &capabilities
}

func synthesizeAntigravityDeprecatedModelInfos(models, staticModels []*ModelInfo, hints antigravityModelCapabilityHints, excluded []string, business bool) []*ModelInfo {
	if hints.ModelIDs == nil || len(hints.DeprecatedModelReroutes) == 0 {
		return models
	}
	byID := make(map[string]*ModelInfo, len(models))
	for _, m := range models {
		if m != nil {
			byID[normalizeAntigravityFetchedModelID(m.ID)] = m
		}
	}
	staticByID := make(map[string]*ModelInfo, len(staticModels))
	for _, m := range staticModels {
		if m != nil {
			staticByID[normalizeAntigravityFetchedModelID(m.ID)] = m
		}
	}
	oldIDs := make([]string, 0, len(hints.DeprecatedModelReroutes))
	for oldID := range hints.DeprecatedModelReroutes {
		oldIDs = append(oldIDs, oldID)
	}
	slices.Sort(oldIDs)
	for _, oldID := range oldIDs {
		normOld := normalizeAntigravityFetchedModelID(oldID)
		if normOld == "" || (!business && isAntigravityBusinessModel(normOld)) || antigravityCatalogModelExcluded(normOld, excluded) {
			continue
		}
		if _, alreadyPresent := byID[normOld]; alreadyPresent {
			continue
		}
		targetID, _, ok := hints.resolveDeprecatedModel(normOld)
		if !ok || targetID == "" {
			continue
		}
		normTarget := normalizeAntigravityFetchedModelID(targetID)
		if _, targetAvailable := hints.ModelIDs[normTarget]; !targetAvailable || antigravityCatalogModelExcluded(normTarget, excluded) {
			continue
		}
		if isAntigravityBusinessModel(normTarget) && (!business || hints.catalogModels[normTarget] == nil) {
			continue
		}
		_, wsTarget := hints.WebSearchModelIDs[normTarget]
		_, wsOld := hints.WebSearchModelIDs[normOld]
		hasWS := wsTarget || wsOld
		var created *ModelInfo
		if base := byID[normTarget]; base != nil {
			created = cloneAntigravityModelInfo(base)
		} else if staticTarget := staticByID[normTarget]; staticTarget != nil {
			created = cloneAntigravityModelInfo(staticTarget)
		} else if staticOld := staticByID[normOld]; staticOld != nil {
			created = cloneAntigravityModelInfo(staticOld)
		} else {
			continue
		}
		created.ID = normOld
		created.Description = ""
		created.Name = normOld
		created.SourceModelID = normTarget
		if created.DisplayName != "" {
			created.DisplayName = normOld
		}
		setAntigravityModelWebSearch(created, hasWS)
		models = append(models, created)
		byID[normOld] = created
	}
	return models
}

func antigravityAuthKind(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey {
		return coreauth.AuthKindAPIKey
	}
	authKind := ""
	if auth.Attributes != nil {
		authKind = strings.ToLower(strings.TrimSpace(auth.Attributes["auth_kind"]))
	}
	if authKind == "" {
		if kind, _ := auth.AccountInfo(); strings.EqualFold(kind, "api_key") {
			authKind = "apikey"
		}
	}
	return authKind
}

func (r *Runtime) antigravityModelsForHints(auth *coreauth.Auth, hints antigravityModelCapabilityHints) []*ModelInfo {
	r.cfgMu.RLock()
	cfg := r.cfg
	r.cfgMu.RUnlock()
	models, _ := r.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, cfg)
	return models
}

func (r *Runtime) antigravityModelsAndCandidatesForHintsWithConfig(auth *coreauth.Auth, hints antigravityModelCapabilityHints, cfg *config.Config) ([]*ModelInfo, []*ModelInfo) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	authKind := antigravityAuthKind(auth)
	excluded := r.oauthExcludedModels(cfg, "antigravity", authKind)
	if auth != nil && auth.Attributes != nil {
		if val, ok := auth.Attributes["excluded_models"]; ok && strings.TrimSpace(val) != "" {
			excluded = strings.Split(val, ",")
		}
	}
	business := isAntigravityBusinessAuth(auth)
	staticModels := registry.GetAntigravityModels()
	baseModels := staticModels
	var candidateModels []*ModelInfo
	if hints.ModelIDs != nil {
		baseModels = filterAntigravityModels(staticModels, hints)
		baseModels = slices.DeleteFunc(baseModels, func(model *ModelInfo) bool {
			id := normalizeAntigravityFetchedModelID(model.ID)
			return isAntigravityBusinessModel(id) && (!business || hints.catalogModels[id] == nil)
		})
		baseModels = appendDistinctModels(baseModels, hints.publicCatalogModels(business))
		candidateModels = cloneAntigravityModelInfos(baseModels)
		candidateModels = synthesizeAntigravityDeprecatedModelInfos(candidateModels, staticModels, hints, nil, business)
		baseModels = synthesizeAntigravityDeprecatedModelInfos(baseModels, staticModels, hints, excluded, business)
	} else {
		candidateModels = cloneAntigravityModelInfos(baseModels)
	}
	baseModels = applyAntigravityFetchedModelCapabilities(baseModels, hints)
	baseModels = appendDistinctModels(baseModels, r.pluginModelsForProvider("antigravity"))
	models, _ := applyOAuthModelConfig(cfg, "antigravity", authKind, baseModels, excluded)
	candidateModels = applyAntigravityFetchedModelCapabilities(candidateModels, hints)
	candidateModels = appendDistinctModels(candidateModels, r.pluginModelsForProvider("antigravity"))
	_, candidates := applyOAuthModelConfig(cfg, "antigravity", authKind, candidateModels, nil)
	var prefix string
	if auth != nil {
		prefix = auth.Prefix
	}
	models = applyModelPrefixes(models, prefix, cfg.ForceModelPrefix)
	return models, candidates
}

// WaitAntigravityProbes waits for any in-flight asynchronous Antigravity capability probes to complete.
func (r *Runtime) WaitAntigravityProbes() {
	if r == nil {
		return
	}
	r.antigravityProbeWg.Wait()
}

func antigravityAuthModelSettingsEqual(a, b *coreauth.Auth) bool {
	return a != nil && b != nil &&
		strings.EqualFold(strings.TrimSpace(a.Provider), strings.TrimSpace(b.Provider)) &&
		strings.TrimSpace(a.Prefix) == strings.TrimSpace(b.Prefix) &&
		a.Disabled == b.Disabled &&
		(a.Status == coreauth.StatusDisabled) == (b.Status == coreauth.StatusDisabled) &&
		antigravityAuthKind(a) == antigravityAuthKind(b) &&
		extractAntigravityAuthMode(a) == extractAntigravityAuthMode(b) &&
		hasExplicitAntigravityAICodeScopeDenial(a) == hasExplicitAntigravityAICodeScopeDenial(b) &&
		maps.Equal(a.Attributes, b.Attributes)
}

func (r *Runtime) applyAntigravityModelHints(ctx context.Context, auth *coreauth.Auth, providerKey string, hints antigravityModelCapabilityHints, expectedKey string) {
	if r == nil || auth == nil || auth.ID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || r.antigravityCapabilityKey(auth) != expectedKey {
		return
	}
	if hints.ModelIDs == nil && len(hints.WebSearchModelIDs) == 0 {
		return
	}
	if r.coreManager != nil {
		if current, exists := r.coreManager.GetByID(auth.ID); exists {
			if current == nil || current.Disabled || current.Status == coreauth.StatusDisabled ||
				!antigravityAuthModelSettingsEqual(current, auth) || r.antigravityCapabilityKey(current) != expectedKey {
				return
			}
		}
	}

	r.cfgMu.RLock()
	models, candidates := r.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, r.cfg)
	antigravityCapabilityMu.Lock()
	entry := antigravityCapabilityCache[expectedKey]
	if hints.ModelIDs != nil && entry.hints.revision != hints.revision {
		antigravityCapabilityMu.Unlock()
		r.cfgMu.RUnlock()
		return
	}
	r.registerResolvedModelsForAuth(auth, providerKey, models, candidates)
	if hints.ModelIDs != nil {
		entry.appliedRevision = hints.revision
		antigravityCapabilityCache[expectedKey] = entry
	}
	antigravityCapabilityMu.Unlock()
	r.cfgMu.RUnlock()

	if r.coreManager != nil {
		r.coreManager.ReconcileRegistryModelStates(ctx, auth.ID)
		r.coreManager.RefreshSchedulerEntry(auth.ID)
	}
}

func (r *Runtime) asyncProbeAntigravityCapabilities(ctx context.Context, auth *coreauth.Auth, providerKey string) {
	r.queueAntigravityModelRefresh(ctx, auth, providerKey)
}

func (r *Runtime) revokeStaleAntigravityRegisteredModels(ctx context.Context, auth *coreauth.Auth, expectedKey string) {
	if r == nil || auth == nil || auth.ID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || r.antigravityCapabilityKey(auth) != expectedKey {
		return
	}
	if r.coreManager != nil {
		if current, exists := r.coreManager.GetByID(auth.ID); exists {
			if current == nil || !antigravityAuthModelSettingsEqual(current, auth) || r.antigravityCapabilityKey(current) != expectedKey {
				return
			}
		}
	}
	registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	if r.coreManager != nil {
		r.coreManager.ReconcileRegistryModelStates(ctx, auth.ID)
		r.coreManager.RefreshSchedulerEntry(auth.ID)
	}
}

func (r *Runtime) probeAndRegisterAntigravityModels(ctx context.Context, auth *coreauth.Auth, providerKey string) (string, antigravityModelCapabilityHints) {
	expectedKey, hints, grantEvicted := r.fetchAntigravityModelCapabilityHintsWithStatus(ctx, auth)
	if hints.ModelIDs == nil && grantEvicted {
		r.revokeStaleAntigravityRegisteredModels(ctx, auth, expectedKey)
		return expectedKey, hints
	}
	r.applyAntigravityModelHints(ctx, auth, providerKey, hints, expectedKey)
	return expectedKey, hints
}

func antigravityPersistedAICodeIdentityMatches(stored, expected antigravityModelCapabilityHints) bool {
	if expectedGrant := strings.TrimSpace(expected.grantFingerprint); expectedGrant != "" &&
		strings.TrimSpace(stored.grantFingerprint) != "" &&
		strings.TrimSpace(stored.grantFingerprint) != expectedGrant {
		return false
	}
	if expectedRoute := strings.TrimSpace(expected.routeFingerprint); expectedRoute != "" &&
		strings.TrimSpace(stored.routeFingerprint) != "" &&
		strings.TrimSpace(stored.routeFingerprint) != expectedRoute {
		return false
	}
	if expectedScope := strings.TrimSpace(expected.modelEnumScope); expectedScope != "" &&
		strings.TrimSpace(stored.modelEnumScope) != "" &&
		strings.TrimSpace(stored.modelEnumScope) != expectedScope {
		return false
	}
	return true
}

func antigravityPersistedAICodeMetadataEqual(a, b antigravityModelCapabilityHints) bool {
	if !antigravityPersistedAICodeIdentityMatches(a, b) {
		return false
	}
	normA := normalizeAntigravityAICodeCatalogMetadata(&antigravityAICodeCatalogMetadata{
		Experiences:      a.AICodeExperiences,
		SurfaceConfig:    a.AICodeSurfaceConfig,
		UserTier:         a.AICodeUserTier,
		UserTierEndpoint: a.AICodeUserTierEndpoint,
		ExperimentFlags:  a.AICodeExperimentFlags,
		FlagsLoaded:      a.AICodeFlagsLoaded,
	})
	normB := normalizeAntigravityAICodeCatalogMetadata(&antigravityAICodeCatalogMetadata{
		Experiences:      b.AICodeExperiences,
		SurfaceConfig:    b.AICodeSurfaceConfig,
		UserTier:         b.AICodeUserTier,
		UserTierEndpoint: b.AICodeUserTierEndpoint,
		ExperimentFlags:  b.AICodeExperimentFlags,
		FlagsLoaded:      b.AICodeFlagsLoaded,
	})
	return normA.FlagsLoaded == normB.FlagsLoaded &&
		normA.UserTier == normB.UserTier &&
		normA.UserTierEndpoint == normB.UserTierEndpoint &&
		maps.Equal(normA.Experiences, normB.Experiences) &&
		maps.Equal(normA.ExperimentFlags, normB.ExperimentFlags) &&
		normA.SurfaceConfig.equal(normB.SurfaceConfig)
}

func shouldAbortAntigravityRevocationPersist(existing *coreauth.Auth, endpoint string, revocationKVVersion int64, expectedPersistedHints *antigravityModelCapabilityHints) bool {
	if existing == nil {
		return true
	}
	stored, okStored := parsePersistedAntigravityCapabilityHints(existing.Metadata, antigravityProjectID(existing), endpoint)
	if !okStored {
		if existing.Metadata != nil {
			if rawMap, okMap := existing.Metadata[antigravityPersistedHintsMetaKey].(map[string]any); okMap {
				if rawKVVer := parsePersistedAntigravityInt64(rawMap["aicode_kv_version"]); rawKVVer > 0 && rawKVVer > revocationKVVersion {
					return true
				}
			}
		}
		return expectedPersistedHints != nil
	}
	if stored.aicodeKVVersion > 0 {
		if stored.aicodeKVVersion > revocationKVVersion {
			return true
		}
		if stored.aicodeKVVersion < revocationKVVersion {
			if expectedPersistedHints != nil && !antigravityPersistedAICodeIdentityMatches(stored, *expectedPersistedHints) {
				return true
			}
			return false
		}
		if expectedPersistedHints != nil && expectedPersistedHints.aicodeKVVersion > 0 && stored.aicodeKVVersion != expectedPersistedHints.aicodeKVVersion {
			return true
		}
	}
	if expectedPersistedHints != nil && !antigravityPersistedAICodeMetadataEqual(stored, *expectedPersistedHints) {
		return true
	}
	return false
}

func effectiveAntigravityRevocationKVVersion(baseVersion int64, entry antigravityCapabilityCacheEntry) int64 {
	ver := baseVersion
	if entry.revokedKVVersion > ver {
		ver = entry.revokedKVVersion
	}
	if entry.pendingAICodeKVStrip != nil && entry.pendingAICodeKVStrip.version > ver {
		ver = entry.pendingAICodeKVStrip.version
	}
	return ver
}

func (r *Runtime) persistAntigravityCapabilityHints(ctx context.Context, req *antigravityHintPersistRequest) bool {
	if r == nil || req == nil || req.auth == nil || req.auth.ID == "" || req.routeKey == "" || req.hints.ModelIDs == nil || req.hints.revision == 0 {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	auth := req.auth
	expectedKey := req.routeKey
	endpoint := req.endpoint
	hints := req.hints.clone()
	revocationWriteBack := req.revocationWriteBack
	expectedPersistedHints := req.expectedPersistedHints
	isValidEntry := func(entry antigravityCapabilityCacheEntry) bool {
		if entry.hints.ModelIDs == nil || entry.hints.revision != hints.revision || entry.persistedRevision >= hints.revision {
			return false
		}
		if revocationWriteBack && !entry.aicodeMetadataRevoked {
			return false
		}
		if (entry.pendingEnum != nil || entry.aicodeUnconfirmed) && (entry.hints.hasAICodeMetadata() || hints.hasAICodeMetadata()) {
			return false
		}
		return true
	}
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[expectedKey]
	valid := isValidEntry(entry)
	revokedKVVersion := effectiveAntigravityRevocationKVVersion(req.revocationKVVersion, entry)
	checkKVRevocation := valid &&
		(revocationWriteBack || entry.aicodeMetadataRevoked) &&
		entry.pendingAICodeKVStrip == nil &&
		entry.pendingEnum == nil &&
		(entry.revokedFromKV || revokedKVVersion > 0)
	if !revocationWriteBack && hints.hasAICodeMetadata() && hints.aicodeKVVersion <= 0 && entry.kvVersion > 0 {
		hints.aicodeKVVersion = entry.kvVersion
	}
	if expectedPersistedHints == nil && revocationWriteBack &&
		entry.revocationExpectedHints != nil &&
		entry.revocationExpectedRevision == hints.revision {
		cloned := entry.revocationExpectedHints.clone()
		expectedPersistedHints = &cloned
	}
	entryGrantFP := strings.TrimSpace(entry.hints.grantFingerprint)
	entryRouteFP := strings.TrimSpace(entry.hints.routeFingerprint)
	entrySnapshotRouteFP := strings.TrimSpace(entry.snapshotRouteFingerprint)
	antigravityCapabilityMu.RUnlock()
	if !valid {
		return false
	}

	probeAuth := r.resolveAntigravityProbeAuth(ctx, auth)
	if checkKVRevocation && probeAuth != nil {
		aicodeMode := resolveAntigravityAICodeMode(r.Config())
		expectedSnapshotRouteFP := entrySnapshotRouteFP
		if expectedSnapshotRouteFP == "" {
			expectedSnapshotRouteFP = antigravitySnapshotRouteFingerprintForMode(probeAuth, aicodeMode)
		}
		if meta, kvVersion, matched, _ := r.lookupAntigravityKVAICodeMetadata(ctx, probeAuth); matched {
			if strings.TrimSpace(meta.RouteFingerprint) == expectedSnapshotRouteFP && !meta.isEmpty() && kvVersion > revokedKVVersion {
				activeGrantFP := entryGrantFP
				if activeGrantFP == "" {
					activeGrantFP = antigravityAuthGrantFingerprint(probeAuth)
				}
				r.refreshAntigravityCachedAICodeFromKV(expectedKey, activeGrantFP, entryRouteFP, expectedSnapshotRouteFP, hints.revision, kvVersion, meta)
				return false
			}
		}
	}

	project := antigravityProjectID(probeAuth)
	if strings.TrimSpace(hints.grantFingerprint) == "" {
		hints.grantFingerprint = antigravityAuthGrantFingerprint(probeAuth)
	}
	value := buildPersistedAntigravityCapabilityHintsValue(project, endpoint, hints)
	if value == nil {
		return false
	}

	markPersisted := func() {
		antigravityCapabilityMu.Lock()
		current := antigravityCapabilityCache[expectedKey]
		if current.hints.revision == hints.revision && current.persistedRevision < hints.revision {
			current.persistedRevision = hints.revision
			if current.revocationExpectedRevision == hints.revision {
				current.revocationExpectedHints = nil
				current.revocationExpectedRevision = 0
			}
			antigravityCapabilityCache[expectedKey] = current
		}
		antigravityCapabilityMu.Unlock()
	}

	if r.clusterAdapter != nil && r.clusterAdapter.Enabled() {
		mutator, ok := r.clusterAdapter.(coreauth.StateMutator)
		if !ok || mutator == nil {
			return false
		}
		alreadyCurrent := false
		changed := false
		updated, errMutate := mutator.MutateAuthState(ctx, auth.ID, func(existing *coreauth.Auth) coreauth.StateMutation {
			if existing == nil || existing.Disabled || existing.Status == coreauth.StatusDisabled ||
				!strings.EqualFold(strings.TrimSpace(existing.Provider), "antigravity") ||
				r.antigravityCapabilityKey(existing) != expectedKey {
				return coreauth.StateMutationUnchanged
			}
			antigravityCapabilityMu.RLock()
			currentEntry := antigravityCapabilityCache[expectedKey]
			stillValid := isValidEntry(currentEntry)
			effectiveRevokedKVVersion := effectiveAntigravityRevocationKVVersion(revokedKVVersion, currentEntry)
			effectiveExpectedHints := expectedPersistedHints
			if effectiveExpectedHints == nil && revocationWriteBack &&
				currentEntry.revocationExpectedHints != nil &&
				currentEntry.revocationExpectedRevision == hints.revision {
				cloned := currentEntry.revocationExpectedHints.clone()
				effectiveExpectedHints = &cloned
			}
			antigravityCapabilityMu.RUnlock()
			if !stillValid {
				return coreauth.StateMutationUnchanged
			}
			if existing.Metadata != nil && persistedAntigravityHintsEqual(existing.Metadata[antigravityPersistedHintsMetaKey], value) {
				alreadyCurrent = true
				return coreauth.StateMutationUnchanged
			}
			if revocationWriteBack && shouldAbortAntigravityRevocationPersist(existing, endpoint, effectiveRevokedKVVersion, effectiveExpectedHints) {
				return coreauth.StateMutationUnchanged
			}
			if existing.Metadata == nil {
				existing.Metadata = make(map[string]any)
			}
			existing.Metadata[antigravityPersistedHintsMetaKey] = value
			changed = true
			return coreauth.StateMutationChanged
		})
		if errMutate != nil {
			return false
		}
		if changed || alreadyCurrent {
			markPersisted()
			if updated != nil && r.coreManager != nil {
				_, _ = r.UpdateAuthInMemory(ctx, updated)
			}
		}
		return false
	}

	if r.coreManager == nil {
		return false
	}
	if hook := antigravityPersistBeforeCoreMutateHook.Load(); hook != nil && *hook != nil {
		(*hook)(auth.ID)
	}
	alreadyCurrent := false
	_, accepted, errMutate := r.coreManager.MutateByID(ctx, auth.ID, func(current *coreauth.Auth) (bool, error) {
		if current == nil || current.Disabled || current.Status == coreauth.StatusDisabled ||
			!strings.EqualFold(strings.TrimSpace(current.Provider), "antigravity") ||
			r.antigravityCapabilityKey(current) != expectedKey {
			return false, nil
		}
		antigravityCapabilityMu.RLock()
		currentEntry := antigravityCapabilityCache[expectedKey]
		stillValid := isValidEntry(currentEntry)
		effectiveRevokedKVVersion := effectiveAntigravityRevocationKVVersion(revokedKVVersion, currentEntry)
		effectiveExpectedHints := expectedPersistedHints
		if effectiveExpectedHints == nil && revocationWriteBack &&
			currentEntry.revocationExpectedHints != nil &&
			currentEntry.revocationExpectedRevision == hints.revision {
			cloned := currentEntry.revocationExpectedHints.clone()
			effectiveExpectedHints = &cloned
		}
		antigravityCapabilityMu.RUnlock()
		if !stillValid {
			return false, nil
		}
		if current.Metadata != nil && persistedAntigravityHintsEqual(current.Metadata[antigravityPersistedHintsMetaKey], value) {
			alreadyCurrent = true
			return false, nil
		}
		if revocationWriteBack && shouldAbortAntigravityRevocationPersist(current, endpoint, effectiveRevokedKVVersion, effectiveExpectedHints) {
			return false, nil
		}
		if current.Metadata == nil {
			current.Metadata = make(map[string]any)
		}
		current.Metadata[antigravityPersistedHintsMetaKey] = value
		return true, nil
	})
	if errMutate != nil {
		return false
	}
	if accepted || alreadyCurrent {
		markPersisted()
	}
	return false
}

func (r *Runtime) queueAntigravityModelRefresh(ctx context.Context, auth *coreauth.Auth, provider string) {
	if r == nil || auth == nil || auth.ID == "" || auth.Disabled || auth.Status == coreauth.StatusDisabled {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	r.cfgMu.RLock()
	lifetime := r.antigravityContext
	r.cfgMu.RUnlock()
	if lifetime != nil && lifetime.Err() != nil {
		return
	}
	probeAuth := r.resolveAntigravityProbeAuth(ctx, auth)
	token := extractAccessToken(probeAuth)
	aicodeMode := resolveAntigravityAICodeMode(r.Config())
	if token == "" && (aicodeMode == config.AntigravityAICodeEndpointModeV1Internal || extractAntigravityRefreshToken(probeAuth) == "") {
		return
	}
	request := &antigravityModelRefreshRequest{
		ctx:      ctx,
		auth:     probeAuth.Clone(),
		provider: provider,
	}
	probe := &antigravityAccountProbe{
		auth:     request.auth,
		routeKey: r.antigravityCapabilityKey(request.auth),
		token:    token,
	}
	r.antigravityProbeMu.Lock()
	if ctx.Err() != nil || !r.antigravityAccountProbeCurrent(probe) {
		r.antigravityProbeMu.Unlock()
		return
	}
	if r.antigravityRefreshPending == nil {
		r.antigravityRefreshPending = make(map[string]*antigravityModelRefreshRequest)
	}
	_, running := r.antigravityRefreshPending[auth.ID]
	r.antigravityRefreshPending[auth.ID] = request
	if !running {
		r.antigravityProbeWg.Add(1)
	}
	r.antigravityProbeMu.Unlock()
	if !running {
		go r.runAntigravityAccountRefresh(auth.ID)
	}
}

func (r *Runtime) runAntigravityAccountRefresh(authID string) {
	defer r.antigravityProbeWg.Done()
	defer r.signalAntigravityModelRefresh()
	for {
		r.antigravityProbeMu.Lock()
		request := r.antigravityRefreshPending[authID]
		if request == nil {
			delete(r.antigravityRefreshPending, authID)
			r.antigravityProbeMu.Unlock()
			return
		}
		r.antigravityRefreshPending[authID] = nil
		r.antigravityProbeMu.Unlock()
		r.executeAntigravityModelRefresh(request)
	}
}

func (r *Runtime) executeAntigravityModelRefresh(request *antigravityModelRefreshRequest) {
	if request == nil || request.ctx.Err() != nil {
		return
	}
	probeCtx, cancel := context.WithCancel(request.ctx)
	defer cancel()
	r.cfgMu.RLock()
	lifetime := r.antigravityContext
	r.cfgMu.RUnlock()
	if lifetime != nil {
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		if lifetime.Err() != nil {
			return
		}
	}
	expectedKey, hints := r.probeAndRegisterAntigravityModels(probeCtx, request.auth, request.provider)
	if hints.ModelIDs != nil {
		r.queueAntigravityHintPersistence(context.WithoutCancel(request.ctx), request.auth, expectedKey, effectiveAntigravityV1InternalEndpoint(request.auth), hints)
	}
}

func (r *Runtime) beginAntigravityAccountProbe(parent context.Context, auth *coreauth.Auth, routeKey, flightKey, token string) (context.Context, func(), bool) {
	ctx, cancel := context.WithCancel(parent)
	r.cfgMu.RLock()
	lifetime := r.antigravityContext
	r.cfgMu.RUnlock()
	var stop func() bool
	if lifetime != nil {
		stop = context.AfterFunc(lifetime, cancel)
		if lifetime.Err() != nil {
			cancel()
		}
	}
	probe := &antigravityAccountProbe{
		auth:      auth.Clone(),
		routeKey:  routeKey,
		flightKey: flightKey,
		token:     token,
		cancel:    cancel,
	}
	r.antigravityProbeMu.Lock()
	valid := ctx.Err() == nil && r.antigravityAccountProbeCurrent(probe)
	if valid {
		if r.antigravityAccountProbes == nil {
			r.antigravityAccountProbes = make(map[string]map[*antigravityAccountProbe]struct{})
		}
		if r.antigravityAccountProbes[auth.ID] == nil {
			r.antigravityAccountProbes[auth.ID] = make(map[*antigravityAccountProbe]struct{})
		}
		r.antigravityAccountProbes[auth.ID][probe] = struct{}{}
	}
	r.antigravityProbeMu.Unlock()
	cleanup := func() {
		cancel()
		if stop != nil {
			stop()
		}
		r.antigravityProbeMu.Lock()
		delete(r.antigravityAccountProbes[auth.ID], probe)
		if len(r.antigravityAccountProbes[auth.ID]) == 0 {
			delete(r.antigravityAccountProbes, auth.ID)
		}
		r.antigravityProbeMu.Unlock()
		r.signalAntigravityModelRefresh()
	}
	if !valid {
		cleanup()
		return ctx, func() {}, false
	}
	return ctx, cleanup, true
}

func (r *Runtime) antigravityAccountProbeCurrent(probe *antigravityAccountProbe) bool {
	if probe == nil || probe.auth == nil {
		return false
	}
	current := probe.auth
	if r != nil && r.coreManager != nil && probe.auth.ID != "" {
		var exists bool
		current, exists = r.coreManager.GetByID(probe.auth.ID)
		if !exists || current == nil {
			return false
		}
	}
	if current.Disabled || current.Status == coreauth.StatusDisabled ||
		!antigravityAuthModelSettingsEqual(current, probe.auth) ||
		r.antigravityCapabilityKey(current) != probe.routeKey {
		return false
	}
	if currentToken := extractAccessToken(current); currentToken != "" && currentToken != probe.token {
		return false
	}
	return true
}

func (r *Runtime) queueAntigravityHintPersistence(ctx context.Context, auth *coreauth.Auth, expectedKey, endpoint string, hints antigravityModelCapabilityHints) {
	r.queueAntigravityHintPersistenceWithExpected(ctx, auth, expectedKey, endpoint, hints, nil)
}

func (r *Runtime) queueAntigravityHintPersistenceWithExpected(ctx context.Context, auth *coreauth.Auth, expectedKey, endpoint string, hints antigravityModelCapabilityHints, expectedPersistedHints *antigravityModelCapabilityHints) {
	if r == nil || auth == nil || auth.ID == "" || auth.Disabled || auth.Status == coreauth.StatusDisabled || expectedKey == "" || hints.ModelIDs == nil || hints.revision == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	r.cfgMu.RLock()
	lifetime := r.antigravityContext
	r.cfgMu.RUnlock()
	if lifetime != nil && lifetime.Err() != nil {
		return
	}
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[expectedKey]
	stale := entry.hints.ModelIDs == nil ||
		entry.hints.revision != hints.revision ||
		entry.persistedRevision >= hints.revision ||
		((entry.pendingEnum != nil || entry.aicodeUnconfirmed) && (entry.hints.hasAICodeMetadata() || hints.hasAICodeMetadata()))
	revocationWriteBack := entry.aicodeMetadataRevoked
	revocationKVVersion := effectiveAntigravityRevocationKVVersion(0, entry)
	if !revocationWriteBack && hints.hasAICodeMetadata() && hints.aicodeKVVersion <= 0 && entry.kvVersion > 0 {
		hints.aicodeKVVersion = entry.kvVersion
	}
	var entryExpectedHints *antigravityModelCapabilityHints
	if revocationWriteBack &&
		entry.revocationExpectedHints != nil &&
		entry.revocationExpectedRevision == hints.revision {
		cloned := entry.revocationExpectedHints.clone()
		entryExpectedHints = &cloned
	}
	antigravityCapabilityMu.RUnlock()
	if stale {
		return
	}
	var expectedCopy *antigravityModelCapabilityHints
	if expectedPersistedHints != nil {
		cloned := expectedPersistedHints.clone()
		expectedCopy = &cloned
	} else if entryExpectedHints != nil {
		expectedCopy = entryExpectedHints
	}
	request := &antigravityHintPersistRequest{
		ctx:                    ctx,
		auth:                   auth.Clone(),
		routeKey:               expectedKey,
		endpoint:               endpoint,
		hints:                  hints.clone(),
		revocationWriteBack:    revocationWriteBack,
		revocationKVVersion:    revocationKVVersion,
		expectedPersistedHints: expectedCopy,
	}
	r.antigravityProbeMu.Lock()
	if ctx.Err() != nil || !r.antigravityHintPersistCurrent(request) {
		r.antigravityProbeMu.Unlock()
		return
	}
	if r.antigravityPersistPending == nil {
		r.antigravityPersistPending = make(map[string]*antigravityHintPersistRequest)
	}
	queued, running := r.antigravityPersistPending[auth.ID]
	if queued != nil && queued.hints.revision > request.hints.revision {
		r.antigravityProbeMu.Unlock()
		return
	}
	if active := r.antigravityPersistActive[auth.ID]; active != nil && (active.hints.revision < request.hints.revision || active.routeKey != request.routeKey) {
		if active.cancel != nil {
			active.cancel()
		}
	}
	r.antigravityPersistPending[auth.ID] = request
	if !running {
		r.antigravityProbeWg.Add(1)
	}
	r.antigravityProbeMu.Unlock()
	if !running {
		go r.runAntigravityHintPersistence(auth.ID)
	}
}

func (r *Runtime) runAntigravityHintPersistence(authID string) {
	defer r.antigravityProbeWg.Done()
	defer r.signalAntigravityModelRefresh()
	for {
		r.antigravityProbeMu.Lock()
		request := r.antigravityPersistPending[authID]
		if request == nil {
			delete(r.antigravityPersistPending, authID)
			delete(r.antigravityPersistActive, authID)
			r.antigravityProbeMu.Unlock()
			return
		}
		r.antigravityPersistPending[authID] = nil
		persistCtx, cancel := context.WithCancel(request.ctx)
		request.cancel = cancel
		if r.antigravityPersistActive == nil {
			r.antigravityPersistActive = make(map[string]*antigravityHintPersistRequest)
		}
		r.antigravityPersistActive[authID] = request
		r.antigravityProbeMu.Unlock()
		r.executeAntigravityHintPersistence(persistCtx, cancel, request)
	}
}

func (r *Runtime) executeAntigravityHintPersistence(persistCtx context.Context, cancel context.CancelFunc, request *antigravityHintPersistRequest) {
	defer cancel()
	if request == nil || persistCtx.Err() != nil {
		return
	}
	r.cfgMu.RLock()
	lifetime := r.antigravityContext
	r.cfgMu.RUnlock()
	if lifetime != nil {
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		if lifetime.Err() != nil {
			return
		}
	}
	if r.persistAntigravityCapabilityHints(persistCtx, request) && request.ctx.Err() == nil {
		r.queueAntigravityHintPersistenceWithExpected(request.ctx, request.auth, request.routeKey, request.endpoint, request.hints, request.expectedPersistedHints)
	}
}

func (r *Runtime) antigravityHintPersistCurrent(request *antigravityHintPersistRequest) bool {
	if request == nil || request.auth == nil {
		return false
	}
	current := request.auth
	if r != nil && r.coreManager != nil && request.auth.ID != "" {
		var exists bool
		current, exists = r.coreManager.GetByID(request.auth.ID)
		if !exists || current == nil {
			return false
		}
	}
	return !current.Disabled && current.Status != coreauth.StatusDisabled &&
		strings.EqualFold(strings.TrimSpace(current.Provider), strings.TrimSpace(request.auth.Provider)) &&
		r.antigravityCapabilityKey(current) == request.routeKey
}

func (r *Runtime) cancelStaleAntigravityProbes(authID string) {
	if r == nil {
		return
	}
	r.antigravityProbeMu.Lock()
	for id, probes := range r.antigravityAccountProbes {
		if authID != "" && id != authID {
			continue
		}
		for probe := range probes {
			if !r.antigravityAccountProbeCurrent(probe) {
				probe.cancel()
				antigravityCapabilityGroup.Forget(probe.flightKey)
				delete(probes, probe)
			}
		}
		if len(probes) == 0 {
			delete(r.antigravityAccountProbes, id)
		}
	}
	for id, active := range r.antigravityPersistActive {
		if authID != "" && id != authID {
			continue
		}
		if active != nil && !r.antigravityHintPersistCurrent(active) {
			if active.cancel != nil {
				active.cancel()
			}
		}
	}
	for id, pending := range r.antigravityPersistPending {
		if authID != "" && id != authID {
			continue
		}
		if pending != nil && !r.antigravityHintPersistCurrent(pending) {
			r.antigravityPersistPending[id] = nil
		}
	}
	r.antigravityProbeMu.Unlock()
	r.signalAntigravityModelRefresh()
}

func (r *Runtime) antigravityModelRefreshWake() chan struct{} {
	r.antigravityProbeMu.Lock()
	defer r.antigravityProbeMu.Unlock()
	if r.antigravityRefreshWake == nil {
		r.antigravityRefreshWake = make(chan struct{}, 1)
	}
	return r.antigravityRefreshWake
}

func (r *Runtime) signalAntigravityModelRefresh() {
	if r == nil {
		return
	}
	select {
	case r.antigravityModelRefreshWake() <- struct{}{}:
	default:
	}
}

func (r *Runtime) refreshAntigravityModels(ctx context.Context) {
	if r == nil || r.coreManager == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.cancelStaleAntigravityProbes("")
	for _, auth := range r.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
			continue
		}
		snapshot := r.resolveAntigravityProbeAuth(ctx, auth)
		if snapshot == nil {
			continue
		}
		key := r.antigravityCapabilityKey(snapshot)
		aicodeMode := resolveAntigravityAICodeMode(r.Config())
		token := extractAccessToken(snapshot)
		refreshToken := extractAntigravityRefreshToken(snapshot)
		if token == "" && (aicodeMode == config.AntigravityAICodeEndpointModeV1Internal || refreshToken == "") {
			continue
		}
		tokenOrGrant := token
		if tokenOrGrant == "" {
			tokenOrGrant = antigravityAuthGrantFingerprint(snapshot)
		}
		enumScope := antigravityModelEnumScopeForMode(snapshot, aicodeMode)
		failureKey := antigravityModelProbeKey(key, enumScope, tokenOrGrant)
		hasModels := len(registry.GetGlobalRegistry().GetModelsForClient(snapshot.ID)) > 0 ||
			registry.GetGlobalRegistry().GetModelCandidatesForClient(snapshot.ID) != nil
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[key]
		_, pendingGrant := antigravityPendingGrantVerification[strings.TrimSpace(snapshot.ID)]
		registered := entry.appliedRevision == entry.hints.revision && hasModels
		persisted := entry.hints.ModelIDs == nil || entry.persistedRevision == entry.hints.revision
		hasPendingKVStrip := entry.pendingAICodeKVStrip != nil
		now := antigravityNowFunc()
		fresh := (!pendingGrant && entry.hints.modelEnumScope == enumScope && now.Before(entry.expiresAt) && registered && persisted && entry.pendingEnum == nil && !entry.aicodeUnconfirmed && !hasPendingKVStrip) || now.Before(antigravityAuthFailureCache[failureKey].nextRetry)
		antigravityCapabilityMu.RUnlock()
		if hasPendingKVStrip {
			r.retryPendingAntigravityKVAICodeStrip(ctx, snapshot.ID, key, entry)
		}
		if fresh && !(registered && (len(entry.hints.ModelIDs) > 0 || entry.hints.hasAICodeMetadata()) && antigravityCatalogKnownDenied(snapshot, r.Config(), aicodeMode)) {
			continue
		}
		r.scheduleAntigravityModelRefresh(ctx, snapshot)
	}
}

func (r *Runtime) scheduleAntigravityModelRefresh(ctx context.Context, auth *coreauth.Auth) {
	r.queueAntigravityModelRefresh(ctx, auth, "antigravity")
}

func (r *Runtime) nextAntigravityModelRefreshDelay() time.Duration {
	now := antigravityNowFunc()
	next := now.Add(antigravityRefreshScanInterval)
	if r == nil || r.coreManager == nil {
		return antigravityRefreshScanInterval
	}
	for _, auth := range r.coreManager.List() {
		if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
			continue
		}
		key := r.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.RLock()
		expiry := antigravityCapabilityCache[key].expiresAt
		if expiry.After(now) && expiry.Before(next) {
			next = expiry
		}
		for fk, failure := range antigravityAuthFailureCache {
			if strings.HasPrefix(fk, key+"/") && failure.nextRetry.After(now) && failure.nextRetry.Before(next) {
				next = failure.nextRetry
			}
		}
		antigravityCapabilityMu.RUnlock()
	}
	return next.Sub(now)
}

func (r *Runtime) runAntigravityModelRefresh(ctx context.Context) {
	wake := r.antigravityModelRefreshWake()
	delay := r.nextAntigravityModelRefreshDelay()
	deadline := antigravityNowFunc().Add(delay)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			delay = r.nextAntigravityModelRefreshDelay()
			earlier := antigravityNowFunc().Add(delay)
			if earlier.Before(deadline) {
				deadline = earlier
				timer.Reset(delay)
			}
			continue
		case <-timer.C:
			r.refreshAntigravityModels(ctx)
		}
		delay = r.nextAntigravityModelRefreshDelay()
		deadline = antigravityNowFunc().Add(delay)
		timer.Reset(delay)
	}
}
