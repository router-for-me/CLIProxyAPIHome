package antigravity

import (
	"fmt"
	"net/url"
	"strings"

	cpasdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

const (
	// HubFallbackVersion is the minimum Hub version floor for Hub 2.39.0 parity.
	HubFallbackVersion = "2.39.0"
	// HubPlatform matches native Antigravity Hub darwin/arm64 platform metadata.
	HubPlatform = "os_type=darwin; arch=arm64"
)

// HubChangelists maps Antigravity Hub versions to their canonical CL numbers,
// preserving historical entries alongside Hub 2.39.0 (CL 1038497264).
var HubChangelists = map[string]string{
	"2.23.0": "998057262",
	"2.24.0": "1000335682",
	"2.29.0": "1013060670",
	"2.32.1": "1021296516",
	"2.32.2": "1022991777",
	"2.33.0": "1023160026",
	"2.34.0": "1026637980",
	"2.35.0": "1028447422",
	"2.35.1": "1029194470",
	"2.35.2": "1029311855",
	"2.36.0": "1031268331",
	"2.37.0": "1033035865",
	"2.38.0": "1035709027",
	"2.39.0": "1038497264",
}

// RequestUserAgent returns the configured User-Agent when provided (normalized via
// cpasdkauth), or a Hub User-Agent enforcing at least Hub 2.39.0 / CL 1038497264
// across both default and cpadev builds.
func RequestUserAgent(configured string) string {
	ua := strings.TrimSpace(cpasdkauth.AntigravityRequestUserAgent(configured))
	if strings.TrimSpace(configured) != "" {
		return ua
	}
	version := extractHubVersion(ua)
	if compareSemver(version, HubFallbackVersion) < 0 {
		version = HubFallbackVersion
	}
	metadata := "aidev_client; " + HubPlatform
	if cl := HubChangelists[version]; cl != "" {
		metadata += "; cl=" + cl
	}
	return fmt.Sprintf("antigravity/hub/%s (%s)", version, metadata)
}

func extractHubVersion(ua string) string {
	ua = strings.TrimSpace(ua)
	lower := strings.ToLower(ua)
	for _, prefix := range []string{"antigravity/hub/", "antigravity/"} {
		if strings.HasPrefix(lower, prefix) {
			rest := ua[len(prefix):]
			if idx := strings.IndexAny(rest, " 	"); idx >= 0 {
				rest = rest[:idx]
			}
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

func compareSemver(a, b string) int {
	pa := strings.Split(strings.TrimSpace(a), ".")
	pb := strings.Split(strings.TrimSpace(b), ".")
	if len(pa) != 3 || len(pb) != 3 {
		return -1
	}
	for i := 0; i < 3; i++ {
		var na, nb int
		for _, ch := range pa[i] {
			if ch < '0' || ch > '9' {
				return -1
			}
			na = na*10 + int(ch-'0')
		}
		for _, ch := range pb[i] {
			if ch < '0' || ch > '9' {
				return -1
			}
			nb = nb*10 + int(ch-'0')
		}
		if na < nb {
			return -1
		}
		if na > nb {
			return 1
		}
	}
	return 0
}

// IsHardBillingDenialReason reports whether reason is one of Hub 2.36.0's hard
// billing/wallet exhaustion reasons (covering both *_EXCEEDED and *_EXHAUSTED spellings).
func IsHardBillingDenialReason(raw string) bool {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "PREPAID_BALANCE_EXHAUSTED",
		"PREPAID_BALANCE_EXCEEDED",
		"INSUFFICIENT_G1_CREDITS_BALANCE",
		"INSUFFICIENT_CREDITS",
		"CREDITS_EXHAUSTED",
		"FREE_TIER_LIMIT_EXCEEDED",
		"FREE_TIER_LIMIT_EXHAUSTED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
		"USER_SPEND_CAP_EXCEEDED",
		"USER_SPEND_CAP_EXHAUSTED",
		"PROJECT_SPEND_CAP_EXCEEDED",
		"PROJECT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED":
		return true
	default:
		return false
	}
}

// IsStrictAICodeDenialReason is the single authoritative strict-denial reason table
// shared across Home model probing and quota collection. Priority 1 strict denials
// always override scope errors, LOCATION_NOT_ELIGIBLE fallback, and HTTP 429 rate limits.
func IsStrictAICodeDenialReason(raw string) bool {
	if IsHardBillingDenialReason(raw) {
		return true
	}
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "TOS_VIOLATION",
		"ACCOUNT_SUSPENDED",
		"USER_DISABLED",
		"PROJECT_DISABLED",
		"AUTH_FAILED",
		"UNAUTHENTICATED",
		"AI_POLICY_REQUIRED",
		"AI_POLICY_SOFT_BLOCK_BANNER",
		"AI_POLICY_SOFT_BLOCK_CLI",
		"VALIDATION_REQUIRED",
		"UNSUPPORTED_CLIENT",
		"MONETIZATION_DENIED",
		"GEMINI_ENTERPRISE_LICENSE_NOT_VALID",
		"GEMINI_ENTERPRISE_LICENSE_REQUIRED",
		"INELIGIBLE_ACCOUNT",
		"INELIGIBLE_BYOM_DOWNGRADE",
		"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
		"BILLING_DISABLED",
		"CONSUMER_INVALID",
		"SERVICE_DISABLED",
		"API_KEY_INVALID",
		"INVALID_API_KEY",
		"ACCESS_TOKEN_EXPIRED",
		"SECURITY_POLICY_VIOLATED",
		"ACCOUNT_STATE_INVALID",
		"USER_PROJECT_DENIED":
		return true
	default:
		return false
	}
}

// NormalizeHost parses rawURL (with or without scheme), extracts the hostname without
// port, lowercases it, and strips any trailing DNS root dot so FQDN forms like
// "businessaicode.googleapis.com." match canonical Google hosts.
func NormalizeHost(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	return strings.TrimRight(host, ".")
}

// IsGoogleAPIsHost reports whether a normalized host is googleapis.com or a subdomain.
func IsGoogleAPIsHost(host string) bool {
	host = strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	return host == "googleapis.com" || strings.HasSuffix(host, ".googleapis.com")
}

// IsConsumerAICodeGoogleHost reports whether a normalized host is a consumer AICode Google host.
func IsConsumerAICodeGoogleHost(host string) bool {
	host = strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if !IsGoogleAPIsHost(host) {
		return false
	}
	switch host {
	case "aicode.googleapis.com",
		"preprod-aicode.sandbox.googleapis.com":
		return true
	}
	return strings.HasSuffix(host, "-aicode.googleapis.com") ||
		strings.HasSuffix(host, ".aicode.googleapis.com") ||
		strings.HasSuffix(host, "-aicode.sandbox.googleapis.com")
}

// IsBusinessAICodeGoogleHost reports whether a normalized host is a business AICode Google host.
func IsBusinessAICodeGoogleHost(host string) bool {
	host = strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if !IsGoogleAPIsHost(host) {
		return false
	}
	if host == "businessaicode.googleapis.com" {
		return true
	}
	return strings.HasSuffix(host, "-businessaicode.googleapis.com") ||
		strings.HasSuffix(host, ".businessaicode.googleapis.com") ||
		strings.HasSuffix(host, "-businessaicode.sandbox.googleapis.com")
}

// ShouldOmitUserProjectHeader reports whether X-Goog-User-Project must be omitted
// for the given authMode and targetURL per Hub 2.36.0 rules:
// - business_agent_platform_paygo always omits X-Goog-User-Project.
// - business_licensed_enterprise keeps it on businessaicode Google hosts and omits it on other Google hosts.
// - consumer credentials keep it on consumer aicode Google hosts and omit it on businessaicode / rep / cloudcode-pa Google hosts.
// - non-Google custom proxies preserve X-Goog-User-Project unless authMode is PAYGO.
func ShouldOmitUserProjectHeader(authMode, targetURL string) bool {
	mode := strings.ToLower(strings.TrimSpace(authMode))
	if mode == "business_agent_platform_paygo" {
		return true
	}
	host := NormalizeHost(targetURL)
	if host == "" || !IsGoogleAPIsHost(host) {
		return false
	}
	if mode == "business_licensed_enterprise" {
		return !IsBusinessAICodeGoogleHost(host)
	}
	return !IsConsumerAICodeGoogleHost(host)
}

// ResolveAuthMode extracts the canonical Antigravity auth_mode using uniform precedence
// matching CPA: Attributes["auth_mode"] -> Attributes["authMode"] -> Metadata["auth_mode"] -> Metadata["authMode"].
func ResolveAuthMode(attributes map[string]string, metadata map[string]any) string {
	if attributes != nil {
		for _, key := range []string{"auth_mode", "authMode"} {
			if v := strings.TrimSpace(attributes[key]); v != "" {
				return v
			}
		}
	}
	if metadata != nil {
		for _, key := range []string{"auth_mode", "authMode"} {
			if raw, ok := metadata[key].(string); ok {
				if v := strings.TrimSpace(raw); v != "" {
					return v
				}
			}
		}
	}
	return ""
}
