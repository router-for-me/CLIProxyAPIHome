package home

import (
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

// ClaudeNativeToolSearchSupported evaluates a single credential before Home
// aggregates support across every credential behind the published route.
func ClaudeNativeToolSearchSupported(auth *coreauth.Auth, upstreamModel string) bool {
	return auth != nil && publication.ClaudeNativeToolSearchSupported(auth.Attributes, upstreamModel, false)
}
