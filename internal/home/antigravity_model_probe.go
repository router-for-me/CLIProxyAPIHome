package home

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	agauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	antigravityMaxModelIDBytes      = 256
	antigravityModelEnumMaxURLBytes = 2048

	// Synthesized Antigravity Orchestrator model IDs and enums (Hub 2.36.0 / agy 1.5.18).
	antigravityOrchestratorProModelID    = sdkgrant.AntigravityOrchestratorProModelID
	antigravityOrchestratorProG1ModelID  = sdkgrant.AntigravityOrchestratorProG1ModelID
	antigravityOrchestratorWorkerModelID = sdkgrant.AntigravityOrchestratorWorkerModelID

	// AICode v1alpha control-plane paths, endpoints, and Mendel flag names.
	antigravityAICodeFetchConfigPath                     = sdkgrant.AntigravityAICodeFetchConfigPath
	antigravityAICodeFetchLicensesPath                   = sdkgrant.AntigravityAICodeFetchLicensesPath
	antigravityAICodeFlagUseJetskiEndpoint               = sdk.AntigravityAICodeFlagUseJetskiEndpoint
	antigravityAICodeFlagEnableInferenceTrafficMigration = sdk.AntigravityAICodeFlagEnableInferenceTrafficMigration
	antigravityAICodeFlagUsePreprodEndpoint              = sdk.AntigravityAICodeFlagUsePreprodEndpoint
	antigravityAICodeFlagUseFetchLicenses                = sdk.AntigravityAICodeFlagUseFetchLicenses
	antigravityAICodeScopeCooldown                       = agauth.AICodeScopeCooldown
	antigravityAICodeTokenRefreshBuffer                  = 5 * time.Minute
	antigravityAICodeTokenRequestTimeout                 = 30 * time.Second
	antigravityAICodeTokenMaxResponseBytes               = sdkgrant.AntigravityAICodeGrantMaxBytes
	antigravityAICodeMaxTokenExpiresInSeconds            = sdkgrant.AntigravityAICodeGrantMaxSeconds
	antigravityAICodeProbeCacheCapacity                  = 4096
	maxAntigravityRPCErrorMessageSnippetByte             = 256
	maxAntigravityRPCErrorStatusSnippetByte              = 64
)

var (
	antigravityAICodeTokenEndpoint   = agauth.OAuthTokenURL
	antigravityAICodeProdEndpoint    = sdkgrant.AntigravityAICodeBaseURL
	antigravityAICodePreprodEndpoint = agauth.AICodePreprodBaseURL
)

type antigravityAICodeHTTPStatus int

const (
	antigravityAICodeHTTPStatusSuccess antigravityAICodeHTTPStatus = iota
	antigravityAICodeHTTPStatusUnauthorized
	antigravityAICodeHTTPStatusForbidden
	antigravityAICodeHTTPStatusStrictDenial
	antigravityAICodeHTTPStatusRateLimited
	antigravityAICodeHTTPStatusScopeInsufficient
	antigravityAICodeHTTPStatusLocationNotEligible
	antigravityAICodeHTTPStatusBackendPermissionDenied
	antigravityAICodeHTTPStatusUnsupported
	antigravityAICodeHTTPStatusInvalidPayload
	antigravityAICodeHTTPStatusTransientError
)

// Home records an explicit denial in addition to the SDK snapshot fields.
type antigravityAICodeCatalogMetadata struct {
	sdk.AntigravityAICodeCatalogMetadata
	catalogDenied bool
}

func normalizeAntigravityAICodeCatalogMetadata(meta sdk.AntigravityAICodeCatalogMetadata) sdk.AntigravityAICodeCatalogMetadata {
	var experiences map[string]string
	if len(meta.Experiences) > 0 {
		for k, v := range meta.Experiences {
			normKey := strings.ToLower(strings.TrimSpace(k))
			trimmedVal := strings.TrimSpace(v)
			if normKey == "" || len(normKey) > antigravityMaxModelIDBytes || trimmedVal == "" || len(trimmedVal) > antigravityMaxModelIDBytes {
				continue
			}
			if experiences == nil {
				experiences = make(map[string]string, len(meta.Experiences))
			}
			experiences[strings.Clone(normKey)] = strings.Clone(trimmedVal)
		}
	}
	surfaceConfig := meta.SurfaceConfig.Normalize()
	var flags map[string]bool
	if len(meta.ExperimentFlags) > 0 {
		for k, v := range meta.ExperimentFlags {
			trimmedKey := strings.TrimSpace(k)
			if trimmedKey == "" || len(trimmedKey) > antigravityMaxModelIDBytes {
				continue
			}
			if flags == nil {
				flags = make(map[string]bool, len(meta.ExperimentFlags))
			}
			flags[strings.Clone(trimmedKey)] = v
		}
	}
	routeFP := strings.TrimSpace(meta.RouteFingerprint)
	if len(routeFP) > antigravityMaxModelIDBytes {
		routeFP = ""
	}
	userTier := strings.Clone(strings.TrimSpace(meta.UserTier))
	tierEndpoint := ""
	if rawTierEP := strings.TrimRight(strings.TrimSpace(meta.UserTierEndpoint), "/"); userTier != "" && rawTierEP != "" && len(rawTierEP) <= antigravityModelEnumMaxURLBytes {
		tierEndpoint = sdk.AntigravityAICodeEndpointFingerprint(rawTierEP)
	}
	return sdk.AntigravityAICodeCatalogMetadata{
		Experiences:      experiences,
		SurfaceConfig:    surfaceConfig,
		UserTier:         userTier,
		UserTierEndpoint: strings.Clone(tierEndpoint),
		ExperimentFlags:  flags,
		FlagsLoaded:      meta.FlagsLoaded,
		RouteFingerprint: strings.Clone(routeFP),
	}
}

type antigravityGoogleInBandRPCError struct {
	Code                   int
	Status                 string
	RawStatusField         string
	HasExplicitStatusField bool
	Message                string
	IsScopeInsufficient    bool
	IsLocationNotEligible  bool
	DetectedLocation       string
	HasErrorInfo           bool
	HasStrictDenial        bool
	HasUntypedDenial       bool
	StrictDenialReason     string
	ErrorInfoReasons       []string
}

func (e antigravityGoogleInBandRPCError) summary() string {
	parts := make([]string, 0, 3)
	if e.Code != 0 {
		parts = append(parts, fmt.Sprintf("code=%d", e.Code))
	}
	status := truncateAntigravityUTF8Bytes(strings.TrimSpace(e.Status), maxAntigravityRPCErrorStatusSnippetByte)
	if status != "" {
		parts = append(parts, fmt.Sprintf("status=%s", status))
	}
	msg := strings.TrimSpace(e.Message)
	if msg != "" && !strings.EqualFold(msg, status) {
		if len(msg) > maxAntigravityRPCErrorMessageSnippetByte {
			msg = truncateAntigravityUTF8Bytes(msg, maxAntigravityRPCErrorMessageSnippetByte-3) + "..."
		}
		parts = append(parts, msg)
	}
	if len(parts) == 0 {
		if e.IsScopeInsufficient {
			return "reason=ACCESS_TOKEN_SCOPE_INSUFFICIENT"
		}
		return "unknown RPC error"
	}
	return strings.Join(parts, ", ")
}

func truncateAntigravityUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// newAntigravityProbeHTTPClient builds an isolated proxy-aware HTTP/1.1 no-ALPN
// no-redirect client backed by an owned *http.Transport. It never mutates
// http.DefaultTransport and never falls back to Transport: nil.
func newAntigravityProbeHTTPClient(proxyURL string) (*http.Client, func(), error) {
	transport, mode, errProxy := proxyutil.BuildHTTPTransport(strings.TrimSpace(proxyURL))
	if errProxy != nil {
		return nil, func() {}, errProxy
	}
	if transport == nil {
		if mode == proxyutil.ModeInherit {
			if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
				transport = base.Clone()
			} else {
				transport = &http.Transport{
					Proxy: http.ProxyFromEnvironment,
					DialContext: (&net.Dialer{
						Timeout:   30 * time.Second,
						KeepAlive: 30 * time.Second,
					}).DialContext,
					MaxIdleConns:          100,
					IdleConnTimeout:       90 * time.Second,
					TLSHandshakeTimeout:   10 * time.Second,
					ExpectContinueTimeout: 1 * time.Second,
				}
			}
		} else {
			transport = &http.Transport{}
		}
	}
	if antigravityProbeHTTP11 {
		var protocols http.Protocols
		protocols.SetHTTP1(true)
		transport.Protocols = &protocols
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}
		// Native Antigravity sends no ALPN extension while speaking HTTP/1.1.
		transport.TLSClientConfig.NextProtos = nil
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return client, transport.CloseIdleConnections, nil
}

// parseAntigravityGoogleRPCError inspects an HTTP response payload for either an object
// ({"error":{...}}) or array-wrapped ([{"error":{...}}]) Google RPC error envelope.
func parseAntigravityGoogleRPCError(body []byte) (antigravityGoogleInBandRPCError, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return antigravityGoogleInBandRPCError{}, false
	}
	top := ojson.ParseBytes(trimmed)
	var out antigravityGoogleInBandRPCError
	collectAntigravityAICodeErrorInfo(top, &out)
	var obj ojson.Result
	switch {
	case top.IsObject():
		obj = top
	case top.IsArray():
		arr := top.Array()
		if len(arr) == 0 || !arr[0].IsObject() {
			return out, out.HasStrictDenial
		}
		obj = arr[0]
	default:
		return antigravityGoogleInBandRPCError{}, false
	}

	errNode := obj.Get("error")
	if !errNode.Exists() || errNode.Type == ojson.Null {
		if respNode := obj.Get("response"); respNode.Exists() && respNode.IsObject() {
			errNode = respNode.Get("error")
		}
	}
	if !errNode.IsObject() && out.HasStrictDenial {
		return out, true
	}
	if !errNode.Exists() || errNode.Type == ojson.Null {
		return antigravityGoogleInBandRPCError{}, false
	}
	if errNode.Type == ojson.String {
		errStr := strings.TrimSpace(errNode.Str)
		if errStr == "" {
			return antigravityGoogleInBandRPCError{}, false
		}
		if strings.EqualFold(errStr, "invalid_scope") {
			return antigravityGoogleInBandRPCError{
				Code:                http.StatusBadRequest,
				Status:              "INVALID_SCOPE",
				Message:             errStr,
				IsScopeInsufficient: true,
			}, true
		}
		return antigravityGoogleInBandRPCError{
			Status:              truncateAntigravityUTF8Bytes(errStr, maxAntigravityRPCErrorStatusSnippetByte),
			Message:             errStr,
			IsScopeInsufficient: strings.Contains(strings.ToUpper(errStr), "ACCESS_TOKEN_SCOPE_INSUFFICIENT"),
		}, true
	}
	if !errNode.IsObject() {
		return antigravityGoogleInBandRPCError{}, false
	}

	if parsedCode, okCode := agauth.ParseExactJSONInt64(errNode.Get("code")); okCode && parsedCode >= 0 && parsedCode <= math.MaxInt {
		out.Code = int(parsedCode)
	}
	if statusNode := errNode.Get("status"); statusNode.Exists() && statusNode.Type == ojson.String {
		out.RawStatusField = strings.Clone(statusNode.Str)
		out.Status = strings.TrimSpace(statusNode.Str)
		if out.Status != "" {
			out.HasExplicitStatusField = true
		}
	}
	out.Message = strings.TrimSpace(errNode.Get("message").String())
	details := errNode.Get("details")
	hasDetails := details.Exists() && details.IsArray() && len(details.Array()) > 0
	if out.Code == 0 && out.Status == "" && out.Message == "" && !hasDetails && !out.HasStrictDenial {
		return antigravityGoogleInBandRPCError{}, false
	}
	if !out.HasStrictDenial && !out.IsScopeInsufficient && !out.HasErrorInfo &&
		(strings.Contains(strings.ToUpper(out.Message), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") ||
			strings.Contains(strings.ToUpper(out.Status), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")) {
		out.IsScopeInsufficient = true
	}
	return out, true
}

func collectAntigravityAICodeErrorInfo(root ojson.Result, out *antigravityGoogleInBandRPCError) {
	const errorInfoType = "type.googleapis.com/google.rpc.ErrorInfo"
	canonicalSeen := false
	bestDenial := -1
	visit := func(obj ojson.Result) {
		if !obj.IsObject() {
			return
		}
		for _, path := range []string{"error.details", "response.error.details"} {
			details := obj.Get(path)
			if !details.IsArray() {
				continue
			}
			for _, detail := range details.Array() {
				reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").Str))
				typ := detail.Get("@type")
				typed := typ.Type == ojson.String && strings.TrimSpace(typ.Str) == errorInfoType
				strict := agauth.IsStrictAICodeDenialReason(reason)
				if !typed && (typ.Exists() || !strict) {
					continue
				}
				canonical := typed && detail.Get("domain").Str == "aicode.googleapis.com"
				if strict {
					out.HasStrictDenial = true
					out.HasUntypedDenial = out.HasUntypedDenial || !typed
					priority := 2
					switch reason {
					case "TOS_VIOLATION":
						priority = 4
					case "ACCESS_TOKEN_EXPIRED":
						priority = 0
					}
					if canonical {
						priority++
					}
					if priority > bestDenial {
						bestDenial = priority
						out.StrictDenialReason = strings.Clone(reason)
					}
				}
				if !typed {
					continue
				}
				out.HasErrorInfo = true
				if reason != "" {
					out.ErrorInfoReasons = append(out.ErrorInfoReasons, strings.Clone(reason))
				}
				if canonical && !canonicalSeen {
					canonicalSeen = true
					out.IsScopeInsufficient, out.IsLocationNotEligible, out.DetectedLocation = false, false, ""
				}
				if canonicalSeen && !canonical {
					continue
				}
				switch reason {
				case "ACCESS_TOKEN_SCOPE_INSUFFICIENT", "INVALID_SCOPE":
					out.IsScopeInsufficient = true
				case "LOCATION_NOT_ELIGIBLE":
					out.IsLocationNotEligible = true
					if out.DetectedLocation == "" {
						out.DetectedLocation = strings.Clone(strings.TrimSpace(detail.Get("metadata.detected_location").Str))
					}
				}
			}
		}
	}
	if root.IsArray() {
		for _, obj := range root.Array() {
			visit(obj)
		}
	} else {
		visit(root)
	}
	if out.HasStrictDenial {
		out.IsScopeInsufficient, out.IsLocationNotEligible, out.DetectedLocation = false, false, ""
	}
}

func isAntigravityAICodeScopeError(statusCode int, body []byte) bool {
	if statusCode != 0 && statusCode != http.StatusBadRequest && statusCode != http.StatusForbidden {
		return false
	}
	if rpcErr, hasRPC := parseAntigravityGoogleRPCError(body); hasRPC {
		if rpcErr.HasStrictDenial {
			return false
		}
		if statusCode == 0 {
			mappedHTTP := agauth.GoogleRPCStatusCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
			if mappedHTTP != http.StatusBadRequest && mappedHTTP != http.StatusForbidden {
				return false
			}
		}
		return rpcErr.IsScopeInsufficient
	}
	if statusCode == 0 {
		return false
	}
	return strings.Contains(strings.ToUpper(string(body)), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")
}

func isOnlyAccessTokenExpiredStrictDenial(rpcErr antigravityGoogleInBandRPCError) bool {
	if !rpcErr.HasStrictDenial || rpcErr.HasUntypedDenial || len(rpcErr.ErrorInfoReasons) == 0 {
		return false
	}
	sawExpired := false
	for _, reason := range rpcErr.ErrorInfoReasons {
		if !agauth.IsStrictAICodeDenialReason(reason) {
			continue
		}
		if reason != "ACCESS_TOKEN_EXPIRED" {
			return false
		}
		sawExpired = true
	}
	return sawExpired
}

func classifyAntigravityAICodeProbeStatus(httpStatus int, rpcErr antigravityGoogleInBandRPCError, hasRPC bool, body []byte) antigravityAICodeHTTPStatus {
	// 1. Strict structured ErrorInfo denials and HTTP 402 ALWAYS take highest precedence
	// and return an explicit strict-denial status without re-deriving from HTTP status
	// (so HTTP 429 carrying a hard-billing reason never degrades to transient rate-limit).
	// Exception matching CPA: HTTP 401 (or in-band UNAUTHENTICATED / 401) whose ONLY
	// strict ErrorInfo reason is ACCESS_TOKEN_EXPIRED is classified as Unauthorized so
	// the expired downscoped token is evicted and re-minted instead of permanent denial.
	if httpStatus == http.StatusPaymentRequired || (hasRPC && rpcErr.Code == http.StatusPaymentRequired) {
		return antigravityAICodeHTTPStatusStrictDenial
	}
	if hasRPC && rpcErr.HasStrictDenial {
		isUnauthorized := httpStatus == http.StatusUnauthorized ||
			((httpStatus == 0 || httpStatus == http.StatusOK) &&
				(rpcErr.Code == http.StatusUnauthorized || rpcErr.Code == 16 || strings.EqualFold(rpcErr.Status, "UNAUTHENTICATED")))
		if isUnauthorized && isOnlyAccessTokenExpiredStrictDenial(rpcErr) {
			return antigravityAICodeHTTPStatusUnauthorized
		}
		return antigravityAICodeHTTPStatusStrictDenial
	}

	// 2. Pure ACCESS_TOKEN_SCOPE_INSUFFICIENT / OAuth invalid_scope, gated strictly on
	// effective HTTP 400/403 (wire 400/403, or HTTP 200/0 in-band RPC mapped to 400/403).
	scopeHTTP := httpStatus
	if hasRPC && (scopeHTTP == 0 || scopeHTTP == http.StatusOK) {
		scopeHTTP = agauth.GoogleRPCStatusCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
	}
	if scopeHTTP == http.StatusBadRequest || scopeHTTP == http.StatusForbidden {
		if (hasRPC && rpcErr.IsScopeInsufficient) ||
			(!hasRPC && strings.Contains(strings.ToUpper(string(body)), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")) {
			return antigravityAICodeHTTPStatusScopeInsufficient
		}
	}

	// 3. LOCATION_NOT_ELIGIBLE (HTTP 403 or HTTP 200 in-band gRPC 7 / 403 / PERMISSION_DENIED).
	isForbiddenForLocation := httpStatus == http.StatusForbidden ||
		((httpStatus == 0 || httpStatus == http.StatusOK) && (rpcErr.Code == http.StatusForbidden || rpcErr.Code == 7 || strings.EqualFold(rpcErr.Status, "PERMISSION_DENIED")))
	if isForbiddenForLocation && hasRPC && rpcErr.IsLocationNotEligible {
		return antigravityAICodeHTTPStatusLocationNotEligible
	}

	// 4. Strict 06 §19.3 zero-ErrorInfo backend HTTP 403 PERMISSION_DENIED.
	// Requires actual wire HTTP 403 (never HTTP 200 in-band), an error JSON object
	// with an explicit exact raw string "status": "PERMISSION_DENIED" field (no
	// whitespace trimming or case folding, and never string {"error":"PERMISSION_DENIED"}),
	// zero google.rpc.ErrorInfo details, and no ACCESS_TOKEN_SCOPE_INSUFFICIENT signal.
	if httpStatus == http.StatusForbidden && hasRPC && !rpcErr.HasErrorInfo &&
		!rpcErr.IsScopeInsufficient &&
		rpcErr.HasExplicitStatusField && rpcErr.RawStatusField == "PERMISSION_DENIED" {
		return antigravityAICodeHTTPStatusBackendPermissionDenied
	}

	// Match CPA: an unstructured 405 or 501 is evidence of an unsupported endpoint.
	// A 404 or an RPC error is not sufficient to authorize a protocol fallback.
	trimmed := bytes.TrimSpace(body)
	structured := len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
	if !hasRPC && !structured && (httpStatus == http.StatusMethodNotAllowed || httpStatus == http.StatusNotImplemented) {
		return antigravityAICodeHTTPStatusUnsupported
	}

	effectiveHTTP := httpStatus
	if effectiveHTTP == http.StatusOK {
		effectiveHTTP = 0
	}
	return classifyAntigravityAICodeHTTPStatus(effectiveHTTP, rpcErr.Code, rpcErr.Status, false)
}

func isAntigravityAICodeProbeDenial(status antigravityAICodeHTTPStatus) bool {
	switch status {
	case antigravityAICodeHTTPStatusUnauthorized, antigravityAICodeHTTPStatusForbidden,
		antigravityAICodeHTTPStatusStrictDenial, antigravityAICodeHTTPStatusRateLimited,
		antigravityAICodeHTTPStatusScopeInsufficient, antigravityAICodeHTTPStatusLocationNotEligible,
		antigravityAICodeHTTPStatusBackendPermissionDenied:
		return true
	default:
		return false
	}
}

func classifyAntigravityAICodeHTTPStatus(httpStatus, rpcCode int, rpcStatus string, isScopeInsufficient bool) antigravityAICodeHTTPStatus {
	if isScopeInsufficient {
		return antigravityAICodeHTTPStatusScopeInsufficient
	}
	effectiveHTTP := httpStatus
	if effectiveHTTP == 0 {
		effectiveHTTP = agauth.GoogleRPCStatusCode(rpcCode, rpcStatus, isScopeInsufficient)
	}
	switch effectiveHTTP {
	case http.StatusUnauthorized:
		return antigravityAICodeHTTPStatusUnauthorized
	case http.StatusForbidden:
		return antigravityAICodeHTTPStatusForbidden
	case http.StatusTooManyRequests:
		return antigravityAICodeHTTPStatusRateLimited
	default:
		return antigravityAICodeHTTPStatusTransientError
	}
}

// Validate one field in isolation. Falling back to another field here would
// leave invalid values in credentials dispatched to older CPA nodes.
func normalizeAntigravityQuotaProjectID(raw string) string {
	return sdk.ResolveAntigravityAICodeQuotaProject(&sdk.Auth{Attributes: map[string]string{"quota_project": raw}})
}

func (r *Runtime) probeAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth, baseURLs []string, proxyURL, accessToken, userAgent string) (antigravityModelCapabilityHints, antigravityProbeStatus) {
	if len(baseURLs) == 0 {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	client, cleanup, errClient := newAntigravityProbeHTTPClient(proxyURL)
	if errClient != nil {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	defer cleanup()

	doc := ojson.NewDocString("{}")
	doc.Set("project", antigravityProjectID(auth))
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURLs[0], "/")+antigravityModelsPath, bytes.NewReader(doc.Bytes()))
	if errReq != nil {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", userAgent)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity model fetch: response close error: %v", errClose)
		}
	}()
	if isAntigravityAICodeProbeDenial(classifyAntigravityAICodeProbeStatus(resp.StatusCode, antigravityGoogleInBandRPCError{}, false, nil)) {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusAuthError
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	const maxCatalogBytes = 8 << 20
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if errRead != nil || len(data) > maxCatalogBytes {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	if rpcErr, hasErr := parseAntigravityGoogleRPCError(data); hasErr {
		if isAntigravityAICodeProbeDenial(classifyAntigravityAICodeProbeStatus(resp.StatusCode, rpcErr, true, data)) {
			return antigravityModelCapabilityHints{}, antigravityProbeStatusAuthError
		}
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	hints, ok := parseAntigravityModelCapabilityHints(data)
	if !ok {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	return hints, antigravityProbeStatusSuccess
}

// Keep Home's transport and failure classification. An invalid response must
// not be confused with a transient license failure or a catalog revocation.
func doAntigravityAICodeGET(ctx context.Context, probe sdkgrant.AICodeProbeRequest, path string) ([]byte, antigravityAICodeHTTPStatus, error) {
	resolvedBase := strings.TrimRight(strings.TrimSpace(probe.BaseURL), "/")
	if resolvedBase == "" {
		resolvedBase = strings.TrimRight(strings.TrimSpace(antigravityAICodeProdEndpoint), "/")
	}
	token := strings.TrimSpace(probe.AccessToken)
	if token == "" {
		return nil, antigravityAICodeHTTPStatusUnauthorized, fmt.Errorf("aicode probe %s: missing access token", path)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, cleanup, errClient := newAntigravityProbeHTTPClient(probe.ProxyURL)
	if errClient != nil {
		return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode probe %s: build client: %w", path, errClient)
	}
	defer cleanup()

	targetURL := resolvedBase + path
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if errReq != nil {
		return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode probe %s: create request: %w", path, errReq)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if ua := strings.TrimSpace(probe.UserAgent); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if probe.QuotaProject != "" && !agauth.ShouldOmitUserProjectHeader(probe.AuthMode, targetURL) {
		req.Header.Set("X-Goog-User-Project", probe.QuotaProject)
	}

	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode probe %s: execute request: %w", path, errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("aicode probe %s: response close error: %v", path, errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		const maxErrBytes = 64 << 10
		errBody, errRead := io.ReadAll(io.LimitReader(resp.Body, maxErrBytes+1))
		if errRead != nil || len(errBody) > maxErrBytes {
			status := classifyAntigravityAICodeHTTPStatus(resp.StatusCode, 0, "", false)
			if resp.StatusCode == http.StatusPaymentRequired {
				status = antigravityAICodeHTTPStatusStrictDenial
			}
			return nil, status, fmt.Errorf("aicode probe %s: read error response failed (HTTP %d)", path, resp.StatusCode)
		}
		rpcErr, hasRPC := parseAntigravityGoogleRPCError(errBody)
		status := classifyAntigravityAICodeProbeStatus(resp.StatusCode, rpcErr, hasRPC, errBody)
		if status == antigravityAICodeHTTPStatusLocationNotEligible && rpcErr.DetectedLocation != "" {
			return nil, status, fmt.Errorf("aicode probe %s rejected with LOCATION_NOT_ELIGIBLE (detected_location=%s)", path, rpcErr.DetectedLocation)
		}
		return nil, status, fmt.Errorf("aicode probe %s failed with status %d", path, resp.StatusCode)
	}

	const maxProbeBytes = 8 << 20
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, maxProbeBytes+1))
	if errRead != nil || len(data) > maxProbeBytes {
		return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode probe %s: read response body failed", path)
	}
	if rpcErr, hasErr := parseAntigravityGoogleRPCError(data); hasErr {
		status := classifyAntigravityAICodeProbeStatus(resp.StatusCode, rpcErr, hasErr, data)
		if status == antigravityAICodeHTTPStatusLocationNotEligible && rpcErr.DetectedLocation != "" {
			return nil, status, fmt.Errorf("aicode probe %s returned in-band LOCATION_NOT_ELIGIBLE (detected_location=%s)", path, rpcErr.DetectedLocation)
		}
		return nil, status, fmt.Errorf("aicode probe %s returned in-band RPC error (%s)", path, rpcErr.summary())
	}
	return data, antigravityAICodeHTTPStatusSuccess, nil
}

func fetchAntigravityAICodeConfig(ctx context.Context, probe sdkgrant.AICodeProbeRequest) (*sdkgrant.AICodeConfigResponse, antigravityAICodeHTTPStatus, error) {
	data, status, errGet := doAntigravityAICodeGET(ctx, probe, antigravityAICodeFetchConfigPath)
	if errGet != nil {
		return nil, status, errGet
	}
	parsed, ok := parseAntigravityAICodeConfig(data)
	if !ok {
		return nil, antigravityAICodeHTTPStatusInvalidPayload, fmt.Errorf("aicode fetchConfig: invalid JSON response")
	}
	return parsed, antigravityAICodeHTTPStatusSuccess, nil
}

func fetchAntigravityAICodeLicenses(ctx context.Context, probe sdkgrant.AICodeProbeRequest) (*sdkgrant.AICodeLicensesResponse, antigravityAICodeHTTPStatus, error) {
	data, status, errGet := doAntigravityAICodeGET(ctx, probe, antigravityAICodeFetchLicensesPath)
	if errGet != nil {
		return nil, status, errGet
	}
	parsed, ok := parseAntigravityAICodeLicenses(data)
	if !ok {
		return nil, antigravityAICodeHTTPStatusInvalidPayload, fmt.Errorf("aicode fetchLicenses: invalid JSON response")
	}
	if parsed.PrimaryUserTier() == "" {
		return nil, antigravityAICodeHTTPStatusInvalidPayload, fmt.Errorf("AI Code FetchLicenses response is missing userTier")
	}
	return parsed, antigravityAICodeHTTPStatusSuccess, nil
}

// Home distinguishes an empty but well-formed response from malformed JSON.
// Neither can replace a previously verified license.
func parseAntigravityAICodeLicenses(body []byte) (*sdkgrant.AICodeLicensesResponse, bool) {
	licenses, ok := sdkgrant.ParseAICodeLicenses(body)
	if ok || licenses != nil {
		return licenses, true
	}
	if ojson.ValidBytes(body) {
		if root := ojson.ParseBytes(body); root.IsObject() && root.Get("licenses").Type == ojson.Null {
			return &sdkgrant.AICodeLicensesResponse{}, true
		}
	}
	return nil, false
}

func parseAntigravityAICodeConfig(body []byte) (*sdkgrant.AICodeConfigResponse, bool) {
	cfg, ok := sdkgrant.ParseAICodeConfig(body)
	if !ok {
		// Legacy Home accepts explicit empty lists at the decoding stage.
		// They still fail catalog validation before any KV publication.
		if !ojson.ValidBytes(body) || !emptyAntigravityAICodeConfig(ojson.ParseBytes(body)) {
			return nil, false
		}
		return &sdkgrant.AICodeConfigResponse{}, true
	}
	projectAntigravityCatalogAliases(cfg)
	return cfg, true
}

func emptyAntigravityAICodeConfig(root ojson.Result) bool {
	if !root.IsObject() {
		return false
	}
	emptyLists := func(obj ojson.Result, keys ...string) bool {
		for _, key := range keys {
			if field := obj.Get(key); field.Type != ojson.Null && (!field.IsArray() || len(field.Array()) != 0) {
				return false
			}
		}
		return true
	}
	if !emptyLists(root, "availableModels", "available_models", "availableExperiences", "available_experiences") {
		return false
	}
	for _, key := range []string{"experimentConfig", "experiment_config"} {
		if obj := root.Get(key); obj.Type != ojson.Null && (!obj.IsObject() || !emptyLists(obj, "enabledExperimentIds", "enabled_experiment_ids", "experimentFlags", "experiment_flags")) {
			return false
		}
	}
	for _, key := range []string{"agySurfaceConfig", "agy_surface_config"} {
		if obj := root.Get(key); obj.Type != ojson.Null && (!obj.IsObject() || len(obj.Map()) != 0) {
			return false
		}
	}
	return true
}

func isValidAntigravityAICodeClientModelEnumName(raw string) bool {
	const prefix = "MODEL_"
	if !strings.HasPrefix(raw, prefix) || len(raw) <= len(prefix) || len(raw) > antigravityMaxModelIDBytes || raw == "MODEL_UNSPECIFIED" {
		return false
	}
	for i := len(prefix); i < len(raw); i++ {
		c := raw[i]
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func mergeAntigravityAICodeConfigIntoHints(base antigravityModelCapabilityHints, cfg *sdkgrant.AICodeConfigResponse, licenses *sdkgrant.AICodeLicensesResponse, allowAuthoritativeEmpty bool) antigravityModelCapabilityHints {
	// The SDK suppresses surface entries for explicitly disabled experiences.
	// Carry denials from the Home baseline into that same filtering step.
	blockedNames := make(map[string]bool)
	if cfg != nil && len(base.UnavailableModelIDs) != 0 {
		for _, exp := range cfg.AvailableExperiences {
			if _, denied := base.UnavailableModelIDs[exp.Model.ModelID]; denied && exp.Name != "" {
				blockedNames[exp.Name] = true
			}
		}
		if len(blockedNames) > 0 {
			filtered := *cfg
			filtered.AvailableExperiences = slices.Clone(cfg.AvailableExperiences)
			for i := range filtered.AvailableExperiences {
				exp := &filtered.AvailableExperiences[i]
				if blockedNames[exp.Name] {
					// Revoking a shared name must not revoke a different model ID.
					exp.Model = sdkgrant.AICodeConfigModel{}
					exp.Disabled = true
				}
			}
			cfg = &filtered
		}
	}
	out := base
	out.AntigravityModelCapabilityHints = sdkgrant.MergeAICodeConfigIntoCapabilityHints(base.AntigravityModelCapabilityHints, cfg, licenses, allowAuthoritativeEmpty)
	if cfg != nil && len(cfg.AvailableExperiences) > 0 {
		for key := range out.AICodeExperiences {
			if !validAntigravityCatalogID(strings.TrimPrefix(key, "models/")) {
				delete(out.AICodeExperiences, key)
			} else if name := cfg.ModelToExperience[key]; name != "" && !blockedNames[name] {
				out.AICodeExperiences[key] = name
			}
		}
	}
	out.filterDeniedCatalogModels()
	return out
}

func parsePersistedAntigravityInt64(raw any) int64 {
	switch v := raw.(type) {
	case int64:
		if v > 0 {
			return v
		}
	case int:
		if v > 0 {
			return int64(v)
		}
	case int32:
		if v > 0 {
			return int64(v)
		}
	case uint64:
		if v > 0 && v <= math.MaxInt64 {
			return int64(v)
		}
	case uint:
		if v > 0 && uint64(v) <= math.MaxInt64 {
			return int64(v)
		}
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 && v < float64(math.MaxInt64) && math.Trunc(v) == v {
			return int64(v)
		}
	case string:
		if parsed, errParse := strconv.ParseInt(strings.TrimSpace(v), 10, 64); errParse == nil && parsed > 0 {
			return parsed
		}
	case fmt.Stringer:
		if parsed, errParse := strconv.ParseInt(strings.TrimSpace(v.String()), 10, 64); errParse == nil && parsed > 0 {
			return parsed
		}
	}
	return 0
}
