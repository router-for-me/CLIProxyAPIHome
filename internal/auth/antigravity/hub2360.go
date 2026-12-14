package antigravity

import (
	"strings"

	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

// Home reports monetization denial as an account policy failure.
func IsHardBillingDenialReason(raw string) bool {
	return !strings.EqualFold(strings.TrimSpace(raw), "MONETIZATION_DENIED") && sdkgrant.IsAntigravityHardBillingReason(raw)
}
