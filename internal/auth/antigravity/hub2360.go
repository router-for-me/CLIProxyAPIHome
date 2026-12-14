package antigravity

import (
	"net/url"
	"strings"
)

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
