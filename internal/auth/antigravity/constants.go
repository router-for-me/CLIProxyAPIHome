// Package antigravity provides the minimal constants needed to refresh Antigravity credentials.
package antigravity

const (
	ClientID     = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	ClientSecret = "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"

	// AICodeScope is the OAuth scope required for downscoped aicode.googleapis.com tokens.
	AICodeScope = "https://www.googleapis.com/auth/aicode"
)

// Scopes defines the OAuth scopes requested during Antigravity interactive sign-in.
var Scopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	AICodeScope,
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
}
