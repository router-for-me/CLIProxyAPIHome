package get

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPIHome/internal/access"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	homeerrors "github.com/router-for-me/CLIProxyAPIHome/internal/errors"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/logging"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/dispatch"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var errRuntimeNotReady = errors.New("runtime not ready")

// handleDefault handles a default.
func handleDefault(ctx context.Context, env dispatch.Env, args []string) dispatch.Reply {
	// Validate request inputs before mutating persisted state.
	if env.Runtime == nil {
		return dispatch.BulkString([]byte(buildErrorJSON(homeerrors.MessageRuntimeNotReady)))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) != 2 {
		return dispatch.BulkString([]byte(buildErrorJSON(homeerrors.MessageWrongNumberOfArgumentsGet)))
	}

	jsonArg := strings.TrimSpace(args[1])
	if !looksLikeJSONObject(jsonArg) {
		value, found, errGet := env.Runtime.KVGet(ctx, args[1])
		if errGet != nil {
			return dispatch.Err(errGet.Error())
		}
		if !found {
			return dispatch.BulkString(nil)
		}
		return dispatch.BulkString(value)
	}
	if jsonArg == "" || !gjson.Valid(jsonArg) {
		return dispatch.BulkString([]byte(buildErrorJSON(homeerrors.MessageInvalidRequestJSON)))
	}
	typeValue := strings.ToLower(strings.TrimSpace(gjson.Get(jsonArg, "type").String()))

	switch typeValue {
	case "models", "local-plugin-dispatch":
		return handleDefaultModels(ctx, env, jsonArg)
	case "refresh":
		return handleDefaultRefresh(ctx, env, jsonArg)
	case "aicode-token":
		return handleDefaultAICodeToken(ctx, env, jsonArg)
	default:
		return dispatch.BulkString([]byte(buildErrorJSON(homeerrors.MessageUnsupportedType)))
	}
}

// handleDefaultModels authenticates the downstream client and returns the models payload.
func handleDefaultModels(ctx context.Context, env dispatch.Env, jsonArg string) dispatch.Reply {
	ctx = cluster.WithAPIKeyRequestCache(ctx)
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/", nil)
	if errReq != nil {
		return dispatch.BulkString([]byte(buildErrorJSON(errReq.Error())))
	}
	req.Header = parseHeaders(jsonArg)
	query := parseQuery(jsonArg)
	req.URL.RawQuery = query.Encode()

	authResult, authErr := env.Runtime.AuthenticateHTTPRequest(ctx, req)
	if authErr != nil {
		return dispatch.BulkString([]byte(buildAuthErrorJSON(authErr)))
	}
	if authResult == nil || strings.TrimSpace(authResult.Principal) == "" {
		return dispatch.BulkString([]byte(buildAuthErrorJSON(access.NewInvalidCredentialError())))
	}
	policy, errPolicy := env.Runtime.ModelAccessForAPIKey(ctx, authResult.Principal)
	if errPolicy != nil {
		return dispatch.BulkString([]byte(buildAuthErrorJSON(access.NewInternalAuthError("Model access service error", errPolicy))))
	}

	if strings.EqualFold(strings.TrimSpace(gjson.Get(jsonArg, "type").String()), "local-plugin-dispatch") {
		return handleLocalExecutorDispatch(ctx, env, policy, authResult, gjson.Get(jsonArg, "model").String())
	}
	routes, _, errRoutes := env.Runtime.LocalExecutorRoutes(ctx, "")
	if errRoutes != nil {
		return dispatch.BulkString([]byte(buildErrorJSON(homeerrors.MessageError)))
	}
	payload, errBuild := buildModelsJSON(env, policy, routes, query.Get("client_version") == "pi")
	if errBuild != nil {
		return dispatch.BulkString([]byte(buildErrorJSON(errBuild.Error())))
	}
	return dispatch.BulkString([]byte(payload))
}

// handleDefaultRefresh handles a refresh.
func handleDefaultRefresh(ctx context.Context, env dispatch.Env, jsonArg string) dispatch.Reply {
	authIndex := strings.TrimSpace(gjson.Get(jsonArg, "auth_index").String())
	if authIndex == "" {
		return dispatch.BulkString([]byte(buildErrorJSON(homeerrors.MessageMissingAuthIndex)))
	}

	observedAccessTokenSHA256 := strings.TrimSpace(gjson.Get(jsonArg, "access_token_sha256").String())
	payload, errRefresh := env.Runtime.RefreshNowObserved(ctx, authIndex, observedAccessTokenSHA256)
	if errRefresh != nil {
		return dispatch.BulkString([]byte(buildRefreshErrorJSON(errRefresh)))
	}
	if len(payload) == 0 {
		return dispatch.BulkString([]byte(buildErrorJSON(homeerrors.MessageAuthNotFound)))
	}
	return dispatch.BulkString(payload)
}

// handleDefaultAICodeToken mints or returns a cached downscoped auth/aicode
// access token for an Antigravity credential without exposing refresh tokens.
func handleDefaultAICodeToken(ctx context.Context, env dispatch.Env, jsonArg string) dispatch.Reply {
	authIndex := strings.TrimSpace(gjson.Get(jsonArg, "auth_index").String())
	if authIndex == "" {
		return dispatch.BulkString([]byte(buildErrorJSON(homeerrors.MessageMissingAuthIndex)))
	}

	grantScope := strings.TrimSpace(gjson.Get(jsonArg, "grant_scope").String())
	observedAccessTokenSHA256 := strings.TrimSpace(gjson.Get(jsonArg, "access_token_sha256").String())
	forceRefresh := gjson.Get(jsonArg, "force_refresh").Bool()
	rejectedAICodeTokenSHA256 := strings.TrimSpace(gjson.Get(jsonArg, "rejected_aicode_token_sha256").String())
	result, errMint := env.Runtime.MintAntigravityAICodeTokenWithForceRefresh(ctx, authIndex, grantScope, observedAccessTokenSHA256, forceRefresh, rejectedAICodeTokenSHA256)
	if errMint != nil {
		return dispatch.BulkString([]byte(buildAICodeTokenErrorJSON(errMint)))
	}
	if strings.TrimSpace(result.AccessToken) == "" || result.ExpiresIn <= 0 {
		return dispatch.BulkString([]byte(buildAICodeTokenErrorJSON(home.ErrInvalidAntigravityAICodeToken)))
	}
	if strings.TrimSpace(result.Scope) == "" {
		return dispatch.BulkString([]byte(buildAICodeTokenErrorJSON(home.ErrAntigravityAICodeScopeInsufficient)))
	}
	if strings.TrimSpace(result.VerifiedGrantScope) == "" && strings.TrimSpace(result.VerifiedAccessTokenSHA256) == "" {
		return dispatch.BulkString([]byte(buildTypedErrorJSON("refresh_temporarily_unavailable", "aicode token mint temporarily unavailable", "", nil)))
	}

	payload := struct {
		AccessToken               string `json:"access_token"`
		ExpiresIn                 int    `json:"expires_in"`
		Scope                     string `json:"scope"`
		VerifiedGrantScope        string `json:"verified_grant_scope,omitempty"`
		VerifiedAccessTokenSHA256 string `json:"verified_access_token_sha256,omitempty"`
	}{
		AccessToken:               result.AccessToken,
		ExpiresIn:                 result.ExpiresIn,
		Scope:                     result.Scope,
		VerifiedGrantScope:        result.VerifiedGrantScope,
		VerifiedAccessTokenSHA256: result.VerifiedAccessTokenSHA256,
	}
	raw, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return dispatch.BulkString([]byte(buildTypedErrorJSON("refresh_temporarily_unavailable", "aicode token mint temporarily unavailable", "", nil)))
	}
	return dispatch.SensitiveBulkString(raw)
}

func buildAICodeTokenErrorJSON(errMint error) string {
	switch {
	case errors.Is(errMint, home.ErrAntigravityAICodeScopeInsufficient):
		return buildTypedErrorJSON("scope_insufficient", "credential lacks auth/aicode scope", "", nil)
	case errors.Is(errMint, home.ErrInvalidAntigravityAICodeToken):
		return buildTypedErrorJSON("invalid_aicode_token", home.ErrInvalidAntigravityAICodeToken.Error(), "", nil)
	case errors.Is(errMint, home.ErrAntigravityAICodePolicyDenied):
		return buildTypedErrorJSON("aicode_policy_denied", home.ErrAntigravityAICodePolicyDenied.Error(), "", nil)
	case errors.Is(errMint, home.ErrAntigravityAICodeAuthMismatch):
		return buildTypedErrorJSON("auth_mismatch", "credential replaced; re-dispatch required", "", nil)
	case errors.Is(errMint, home.ErrAntigravityAICodeAuthNotFound):
		return buildTypedErrorJSON("auth_not_found", "credential not found", "", nil)
	default:
		return buildTypedErrorJSON("refresh_temporarily_unavailable", "aicode token mint temporarily unavailable", "", nil)
	}
}

func buildRefreshErrorJSON(errRefresh error) string {
	var authErr *coreauth.Error
	if errors.As(errRefresh, &authErr) && authErr != nil {
		errorType := strings.TrimSpace(authErr.Code)
		if errorType == "" {
			errorType = "error"
		}
		message := strings.TrimSpace(authErr.Message)
		if message == "" {
			message = "credential refresh failed"
		}
		return buildTypedErrorJSON(errorType, message, logging.SafeDiagnosticForLog(authErr.Diagnostic), authErr.Upstream)
	}
	if errRefresh != nil && strings.Contains(strings.ToLower(errRefresh.Error()), "auth not found") {
		return buildTypedErrorJSON("auth_not_found", "credential not found", "", nil)
	}
	return buildTypedErrorJSON("refresh_temporarily_unavailable", "credential refresh temporarily unavailable", "", nil)
}

func buildTypedErrorJSON(errorType, message, diagnostic string, upstream *coreauth.UpstreamResponse) string {
	payload := struct {
		Error struct {
			Type       string                     `json:"type"`
			Message    string                     `json:"message"`
			Diagnostic string                     `json:"diagnostic,omitempty"`
			Upstream   *coreauth.UpstreamResponse `json:"upstream,omitempty"`
		} `json:"error"`
	}{}
	payload.Error.Type = errorType
	payload.Error.Message = message
	payload.Error.Diagnostic = diagnostic
	payload.Error.Upstream = upstream
	raw, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return `{"error":{"type":"error","message":"credential refresh failed"}}`
	}
	return string(raw)
}

func looksLikeJSONObject(value string) bool {
	value = strings.TrimSpace(value)
	return len(value) >= 2 && value[0] == '{' && value[len(value)-1] == '}'
}

// buildAuthErrorJSON renders an access error as the standard {error:{type,message}} envelope,
// preserving the structured access error code (e.g. no_credentials, invalid_credential) so the
// downstream proxy can map it to the correct HTTP status.
func buildAuthErrorJSON(authErr *access.AuthError) string {
	errorType := string(access.AuthErrorCodeInternal)
	message := "authentication error"
	if authErr != nil {
		if code := strings.TrimSpace(string(authErr.Code)); code != "" {
			errorType = code
		}
		if msg := strings.TrimSpace(authErr.Message); msg != "" {
			message = msg
		}
	}
	out := "{}"
	out, _ = sjson.Set(out, "error.type", errorType)
	out, _ = sjson.Set(out, "error.message", message)
	return out
}

// buildErrorJSON builds a error json.
func buildErrorJSON(message string) string {
	errorType, errorMessage := homeerrors.SplitRedisErrorMessage(message)
	out := "{}"
	out, _ = sjson.Set(out, "error.type", errorType)
	out, _ = sjson.Set(out, "error.message", errorMessage)
	return out
}
