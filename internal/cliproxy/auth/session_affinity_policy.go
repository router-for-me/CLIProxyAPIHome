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
	// Refresh acquisition blocks are temporary; expiry and authentication
	// failures still permit permanent rebinding.
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
		return true
	}
	if expiresAt, ok := auth.ExpirationTime(); ok && !expiresAt.IsZero() && !expiresAt.After(now) {
		return true
	}
	if RefreshBlocksDispatch(auth) && sessionAffinityRebindFailure(auth.LastError) {
		return true
	}
	projected := sdkSchedulingAuth(auth, now, false)
	deadline := auth.NextRetryAfter
	if state := auth.ModelStates[model]; state != nil {
		deadline = state.NextRetryAfter
	}
	if len(auth.CredentialCooldowns) == 0 && !deadline.IsZero() && !deadline.After(now) {
		if blocked, _, _ := sdk.ModelAvailability(projected, model, now); !blocked {
			return false
		}
	}
	return sdk.SessionQuotaBlocked(projected, model, now)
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
