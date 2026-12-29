package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth/oautherror"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/logging"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
)

// CheckPrivateProxy verifies the live owner binding before a Home-initiated
// refresh, model lookup or secondary grant can contact an upstream provider.
func (m *Manager) CheckPrivateProxy(ctx context.Context, a *Auth) error {
	if a == nil || a.OwnerUserID == nil {
		return nil
	}
	if m != nil && proxyutil.ValidSOCKS5(a.ProxyURL) {
		m.mu.RLock()
		guard, ok := m.fullResolver.(interface {
			CheckPrivateProxy(context.Context, *Auth) error
		})
		m.mu.RUnlock()
		if ok && guard.CheckPrivateProxy(ctx, a) == nil {
			return nil
		}
	}
	return errors.New("credential service temporarily unavailable")
}

// refreshCredential adapts an SDK acquisition to Home transport and diagnostics.
// A nil credential and nil error mean that no grant was consumed.
func refreshCredential(ctx context.Context, cfg *config.Config, auth *Auth, rt http.RoundTripper) (*Auth, error) {
	if auth == nil || auth.AuthKind() == AuthKindAPIKey {
		return nil, nil
	}
	if auth.OwnerUserID != nil && (rt == nil || !proxyutil.ValidSOCKS5(auth.ProxyURL)) {
		return nil, errors.New("credential service temporarily unavailable")
	}
	var client *http.Client
	if rt != nil {
		client = &http.Client{Transport: rt, Timeout: 30 * time.Second}
		if auth.OwnerUserID != nil {
			client.CheckRedirect = proxyutil.SameOriginRedirectPolicy(nil)
		}
	}
	projected := auth.policyCredential()
	antigravity := strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity")
	var identity string
	if antigravity {
		identity = AntigravitySignatureGrantIdentity(auth)
	}
	result, err := sdkauth.RefreshCredential(ctx, cfg.ProviderGrantConfig(), projected, client)
	if result.UnsupportedReason != "" {
		return auth, ErrRefreshUnsupported
	}
	if err != nil {
		if antigravity {
			var upstream *sdkauth.AntigravityGrantError
			if errors.As(err, &upstream) {
				return nil, antigravityGrantFailure(upstream)
			}
			var acquisition *sdkauth.GrantAcquisitionError
			if errors.As(err, &acquisition) {
				return nil, builtInRefreshError(auth.Provider, acquisition.Stage, acquisition.Err)
			}
			return nil, builtInRefreshError(auth.Provider, "transport", err)
		}
		err = builtInRefreshError(auth.Provider, "provider_refresh", err)
	}
	if !result.Acquired {
		return nil, err
	}
	updated := result.Auth
	auth.Metadata, auth.Attributes = updated.Metadata, updated.Attributes
	auth.CodexRefreshPatch = updated.CodexRefreshPatch
	if antigravity {
		updated.BindAntigravitySignatureGrant(identity, antigravityResolvedEnumScope(auth))
	}
	return auth, err
}

// providerRefreshError carries diagnostics returned by a built-in provider.
type providerRefreshError struct {
	provider   string
	diagnostic string
	cause      error
}

func (e *providerRefreshError) Error() string {
	if e == nil {
		return ""
	}
	type upstreamResponseError interface {
		ResponseBody() []byte
	}
	var upstream upstreamResponseError
	if errors.As(e.cause, &upstream) && upstream != nil {
		return string(upstream.ResponseBody())
	}
	return e.diagnostic
}

func (e *providerRefreshError) StatusCode() int {
	return http.StatusServiceUnavailable
}

func (e *providerRefreshError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *providerRefreshError) Diagnostic() string {
	if e == nil {
		return ""
	}
	return e.diagnostic
}

// builtInRefreshError preserves diagnostics emitted by built-in provider
// clients, including transport and response-read failures.
func builtInRefreshError(provider, stage string, errRefresh error) error {
	if errRefresh == nil {
		return nil
	}
	if errors.Is(errRefresh, context.Canceled) {
		return errRefresh
	}
	var existing *providerRefreshError
	if errors.As(errRefresh, &existing) && existing != nil {
		return errRefresh
	}
	diagnostic := logging.SafeErrorDiagnostic(errRefresh)
	type diagnosticError interface {
		Diagnostic() string
	}
	var upstream diagnosticError
	if errors.As(errRefresh, &upstream) && upstream != nil {
		if upstreamDiagnostic := strings.TrimSpace(upstream.Diagnostic()); upstreamDiagnostic != "" {
			diagnostic = upstreamDiagnostic
		}
	}
	provider = strings.TrimSpace(provider)
	stage = strings.TrimSpace(stage)
	prefix := provider + " refresh failed"
	if provider == "" {
		prefix = "credential refresh failed"
	}
	if stage != "" {
		prefix += ": stage=" + stage
	}
	return &providerRefreshError{
		provider:   provider,
		diagnostic: fmt.Sprintf("%s err=%s", prefix, diagnostic),
		cause:      errRefresh,
	}
}

// antigravityOAuthRefreshError classifies terminal OAuth failures while
// preserving the upstream response diagnostics. Transient HTTP 408 (Request Timeout)
// and HTTP 429 (Too Many Requests) responses are never classified as terminal
// invalid_grant/unauthorized errors regardless of response body.
func antigravityOAuthRefreshError(statusCode int, body []byte) error {
	return antigravityGrantFailure(sdkauth.NewAntigravityGrantError(statusCode, nil, body, http.StatusText(statusCode)))
}
func antigravityGrantFailure(grant *sdkauth.AntigravityGrantError) error {
	upstream := oautherror.NewResponseError(grant.Status, grant.Body)
	cause := errors.Join(grant, upstream)
	if sdk.IsTerminalCredentialRefresh(&sdk.Auth{Provider: "antigravity"}, grant) {
		cause = errors.Join(newUnauthorizedRefreshError(), cause)
	}
	return builtInRefreshError("antigravity", "upstream_response", cause)
}

// isTerminalOAuthRefreshDescription recognizes explicit expired or revoked
// refresh-token descriptions returned by OAuth providers.
func isTerminalOAuthRefreshDescription(description string) bool {
	normalized := strings.ToLower(strings.TrimSpace(description))
	normalized = strings.NewReplacer("_", " ", "-", " ").Replace(normalized)
	normalized = strings.Join(strings.Fields(normalized), " ")
	if normalized == "" {
		return false
	}
	for _, signal := range []string{
		"token has been expired or revoked",
		"refresh token has expired",
		"refresh token is expired",
		"refresh token expired",
		"refresh token has been revoked",
		"refresh token is revoked",
		"refresh token revoked",
		"refresh token has been reused",
		"refresh token is reused",
		"refresh token reused",
	} {
		if strings.Contains(normalized, signal) {
			return true
		}
	}
	return false
}

const (
	AntigravitySignatureGrantScopeMetadataKey       = sdk.AntigravitySignatureGrantScopeMetadataKey
	AntigravitySignatureGrantBindingMetadataKey     = sdk.AntigravitySignatureGrantBindingMetadataKey
	AntigravitySignatureGrantHomeBindingMetadataKey = sdk.AntigravitySignatureGrantHomeBindingMetadataKey
)

var antigravityEnumScopeResolver atomic.Pointer[func(*Auth) string]

// RegisterAntigravityEnumScopeResolver registers the Home enum scope resolver
// used to align Antigravity signature cache grants with Home's enum scope.
func RegisterAntigravityEnumScopeResolver(fn func(*Auth) string) {
	if fn == nil {
		antigravityEnumScopeResolver.Store(nil)
		return
	}
	antigravityEnumScopeResolver.Store(&fn)
}

func antigravityResolvedEnumScope(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if resolverPtr := antigravityEnumScopeResolver.Load(); resolverPtr != nil && *resolverPtr != nil {
		return strings.TrimSpace((*resolverPtr)(auth))
	}
	return ""
}

// AntigravitySignatureGrantIdentity uses Home's model enumeration scope even
// on the authoritative row, where both tokens are present.
func AntigravitySignatureGrantIdentity(auth *Auth) string {
	if auth == nil {
		return ""
	}
	view := auth.AntigravityCredential()
	return view.AntigravitySignatureGrant(antigravityResolvedEnumScope(auth)).Identity
}

// metaStringValue handles a meta string value.
func metaStringValue(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	if v, ok := meta[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
