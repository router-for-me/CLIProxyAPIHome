package auth

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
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
	"github.com/router-for-me/CLIProxyAPIHome/internal/util"
)

// refreshCredential refreshes auth metadata when a refresh token or Meta DCA token is present.
// It is best-effort: providers that do not support refresh are treated as no-op.
func refreshCredential(ctx context.Context, cfg *config.Config, auth *Auth, rt http.RoundTripper) (*Auth, error) {
	// Resolve credential context before calling upstream OAuth services.
	if auth == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	projected := providerCredential(auth)
	sdkCfg := cfg.ProviderGrantConfig()
	client := credentialHTTPClient(rt)
	var updated *sdk.Auth
	var err error
	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "codex":
		return refreshCodex(ctx, cfg, auth, rt)
	case "antigravity":
		return refreshAntigravity(ctx, cfg, auth, rt)
	case "claude":
		updated, err = sdkauth.RefreshClaude(ctx, sdkCfg, projected, client, nil)
	case "kimi", "kimi-ai":
		updated, err = sdkauth.RefreshKimi(ctx, sdkCfg, projected, client)
	case "xai":
		updated, err = sdkauth.RefreshXAI(ctx, sdkCfg, projected, client)
	case "meta":
		grant := sdkauth.MetaDCAToken(projected)
		if grant == "" {
			return auth, nil
		}
		updated, err = sdkauth.RefreshMeta(ctx, sdkCfg, projected, grant, client)
	case "copilot":
		if client == nil {
			var proxy config.SDKConfig
			if cfg != nil {
				proxy = cfg.SDKConfig
			}
			if auth.ProxyURL != "" {
				proxy.ProxyURL = auth.ProxyURL
			}
			client = util.SetProxy(&proxy, &http.Client{Timeout: 30 * time.Second})
		}
		updated, err = sdkauth.RefreshCopilot(ctx, client, projected, metaStringValue(auth.Metadata, "refresh_token"))
	default:
		return auth, nil
	}
	if err != nil {
		return nil, builtInRefreshError(auth.Provider, "provider_refresh", err)
	}
	return applyProviderCredential(auth, updated), nil
}

// refreshCodex refreshes a codex.
func refreshCodex(ctx context.Context, cfg *config.Config, auth *Auth, rt http.RoundTripper) (*Auth, error) {
	projected := providerCredential(auth)
	client := sdkauth.NewCodexGrantClient(cfg.ProviderGrantConfig(), auth.ProxyURL, credentialHTTPClient(rt))
	acquired, err := sdkauth.RefreshCodexGrants(ctx, client, projected, time.Now())
	if err != nil {
		failure := builtInRefreshError("codex", "provider_refresh", err)
		if acquired {
			return applyProviderCredential(auth, projected), failure
		}
		return nil, failure
	}
	delete(projected.Metadata, sdkauth.CodexRefreshOutcomeMetadataKey)
	return applyProviderCredential(auth, projected), nil
}

func credentialHTTPClient(rt http.RoundTripper) *http.Client {
	if rt == nil {
		return nil
	}
	return &http.Client{Transport: rt, Timeout: 30 * time.Second}
}

func providerCredential(auth *Auth) *sdk.Auth {
	projected := auth.policyCredential()
	projected.ID, projected.Index, projected.ProxyURL, projected.Prefix = auth.ID, auth.Index, auth.ProxyURL, auth.Prefix
	return projected
}

func applyProviderCredential(auth *Auth, updated *sdk.Auth) *Auth {
	auth.Metadata = updated.Metadata
	auth.Attributes = updated.Attributes
	return auth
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

// newAntigravityOAuthRefreshHTTPClient creates an isolated per-refresh HTTP/1.1
// no-ALPN client for oauth2.googleapis.com/token, matching native Hub 2.36.0.
// Custom non-*http.Transport RoundTrippers (including test stubs) are preserved.
func newAntigravityOAuthRefreshHTTPClient(rt http.RoundTripper) (*http.Client, func()) {
	client := &http.Client{Timeout: 30 * time.Second}
	cleanup := func() {}
	var base *http.Transport
	switch transport := rt.(type) {
	case nil:
		if defaultTransport, okDefault := http.DefaultTransport.(*http.Transport); okDefault && defaultTransport != nil {
			base = defaultTransport
		} else if http.DefaultTransport != nil {
			return client, cleanup
		}
	case *http.Transport:
		if transport != nil {
			base = transport
		} else if defaultTransport, okDefault := http.DefaultTransport.(*http.Transport); okDefault && defaultTransport != nil {
			base = defaultTransport
		} else if http.DefaultTransport != nil {
			return client, cleanup
		}
	default:
		client.Transport = rt
		return client, cleanup
	}
	var owned *http.Transport
	if base != nil {
		owned = base.Clone()
	} else {
		owned = &http.Transport{}
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	owned.Protocols = &protocols
	owned.ForceAttemptHTTP2 = false
	owned.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if owned.TLSClientConfig != nil {
		owned.TLSClientConfig = owned.TLSClientConfig.Clone()
	} else {
		owned.TLSClientConfig = &tls.Config{}
	}
	owned.TLSClientConfig.NextProtos = nil
	owned.MaxIdleConnsPerHost = -1
	client.Transport = owned
	cleanup = owned.CloseIdleConnections
	return client, cleanup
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

// refreshAntigravity refreshes an antigravity.
func refreshAntigravity(ctx context.Context, cfg *config.Config, auth *Auth, rt http.RoundTripper) (*Auth, error) {
	// Resolve credential context before calling upstream OAuth services.
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, nil
	}

	if rt == nil {
		var proxy config.SDKConfig
		if cfg != nil {
			proxy = cfg.SDKConfig
		}
		if auth.ProxyURL != "" {
			proxy.ProxyURL = auth.ProxyURL
		}
		if proxy.ProxyURL != "" {
			rt = util.SetProxy(&proxy, &http.Client{}).Transport
		}
	}
	client, cleanup := newAntigravityOAuthRefreshHTTPClient(rt)
	defer cleanup()
	grant, err := sdkauth.ExchangeAntigravityGrant(ctx, client, refreshToken, time.Now)
	if err != nil {
		var upstream *sdkauth.AntigravityGrantError
		if errors.As(err, &upstream) {
			return nil, antigravityGrantFailure(upstream)
		}
		var acquisition *sdkauth.GrantAcquisitionError
		if errors.As(err, &acquisition) {
			return nil, builtInRefreshError("antigravity", acquisition.Stage, acquisition.Err)
		}
		return nil, builtInRefreshError("antigravity", "transport", err)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	grantIdentity := AntigravitySignatureGrantIdentity(auth)
	if !antigravityHasValidSignatureGrant(auth) {
		delete(auth.Metadata, AntigravitySignatureGrantScopeMetadataKey)
		delete(auth.Metadata, AntigravitySignatureGrantHomeBindingMetadataKey)
	} else if grantIdentity != "" {
		auth.Metadata[AntigravitySignatureGrantScopeMetadataKey] = grantIdentity
	}
	sdkauth.ApplyAntigravityGrant(auth.Metadata, grant)
	updatedBinding := AntigravitySignatureGrantBinding(auth)
	if retained := strings.TrimSpace(metaStringValue(auth.Metadata, AntigravitySignatureGrantScopeMetadataKey)); retained != "" {
		auth.Metadata[AntigravitySignatureGrantBindingMetadataKey] = updatedBinding
	} else if grantIdentity != "" {
		auth.Metadata[AntigravitySignatureGrantScopeMetadataKey] = grantIdentity
		auth.Metadata[AntigravitySignatureGrantBindingMetadataKey] = updatedBinding
	}
	if homeBinding := AntigravitySignatureGrantHomeBinding(antigravityResolvedEnumScope(auth)); homeBinding != "" && strings.TrimSpace(metaStringValue(auth.Metadata, AntigravitySignatureGrantScopeMetadataKey)) != "" {
		auth.Metadata[AntigravitySignatureGrantHomeBindingMetadataKey] = homeBinding
	} else {
		delete(auth.Metadata, AntigravitySignatureGrantHomeBindingMetadataKey)
	}
	return auth, nil
}

const (
	// AntigravitySignatureGrantScopeMetadataKey stores the retained Antigravity signature cache grant identity.
	AntigravitySignatureGrantScopeMetadataKey = "cpa_signature_cache_grant"
	// AntigravitySignatureGrantBindingMetadataKey binds the retained signature grant to the current token pair.
	AntigravitySignatureGrantBindingMetadataKey = "cpa_signature_cache_grant_binding"
	// AntigravitySignatureGrantHomeBindingMetadataKey binds the retained signature grant to the current Home enum scope.
	AntigravitySignatureGrantHomeBindingMetadataKey = "cpa_signature_cache_grant_home_binding"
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

// AntigravitySignatureGrantFromEnumScope derives the canonical Home signature
// cache grant identity from an Antigravity model enum scope.
func AntigravitySignatureGrantFromEnumScope(enumScope string) string {
	enumScope = strings.TrimSpace(enumScope)
	if enumScope == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(enumScope))
	return "home-grant:" + hex.EncodeToString(digest[:8])
}

// AntigravitySignatureGrantHomeBinding binds a retained signature grant to the
// current Antigravity model enum scope so older Home nodes that forward DB
// metadata after stripping refresh_token stay aligned across refresh_token rotations.
func AntigravitySignatureGrantHomeBinding(enumScope string) string {
	enumScope = strings.TrimSpace(enumScope)
	if enumScope == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(enumScope))
	return "home-bind:" + hex.EncodeToString(digest[:8])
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

// AntigravitySignatureGrantBinding computes the token-pair binding hash for an Antigravity credential.
func AntigravitySignatureGrantBinding(auth *Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	refresh := strings.TrimSpace(metaStringValue(auth.Metadata, "refresh_token"))
	access := strings.TrimSpace(metaStringValue(auth.Metadata, "access_token"))
	if refresh == "" && access == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(refresh + "\x00" + access))
	return "grant:" + hex.EncodeToString(digest[:8])
}

func antigravityHasValidSignatureGrant(auth *Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	retained := strings.TrimSpace(metaStringValue(auth.Metadata, AntigravitySignatureGrantScopeMetadataKey))
	if retained == "" {
		return false
	}
	tokenBinding := AntigravitySignatureGrantBinding(auth)
	if tokenBinding == "" {
		return false
	}
	binding := strings.TrimSpace(metaStringValue(auth.Metadata, AntigravitySignatureGrantBindingMetadataKey))
	if binding != "" && binding == tokenBinding {
		return true
	}
	homeBinding := strings.TrimSpace(metaStringValue(auth.Metadata, AntigravitySignatureGrantHomeBindingMetadataKey))
	if homeBinding != "" {
		if expected := AntigravitySignatureGrantHomeBinding(antigravityResolvedEnumScope(auth)); expected != "" && homeBinding == expected {
			return true
		}
	}
	return false
}

// AntigravitySignatureGrantIdentity returns the bound signature grant identity,
// otherwise derives it from Home's Antigravity model enum scope when available,
// and finally falls back to the current token binding.
func AntigravitySignatureGrantIdentity(auth *Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	binding := AntigravitySignatureGrantBinding(auth)
	if binding == "" {
		return ""
	}
	if antigravityHasValidSignatureGrant(auth) {
		return strings.TrimSpace(metaStringValue(auth.Metadata, AntigravitySignatureGrantScopeMetadataKey))
	}
	if homeGrant := AntigravitySignatureGrantFromEnumScope(antigravityResolvedEnumScope(auth)); homeGrant != "" {
		return homeGrant
	}
	return binding
}

func extractMetaDCAToken(auth *Auth) string {
	if auth == nil {
		return ""
	}
	return sdkauth.MetaDCAToken(providerCredential(auth))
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
