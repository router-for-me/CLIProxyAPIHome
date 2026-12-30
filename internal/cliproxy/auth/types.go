package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"time"

	cpaauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	baseauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth"
)

// PostAuthHook defines a function that is called after an Auth record is created
// but before it is persisted to storage. This allows for modification of the
// Auth record (e.g., injecting metadata) based on external context.
type PostAuthHook func(context.Context, *Auth) error

// CopilotGrantFingerprintKey carries the long-lived credential identity in runtime projections.
const CopilotGrantFingerprintKey = "copilot_grant_sha256"

// CopilotGrantFingerprint identifies a GitHub grant across short-lived token refreshes.
func (a *Auth) CopilotGrantFingerprint() string {
	if a.RuntimeProjection {
		fingerprint, _ := a.Metadata[CopilotGrantFingerprintKey].(string)
		return fingerprint
	}
	grant, _ := a.Metadata["refresh_token"].(string)
	if grant == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(grant))
	return hex.EncodeToString(digest[:])
}

// Auth encapsulates the runtime state and metadata associated with a single credential.
type Auth struct {
	// PoolProxyID is the Home-only binding. CPA receives the effective URL.
	PoolProxyID string `json:"-"`
	// OriginalProxyURL is the public credential's configured route before an override.
	OriginalProxyURL string `json:"-"`
	// OwnerUserID is supplied solely by Home storage and is never sent to CPA.
	OwnerUserID *uint `json:"-"`
	// PrivateGrantIdentity keeps a grant-only binding stable across token rotations.
	PrivateGrantIdentity string `json:"-"`
	// ID uniquely identifies the auth record across restarts.
	ID string `json:"id"`
	// Index is a stable runtime identifier derived from auth metadata (not persisted).
	Index string `json:"-"`
	// Provider is the upstream provider key (e.g. "gemini", "claude").
	Provider string `json:"provider"`
	// Prefix optionally namespaces models for routing (e.g., "teamA/gemini-3-pro-preview").
	Prefix string `json:"prefix,omitempty"`
	// FileName stores the relative or absolute path of the backing auth file.
	FileName string `json:"-"`
	// Storage holds the token persistence implementation used during login flows.
	Storage baseauth.TokenStorage `json:"-"`
	// Label is an optional human readable label for logging.
	Label string `json:"label,omitempty"`
	// Status is the lifecycle status managed by the AuthManager.
	Status Status `json:"status"`
	// StatusMessage holds a short description for the current status.
	StatusMessage string `json:"status_message,omitempty"`
	// Disabled indicates the auth is intentionally disabled by operator.
	Disabled bool `json:"disabled"`
	// Unavailable flags transient provider unavailability (e.g. quota exceeded).
	Unavailable bool `json:"unavailable"`
	// ProxyURL overrides the global proxy setting for this auth if provided.
	ProxyURL string `json:"proxy_url,omitempty"`
	// ProxyConnectionPool is carried to CPA; Home does not create upstream pools.
	ProxyConnectionPool *cpaauth.ProxyConnectionPoolOverride `json:"proxy_connection_pool,omitempty"`
	// Attributes stores provider specific metadata needed by executors (immutable configuration).
	Attributes map[string]string `json:"attributes,omitempty"`
	// Metadata stores runtime mutable provider state (e.g. tokens, cookies).
	Metadata map[string]any `json:"metadata,omitempty"`
	// RuntimeProjection marks an incomplete scheduling view that must never be
	// saved as a complete credential. Full database snapshots leave this false.
	RuntimeProjection    bool                       `json:"-"`
	RuntimeSessionExpiry cpaauth.SessionTokenExpiry `json:"-"`
	// RuntimeDisableCooling carries the auth-scoped cooling override in minimal
	// projections without serializing provider metadata or secrets.
	RuntimeDisableCooling *bool `json:"-"`
	// RuntimeRefreshBlocked preserves a credential-level refresh block in
	// minimal projections without copying provider response diagnostics.
	RuntimeRefreshBlocked bool `json:"-"`
	// Quota captures recent quota information for load balancers.
	Quota QuotaState `json:"quota"`
	// LastError stores the last failure encountered while executing or refreshing.
	LastError *Error `json:"last_error,omitempty"`
	// LastRefreshError preserves refresh acquisition diagnostics independently
	// from ordinary execution results while refresh backoff remains active.
	LastRefreshError *Error `json:"last_refresh_error,omitempty"`
	// Renewal persists only grant fingerprints and retry counters. Pending
	// rotation patches belong to the current transaction, never the wire.
	Renewal           cpaauth.RenewalSnapshot    `json:"renewal,omitzero"`
	CodexRefreshPatch *cpaauth.CodexRefreshPatch `json:"-"`
	// CreatedAt is the creation timestamp in UTC.
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt is the last modification timestamp in UTC.
	UpdatedAt time.Time `json:"updated_at"`
	// LastRefreshedAt records the last successful refresh time in UTC.
	LastRefreshedAt time.Time `json:"last_refreshed_at"`
	// NextRefreshAfter is the earliest time a refresh should retrigger.
	NextRefreshAfter time.Time `json:"next_refresh_after"`
	// NextRetryAfter is the earliest time a retry should retrigger.
	NextRetryAfter time.Time `json:"next_retry_after"`
	// CredentialCooldowns preserves SDK cooldown layers across transactions and restarts.
	CredentialCooldowns  []cpaauth.CooldownStateRecord `json:"credential_cooldowns,omitempty"`
	CredentialObservedAt time.Time                     `json:"credential_observed_at,omitzero"`
	// DevinQuotaObservedAt fences exhausted reports predating a confirmed quota recovery; it is not an OAuth refresh.
	DevinQuotaObservedAt time.Time `json:"devin_quota_observed_at,omitzero"`
	// QuotaResetAt fences quota feedback for all models after an operator clears the credential.
	QuotaResetAt time.Time `json:"quota_reset_at,omitzero"`
	// ModelStates tracks per-model runtime availability data.
	ModelStates map[string]*ModelState `json:"model_states,omitempty"`

	// Runtime carries non-serialisable data used during execution (in-memory only).
	Runtime any `json:"-"`
	// StateVersion is the storage revision of this runtime snapshot when available.
	StateVersion int64 `json:"-"`
	// CredentialIdentityVersion fences state across storage identity changes and restorations.
	CredentialIdentityVersion int64 `json:"-"`

	Success int64 `json:"-"`
	Failed  int64 `json:"-"`

	recentRequests recentRequestRing `json:"-"`
	indexAssigned  bool              `json:"-"`
}

const (
	recentRequestBucketSeconds int64 = 10 * 60
	recentRequestBucketCount         = 20
)

type recentRequestBucket struct {
	bucketID int64
	success  int64
	failed   int64
}

type recentRequestRing struct {
	buckets [recentRequestBucketCount]recentRequestBucket
}

type RecentRequestBucket struct {
	Time    string `json:"time"`
	Success int64  `json:"success"`
	Failed  int64  `json:"failed"`
}

type CredentialCooldownRecord = cpaauth.CooldownStateRecord

// QuotaState contains limiter tracking data for a credential.
type QuotaState struct {
	// Exceeded indicates the credential recently hit a quota error.
	Exceeded bool `json:"exceeded"`
	// Scope records that this quota is model-scoped or aggregated from models.
	Scope string `json:"scope,omitempty"`
	// Reason provides an optional provider specific human readable description.
	Reason string `json:"reason,omitempty"`
	// NextRecoverAt is when the credential may become available again.
	NextRecoverAt time.Time `json:"next_recover_at"`
	// BackoffLevel stores the progressive cooldown exponent used for rate limits.
	BackoffLevel int `json:"backoff_level,omitempty"`
}

// ModelState captures the execution state for a specific model under an auth entry.
type ModelState struct {
	// Status reflects the lifecycle status for this model.
	Status Status `json:"status"`
	// StatusMessage provides an optional short description of the status.
	StatusMessage string `json:"status_message,omitempty"`
	// Unavailable mirrors whether the model is temporarily blocked for retries.
	Unavailable bool `json:"unavailable"`
	// NextRetryAfter defines the per-model retry time.
	NextRetryAfter time.Time `json:"next_retry_after"`
	// LastError records the latest error observed for this model.
	LastError *Error `json:"last_error,omitempty"`
	// Quota retains quota information if this model hit rate limits.
	Quota QuotaState `json:"quota"`
	// UpdatedAt tracks the last update timestamp for this model state.
	UpdatedAt time.Time `json:"updated_at"`
	// QuotaResetAt marks an operator reset so peers can merge it without
	// discarding unrelated local execution errors.
	QuotaResetAt time.Time `json:"quota_reset_at,omitzero"`
	// QuotaResetFenceAt survives consumption of the model reset during reconciliation.
	QuotaResetFenceAt time.Time `json:"quota_reset_fence_at,omitzero"`
	// LastObservedAt is the event time of the newest usage result applied to
	// this model. Older or replayed results are fenced by it.
	LastObservedAt time.Time `json:"last_observed_at,omitzero"`
}

// recentRequestBucketID handles a recent request bucket id.
func recentRequestBucketID(now time.Time) int64 {
	if now.IsZero() {
		return 0
	}
	return now.Unix() / recentRequestBucketSeconds
}

// recentRequestBucketIndex handles a recent request bucket index.
func recentRequestBucketIndex(bucketID int64) int {
	mod := bucketID % int64(recentRequestBucketCount)
	if mod < 0 {
		mod += int64(recentRequestBucketCount)
	}
	return int(mod)
}

// formatRecentRequestBucketLabel formats a recent request bucket label.
func formatRecentRequestBucketLabel(bucketID int64) string {
	start := time.Unix(bucketID*recentRequestBucketSeconds, 0).In(time.Local)
	end := start.Add(time.Duration(recentRequestBucketSeconds) * time.Second)
	return start.Format("15:04") + "-" + end.Format("15:04")
}

// recordRecentRequest records a recent request.
func (a *Auth) recordRecentRequest(now time.Time, success bool) {
	if a == nil {
		return
	}
	bucketID := recentRequestBucketID(now)
	idx := recentRequestBucketIndex(bucketID)
	bucket := &a.recentRequests.buckets[idx]
	if bucket.bucketID != bucketID {
		bucket.bucketID = bucketID
		bucket.success = 0
		bucket.failed = 0
	}
	if success {
		bucket.success++
		return
	}
	bucket.failed++
}

// RecentRequestsSnapshot handles a recent requests snapshot.
func (a *Auth) RecentRequestsSnapshot(now time.Time) []RecentRequestBucket {
	// Validate request inputs before mutating persisted state.
	out := make([]RecentRequestBucket, 0, recentRequestBucketCount)
	if a == nil {
		return out
	}

	currentBucketID := recentRequestBucketID(now)
	for i := recentRequestBucketCount - 1; i >= 0; i-- {
		bucketID := currentBucketID - int64(i)
		idx := recentRequestBucketIndex(bucketID)
		bucket := a.recentRequests.buckets[idx]
		entry := RecentRequestBucket{
			Time: formatRecentRequestBucketLabel(bucketID),
		}
		if bucket.bucketID == bucketID {
			entry.Success = bucket.success
			entry.Failed = bucket.failed
		}
		out = append(out, entry)
	}

	return out
}

// Clone copies the Auth structure, duplicating mutable fields to avoid accidental mutation.
func (a *Auth) Clone() *Auth {
	// Keep validation before state changes so failures leave existing data intact.
	if a == nil {
		return nil
	}
	copyAuth := *a
	copyAuth.CredentialCooldowns = cpaauth.CloneCredentialCooldowns(a.CredentialCooldowns)
	copyAuth.ProxyConnectionPool = a.ProxyConnectionPool.Clone()
	copyAuth.LastError = cloneError(a.LastError)
	copyAuth.LastRefreshError = cloneError(a.LastRefreshError)
	if a.RuntimeDisableCooling != nil {
		disableCooling := *a.RuntimeDisableCooling
		copyAuth.RuntimeDisableCooling = &disableCooling
	}
	if len(a.Attributes) > 0 {
		copyAuth.Attributes = make(map[string]string, len(a.Attributes))
		for key, value := range a.Attributes {
			copyAuth.Attributes[key] = value
		}
	}
	if len(a.Metadata) > 0 {
		copyAuth.Metadata = make(map[string]any, len(a.Metadata))
		for key, value := range a.Metadata {
			copyAuth.Metadata[key] = value
		}
	}
	if len(a.ModelStates) > 0 {
		copyAuth.ModelStates = make(map[string]*ModelState, len(a.ModelStates))
		for key, state := range a.ModelStates {
			copyAuth.ModelStates[key] = state.Clone()
		}
	}
	copyAuth.Runtime = a.Runtime
	return &copyAuth
}

// stableAuthIndex handles a stable auth index.
func stableAuthIndex(seed string) string {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:8])
}

// indexSeed handles an index seed.
func (a *Auth) indexSeed() string {
	// Keep validation before state changes so failures leave existing data intact.
	if a == nil {
		return ""
	}

	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatName := ""
	baseURL := ""
	apiKey := ""
	filePath := ""
	if a.Attributes != nil {
		compatName = strings.TrimSpace(a.Attributes["compat_name"])
		baseURL = strings.TrimSpace(a.Attributes["base_url"])
		apiKey = strings.TrimSpace(a.Attributes["api_key"])
		filePath = strings.TrimSpace(a.Attributes["path"])
		if filePath == "" {
			filePath = strings.TrimSpace(a.Attributes["source"])
		}
	}

	if filePath == "" {
		filePath = strings.TrimSpace(a.FileName)
	}
	if filePath == "" {
		filePath = strings.TrimSpace(a.ID)
	}

	if filePath != "" && strings.HasSuffix(strings.ToLower(filePath), ".json") {
		abs, errAbs := filepath.Abs(filePath)
		if errAbs == nil && strings.TrimSpace(abs) != "" {
			filePath = abs
		}
		filePath = filepath.Clean(filePath)

		authType := ""
		if a.Metadata != nil {
			if rawType, ok := a.Metadata["type"].(string); ok {
				authType = strings.TrimSpace(rawType)
			}
		}
		if authType == "" {
			authType = strings.TrimSpace(provider)
		}
		authType = strings.ToLower(strings.TrimSpace(authType))
		if authType != "" {
			return authType + ":" + filePath
		}
	}

	apiPrefix := ""
	if apiKey != "" {
		switch {
		case compatName != "" || strings.EqualFold(provider, "openai-compatibility"):
			apiPrefix = "openai-compatibility"
		case strings.EqualFold(provider, "gemini"):
			apiPrefix = "gemini-api-key"
		case strings.EqualFold(provider, "gemini-interactions"):
			apiPrefix = "interactions-api-key"
		case strings.EqualFold(provider, "codex"):
			apiPrefix = "codex-api-key"
		case strings.EqualFold(provider, "xai"):
			apiPrefix = "xai-api-key"
		case strings.EqualFold(provider, "meta"):
			apiPrefix = "meta-api-key"
		case strings.EqualFold(provider, "claude"):
			apiPrefix = "claude-api-key"
		}
	}
	if apiPrefix != "" {
		return apiPrefix + ":" + strings.TrimSpace(baseURL) + "+" + strings.TrimSpace(apiKey)
	}

	if id := strings.TrimSpace(a.ID); id != "" {
		return "id:" + id
	}

	return ""
}

// EnsureIndex returns a stable index derived from the auth file name or credential identity.
func (a *Auth) EnsureIndex() string {
	if a == nil {
		return ""
	}
	if existingIndex := strings.TrimSpace(a.Index); existingIndex != "" {
		a.Index = existingIndex
		a.indexAssigned = true
		return existingIndex
	}

	seed := a.indexSeed()
	if seed == "" {
		return ""
	}

	idx := stableAuthIndex(seed)
	a.Index = idx
	a.indexAssigned = true
	return idx
}

// Clone duplicates a model state including nested error details.
func (m *ModelState) Clone() *ModelState {
	if m == nil {
		return nil
	}
	copyState := *m
	copyState.LastError = cloneError(m.LastError)
	return &copyState
}

// RequiresPoolProxy covers every private credential, including a suspended
// one, and public credentials explicitly assigned by an administrator.
func (a *Auth) RequiresPoolProxy() bool {
	return a != nil && (a.OwnerUserID != nil || a.PoolProxyID != "")
}

// ProxyInfo handles a proxy info.
func (a *Auth) ProxyInfo() string {
	if a == nil {
		return ""
	}
	proxyStr := strings.TrimSpace(a.ProxyURL)
	if proxyStr == "" {
		return ""
	}
	if idx := strings.Index(proxyStr, "://"); idx > 0 {
		return "via " + proxyStr[:idx] + " proxy"
	}
	return "via proxy"
}

// DisableCoolingOverride returns the auth-scoped disable_cooling override when present.
// Runtime projections take precedence over metadata.
// Metadata is read from "disable_cooling" (or legacy "disable-cooling").
// Callers must treat the returned pointer as read-only.
func (a *Auth) DisableCoolingOverride() *bool {
	if a != nil && a.RuntimeDisableCooling != nil {
		return a.RuntimeDisableCooling
	}
	if disabled, ok := a.policyCredential().DisableCoolingOverride(); ok {
		return &disabled
	}
	return nil
}

// ToolPrefixDisabled returns whether the proxy_ tool name prefix should be
// skipped for this auth. When true, tool names are sent to Anthropic unchanged.
// The value is read from metadata key "tool_prefix_disabled" (or "tool-prefix-disabled").
func (a *Auth) ToolPrefixDisabled() bool {
	return a.policyCredential().ToolPrefixDisabled()
}

// RequestRetryOverride returns the auth-scoped request_retry override when present.
// The value is read from metadata key "request_retry" (or legacy "request-retry").
// A negative value is treated as unset and falls back to the global request-retry.
func (a *Auth) RequestRetryOverride() (int, bool) {
	return a.policyCredential().RequestRetryOverride()
}

// AccountInfo uses the same account identity rules as standalone CPA.
func (a *Auth) AccountInfo() (string, string) {
	return a.policyCredential().AccountInfo()
}

// ExpirationTime follows the active credential partition and its JWT expiry.
func (a *Auth) ExpirationTime() (time.Time, bool) {
	return a.policyCredential().ExpirationTime()
}
