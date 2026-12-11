package auth

import (
	"context"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// sessionAffinityTransientAuthIDsKey carries manager-validated candidates that
// may be missing from the selector's pool because of cooldown or request retries.
type sessionAffinityTransientAuthIDsKey struct{}

// sessionAffinityRequestedProvidersKey carries the route's requested providers
// before per-candidate availability filtering so cross-model Antigravity
// affinity remains active even when all Antigravity candidates are temporarily
// excluded from a mixed pool.
type sessionAffinityRequestedProvidersKey struct{}

func sessionAffinityRebindFailure(err *Error) bool {
	return sdk.RebindForFailure(sdkError(err))
}

func sessionAffinityQuotaBlocked(auth *Auth, model string, now time.Time) bool {
	if auth == nil {
		return true
	}
	projected := sdkSchedulingAuth(auth, now, false)
	projected.Metadata = auth.Metadata
	expires, _ := auth.ExpirationTime()
	return sdk.SessionBindingForRequest(nil, projected, model, now, sdk.SessionCredentialAvailability{RefreshBlocked: RefreshBlocksDispatch(auth), ExpiresAt: expires}) == sdk.SessionAllowRebind
}

func preserveSessionBinding(ctx context.Context, auths []*Auth, authID, model string, now time.Time) bool {
	if ids, ok := ctx.Value(sessionAffinityTransientAuthIDsKey{}).(map[string]struct{}); ok {
		_, found := ids[authID]
		return found
	}
	for _, auth := range auths {
		if auth != nil && auth.ID == authID {
			return !sessionAffinityQuotaBlocked(auth, model, now)
		}
	}
	return false
}
