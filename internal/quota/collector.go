package quota

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	antigravityauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	defaultPollInterval                        = time.Minute
	defaultProbeTimeout                        = 20 * time.Second
	defaultProbeLeaseDuration                  = time.Minute
	defaultSnapshotFreshness                   = 30 * time.Minute
	defaultFailureBackoff                      = 5 * time.Minute
	maxFailureBackoff                          = time.Hour
	defaultProviderConcurrency                 = 3
	maxProbeResponseBytes                      = 1 << 20
	codexUsageURL                              = "https://chatgpt.com/backend-api/wham/usage"
	codexResetCreditsURL                       = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	claudeUsageURL                             = "https://api.anthropic.com/api/oauth/usage"
	claudeProfileURL                           = "https://api.anthropic.com/api/oauth/profile"
	devinQuotaURL                              = "https://server.codeium.com/exa.seat_management_pb.SeatManagementService/GetUserStatus"
	kimiUsageURL                               = "https://api.kimi.com/coding/v1/usages"
	xaiBillingURL                              = "https://cli-chat-proxy.grok.com/v1/billing"
	metaQuotaURL                               = "https://api.meta.ai/muse-code/key"
	codexUserAgent                             = "codex_cli_rs/0.76.0 (Debian 13.0.0; x86_64) WindowsTerminal"
	xaiTokenAuthHeader                         = "X-XAI-Token-Auth"
	xaiTokenAuthValue                          = "xai-grok-cli"
	xaiClientVersionHeader                     = "x-grok-client-version"
	xaiClientVersionValue                      = "1.0.70"
	xaiGrokUserAgent                           = "grok-pager/" + xaiClientVersionValue + " grok-shell/" + xaiClientVersionValue + " (macos; aarch64)"
	metaAPIVersionHeader                       = "x-api-version"
	metaAPIVersionValue                        = "1.0.0"
	metaMuseUserAgent                          = "muse-code/1.0.2"
	antigravityCodeAssistURL                   = "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"
	antigravityOAuthTokenURL                   = "https://oauth2.googleapis.com/token"
	antigravityAICodeScope                     = "https://www.googleapis.com/auth/aicode"
	antigravityAICodeBaseURL                   = "https://aicode.googleapis.com"
	antigravityAICodePreprodBaseURL            = "https://preprod-aicode.sandbox.googleapis.com"
	antigravityAICodeQuotaStatusPath           = "/v1alpha:fetchQuotaStatus"
	antigravityAICodeLicensesPath              = "/v1alpha:fetchLicenses"
	antigravityAICodeFlagUseJetskiEndpoint     = "use-aicode-jetski-endpoint"
	antigravityAICodeFlagUsePreprodEndpoint    = "use-aicode-preprod-endpoint"
	antigravityAICodeFlagUseFetchLicenses      = "use-aicode-fetch-licenses"
	antigravityAICodeFlagDarkLaunchQuotaStatus = "dark-launch-aicode-quota-status"
	antigravityAICodeTokenSafetyWindow         = 5 * time.Minute
	antigravityAICodeScopeCooldownPeriod       = antigravityauth.AICodeScopeCooldown
	antigravityAICodeCacheCapacity             = 1024
	defaultAntigravityShadowConcurrency        = 4
)

var defaultAntigravityURLs = []string{
	"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
	"https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal:retrieveUserQuotaSummary",
	"https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
}

type Options struct {
	Owner                                        string
	HomeID                                       string
	GlobalProxyURL                               string
	GlobalProxyURLProvider                       func() string
	PollInterval                                 time.Duration
	ProbeTimeout                                 time.Duration
	LeaseDuration                                time.Duration
	SnapshotFreshness                            time.Duration
	ProviderConcurrency                          int
	CodexUsageURL                                string
	CodexResetCreditsURL                         string
	ClaudeUsageURL                               string
	ClaudeProfileURL                             string
	DevinQuotaURL                                string
	KimiUsageURL                                 string
	XAIBillingURL                                string
	XAIProfileURL                                string
	MetaQuotaURL                                 string
	AntigravityURLs                              []string
	AntigravityCodeAssistURL                     string
	AntigravityAICodeEndpointMode                string
	AntigravityAICodeEndpointModeProvider        func() string
	AntigravityAICodeFlagsProvider               func(context.Context, *coreauth.Auth) (map[string]bool, bool)
	AntigravitySkipRefreshOnTOSViolation         bool
	AntigravitySkipRefreshOnTOSViolationProvider func() bool
	AntigravityOAuthTokenURL                     string
	AntigravityAICodeQuotaStatusURL              string
	AntigravityAICodeLicensesURL                 string
	AntigravityAICodeCooldown                    *antigravityauth.AICodeCooldownRegistry
	Now                                          func() time.Time
	HTTPClient                                   func(*coreauth.Auth, time.Duration) (*http.Client, error)
}

type antigravityAICodeTokenEntry struct {
	accessToken string
	expiresAt   time.Time
	cooldownGen uint64
}

type Collector struct {
	repo                           *cluster.Repository
	options                        Options
	antigravityAICodeFlagsProvider func(context.Context, *coreauth.Auth) (map[string]bool, bool)
	aicodeQuotaStatusURLExplicit   bool
	aicodeLicensesURLExplicit      bool
	globalSem                      chan struct{}
	providerSemMu                  sync.Mutex
	providerSem                    map[string]chan struct{}
	onDemandMu                     sync.Mutex
	onDemandJobs                   map[string]struct{}
	aicodeMu                       sync.Mutex
	aicodeTokenCache               map[string]antigravityAICodeTokenEntry
	aicodeScopeCooldown            map[string]time.Time
	aicodeCooldown                 *antigravityauth.AICodeCooldownRegistry
	unregisterAICodeEvictHook      func()
	shadowCtx                      context.Context
	shadowCancel                   context.CancelFunc
	shadowMu                       sync.Mutex
	shadowStopped                  bool
	shadowInFlight                 map[string]chan struct{}
	background                     sync.WaitGroup
}

func NewCollector(repo *cluster.Repository, options Options) *Collector {
	if repo == nil {
		return nil
	}
	if strings.TrimSpace(options.Owner) == "" {
		hostname, _ := os.Hostname()
		options.Owner = fmt.Sprintf("%s-%d", strings.TrimSpace(hostname), os.Getpid())
	}
	if options.PollInterval <= 0 {
		options.PollInterval = defaultPollInterval
	}
	if options.ProbeTimeout <= 0 {
		options.ProbeTimeout = defaultProbeTimeout
	}
	if options.LeaseDuration <= 0 {
		options.LeaseDuration = defaultProbeLeaseDuration
	}
	if options.SnapshotFreshness <= 0 {
		options.SnapshotFreshness = defaultSnapshotFreshness
	}
	if repo.DialectName() == "sqlite" {
		options.ProviderConcurrency = 1
	} else if options.ProviderConcurrency <= 0 {
		options.ProviderConcurrency = defaultProviderConcurrency
	}
	if strings.TrimSpace(options.CodexUsageURL) == "" {
		options.CodexUsageURL = codexUsageURL
	}
	if strings.TrimSpace(options.CodexResetCreditsURL) == "" {
		options.CodexResetCreditsURL = codexResetCreditsURL
	}
	if strings.TrimSpace(options.ClaudeUsageURL) == "" {
		options.ClaudeUsageURL = claudeUsageURL
	}
	if strings.TrimSpace(options.ClaudeProfileURL) == "" {
		options.ClaudeProfileURL = claudeProfileURL
	}
	if strings.TrimSpace(options.DevinQuotaURL) == "" {
		options.DevinQuotaURL = devinQuotaURL
	}
	if strings.TrimSpace(options.KimiUsageURL) == "" {
		options.KimiUsageURL = kimiUsageURL
	}
	if strings.TrimSpace(options.XAIBillingURL) == "" {
		options.XAIBillingURL = xaiBillingURL
	}
	if strings.TrimSpace(options.XAIProfileURL) == "" {
		options.XAIProfileURL = xaiSiblingEndpoint(options.XAIBillingURL, "user")
	}
	if strings.TrimSpace(options.MetaQuotaURL) == "" {
		options.MetaQuotaURL = metaQuotaURL
	}
	hasDefaultAntigravityURLs := len(options.AntigravityURLs) == 0
	if hasDefaultAntigravityURLs {
		options.AntigravityURLs = append([]string(nil), defaultAntigravityURLs...)
	}
	if strings.TrimSpace(options.AntigravityCodeAssistURL) == "" && hasDefaultAntigravityURLs {
		options.AntigravityCodeAssistURL = antigravityCodeAssistURL
	}
	if strings.TrimSpace(options.AntigravityOAuthTokenURL) == "" {
		options.AntigravityOAuthTokenURL = antigravityOAuthTokenURL
	}
	hasExplicitAICodeQuotaStatusURL := strings.TrimSpace(options.AntigravityAICodeQuotaStatusURL) != ""
	hasExplicitAICodeLicensesURL := strings.TrimSpace(options.AntigravityAICodeLicensesURL) != ""
	aicodeBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("AICODE_ENDPOINT_URL")), "/")
	if aicodeBaseURL == "" {
		aicodeBaseURL = antigravityAICodeBaseURL
	}
	if !hasExplicitAICodeQuotaStatusURL {
		options.AntigravityAICodeQuotaStatusURL = aicodeBaseURL + antigravityAICodeQuotaStatusPath
	}
	if !hasExplicitAICodeLicensesURL {
		options.AntigravityAICodeLicensesURL = aicodeBaseURL + antigravityAICodeLicensesPath
	}
	if options.Now == nil {
		options.Now = func() time.Time { return time.Now().UTC() }
	}
	if options.HTTPClient == nil {
		options.HTTPClient = func(auth *coreauth.Auth, timeout time.Duration) (*http.Client, error) {
			globalProxyURL := strings.TrimSpace(options.GlobalProxyURL)
			if options.GlobalProxyURLProvider != nil {
				globalProxyURL = strings.TrimSpace(options.GlobalProxyURLProvider())
			}
			return quotaHTTPClient(auth, globalProxyURL, timeout)
		}
	}
	shadowCtx, shadowCancel := context.WithCancel(context.Background())
	collector := &Collector{
		repo:                           repo,
		options:                        options,
		antigravityAICodeFlagsProvider: options.AntigravityAICodeFlagsProvider,
		aicodeQuotaStatusURLExplicit:   hasExplicitAICodeQuotaStatusURL,
		aicodeLicensesURLExplicit:      hasExplicitAICodeLicensesURL,
		providerSem:                    make(map[string]chan struct{}),
		onDemandJobs:                   make(map[string]struct{}),
		aicodeTokenCache:               make(map[string]antigravityAICodeTokenEntry),
		aicodeScopeCooldown:            make(map[string]time.Time),
		aicodeCooldown:                 options.AntigravityAICodeCooldown,
		shadowCtx:                      shadowCtx,
		shadowCancel:                   shadowCancel,
		shadowInFlight:                 make(map[string]chan struct{}),
	}
	if repo.DialectName() == "sqlite" {
		collector.globalSem = make(chan struct{}, options.ProviderConcurrency)
	}
	collector.unregisterAICodeEvictHook = collector.antigravityAICodeCooldownRegistry().RegisterEvictHook(func(grantKey string) {
		collector.aicodeMu.Lock()
		delete(collector.aicodeTokenCache, grantKey)
		collector.aicodeMu.Unlock()
	})
	return collector
}

func (c *Collector) Start(ctx context.Context) {
	if c == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	go c.run(ctx)
	log.WithFields(log.Fields{"interval": c.options.PollInterval, "concurrency": c.options.ProviderConcurrency}).Info("quota collector started")
}

func (c *Collector) antigravityShadowConcurrencyLimit() int {
	if c != nil && c.options.ProviderConcurrency > 0 {
		return c.options.ProviderConcurrency
	}
	return defaultAntigravityShadowConcurrency
}

// Stop cancels any in-flight asynchronous shadow evaluations and waits for them to exit.
func (c *Collector) Stop() {
	if c == nil {
		return
	}
	c.shadowMu.Lock()
	c.shadowStopped = true
	cancel := c.shadowCancel
	unsub := c.unregisterAICodeEvictHook
	c.unregisterAICodeEvictHook = nil
	active := make([]chan struct{}, 0, len(c.shadowInFlight))
	for _, doneCh := range c.shadowInFlight {
		active = append(active, doneCh)
	}
	c.shadowMu.Unlock()
	if unsub != nil {
		unsub()
	}
	if cancel != nil {
		cancel()
	}
	for _, doneCh := range active {
		<-doneCh
	}
}

// WaitShadow waits for all currently running asynchronous shadow evaluations to finish.
func (c *Collector) WaitShadow() {
	if c == nil {
		return
	}
	c.shadowMu.Lock()
	active := make([]chan struct{}, 0, len(c.shadowInFlight))
	for _, doneCh := range c.shadowInFlight {
		active = append(active, doneCh)
	}
	c.shadowMu.Unlock()
	for _, doneCh := range active {
		<-doneCh
	}
}

func (c *Collector) run(ctx context.Context) {
	defer func() {
		c.shadowMu.Lock()
		c.shadowStopped = true
		cancel := c.shadowCancel
		c.shadowMu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	c.collect(ctx)
	ticker := time.NewTicker(c.options.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.collect(ctx)
		}
	}
}

func (c *Collector) collect(ctx context.Context) {
	auths, errAuths := c.repo.ListAuths(ctx)
	if errAuths != nil {
		log.WithError(errAuths).Warn("quota collector: list credentials failed")
		return
	}
	c.collectCredentials(ctx, auths, false)
}

// TriggerCollection queues an asynchronous forced collection round for the
// matching credentials and returns how many new local jobs were accepted.
// Empty filters accept every eligible credential. The round runs on a detached
// context so it outlives the caller (for example an HTTP request).
func (c *Collector) TriggerCollection(ctx context.Context, credentialIDs map[string]struct{}, providers map[string]struct{}) (int, error) {
	if c == nil || c.repo == nil {
		return 0, fmt.Errorf("quota collector is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	auths, errAuths := c.repo.ListAuths(ctx)
	if errAuths != nil {
		return 0, errAuths
	}
	accepted := make([]*coreauth.Auth, 0, len(auths))
	c.onDemandMu.Lock()
	for _, auth := range auths {
		if !c.quotaProbeEligible(auth) {
			continue
		}
		if len(credentialIDs) > 0 {
			if _, ok := credentialIDs[strings.TrimSpace(auth.ID)]; !ok {
				continue
			}
		}
		if len(providers) > 0 {
			if _, ok := providers[normalizedQuotaProvider(auth.Provider)]; !ok {
				continue
			}
		}
		credentialID := strings.TrimSpace(auth.ID)
		if _, exists := c.onDemandJobs[credentialID]; exists {
			continue
		}
		c.onDemandJobs[credentialID] = struct{}{}
		accepted = append(accepted, auth)
	}
	c.onDemandMu.Unlock()
	if len(accepted) > 0 {
		c.background.Add(1)
		go func() {
			defer c.background.Done()
			c.collectCredentials(context.WithoutCancel(ctx), accepted, true)
		}()
	}
	return len(accepted), nil
}

// Wait waits for asynchronous on-demand collection rounds to finish. It is
// primarily useful for deterministic tests.
func (c *Collector) Wait() {
	if c == nil {
		return
	}
	c.background.Wait()
}

func (c *Collector) collectCredentials(ctx context.Context, auths []*coreauth.Auth, force bool) {
	var wait sync.WaitGroup
	for _, auth := range auths {
		if !c.quotaProbeEligible(auth) {
			if force {
				c.releaseOnDemandJob(auth)
			}
			continue
		}
		sem := c.quotaSemaphore(auth.Provider)
		wait.Add(1)
		go func(candidate *coreauth.Auth, release chan struct{}) {
			defer wait.Done()
			if force {
				defer c.releaseOnDemandJob(candidate)
			}
			select {
			case release <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-release }()
			c.collectCredential(ctx, candidate, force)
		}(auth, sem)
	}
	wait.Wait()
}

func (c *Collector) quotaSemaphore(provider string) chan struct{} {
	if c.globalSem != nil {
		return c.globalSem
	}
	provider = normalizedQuotaProvider(provider)
	c.providerSemMu.Lock()
	defer c.providerSemMu.Unlock()
	sem := c.providerSem[provider]
	if sem == nil {
		sem = make(chan struct{}, c.options.ProviderConcurrency)
		c.providerSem[provider] = sem
	}
	return sem
}

func (c *Collector) releaseOnDemandJob(auth *coreauth.Auth) {
	if c == nil || auth == nil {
		return
	}
	c.onDemandMu.Lock()
	delete(c.onDemandJobs, strings.TrimSpace(auth.ID))
	c.onDemandMu.Unlock()
}

func (c *Collector) collectCredential(ctx context.Context, auth *coreauth.Auth, force bool) {
	now := c.options.Now().UTC()
	var claimed bool
	var errClaim error
	if force {
		claimed, errClaim = c.repo.ForceClaimEligibleQuotaProbe(ctx, auth.ID, c.options.Owner, now, c.options.LeaseDuration)
	} else {
		claimed, errClaim = c.repo.ClaimEligibleQuotaProbe(ctx, auth.ID, c.options.Owner, now, c.options.LeaseDuration)
	}
	if errClaim != nil {
		log.WithError(errClaim).WithField("credential_id", auth.ID).Warn("quota collector: claim failed")
		return
	}
	if !claimed {
		return
	}
	resolveCtx, cancelResolve := context.WithTimeout(ctx, c.options.ProbeTimeout)
	resolved, _, errResolve := c.repo.GetAuth(resolveCtx, auth.ID)
	cancelResolve()
	if errResolve != nil || resolved == nil {
		c.failProbe(ctx, auth.ID, &probeError{code: "AUTH_RESOLVE_FAILED", message: "Credential could not be resolved for quota collection.", retryable: true})
		return
	}
	auth = resolved
	result, errProbe := c.probeCredential(ctx, auth)
	if errProbe != nil {
		c.failProbe(ctx, auth.ID, errProbe)
		return
	}
	observedAt := c.options.Now().UTC()
	expiresAt := observedAt.Add(c.options.SnapshotFreshness)
	if result.boundWindowLifetimes {
		// A reset ends that window's lifetime, not every other cycle's lifetime.
		for index := range result.windows {
			window := &result.windows[index]
			deadline := window.ObservedAt.Add(c.options.SnapshotFreshness)
			if window.ExpiresAt != nil && window.ExpiresAt.Before(deadline) {
				deadline = window.ExpiresAt.UTC()
			}
			// The reset may have passed between parsing and persistence.
			if window.ResetAt != nil && window.ResetAt.Before(deadline) {
				deadline = window.ResetAt.UTC()
			}
			window.ExpiresAt = &deadline
			if deadline.Before(expiresAt) {
				expiresAt = deadline
			}
		}
	}
	nextProbeAt := expiresAt
	var nextProbeNotBefore *time.Time
	if result.retryAfter > 0 {
		retryAt := observedAt.Add(result.retryAfter)
		nextProbeNotBefore = &retryAt
		if retryAt.After(nextProbeAt) {
			nextProbeAt = retryAt
		}
	}
	status := quotaWindowAggregateStatus(result.windows)
	collectionStatus := "success"
	if result.partial {
		collectionStatus = "partial"
	}
	snapshotVersion := cluster.QuotaSnapshotVersion(auth.Provider)
	input := cluster.QuotaSnapshotWrite{
		CredentialID: auth.ID, QuotaStatus: status, CollectionStatus: collectionStatus, Source: "active_probe",
		ObservedAt: &observedAt, MaxAcceptedObservedAt: &observedAt, ExpiresAt: &expiresAt, LastAttemptAt: &observedAt, LastSuccessAt: &observedAt,
		NextProbeAt: &nextProbeAt, NextProbeNotBefore: nextProbeNotBefore, ConsecutiveFailure: 0, Error: result.collectionError, Plan: result.plan, FallbackPlan: result.fallbackPlan, ReplacePlan: result.replacePlan, ParserVersion: snapshotVersion, CollectorVersion: snapshotVersion,
		ResetCredits: result.resetCredits, ReplaceResetCredits: result.replaceResetCredits,
		ExpectedProbeOwner: c.options.Owner, ClearProbeLease: true, ReplaceWindows: result.replaceWindows, PreserveWindowPrefixes: result.preserveWindowPrefixes, Windows: result.windows,
	}
	if strings.TrimSpace(c.options.HomeID) != "" {
		input.Runtime = &cluster.QuotaRuntime{HomeID: c.options.HomeID, HomeLabel: c.options.HomeID}
	}
	if normalizedQuotaProvider(auth.Provider) == "devin" && auth.Quota.Exceeded && !result.partial && len(result.windows) == 2 &&
		result.windows[0].Remaining != nil && *result.windows[0].Remaining > 0 &&
		result.windows[1].Remaining != nil && *result.windows[1].Remaining > 0 {
		input.DevinRecovery = &cluster.DevinProbeRecovery{StartedAt: now, IdentityVersion: auth.CredentialIdentityVersion,
			SessionDigest: sha256.Sum256([]byte(coreauth.DevinSessionToken(auth))), Daily: *result.windows[0].Remaining, Weekly: *result.windows[1].Remaining}
	}
	updated, errUpsert := c.repo.UpsertQuotaSnapshot(ctx, input)
	if errUpsert != nil {
		log.WithError(errUpsert).WithField("credential_id", auth.ID).Warn("quota collector: persist snapshot failed")
		c.failProbe(ctx, auth.ID, &probeError{code: "SNAPSHOT_PERSIST_FAILED", message: "Quota snapshot could not be persisted.", retryable: true})
		return
	}
	if !updated {
		log.WithField("credential_id", auth.ID).Debug("quota collector: probe completion ignored after lease loss")
		return
	}
	log.WithFields(log.Fields{
		"credential_id": auth.ID,
		"provider":      normalizedQuotaProvider(auth.Provider),
		"window_count":  len(result.windows),
		"partial":       result.partial,
		"observed_at":   observedAt,
	}).Debug("quota collector: snapshot persisted")
}

type probeResult struct {
	windows                []cluster.QuotaWindow
	plan                   *cluster.QuotaPlan
	fallbackPlan           *cluster.QuotaPlan
	resetCredits           *cluster.QuotaResetCredits
	partial                bool
	replaceWindows         bool
	preserveWindowPrefixes []string
	replacePlan            bool
	replaceResetCredits    bool
	collectionError        *cluster.QuotaCollectionError
	retryAfter             time.Duration
	boundWindowLifetimes   bool
}

func (c *Collector) probeCredential(ctx context.Context, auth *coreauth.Auth) (probeResult, *probeError) {
	switch normalizedQuotaProvider(auth.Provider) {
	case "codex":
		return c.probeCodex(ctx, auth)
	case "claude":
		return c.probeClaude(ctx, auth)
	case "devin":
		return c.probeDevin(ctx, auth)
	case "antigravity":
		return c.probeAntigravity(ctx, auth)
	case "kimi":
		windows, errProbe := c.probeKimi(ctx, auth)
		return probeResult{windows: windows, replaceWindows: true, replacePlan: true}, errProbe
	case "xai":
		return c.probeXAI(ctx, auth)
	case "meta":
		return c.probeMeta(ctx, auth)
	default:
		return probeResult{}, &probeError{code: "PROVIDER_UNSUPPORTED", message: "Credential provider does not have a quota collector.", retryable: false}
	}
}

func (c *Collector) probeCodex(ctx context.Context, auth *coreauth.Auth) (probeResult, *probeError) {
	headers := http.Header{"Content-Type": []string{"application/json"}, "User-Agent": []string{codexUserAgent}}
	if accountID := quotaMetadataString(auth.Metadata, "account_id", "accountId", "chatgpt_account_id", "chatgptAccountId"); accountID != "" {
		headers.Set("Chatgpt-Account-Id", accountID)
	}
	body, _, errRequest := c.probeRequest(ctx, auth, http.MethodGet, c.options.CodexUsageURL, nil, headers)
	if errRequest != nil {
		return probeResult{}, errRequest
	}
	observedAt := c.options.Now().UTC()
	usage, errParse := parseCodexUsage(body, observedAt)
	if errParse != nil || len(usage.windows) == 0 {
		return probeResult{}, &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Upstream quota response did not contain usable windows.", retryable: true}
	}
	if usage.plan == nil {
		usage.plan = codexPlanFromAuth(auth)
	}
	result := probeResult{
		windows:             usage.windows,
		plan:                usage.plan,
		resetCredits:        codexResetCreditsCountFallback(usage.resetCreditsAvailableCount, observedAt),
		replaceWindows:      true,
		replacePlan:         true,
		replaceResetCredits: true,
	}
	resetHeaders := headers.Clone()
	resetHeaders.Set("Accept", "application/json")
	resetBody, _, errResetRequest := c.probeRequest(ctx, auth, http.MethodGet, c.options.CodexResetCreditsURL, nil, resetHeaders)
	if errResetRequest != nil {
		if codexResetCreditDetailsRequired(usage.resetCreditsAvailableCount) {
			result.partial = true
			result.collectionError = probeCollectionError(errResetRequest, observedAt)
		}
		return result, nil
	}
	resetCredits, errResetParse := parseCodexResetCredits(resetBody, observedAt, usage.resetCreditsAvailableCount)
	if errResetParse != nil {
		if codexResetCreditDetailsRequired(usage.resetCreditsAvailableCount) {
			resetError := &probeError{code: "RESET_CREDITS_RESPONSE_INVALID", message: "Codex reset credits response could not be parsed.", retryable: true}
			result.partial = true
			result.collectionError = probeCollectionError(resetError, observedAt)
		}
		return result, nil
	}
	result.resetCredits = resetCredits
	result.replaceResetCredits = true
	return result, nil
}

func codexPlanFromAuth(auth *coreauth.Auth) *cluster.QuotaPlan {
	if auth == nil {
		return nil
	}
	if auth.Attributes != nil {
		for _, key := range []string{"plan_type", "planType"} {
			if plan := codexPlan(auth.Attributes[key]); plan != nil {
				return plan
			}
		}
	}
	if plan := codexPlan(quotaMetadataString(auth.Metadata, "plan_type", "planType")); plan != nil {
		return plan
	}
	return codexPlanFromIDToken(auth)
}

func codexPlanFromIDToken(auth *coreauth.Auth) *cluster.QuotaPlan {
	if auth == nil {
		return nil
	}
	var candidates []any
	if auth.Metadata != nil {
		candidates = append(candidates, auth.Metadata["id_token"], auth.Metadata["idToken"])
	}
	if auth.Attributes != nil {
		candidates = append(candidates, auth.Attributes["id_token"], auth.Attributes["idToken"])
	}
	for _, candidate := range candidates {
		payload := parseQuotaIDTokenPayload(candidate)
		if payload == nil {
			continue
		}
		if plan := codexPlan(quotaMetadataString(payload, "plan_type", "planType", "chatgpt_plan_type", "chatgptPlanType")); plan != nil {
			return plan
		}
		if nested, ok := payload["https://api.openai.com/auth"].(map[string]any); ok {
			if plan := codexPlan(quotaMetadataString(nested, "plan_type", "planType", "chatgpt_plan_type", "chatgptPlanType")); plan != nil {
				return plan
			}
		}
	}
	return nil
}

func parseQuotaIDTokenPayload(value any) map[string]any {
	switch typed := value.(type) {
	case map[string]any:
		return typed
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return nil
		}
		var direct map[string]any
		if json.Unmarshal([]byte(trimmed), &direct) == nil && direct != nil {
			return direct
		}
		parts := strings.Split(trimmed, ".")
		if len(parts) < 2 {
			return nil
		}
		decoded, errDecode := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
		if errDecode != nil {
			return nil
		}
		var claims map[string]any
		if json.Unmarshal(decoded, &claims) == nil && claims != nil {
			return claims
		}
	}
	return nil
}

func codexResetCreditsCountFallback(availableCount *int, observedAt time.Time) *cluster.QuotaResetCredits {
	if availableCount == nil {
		return nil
	}
	count := *availableCount
	return &cluster.QuotaResetCredits{AvailableCount: &count, ObservedAt: observedAt.UTC(), Credits: []cluster.QuotaResetCredit{}}
}

func codexResetCreditDetailsRequired(availableCount *int) bool {
	return availableCount != nil && *availableCount > 0
}

func (c *Collector) probeRequest(ctx context.Context, auth *coreauth.Auth, method string, targetURL string, body []byte, headers http.Header) ([]byte, http.Header, *probeError) {
	token := quotaAccessToken(auth)
	if token == "" {
		return nil, nil, &probeError{code: "AUTH_TOKEN_UNAVAILABLE", message: "Credential access token is unavailable.", retryable: true}
	}
	return c.probeRequestWithToken(ctx, auth, token, method, targetURL, body, headers)
}

func (c *Collector) probeRequestWithToken(ctx context.Context, auth *coreauth.Auth, token string, method string, targetURL string, body []byte, headers http.Header) ([]byte, http.Header, *probeError) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, nil, &probeError{code: "AUTH_TOKEN_UNAVAILABLE", message: "Credential access token is unavailable.", retryable: true}
	}
	headers = headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	for key := range headers {
		if strings.EqualFold(key, "Authorization") {
			delete(headers, key)
		}
	}
	headers.Set("Authorization", "Bearer "+token)
	return c.probeHTTPRequest(ctx, auth, method, targetURL, body, headers)
}

func (c *Collector) probeRequestRaw(ctx context.Context, auth *coreauth.Auth, method string, targetURL string, body []byte, headers http.Header) ([]byte, int, http.Header, *probeError) {
	token := quotaAccessToken(auth)
	if token == "" {
		return nil, 0, nil, &probeError{code: "AUTH_TOKEN_UNAVAILABLE", message: "Credential access token is unavailable.", retryable: true}
	}
	return c.probeRequestWithTokenRaw(ctx, auth, token, method, targetURL, body, headers)
}

func (c *Collector) probeRequestWithTokenRaw(ctx context.Context, auth *coreauth.Auth, token string, method string, targetURL string, body []byte, headers http.Header) ([]byte, int, http.Header, *probeError) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, 0, nil, &probeError{code: "AUTH_TOKEN_UNAVAILABLE", message: "Credential access token is unavailable.", retryable: true}
	}
	headers = headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	for key := range headers {
		if strings.EqualFold(key, "Authorization") {
			delete(headers, key)
		}
	}
	headers.Set("Authorization", "Bearer "+token)
	return c.probeHTTPRequestRaw(ctx, auth, method, targetURL, body, headers)
}

// probeHTTPRequest shares transport and safe error handling with body-authenticated collectors.
func (c *Collector) probeHTTPRequest(ctx context.Context, auth *coreauth.Auth, method string, targetURL string, body []byte, headers http.Header) ([]byte, http.Header, *probeError) {
	payload, _, respHeaders, failure := c.probeHTTPRequestRaw(ctx, auth, method, targetURL, body, headers)
	if failure != nil {
		return nil, respHeaders, failure
	}
	return payload, respHeaders, nil
}

// probeHTTPRequestRaw returns the bounded raw response payload even on non-2xx
// statuses so protocol-specific callers can classify upstream error reasons
// without exposing raw upstream error bodies in persisted QuotaCollectionError.
func (c *Collector) probeHTTPRequestRaw(ctx context.Context, auth *coreauth.Auth, method string, targetURL string, body []byte, headers http.Header) ([]byte, int, http.Header, *probeError) {
	return c.probeHTTPRequestRawWithOptions(ctx, auth, method, targetURL, body, headers, false, false, true)
}

// probeHTTPRequestRawHTTP11NoALPNNoRedirect performs probeHTTPRequestRaw over an
// isolated HTTP/1.1-only no-ALPN transport with automatic redirects disabled.
func (c *Collector) probeHTTPRequestRawHTTP11NoALPNNoRedirect(ctx context.Context, auth *coreauth.Auth, method string, targetURL string, body []byte, headers http.Header) ([]byte, int, http.Header, *probeError) {
	return c.probeHTTPRequestRawWithOptions(ctx, auth, method, targetURL, body, headers, true, true, true)
}

// probeHTTPRequestRawHTTP11NoALPNNoRedirectNoTimeout performs an isolated
// HTTP/1.1-only no-ALPN no-redirect request bound only to ctx cancellation with
// no per-request deadline or total client timeout.
func (c *Collector) probeHTTPRequestRawHTTP11NoALPNNoRedirectNoTimeout(ctx context.Context, auth *coreauth.Auth, method string, targetURL string, body []byte, headers http.Header) ([]byte, int, http.Header, *probeError) {
	return c.probeHTTPRequestRawWithOptions(ctx, auth, method, targetURL, body, headers, true, true, false)
}

func (c *Collector) probeHTTPRequestRawWithOptions(ctx context.Context, auth *coreauth.Auth, method string, targetURL string, body []byte, headers http.Header, forceHTTP11NoALPN bool, disableRedirects bool, applyTimeout bool) ([]byte, int, http.Header, *probeError) {
	requestCtx := ctx
	if requestCtx == nil {
		requestCtx = context.Background()
	}
	clientTimeout := time.Duration(0)
	if applyTimeout {
		var cancel context.CancelFunc
		requestCtx, cancel = context.WithTimeout(requestCtx, c.options.ProbeTimeout)
		defer cancel()
		clientTimeout = c.options.ProbeTimeout
	}
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, errRequest := http.NewRequestWithContext(requestCtx, method, targetURL, bodyReader)
	if errRequest != nil {
		return nil, 0, nil, &probeError{code: "PROBE_REQUEST_INVALID", message: "Quota probe request could not be created.", retryable: false}
	}
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	client, errClient := c.options.HTTPClient(auth, clientTimeout)
	if errClient != nil {
		return nil, 0, nil, &probeError{code: "PROBE_TRANSPORT_INVALID", message: "Credential proxy configuration is invalid.", retryable: false}
	}
	// A client factory may share its client across concurrent probes.
	var requestClient http.Client
	cleanup := func() {}
	if forceHTTP11NoALPN {
		requestClient, cleanup = cloneQuotaHTTPClientHTTP11NoALPN(client)
	} else {
		requestClient = *client
		requestClient.CheckRedirect = proxyutil.SameOriginRedirectPolicy(client.CheckRedirect)
	}
	if !applyTimeout {
		requestClient.Timeout = 0
	}
	if disableRedirects {
		requestClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	defer cleanup()
	resp, errDo := requestClient.Do(req)
	if errDo != nil {
		return nil, 0, nil, &probeError{code: "UPSTREAM_UNAVAILABLE", message: "Upstream quota endpoint is unavailable.", retryable: true}
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("quota collector: close response body failed")
		}
	}()
	payload, errRead := io.ReadAll(io.LimitReader(resp.Body, maxProbeResponseBytes+1))
	requestID := quotaResponseRequestID(resp.Header)
	if errRead != nil || len(payload) > maxProbeResponseBytes {
		return nil, resp.StatusCode, resp.Header, &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Upstream quota response could not be read safely.", retryable: true, statusCode: resp.StatusCode, requestID: requestID}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		failure := quotaHTTPProbeError(resp.StatusCode, requestID)
		failure.retryAfter = quotaRetryAfter(resp.Header, c.options.Now().UTC())
		return payload, resp.StatusCode, resp.Header, failure
	}
	return payload, resp.StatusCode, resp.Header, nil
}

func (c *Collector) failProbe(ctx context.Context, credentialID string, failure *probeError) {
	if failure == nil {
		return
	}
	now := c.options.Now().UTC()
	delay := defaultFailureBackoff
	if !failure.retryable {
		delay = maxFailureBackoff
	} else {
		if item, errGet := c.repo.GetQuotaCredential(ctx, credentialID, now); errGet == nil && item.ConsecutiveFailure > 0 {
			for index := 0; index < item.ConsecutiveFailure && delay < maxFailureBackoff; index++ {
				delay *= 2
			}
			if delay > maxFailureBackoff {
				delay = maxFailureBackoff
			}
		}
	}
	delay = quotaBackoffWithJitter(delay, credentialID)
	if failure.retryAfter > delay {
		delay = failure.retryAfter
	}
	nextProbeAt := now.Add(delay)
	occurredAt := now
	collectionError := cluster.QuotaCollectionError{Code: failure.code, Message: failure.message, Retryable: failure.retryable, OccurredAt: &occurredAt}
	if failure.statusCode > 0 {
		collectionError.UpstreamStatusCode = &failure.statusCode
	}
	if failure.requestID != "" {
		collectionError.RequestID = &failure.requestID
	}
	if errFail := c.repo.FailQuotaProbeAt(ctx, credentialID, c.options.Owner, collectionError, nextProbeAt, now); errFail != nil {
		if errors.Is(errFail, cluster.ErrQuotaProbeLeaseLost) {
			log.WithField("credential_id", credentialID).Debug("quota collector: failure ignored after lease loss")
			return
		}
		log.WithError(errFail).WithField("credential_id", credentialID).Warn("quota collector: persist failure failed")
		return
	}
	log.WithFields(log.Fields{
		"credential_id": credentialID,
		"error_code":    failure.code,
		"retryable":     failure.retryable,
		"status_code":   failure.statusCode,
		"next_probe_at": nextProbeAt,
	}).Debug("quota collector: failure persisted")
}

func quotaBackoffWithJitter(delay time.Duration, credentialID string) time.Duration {
	if delay <= 0 {
		return delay
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(strings.TrimSpace(credentialID)))
	percent := time.Duration(hash.Sum32() % 21)
	return delay + delay*percent/100
}

func (c *Collector) skipAntigravityTOSRefresh() bool {
	if c == nil {
		return false
	}
	if c.options.AntigravitySkipRefreshOnTOSViolationProvider != nil {
		return c.options.AntigravitySkipRefreshOnTOSViolationProvider()
	}
	return c.options.AntigravitySkipRefreshOnTOSViolation
}

func (c *Collector) shouldSkipAntigravityTOSProbe(auth *coreauth.Auth) bool {
	if !c.skipAntigravityTOSRefresh() {
		return false
	}
	return coreauth.HasAntigravityTOSViolation(auth)
}

func (c *Collector) quotaProbeEligible(auth *coreauth.Auth) bool {
	if !quotaProbeEligible(auth) {
		return false
	}
	if c.shouldSkipAntigravityTOSProbe(auth) {
		return false
	}
	return true
}

func quotaProbeEligible(auth *coreauth.Auth) bool {
	if auth == nil || strings.TrimSpace(auth.ID) == "" || auth.Disabled || auth.Status == coreauth.StatusDisabled || coreauth.RefreshBlocksDispatch(auth) {
		return false
	}
	if quotaProviderAPIKeyAuth(auth) {
		return false
	}
	switch normalizedQuotaProvider(auth.Provider) {
	case "codex", "claude", "antigravity", "devin", "kimi", "xai", "meta":
		return true
	default:
		return false
	}
}

func quotaProviderAPIKeyAuth(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	switch quotaExplicitAuthKind(auth) {
	case "provider_api_key":
		return true
	case "oauth":
		return false
	}
	if auth.Attributes == nil {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(auth.Attributes["source"]), "config:") {
		return true
	}
	return strings.TrimSpace(auth.Attributes["api_key"]) != "" && quotaMetadataString(auth.Metadata, "type") == ""
}

func quotaExplicitAuthKind(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	value := ""
	if auth.Attributes != nil {
		value = strings.TrimSpace(auth.Attributes["auth_kind"])
	}
	if value == "" {
		value = quotaMetadataString(auth.Metadata, "auth_kind")
	}
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, "-", "_")
	switch value {
	case "apikey", "api_key", "provider_api_key":
		return "provider_api_key"
	case "oauth", "oauth2":
		return "oauth"
	default:
		return ""
	}
}

func normalizedQuotaProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic", "claude":
		return "claude"
	case "antigravity":
		return "antigravity"
	case "codex":
		return "codex"
	case "kimi":
		return "kimi"
	case "xai", "grok":
		return "xai"
	case "meta", "muse":
		return "meta"
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

func quotaHTTPClient(auth *coreauth.Auth, globalProxyURL string, timeout time.Duration) (*http.Client, error) {
	client := &http.Client{Timeout: timeout}
	proxyURL := strings.TrimSpace(globalProxyURL)
	if auth != nil && strings.TrimSpace(auth.ProxyURL) != "" {
		proxyURL = strings.TrimSpace(auth.ProxyURL)
	}
	if proxyURL == "" {
		client.Transport = proxyutil.NewDirectTransport()
		return client, nil
	}
	transport, _, errTransport := proxyutil.BuildHTTPTransport(proxyURL)
	if errTransport != nil {
		return nil, errTransport
	}
	if transport != nil {
		client.Transport = transport
	}
	return client, nil
}

// cloneQuotaHTTPClientHTTP11NoALPN derives an isolated HTTP/1.1-only no-ALPN
// client for Antigravity OAuth /token exchanges, preserving custom non-*http.Transport
// RoundTrippers and returning a cleanup callback that closes idle connections.
func cloneQuotaHTTPClientHTTP11NoALPN(client *http.Client) (http.Client, func()) {
	requestClient := *client
	requestClient.CheckRedirect = proxyutil.SameOriginRedirectPolicy(client.CheckRedirect)
	cleanup := func() {}
	var base *http.Transport
	switch transport := requestClient.Transport.(type) {
	case nil:
		if defaultTransport, okDefault := http.DefaultTransport.(*http.Transport); okDefault && defaultTransport != nil {
			base = defaultTransport
		} else if http.DefaultTransport != nil {
			return requestClient, cleanup
		}
	case *http.Transport:
		if transport != nil {
			base = transport
		} else if defaultTransport, okDefault := http.DefaultTransport.(*http.Transport); okDefault && defaultTransport != nil {
			base = defaultTransport
		} else if http.DefaultTransport != nil {
			return requestClient, cleanup
		}
	default:
		return requestClient, cleanup
	}
	var owned *http.Transport
	if base != nil {
		owned = base.Clone()
	} else {
		owned = &http.Transport{}
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	owned.Protocols = &protocols
	owned.ForceAttemptHTTP2 = false
	owned.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if owned.TLSClientConfig != nil {
		owned.TLSClientConfig = owned.TLSClientConfig.Clone()
	} else {
		owned.TLSClientConfig = &tls.Config{}
	}
	owned.TLSClientConfig.NextProtos = nil
	owned.MaxIdleConnsPerHost = -1
	requestClient.Transport = owned
	cleanup = owned.CloseIdleConnections
	return requestClient, cleanup
}

func quotaAccessToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if value := quotaMetadataString(auth.Metadata, "access_token", "accessToken"); value != "" {
		return value
	}
	for _, key := range []string{"token", "Token"} {
		switch token := auth.Metadata[key].(type) {
		case map[string]any:
			if value := quotaMetadataString(token, "access_token", "accessToken"); value != "" {
				return value
			}
		case map[string]string:
			for _, candidate := range []string{"access_token", "accessToken"} {
				if value := strings.TrimSpace(token[candidate]); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

func quotaMetadataString(metadata map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := metadata[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func quotaResponseRequestID(headers http.Header) string {
	for _, key := range []string{"X-Request-ID", "Request-ID", "OpenAI-Request-ID"} {
		if value := cluster.SafeQuotaRequestID(headers.Get(key)); value != "" {
			return value
		}
	}
	return ""
}

type probeError struct {
	code       string
	message    string
	retryable  bool
	statusCode int
	requestID  string
	retryAfter time.Duration
}

func quotaRetryAfter(headers http.Header, now time.Time) time.Duration {
	value := strings.TrimSpace(headers.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, errSeconds := strconv.ParseInt(value, 10, 64); errSeconds == nil && seconds > 0 {
		const maxDelay = time.Duration(1<<63 - 1)
		if seconds > int64(maxDelay/time.Second) {
			return maxDelay
		}
		return time.Duration(seconds) * time.Second
	}
	if retryAt, errTime := http.ParseTime(value); errTime == nil && retryAt.After(now) {
		return retryAt.Sub(now)
	}
	return 0
}

func quotaHTTPProbeError(status int, requestID string) *probeError {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &probeError{code: "UPSTREAM_AUTH_REJECTED", message: "Upstream rejected the credential.", retryable: true, statusCode: status, requestID: requestID}
	case http.StatusPaymentRequired:
		return &probeError{code: "UPSTREAM_PAYMENT_REQUIRED", message: "Upstream requires payment or active billing.", retryable: false, statusCode: status, requestID: requestID}
	case http.StatusTooManyRequests:
		return &probeError{code: "UPSTREAM_RATE_LIMITED", message: "Upstream quota endpoint rate limited the probe.", retryable: true, statusCode: status, requestID: requestID}
	case http.StatusUpgradeRequired:
		return &probeError{code: "UPSTREAM_CLIENT_OUTDATED", message: "Upstream quota endpoint requires a newer client version.", retryable: false, statusCode: status, requestID: requestID}
	default:
		return &probeError{code: "UPSTREAM_UNAVAILABLE", message: "Upstream quota endpoint returned an unavailable response.", retryable: status >= 500, statusCode: status, requestID: requestID}
	}
}
