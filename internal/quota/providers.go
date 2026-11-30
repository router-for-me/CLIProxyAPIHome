package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MoeForge/moego/ojson"
	antigravityauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	log "github.com/sirupsen/logrus"
)

func (c *Collector) probeClaude(ctx context.Context, auth *coreauth.Auth) (probeResult, *probeError) {
	headers := http.Header{"Content-Type": []string{"application/json"}, "Anthropic-Beta": []string{"oauth-2025-04-20"}}
	body, _, errUsage := c.probeRequest(ctx, auth, http.MethodGet, c.options.ClaudeUsageURL, nil, headers)
	if errUsage != nil {
		return probeResult{}, errUsage
	}
	windows, errParse := parseClaudeUsageWindows(body, c.options.Now().UTC())
	if errParse != nil || len(windows) == 0 {
		return probeResult{}, &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Claude quota response did not contain usable windows.", retryable: true}
	}
	result := probeResult{windows: windows, replaceWindows: true}
	profileBody, _, errProfile := c.probeRequest(ctx, auth, http.MethodGet, c.options.ClaudeProfileURL, nil, headers)
	if errProfile != nil {
		result.partial = true
		result.collectionError = probeCollectionError(errProfile, c.options.Now().UTC())
	} else if !validClaudeProfile(profileBody) {
		profileError := &probeError{code: "PROFILE_RESPONSE_INVALID", message: "Claude profile response could not be parsed.", retryable: true}
		result.partial = true
		result.collectionError = probeCollectionError(profileError, c.options.Now().UTC())
	} else {
		result.plan = parseClaudeProfilePlan(profileBody)
		result.replacePlan = result.plan != nil
	}

	// Claude Code reads reset grants separately so the normal usage response still
	// includes spend data. This request only observes grants; it never consumes one.
	result.replaceResetCredits = true
	resetCredits, errReset := c.probeClaudeResetCredits(ctx, auth, headers)
	if errReset != nil {
		result.partial = true
		if result.collectionError == nil {
			result.collectionError = probeCollectionError(errReset, c.options.Now().UTC())
		}
	} else {
		result.resetCredits = resetCredits
	}
	return result, nil
}

var antigravityCodeAssistRequestBody = []byte(`{"metadata":{"ideType":"ANTIGRAVITY"},"mode":"FULL_ELIGIBILITY_CHECK"}`)

func (c *Collector) probeAntigravity(ctx context.Context, auth *coreauth.Auth) (probeResult, *probeError) {
	if c.shouldSkipAntigravityTOSProbe(auth) {
		return probeResult{}, &probeError{code: "TOS_VIOLATION_SKIPPED", message: "Antigravity quota probe skipped due to TOS_VIOLATION.", retryable: false}
	}
	projectID := quotaMetadataString(auth.Metadata, "project_id", "projectId", "project")
	// Match the CPA inference User-Agent; outdated clients receive responses without the Gemini quota group.
	configuredUserAgent := ""
	if auth.Attributes != nil {
		configuredUserAgent = strings.TrimSpace(auth.Attributes["user_agent"])
	}
	if configuredUserAgent == "" {
		configuredUserAgent = quotaMetadataString(auth.Metadata, "user_agent")
	}
	userAgent := antigravityauth.RequestUserAgent(configuredUserAgent)

	switch mode := c.antigravityAICodeEndpointMode(); mode {
	case "v1alpha":
		flags, loaded := c.lookupAntigravityAICodeFlags(ctx, auth)
		preprod := loaded && flags[antigravityAICodeFlagUsePreprodEndpoint]
		result, errV1Alpha, scopeMissing := c.probeAntigravityV1Alpha(ctx, auth, projectID, userAgent, mode, preprod, true)
		if !scopeMissing {
			return result, errV1Alpha
		}
	case "auto":
		flags, loaded := c.lookupAntigravityAICodeFlags(ctx, auth)
		jetski := loaded && flags[antigravityAICodeFlagUseJetskiEndpoint]
		preprod := loaded && flags[antigravityAICodeFlagUsePreprodEndpoint]
		darkLaunch := loaded && flags[antigravityAICodeFlagDarkLaunchQuotaStatus]
		fetchLicensesFlag := loaded && flags[antigravityAICodeFlagUseFetchLicenses]
		if jetski || preprod {
			result, errV1Alpha, scopeMissing := c.probeAntigravityV1Alpha(ctx, auth, projectID, userAgent, mode, preprod, fetchLicensesFlag)
			if !scopeMissing {
				return result, errV1Alpha
			}
		} else {
			result, errV1Internal := c.probeAntigravityV1Internal(ctx, auth, projectID, userAgent, fetchLicensesFlag)
			if darkLaunch && errV1Internal == nil && ctx.Err() == nil {
				c.launchAntigravityAICodeQuotaShadowEval(auth, userAgent, result)
			}
			return result, errV1Internal
		}
	}

	return c.probeAntigravityV1Internal(ctx, auth, projectID, userAgent, false)
}

func (c *Collector) probeAntigravityV1Internal(ctx context.Context, auth *coreauth.Auth, projectID, userAgent string, useAICodeLicenses bool) (probeResult, *probeError) {
	if projectID == "" {
		return probeResult{}, &probeError{code: "PROJECT_ID_UNAVAILABLE", message: "Credential project ID is unavailable.", retryable: false}
	}
	body, errMarshal := json.Marshal(map[string]string{"project": projectID})
	if errMarshal != nil {
		return probeResult{}, &probeError{code: "PROBE_REQUEST_INVALID", message: "Antigravity quota request could not be created.", retryable: false}
	}
	headers := http.Header{"Content-Type": []string{"application/json"}, "User-Agent": []string{userAgent}}
	probeCtx, cancelProbe := context.WithTimeout(ctx, c.options.ProbeTimeout)
	defer cancelProbe()
	var windows []cluster.QuotaWindow
	var lastError *probeError
	for _, targetURL := range c.options.AntigravityURLs {
		payload, statusCode, respHeaders, errRequest := c.probeRequestRaw(probeCtx, auth, http.MethodPost, targetURL, body, headers)
		if errRequest != nil {
			classified, stopEndpoints := classifyAntigravityV1InternalProbeFailure(statusCode, payload, respHeaders, errRequest)
			lastError = classified
			if stopEndpoints || probeCtx.Err() != nil {
				break
			}
			if deadline, ok := probeCtx.Deadline(); ok && !time.Now().Before(deadline) {
				break
			}
			continue
		}
		if rpcErr, hasRPC := parseAntigravityGoogleRPCError(payload); hasRPC {
			rpcFailure, stopEndpoints := classifyAntigravityV1InternalRPCFailure(rpcErr, respHeaders)
			lastError = rpcFailure
			if stopEndpoints || probeCtx.Err() != nil {
				break
			}
			if deadline, ok := probeCtx.Deadline(); ok && !time.Now().Before(deadline) {
				break
			}
			continue
		}
		parsedWindows, errParse := parseAntigravityWindows(payload, c.options.Now().UTC())
		if errParse == nil && antigravityQuotaGroupsComplete(parsedWindows) {
			windows = parsedWindows
			break
		}
		lastError = &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Antigravity quota response did not contain both usable weekly quota buckets.", retryable: true}
	}
	if len(windows) == 0 {
		if lastError == nil {
			lastError = &probeError{code: "PROVIDER_UNAVAILABLE", message: "Antigravity quota collector has no configured endpoint.", retryable: false}
		}
		return probeResult{}, lastError
	}

	result := probeResult{windows: windows, replaceWindows: true, replacePlan: true}
	if useAICodeLicenses {
		c.populateAntigravityAICodeLicensesPlan(ctx, auth, userAgent, &result)
	} else {
		c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, &result)
	}
	return result, nil
}

func (c *Collector) populateAntigravityCodeAssistPlan(ctx context.Context, auth *coreauth.Auth, userAgent string, result *probeResult) {
	if result == nil {
		return
	}
	codeAssistURL := strings.TrimSpace(c.options.AntigravityCodeAssistURL)
	if codeAssistURL == "" {
		return
	}
	headers := http.Header{"Content-Type": []string{"application/json"}, "User-Agent": []string{userAgent}}
	codeAssistPayload, codeAssistStatus, respHeaders, errCodeAssist := c.probeRequestRaw(ctx, auth, http.MethodPost, codeAssistURL, antigravityCodeAssistRequestBody, headers)
	if errCodeAssist != nil {
		classified, _ := classifyAntigravityV1InternalProbeFailure(codeAssistStatus, codeAssistPayload, respHeaders, errCodeAssist)
		result.partial = true
		result.collectionError = probeCollectionError(classified, c.options.Now().UTC())
		result.replacePlan = false
		return
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(codeAssistPayload); hasRPC {
		rpcFailure := antigravityRPCProbeError(rpcErr, respHeaders)
		result.partial = true
		result.collectionError = probeCollectionError(rpcFailure, c.options.Now().UTC())
		result.replacePlan = false
		return
	}
	plan, hasPaidTier, responseProject, errPlan := parseAntigravitySubscriptionPlanDetailed(codeAssistPayload)
	if errPlan != nil {
		planError := &probeError{code: "SUBSCRIPTION_RESPONSE_INVALID", message: "Antigravity subscription response could not be parsed.", retryable: true}
		result.partial = true
		result.collectionError = probeCollectionError(planError, c.options.Now().UTC())
		result.replacePlan = false
		return
	}
	// Hub 2.36.0 two-pass LoadCodeAssist: when pass 1 omits paidTier but returns
	// cloudaicompanionProject, run pass 2 with cloudaicompanionProject to resolve paidTier.
	// Propagate explicit 401/403 (and other pass-2 auth/RPC failures) without overwriting
	// an existing known paidTier with pass 1's free tier.
	if !hasPaidTier && responseProject != "" {
		pass2Doc := ojson.NewDocString("{}")
		_ = pass2Doc.Set("cloudaicompanionProject", responseProject)
		_ = pass2Doc.Set("metadata.ideType", "ANTIGRAVITY")
		_ = pass2Doc.Set("mode", "FULL_ELIGIBILITY_CHECK")
		pass2Payload, pass2Status, pass2Headers, errPass2 := c.probeRequestRaw(ctx, auth, http.MethodPost, codeAssistURL, pass2Doc.Bytes(), headers)
		if errPass2 != nil {
			classifiedPass2, _ := classifyAntigravityV1InternalProbeFailure(pass2Status, pass2Payload, pass2Headers, errPass2)
			result.partial = true
			result.collectionError = probeCollectionError(classifiedPass2, c.options.Now().UTC())
			result.plan = nil
			result.replacePlan = false
			return
		}
		if rpcPass2, hasPass2RPC := parseAntigravityGoogleRPCError(pass2Payload); hasPass2RPC {
			pass2Failure := antigravityRPCProbeError(rpcPass2, pass2Headers)
			result.partial = true
			result.collectionError = probeCollectionError(pass2Failure, c.options.Now().UTC())
			result.plan = nil
			result.replacePlan = false
			return
		}
		if plan2, hasPaidTier2, _, errPlan2 := parseAntigravitySubscriptionPlanDetailed(pass2Payload); errPlan2 == nil && (hasPaidTier2 || (plan == nil && plan2 != nil)) {
			plan = plan2
		}
	}
	result.plan = plan
	result.replacePlan = true
}

func (c *Collector) populateAntigravityAICodeLicensesPlan(ctx context.Context, auth *coreauth.Auth, userAgent string, result *probeResult) {
	if result == nil {
		return
	}
	downscopedToken, errToken, scopeMissing := c.ensureAntigravityAICodeAccessToken(ctx, auth)
	if scopeMissing {
		c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, result)
		return
	}
	if errToken != nil {
		result.partial = true
		result.collectionError = probeCollectionError(errToken, c.options.Now().UTC())
		result.replacePlan = false
		return
	}
	_, licensesURL := c.resolveAntigravityAICodeEndpoints(auth, false)
	if licensesURL == "" {
		c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, result)
		return
	}
	cacheKey := antigravityAICodeCacheKey(auth)
	headers := http.Header{
		"Accept":        []string{"application/json"},
		"Authorization": []string{"Bearer " + downscopedToken},
		"User-Agent":    []string{userAgent},
	}
	if bareQuotaProject := resolveAntigravityAICodeQuotaProject(auth); bareQuotaProject != "" &&
		!shouldOmitAntigravityUserProjectHeader(antigravityAuthMode(auth), licensesURL) {
		headers.Set("X-Goog-User-Project", bareQuotaProject)
	}
	licBody, licStatus, licHeaders, errLic := c.probeHTTPRequestRawHTTP11NoALPNNoRedirect(ctx, auth, http.MethodGet, licensesURL, nil, headers)
	if errLic != nil {
		action, classifiedErr, _ := classifyAntigravityV1AlphaProbeFailure(licStatus, licBody, licHeaders, errLic)
		switch action {
		case antigravityV1AlphaActionScopeCooldown:
			c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
			c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, result)
			return
		case antigravityV1AlphaActionCleanFallback:
			c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, result)
			return
		default:
			if shouldEvictAntigravityAICodeTokenOnHTTPFailure(licStatus, licBody) {
				c.evictAntigravityAICodeToken(cacheKey)
			}
			result.partial = true
			result.collectionError = probeCollectionError(classifiedErr, c.options.Now().UTC())
			result.replacePlan = false
			return
		}
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(licBody); hasRPC {
		action, classifiedErr, _ := classifyAntigravityV1AlphaRPCFailure(rpcErr, licHeaders)
		switch action {
		case antigravityV1AlphaActionScopeCooldown:
			c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
			c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, result)
			return
		case antigravityV1AlphaActionCleanFallback:
			c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, result)
			return
		default:
			if shouldEvictAntigravityAICodeTokenOnUnauthorized(http.StatusOK, rpcErr) {
				c.evictAntigravityAICodeToken(cacheKey)
			}
			result.partial = true
			result.collectionError = probeCollectionError(classifiedErr, c.options.Now().UTC())
			result.replacePlan = false
			return
		}
	}
	plan, errPlan := parseAntigravityAICodeLicensesPlan(licBody)
	if errPlan != nil {
		if errors.Is(errPlan, errAntigravityInvalidLicensesUserTier) {
			c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, result)
			return
		}
		planError := &probeError{code: "SUBSCRIPTION_RESPONSE_INVALID", message: "Antigravity v1alpha license response could not be parsed.", retryable: true}
		result.partial = true
		result.collectionError = probeCollectionError(planError, c.options.Now().UTC())
		result.replacePlan = false
		return
	}
	result.plan = plan
	result.replacePlan = true
}

func (c *Collector) probeKimi(ctx context.Context, auth *coreauth.Auth) ([]cluster.QuotaWindow, *probeError) {
	payload, _, errRequest := c.probeRequest(ctx, auth, http.MethodGet, c.options.KimiUsageURL, nil, nil)
	if errRequest != nil {
		return nil, errRequest
	}
	windows, errParse := parseKimiUsageWindows(payload, c.options.Now().UTC())
	if errParse != nil || len(windows) == 0 {
		return nil, &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Kimi quota response did not contain usable windows.", retryable: true}
	}
	return windows, nil
}

func (c *Collector) probeMeta(ctx context.Context, auth *coreauth.Auth) (probeResult, *probeError) {
	dcaToken := metaDCAToken(auth)
	if dcaToken == "" {
		return probeResult{}, &probeError{code: "DCA_TOKEN_UNAVAILABLE", message: "Credential DCA token is unavailable.", retryable: false}
	}
	headers := http.Header{
		"Accept":             []string{"application/json"},
		"Content-Type":       []string{"application/json"},
		"User-Agent":         []string{metaMuseUserAgent},
		metaAPIVersionHeader: []string{metaAPIVersionValue},
	}
	payload, _, errRequest := c.probeRequestWithToken(ctx, auth, dcaToken, http.MethodPost, c.options.MetaQuotaURL, []byte("{}"), headers)
	if errRequest != nil {
		return probeResult{}, errRequest
	}
	windows, plan, errParse := parseMetaQuota(payload, c.options.Now().UTC())
	if errParse != nil {
		return probeResult{}, &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Meta quota response could not be parsed.", retryable: true}
	}
	return probeResult{windows: windows, plan: plan, replaceWindows: true, replacePlan: true}, nil
}

func metaDCAToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	raw := quotaMetadataString(auth.Metadata, "dca_token", "dcaToken")
	if !strings.HasPrefix(raw, "dca:") || len(raw) <= len("dca:") {
		return ""
	}
	if strings.IndexFunc(raw, unicode.IsSpace) != -1 {
		return ""
	}
	return raw
}

func parseMetaQuota(body []byte, observedAt time.Time) ([]cluster.QuotaWindow, *cluster.QuotaPlan, error) {
	var decoded any
	if errDecode := json.Unmarshal(body, &decoded); errDecode != nil {
		return nil, nil, fmt.Errorf("decode meta quota response: %w", errDecode)
	}
	root, ok := decoded.(map[string]any)
	if !ok || root == nil {
		return nil, nil, fmt.Errorf("meta quota response is not a JSON object")
	}
	usage, _ := root["subs_usage"].(map[string]any)
	explicitPlan, _ := root["subs_tier_name"].(string)
	usagePlan := ""
	if usage != nil {
		usagePlan, _ = usage["tier"].(string)
	}
	var plan *cluster.QuotaPlan
	if planName := firstNonEmptyString(explicitPlan, usagePlan); planName != "" {
		plan = &cluster.QuotaPlan{Name: planName, Premium: false}
	}

	var windowRaw, weeklyRaw map[string]any
	if usage != nil {
		windowRaw, _ = usage["window"].(map[string]any)
		weeklyRaw, _ = usage["weekly"].(map[string]any)
	}

	limit := 100.0
	window := cluster.QuotaWindow{
		ID:         "meta-window",
		Label:      quotaStringPtr("Window"),
		Scope:      "account",
		Mode:       "rolling",
		Status:     "unknown",
		Unit:       "percentage",
		Limit:      &limit,
		PeriodUnit: "unknown",
		Source:     "active_probe",
		ObservedAt: observedAt,
		Priority:   0,
	}
	if mins, okMins := metaPositiveFloat(windowRaw["window_duration_mins"]); okMins {
		if mins == math.Trunc(mins) && int64(mins)%60 == 0 {
			window.PeriodUnit, window.PeriodValue, window.WindowSeconds = structuredPeriod(int64(mins)/60, "hour")
		} else if mins == math.Trunc(mins) {
			window.PeriodUnit, window.PeriodValue, window.WindowSeconds = structuredPeriod(int64(mins), "minute")
		} else {
			window.PeriodUnit = "minute"
			window.PeriodValue = quotaFloatPtr(mins)
		}
	}
	if usedPercent, okUsed := metaFiniteFloat(windowRaw["used_percent"]); okUsed {
		clamped := math.Max(0, math.Min(100, usedPercent))
		window.Used = &clamped
	}
	if resetsAt, okReset := metaPositiveFloat(windowRaw["resets_at"]); okReset {
		resetTime := time.Unix(int64(resetsAt), 0).UTC()
		window.ResetAt = &resetTime
	}
	normalizeWindowValues(&window)

	weeklyLimit := 100.0
	weekly := cluster.QuotaWindow{
		ID:            "meta-weekly",
		Label:         quotaStringPtr("Weekly limit"),
		Scope:         "account",
		Mode:          "rolling",
		Status:        "unknown",
		Unit:          "percentage",
		Limit:         &weeklyLimit,
		PeriodUnit:    "week",
		PeriodValue:   quotaFloatPtr(1),
		WindowSeconds: quotaInt64Ptr(7 * 24 * 60 * 60),
		Source:        "active_probe",
		ObservedAt:    observedAt,
		Priority:      1,
	}
	if usedPercent, okUsed := metaFiniteFloat(weeklyRaw["used_percent"]); okUsed {
		clamped := math.Max(0, math.Min(100, usedPercent))
		weekly.Used = &clamped
	}
	if resetsAt, okReset := metaPositiveFloat(weeklyRaw["resets_at"]); okReset {
		resetTime := time.Unix(int64(resetsAt), 0).UTC()
		weekly.ResetAt = &resetTime
	}
	normalizeWindowValues(&weekly)

	return []cluster.QuotaWindow{window, weekly}, plan, nil
}

func metaFiniteFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return 0, false
		}
		return typed, true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, false
		}
		parsed, errParse := strconv.ParseFloat(trimmed, 64)
		if errParse != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func metaPositiveFloat(value any) (float64, bool) {
	parsed, ok := metaFiniteFloat(value)
	return parsed, ok && parsed > 0
}

func probeCollectionError(failure *probeError, occurredAt time.Time) *cluster.QuotaCollectionError {
	if failure == nil {
		return nil
	}
	result := &cluster.QuotaCollectionError{Code: failure.code, Message: failure.message, Retryable: failure.retryable, OccurredAt: &occurredAt}
	if failure.statusCode > 0 {
		result.UpstreamStatusCode = &failure.statusCode
	}
	if failure.requestID != "" {
		result.RequestID = &failure.requestID
	}
	return result
}

type claudeUsagePayload struct {
	FiveHour          *claudeUsageWindow `json:"five_hour"`
	SevenDay          *claudeUsageWindow `json:"seven_day"`
	SevenDayOAuthApps *claudeUsageWindow `json:"seven_day_oauth_apps"`
	SevenDayOpus      *claudeUsageWindow `json:"seven_day_opus"`
	SevenDaySonnet    *claudeUsageWindow `json:"seven_day_sonnet"`
	SevenDayCowork    *claudeUsageWindow `json:"seven_day_cowork"`
	IguanaNecktie     *claudeUsageWindow `json:"iguana_necktie"`
	ExtraUsage        *claudeExtraUsage  `json:"extra_usage"`
}

type claudeUsageWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

type claudeExtraUsage struct {
	IsEnabled    bool     `json:"is_enabled"`
	MonthlyLimit *float64 `json:"monthly_limit"`
	UsedCredits  *float64 `json:"used_credits"`
	Utilization  *float64 `json:"utilization"`
}

func parseClaudeUsageWindows(body []byte, observedAt time.Time) ([]cluster.QuotaWindow, error) {
	var payload claudeUsagePayload
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil {
		return nil, fmt.Errorf("decode claude quota response: %w", errDecode)
	}
	windows := make([]cluster.QuotaWindow, 0, 8)
	windows = appendClaudeWindow(windows, "claude-five-hour", nil, "account", nil, payload.FiveHour, "hour", 5, 0, observedAt)
	windows = appendClaudeWindow(windows, "claude-seven-day", nil, "account", nil, payload.SevenDay, "week", 1, 1, observedAt)
	windows = appendClaudeWindow(windows, "claude-seven-day-oauth-apps", quotaStringPtr("OAuth Apps"), "account", nil, payload.SevenDayOAuthApps, "week", 1, 2, observedAt)
	windows = appendClaudeWindow(windows, "claude-seven-day-opus", quotaStringPtr("Opus"), "model", quotaStringPtr("opus"), payload.SevenDayOpus, "week", 1, 3, observedAt)
	windows = appendClaudeWindow(windows, "claude-seven-day-sonnet", quotaStringPtr("Sonnet"), "model", quotaStringPtr("sonnet"), payload.SevenDaySonnet, "week", 1, 4, observedAt)
	windows = appendClaudeWindow(windows, "claude-seven-day-cowork", quotaStringPtr("Cowork"), "account", nil, payload.SevenDayCowork, "week", 1, 5, observedAt)
	windows = appendClaudeWindow(windows, "claude-iguana-necktie", quotaStringPtr("Iguana Necktie"), "account", nil, payload.IguanaNecktie, "unknown", 0, 6, observedAt)
	if extra, ok := claudeExtraUsageWindow(payload.ExtraUsage, observedAt); ok {
		windows = append(windows, extra)
	}
	return windows, nil
}

func appendClaudeWindow(windows []cluster.QuotaWindow, id string, label *string, scope string, scopeID *string, input *claudeUsageWindow, periodUnit string, periodValue float64, priority int, observedAt time.Time) []cluster.QuotaWindow {
	if input == nil || input.Utilization == nil || math.IsNaN(*input.Utilization) || math.IsInf(*input.Utilization, 0) || *input.Utilization < 0 {
		return windows
	}
	usedRatio := normalizedProviderRatio(*input.Utilization)
	remainingRatio := 1 - usedRatio
	used, remaining, limit := usedRatio*100, remainingRatio*100, float64(100)
	window := cluster.QuotaWindow{ID: id, Label: label, Scope: scope, ScopeID: scopeID, Mode: "rolling", Status: quotaProbeStatus(remainingRatio), Unit: "percentage", Used: &used, Remaining: &remaining, Limit: &limit, UsedRatio: &usedRatio, RemainingRatio: &remainingRatio, PeriodUnit: periodUnit, Source: "active_probe", ObservedAt: observedAt, Priority: priority}
	if periodUnit != "unknown" {
		window.PeriodValue = quotaFloatPtr(periodValue)
		window.WindowSeconds = periodSeconds(periodUnit, periodValue)
	}
	window.ResetAt = parseProviderTime(input.ResetsAt)
	return append(windows, window)
}

func claudeExtraUsageWindow(input *claudeExtraUsage, observedAt time.Time) (cluster.QuotaWindow, bool) {
	if input == nil || (!input.IsEnabled && input.MonthlyLimit == nil && input.UsedCredits == nil && input.Utilization == nil) {
		return cluster.QuotaWindow{}, false
	}
	window := cluster.QuotaWindow{ID: "claude-extra-usage", Label: quotaStringPtr("Extra Usage"), Scope: "account", Mode: "fixed", Status: "unknown", Unit: "credits", PeriodUnit: "month", PeriodValue: quotaFloatPtr(1), Source: "active_probe", ObservedAt: observedAt, Priority: 20}
	window.Used = nonNegativeFloat(input.UsedCredits)
	window.Limit = nonNegativeFloat(input.MonthlyLimit)
	if window.Limit != nil && *window.Limit > 0 {
		remaining := math.Max(0, *window.Limit-quotaFloatValue(window.Used))
		window.Remaining = &remaining
		usedRatio := math.Max(0, math.Min(1, quotaFloatValue(window.Used)/(*window.Limit)))
		remainingRatio := 1 - usedRatio
		window.UsedRatio, window.RemainingRatio = &usedRatio, &remainingRatio
		window.Status = quotaProbeStatus(remainingRatio)
	} else if input.Utilization != nil {
		usedRatio := normalizedProviderRatio(*input.Utilization)
		remainingRatio := 1 - usedRatio
		window.UsedRatio, window.RemainingRatio = &usedRatio, &remainingRatio
		window.Status = quotaProbeStatus(remainingRatio)
	}
	return window, true
}

func validClaudeProfile(body []byte) bool {
	var payload struct {
		Account      map[string]any `json:"account"`
		Organization map[string]any `json:"organization"`
	}
	return json.Unmarshal(body, &payload) == nil && (payload.Account != nil || payload.Organization != nil)
}

func claudeProfileBool(value any) (bool, bool) {
	switch typed := value.(type) {
	case bool:
		return typed, true
	case float64:
		return typed != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "true", "1", "yes", "y", "on":
			return true, true
		case "false", "0", "no", "n", "off":
			return false, true
		}
	}
	return false, false
}

func parseClaudeProfilePlan(body []byte) *cluster.QuotaPlan {
	var payload struct {
		Account      map[string]any `json:"account"`
		Organization map[string]any `json:"organization"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return nil
	}

	rateLimitTier := strings.ToLower(quotaMetadataString(payload.Organization, "rate_limit_tier", "rateLimitTier"))
	if strings.Contains(rateLimitTier, "max_20x") {
		return &cluster.QuotaPlan{Name: "Max 20x", Premium: true}
	}
	if strings.Contains(rateLimitTier, "max_5x") {
		return &cluster.QuotaPlan{Name: "Max 5x", Premium: true}
	}

	orgType := strings.ToLower(quotaMetadataString(payload.Organization, "organization_type", "organizationType"))
	subStatus := strings.ToLower(quotaMetadataString(payload.Organization, "subscription_status", "subscriptionStatus"))
	if subStatus == "" || subStatus == "active" {
		switch orgType {
		case "claude_team", "team":
			return &cluster.QuotaPlan{Name: "Team"}
		case "claude_enterprise", "enterprise":
			return &cluster.QuotaPlan{Name: "Enterprise", Premium: true}
		case "claude_max", "max":
			return &cluster.QuotaPlan{Name: "Max", Premium: true}
		case "claude_pro", "pro":
			return &cluster.QuotaPlan{Name: "Pro", Premium: true}
		}
	}

	hasMax, maxSet := claudeProfileBool(payload.Account["has_claude_max"])
	if maxSet && hasMax {
		return &cluster.QuotaPlan{Name: "Max", Premium: true}
	}
	hasPro, proSet := claudeProfileBool(payload.Account["has_claude_pro"])
	if proSet && hasPro {
		return &cluster.QuotaPlan{Name: "Pro", Premium: true}
	}
	if maxSet && proSet && !hasMax && !hasPro {
		return &cluster.QuotaPlan{Name: "Free"}
	}
	return nil
}

type antigravityPayload struct {
	Groups []json.RawMessage `json:"groups"`
}

type antigravityQuotaGroup struct {
	DisplayName string            `json:"displayName"`
	Buckets     []json.RawMessage `json:"buckets"`
}

type antigravityQuotaBucket struct {
	BucketID          string            `json:"bucketId"`
	Disabled          bool              `json:"disabled"`
	RemainingFraction flexQuotaFraction `json:"remainingFraction"`
	ResetTime         string            `json:"resetTime"`
}

type antigravityBucketSpec struct {
	scopeID       string
	periodUnit    string
	periodValue   float64
	windowSeconds int64
	priority      int
}

func antigravityQuotaBucketSpec(bucketID string) (antigravityBucketSpec, bool) {
	switch strings.TrimSpace(bucketID) {
	case "gemini-5h":
		return antigravityBucketSpec{scopeID: "gemini", periodUnit: "hour", periodValue: 5, windowSeconds: 5 * 60 * 60, priority: 0}, true
	case "3p-5h":
		return antigravityBucketSpec{scopeID: "third-party", periodUnit: "hour", periodValue: 5, windowSeconds: 5 * 60 * 60, priority: 1}, true
	case "gemini-weekly":
		return antigravityBucketSpec{scopeID: "gemini", periodUnit: "week", periodValue: 1, windowSeconds: 7 * 24 * 60 * 60, priority: 2}, true
	case "3p-weekly":
		return antigravityBucketSpec{scopeID: "third-party", periodUnit: "week", periodValue: 1, windowSeconds: 7 * 24 * 60 * 60, priority: 3}, true
	default:
		return antigravityBucketSpec{}, false
	}
}

type antigravitySubscriptionTier struct {
	id   string
	name string
}

func normalizeAntigravitySubscriptionTier(value any) *antigravitySubscriptionTier {
	raw, ok := value.(map[string]any)
	if !ok || raw == nil {
		return nil
	}
	tier := &antigravitySubscriptionTier{
		id:   quotaMetadataString(raw, "id"),
		name: quotaMetadataString(raw, "name"),
	}
	if tier.id == "" && tier.name == "" {
		return nil
	}
	return tier
}

func parseAntigravitySubscriptionPlan(body []byte) (*cluster.QuotaPlan, error) {
	plan, _, _, errPlan := parseAntigravitySubscriptionPlanDetailed(body)
	return plan, errPlan
}

func extractAntigravityCloudAICompanionProject(root map[string]any) string {
	for _, key := range []string{"cloudaicompanionProject", "cloudaicompanion_project"} {
		val, exists := root[key]
		if !exists || val == nil {
			continue
		}
		switch typed := val.(type) {
		case string:
			if trimmed := strings.TrimSpace(typed); trimmed != "" {
				return trimmed
			}
		case map[string]any:
			if id := quotaMetadataString(typed, "id"); id != "" {
				return id
			}
		}
	}
	return ""
}

func parseAntigravitySubscriptionPlanDetailed(body []byte) (*cluster.QuotaPlan, bool, string, error) {
	var decoded any
	if errDecode := json.Unmarshal(body, &decoded); errDecode != nil {
		return nil, false, "", fmt.Errorf("decode antigravity subscription response: %w", errDecode)
	}
	root, ok := decoded.(map[string]any)
	if !ok || root == nil {
		return nil, false, "", fmt.Errorf("antigravity subscription response is not a JSON object")
	}
	if _, hasModels := root["models"]; !hasModels {
		if nested, okNested := root["body"].(map[string]any); okNested && nested != nil {
			root = nested
		} else if nestedText, okText := root["body"].(string); okText && strings.TrimSpace(nestedText) != "" {
			var nestedParsed map[string]any
			if json.Unmarshal([]byte(nestedText), &nestedParsed) == nil && nestedParsed != nil {
				root = nestedParsed
			}
		}
	}
	if root["error"] != nil {
		return nil, false, "", fmt.Errorf("antigravity subscription response contains an error")
	}
	if nestedResp, okResp := root["response"].(map[string]any); okResp && nestedResp != nil && nestedResp["error"] != nil {
		return nil, false, "", fmt.Errorf("antigravity subscription response contains a nested error")
	}
	responseProject := extractAntigravityCloudAICompanionProject(root)
	currentTier := normalizeAntigravitySubscriptionTier(root["currentTier"])
	if currentTier == nil {
		currentTier = normalizeAntigravitySubscriptionTier(root["current_tier"])
	}
	paidTier := normalizeAntigravitySubscriptionTier(root["paidTier"])
	if paidTier == nil {
		paidTier = normalizeAntigravitySubscriptionTier(root["paid_tier"])
	}
	hasPaidTier := paidTier != nil && paidTier.id != ""
	effectiveTier := currentTier
	if hasPaidTier {
		effectiveTier = paidTier
	}
	if effectiveTier == nil {
		return nil, hasPaidTier, responseProject, nil
	}
	return antigravityQuotaPlanFromTier(effectiveTier.id, effectiveTier.name), hasPaidTier, responseProject, nil
}

func antigravityQuotaPlanFromTier(tierID, tierDisplayName string) *cluster.QuotaPlan {
	switch strings.ToLower(strings.TrimSpace(tierID)) {
	case "g1-ultra-tier":
		return &cluster.QuotaPlan{Name: "Ultra", Premium: true}
	case "g1-ultra-lite-tier":
		return &cluster.QuotaPlan{Name: "Ultra Lite", Premium: true}
	case "g1-pro-tier":
		return &cluster.QuotaPlan{Name: "Pro", Premium: false}
	case "free-tier":
		return &cluster.QuotaPlan{Name: "Free", Premium: false}
	default:
		name := firstNonEmptyString(tierDisplayName, tierID)
		if name == "" {
			return nil
		}
		return &cluster.QuotaPlan{Name: name, Premium: false}
	}
}

func (c *Collector) antigravityAICodeEndpointMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("USE_AICODE"))) {
	case "1", "t", "true", "yes", "on":
		return "v1alpha"
	case "0", "f", "false", "no", "off":
		return "v1internal"
	}
	raw := c.options.AntigravityAICodeEndpointMode
	if c.options.AntigravityAICodeEndpointModeProvider != nil {
		raw = c.options.AntigravityAICodeEndpointModeProvider()
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto", "v1alpha":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "v1internal"
	}
}

func (c *Collector) lookupAntigravityAICodeFlags(ctx context.Context, auth *coreauth.Auth) (map[string]bool, bool) {
	if c == nil || c.antigravityAICodeFlagsProvider == nil {
		return nil, false
	}
	return c.antigravityAICodeFlagsProvider(ctx, auth)
}

// normalizeAntigravityQuotaProjectID extracts the bare Google Cloud project ID from raw,
// rejecting any control characters before trimming outer ASCII spaces, stripping at most
// one leading "projects/" prefix without re-trimming, and rejecting empty values,
// embedded "/" path separators, whitespace, and control characters so normalization is idempotent.
func normalizeAntigravityQuotaProjectID(raw string) string {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return ""
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return ""
	}
	if len(trimmed) >= len("projects/") && strings.EqualFold(trimmed[:len("projects/")], "projects/") {
		trimmed = trimmed[len("projects/"):]
	}
	if trimmed == "" {
		return ""
	}
	for _, r := range trimmed {
		if r == '/' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return ""
		}
	}
	return trimmed
}

func resolveAntigravityAICodeQuotaProject(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if qp := normalizeAntigravityQuotaProjectID(auth.Attributes["quota_project"]); qp != "" {
			return qp
		}
	}
	if auth.Metadata != nil {
		// Match Home model probe and CPA precedence 1:1:
		// Attributes["quota_project"] -> Metadata["quota_project"] ->
		// Metadata["project_id"] -> Metadata["quotaProject"] ->
		// Metadata["projectId"] -> Metadata["project"].
		for _, key := range []string{"quota_project", "project_id", "quotaProject", "projectId", "project"} {
			if raw, ok := auth.Metadata[key].(string); ok {
				if qp := normalizeAntigravityQuotaProjectID(raw); qp != "" {
					return qp
				}
			}
		}
	}
	return ""
}

func isValidAntigravityAICodeHost(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	if _, errIP := netip.ParseAddr(host); errIP == nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			isLower := ch >= 'a' && ch <= 'z'
			isDigit := ch >= '0' && ch <= '9'
			if !isLower && !isDigit && ch != '-' {
				return false
			}
		}
	}
	switch host {
	case "aicode.googleapis.com",
		"businessaicode.googleapis.com",
		"preprod-aicode.sandbox.googleapis.com":
		return true
	}
	return strings.HasSuffix(host, "-aicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".aicode.googleapis.com") ||
		strings.HasSuffix(host, "-businessaicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".businessaicode.googleapis.com")
}

// validateAntigravityCustomAICodeBaseURL validates and reconstructs a credential-supplied
// AICode base URL, strictly requiring HTTPS on a trusted Google AICode host without
// userinfo, path, query, fragment, or non-443 port.
func validateAntigravityCustomAICodeBaseURL(rawURL string) (string, bool) {
	if strings.IndexFunc(rawURL, unicode.IsControl) >= 0 {
		return "", false
	}
	trimmed := strings.Trim(rawURL, " ")
	if trimmed == "" || strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 || strings.ContainsAny(trimmed, "?#") {
		return "", false
	}
	trimmed = strings.TrimRight(trimmed, "/")
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return "", false
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", false
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return "", false
	}
	if parsed.Path != "" || parsed.RawPath != "" || parsed.Opaque != "" {
		return "", false
	}
	if parsed.Host == "" {
		return "", false
	}
	if strings.Contains(parsed.Host, ":") {
		splitHost, port, errSplit := net.SplitHostPort(parsed.Host)
		if errSplit != nil || splitHost == "" || port != "443" {
			return "", false
		}
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if !isValidAntigravityAICodeHost(host) {
		return "", false
	}
	return "https://" + host, true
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

func antigravityCustomAICodeBaseURL(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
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
	for _, candidate := range candidates {
		if normalized, okValid := validateAntigravityCustomAICodeBaseURL(candidate); okValid {
			return normalized
		}
	}
	return ""
}

func antigravityAuthMode(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return antigravityauth.ResolveAuthMode(auth.Attributes, auth.Metadata)
}

// shouldOmitAntigravityUserProjectHeader delegates to the shared Hub 2.36.0 rule in internal/auth/antigravity.
func shouldOmitAntigravityUserProjectHeader(authMode, targetURL string) bool {
	return antigravityauth.ShouldOmitUserProjectHeader(authMode, targetURL)
}

func isBusinessAICodeURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return false
	}
	return strings.Contains(antigravityauth.NormalizeHost(parsed.Hostname()), "businessaicode")
}

func antigravityAICodeQuotaStatusRequestURL(rawURL, bareQuotaProject string) string {
	if bareQuotaProject == "" || !isBusinessAICodeURL(rawURL) {
		return rawURL
	}
	parsed, errParse := url.Parse(rawURL)
	if errParse != nil || parsed == nil {
		return rawURL
	}
	query := parsed.Query()
	query.Set("parent", "projects/"+bareQuotaProject)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func (c *Collector) resolveAntigravityAICodeEndpoints(auth *coreauth.Auth, usePreprod bool) (string, string) {
	envBase := strings.TrimRight(strings.TrimSpace(os.Getenv("AICODE_ENDPOINT_URL")), "/")
	customAuthBase := antigravityCustomAICodeBaseURL(auth)
	hasExplicitBase := c.aicodeQuotaStatusURLExplicit || c.aicodeLicensesURLExplicit || envBase != "" || customAuthBase != ""

	defaultBase := antigravityAICodeBaseURL
	switch {
	case envBase != "":
		defaultBase = envBase
	case customAuthBase != "":
		defaultBase = customAuthBase
	case usePreprod && !hasExplicitBase:
		defaultBase = antigravityAICodePreprodBaseURL
	}

	quotaStatusURL := defaultBase + antigravityAICodeQuotaStatusPath
	if c.aicodeQuotaStatusURLExplicit {
		quotaStatusURL = strings.TrimSpace(c.options.AntigravityAICodeQuotaStatusURL)
	}
	licensesURL := defaultBase + antigravityAICodeLicensesPath
	if c.aicodeLicensesURLExplicit {
		licensesURL = strings.TrimSpace(c.options.AntigravityAICodeLicensesURL)
	}
	return quotaStatusURL, licensesURL
}

func (c *Collector) antigravityAICodeCooldownRegistry() *antigravityauth.AICodeCooldownRegistry {
	if c != nil && c.aicodeCooldown != nil {
		return c.aicodeCooldown
	}
	return antigravityauth.DefaultAICodeCooldown()
}

func antigravityAICodeCacheKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return antigravityauth.AICodeGrantKey(
		auth.ID,
		quotaMetadataString(auth.Metadata, "refresh_token", "refreshToken"),
		quotaAccessToken(auth),
	)
}

func (c *Collector) isAntigravityAICodeInScopeCooldown(cacheKey string, now time.Time) bool {
	if cacheKey == "" {
		return false
	}
	if c.antigravityAICodeCooldownRegistry().IsActive(cacheKey, now) {
		c.aicodeMu.Lock()
		delete(c.aicodeTokenCache, cacheKey)
		c.aicodeMu.Unlock()
		return true
	}
	c.aicodeMu.Lock()
	defer c.aicodeMu.Unlock()
	until, ok := c.aicodeScopeCooldown[cacheKey]
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	delete(c.aicodeScopeCooldown, cacheKey)
	return false
}

func (c *Collector) markAntigravityAICodeScopeMissing(cacheKey string, now time.Time) {
	if cacheKey == "" {
		return
	}
	c.antigravityAICodeCooldownRegistry().MarkScopeMissing(cacheKey, now)
	c.aicodeMu.Lock()
	defer c.aicodeMu.Unlock()
	delete(c.aicodeTokenCache, cacheKey)
	if _, exists := c.aicodeScopeCooldown[cacheKey]; !exists && len(c.aicodeScopeCooldown) >= antigravityAICodeCacheCapacity {
		for key, until := range c.aicodeScopeCooldown {
			if !now.Before(until) {
				delete(c.aicodeScopeCooldown, key)
			}
		}
		if len(c.aicodeScopeCooldown) >= antigravityAICodeCacheCapacity {
			var evictKey string
			var evictUntil time.Time
			for key, until := range c.aicodeScopeCooldown {
				if evictKey == "" || until.Before(evictUntil) || (until.Equal(evictUntil) && key < evictKey) {
					evictKey = key
					evictUntil = until
				}
			}
			if evictKey != "" {
				delete(c.aicodeScopeCooldown, evictKey)
			}
		}
	}
	c.aicodeScopeCooldown[cacheKey] = now.Add(antigravityAICodeScopeCooldownPeriod)
}

func (c *Collector) cachedAntigravityAICodeToken(cacheKey string, now time.Time) (string, bool) {
	if cacheKey == "" {
		return "", false
	}
	if c.isAntigravityAICodeInScopeCooldown(cacheKey, now) {
		return "", false
	}
	currentGen := c.antigravityAICodeCooldownRegistry().Generation(cacheKey)
	c.aicodeMu.Lock()
	defer c.aicodeMu.Unlock()
	entry, ok := c.aicodeTokenCache[cacheKey]
	if !ok || entry.accessToken == "" {
		return "", false
	}
	if entry.cooldownGen != currentGen {
		delete(c.aicodeTokenCache, cacheKey)
		return "", false
	}
	if entry.expiresAt.After(now.Add(antigravityAICodeTokenSafetyWindow)) {
		return entry.accessToken, true
	}
	delete(c.aicodeTokenCache, cacheKey)
	return "", false
}

func (c *Collector) evictAntigravityAICodeToken(cacheKey string) {
	if c == nil || cacheKey == "" {
		return
	}
	c.aicodeMu.Lock()
	delete(c.aicodeTokenCache, cacheKey)
	c.aicodeMu.Unlock()
}

func (c *Collector) storeAntigravityAICodeToken(cacheKey, token string, expiresAt, now time.Time) {
	if cacheKey == "" || token == "" {
		return
	}
	c.storeAntigravityAICodeTokenWithGeneration(cacheKey, token, expiresAt, now, c.antigravityAICodeCooldownRegistry().Generation(cacheKey))
}

func (c *Collector) storeAntigravityAICodeTokenWithGeneration(cacheKey, token string, expiresAt, now time.Time, cooldownGen uint64) {
	if cacheKey == "" || token == "" {
		return
	}
	c.aicodeMu.Lock()
	defer c.aicodeMu.Unlock()
	if _, exists := c.aicodeTokenCache[cacheKey]; !exists && len(c.aicodeTokenCache) >= antigravityAICodeCacheCapacity {
		for key, entry := range c.aicodeTokenCache {
			if !entry.expiresAt.After(now) {
				delete(c.aicodeTokenCache, key)
			}
		}
		if len(c.aicodeTokenCache) >= antigravityAICodeCacheCapacity {
			var evictKey string
			var evictExpiresAt time.Time
			for key, entry := range c.aicodeTokenCache {
				if evictKey == "" || entry.expiresAt.Before(evictExpiresAt) || (entry.expiresAt.Equal(evictExpiresAt) && key < evictKey) {
					evictKey = key
					evictExpiresAt = entry.expiresAt
				}
			}
			if evictKey != "" {
				delete(c.aicodeTokenCache, evictKey)
			}
		}
	}
	c.aicodeTokenCache[cacheKey] = antigravityAICodeTokenEntry{
		accessToken: token,
		expiresAt:   expiresAt,
		cooldownGen: cooldownGen,
	}
}

type antigravityGoogleInBandRPCError struct {
	code                   int
	status                 string
	rawStatusField         string
	hasExplicitStatusField bool
	message                string
	hasErrorInfo           bool
	errorInfoReasons       []string
	strictDenialReason     string
	hasScopeInsufficient   bool
	hasLocationNotElig     bool
	detectedLocation       string
	hasFreeTierInelig      bool
	hasPrepaidExhausted    bool
	hasAIPolicyRequired    bool
	aiPolicyPAID           string
	isScopeInsufficient    bool
}

// parseAntigravityExactJSONInt64 parses an exact int64 value from a JSON number or a string
// strictly matching RFC 8259 JSON number grammar (including exact decimal and scientific
// notation such as 1.5e2/"1.5e2" and 100.0/"100.0", with no surrounding whitespace,
// leading plus sign, or leading zeros). Fractional values and values outside
// [math.MinInt64, math.MaxInt64] return (0, false).
func parseAntigravityExactJSONInt64(res ojson.Result) (int64, bool) {
	if !res.Exists() || res.Type == ojson.Null {
		return 0, false
	}
	var raw string
	switch res.Type {
	case ojson.Number:
		raw = strings.TrimSpace(res.Raw)
	case ojson.String:
		raw = res.Str
	default:
		return 0, false
	}
	if !isAntigravityStrictJSONNumber(raw) {
		return 0, false
	}
	if n, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil {
		return n, true
	}
	return parseAntigravityExactDecimalInt64(raw)
}

// isAntigravityStrictJSONNumber validates s against RFC 8259 JSON number grammar:
// -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
func isAntigravityStrictJSONNumber(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i == n {
			return false
		}
	}
	if s[i] == '0' {
		i++
	} else if s[i] >= '1' && s[i] <= '9' {
		i++
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < n && s[i] == '.' {
		i++
		if i == n || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i == n || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	return i == n
}

func parseAntigravityExactDecimalInt64(raw string) (int64, bool) {
	if !strings.ContainsAny(raw, ".eE") {
		return 0, false
	}
	s := raw
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		return 0, false
	}
	if s == "" {
		return 0, false
	}

	mantissa := s
	var exp int64
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		expPart := s[idx+1:]
		if expPart == "" {
			return 0, false
		}
		parsedExp, errExp := strconv.ParseInt(expPart, 10, 64)
		if errExp != nil {
			return 0, false
		}
		exp = parsedExp
	}

	intPart := mantissa
	fracPart := ""
	if dot := strings.IndexByte(mantissa, '.'); dot >= 0 {
		if strings.IndexByte(mantissa[dot+1:], '.') >= 0 {
			return 0, false
		}
		intPart = mantissa[:dot]
		fracPart = mantissa[dot+1:]
		if intPart == "" || fracPart == "" {
			return 0, false
		}
	}
	if intPart == "" {
		return 0, false
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, false
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, false
		}
	}

	digits := strings.TrimLeft(intPart+fracPart, "0")
	if digits == "" {
		return 0, true
	}

	fracLen := int64(len(fracPart))
	if exp < math.MinInt64+fracLen {
		return 0, false
	}
	shift := exp - fracLen
	if shift < 0 {
		if shift < -int64(len(digits)) {
			return 0, false
		}
		cut := len(digits) + int(shift)
		for i := cut; i < len(digits); i++ {
			if digits[i] != '0' {
				return 0, false
			}
		}
		digits = digits[:cut]
		if digits == "" {
			return 0, true
		}
	} else if shift > 0 {
		if shift > 19 || int64(len(digits))+shift > 19 {
			return 0, false
		}
		digits += strings.Repeat("0", int(shift))
	}

	if neg {
		digits = "-" + digits
	}
	n, errParse := strconv.ParseInt(digits, 10, 64)
	if errParse != nil {
		return 0, false
	}
	return n, true
}

// parseAntigravityGoogleRPCError inspects an HTTP response payload for either an object
// ({"error":{...}} / {"response":{"error":{...}}}) or array-wrapped ([{"error":{...}}])
// Google RPC error envelope.
func parseAntigravityGoogleRPCError(body []byte) (antigravityGoogleInBandRPCError, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return antigravityGoogleInBandRPCError{}, false
	}
	top := ojson.ParseBytes(trimmed)
	var errNode ojson.Result
	switch {
	case top.IsObject():
		errNode = top.Get("error")
		if !errNode.Exists() || errNode.Type == ojson.Null {
			errNode = top.Get("response.error")
		}
	case top.IsArray():
		for _, elem := range top.Array() {
			if !elem.IsObject() {
				continue
			}
			candidate := elem.Get("error")
			if !candidate.Exists() || candidate.Type == ojson.Null {
				candidate = elem.Get("response.error")
			}
			if candidate.Exists() && candidate.Type != ojson.Null {
				errNode = candidate
				break
			}
		}
	default:
		return antigravityGoogleInBandRPCError{}, false
	}
	if !errNode.Exists() || errNode.Type == ojson.Null {
		return antigravityGoogleInBandRPCError{}, false
	}
	if errNode.Type == ojson.String {
		errStr := strings.TrimSpace(errNode.Str)
		if errStr == "" {
			return antigravityGoogleInBandRPCError{}, false
		}
		if strings.EqualFold(errStr, "invalid_scope") {
			return antigravityGoogleInBandRPCError{
				code:                http.StatusBadRequest,
				status:              "INVALID_SCOPE",
				message:             errStr,
				isScopeInsufficient: true,
			}, true
		}
		return antigravityGoogleInBandRPCError{
			status:              errStr,
			message:             errStr,
			isScopeInsufficient: strings.Contains(strings.ToUpper(errStr), "ACCESS_TOKEN_SCOPE_INSUFFICIENT"),
		}, true
	}
	if !errNode.IsObject() {
		return antigravityGoogleInBandRPCError{}, false
	}

	var out antigravityGoogleInBandRPCError
	if parsedCode, okCode := parseAntigravityExactJSONInt64(errNode.Get("code")); okCode && parsedCode >= 0 && parsedCode <= math.MaxInt {
		out.code = int(parsedCode)
	}
	if statusNode := errNode.Get("status"); statusNode.Exists() && statusNode.Type == ojson.String {
		out.rawStatusField = strings.Clone(statusNode.Str)
		out.status = strings.TrimSpace(statusNode.Str)
		if out.status != "" {
			out.hasExplicitStatusField = true
		}
	}
	out.message = strings.TrimSpace(errNode.Get("message").String())
	details := errNode.Get("details")
	hasDetails := details.Exists() && details.IsArray() && len(details.Array()) > 0
	if out.code == 0 && out.status == "" && out.message == "" && !hasDetails {
		return antigravityGoogleInBandRPCError{}, false
	}
	if hasDetails {
		for _, detail := range details.Array() {
			if !detail.IsObject() {
				continue
			}
			typeURL := strings.TrimSpace(detail.Get("@type").String())
			isErrorInfo := typeURL == "type.googleapis.com/google.rpc.ErrorInfo"
			if isErrorInfo {
				out.hasErrorInfo = true
			}
			// Only inspect structured google.rpc.ErrorInfo reasons so non-ErrorInfo details
			// (such as google.rpc.DebugInfo / google.rpc.Help) and typeless detail objects
			// cannot spoof hasErrorInfo or trigger wrong classification.
			if !isErrorInfo {
				continue
			}
			reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").String()))
			if reason != "" {
				out.errorInfoReasons = append(out.errorInfoReasons, strings.Clone(reason))
			}
			switch reason {
			case "ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER":
				out.hasFreeTierInelig = true
				if out.strictDenialReason == "" || out.strictDenialReason == "ACCESS_TOKEN_EXPIRED" {
					out.strictDenialReason = reason
				}
			case "PREPAID_BALANCE_EXHAUSTED":
				out.hasPrepaidExhausted = true
				if out.strictDenialReason == "" || out.strictDenialReason == "ACCESS_TOKEN_EXPIRED" {
					out.strictDenialReason = reason
				}
			case "AI_POLICY_REQUIRED":
				out.hasAIPolicyRequired = true
				if out.strictDenialReason == "" || out.strictDenialReason == "ACCESS_TOKEN_EXPIRED" {
					out.strictDenialReason = reason
				}
				if out.aiPolicyPAID == "" {
					out.aiPolicyPAID = strings.TrimSpace(firstOJSONString(detail.Get("metadata"), "pa_id", "paId"))
				}
			case "ACCESS_TOKEN_SCOPE_INSUFFICIENT", "INVALID_SCOPE":
				out.hasScopeInsufficient = true
			case "LOCATION_NOT_ELIGIBLE":
				out.hasLocationNotElig = true
				if out.detectedLocation == "" {
					out.detectedLocation = strings.TrimSpace(firstOJSONString(detail.Get("metadata"), "detected_location", "detectedLocation"))
				}
			default:
				if isStrictAntigravityAICodeDenialReason(reason) &&
					(out.strictDenialReason == "" || out.strictDenialReason == "ACCESS_TOKEN_EXPIRED") {
					out.strictDenialReason = reason
				}
			}
		}
	}
	// Priority 1 strict denials always beat Priority 2 scope signals and Priority 3 clean fallback.
	// When structured ErrorInfo details are present without a scope-insufficient reason, do not
	// fall back to matching error.message/status text for ACCESS_TOKEN_SCOPE_INSUFFICIENT.
	if out.strictDenialReason == "" {
		if out.hasScopeInsufficient ||
			(!out.hasErrorInfo &&
				(strings.Contains(strings.ToUpper(out.message), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") ||
					strings.Contains(strings.ToUpper(out.status), "ACCESS_TOKEN_SCOPE_INSUFFICIENT"))) {
			out.isScopeInsufficient = true
		}
	}
	return out, true
}

func isStrictAntigravityAICodeDenialReason(reason string) bool {
	return antigravityauth.IsStrictAICodeDenialReason(reason)
}

// shouldEvictAntigravityAICodeTokenOnUnauthorized reports whether an AICode probe
// failure should evict the cached downscoped token. It returns true only when the
// effective status is HTTP 401 and no non-ACCESS_TOKEN_EXPIRED strict denial reason
// (or HTTP 402) is present, matching CLIProxyAPI and home model probe behavior.
func shouldEvictAntigravityAICodeTokenOnUnauthorized(statusCode int, rpcErr antigravityGoogleInBandRPCError) bool {
	if statusCode == http.StatusPaymentRequired || rpcErr.code == http.StatusPaymentRequired {
		return false
	}
	effectiveStatus := statusCode
	if effectiveStatus == 0 || effectiveStatus == http.StatusOK {
		effectiveStatus = mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
	}
	if effectiveStatus != http.StatusUnauthorized {
		return false
	}
	if rpcErr.hasFreeTierInelig || rpcErr.hasPrepaidExhausted || rpcErr.hasAIPolicyRequired {
		return false
	}
	for _, reason := range rpcErr.errorInfoReasons {
		if isStrictAntigravityAICodeDenialReason(reason) && reason != "ACCESS_TOKEN_EXPIRED" {
			return false
		}
	}
	return rpcErr.strictDenialReason == "" ||
		!isStrictAntigravityAICodeDenialReason(rpcErr.strictDenialReason) ||
		rpcErr.strictDenialReason == "ACCESS_TOKEN_EXPIRED"
}

func shouldEvictAntigravityAICodeTokenOnHTTPFailure(statusCode int, body []byte) bool {
	if statusCode != http.StatusUnauthorized && statusCode != 0 && statusCode != http.StatusOK {
		return false
	}
	rpcErr, _ := parseAntigravityGoogleRPCError(body)
	return shouldEvictAntigravityAICodeTokenOnUnauthorized(statusCode, rpcErr)
}

func mapAntigravityGoogleRPCErrorToHTTPCode(rpcCode int, rpcStatus string, isScopeInsufficient bool) int {
	if rpcCode >= http.StatusBadRequest && rpcCode <= 599 {
		return rpcCode
	}
	switch rpcCode {
	case 1:
		return 499
	case 2:
		return http.StatusInternalServerError
	case 3:
		return http.StatusBadRequest
	case 4:
		return http.StatusGatewayTimeout
	case 5:
		return http.StatusNotFound
	case 6:
		return http.StatusConflict
	case 7:
		return http.StatusForbidden
	case 8:
		return http.StatusTooManyRequests
	case 9:
		return http.StatusBadRequest
	case 10:
		return http.StatusConflict
	case 11:
		return http.StatusBadRequest
	case 12:
		return http.StatusNotImplemented
	case 13:
		return http.StatusInternalServerError
	case 14:
		return http.StatusServiceUnavailable
	case 15:
		return http.StatusInternalServerError
	case 16:
		return http.StatusUnauthorized
	}
	switch strings.ToUpper(strings.TrimSpace(rpcStatus)) {
	case "CANCELLED":
		return 499
	case "UNKNOWN":
		return http.StatusInternalServerError
	case "INVALID_ARGUMENT":
		return http.StatusBadRequest
	case "DEADLINE_EXCEEDED":
		return http.StatusGatewayTimeout
	case "NOT_FOUND":
		return http.StatusNotFound
	case "ALREADY_EXISTS":
		return http.StatusConflict
	case "PERMISSION_DENIED":
		return http.StatusForbidden
	case "RESOURCE_EXHAUSTED":
		return http.StatusTooManyRequests
	case "FAILED_PRECONDITION":
		return http.StatusBadRequest
	case "ABORTED":
		return http.StatusConflict
	case "OUT_OF_RANGE":
		return http.StatusBadRequest
	case "UNIMPLEMENTED":
		return http.StatusNotImplemented
	case "INTERNAL":
		return http.StatusInternalServerError
	case "UNAVAILABLE":
		return http.StatusServiceUnavailable
	case "DATA_LOSS":
		return http.StatusInternalServerError
	case "UNAUTHENTICATED":
		return http.StatusUnauthorized
	default:
		if isScopeInsufficient {
			return http.StatusForbidden
		}
		return http.StatusBadGateway
	}
}

type antigravityV1AlphaFailureAction int

const (
	antigravityV1AlphaActionError antigravityV1AlphaFailureAction = iota
	antigravityV1AlphaActionScopeCooldown
	antigravityV1AlphaActionCleanFallback
)

var (
	errAntigravityMissingQuotaSummary     = errors.New("decode antigravity v1alpha quota response: missing required quotaSummary")
	errAntigravityInvalidLicensesUserTier = errors.New("antigravity licenses response is missing or has invalid userTier")
)

func antigravityHub2360SpecificProbeError(rpcErr antigravityGoogleInBandRPCError, statusCode int, headers http.Header) *probeError {
	requestID := quotaResponseRequestID(headers)
	if statusCode == http.StatusPaymentRequired || rpcErr.code == http.StatusPaymentRequired {
		return quotaHTTPProbeError(http.StatusPaymentRequired, requestID)
	}
	if rpcErr.hasFreeTierInelig {
		return &probeError{
			code:       "ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
			message:    "Antigravity account is not eligible for the free tier.",
			statusCode: statusCode,
			requestID:  requestID,
			retryable:  false,
		}
	}
	if rpcErr.hasPrepaidExhausted {
		return &probeError{
			code:       "PREPAID_BALANCE_EXHAUSTED",
			message:    "Antigravity prepaid balance is exhausted.",
			statusCode: statusCode,
			requestID:  requestID,
			retryable:  false,
		}
	}
	if rpcErr.hasAIPolicyRequired {
		msg := "Antigravity request requires AI policy approval."
		if rpcErr.aiPolicyPAID != "" {
			msg = fmt.Sprintf("Antigravity request requires AI policy approval (pa_id=%s).", rpcErr.aiPolicyPAID)
		}
		return &probeError{
			code:       "AI_POLICY_REQUIRED",
			message:    msg,
			statusCode: statusCode,
			requestID:  requestID,
			retryable:  false,
		}
	}
	if rpcErr.strictDenialReason != "" && antigravityauth.IsHardBillingDenialReason(rpcErr.strictDenialReason) {
		return &probeError{
			code:       rpcErr.strictDenialReason,
			message:    fmt.Sprintf("Antigravity request rejected with %s.", rpcErr.strictDenialReason),
			statusCode: statusCode,
			requestID:  requestID,
			retryable:  false,
		}
	}
	if rpcErr.strictDenialReason != "" && (statusCode == http.StatusTooManyRequests || statusCode >= http.StatusInternalServerError) {
		// Never degrade a strict denial (e.g. TOS/account/policy block) on HTTP 429 or 5xx
		// into retryable rate limiting or generic upstream unavailability.
		return &probeError{
			code:       "UPSTREAM_AUTH_REJECTED",
			message:    fmt.Sprintf("Upstream rejected the credential (%s).", rpcErr.strictDenialReason),
			statusCode: statusCode,
			requestID:  requestID,
			retryable:  false,
		}
	}
	return nil
}

func isAntigravityStrictStopRPCError(rpcErr antigravityGoogleInBandRPCError, statusCode int) bool {
	if statusCode == http.StatusPaymentRequired || rpcErr.code == http.StatusPaymentRequired {
		return true
	}
	if rpcErr.hasAIPolicyRequired || rpcErr.hasFreeTierInelig || rpcErr.hasPrepaidExhausted {
		return true
	}
	if rpcErr.strictDenialReason != "" &&
		(antigravityauth.IsStrictAICodeDenialReason(rpcErr.strictDenialReason) || antigravityauth.IsHardBillingDenialReason(rpcErr.strictDenialReason)) {
		return true
	}
	return false
}

func antigravityRPCProbeError(rpcErr antigravityGoogleInBandRPCError, headers http.Header) *probeError {
	statusCode := mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
	if specific := antigravityHub2360SpecificProbeError(rpcErr, statusCode, headers); specific != nil {
		return specific
	}
	return quotaHTTPProbeError(statusCode, quotaResponseRequestID(headers))
}

func classifyAntigravityV1InternalRPCFailure(rpcErr antigravityGoogleInBandRPCError, headers http.Header) (*probeError, bool) {
	statusCode := mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
	strictStop := isAntigravityStrictStopRPCError(rpcErr, statusCode)
	if specific := antigravityHub2360SpecificProbeError(rpcErr, statusCode, headers); specific != nil {
		return specific, true
	}
	failure := quotaHTTPProbeError(statusCode, quotaResponseRequestID(headers))
	return failure, strictStop || shouldStopAntigravityV1InternalEndpointLoop(failure)
}

// classifyAntigravityV1InternalProbeFailure parses bounded non-2xx v1internal / loadCodeAssist
// error bodies so Hub 2.36.0 specific billing/policy errors (402, AI_POLICY_REQUIRED with pa_id,
// PREPAID_BALANCE_EXHAUSTED, ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER, hard-billing caps) and strict
// denials are preserved. The returned stopEndpoints flag is separated from generic retryable
// so strict denials (even on HTTP 503) and HTTP 402 stop immediately while ordinary HTTP 404
// and plain 5xx continue endpoint fallback.
func classifyAntigravityV1InternalProbeFailure(statusCode int, body []byte, headers http.Header, fallbackErr *probeError) (*probeError, bool) {
	requestID := quotaResponseRequestID(headers)
	if statusCode == http.StatusPaymentRequired {
		return quotaHTTPProbeError(http.StatusPaymentRequired, requestID), true
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(body); hasRPC {
		effectiveStatus := statusCode
		if effectiveStatus == 0 {
			effectiveStatus = mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
		}
		strictStop := isAntigravityStrictStopRPCError(rpcErr, effectiveStatus)
		if specific := antigravityHub2360SpecificProbeError(rpcErr, effectiveStatus, headers); specific != nil {
			return specific, true
		}
		if strictStop {
			failure := fallbackErr
			if failure == nil {
				failure = quotaHTTPProbeError(effectiveStatus, requestID)
			}
			return failure, true
		}
	}
	failure := fallbackErr
	if failure == nil {
		failure = quotaHTTPProbeError(statusCode, requestID)
	}
	return failure, shouldStopAntigravityV1InternalEndpointLoop(failure)
}

func shouldStopAntigravityV1InternalEndpointLoop(failure *probeError) bool {
	if failure == nil {
		return false
	}
	switch failure.code {
	case "UPSTREAM_AUTH_REJECTED",
		"UPSTREAM_PAYMENT_REQUIRED",
		"AI_POLICY_REQUIRED",
		"PREPAID_BALANCE_EXHAUSTED",
		"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER":
		return true
	}
	return antigravityauth.IsHardBillingDenialReason(failure.code) ||
		antigravityauth.IsStrictAICodeDenialReason(failure.code)
}

func isAntigravityAICodeScopeError(statusCode int, body []byte) bool {
	if statusCode != 0 && statusCode != http.StatusBadRequest && statusCode != http.StatusForbidden {
		return false
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(body); hasRPC {
		if rpcErr.strictDenialReason != "" {
			return false
		}
		if statusCode == 0 {
			mappedHTTP := mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
			if mappedHTTP != http.StatusBadRequest && mappedHTTP != http.StatusForbidden {
				return false
			}
		}
		return rpcErr.isScopeInsufficient
	}
	if statusCode == 0 {
		return false
	}
	return strings.Contains(strings.ToUpper(string(body)), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")
}

// classifyAntigravityV1AlphaRPCFailure applies Hub 2.36.0 4-tier error priority to an HTTP 200 in-band RPC error.
// Per strict 06 §19.3, zero-ErrorInfo PERMISSION_DENIED clean fallback requires an actual wire HTTP 403 status
// and MUST NOT trigger on HTTP 200 in-band RPC error envelopes.
func classifyAntigravityV1AlphaRPCFailure(rpcErr antigravityGoogleInBandRPCError, headers http.Header) (antigravityV1AlphaFailureAction, *probeError, string) {
	statusCode := mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
	// Priority 1: HTTP 402 and strict denials (TOS_VIOLATION, billing/policy, etc.) never fall back.
	if specific := antigravityHub2360SpecificProbeError(rpcErr, statusCode, headers); specific != nil {
		return antigravityV1AlphaActionError, specific, ""
	}
	if rpcErr.strictDenialReason != "" {
		return antigravityV1AlphaActionError, quotaHTTPProbeError(statusCode, quotaResponseRequestID(headers)), ""
	}
	// Priority 2: Scope insufficient -> 1h cooldown + fallback (gated strictly on mapped HTTP 400/403).
	if (statusCode == http.StatusBadRequest || statusCode == http.StatusForbidden) && rpcErr.isScopeInsufficient {
		return antigravityV1AlphaActionScopeCooldown, nil, ""
	}
	// Priority 3: LOCATION_NOT_ELIGIBLE -> clean CCPA fallback without cooldown.
	if rpcErr.hasLocationNotElig {
		return antigravityV1AlphaActionCleanFallback, nil, rpcErr.detectedLocation
	}
	// Priority 4: Standard RPC error without fallback.
	return antigravityV1AlphaActionError, quotaHTTPProbeError(statusCode, quotaResponseRequestID(headers)), ""
}

// classifyAntigravityV1AlphaProbeFailure applies Hub 2.36.0 4-tier error priority to an HTTP failure response.
func classifyAntigravityV1AlphaProbeFailure(statusCode int, body []byte, headers http.Header, fallbackErr *probeError) (antigravityV1AlphaFailureAction, *probeError, string) {
	if statusCode == http.StatusPaymentRequired {
		return antigravityV1AlphaActionError, quotaHTTPProbeError(http.StatusPaymentRequired, quotaResponseRequestID(headers)), ""
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(body); hasRPC {
		effectiveStatus := statusCode
		if effectiveStatus == 0 {
			effectiveStatus = mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
		}
		// Priority 1: Specific Hub 2.36.0 billing/policy errors and strict denials.
		if specific := antigravityHub2360SpecificProbeError(rpcErr, effectiveStatus, headers); specific != nil {
			return antigravityV1AlphaActionError, specific, ""
		}
		if rpcErr.strictDenialReason != "" {
			if fallbackErr != nil && effectiveStatus != http.StatusTooManyRequests {
				return antigravityV1AlphaActionError, fallbackErr, ""
			}
			return antigravityV1AlphaActionError, quotaHTTPProbeError(effectiveStatus, quotaResponseRequestID(headers)), ""
		}
		// Priority 2: Scope insufficient -> 1h cooldown + fallback (gated strictly on effective HTTP 400/403).
		if (effectiveStatus == http.StatusBadRequest || effectiveStatus == http.StatusForbidden) && rpcErr.isScopeInsufficient {
			return antigravityV1AlphaActionScopeCooldown, nil, ""
		}
		// Priority 3: LOCATION_NOT_ELIGIBLE or strict zero-ErrorInfo wire HTTP 403 PERMISSION_DENIED -> clean fallback without cooldown.
		if effectiveStatus == http.StatusForbidden && rpcErr.hasLocationNotElig {
			return antigravityV1AlphaActionCleanFallback, nil, rpcErr.detectedLocation
		}
		if statusCode == http.StatusForbidden && rpcErr.hasExplicitStatusField && rpcErr.rawStatusField == "PERMISSION_DENIED" && !rpcErr.hasErrorInfo {
			return antigravityV1AlphaActionCleanFallback, nil, ""
		}
		if fallbackErr != nil {
			return antigravityV1AlphaActionError, fallbackErr, ""
		}
		return antigravityV1AlphaActionError, quotaHTTPProbeError(effectiveStatus, quotaResponseRequestID(headers)), ""
	}
	if isAntigravityAICodeScopeError(statusCode, body) {
		return antigravityV1AlphaActionScopeCooldown, nil, ""
	}
	return antigravityV1AlphaActionError, fallbackErr, ""
}

func (c *Collector) ensureAntigravityAICodeAccessToken(ctx context.Context, auth *coreauth.Auth) (string, *probeError, bool) {
	if c.shouldSkipAntigravityTOSProbe(auth) {
		return "", &probeError{code: "TOS_VIOLATION_SKIPPED", message: "Antigravity AICode token refresh skipped due to TOS_VIOLATION.", retryable: false}, false
	}
	now := c.options.Now().UTC()
	cacheKey := antigravityAICodeCacheKey(auth)
	if c.isAntigravityAICodeInScopeCooldown(cacheKey, now) {
		return "", nil, true
	}
	if cached, ok := c.cachedAntigravityAICodeToken(cacheKey, now); ok {
		return cached, nil, false
	}
	refreshToken := quotaMetadataString(auth.Metadata, "refresh_token", "refreshToken")
	if refreshToken == "" {
		return "", nil, true
	}
	cooldownReg := c.antigravityAICodeCooldownRegistry()
	guard, okBegin := cooldownReg.BeginExchange(cacheKey, now)
	if !okBegin {
		return "", nil, true
	}
	defer cooldownReg.ReleaseExchange(guard)

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", antigravityauth.ClientID)
	form.Set("client_secret", antigravityauth.ClientSecret)
	form.Set("scope", antigravityAICodeScope)

	headers := http.Header{
		"Content-Type": []string{"application/x-www-form-urlencoded"},
		"Accept":       []string{"application/json"},
	}
	rawBody, statusCode, respHeaders, failure := c.probeHTTPRequestRawHTTP11NoALPNNoRedirect(ctx, auth, http.MethodPost, c.options.AntigravityOAuthTokenURL, []byte(form.Encode()), headers)
	if failure != nil {
		if (statusCode == http.StatusBadRequest || statusCode == http.StatusForbidden) &&
			isAntigravityAICodeScopeError(statusCode, rawBody) {
			c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
			return "", nil, true
		}
		return "", failure, false
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(rawBody); hasRPC {
		mappedHTTP := mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
		if (mappedHTTP == http.StatusBadRequest || mappedHTTP == http.StatusForbidden) &&
			rpcErr.strictDenialReason == "" && rpcErr.isScopeInsufficient {
			c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
			return "", nil, true
		}
		return "", antigravityRPCProbeError(rpcErr, respHeaders), false
	}
	trimmedBody := bytes.TrimSpace(rawBody)
	if len(trimmedBody) == 0 || !ojson.ValidBytes(trimmedBody) {
		return "", &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Antigravity AICode token response was invalid.", retryable: true}, false
	}
	top := ojson.ParseBytes(trimmedBody)
	if !top.IsObject() {
		return "", &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Antigravity AICode token response was invalid.", retryable: true}, false
	}
	// Hub 2.36.0 strict single-scope /token gate:
	// require non-empty string access_token, positive expires_in, and exact single scope https://www.googleapis.com/auth/aicode.
	accessTokenNode := top.Get("access_token")
	token := ""
	if accessTokenNode.Type == ojson.String {
		token = strings.TrimSpace(accessTokenNode.Str)
	}
	if token == "" {
		if errNode := top.Get("error"); errNode.Exists() && errNode.Type != ojson.Null {
			return "", quotaHTTPProbeError(http.StatusBadGateway, quotaResponseRequestID(respHeaders)), false
		}
	}
	expiresIn, okExpires := parseAntigravityExactJSONInt64(top.Get("expires_in"))
	scopeNode := top.Get("scope")
	scopeOK := false
	if scopeNode.Type == ojson.String {
		scopes := strings.Fields(scopeNode.Str)
		scopeOK = len(scopes) == 1 && scopes[0] == antigravityAICodeScope
	}
	if token == "" || !okExpires || expiresIn <= 0 || !scopeOK {
		c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
		return "", nil, true
	}
	commitNow := c.options.Now().UTC()
	committed := cooldownReg.CommitExchange(guard, commitNow, func() {
		c.storeAntigravityAICodeTokenWithGeneration(cacheKey, token, commitNow.Add(time.Duration(expiresIn)*time.Second), commitNow, guard.Generation())
	})
	if !committed {
		return "", nil, true
	}
	return token, nil, false
}

func (c *Collector) probeAntigravityV1Alpha(ctx context.Context, auth *coreauth.Auth, projectID, userAgent, mode string, usePreprod, fetchLicensesFlag bool) (probeResult, *probeError, bool) {
	_ = projectID
	downscopedToken, errToken, scopeMissing := c.ensureAntigravityAICodeAccessToken(ctx, auth)
	if scopeMissing {
		return probeResult{}, nil, true
	}
	if errToken != nil {
		return probeResult{}, errToken, false
	}

	cacheKey := antigravityAICodeCacheKey(auth)
	authMode := antigravityAuthMode(auth)
	bareQuotaProject := resolveAntigravityAICodeQuotaProject(auth)

	quotaStatusURL, licensesURL := c.resolveAntigravityAICodeEndpoints(auth, usePreprod)
	targetQuotaURL := antigravityAICodeQuotaStatusRequestURL(quotaStatusURL, bareQuotaProject)

	quotaHeaders := http.Header{
		"Accept":        []string{"application/json"},
		"Authorization": []string{"Bearer " + downscopedToken},
		"User-Agent":    []string{userAgent},
	}
	if bareQuotaProject != "" && !shouldOmitAntigravityUserProjectHeader(authMode, targetQuotaURL) {
		quotaHeaders.Set("X-Goog-User-Project", bareQuotaProject)
	}

	rawBody, statusCode, respHeaders, errQuota := c.probeHTTPRequestRawHTTP11NoALPNNoRedirect(ctx, auth, http.MethodGet, targetQuotaURL, nil, quotaHeaders)
	if errQuota != nil {
		action, classifiedErr, detectedLoc := classifyAntigravityV1AlphaProbeFailure(statusCode, rawBody, respHeaders, errQuota)
		switch action {
		case antigravityV1AlphaActionScopeCooldown:
			c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
			return probeResult{}, nil, true
		case antigravityV1AlphaActionCleanFallback:
			log.WithFields(log.Fields{"credential_id": auth.ID, "detected_location": detectedLoc}).Debug("quota collector: antigravity v1alpha fetchQuotaStatus falling back cleanly to v1internal")
			return probeResult{}, nil, true
		default:
			if shouldEvictAntigravityAICodeTokenOnHTTPFailure(statusCode, rawBody) {
				c.evictAntigravityAICodeToken(cacheKey)
			}
			return probeResult{}, classifiedErr, false
		}
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(rawBody); hasRPC {
		action, classifiedErr, detectedLoc := classifyAntigravityV1AlphaRPCFailure(rpcErr, respHeaders)
		switch action {
		case antigravityV1AlphaActionScopeCooldown:
			c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
			return probeResult{}, nil, true
		case antigravityV1AlphaActionCleanFallback:
			log.WithFields(log.Fields{"credential_id": auth.ID, "detected_location": detectedLoc}).Debug("quota collector: antigravity v1alpha fetchQuotaStatus in-band error falling back cleanly to v1internal")
			return probeResult{}, nil, true
		default:
			if shouldEvictAntigravityAICodeTokenOnUnauthorized(http.StatusOK, rpcErr) {
				c.evictAntigravityAICodeToken(cacheKey)
			}
			return probeResult{}, classifiedErr, false
		}
	}

	isBusinessEndpoint := isBusinessAICodeURL(targetQuotaURL)
	parsed, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint(rawBody, c.options.Now().UTC(), isBusinessEndpoint)
	if errors.Is(errParse, errAntigravityMissingQuotaSummary) {
		log.WithField("credential_id", auth.ID).Debug("quota collector: antigravity v1alpha fetchQuotaStatus missing quotaSummary; falling back cleanly to v1internal")
		return probeResult{}, nil, true
	}
	quotaComplete := antigravityQuotaGroupsComplete(parsed.windows)
	if parsed.isBusinessSchema {
		quotaComplete = len(parsed.windows) > 0
	}
	if errParse != nil || !quotaComplete {
		return probeResult{}, &probeError{code: "UPSTREAM_RESPONSE_INVALID", message: "Antigravity v1alpha quota response did not contain usable quota buckets.", retryable: true}, false
	}

	result := probeResult{windows: parsed.windows, replaceWindows: true, replacePlan: true}
	if mode == "v1alpha" || fetchLicensesFlag {
		if licensesURL != "" {
			licReqHeaders := http.Header{
				"Accept":        []string{"application/json"},
				"Authorization": []string{"Bearer " + downscopedToken},
				"User-Agent":    []string{userAgent},
			}
			if bareQuotaProject != "" && !shouldOmitAntigravityUserProjectHeader(authMode, licensesURL) {
				licReqHeaders.Set("X-Goog-User-Project", bareQuotaProject)
			}
			licBody, licStatus, licHeaders, errLic := c.probeHTTPRequestRawHTTP11NoALPNNoRedirect(ctx, auth, http.MethodGet, licensesURL, nil, licReqHeaders)
			if errLic != nil {
				action, classifiedErr, _ := classifyAntigravityV1AlphaProbeFailure(licStatus, licBody, licHeaders, errLic)
				switch action {
				case antigravityV1AlphaActionScopeCooldown:
					c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
					return probeResult{}, nil, true
				case antigravityV1AlphaActionCleanFallback:
					c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, &result)
				default:
					if shouldEvictAntigravityAICodeTokenOnHTTPFailure(licStatus, licBody) {
						c.evictAntigravityAICodeToken(cacheKey)
					}
					result.partial = true
					result.collectionError = probeCollectionError(classifiedErr, c.options.Now().UTC())
					result.replacePlan = false
				}
			} else if rpcErr, hasRPC := parseAntigravityGoogleRPCError(licBody); hasRPC {
				action, classifiedErr, _ := classifyAntigravityV1AlphaRPCFailure(rpcErr, licHeaders)
				switch action {
				case antigravityV1AlphaActionScopeCooldown:
					c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
					return probeResult{}, nil, true
				case antigravityV1AlphaActionCleanFallback:
					c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, &result)
				default:
					if shouldEvictAntigravityAICodeTokenOnUnauthorized(http.StatusOK, rpcErr) {
						c.evictAntigravityAICodeToken(cacheKey)
					}
					result.partial = true
					result.collectionError = probeCollectionError(classifiedErr, c.options.Now().UTC())
					result.replacePlan = false
				}
			} else if plan, errPlan := parseAntigravityAICodeLicensesPlan(licBody); errPlan != nil {
				if errors.Is(errPlan, errAntigravityInvalidLicensesUserTier) {
					c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, &result)
				} else {
					planError := &probeError{code: "SUBSCRIPTION_RESPONSE_INVALID", message: "Antigravity v1alpha license response could not be parsed.", retryable: true}
					result.partial = true
					result.collectionError = probeCollectionError(planError, c.options.Now().UTC())
					result.replacePlan = false
				}
			} else {
				result.plan = plan
				result.replacePlan = true
			}
		}
	} else {
		c.populateAntigravityCodeAssistPlan(ctx, auth, userAgent, &result)
	}
	return result, nil, false
}

// launchAntigravityAICodeQuotaShadowEval dispatches dark-launch shadow evaluation
// asynchronously with per-credential deduplication, a non-blocking global concurrency
// cap, and a collector-owned cancelable context so it never blocks authoritative
// v1internal persistence or collector slots.
func (c *Collector) launchAntigravityAICodeQuotaShadowEval(auth *coreauth.Auth, userAgent string, authoritative probeResult) {
	if c == nil || auth == nil {
		return
	}
	dedupKey := strings.TrimSpace(auth.ID)
	if dedupKey == "" {
		dedupKey = antigravityAICodeCacheKey(auth)
	}
	if dedupKey == "" {
		return
	}
	authSnapshot := auth.Clone()
	if authSnapshot == nil {
		return
	}
	authoritativeSnapshot := probeResult{
		windows: append([]cluster.QuotaWindow(nil), authoritative.windows...),
	}

	c.shadowMu.Lock()
	if c.shadowStopped || (c.shadowCtx != nil && c.shadowCtx.Err() != nil) {
		c.shadowMu.Unlock()
		return
	}
	if c.shadowInFlight == nil {
		c.shadowInFlight = make(map[string]chan struct{})
	}
	if _, inFlight := c.shadowInFlight[dedupKey]; inFlight {
		c.shadowMu.Unlock()
		return
	}
	maxShadow := c.antigravityShadowConcurrencyLimit()
	if len(c.shadowInFlight) >= maxShadow {
		activeShadow := len(c.shadowInFlight)
		c.shadowMu.Unlock()
		log.WithFields(log.Fields{
			"credential_id": auth.ID,
			"active_shadow": activeShadow,
			"max_shadow":    maxShadow,
		}).Debug("quota collector: antigravity dark-launch shadow skipped (concurrency cap reached)")
		return
	}
	doneCh := make(chan struct{})
	c.shadowInFlight[dedupKey] = doneCh
	baseCtx := c.shadowCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	c.shadowMu.Unlock()

	go func() {
		defer func() {
			c.shadowMu.Lock()
			if c.shadowInFlight[dedupKey] == doneCh {
				delete(c.shadowInFlight, dedupKey)
			}
			c.shadowMu.Unlock()
			close(doneCh)
		}()
		c.runAntigravityAICodeQuotaShadowEval(baseCtx, authSnapshot, userAgent, authoritativeSnapshot)
	}()
}

// runAntigravityAICodeQuotaShadowEval performs a non-mutating dark-launch comparison
// against GET /v1alpha:fetchQuotaStatus alongside an authoritative v1internal probe.
// It logs status/drift and honors scope-insufficient cooldown without altering the
// authoritative quota or plan result.
func (c *Collector) runAntigravityAICodeQuotaShadowEval(ctx context.Context, auth *coreauth.Auth, userAgent string, authoritative probeResult) {
	if c == nil || auth == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	tokenTimeout := c.options.ProbeTimeout
	if tokenTimeout <= 0 {
		tokenTimeout = defaultProbeTimeout
	}
	tokenCtx, cancelToken := context.WithTimeout(ctx, tokenTimeout)
	downscopedToken, errToken, scopeMissing := c.ensureAntigravityAICodeAccessToken(tokenCtx, auth)
	cancelToken()
	if scopeMissing {
		log.WithField("credential_id", auth.ID).Debug("quota collector: antigravity dark-launch shadow skipped (aicode scope unavailable or cooldown active)")
		return
	}
	if errToken != nil {
		log.WithFields(log.Fields{"credential_id": auth.ID, "error_code": errToken.code}).Debug("quota collector: antigravity dark-launch shadow token error")
		return
	}

	cacheKey := antigravityAICodeCacheKey(auth)
	headers := http.Header{
		"Accept":        []string{"application/json"},
		"Authorization": []string{"Bearer " + downscopedToken},
		"User-Agent":    []string{userAgent},
	}
	bareQuotaProject := resolveAntigravityAICodeQuotaProject(auth)
	quotaStatusURL, _ := c.resolveAntigravityAICodeEndpoints(auth, false)
	targetQuotaURL := antigravityAICodeQuotaStatusRequestURL(quotaStatusURL, bareQuotaProject)
	if bareQuotaProject != "" && !shouldOmitAntigravityUserProjectHeader(antigravityAuthMode(auth), targetQuotaURL) {
		headers.Set("X-Goog-User-Project", bareQuotaProject)
	}
	rawBody, statusCode, _, errQuota := c.probeHTTPRequestRawHTTP11NoALPNNoRedirectNoTimeout(ctx, auth, http.MethodGet, targetQuotaURL, nil, headers)
	if errQuota != nil {
		if (statusCode == http.StatusBadRequest || statusCode == http.StatusForbidden) &&
			isAntigravityAICodeScopeError(statusCode, rawBody) {
			c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
			log.WithField("credential_id", auth.ID).Debug("quota collector: antigravity dark-launch shadow entered scope cooldown")
			return
		}
		if shouldEvictAntigravityAICodeTokenOnHTTPFailure(statusCode, rawBody) {
			c.evictAntigravityAICodeToken(cacheKey)
		}
		log.WithFields(log.Fields{"credential_id": auth.ID, "error_code": errQuota.code, "status_code": statusCode}).Debug("quota collector: antigravity dark-launch shadow request failed")
		return
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(rawBody); hasRPC {
		mappedHTTP := mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.code, rpcErr.status, rpcErr.isScopeInsufficient)
		if (mappedHTTP == http.StatusBadRequest || mappedHTTP == http.StatusForbidden) && rpcErr.isScopeInsufficient {
			c.markAntigravityAICodeScopeMissing(cacheKey, c.options.Now().UTC())
			log.WithField("credential_id", auth.ID).Debug("quota collector: antigravity dark-launch shadow in-band scope error entered cooldown")
			return
		}
		if shouldEvictAntigravityAICodeTokenOnUnauthorized(mappedHTTP, rpcErr) {
			c.evictAntigravityAICodeToken(cacheKey)
		}
		log.WithFields(log.Fields{"credential_id": auth.ID, "rpc_code": rpcErr.code, "rpc_status": rpcErr.status}).Debug("quota collector: antigravity dark-launch shadow returned in-band RPC error")
		return
	}

	parsed, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint(rawBody, c.options.Now().UTC(), isBusinessAICodeURL(targetQuotaURL))
	if errParse != nil {
		log.WithError(errParse).WithField("credential_id", auth.ID).Debug("quota collector: antigravity dark-launch shadow parse failed")
		return
	}
	driftCount := countAntigravityShadowWindowDrift(authoritative.windows, parsed.windows)
	log.WithFields(log.Fields{
		"credential_id":         auth.ID,
		"authoritative_windows": len(authoritative.windows),
		"shadow_windows":        len(parsed.windows),
		"drift_windows":         driftCount,
	}).Debug("quota collector: antigravity dark-launch shadow comparison completed")
}

func countAntigravityShadowWindowDrift(authoritative, shadow []cluster.QuotaWindow) int {
	shadowByID := make(map[string]cluster.QuotaWindow, len(shadow))
	for _, w := range shadow {
		shadowByID[w.ID] = w
	}
	drift := 0
	for _, w := range authoritative {
		sw, ok := shadowByID[w.ID]
		if !ok {
			drift++
			continue
		}
		if w.RemainingRatio != nil && sw.RemainingRatio != nil {
			if math.Abs(*w.RemainingRatio-*sw.RemainingRatio) > 1e-6 {
				drift++
			}
		} else if (w.RemainingRatio == nil) != (sw.RemainingRatio == nil) {
			drift++
		}
	}
	if len(shadow) > len(authoritative) {
		drift += len(shadow) - len(authoritative)
	}
	return drift
}

type antigravityAICodeCredit struct {
	creditType                string
	creditAmount              int64
	minimumUsableCreditAmount int64
}

type antigravityAICodeOverageInfo struct {
	enabled bool
}

type antigravityAICodeQuotaStatus struct {
	windows          []cluster.QuotaWindow
	availableCredits []antigravityAICodeCredit
	overageInfo      *antigravityAICodeOverageInfo
	description      string
	isBusinessSchema bool
}

func firstOJSONString(node ojson.Result, keys ...string) string {
	for _, key := range keys {
		if res := node.Get(key); res.Exists() && res.Type != ojson.Null {
			return res.String()
		}
	}
	return ""
}

func parseOptionalAntigravityExactJSONInt64(node ojson.Result, keys ...string) (int64, bool) {
	for _, key := range keys {
		res := node.Get(key)
		if !res.Exists() || res.Type == ojson.Null {
			continue
		}
		return parseAntigravityExactJSONInt64(res)
	}
	return 0, true
}

func parseAntigravityOJSONFraction(res ojson.Result) (float64, bool) {
	if !res.Exists() || res.Type == ojson.Null {
		return 0, false
	}
	var raw string
	switch res.Type {
	case ojson.Number:
		raw = strings.TrimSpace(res.Raw)
	case ojson.String:
		raw = strings.TrimSpace(res.Str)
	default:
		return 0, false
	}
	if raw == "" {
		return 0, false
	}
	percentage := strings.HasSuffix(raw, "%")
	if percentage {
		raw = strings.TrimSpace(strings.TrimSuffix(raw, "%"))
	}
	value, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	if percentage {
		value /= 100
	}
	if value < 0 || value > 1 {
		return 0, false
	}
	return value, true
}

func parseAntigravityBusinessWindowPeriod(raw string) (string, *float64, *int64) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "unknown", nil, nil
	}
	switch trimmed {
	case "hourly":
		return structuredPeriod(1, "hour")
	case "daily":
		return structuredPeriod(1, "day")
	case "weekly":
		return structuredPeriod(1, "week")
	case "monthly":
		return structuredPeriod(1, "month")
	}
	digitsEnd := 0
	for digitsEnd < len(trimmed) && trimmed[digitsEnd] >= '0' && trimmed[digitsEnd] <= '9' {
		digitsEnd++
	}
	if digitsEnd == 0 || digitsEnd == len(trimmed) {
		return "unknown", nil, nil
	}
	duration, errDuration := strconv.ParseInt(trimmed[:digitsEnd], 10, 64)
	if errDuration != nil || duration <= 0 {
		return "unknown", nil, nil
	}
	unitPart := strings.TrimSpace(trimmed[digitsEnd:])
	switch unitPart {
	case "s", "sec", "secs", "second", "seconds":
		switch {
		case duration%(7*24*60*60) == 0:
			return structuredPeriod(duration/(7*24*60*60), "week")
		case duration%(24*60*60) == 0:
			return structuredPeriod(duration/(24*60*60), "day")
		case duration%(60*60) == 0:
			return structuredPeriod(duration/(60*60), "hour")
		case duration%60 == 0:
			return structuredPeriod(duration/60, "minute")
		default:
			return "unknown", nil, quotaInt64Ptr(duration)
		}
	case "m", "min", "mins", "minute", "minutes":
		return structuredPeriod(duration, "minute")
	case "h", "hr", "hrs", "hour", "hours":
		return structuredPeriod(duration, "hour")
	case "d", "day", "days":
		return structuredPeriod(duration, "day")
	case "w", "wk", "wks", "week", "weeks":
		return structuredPeriod(duration, "week")
	case "mo", "mon", "month", "months":
		return structuredPeriod(duration, "month")
	default:
		return "unknown", nil, nil
	}
}

func antigravityGroupsHaveBusinessFields(groups ojson.Result) bool {
	if !groups.Exists() || !groups.IsArray() {
		return false
	}
	for _, gItem := range groups.Array() {
		if !gItem.IsObject() {
			continue
		}
		buckets := gItem.Get("buckets")
		if !buckets.Exists() || !buckets.IsArray() {
			continue
		}
		for _, bItem := range buckets.Array() {
			if !bItem.IsObject() {
				continue
			}
			if strings.TrimSpace(bItem.Get("window").String()) != "" {
				return true
			}
			if bItem.Get("remainingAmount").Exists() || bItem.Get("remaining_amount").Exists() {
				return true
			}
		}
	}
	return false
}

func parseAntigravityV1AlphaQuotaStatusForEndpoint(body []byte, observedAt time.Time, isBusinessEndpoint bool) (antigravityAICodeQuotaStatus, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return antigravityAICodeQuotaStatus{}, fmt.Errorf("decode antigravity v1alpha quota response: invalid JSON")
	}
	top := ojson.ParseBytes(trimmed)
	if !top.IsObject() {
		return antigravityAICodeQuotaStatus{}, fmt.Errorf("decode antigravity v1alpha quota response: top-level value is not an object")
	}

	out := antigravityAICodeQuotaStatus{
		description: strings.TrimSpace(top.Get("description").String()),
	}

	creditsNode := top.Get("availableCredits")
	if !creditsNode.Exists() || creditsNode.Type == ojson.Null {
		creditsNode = top.Get("available_credits")
	}
	if creditsNode.Exists() && creditsNode.Type != ojson.Null {
		if !creditsNode.IsArray() {
			return antigravityAICodeQuotaStatus{}, fmt.Errorf("decode antigravity v1alpha quota response: availableCredits must be an array")
		}
		for _, cItem := range creditsNode.Array() {
			if !cItem.IsObject() {
				continue
			}
			creditAmt, okCreditAmt := parseOptionalAntigravityExactJSONInt64(cItem, "creditAmount", "credit_amount")
			if !okCreditAmt {
				return antigravityAICodeQuotaStatus{}, fmt.Errorf("decode antigravity v1alpha quota response: invalid creditAmount")
			}
			minUsableAmt, okMinUsable := parseOptionalAntigravityExactJSONInt64(cItem, "minimumUsableCreditAmount", "minimum_usable_credit_amount")
			if !okMinUsable {
				return antigravityAICodeQuotaStatus{}, fmt.Errorf("decode antigravity v1alpha quota response: invalid minimumUsableCreditAmount")
			}
			out.availableCredits = append(out.availableCredits, antigravityAICodeCredit{
				creditType:                strings.TrimSpace(firstOJSONString(cItem, "creditType", "credit_type")),
				creditAmount:              creditAmt,
				minimumUsableCreditAmount: minUsableAmt,
			})
		}
	}

	overageNode := top.Get("overageInfo")
	if !overageNode.Exists() || overageNode.Type == ojson.Null {
		overageNode = top.Get("overage_info")
	}
	if overageNode.Exists() && overageNode.IsObject() {
		out.overageInfo = &antigravityAICodeOverageInfo{
			enabled: overageNode.Get("enabled").Bool(),
		}
	}

	summaryNode := top.Get("quotaSummary")
	if !summaryNode.Exists() || summaryNode.Type == ojson.Null {
		summaryNode = top.Get("quota_summary")
	}
	hasSummary := summaryNode.Exists() && summaryNode.IsObject()
	var groupsNode ojson.Result
	if hasSummary {
		groupsNode = summaryNode.Get("groups")
		if out.description == "" {
			out.description = strings.TrimSpace(summaryNode.Get("description").String())
		}
	} else {
		groupsNode = top.Get("groups")
		if isBusinessEndpoint || out.overageInfo != nil || antigravityGroupsHaveBusinessFields(groupsNode) {
			out.isBusinessSchema = true
		}
	}

	out.windows = parseAntigravityV1AlphaOJSONGroups(groupsNode, observedAt, out.isBusinessSchema)
	// Hub 2.36.0 fetchQuotaStatus gate: require quotaSummary unless a business schema payload
	// provides at least one usable business quota bucket directly under top-level groups.
	if !hasSummary && (!out.isBusinessSchema || len(out.windows) == 0) {
		return antigravityAICodeQuotaStatus{}, errAntigravityMissingQuotaSummary
	}
	return out, nil
}

func parseAntigravityV1AlphaOJSONGroups(groupsNode ojson.Result, observedAt time.Time, isBusinessSchema bool) []cluster.QuotaWindow {
	if !groupsNode.Exists() || !groupsNode.IsArray() {
		return nil
	}
	windows := make([]cluster.QuotaWindow, 0, 4)
	seenWindowIDs := make(map[string]struct{}, 4)
	businessIdx := 0
	for _, gItem := range groupsNode.Array() {
		if !gItem.IsObject() {
			continue
		}
		groupLabel := strings.TrimSpace(firstOJSONString(gItem, "displayName", "display_name"))
		bucketsNode := gItem.Get("buckets")
		if !bucketsNode.Exists() || !bucketsNode.IsArray() {
			continue
		}
		for _, bItem := range bucketsNode.Array() {
			if !bItem.IsObject() {
				continue
			}
			bucketID := strings.TrimSpace(firstOJSONString(bItem, "bucketId", "bucket_id"))
			if bucketID == "" || bItem.Get("disabled").Bool() {
				continue
			}
			spec, isKnownSpec := antigravityQuotaBucketSpec(bucketID)
			if !isKnownSpec && !isBusinessSchema {
				continue
			}

			var (
				fractionPresent bool
				fractionValid   bool
				fractionVal     float64
				amountPresent   bool
				amountValid     bool
				amountVal       int64
				lastValidArm    string
			)
			bItem.ForEach(func(key, val ojson.Result) bool {
				switch key.Str {
				case "remainingFraction", "remaining_fraction":
					fractionPresent = true
					if frac, okFrac := parseAntigravityOJSONFraction(val); okFrac {
						fractionVal = frac
						fractionValid = true
						lastValidArm = "fraction"
					}
				case "remainingAmount", "remaining_amount":
					amountPresent = true
					if amt, okAmt := parseAntigravityExactJSONInt64(val); okAmt && amt >= 0 {
						amountVal = amt
						amountValid = true
						lastValidArm = "amount"
					}
				}
				return true
			})

			var windowID string
			var label *string
			var scope string
			var scopeID *string
			var periodUnit string
			var periodValue *float64
			var windowSeconds *int64
			var priority int

			if isKnownSpec {
				windowID = "antigravity-" + bucketID
				if groupLabel != "" {
					label = quotaStringPtr(groupLabel)
				}
				scope = "model"
				scopeID = quotaStringPtr(spec.scopeID)
				periodUnit = spec.periodUnit
				periodValue = quotaFloatPtr(spec.periodValue)
				windowSeconds = quotaInt64Ptr(spec.windowSeconds)
				priority = spec.priority
				if isBusinessSchema {
					if winUnit, winVal, winSecs := parseAntigravityBusinessWindowPeriod(bItem.Get("window").String()); winUnit != "unknown" || winSecs != nil {
						periodUnit = winUnit
						periodValue = winVal
						windowSeconds = winSecs
					}
				}
			} else {
				slug := quotaIDSlug(bucketID)
				if slug == "" {
					continue
				}
				windowID = "antigravity-" + slug
				bucketDisplayName := strings.TrimSpace(firstOJSONString(bItem, "displayName", "display_name"))
				labelText := firstNonEmptyString(bucketDisplayName, groupLabel, bucketID)
				if labelText != "" {
					label = quotaStringPtr(labelText)
				}
				scope = "organization"
				scopeID = quotaStringPtr(slug)
				periodUnit, periodValue, windowSeconds = parseAntigravityBusinessWindowPeriod(bItem.Get("window").String())
				priority = 10 + businessIdx
				businessIdx++
			}
			if _, exists := seenWindowIDs[windowID]; exists {
				continue
			}

			resetAt := parseProviderTime(firstOJSONString(bItem, "resetTime", "reset_time"))
			window := cluster.QuotaWindow{
				ID:            windowID,
				Label:         label,
				Scope:         scope,
				ScopeID:       scopeID,
				Mode:          "rolling",
				Status:        "unknown",
				ResetAt:       resetAt,
				WindowSeconds: windowSeconds,
				PeriodUnit:    periodUnit,
				PeriodValue:   periodValue,
				Source:        "active_probe",
				ObservedAt:    observedAt,
				Priority:      priority,
			}

			switch {
			case lastValidArm == "fraction" && fractionValid:
				usedRatio := 1 - fractionVal
				used, remaining, limit := usedRatio*100, fractionVal*100, float64(100)
				window.Unit = "percentage"
				window.Status = quotaProbeStatus(fractionVal)
				window.Used = &used
				window.Remaining = &remaining
				window.Limit = &limit
				window.UsedRatio = &usedRatio
				window.RemainingRatio = &fractionVal
			case lastValidArm == "amount" && amountValid:
				remaining := float64(amountVal)
				window.Unit = "credits"
				if periodUnit == "unknown" && (windowSeconds == nil || *windowSeconds <= 0) {
					window.Mode = "balance"
				}
				window.Remaining = &remaining
			case !fractionPresent && !amountPresent && !isBusinessSchema:
				// In consumer v1alpha proto3 JSON, remainingFraction == 0.0 is legally omitted on the wire.
				// In businessaicode oneof remaining, omitting both fields means remaining was not provided.
				remainingRatio := 0.0
				usedRatio := 1.0
				used, remaining, limit := 100.0, 0.0, 100.0
				window.Unit = "percentage"
				window.Status = quotaProbeStatus(remainingRatio)
				window.Used = &used
				window.Remaining = &remaining
				window.Limit = &limit
				window.UsedRatio = &usedRatio
				window.RemainingRatio = &remainingRatio
			default:
				continue
			}

			seenWindowIDs[windowID] = struct{}{}
			normalizeWindowValues(&window)
			windows = append(windows, window)
		}
	}
	sort.SliceStable(windows, func(i, j int) bool {
		if windows[i].Priority != windows[j].Priority {
			return windows[i].Priority < windows[j].Priority
		}
		return windows[i].ID < windows[j].ID
	})
	return windows
}

func parseAntigravityV1AlphaWindows(body []byte, observedAt time.Time) ([]cluster.QuotaWindow, error) {
	parsed, errParse := parseAntigravityV1AlphaQuotaStatusForEndpoint(body, observedAt, false)
	if errParse != nil {
		return nil, errParse
	}
	return parsed.windows, nil
}

func parseAntigravityAICodeLicensesPlan(body []byte) (*cluster.QuotaPlan, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return nil, fmt.Errorf("decode antigravity licenses response: invalid JSON")
	}
	top := ojson.ParseBytes(trimmed)
	if !top.IsObject() {
		return nil, fmt.Errorf("decode antigravity licenses response: top-level value is not an object")
	}
	if errNode := top.Get("error"); errNode.Exists() && errNode.Type != ojson.Null {
		return nil, fmt.Errorf("antigravity licenses response contains an error")
	}
	licensesNode := top.Get("licenses")
	if !licensesNode.Exists() || licensesNode.Type == ojson.Null {
		return nil, fmt.Errorf("%w: missing licenses array", errAntigravityInvalidLicensesUserTier)
	}
	if !licensesNode.IsArray() {
		return nil, fmt.Errorf("antigravity licenses response has non-array licenses field")
	}
	for _, lic := range licensesNode.Array() {
		if !lic.IsObject() {
			return nil, fmt.Errorf("antigravity licenses entry is not a JSON object")
		}
		tierNode := lic.Get("userTier")
		if !tierNode.Exists() || tierNode.Type == ojson.Null {
			tierNode = lic.Get("user_tier")
		}
		if !tierNode.Exists() || tierNode.Type == ojson.Null {
			continue
		}
		if tierNode.Type != ojson.String {
			return nil, fmt.Errorf("%w: non-string userTier", errAntigravityInvalidLicensesUserTier)
		}
		userTier := strings.TrimSpace(tierNode.Str)
		if userTier == "" {
			continue
		}
		displayName := ""
		dnNode := lic.Get("tierDisplayName")
		if !dnNode.Exists() || dnNode.Type == ojson.Null {
			dnNode = lic.Get("tier_display_name")
		}
		if dnNode.Type == ojson.String {
			displayName = strings.TrimSpace(dnNode.Str)
		}
		if plan := antigravityQuotaPlanFromTier(userTier, displayName); plan != nil {
			return plan, nil
		}
	}
	return nil, errAntigravityInvalidLicensesUserTier
}

func antigravityQuotaGroupsComplete(windows []cluster.QuotaWindow) bool {
	var geminiWeekly, thirdPartyWeekly bool
	for _, window := range windows {
		switch strings.TrimSpace(window.ID) {
		case "antigravity-gemini-weekly":
			geminiWeekly = true
		case "antigravity-3p-weekly":
			thirdPartyWeekly = true
		}
	}
	return geminiWeekly && thirdPartyWeekly
}

func parseAntigravityWindows(body []byte, observedAt time.Time) ([]cluster.QuotaWindow, error) {
	var payload antigravityPayload
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil {
		return nil, fmt.Errorf("decode antigravity quota response: %w", errDecode)
	}
	return parseAntigravityGroupList(payload.Groups, observedAt, false), nil
}

func parseAntigravityGroupList(groups []json.RawMessage, observedAt time.Time, allowOmittedZero bool) []cluster.QuotaWindow {
	windows := make([]cluster.QuotaWindow, 0, 4)
	seenBuckets := make(map[string]struct{}, 4)
	for _, rawGroup := range groups {
		var group antigravityQuotaGroup
		if errGroup := json.Unmarshal(rawGroup, &group); errGroup != nil {
			continue
		}
		groupLabel := strings.TrimSpace(group.DisplayName)
		var label *string
		if groupLabel != "" {
			label = quotaStringPtr(groupLabel)
		}
		for _, rawBucket := range group.Buckets {
			var bucket antigravityQuotaBucket
			if errBucket := json.Unmarshal(rawBucket, &bucket); errBucket != nil {
				continue
			}
			bucketID := strings.TrimSpace(bucket.BucketID)
			spec, supported := antigravityQuotaBucketSpec(bucketID)
			if !supported || bucket.Disabled {
				continue
			}
			var remainingRatio float64
			switch {
			case bucket.RemainingFraction.set:
				remainingRatio = bucket.RemainingFraction.value
			case allowOmittedZero && !bucket.RemainingFraction.present:
				// In v1alpha proto3 JSON, remainingFraction == 0.0 is legally omitted on the wire.
				remainingRatio = 0
			default:
				continue
			}
			if _, exists := seenBuckets[bucketID]; exists {
				continue
			}
			seenBuckets[bucketID] = struct{}{}
			usedRatio := 1 - remainingRatio
			used, remaining, limit := usedRatio*100, remainingRatio*100, float64(100)
			window := cluster.QuotaWindow{
				ID: "antigravity-" + bucketID, Label: label, Scope: "model", ScopeID: quotaStringPtr(spec.scopeID),
				Mode: "rolling", Status: quotaProbeStatus(remainingRatio), Unit: "percentage",
				Used: &used, Remaining: &remaining, Limit: &limit, UsedRatio: &usedRatio, RemainingRatio: &remainingRatio,
				ResetAt: parseProviderTime(bucket.ResetTime), WindowSeconds: quotaInt64Ptr(spec.windowSeconds),
				PeriodUnit: spec.periodUnit, PeriodValue: quotaFloatPtr(spec.periodValue), Source: "active_probe",
				ObservedAt: observedAt, Priority: spec.priority,
			}
			normalizeWindowValues(&window)
			windows = append(windows, window)
		}
	}
	sort.SliceStable(windows, func(i, j int) bool {
		if windows[i].Priority != windows[j].Priority {
			return windows[i].Priority < windows[j].Priority
		}
		return windows[i].ID < windows[j].ID
	})
	return windows
}

// flexQuotaFraction accepts finite JSON numbers, numeric strings, and percentage strings.
// Invalid values stay unset so one malformed bucket cannot reject the full response.
type flexQuotaFraction struct {
	value   float64
	set     bool
	present bool
}

func (f *flexQuotaFraction) UnmarshalJSON(data []byte) error {
	*f = flexQuotaFraction{present: true}
	raw, ok := flexibleNumberText(data)
	if !ok {
		return nil
	}
	percentage := strings.HasSuffix(raw, "%")
	if percentage {
		raw = strings.TrimSpace(strings.TrimSuffix(raw, "%"))
	}
	value, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	if percentage {
		value /= 100
	}
	if value < 0 || value > 1 {
		return nil
	}
	f.value = value
	f.set = true
	return nil
}

// flexFloat tolerates providers that encode finite numeric fields as JSON strings.
// Unparseable values leave the field unset instead of failing the whole payload.
type flexFloat struct {
	value float64
	set   bool
}

func (f *flexFloat) UnmarshalJSON(data []byte) error {
	*f = flexFloat{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var wrapped struct {
			Val json.RawMessage `json:"val"`
		}
		if errDecode := json.Unmarshal(trimmed, &wrapped); errDecode != nil {
			return nil
		}
		if len(wrapped.Val) == 0 {
			return nil
		}
		data = wrapped.Val
	}
	raw, ok := flexibleNumberText(data)
	if !ok {
		return nil
	}
	value, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	f.value = value
	f.set = true
	return nil
}

func flexFloatValue(value flexFloat) *float64 {
	if !value.set || math.IsNaN(value.value) || math.IsInf(value.value, 0) {
		return nil
	}
	converted := value.value
	return &converted
}

// flexInt64 tolerates integer fields encoded as either JSON numbers or strings.
type flexInt64 struct {
	value int64
	set   bool
}

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	*f = flexInt64{}
	raw, ok := flexibleNumberText(data)
	if !ok {
		return nil
	}
	value, errParse := strconv.ParseInt(raw, 10, 64)
	if errParse != nil {
		return nil
	}
	f.value = value
	f.set = true
	return nil
}

func flexibleNumberText(data []byte) (string, bool) {
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "null" {
		return "", false
	}
	if strings.HasPrefix(raw, "\"") {
		unquoted, errUnquote := strconv.Unquote(raw)
		if errUnquote != nil {
			return "", false
		}
		raw = strings.TrimSpace(unquoted)
	}
	return raw, raw != ""
}

type kimiUsagePayload struct {
	Usage  *kimiUsageDetail `json:"usage"`
	Limits []kimiLimitItem  `json:"limits"`
}

type kimiUsageDetail struct {
	Used           flexFloat `json:"used"`
	Limit          flexFloat `json:"limit"`
	Remaining      flexFloat `json:"remaining"`
	Name           string    `json:"name"`
	Title          string    `json:"title"`
	Duration       flexInt64 `json:"duration"`
	TimeUnit       string    `json:"timeUnit"`
	ResetAtSnake   string    `json:"reset_at"`
	ResetAt        string    `json:"resetAt"`
	ResetTimeSnake string    `json:"reset_time"`
	ResetTime      string    `json:"resetTime"`
	ResetInSnake   flexFloat `json:"reset_in"`
	ResetIn        flexFloat `json:"resetIn"`
	TTL            flexFloat `json:"ttl"`
}

type kimiLimitItem struct {
	Name   string           `json:"name"`
	Title  string           `json:"title"`
	Scope  string           `json:"scope"`
	Detail *kimiUsageDetail `json:"detail"`
	Window *struct {
		Duration flexInt64 `json:"duration"`
		TimeUnit string    `json:"timeUnit"`
	} `json:"window"`
	Used           flexFloat `json:"used"`
	Limit          flexFloat `json:"limit"`
	Remaining      flexFloat `json:"remaining"`
	Duration       flexInt64 `json:"duration"`
	TimeUnit       string    `json:"timeUnit"`
	ResetAtSnake   string    `json:"reset_at"`
	ResetAt        string    `json:"resetAt"`
	ResetTimeSnake string    `json:"reset_time"`
	ResetTime      string    `json:"resetTime"`
	ResetInSnake   flexFloat `json:"reset_in"`
	ResetIn        flexFloat `json:"resetIn"`
	TTL            flexFloat `json:"ttl"`
}

func parseKimiUsageWindows(body []byte, observedAt time.Time) ([]cluster.QuotaWindow, error) {
	var payload kimiUsagePayload
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil {
		return nil, fmt.Errorf("decode kimi quota response: %w", errDecode)
	}
	windows := make([]cluster.QuotaWindow, 0, len(payload.Limits)+1)
	if window, ok := kimiSummaryWindow(payload.Usage, observedAt); ok {
		// Keep the aggregate summary in detail responses without allowing it to
		// displace provider-specific duration limits from primary_windows.
		window.Priority = len(payload.Limits) + 1
		windows = append(windows, window)
	}
	for index, limit := range payload.Limits {
		window, ok := kimiLimitWindow(limit, index, observedAt)
		if ok {
			window.Priority = index
			windows = append(windows, window)
		}
	}
	return windows, nil
}

func kimiLimitWindow(input kimiLimitItem, index int, observedAt time.Time) (cluster.QuotaWindow, bool) {
	used := firstFloat(flexFloatValue(input.Used), detailFloat(input.Detail, "used"))
	limit := firstFloat(flexFloatValue(input.Limit), detailFloat(input.Detail, "limit"))
	remaining := firstFloat(flexFloatValue(input.Remaining), detailFloat(input.Detail, "remaining"))
	if used == nil && limit == nil && remaining == nil {
		return cluster.QuotaWindow{}, false
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = fmt.Sprintf("%d", index+1)
	}
	label := firstNonEmptyString(input.Title, input.Name, "Limit")
	window := cluster.QuotaWindow{ID: "kimi-limit-" + quotaIDSlug(name), Label: &label, Scope: normalizeProviderScope(input.Scope), Mode: "rolling", Status: "unknown", Unit: "requests", Used: nonNegativeFloat(used), Remaining: nonNegativeFloat(remaining), Limit: nonNegativeFloat(limit), PeriodUnit: "unknown", Source: "active_probe", ObservedAt: observedAt}
	duration, unit := kimiLimitPeriod(input)
	window.PeriodUnit, window.PeriodValue, window.WindowSeconds = structuredPeriod(duration, unit)
	window.ResetAt = firstProviderTime(input.ResetAtSnake, input.ResetAt, input.ResetTimeSnake, input.ResetTime)
	if window.ResetAt == nil {
		window.ResetAt = kimiUsageResetAt(input.Detail)
	}
	resetIn := firstNonNegativeFloat(flexFloatValue(input.ResetInSnake), flexFloatValue(input.ResetIn), flexFloatValue(input.TTL), kimiUsageResetSeconds(input.Detail))
	if window.ResetAt == nil && resetIn != nil {
		resetAt := observedAt.Add(time.Duration(*resetIn) * time.Second)
		window.ResetAt = &resetAt
	}
	normalizeWindowValues(&window)
	return window, true
}

func kimiSummaryWindow(input *kimiUsageDetail, observedAt time.Time) (cluster.QuotaWindow, bool) {
	if input == nil {
		return cluster.QuotaWindow{}, false
	}
	used, limit, remaining := flexFloatValue(input.Used), flexFloatValue(input.Limit), flexFloatValue(input.Remaining)
	if used == nil && limit == nil && remaining == nil {
		return cluster.QuotaWindow{}, false
	}
	label := firstNonEmptyString(input.Title, "Usage")
	window := cluster.QuotaWindow{ID: "kimi-usage", Label: &label, Scope: "account", Mode: "balance", Status: "unknown", Unit: "requests", Used: nonNegativeFloat(used), Remaining: nonNegativeFloat(remaining), Limit: nonNegativeFloat(limit), PeriodUnit: "unknown", Source: "active_probe", ObservedAt: observedAt}
	window.ResetAt = kimiUsageResetAt(input)
	resetIn := kimiUsageResetSeconds(input)
	if window.ResetAt == nil && resetIn != nil {
		resetAt := observedAt.Add(time.Duration(*resetIn) * time.Second)
		window.ResetAt = &resetAt
	}
	normalizeWindowValues(&window)
	return window, true
}

type xaiBillingPayload struct {
	Config *xaiBillingConfig `json:"config"`
}

type xaiBillingPeriod struct {
	Type  string `json:"type"`
	Start string `json:"start"`
	End   string `json:"end"`
}

type xaiBillingProductUsage struct {
	Product           string        `json:"product"`
	UsagePercent      xaiPercentage `json:"usagePercent"`
	UsagePercentSnake xaiPercentage `json:"usage_percent"`
}

type xaiBillingConfig struct {
	MonthlyLimit            flexFloat                `json:"monthlyLimit"`
	MonthlyLimitSnake       flexFloat                `json:"monthly_limit"`
	Used                    flexFloat                `json:"used"`
	OnDemandCap             flexFloat                `json:"onDemandCap"`
	OnDemandCapSnake        flexFloat                `json:"on_demand_cap"`
	OnDemandUsed            flexFloat                `json:"onDemandUsed"`
	OnDemandUsedSnake       flexFloat                `json:"on_demand_used"`
	BillingPeriodEnd        string                   `json:"billingPeriodEnd"`
	BillingEndSnake         string                   `json:"billing_period_end"`
	CreditUsagePercent      xaiPercentage            `json:"creditUsagePercent"`
	CreditUsagePercentSnake xaiPercentage            `json:"credit_usage_percent"`
	CurrentPeriod           *xaiBillingPeriod        `json:"currentPeriod"`
	CurrentPeriodSnake      *xaiBillingPeriod        `json:"current_period"`
	ProductUsage            []xaiBillingProductUsage `json:"productUsage"`
	ProductUsageSnake       []xaiBillingProductUsage `json:"product_usage"`
}

const (
	xaiSuperGrokMonthlyLimitCents      = 15_000
	xaiSuperGrokHeavyMonthlyLimitCents = 150_000
)

func xaiPlanFromMonthlyLimit(monthlyLimitCents *float64) *cluster.QuotaPlan {
	if monthlyLimitCents == nil {
		return nil
	}
	switch *monthlyLimitCents {
	case xaiSuperGrokMonthlyLimitCents:
		return &cluster.QuotaPlan{Name: "SuperGrok", Premium: false}
	case xaiSuperGrokHeavyMonthlyLimitCents:
		return &cluster.QuotaPlan{Name: "SuperGrok Heavy", Premium: true}
	default:
		return nil
	}
}

func parseXAIUsageWindows(body []byte, observedAt time.Time) ([]cluster.QuotaWindow, *cluster.QuotaPlan, error) {
	var payload xaiBillingPayload
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil {
		return nil, nil, fmt.Errorf("decode xai billing response: %w", errDecode)
	}
	if payload.Config == nil {
		return nil, nil, fmt.Errorf("xai billing response is missing config")
	}
	config := payload.Config
	monthlyLimitCents := firstFloat(flexFloatValue(config.MonthlyLimit), flexFloatValue(config.MonthlyLimitSnake))
	usedCents := flexFloatValue(config.Used)
	onDemandCapCents := firstFloat(flexFloatValue(config.OnDemandCap), flexFloatValue(config.OnDemandCapSnake))
	onDemandUsedCents := firstFloat(flexFloatValue(config.OnDemandUsed), flexFloatValue(config.OnDemandUsedSnake))
	billingPeriodEnd := firstNonEmptyString(config.BillingPeriodEnd, config.BillingEndSnake)

	windows := make([]cluster.QuotaWindow, 0, 2)
	// A zero monthly limit carries no quota information and would normalize to
	// an exhausted 0/0 window, so weekly-credits-only accounts skip it entirely.
	if monthlyLimitCents != nil && *monthlyLimitCents > 0 {
		limit := math.Max(0, *monthlyLimitCents/100)
		var used *float64
		if usedCents != nil {
			value := math.Min(limit, math.Max(0, *usedCents/100))
			used = &value
		}
		window := cluster.QuotaWindow{ID: "xai-monthly-spend", Label: quotaStringPtr("Monthly Spend"), Scope: "account", Mode: "fixed", Status: "unknown", Unit: "currency", Currency: quotaStringPtr("USD"), Used: used, Limit: &limit, PeriodUnit: "month", PeriodValue: quotaFloatPtr(1), Source: "active_probe", ObservedAt: observedAt}
		window.ResetAt = parseProviderTime(billingPeriodEnd)
		normalizeWindowValues(&window)
		windows = append(windows, window)
	}

	if onDemandCapCents != nil && *onDemandCapCents > 0 {
		limit := math.Max(0, *onDemandCapCents/100)
		var used *float64
		if onDemandUsedCents != nil {
			value := math.Max(0, *onDemandUsedCents/100)
			used = &value
		} else if usedCents != nil && monthlyLimitCents != nil {
			value := math.Max(0, (*usedCents-*monthlyLimitCents)/100)
			used = &value
		}
		if used != nil {
			value := math.Min(limit, *used)
			used = &value
		}
		onDemandWindow := cluster.QuotaWindow{ID: "xai-on-demand", Label: quotaStringPtr("On-Demand"), Scope: "account", Mode: "balance", Status: "unknown", Unit: "currency", Currency: quotaStringPtr("USD"), Used: used, Limit: &limit, PeriodUnit: "month", PeriodValue: quotaFloatPtr(1), Source: "active_probe", ObservedAt: observedAt, Priority: 10}
		onDemandWindow.ResetAt = parseProviderTime(billingPeriodEnd)
		normalizeWindowValues(&onDemandWindow)
		windows = append(windows, onDemandWindow)
	}

	return windows, xaiPlanFromMonthlyLimit(monthlyLimitCents), nil
}

// xaiWeeklyBillingURL derives the weekly credits variant of the xAI billing
// endpoint, which reports the shared weekly limit instead of monthly spend.
func xaiWeeklyBillingURL(monthlyURL string) string {
	parsed, errParse := url.Parse(monthlyURL)
	if errParse != nil {
		return monthlyURL
	}
	query := parsed.Query()
	query.Set("format", "credits")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// parseXAIWeeklyWindow maps the format=credits billing payload to the weekly
// quota window. The weekly variant reports usage as a percent of the shared
// weekly limit rather than a currency amount, so the window uses a 0-100 scale.
func parseXAIWeeklyWindow(body []byte, observedAt time.Time) (cluster.QuotaWindow, bool) {
	var payload xaiBillingPayload
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil {
		return cluster.QuotaWindow{}, false
	}
	config := payload.Config
	if config == nil {
		return cluster.QuotaWindow{}, false
	}
	return xaiWeeklyWindow(config, observedAt, xaiEntitlementUnknown)
}

func xaiWeeklyWindow(config *xaiBillingConfig, observedAt time.Time, entitlement xaiWeeklyEntitlement) (cluster.QuotaWindow, bool) {
	usedPercent := xaiPercentageValue(config.CreditUsagePercent, config.CreditUsagePercentSnake)
	period := xaiCurrentWeeklyPeriod(config)
	if entitlement == xaiEntitlementFree || !xaiWeeklyPeriodIsCurrent(config, observedAt) {
		return cluster.QuotaWindow{}, false
	}
	if usedPercent == nil {
		if entitlement == xaiEntitlementPaid && xaiCanInferZeroUsage(config, observedAt) {
			usedPercent = quotaFloatPtr(0)
		} else if entitlement != xaiEntitlementPaid || period == nil || !strings.Contains(strings.ToLower(period.Type), "weekly") {
			return cluster.QuotaWindow{}, false
		}
	}
	window := cluster.QuotaWindow{ID: "xai-weekly-usage", Label: quotaStringPtr("Weekly Limit"), Scope: "account", Mode: "fixed", Status: "unknown", Unit: "percentage", Used: usedPercent, Limit: quotaFloatPtr(100), PeriodUnit: "week", PeriodValue: quotaFloatPtr(1), Source: "active_probe", ObservedAt: observedAt, Priority: -10}
	if period != nil {
		window.ResetAt = parseProviderTime(period.End)
	}
	if window.ResetAt == nil {
		window.ResetAt = parseProviderTime(firstNonEmptyString(config.BillingPeriodEnd, config.BillingEndSnake))
	}
	normalizeWindowValues(&window)
	return window, true
}

func parseXAIWeeklyWindows(body []byte, observedAt time.Time) []cluster.QuotaWindow {
	var payload xaiBillingPayload
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil || payload.Config == nil {
		return nil
	}
	return xaiWeeklyWindows(payload.Config, observedAt, xaiEntitlementUnknown)
}

func xaiWeeklyWindows(config *xaiBillingConfig, observedAt time.Time, entitlement xaiWeeklyEntitlement) []cluster.QuotaWindow {
	if entitlement == xaiEntitlementFree || !xaiWeeklyPeriodIsCurrent(config, observedAt) {
		return nil
	}
	var windows []cluster.QuotaWindow
	var resetAt *time.Time
	if weeklyWindow, ok := xaiWeeklyWindow(config, observedAt, entitlement); ok {
		resetAt = weeklyWindow.ResetAt
		windows = append(windows, weeklyWindow)
	}
	period := xaiCurrentWeeklyPeriod(config)
	if period != nil && strings.Contains(strings.ToLower(period.Type), "monthly") {
		return windows
	}
	if resetAt == nil && period != nil {
		resetAt = parseProviderTime(period.End)
	}
	if resetAt == nil {
		resetAt = parseProviderTime(firstNonEmptyString(config.BillingPeriodEnd, config.BillingEndSnake))
	}
	rawProducts := config.ProductUsage
	if len(rawProducts) == 0 {
		rawProducts = config.ProductUsageSnake
	}
	seen := make(map[string]int, len(rawProducts))
	productWindows := make([]cluster.QuotaWindow, 0, len(rawProducts))
	for index, item := range rawProducts {
		product := strings.TrimSpace(item.Product)
		if product == "" {
			product = fmt.Sprintf("Product %d", index+1)
		}
		usedPercent := xaiPercentageValue(item.UsagePercent, item.UsagePercentSnake)
		var usedPtr *float64
		var limitPtr *float64
		if usedPercent != nil && !math.IsNaN(*usedPercent) && !math.IsInf(*usedPercent, 0) {
			used := math.Max(0, math.Min(100, *usedPercent))
			limit := 100.0
			usedPtr = &used
			limitPtr = &limit
		}
		slug := quotaIDSlug(product)
		if slug == "" {
			slug = fmt.Sprintf("%d", index+1)
		}
		window := cluster.QuotaWindow{
			ID:          "xai-product-" + slug,
			Label:       quotaStringPtr(product),
			Scope:       "account",
			ScopeID:     quotaStringPtr("xai-product-usage"),
			Mode:        "fixed",
			Status:      "unknown",
			Unit:        "percentage",
			Used:        usedPtr,
			Limit:       limitPtr,
			ResetAt:     resetAt,
			PeriodUnit:  "week",
			PeriodValue: quotaFloatPtr(1),
			Source:      "active_probe",
			ObservedAt:  observedAt,
			Priority:    20 + index,
		}
		if usedPtr != nil {
			normalizeWindowValues(&window)
		}
		key := strings.ToLower(product)
		if existingIdx, exists := seen[key]; exists {
			productWindows[existingIdx] = window
			continue
		}
		seen[key] = len(productWindows)
		productWindows = append(productWindows, window)
	}
	return append(windows, productWindows...)
}

func normalizedProviderRatio(value float64) float64 {
	if value > 1 {
		value /= 100
	}
	return math.Max(0, math.Min(1, value))
}

func normalizeWindowValues(window *cluster.QuotaWindow) {
	cluster.NormalizeQuotaWindowValues(window)
}

func structuredPeriod(duration int64, rawUnit string) (string, *float64, *int64) {
	if duration <= 0 {
		return "unknown", nil, nil
	}
	unit := strings.ToLower(strings.TrimSpace(rawUnit))
	unit = strings.TrimPrefix(unit, "time_unit_")
	value := float64(duration)
	var seconds int64
	var ok bool
	switch unit {
	case "minute", "minutes", "m":
		unit = "minute"
		seconds, ok = checkedPeriodSeconds(duration, 60)
	case "hour", "hours", "h":
		unit = "hour"
		seconds, ok = checkedPeriodSeconds(duration, 60*60)
	case "day", "days", "d":
		unit = "day"
		seconds, ok = checkedPeriodSeconds(duration, 24*60*60)
	case "week", "weeks", "w":
		unit = "week"
		seconds, ok = checkedPeriodSeconds(duration, 7*24*60*60)
	case "month", "months":
		unit, seconds = "month", 0
		ok = true
	default:
		return "unknown", nil, nil
	}
	if !ok {
		return "unknown", nil, nil
	}
	if seconds > 0 {
		return unit, &value, &seconds
	}
	return unit, &value, nil
}

func checkedPeriodSeconds(duration, multiplier int64) (int64, bool) {
	if duration <= 0 || multiplier <= 0 || duration > math.MaxInt64/multiplier {
		return 0, false
	}
	return duration * multiplier, true
}

func periodSeconds(unit string, value float64) *int64 {
	if value <= 0 || math.Trunc(value) != value {
		return nil
	}
	integer := int64(value)
	switch unit {
	case "minute":
		return quotaInt64Ptr(integer * 60)
	case "hour":
		return quotaInt64Ptr(integer * 60 * 60)
	case "day":
		return quotaInt64Ptr(integer * 24 * 60 * 60)
	case "week":
		return quotaInt64Ptr(integer * 7 * 24 * 60 * 60)
	default:
		return nil
	}
}

func parseProviderTime(value string) *time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	parsed, errParse := time.Parse(time.RFC3339Nano, value)
	if errParse != nil {
		return nil
	}
	utc := parsed.UTC()
	return &utc
}

func firstProviderTime(values ...string) *time.Time {
	for _, value := range values {
		if parsed := parseProviderTime(value); parsed != nil {
			return parsed
		}
	}
	return nil
}

func normalizeProviderScope(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "project":
		return "project"
	case "model":
		return "model"
	case "organization", "org":
		return "organization"
	case "account", "request", "requests", "user":
		return "account"
	default:
		return "unknown"
	}
}

func nonNegativeFloat(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return nil
	}
	normalized := math.Max(0, *value)
	return &normalized
}

func firstFloat(values ...*float64) *float64 {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func firstNonNegativeFloat(values ...*float64) *float64 {
	for _, value := range values {
		if value != nil && !math.IsNaN(*value) && !math.IsInf(*value, 0) && *value >= 0 {
			return value
		}
	}
	return nil
}

func firstPositiveFlexInt64(values ...flexInt64) int64 {
	for _, value := range values {
		if value.set && value.value > 0 {
			return value.value
		}
	}
	return 0
}

func kimiLimitPeriod(input kimiLimitItem) (int64, string) {
	var windowDuration flexInt64
	var windowUnit string
	if input.Window != nil {
		windowDuration = input.Window.Duration
		windowUnit = input.Window.TimeUnit
	}
	var detailDuration flexInt64
	var detailUnit string
	if input.Detail != nil {
		detailDuration = input.Detail.Duration
		detailUnit = input.Detail.TimeUnit
	}
	return firstPositiveFlexInt64(windowDuration, input.Duration, detailDuration), firstNonEmptyString(windowUnit, input.TimeUnit, detailUnit)
}

func kimiUsageResetAt(input *kimiUsageDetail) *time.Time {
	if input == nil {
		return nil
	}
	return firstProviderTime(input.ResetAtSnake, input.ResetAt, input.ResetTimeSnake, input.ResetTime)
}

func kimiUsageResetSeconds(input *kimiUsageDetail) *float64 {
	if input == nil {
		return nil
	}
	return firstNonNegativeFloat(flexFloatValue(input.ResetInSnake), flexFloatValue(input.ResetIn), flexFloatValue(input.TTL))
}

func detailFloat(detail *kimiUsageDetail, field string) *float64 {
	if detail == nil {
		return nil
	}
	switch field {
	case "used":
		return flexFloatValue(detail.Used)
	case "limit":
		return flexFloatValue(detail.Limit)
	case "remaining":
		return flexFloatValue(detail.Remaining)
	default:
		return nil
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func quotaFloatValue(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

func quotaInt64Ptr(value int64) *int64 { return &value }
