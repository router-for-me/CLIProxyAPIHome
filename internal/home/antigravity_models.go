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
// Home's Hub 2.35.2 floor (cl=1029311855) so OAuth and probe requests stay
// aligned even when go.mod pins an older SDK release.
func AntigravityRequestUserAgent(configured string) string {
	return defaultAntigravityModelUserAgent(configured)
}

var (
	// ErrAntigravityAICodeScopeInsufficient indicates the credential cannot mint
	// a downscoped auth/aicode token due to missing refresh_token, missing scope,
	// or an active scope-insufficient cooldown.
	ErrAntigravityAICodeScopeInsufficient = errors.New("antigravity aicode scope insufficient")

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

type antigravityCapabilityCacheEntry struct {
	hints                    antigravityModelCapabilityHints
	expiresAt                time.Time
	lastUsed                 time.Time
	probeRevision            uint64
	appliedRevision          uint64
	persistedRevision        uint64
	snapshotRouteFingerprint string
	pending                  bool
	pendingEnum              *antigravityModelEnumPublication
}

type antigravityAICodeProbeTokenEntry struct {
	accessToken string
	expiresAt   time.Time
}

type antigravityAICodeProbeOutcome int

const (
	antigravityAICodeProbeSkipped antigravityAICodeProbeOutcome = iota
	antigravityAICodeProbeSuccess
	antigravityAICodeProbeTransientError
	antigravityAICodeProbeScopeCooldown
)

type antigravityAICodeLicenseOutcome int

const (
	antigravityAICodeLicenseNotAttempted antigravityAICodeLicenseOutcome = iota
	antigravityAICodeLicenseSuccess
	antigravityAICodeLicenseTransientError
	antigravityAICodeLicenseScopeInsufficient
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
	antigravityNowFunc                  = time.Now
	antigravityModelUserAgent           = defaultAntigravityModelUserAgent
	antigravityCapabilityMu             sync.RWMutex
	antigravityCapabilityCache          = make(map[string]antigravityCapabilityCacheEntry)
	antigravityAuthFailureCache         = make(map[string]antigravityFailureState)
	antigravityPendingGrantVerification = make(map[string]string)
	antigravityCapabilityGroup          singleflight.Group
	antigravityProbeSequence            atomic.Uint64
	antigravityProbeSlots               = make(chan struct{}, antigravityProbeMaxWorkers)
	antigravityAICodeMu                 sync.Mutex
	antigravityAICodeTokenCache         = make(map[string]antigravityAICodeProbeTokenEntry)
	antigravityAICodeCooldownCache      = make(map[string]time.Time)
	antigravityAICodeTokenGroup         singleflight.Group
)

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
	AdaptiveThinkingModelIDs    map[string]struct{}
	ThoughtCirculationModelIDs  map[string]struct{}
	DeferredToolLoadingModelIDs map[string]struct{}

	// AICode v1alpha control-plane metadata.
	AICodeExperiences      map[string]string
	AICodeSurfaceConfig    *antigravityAICodeSurfaceConfig
	AICodeUserTier         string
	AICodeUserTierEndpoint string
	AICodeExperimentFlags  map[string]bool
	AICodeFlagsLoaded      bool

	routeFingerprint string
	grantFingerprint string

	// Catalog fields are only retained for the pending KV publication.
	modelEnums        map[string]string
	thinkingGroups    map[string]map[string]int
	thinkingWebSearch map[string]bool
}

func (h antigravityModelCapabilityHints) clone() antigravityModelCapabilityHints {
	return antigravityModelCapabilityHints{
		WebSearchModelIDs:           maps.Clone(h.WebSearchModelIDs),
		ModelIDs:                    maps.Clone(h.ModelIDs),
		modelEnumScope:              h.modelEnumScope,
		revision:                    h.revision,
		DeprecatedModelReroutes:     maps.Clone(h.DeprecatedModelReroutes),
		DeprecatedModelEnums:        maps.Clone(h.DeprecatedModelEnums),
		AdaptiveThinkingModelIDs:    maps.Clone(h.AdaptiveThinkingModelIDs),
		ThoughtCirculationModelIDs:  maps.Clone(h.ThoughtCirculationModelIDs),
		DeferredToolLoadingModelIDs: maps.Clone(h.DeferredToolLoadingModelIDs),
		AICodeExperiences:           maps.Clone(h.AICodeExperiences),
		AICodeSurfaceConfig:         h.AICodeSurfaceConfig.clone(),
		AICodeUserTier:              strings.Clone(h.AICodeUserTier),
		AICodeUserTierEndpoint:      strings.Clone(h.AICodeUserTierEndpoint),
		AICodeExperimentFlags:       maps.Clone(h.AICodeExperimentFlags),
		AICodeFlagsLoaded:           h.AICodeFlagsLoaded,
		routeFingerprint:            strings.Clone(h.routeFingerprint),
		grantFingerprint:            strings.Clone(h.grantFingerprint),
	}
}

func (h antigravityModelCapabilityHints) hasAICodeMetadata() bool {
	return h.AICodeFlagsLoaded ||
		len(h.AICodeExperiences) > 0 ||
		!h.AICodeSurfaceConfig.isEmpty() ||
		strings.TrimSpace(h.AICodeUserTier) != "" ||
		len(h.AICodeExperimentFlags) > 0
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
	ctx      context.Context
	auth     *coreauth.Auth
	routeKey string
	endpoint string
	hints    antigravityModelCapabilityHints
	cancel   context.CancelFunc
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

func resetAntigravityAICodeProbeCaches() {
	antigravityAICodeMu.Lock()
	antigravityAICodeTokenCache = make(map[string]antigravityAICodeProbeTokenEntry)
	antigravityAICodeCooldownCache = make(map[string]time.Time)
	antigravityAICodeTokenGroup = singleflight.Group{}
	antigravityAICodeMu.Unlock()
}

func extractAntigravityRefreshToken(auth *coreauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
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

func appendAntigravityRawBaseURLCandidates(dst []string, rawValue any) []string {
	switch typed := rawValue.(type) {
	case string:
		for _, part := range strings.Split(typed, ",") {
			dst = append(dst, part)
		}
	case []string:
		dst = append(dst, typed...)
	case []any:
		for _, item := range typed {
			if s, ok := item.(string); ok {
				dst = append(dst, s)
			}
		}
	}
	return dst
}

// resolveAntigravityCustomAICodeBaseURL scans all credential base_url / base_urls
// candidates in deterministic priority order, validates each raw value before
// trimming via validateAntigravityCustomAICodeBaseURL, skips invalid candidates
// (such as cleartext HTTP or control characters), and returns the first valid
// HTTPS Google AICode URL.
func resolveAntigravityCustomAICodeBaseURL(auth *coreauth.Auth) (string, bool) {
	if auth == nil {
		return "", false
	}
	var candidates []string
	if auth.Attributes != nil {
		if raw, ok := auth.Attributes["base_url"]; ok {
			candidates = append(candidates, raw)
		}
	}
	if auth.Metadata != nil {
		for _, key := range []string{"base_url", "baseUrl"} {
			if raw, ok := auth.Metadata[key].(string); ok {
				candidates = append(candidates, raw)
			}
		}
	}
	if auth.Attributes != nil {
		if raw, ok := auth.Attributes["base_urls"]; ok && raw != "" {
			candidates = appendAntigravityRawBaseURLCandidates(candidates, raw)
		}
	}
	if auth.Metadata != nil {
		if raw, ok := auth.Metadata["base_urls"]; ok && raw != nil {
			candidates = appendAntigravityRawBaseURLCandidates(candidates, raw)
		}
	}
	for _, raw := range candidates {
		if validated, ok := validateAntigravityCustomAICodeBaseURL(raw); ok {
			return validated, true
		}
	}
	return "", false
}

func resolveAntigravityExplicitAICodeBaseURL(auth *coreauth.Auth) (baseURL string, explicit bool) {
	if trimmedEnv := strings.TrimRight(strings.TrimSpace(os.Getenv("AICODE_ENDPOINT_URL")), "/"); trimmedEnv != "" {
		return trimmedEnv, true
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
	identity := strings.TrimSpace(auth.ID)
	if identity == "" {
		identity = "anon"
	}
	return fmt.Sprintf("%q/%d/%x", identity, max(auth.CredentialIdentityVersion, 1), sha256.Sum256([]byte(refreshToken)))
}

func isAntigravityAICodeScopeCooldown(credKey string, now time.Time) bool {
	if credKey == "" {
		return false
	}
	antigravityAICodeMu.Lock()
	defer antigravityAICodeMu.Unlock()
	until, ok := antigravityAICodeCooldownCache[credKey]
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	delete(antigravityAICodeCooldownCache, credKey)
	return false
}

func markAntigravityAICodeScopeInsufficient(credKey string, now time.Time) {
	if credKey == "" {
		return
	}
	if now.IsZero() {
		now = antigravityNowFunc()
	}
	antigravityAICodeMu.Lock()
	defer antigravityAICodeMu.Unlock()
	delete(antigravityAICodeTokenCache, credKey)
	if _, exists := antigravityAICodeCooldownCache[credKey]; !exists && len(antigravityAICodeCooldownCache) >= antigravityAICodeProbeCacheCapacity {
		for k, until := range antigravityAICodeCooldownCache {
			if !now.Before(until) {
				delete(antigravityAICodeCooldownCache, k)
			}
		}
		if len(antigravityAICodeCooldownCache) >= antigravityAICodeProbeCacheCapacity {
			var evictKey string
			var evictUntil time.Time
			for k, until := range antigravityAICodeCooldownCache {
				if evictKey == "" || until.Before(evictUntil) || (until.Equal(evictUntil) && k < evictKey) {
					evictKey = k
					evictUntil = until
				}
			}
			if evictKey != "" {
				delete(antigravityAICodeCooldownCache, evictKey)
			}
		}
	}
	antigravityAICodeCooldownCache[credKey] = now.Add(antigravityAICodeScopeCooldown)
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
	antigravityAICodeMu.Lock()
	defer antigravityAICodeMu.Unlock()
	entry, ok := antigravityAICodeTokenCache[credKey]
	if !ok || entry.accessToken == "" {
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
	}
}

func acquireAntigravityAICodeAccessToken(ctx context.Context, credKey, refreshToken, proxyURL string) (string, antigravityAICodeHTTPStatus, error) {
	token, _, status, errAcquire := ensureAntigravityAICodeAccessToken(ctx, credKey, refreshToken, proxyURL)
	return token, status, errAcquire
}

func ensureAntigravityAICodeAccessToken(ctx context.Context, credKey, refreshToken, proxyURL string) (string, time.Time, antigravityAICodeHTTPStatus, error) {
	now := antigravityNowFunc()
	if isAntigravityAICodeScopeCooldown(credKey, now) {
		return "", time.Time{}, antigravityAICodeHTTPStatusScopeInsufficient, fmt.Errorf("aicode scope cooldown active")
	}
	if tok, expAt, ok := cachedAntigravityAICodeToken(credKey, now); ok {
		return tok, expAt, antigravityAICodeHTTPStatusSuccess, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return "", time.Time{}, antigravityAICodeHTTPStatusTransientError, errCtx
	}

	type tokenFlightResult struct {
		token     string
		expiresAt time.Time
		status    antigravityAICodeHTTPStatus
	}
	rawRes, errDo, _ := antigravityAICodeTokenGroup.Do(credKey, func() (any, error) {
		flightNow := antigravityNowFunc()
		if isAntigravityAICodeScopeCooldown(credKey, flightNow) {
			return tokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode scope cooldown active")
		}
		if tok, expAt, ok := cachedAntigravityAICodeToken(credKey, flightNow); ok {
			return tokenFlightResult{token: tok, expiresAt: expAt, status: antigravityAICodeHTTPStatusSuccess}, nil
		}

		client, cleanup, errClient := newAntigravityProbeHTTPClient(proxyURL)
		if errClient != nil {
			return tokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("build aicode token client: %w", errClient)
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
			return tokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("create aicode token request: %w", errReq)
		}
		httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, errHTTP := client.Do(httpReq)
		if errHTTP != nil {
			return tokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("execute aicode token request: %w", errHTTP)
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.Errorf("antigravity aicode token exchange: close body error: %v", errClose)
			}
		}()

		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, antigravityAICodeTokenMaxResponseBytes+1))
		if errRead != nil || len(bodyBytes) > antigravityAICodeTokenMaxResponseBytes {
			return tokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("read aicode token response failed")
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			rpcErr, hasRPC := parseAntigravityGoogleRPCError(bodyBytes)
			if (hasRPC && rpcErr.IsScopeInsufficient) || isAntigravityAICodeScopeError(resp.StatusCode, bodyBytes) {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return tokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode token exchange rejected for missing scope")
			}
			status := antigravityAICodeHTTPStatusTransientError
			if resp.StatusCode == http.StatusUnauthorized {
				status = antigravityAICodeHTTPStatusUnauthorized
			}
			return tokenFlightResult{status: status}, fmt.Errorf("aicode token exchange failed with status %d", resp.StatusCode)
		}
		if rpcErr, hasRPC := parseAntigravityGoogleRPCError(bodyBytes); hasRPC {
			if rpcErr.IsScopeInsufficient {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return tokenFlightResult{status: antigravityAICodeHTTPStatusScopeInsufficient}, fmt.Errorf("aicode token exchange in-band scope error")
			}
			return tokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("aicode token exchange in-band error: %s", rpcErr.summary())
		}
		if !ojson.ValidBytes(bodyBytes) {
			return tokenFlightResult{status: antigravityAICodeHTTPStatusTransientError}, fmt.Errorf("aicode token exchange returned invalid JSON")
		}
		parsed := ojson.ParseBytes(bodyBytes)
		accessToken := strings.TrimSpace(parsed.Get("access_token").String())
		if accessToken == "" {
			return tokenFlightResult{status: antigravityAICodeHTTPStatusUnauthorized}, fmt.Errorf("aicode token exchange returned empty access_token")
		}
		var expiresAt time.Time
		if expiresIn, okExp := parseAntigravityExactJSONInt64(parsed.Get("expires_in")); okExp && expiresIn > 0 {
			if expiresIn > antigravityAICodeMaxTokenExpiresInSeconds {
				expiresIn = antigravityAICodeMaxTokenExpiresInSeconds
			}
			mintedAt := antigravityNowFunc()
			expiresAt = mintedAt.Add(time.Duration(expiresIn) * time.Second)
			storeAntigravityAICodeToken(credKey, accessToken, expiresAt, mintedAt)
		}
		return tokenFlightResult{
			token:     strings.Clone(accessToken),
			expiresAt: expiresAt,
			status:    antigravityAICodeHTTPStatusSuccess,
		}, nil
	})
	if res, ok := rawRes.(tokenFlightResult); ok {
		if errDo != nil {
			return "", time.Time{}, res.status, errDo
		}
		return res.token, res.expiresAt, res.status, nil
	}
	return "", time.Time{}, antigravityAICodeHTTPStatusTransientError, errDo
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
// token, its remaining TTL in seconds, and the credential binding verified by Home.
type AntigravityAICodeTokenResult struct {
	AccessToken               string
	ExpiresIn                 int
	VerifiedGrantScope        string
	VerifiedAccessTokenSHA256 string
}

// MintAntigravityAICodeToken resolves an active Antigravity credential by authIndex,
// enforces mandatory grant identity or observed access-token binding so a replaced
// credential never mints another account's token, and returns a short-lived
// downscoped auth/aicode access token along with its remaining TTL in seconds and
// echoed verified binding without exposing refresh tokens or writing to KV.
func (r *Runtime) MintAntigravityAICodeToken(ctx context.Context, authIndex, expectedGrantScope, observedAccessTokenSHA256 string) (AntigravityAICodeTokenResult, error) {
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
		return AntigravityAICodeTokenResult{}, fmt.Errorf("antigravity aicode token mint skipped due to TOS_VIOLATION")
	}
	refreshToken := extractAntigravityRefreshToken(auth)
	if refreshToken == "" {
		return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeScopeInsufficient
	}
	credKey := antigravityAICodeProbeCredentialKey(auth, refreshToken)
	if isAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()) {
		return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeScopeInsufficient
	}

	proxyURL := r.antigravityModelFetchProxyURLWithConfig(auth, cfg)
	token, expiresAt, tokStatus, errTok := ensureAntigravityAICodeAccessToken(ctx, credKey, refreshToken, proxyURL)
	if errTok != nil || tokStatus != antigravityAICodeHTTPStatusSuccess || strings.TrimSpace(token) == "" {
		if tokStatus == antigravityAICodeHTTPStatusScopeInsufficient {
			return AntigravityAICodeTokenResult{}, ErrAntigravityAICodeScopeInsufficient
		}
		if errTok != nil {
			return AntigravityAICodeTokenResult{}, errTok
		}
		return AntigravityAICodeTokenResult{}, fmt.Errorf("antigravity aicode token acquisition failed")
	}
	if expiresAt.IsZero() {
		return AntigravityAICodeTokenResult{}, fmt.Errorf("antigravity aicode token response missing positive expires_in")
	}
	remaining := expiresAt.Sub(antigravityNowFunc())
	remainingSeconds := int(remaining / time.Second)
	if remainingSeconds <= 0 {
		return AntigravityAICodeTokenResult{}, fmt.Errorf("antigravity aicode token expired before handoff")
	}
	if remainingSeconds > antigravityAICodeMaxTokenExpiresInSeconds {
		remainingSeconds = antigravityAICodeMaxTokenExpiresInSeconds
	}
	return AntigravityAICodeTokenResult{
		AccessToken:               token,
		ExpiresIn:                 remainingSeconds,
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
	grantAuth := r.resolveAntigravityGrantAuth(ctx, auth)
	authID := antigravityPendingGrantAuthID(grantAuth)
	if authID == "" {
		authID = antigravityPendingGrantAuthID(auth)
	}
	activeGrantFP := antigravityAuthGrantFingerprint(grantAuth)
	enumScope := antigravityModelEnumScope(grantAuth)

	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	_, pendingGrant := antigravityPendingGrantVerification[authID]
	antigravityCapabilityMu.RUnlock()

	if antigravityCapabilityEntryUnverifiedGrant(entry, activeGrantFP) {
		// Fail closed whenever a tokenless auth cannot verify a cached grant or scope.
		return antigravityModelCapabilityHints{}, true
	}
	mismatched := antigravityCapabilityEntryMismatchesGrant(entry, activeGrantFP, enumScope)
	if entry.hints.ModelIDs != nil && !mismatched && !pendingGrant {
		return entry.hints.clone(), false
	}
	persisted, ok, persistedMismatched := r.persistedAntigravityHintsForAuth(grantAuth, endpoint, routeFP, aicodeMode)
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	current := antigravityCapabilityCache[key]
	if antigravityCapabilityEntryUnverifiedGrant(current, activeGrantFP) {
		return antigravityModelCapabilityHints{}, true
	}
	_, pendingGrant = antigravityPendingGrantVerification[authID]
	if antigravityCapabilityEntryMismatchesGrant(current, activeGrantFP, enumScope) {
		mismatched = true
		if !current.pending {
			delete(antigravityCapabilityCache, key)
		}
	}
	if current.hints.ModelIDs != nil && !mismatched && !pendingGrant {
		return current.hints.clone(), false
	}
	if persistedMismatched {
		mismatched = true
	}
	if mismatched || pendingGrant {
		if ok && activeGrantFP != "" && strings.TrimSpace(persisted.grantFingerprint) == activeGrantFP {
			entry = seedAntigravityCapabilityCacheLocked(key, persisted, routeFP, aicodeMode, activeGrantFP, enumScope)
			if entry.hints.ModelIDs != nil {
				clearAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
				return entry.hints.clone(), false
			}
		}
		markAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
		return antigravityModelCapabilityHints{}, true
	}
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	entry = seedAntigravityCapabilityCacheLocked(key, persisted, routeFP, aicodeMode, activeGrantFP, enumScope)
	return entry.hints.clone(), false
}

func seedAntigravityCapabilityCacheLocked(cacheKey string, persisted antigravityModelCapabilityHints, expectedRouteFP, aicodeMode, activeGrantFP, enumScope string) antigravityCapabilityCacheEntry {
	entry := antigravityCapabilityCache[cacheKey]
	unverified := antigravityCapabilityEntryUnverifiedGrant(entry, activeGrantFP)
	mismatched := antigravityCapabilityEntryMismatchesGrant(entry, activeGrantFP, enumScope)
	if entry.hints.ModelIDs != nil && !mismatched && !unverified {
		return entry
	}
	if unverified {
		return antigravityCapabilityCacheEntry{}
	}
	if mismatched {
		entry = antigravityCapabilityCacheEntry{}
		delete(antigravityCapabilityCache, cacheKey)
	}
	if isCrossRouteAICodePersistedHints(persisted, expectedRouteFP, aicodeMode) {
		return entry
	}
	seeded := persisted.clone()
	seeded.revision = antigravityProbeSequence.Add(1)
	entry.hints = seeded
	entry.persistedRevision = seeded.revision
	if aicodeMode != "" && aicodeMode != config.AntigravityAICodeEndpointModeV1Internal && !seeded.AICodeFlagsLoaded {
		entry.expiresAt = time.Time{}
	}
	entry.lastUsed = antigravityNowFunc()
	antigravityCapabilityCache[cacheKey] = entry
	return entry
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
	if cacheKey != "" {
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[cacheKey]
		cachedHints := entry.hints.clone()
		cachedSnapshotRouteFP := entry.snapshotRouteFingerprint
		antigravityCapabilityMu.RUnlock()

		if cachedHints.hasAICodeMetadata() &&
			strings.TrimSpace(cachedHints.grantFingerprint) == activeGrantFP &&
			strings.TrimSpace(cachedHints.routeFingerprint) == expectedRouteFP &&
			(cachedSnapshotRouteFP == "" || cachedSnapshotRouteFP == expectedSnapshotRouteFP) {
			return normalizeAntigravityAICodeCatalogMetadata(&antigravityAICodeCatalogMetadata{
				Experiences:      cachedHints.AICodeExperiences,
				SurfaceConfig:    cachedHints.AICodeSurfaceConfig,
				UserTier:         cachedHints.AICodeUserTier,
				UserTierEndpoint: cachedHints.AICodeUserTierEndpoint,
				ExperimentFlags:  cachedHints.AICodeExperimentFlags,
				FlagsLoaded:      cachedHints.AICodeFlagsLoaded,
				RouteFingerprint: expectedSnapshotRouteFP,
			}), true
		}
	}
	if meta, matched, _ := r.lookupAntigravityKVAICodeMetadata(ctx, auth); matched && !meta.isEmpty() {
		if strings.TrimSpace(meta.RouteFingerprint) == expectedSnapshotRouteFP {
			return meta, true
		}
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
	if auth == nil || skipAntigravityAICodeProbeForTOS(auth, cfg) {
		return nil, nil, "", antigravityAICodeProbeSkipped, antigravityAICodeLicenseNotAttempted
	}
	refreshToken := extractAntigravityRefreshToken(auth)
	if refreshToken == "" {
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
		log.Warnf("antigravity aicode probe: downscoped token acquisition failed: %v", errTok)
		return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
	}

	baseURL, hasExplicitBaseURL := resolveAntigravityAICodeProbeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeQuotaProject(auth)

	cfgResp, cfgStatus, errCfg := fetchAntigravityAICodeConfig(ctx, baseURL, proxyURL, aicodeToken, quotaProject, userAgent)
	if errCfg != nil || cfgStatus != antigravityAICodeHTTPStatusSuccess || cfgResp == nil {
		if cfgStatus == antigravityAICodeHTTPStatusScopeInsufficient {
			markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
			return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
		}
		if cfgStatus == antigravityAICodeHTTPStatusUnauthorized {
			evictAntigravityAICodeToken(credKey)
		}
		log.Warnf("antigravity aicode probe: fetchConfig failed: %v", errCfg)
		return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
	}

	resolvedBaseURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	// Prod/Preprod consistency protection: when prod enables preprod without an explicit
	// endpoint override, confirm and adopt config from the preprod endpoint.
	if preprodEnabled, _ := cfgResp.boolFlag(antigravityAICodeFlagUsePreprodEndpoint); !hasExplicitBaseURL && preprodEnabled {
		preprodBaseURL := strings.TrimRight(strings.TrimSpace(antigravityAICodePreprodEndpoint), "/")
		preprodResp, preprodStatus, errPreprod := fetchAntigravityAICodeConfig(ctx, preprodBaseURL, proxyURL, aicodeToken, quotaProject, userAgent)
		if errPreprod != nil || preprodStatus != antigravityAICodeHTTPStatusSuccess || preprodResp == nil {
			if preprodStatus == antigravityAICodeHTTPStatusScopeInsufficient {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
			}
			if preprodStatus == antigravityAICodeHTTPStatusUnauthorized {
				evictAntigravityAICodeToken(credKey)
			}
			log.Warnf("antigravity aicode probe: preprod fetchConfig failed after prod enabled preprod flag: %v", errPreprod)
			return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
		}
		if preprodStillEnabled, _ := preprodResp.boolFlag(antigravityAICodeFlagUsePreprodEndpoint); !preprodStillEnabled {
			log.Warn("antigravity aicode probe: contradictory prod/preprod flag state (preprod returned use-aicode-preprod-endpoint=false); treating as transient error")
			return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
		}
		cfgResp = preprodResp
		resolvedBaseURL = preprodBaseURL
	}

	var licensesResp *antigravityAICodeLicensesResponse
	licenseOutcome := antigravityAICodeLicenseNotAttempted
	fetchLicensesFlag, _ := cfgResp.boolFlag(antigravityAICodeFlagUseFetchLicenses)
	if mode == config.AntigravityAICodeEndpointModeV1Alpha || fetchLicensesFlag {
		licResp, licStatus, errLic := fetchAntigravityAICodeLicenses(ctx, resolvedBaseURL, proxyURL, aicodeToken, quotaProject, userAgent)
		if errLic != nil || licStatus != antigravityAICodeHTTPStatusSuccess || licResp == nil {
			switch licStatus {
			case antigravityAICodeHTTPStatusScopeInsufficient:
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				licenseOutcome = antigravityAICodeLicenseScopeInsufficient
			case antigravityAICodeHTTPStatusUnauthorized:
				evictAntigravityAICodeToken(credKey)
				licenseOutcome = antigravityAICodeLicenseTransientError
				log.Warnf("antigravity aicode probe: fetchLicenses unauthorized (retaining fetchConfig): %v", errLic)
			default:
				licenseOutcome = antigravityAICodeLicenseTransientError
				log.Warnf("antigravity aicode probe: fetchLicenses failed (retaining fetchConfig): %v", errLic)
			}
		} else {
			licensesResp = licResp
			licenseOutcome = antigravityAICodeLicenseSuccess
		}
	}

	return cfgResp, licensesResp, resolvedBaseURL, antigravityAICodeProbeSuccess, licenseOutcome
}

func (r *Runtime) probeAntigravityModelCatalog(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, aicodeMode string, baseURLs []string, proxyURL, accessToken, userAgent, cacheKey, routeFP, snapshotRouteFP string) (antigravityModelCapabilityHints, antigravityProbeStatus) {
	aicodeTargetURL, _ := resolveAntigravityAICodeProbeBaseURL(auth)
	v1internalURLs := filterAntigravityNonAICodeBaseURLs(baseURLs, aicodeTargetURL, antigravityModelDefaultBaseURL)

	var (
		v1internalHints  antigravityModelCapabilityHints
		v1internalStatus = antigravityProbeStatusTransientError
	)
	if len(v1internalURLs) > 0 && strings.TrimSpace(accessToken) != "" {
		v1internalHints, v1internalStatus = r.probeAntigravityModelCapabilityHints(ctx, auth, v1internalURLs, proxyURL, accessToken, userAgent)
	}
	if aicodeMode != config.AntigravityAICodeEndpointModeAuto && aicodeMode != config.AntigravityAICodeEndpointModeV1Alpha {
		return v1internalHints, v1internalStatus
	}
	if ctx != nil && ctx.Err() != nil {
		return v1internalHints, v1internalStatus
	}

	cfgResp, licensesResp, resolvedAICodeEndpoint, aicodeOutcome, licenseOutcome := r.probeAntigravityAICodeControlPlane(ctx, auth, cfg, aicodeMode, proxyURL, userAgent)
	if aicodeOutcome == antigravityAICodeProbeSuccess && cfgResp != nil {
		hasAuthoritativeV1InternalCatalog := v1internalStatus == antigravityProbeStatusSuccess &&
			(v1internalHints.ModelIDs != nil || len(v1internalHints.modelEnums) > 0)
		var base antigravityModelCapabilityHints
		if v1internalStatus == antigravityProbeStatusSuccess {
			base = v1internalHints
		}
		out := mergeAntigravityAICodeConfigIntoHints(base, cfgResp, licensesResp, !hasAuthoritativeV1InternalCatalog)
		resolvedEndpointFP := antigravityAICodeEndpointFingerprint(resolvedAICodeEndpoint)
		switch licenseOutcome {
		case antigravityAICodeLicenseSuccess:
			if strings.TrimSpace(out.AICodeUserTier) != "" {
				out.AICodeUserTierEndpoint = resolvedEndpointFP
			} else {
				out.AICodeUserTierEndpoint = ""
			}
		case antigravityAICodeLicenseTransientError, antigravityAICodeLicenseScopeInsufficient:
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
		return out, antigravityProbeStatusSuccess
	}

	if v1internalStatus == antigravityProbeStatusSuccess {
		out := v1internalHints
		// Preserve last verified same-scope AICode metadata on transient v1alpha errors,
		// preprod contradictions, or scope cooldown (not when explicitly skipped for TOS/no grant).
		if aicodeOutcome == antigravityAICodeProbeTransientError || aicodeOutcome == antigravityAICodeProbeScopeCooldown {
			if prevMeta, okPrev := r.lookupVerifiedPriorAICodeMetadata(ctx, auth, cacheKey, routeFP, snapshotRouteFP); okPrev && !prevMeta.isEmpty() {
				out.AICodeExperiences = maps.Clone(prevMeta.Experiences)
				out.AICodeSurfaceConfig = prevMeta.SurfaceConfig.clone()
				out.AICodeUserTier = strings.Clone(prevMeta.UserTier)
				out.AICodeUserTierEndpoint = antigravityAICodeEndpointFingerprint(prevMeta.UserTierEndpoint)
				out.AICodeExperimentFlags = maps.Clone(prevMeta.ExperimentFlags)
				out.AICodeFlagsLoaded = prevMeta.FlagsLoaded
			}
		}
		return out, antigravityProbeStatusSuccess
	}
	return v1internalHints, v1internalStatus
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
	enumScope := antigravityModelEnumScope(probeAuth)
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
		persisted, hasPersisted, persistedMismatched := r.persistedAntigravityHintsForAuth(probeAuth, effectiveEndpoint, routeFP, aicodeMode)
		antigravityCapabilityMu.Lock()
		defer antigravityCapabilityMu.Unlock()
		entry, exists := antigravityCapabilityCache[cacheKey]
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
				entry = seedAntigravityCapabilityCacheLocked(cacheKey, persisted, routeFP, aicodeMode, activeGrantFP, enumScope)
				if entry.hints.ModelIDs != nil {
					exists = true
					if pendingGrant {
						clearAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
						pendingGrant = false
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
		canReuse := fresh && (entry.pendingEnum == nil || entry.pendingEnum.version > 0)
		return entry, canReuse || now.Before(antigravityAuthFailureCache[failureKey].nextRetry)
	}
	if entry, cached := lookup(); cached {
		r.publishAntigravityModelEnums(ctx, probeAuth.ID, cacheKey, entry)
		return cacheKey, entry.hints.clone(), grantEvicted.Load()
	}

	resultCh := antigravityCapabilityGroup.DoChan(failureKey, func() (any, error) {
		if entry, cached := lookup(); cached {
			return entry.hints, nil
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
			return entry.hints, nil
		}
		defer func() { <-antigravityProbeSlots }()

		enumVersion, enumEnabled := r.reserveAntigravityModelEnumVersion(probeCtx, enumScope)
		hints, status := r.probeAntigravityModelCatalog(probeCtx, probeAuth, cfg, aicodeMode, baseURLs, proxyURL, accessToken, userAgent, cacheKey, routeFP, snapshotRouteFP)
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
			return current.hints.clone(), nil
		}
		now := antigravityNowFunc()
		for key, other := range antigravityCapabilityCache {
			if key != cacheKey && !other.pending && now.Sub(other.lastUsed) > 2*antigravityCapabilityCacheTTL {
				delete(antigravityCapabilityCache, key)
			}
		}
		for key, failure := range antigravityAuthFailureCache {
			if now.Sub(failure.lastFailure) > 2*antigravityCapabilityCacheTTL {
				delete(antigravityAuthFailureCache, key)
			}
		}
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
					current.pendingEnum.aicodeExperiences = maps.Clone(hints.AICodeExperiences)
					current.pendingEnum.aicodeSurfaceConfig = hints.AICodeSurfaceConfig.clone()
					current.pendingEnum.aicodeUserTier = strings.Clone(hints.AICodeUserTier)
					current.pendingEnum.aicodeUserTierEndpoint = antigravityAICodeEndpointFingerprint(hints.AICodeUserTierEndpoint)
					current.pendingEnum.aicodeExperimentFlags = maps.Clone(hints.AICodeExperimentFlags)
					current.pendingEnum.aicodeFlagsLoaded = hints.AICodeFlagsLoaded
					current.pendingEnum.routeFingerprint = snapshotRouteFP
				}
			}
			hints.modelEnums = nil
			hints.thinkingGroups = nil
			hints.thinkingWebSearch = nil
			current.hints, current.expiresAt, current.lastUsed = hints.clone(), now.Add(antigravityCapabilityCacheTTL), now
			antigravityCapabilityCache[cacheKey] = current
			delete(antigravityAuthFailureCache, failureKey)
			clearAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
			antigravityCapabilityMu.Unlock()
			r.publishAntigravityModelEnums(probeCtx, probeAuth.ID, cacheKey, current)
			return hints, nil
		}
		antigravityAuthFailureCache[failureKey] = nextAntigravityFailure(antigravityAuthFailureCache[failureKey], now, rand.Int64N)
		retained := antigravityModelCapabilityHints{}
		if antigravityCapabilityEntryMismatchesGrant(current, activeGrantFP, enumScope) {
			grantEvicted.Store(true)
			markAntigravityPendingGrantVerificationLocked(authID, activeGrantFP)
			delete(antigravityCapabilityCache, cacheKey)
		} else if _, pendingGrant := antigravityPendingGrantVerification[authID]; pendingGrant {
			grantEvicted.Store(true)
		} else {
			retained = current.hints.clone()
		}
		antigravityCapabilityMu.Unlock()
		r.storeAntigravityModelEnums(probeCtx, probeAuth.ID, enumScope, nil)
		if status == antigravityProbeStatusSuccess && len(hints.WebSearchModelIDs) > 0 {
			retained.WebSearchModelIDs = hints.WebSearchModelIDs
		}
		return retained, nil
	})
	select {
	case <-ctx.Done():
		entry, _ := lookup()
		return cacheKey, entry.hints.clone(), grantEvicted.Load()
	case result := <-resultCh:
		if result.Err != nil || result.Val == nil {
			entry, _ := lookup()
			return cacheKey, entry.hints.clone(), grantEvicted.Load()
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
	if auth != nil && auth.Attributes != nil {
		if raw := strings.TrimSpace(auth.Attributes["base_urls"]); raw != "" {
			parts := strings.Split(raw, ",")
			urls := make([]string, 0, len(parts))
			for _, p := range parts {
				if trimmed := strings.TrimRight(strings.TrimSpace(p), "/"); trimmed != "" {
					urls = append(urls, trimmed)
				}
			}
			if len(urls) > 0 {
				return urls
			}
		}
	}
	if baseURL := resolveAntigravityModelBaseURL(auth); baseURL != "" {
		return []string{baseURL}
	}
	return []string{antigravityModelBaseURLDaily}
}

func resolveAntigravityModelBaseURL(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if value := strings.TrimSpace(auth.Attributes["base_url"]); value != "" {
			return strings.TrimRight(value, "/")
		}
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata["base_url"].(string); ok {
			value = strings.TrimSpace(value)
			if value != "" {
				return strings.TrimRight(value, "/")
			}
		}
	}
	return ""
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

func newDynamicAntigravityModelInfo(id string, supportsWebSearch bool) *ModelInfo {
	info := &ModelInfo{
		ID:                        id,
		Object:                    "model",
		OwnedBy:                   "antigravity",
		Type:                      "antigravity",
		DisplayName:               id,
		Name:                      id,
		Description:               id,
		ContextLength:             1048576,
		MaxCompletionTokens:       65536,
		SupportedInputModalities:  []string{"text", "image", "audio", "video"},
		SupportedOutputModalities: []string{"text"},
	}
	setAntigravityModelWebSearch(info, supportsWebSearch)
	return info
}

func synthesizeAntigravityOrchestratorModelInfos(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	if hints.ModelIDs == nil {
		return models
	}
	byID := make(map[string]*ModelInfo, len(models))
	for _, m := range models {
		if m != nil {
			byID[normalizeAntigravityFetchedModelID(m.ID)] = m
		}
	}
	type synthEntry struct {
		baseID  string
		synthID string
	}
	entries := []synthEntry{
		{baseID: antigravityOrchestratorBaseProModelID, synthID: antigravityOrchestratorProModelID},
		{baseID: antigravityOrchestratorBaseProModelID, synthID: antigravityOrchestratorProG1ModelID},
		{baseID: antigravityOrchestratorBaseFlashModelID, synthID: antigravityOrchestratorWorkerModelID},
	}
	for _, entry := range entries {
		_, synthInCatalog := hints.ModelIDs[entry.synthID]
		_, baseInCatalog := hints.ModelIDs[entry.baseID]
		if !synthInCatalog && !baseInCatalog {
			continue
		}
		if _, alreadyPresent := byID[entry.synthID]; alreadyPresent {
			continue
		}
		_, wsSynth := hints.WebSearchModelIDs[entry.synthID]
		_, wsBase := hints.WebSearchModelIDs[entry.baseID]
		hasWS := wsSynth || wsBase
		var created *ModelInfo
		if base := byID[entry.baseID]; base != nil {
			created = cloneAntigravityModelInfo(base)
			created.ID = entry.synthID
			created.Name = entry.synthID
			if created.DisplayName != "" {
				created.DisplayName = entry.synthID
			}
			setAntigravityModelWebSearch(created, hasWS)
		} else {
			created = newDynamicAntigravityModelInfo(entry.synthID, hasWS)
		}
		models = append(models, created)
		byID[entry.synthID] = created
	}
	return models
}

func synthesizeAntigravityDeprecatedModelInfos(models, staticModels []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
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
		if normOld == "" {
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
		if _, targetAvailable := hints.ModelIDs[normTarget]; !targetAvailable {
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
			created = newDynamicAntigravityModelInfo(normOld, hasWS)
		}
		created.ID = normOld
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
	staticModels := registry.GetAntigravityModels()
	baseModels := staticModels
	if hints.ModelIDs != nil {
		baseModels = filterAntigravityModels(staticModels, hints)
		baseModels = synthesizeAntigravityOrchestratorModelInfos(baseModels, hints)
		baseModels = synthesizeAntigravityDeprecatedModelInfos(baseModels, staticModels, hints)
	}
	baseModels = applyAntigravityFetchedModelCapabilities(baseModels, hints)
	baseModels = appendDistinctModels(baseModels, r.pluginModelsForProvider("antigravity"))
	authKind := antigravityAuthKind(auth)
	excluded := r.oauthExcludedModels(cfg, "antigravity", authKind)
	if auth != nil && auth.Attributes != nil {
		if val, ok := auth.Attributes["excluded_models"]; ok && strings.TrimSpace(val) != "" {
			excluded = strings.Split(val, ",")
		}
	}
	models, candidates := applyOAuthModelConfig(cfg, "antigravity", authKind, baseModels, excluded)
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

func (r *Runtime) persistAntigravityCapabilityHints(ctx context.Context, auth *coreauth.Auth, expectedKey, endpoint string, hints antigravityModelCapabilityHints) bool {
	if r == nil || auth == nil || auth.ID == "" || expectedKey == "" || hints.ModelIDs == nil || hints.revision == 0 {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[expectedKey]
	stale := entry.hints.ModelIDs == nil || entry.hints.revision != hints.revision || entry.persistedRevision >= hints.revision
	antigravityCapabilityMu.RUnlock()
	if stale {
		return false
	}

	probeAuth := r.resolveAntigravityProbeAuth(ctx, auth)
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
			valid := currentEntry.hints.ModelIDs != nil && currentEntry.hints.revision == hints.revision && currentEntry.persistedRevision < hints.revision
			antigravityCapabilityMu.RUnlock()
			if !valid {
				return coreauth.StateMutationUnchanged
			}
			if existing.Metadata != nil && persistedAntigravityHintsEqual(existing.Metadata[antigravityPersistedHintsMetaKey], value) {
				alreadyCurrent = true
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
	current, exists := r.coreManager.GetByID(auth.ID)
	if !exists || current == nil || current.Disabled || current.Status == coreauth.StatusDisabled ||
		!strings.EqualFold(strings.TrimSpace(current.Provider), "antigravity") ||
		r.antigravityCapabilityKey(current) != expectedKey {
		return false
	}
	if current.Metadata != nil && persistedAntigravityHintsEqual(current.Metadata[antigravityPersistedHintsMetaKey], value) {
		markPersisted()
		return false
	}
	next := current.Clone()
	if next.Metadata == nil {
		next.Metadata = make(map[string]any)
	}
	next.Metadata[antigravityPersistedHintsMetaKey] = value
	if _, errUpdate := r.coreManager.Update(ctx, next); errUpdate != nil {
		return false
	}
	markPersisted()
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
	stale := entry.hints.ModelIDs == nil || entry.hints.revision != hints.revision || entry.persistedRevision >= hints.revision
	antigravityCapabilityMu.RUnlock()
	if stale {
		return
	}
	request := &antigravityHintPersistRequest{
		ctx:      ctx,
		auth:     auth.Clone(),
		routeKey: expectedKey,
		endpoint: endpoint,
		hints:    hints.clone(),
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
	if r.persistAntigravityCapabilityHints(persistCtx, request.auth, request.routeKey, request.endpoint, request.hints) && request.ctx.Err() == nil {
		r.queueAntigravityHintPersistence(request.ctx, request.auth, request.routeKey, request.endpoint, request.hints)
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
		enumScope := antigravityModelEnumScope(snapshot)
		failureKey := antigravityModelProbeKey(key, enumScope, tokenOrGrant)
		hasModels := len(registry.GetGlobalRegistry().GetModelsForClient(snapshot.ID)) > 0 ||
			registry.GetGlobalRegistry().GetModelCandidatesForClient(snapshot.ID) != nil
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[key]
		_, pendingGrant := antigravityPendingGrantVerification[strings.TrimSpace(snapshot.ID)]
		registered := entry.appliedRevision == entry.hints.revision && hasModels
		persisted := entry.hints.ModelIDs == nil || entry.persistedRevision == entry.hints.revision
		now := antigravityNowFunc()
		fresh := (!pendingGrant && entry.hints.modelEnumScope == enumScope && now.Before(entry.expiresAt) && registered && persisted && entry.pendingEnum == nil) || now.Before(antigravityAuthFailureCache[failureKey].nextRetry)
		antigravityCapabilityMu.RUnlock()
		if fresh {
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
