package auth

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	copilotauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	claudeauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/claude"
	codexauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/codex"
	kimiauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/kimi"
	metaauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/meta"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth/oautherror"
	xaiauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/logging"
	"github.com/router-for-me/CLIProxyAPIHome/internal/util"
	log "github.com/sirupsen/logrus"
)

// refreshCredential refreshes auth metadata when a refresh token or Meta DCA token is present.
// It is best-effort: providers that do not support refresh are treated as no-op.
func refreshCredential(ctx context.Context, cfg *config.Config, auth *Auth, rt http.RoundTripper) (*Auth, error) {
	// Resolve credential context before calling upstream OAuth services.
	if auth == nil {
		return nil, nil
	}
	if auth.AuthKind() == AuthKindAPIKey {
		return auth, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	switch provider {
	case "codex":
		return refreshCodex(ctx, cfg, auth)
	case "claude":
		return refreshClaude(ctx, cfg, auth)
	case "kimi", "kimi-ai":
		return refreshKimi(ctx, cfg, auth)
	case "antigravity":
		return refreshAntigravity(ctx, cfg, auth, rt)
	case "xai":
		return refreshXAI(ctx, cfg, auth)
	case "meta":
		return refreshMeta(ctx, cfg, auth)
	case "copilot":
		return refreshCopilot(ctx, cfg, auth, rt)
	default:
		return auth, nil
	}
}

// refreshCodex refreshes a codex.
func refreshCodex(ctx context.Context, cfg *config.Config, auth *Auth) (*Auth, error) {
	// Resolve credential context before calling upstream OAuth services.
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, nil
	}

	svc := codexauth.NewCodexAuthWithProxyURL(cfg, auth.ProxyURL)
	td, err := svc.RefreshTokensWithRetry(ctx, refreshToken, 3)
	if err != nil {
		return nil, builtInRefreshError("codex", "provider_refresh", err)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	// Keep the model tier synchronized with refreshed subscription claims.
	if claims, errParse := codexauth.ParseJWTToken(td.IDToken); errParse == nil && claims != nil {
		if planType := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); planType != "" {
			if auth.Attributes == nil {
				auth.Attributes = make(map[string]string)
			}
			auth.Attributes["plan_type"] = planType
		}
	}
	delete(auth.Metadata, codexauth.RefreshOutcomeMetadataKey)
	auth.Metadata["id_token"] = td.IDToken
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.AccountID != "" {
		auth.Metadata["account_id"] = td.AccountID
	}
	auth.Metadata["email"] = td.Email
	auth.Metadata["expired"] = td.Expire
	auth.Metadata["type"] = "codex"
	auth.Metadata["last_refresh"] = time.Now().Format(time.RFC3339)
	return auth, nil
}

// refreshClaude refreshes a claude.
func refreshClaude(ctx context.Context, cfg *config.Config, auth *Auth) (*Auth, error) {
	// Resolve credential context before calling upstream OAuth services.
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, nil
	}
	svc := claudeauth.NewClaudeAuthWithProxyURL(cfg, auth.ProxyURL)
	td, err := svc.RefreshTokensWithRetry(ctx, refreshToken, 3)
	if err != nil {
		return nil, builtInRefreshError("claude", "provider_refresh", err)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	auth.Metadata["email"] = td.Email
	auth.Metadata["expired"] = td.Expire
	auth.Metadata["type"] = "claude"
	auth.Metadata["last_refresh"] = time.Now().Format(time.RFC3339)
	return auth, nil
}

// refreshKimi refreshes a kimi.
func refreshKimi(ctx context.Context, cfg *config.Config, auth *Auth) (*Auth, error) {
	// Resolve credential context before calling upstream OAuth services.
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if strings.TrimSpace(refreshToken) == "" {
		return auth, nil
	}
	domain := kimiauth.ResolveKimiDomain(auth.Provider, auth.Attributes, auth.Metadata)
	client := kimiauth.NewDeviceFlowClientWithDeviceIDAndProxyURL(cfg, resolveKimiDeviceID(auth), auth.ProxyURL, domain)
	td, err := client.RefreshToken(ctx, refreshToken)
	if err != nil {
		return nil, builtInRefreshError(auth.Provider, "provider_refresh", err)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.ExpiresAt > 0 {
		auth.Metadata["expired"] = time.Unix(td.ExpiresAt, 0).UTC().Format(time.RFC3339)
	}
	provider := "kimi"
	if domain == kimiauth.KimiAIDomain {
		provider = "kimi-ai"
	}
	auth.Metadata["type"] = provider
	auth.Metadata["domain"] = domain
	auth.Metadata["last_refresh"] = time.Now().Format(time.RFC3339)
	return auth, nil
}

// resolveKimiDeviceID resolves a kimi device id.
func resolveKimiDeviceID(auth *Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	if v, ok := auth.Metadata["device_id"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// providerRefreshError carries diagnostics returned by a built-in provider.
type providerRefreshError struct {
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
		diagnostic: fmt.Sprintf("%s err=%s", prefix, diagnostic),
		cause:      errRefresh,
	}
}

// antigravityOAuthRefreshError classifies terminal OAuth failures while
// preserving the upstream response diagnostics. Transient HTTP 408 (Request Timeout)
// and HTTP 429 (Too Many Requests) responses are never classified as terminal
// invalid_grant/unauthorized errors regardless of response body.
func antigravityOAuthRefreshError(statusCode int, body []byte) error {
	upstream := oautherror.NewResponseError(statusCode, body)
	code := strings.TrimSpace(upstream.OAuthError())
	if code == "" {
		code = strings.TrimSpace(upstream.Code())
	}
	cause := error(upstream)
	if statusCode != http.StatusRequestTimeout && statusCode != http.StatusTooManyRequests &&
		(strings.EqualFold(code, "invalid_grant") || isTerminalOAuthRefreshDescription(strings.Join([]string{upstream.ErrorDescription(), upstream.Message(), upstream.Detail()}, " "))) {
		cause = fmt.Errorf("%w: %w", newUnauthorizedRefreshError(), upstream)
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
	_ = cfg
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, nil
	}

	form := url.Values{}
	form.Set("client_id", antigravity.ClientID)
	form.Set("client_secret", antigravity.ClientSecret)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if errReq != nil {
		return nil, builtInRefreshError("antigravity", "request_build", errReq)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client, cleanup := newAntigravityOAuthRefreshHTTPClient(rt)
	defer cleanup()
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, builtInRefreshError("antigravity", "transport", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity refresh: response body close error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return nil, builtInRefreshError("antigravity", "response_read", errRead)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, antigravityOAuthRefreshError(resp.StatusCode, body)
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		TokenType    string `json:"token_type"`
	}
	if errUnmarshal := json.Unmarshal(body, &tokenResp); errUnmarshal != nil {
		return nil, builtInRefreshError("antigravity", "response_decode", errUnmarshal)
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
	auth.Metadata["access_token"] = tokenResp.AccessToken
	if tokenResp.RefreshToken != "" {
		auth.Metadata["refresh_token"] = tokenResp.RefreshToken
	}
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
	now := time.Now()
	auth.Metadata["expires_in"] = tokenResp.ExpiresIn
	auth.Metadata["timestamp"] = now.UnixMilli()
	auth.Metadata["expired"] = now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339)
	auth.Metadata["type"] = "antigravity"
	auth.Metadata["last_refresh"] = now.Format(time.RFC3339)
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

// refreshXAI refreshes an xAI OAuth credential.
func refreshXAI(ctx context.Context, cfg *config.Config, auth *Auth) (*Auth, error) {
	// Resolve credential context before calling upstream OAuth services.
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, nil
	}
	tokenEndpoint := metaStringValue(auth.Metadata, "token_endpoint")
	svc := xaiauth.NewXAIAuthWithProxyURL(cfg, auth.ProxyURL)
	if tokenEndpoint == "" {
		discovery, errDiscover := svc.Discover(ctx)
		if errDiscover != nil {
			return nil, builtInRefreshError("xai", "discovery", errDiscover)
		}
		tokenEndpoint = discovery.TokenEndpoint
	}
	td, errRefresh := svc.RefreshTokens(ctx, refreshToken, tokenEndpoint)
	if errRefresh != nil {
		return nil, builtInRefreshError("xai", "provider_refresh", errRefresh)
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.IDToken != "" {
		auth.Metadata["id_token"] = td.IDToken
	}
	if td.TokenType != "" {
		auth.Metadata["token_type"] = td.TokenType
	}
	if td.ExpiresIn > 0 {
		auth.Metadata["expires_in"] = td.ExpiresIn
	}
	if td.Expire != "" {
		auth.Metadata["expired"] = td.Expire
	}
	if td.Email != "" {
		auth.Metadata["email"] = td.Email
	}
	if td.Subject != "" {
		auth.Metadata["sub"] = td.Subject
	}
	auth.Metadata["token_endpoint"] = tokenEndpoint
	if _, ok := auth.Metadata["base_url"]; !ok {
		auth.Metadata["base_url"] = xaiauth.DefaultAPIBaseURL
	}
	auth.Metadata["type"] = "xai"
	auth.Metadata["auth_kind"] = "oauth"
	auth.Metadata["last_refresh"] = time.Now().Format(time.RFC3339)
	return auth, nil
}

// refreshCopilot exchanges the GitHub credential for a short-lived Copilot token.
func refreshCopilot(ctx context.Context, cfg *config.Config, auth *Auth, rt http.RoundTripper) (*Auth, error) {
	client := &http.Client{Transport: rt, Timeout: 30 * time.Second}
	if rt == nil && cfg != nil {
		sdkCfg := cfg.SDKConfig
		sdkCfg.ProxyURL = cfg.ProxyURL
		client = util.SetProxy(&sdkCfg, client)
	}
	token, errExchange := copilotauth.Exchange(ctx, client, metaStringValue(auth.Metadata, "refresh_token"))
	if errExchange != nil {
		var status copilotauth.HTTPError
		if errors.As(errExchange, &status) && status.Code == http.StatusUnauthorized {
			errExchange = fmt.Errorf("%w: %w", newUnauthorizedRefreshError(), errExchange)
		}
		return nil, builtInRefreshError(copilotauth.Provider, "token_exchange", errExchange)
	}
	base, errBase := token.API()
	if errBase != nil {
		return nil, builtInRefreshError(copilotauth.Provider, "token_endpoint", errBase)
	}
	auth.Metadata["access_token"] = token.Value
	auth.Metadata["base_url"] = base
	auth.Metadata["expired"] = time.Unix(token.ExpiresAt, 0).UTC().Format(time.RFC3339)
	if _, exists := auth.Attributes["base_url"]; exists {
		auth.Attributes["base_url"] = base
	}
	return auth, nil
}

// refreshMeta mints an LLM API key from a Meta DCA token.
func refreshMeta(ctx context.Context, cfg *config.Config, auth *Auth) (*Auth, error) {
	dcaToken := extractMetaDCAToken(auth)
	if dcaToken == "" {
		return auth, nil
	}
	svc := metaauth.NewMetaAuthWithProxyURL(cfg, auth.ProxyURL)
	minted, errMint := svc.MintAPIKey(ctx, dcaToken)
	if errMint != nil {
		return nil, errMint
	}
	if minted == nil || strings.TrimSpace(minted.APIKey) == "" {
		return nil, fmt.Errorf("meta refresh: mint API key returned empty key")
	}

	baseURL := metaStringValue(auth.Metadata, "base_url")
	if baseURL == "" && auth.Attributes != nil {
		baseURL = strings.TrimSpace(auth.Attributes["base_url"])
	}
	if mintedURL := strings.TrimSpace(minted.BaseURL); mintedURL != "" {
		baseURL = mintedURL
	}
	if baseURL == "" {
		baseURL = metaauth.DefaultAPIBaseURL
	}

	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["base_url"] = baseURL
	auth.Metadata["api_key"] = minted.APIKey
	auth.Metadata["access_token"] = minted.APIKey
	auth.Metadata["dca_token"] = dcaToken
	delete(auth.Metadata, "expired")
	if minted.UserEmail != "" {
		auth.Metadata["email"] = minted.UserEmail
	}
	if minted.UserFullName != "" {
		auth.Metadata["name"] = minted.UserFullName
	}
	auth.Metadata["type"] = "meta"
	auth.Metadata["auth_kind"] = "oauth"
	auth.Metadata["last_refresh"] = time.Now().UTC().Format(time.RFC3339)

	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["base_url"] = baseURL
	auth.Attributes["api_key"] = minted.APIKey
	auth.Attributes["access_token"] = minted.APIKey
	auth.Attributes["dca_token"] = dcaToken
	auth.Attributes["auth_kind"] = "oauth"
	return auth, nil
}

func extractMetaDCAToken(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if dca := strings.TrimSpace(auth.Attributes["dca_token"]); dca != "" {
			return dca
		}
		if access := strings.TrimSpace(auth.Attributes["access_token"]); strings.HasPrefix(access, "dca:") {
			return access
		}
	}
	if dca := metaStringValue(auth.Metadata, "dca_token"); dca != "" {
		return dca
	}
	if access := metaStringValue(auth.Metadata, "access_token"); strings.HasPrefix(access, "dca:") {
		return access
	}
	return ""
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
