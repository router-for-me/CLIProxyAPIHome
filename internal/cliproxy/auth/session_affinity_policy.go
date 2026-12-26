package auth

import (
	"context"
	"net/http"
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

func sessionAffinityQuotaBlocked(ctx context.Context, auth *Auth, model string, now time.Time, headers ...http.Header) bool {
	if auth == nil {
		return true
	}
	projected := sdkSchedulingAuth(auth, now, false)
	projected.Metadata = auth.Metadata
	availability := sdk.SessionCredentialAvailability{RefreshBlocked: RefreshBlocksDispatch(auth)}
	if auth.RuntimeProjection {
		availability.ExpiresAt = auth.RuntimeSessionExpiry.ForRequest(ctx, headers...)
	} else if !sdk.IsCodexUseSIWC(projected) && !projected.HasAccessToken() {
		availability.ExpiresAt, _ = auth.ExpirationTime()
	}
	return sdk.SessionBindingForRequest(ctx, projected, model, now, availability, headers...) == sdk.SessionAllowRebind
}

func preserveSessionBinding(ctx context.Context, auths []*Auth, authID, model string, now time.Time, headers ...http.Header) bool {
	if ids, ok := ctx.Value(sessionAffinityTransientAuthIDsKey{}).(map[string]struct{}); ok {
		_, found := ids[authID]
		return found
	}
	for _, auth := range auths {
		if auth != nil && auth.ID == authID {
			return !sessionAffinityQuotaBlocked(ctx, auth, model, now, headers...)
		}
	}
	return false
}
