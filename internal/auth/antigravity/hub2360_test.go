package antigravity

import (
	"strings"
	"testing"
	"time"
)

func TestHub2390UserAgentAndChangelistFloor(t *testing.T) {
	if HubFallbackVersion != "2.39.0" {
		t.Fatalf("HubFallbackVersion = %q, want 2.39.0", HubFallbackVersion)
	}
	if got := HubChangelists["2.39.0"]; got != "1038497264" {
		t.Fatalf("HubChangelists[2.39.0] = %q, want 1038497264", got)
	}
	if got := HubChangelists["2.38.0"]; got != "1035709027" {
		t.Fatalf("HubChangelists[2.38.0] = %q, want 1035709027", got)
	}
	if got := HubChangelists["2.37.0"]; got != "1033035865" {
		t.Fatalf("HubChangelists[2.37.0] = %q, want 1033035865", got)
	}
	if got := HubChangelists["2.36.0"]; got != "1031268331" {
		t.Fatalf("HubChangelists[2.36.0] = %q, want 1031268331", got)
	}
	if got := HubChangelists["2.35.2"]; got != "1029311855" {
		t.Fatalf("HubChangelists[2.35.2] = %q, want 1029311855", got)
	}
	ua := RequestUserAgent("")
	if !strings.Contains(ua, "antigravity/hub/2.39.0") || !strings.Contains(ua, "cl=1038497264") {
		t.Fatalf("RequestUserAgent(empty) = %q, want Hub 2.39.0 with cl=1038497264", ua)
	}
}

func TestShouldOmitUserProjectHeaderTrailingDotAndAuthMode(t *testing.T) {
	cases := []struct {
		name     string
		authMode string
		url      string
		wantOmit bool
	}{
		{name: "consumer_trailing_dot_business_omits", authMode: "", url: "https://businessaicode.googleapis.com./v1alpha:fetchConfig", wantOmit: true},
		{name: "enterprise_trailing_dot_business_keeps", authMode: "business_licensed_enterprise", url: "https://businessaicode.googleapis.com./v1alpha:fetchConfig", wantOmit: false},
		{name: "enterprise_trailing_dot_cloudcode_omits", authMode: "business_licensed_enterprise", url: "https://daily-cloudcode-pa.googleapis.com./v1internal:loadCodeAssist", wantOmit: true},
		{name: "consumer_trailing_dot_aicode_keeps", authMode: "", url: "https://aicode.googleapis.com./v1alpha:fetchConfig", wantOmit: false},
		{name: "paygo_custom_proxy_omits", authMode: "business_agent_platform_paygo", url: "https://proxy.example.com/v1alpha:fetchConfig", wantOmit: true},
		{name: "consumer_custom_proxy_keeps", authMode: "", url: "https://proxy.example.com/v1alpha:fetchConfig", wantOmit: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldOmitUserProjectHeader(tc.authMode, tc.url); got != tc.wantOmit {
				t.Fatalf("ShouldOmitUserProjectHeader(%q, %q) = %v, want %v", tc.authMode, tc.url, got, tc.wantOmit)
			}
		})
	}

	if got := ResolveAuthMode(
		map[string]string{"auth_mode": "business_licensed_enterprise"},
		map[string]any{"auth_mode": "business_agent_platform_paygo"},
	); got != "business_licensed_enterprise" {
		t.Fatalf("ResolveAuthMode attribute precedence = %q, want business_licensed_enterprise", got)
	}
	if got := ResolveAuthMode(
		nil,
		map[string]any{"authMode": "business_agent_platform_paygo"},
	); got != "business_agent_platform_paygo" {
		t.Fatalf("ResolveAuthMode metadata camelCase alias = %q, want business_agent_platform_paygo", got)
	}
}

func TestAICodeCooldownPinnedInFlightGuardAndFailureTimeWindow(t *testing.T) {
	reg := NewAICodeCooldownRegistry(8)
	key := AICodeGrantKey("cred-1", "rt-1", "")
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

	guard, ok := reg.BeginExchange(key, t0)
	if !ok || guard == nil {
		t.Fatal("BeginExchange should succeed before cooldown")
	}
	// Another caller marks scope missing at t0 + 10s (failure time).
	failTime := t0.Add(10 * time.Second)
	reg.MarkScopeMissing(key, failTime)

	committed := false
	if reg.CommitExchange(guard, failTime.Add(time.Second), func() { committed = true }) {
		t.Fatal("CommitExchange must reject invalidated in-flight guard")
	}
	if committed {
		t.Fatal("onCommit must not execute when guard was invalidated")
	}
	// Exact 1h from failure time (not t0): still active at failTime + 59m59s, expired at failTime + 60m.
	if !reg.IsActive(key, failTime.Add(59*time.Minute+59*time.Second)) {
		t.Fatal("cooldown should still be active at failTime + 59m59s")
	}
	if reg.IsActive(key, failTime.Add(time.Hour)) {
		t.Fatal("cooldown should expire at exact failTime + 1h")
	}
}

func TestAICodeCooldownGenerationAndHookUnsubscribe(t *testing.T) {
	reg := NewAICodeCooldownRegistry(2)
	key := AICodeGrantKey("cred-gen", "rt-gen", "")
	t0 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	gen0 := reg.Generation(key)
	guard, ok := reg.BeginExchange(key, t0)
	if !ok || guard == nil {
		t.Fatal("BeginExchange should succeed")
	}
	var committedGen uint64
	if !reg.CommitExchange(guard, t0.Add(time.Second), func() { committedGen = guard.Generation() }) {
		t.Fatal("CommitExchange should succeed before cooldown")
	}
	if committedGen != gen0 {
		t.Fatalf("committedGen = %d, want %d", committedGen, gen0)
	}

	evicted := 0
	unsub := reg.RegisterEvictHook(func(k string) {
		if k == key {
			evicted++
		}
	})
	reg.MarkScopeMissing(key, t0.Add(2*time.Second))
	if evicted != 1 {
		t.Fatalf("evict hook calls = %d, want 1", evicted)
	}
	gen1 := reg.Generation(key)
	if gen1 <= gen0 {
		t.Fatalf("generation did not advance after MarkScopeMissing: gen0=%d gen1=%d", gen0, gen1)
	}
	// Generation stays bumped even after cooldown expires.
	if reg.IsActive(key, t0.Add(2*time.Hour)) {
		t.Fatal("cooldown should have expired after 2h")
	}
	if gotAfter := reg.Generation(key); gotAfter != gen1 {
		t.Fatalf("generation changed after cooldown expiry: got %d, want %d", gotAfter, gen1)
	}

	unsub()
	reg.MarkScopeMissing(key, t0.Add(3*time.Hour))
	if evicted != 1 {
		t.Fatalf("unsubscribed evict hook was still invoked: evicted=%d", evicted)
	}

	// Overflowing capacity advances resetGen so earlier generations still fail closed.
	genBeforeOverflow := reg.Generation(key)
	reg.MarkScopeMissing(AICodeGrantKey("c2", "r2", ""), t0.Add(4*time.Hour))
	reg.MarkScopeMissing(AICodeGrantKey("c3", "r3", ""), t0.Add(4*time.Hour))
	if gotOverflow := reg.Generation(key); gotOverflow <= genBeforeOverflow {
		t.Fatalf("generation after capacity overflow = %d, want > %d", gotOverflow, genBeforeOverflow)
	}
}

func TestHub2360HardBillingAndStrictDenialReasonUnion(t *testing.T) {
	hardBillingReasons := []string{
		"PREPAID_BALANCE_EXHAUSTED",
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
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
	}
	strictNonBillingReasons := []string{
		"TOS_VIOLATION",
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
		"USER_PROJECT_DENIED",
	}

	seen := make(map[string]struct{}, len(hardBillingReasons)+len(strictNonBillingReasons))
	for _, reason := range hardBillingReasons {
		seen[reason] = struct{}{}
		for _, candidate := range []string{reason, " " + strings.ToLower(reason) + " "} {
			if !IsHardBillingDenialReason(candidate) {
				t.Fatalf("IsHardBillingDenialReason(%q) = false, want true", candidate)
			}
			if !IsStrictAICodeDenialReason(candidate) {
				t.Fatalf("IsStrictAICodeDenialReason(%q) = false, want true", candidate)
			}
		}
	}
	for _, reason := range strictNonBillingReasons {
		seen[reason] = struct{}{}
		for _, candidate := range []string{reason, " " + strings.ToLower(reason) + " "} {
			if IsHardBillingDenialReason(candidate) {
				t.Fatalf("IsHardBillingDenialReason(%q) = true, want false", candidate)
			}
			if !IsStrictAICodeDenialReason(candidate) {
				t.Fatalf("IsStrictAICodeDenialReason(%q) = false, want true", candidate)
			}
		}
	}
	if len(seen) != 43 {
		t.Fatalf("exact strict denial union size = %d, want 43", len(seen))
	}

	nonDenialReasons := []string{
		"",
		"ACCESS_TOKEN_SCOPE_INSUFFICIENT",
		"INVALID_SCOPE",
		"LOCATION_NOT_ELIGIBLE",
		"QUOTA_EXHAUSTED",
		"RATE_LIMIT_EXCEEDED",
		"OTHER_REASON",
	}
	for _, reason := range nonDenialReasons {
		if IsHardBillingDenialReason(reason) {
			t.Fatalf("IsHardBillingDenialReason(%q) = true, want false", reason)
		}
		if IsStrictAICodeDenialReason(reason) {
			t.Fatalf("IsStrictAICodeDenialReason(%q) = true, want false", reason)
		}
	}
}
