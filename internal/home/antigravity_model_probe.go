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

func classifyAntigravityAICodeProbeStatus(httpStatus int, rpcErr sdkgrant.AntigravityRPCError, hasRPC bool, body []byte) antigravityAICodeHTTPStatus {
	if httpStatus == http.StatusPaymentRequired || (hasRPC && rpcErr.Code == http.StatusPaymentRequired) {
		return antigravityAICodeHTTPStatusStrictDenial
	}
	status := sdkgrant.ClassifyAntigravityAICodeProbe(httpStatus, rpcErr, hasRPC, body)
	if hasRPC && rpcErr.HasStrictDenial && status != sdkgrant.AntigravityProbeStatusUnauthorized {
		return antigravityAICodeHTTPStatusStrictDenial
	}
	switch status {
	case sdkgrant.AntigravityProbeStatusUnauthorized:
		return antigravityAICodeHTTPStatusUnauthorized
	case sdkgrant.AntigravityProbeStatusForbidden:
		return antigravityAICodeHTTPStatusForbidden
	case sdkgrant.AntigravityProbeStatusRateLimited:
		return antigravityAICodeHTTPStatusRateLimited
	case sdkgrant.AntigravityProbeStatusScopeInsufficient:
		return antigravityAICodeHTTPStatusScopeInsufficient
	case sdkgrant.AntigravityProbeStatusLocationNotEligible:
		return antigravityAICodeHTTPStatusLocationNotEligible
	case sdkgrant.AntigravityProbeStatusBackendPermissionDenied:
		return antigravityAICodeHTTPStatusBackendPermissionDenied
	case sdkgrant.AntigravityProbeStatusUnsupported:
		// Home authorizes protocol fallback only for an unstructured rejection.
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
			return antigravityAICodeHTTPStatusUnsupported
		}
	}
	return antigravityAICodeHTTPStatusTransientError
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
		effectiveHTTP = sdkgrant.AntigravityRPCStatusCode(rpcCode, rpcStatus, isScopeInsufficient)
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

func (r *Runtime) probeAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth, baseURLs []string, proxyURL, accessToken, userAgent string) (antigravityModelCapabilityHints, antigravityProbeStatus) {
	credential := auth.AntigravityCredential()
	if credential == nil {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	req, errReq := (sdkgrant.AntigravityModelProbeRequest{
		AccountTrack: sdkgrant.AntigravityAccountTrack(credential.Metadata), AdminBaseURL: sdk.AntigravityAdminModelBaseURL(credential),
		BaseURLs: baseURLs, AccessToken: accessToken, ProjectID: antigravityProjectID(auth), UserAgent: userAgent,
	}).NewRequest(ctx)
	if errReq != nil {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	client, cleanup, errClient := newAntigravityProbeHTTPClient(proxyURL)
	if errClient != nil {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	defer cleanup()

	resp, errDo := client.Do(req)
	if errDo != nil {
		return antigravityModelCapabilityHints{}, antigravityProbeStatusTransientError
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("antigravity model fetch: response close error: %v", errClose)
		}
	}()
	if isAntigravityAICodeProbeDenial(classifyAntigravityAICodeProbeStatus(resp.StatusCode, sdkgrant.AntigravityRPCError{}, false, nil)) {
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
	if rpcErr, hasErr := sdkgrant.ParseAntigravityRPCError(data); hasErr {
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
	if strings.TrimSpace(probe.BaseURL) == "" {
		probe.BaseURL = antigravityAICodeProdEndpoint
	}
	req, errReq := probe.NewRequest(ctx, path, nil)
	if errReq != nil {
		if strings.TrimSpace(probe.AccessToken) == "" {
			return nil, antigravityAICodeHTTPStatusUnauthorized, fmt.Errorf("aicode probe %s: missing access token", path)
		}
		return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode probe %s: create request: %w", path, errReq)
	}
	client, cleanup, errClient := newAntigravityProbeHTTPClient(probe.ProxyURL)
	if errClient != nil {
		return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode probe %s: build client: %w", path, errClient)
	}
	defer cleanup()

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
		rpcErr, hasRPC := sdkgrant.ParseAntigravityRPCError(errBody)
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
	if rpcErr, hasErr := sdkgrant.ParseAntigravityRPCError(data); hasErr {
		status := classifyAntigravityAICodeProbeStatus(resp.StatusCode, rpcErr, hasErr, data)
		if status == antigravityAICodeHTTPStatusLocationNotEligible && rpcErr.DetectedLocation != "" {
			return nil, status, fmt.Errorf("aicode probe %s returned in-band LOCATION_NOT_ELIGIBLE (detected_location=%s)", path, rpcErr.DetectedLocation)
		}
		return nil, status, fmt.Errorf("aicode probe %s returned in-band RPC error (%s)", path, rpcErr.Summary())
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
