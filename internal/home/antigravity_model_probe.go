package home

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	agauth "github.com/router-for-me/CLIProxyAPIHome/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/idna"
)

const (
	antigravityMaxCatalogModels     = 1024
	antigravityMaxModelIDBytes      = 256
	antigravityModelEnumMaxURLBytes = 2048

	// Synthesized Antigravity Orchestrator model IDs and enums (Hub 2.36.0 / agy 1.5.18).
	antigravityOrchestratorBaseProModelID   = "gemini-4-carbon-high"
	antigravityOrchestratorBaseFlashModelID = "gemini-4-hydrogen-high"
	antigravityOrchestratorProModelID       = "gemini-pro-orchestrator"
	antigravityOrchestratorProG1ModelID     = "gemini-pro-orchestrator-g1-pro"
	antigravityOrchestratorWorkerModelID    = "gemini-flash-worker-agy"
	antigravityOrchestratorProModelEnum     = "MODEL_PLACEHOLDER_M667"
	antigravityOrchestratorWorkerModelEnum  = "MODEL_PLACEHOLDER_M669"

	// AICode v1alpha control-plane paths, endpoints, and Mendel flag names.
	antigravityAICodeFetchConfigPath          = "/v1alpha:fetchConfig"
	antigravityAICodeFetchLicensesPath        = "/v1alpha:fetchLicenses"
	antigravityAICodeFlagUseJetskiEndpoint    = "use-aicode-jetski-endpoint"
	antigravityAICodeFlagUsePreprodEndpoint   = "use-aicode-preprod-endpoint"
	antigravityAICodeFlagUseFetchLicenses     = "use-aicode-fetch-licenses"
	antigravityAICodeDefaultProdEndpoint      = "https://aicode.googleapis.com"
	antigravityAICodeDefaultPreprodEndpoint   = "https://preprod-aicode.sandbox.googleapis.com"
	antigravityOAuthDefaultTokenEndpoint      = "https://oauth2.googleapis.com/token"
	antigravityEndpointFingerprintPrefix      = "sha256:"
	antigravityHubFallbackVersion             = agauth.HubFallbackVersion
	antigravityAICodeScopeCooldown            = agauth.AICodeScopeCooldown
	antigravityAICodeTokenRefreshBuffer       = 5 * time.Minute
	antigravityAICodeTokenRequestTimeout      = 30 * time.Second
	antigravityAICodeTokenMaxResponseBytes    = 1 << 20
	antigravityAICodeMaxTokenExpiresInSeconds = 24 * 60 * 60
	antigravityAICodeProbeCacheCapacity       = 4096
	maxAntigravityRPCErrorMessageSnippetByte  = 256
	maxAntigravityRPCErrorStatusSnippetByte   = 64
)

var (
	antigravityHubChangelists        = agauth.HubChangelists
	antigravityModelDefaultBaseURL   = antigravityModelBaseURLDaily
	antigravityAICodeTokenEndpoint   = antigravityOAuthDefaultTokenEndpoint
	antigravityAICodeProdEndpoint    = antigravityAICodeDefaultProdEndpoint
	antigravityAICodePreprodEndpoint = antigravityAICodeDefaultPreprodEndpoint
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
	antigravityAICodeHTTPStatusInvalidPayload
	antigravityAICodeHTTPStatusTransientError
)

// antigravityAICodeExperienceGroup holds available experience names and the default experience
// for a surface category in FetchConfigResponse.SurfaceConfig.
type antigravityAICodeExperienceGroup struct {
	ExperienceNames   []string `json:"experienceNames,omitempty"`
	DefaultExperience string   `json:"defaultExperience,omitempty"`
}

func (g *antigravityAICodeExperienceGroup) isEmpty() bool {
	if g == nil {
		return true
	}
	if strings.TrimSpace(g.DefaultExperience) != "" {
		return false
	}
	for _, name := range g.ExperienceNames {
		if strings.TrimSpace(name) != "" {
			return false
		}
	}
	return true
}

func (g *antigravityAICodeExperienceGroup) clone() *antigravityAICodeExperienceGroup {
	if g == nil {
		return nil
	}
	var names []string
	if len(g.ExperienceNames) > 0 {
		names = make([]string, len(g.ExperienceNames))
		for i, name := range g.ExperienceNames {
			names[i] = strings.Clone(name)
		}
	}
	return &antigravityAICodeExperienceGroup{
		ExperienceNames:   names,
		DefaultExperience: strings.Clone(g.DefaultExperience),
	}
}

func (g *antigravityAICodeExperienceGroup) normalize() *antigravityAICodeExperienceGroup {
	if g == nil {
		return nil
	}
	var names []string
	for _, name := range g.ExperienceNames {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names = append(names, strings.Clone(trimmed))
		}
	}
	def := strings.Clone(strings.TrimSpace(g.DefaultExperience))
	if len(names) == 0 && def == "" {
		return nil
	}
	return &antigravityAICodeExperienceGroup{
		ExperienceNames:   names,
		DefaultExperience: def,
	}
}

// antigravityAICodeSurfaceConfig mirrors FetchConfigResponse.SurfaceConfig (agySurfaceConfig)
// using the exact 8 camelCase proto field names shared with CLIProxyAPI.
type antigravityAICodeSurfaceConfig struct {
	ImageGenerationExperiences    *antigravityAICodeExperienceGroup `json:"imageGenerationExperiences,omitempty"`
	CommitMessageExperiences      *antigravityAICodeExperienceGroup `json:"commitMessageExperiences,omitempty"`
	WebSearchExperiences          *antigravityAICodeExperienceGroup `json:"webSearchExperiences,omitempty"`
	AgentExperiences              *antigravityAICodeExperienceGroup `json:"agentExperiences,omitempty"`
	TieredFlashLiteExperiences    *antigravityAICodeExperienceGroup `json:"tieredFlashLiteExperiences,omitempty"`
	TieredFlashExperiences        *antigravityAICodeExperienceGroup `json:"tieredFlashExperiences,omitempty"`
	TieredProExperiences          *antigravityAICodeExperienceGroup `json:"tieredProExperiences,omitempty"`
	AudioTranscriptionExperiences *antigravityAICodeExperienceGroup `json:"audioTranscriptionExperiences,omitempty"`
}

func (c *antigravityAICodeSurfaceConfig) isEmpty() bool {
	if c == nil {
		return true
	}
	return c.ImageGenerationExperiences.isEmpty() &&
		c.CommitMessageExperiences.isEmpty() &&
		c.WebSearchExperiences.isEmpty() &&
		c.AgentExperiences.isEmpty() &&
		c.TieredFlashLiteExperiences.isEmpty() &&
		c.TieredFlashExperiences.isEmpty() &&
		c.TieredProExperiences.isEmpty() &&
		c.AudioTranscriptionExperiences.isEmpty()
}

func (c *antigravityAICodeSurfaceConfig) clone() *antigravityAICodeSurfaceConfig {
	if c == nil {
		return nil
	}
	return &antigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    c.ImageGenerationExperiences.clone(),
		CommitMessageExperiences:      c.CommitMessageExperiences.clone(),
		WebSearchExperiences:          c.WebSearchExperiences.clone(),
		AgentExperiences:              c.AgentExperiences.clone(),
		TieredFlashLiteExperiences:    c.TieredFlashLiteExperiences.clone(),
		TieredFlashExperiences:        c.TieredFlashExperiences.clone(),
		TieredProExperiences:          c.TieredProExperiences.clone(),
		AudioTranscriptionExperiences: c.AudioTranscriptionExperiences.clone(),
	}
}

func (g *antigravityAICodeExperienceGroup) equal(other *antigravityAICodeExperienceGroup) bool {
	a := g.normalize()
	b := other.normalize()
	if a == nil || b == nil {
		return a == b
	}
	return a.DefaultExperience == b.DefaultExperience && slices.Equal(a.ExperienceNames, b.ExperienceNames)
}

func (c *antigravityAICodeSurfaceConfig) normalize() *antigravityAICodeSurfaceConfig {
	if c == nil {
		return nil
	}
	out := &antigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    c.ImageGenerationExperiences.normalize(),
		CommitMessageExperiences:      c.CommitMessageExperiences.normalize(),
		WebSearchExperiences:          c.WebSearchExperiences.normalize(),
		AgentExperiences:              c.AgentExperiences.normalize(),
		TieredFlashLiteExperiences:    c.TieredFlashLiteExperiences.normalize(),
		TieredFlashExperiences:        c.TieredFlashExperiences.normalize(),
		TieredProExperiences:          c.TieredProExperiences.normalize(),
		AudioTranscriptionExperiences: c.AudioTranscriptionExperiences.normalize(),
	}
	if out.isEmpty() {
		return nil
	}
	return out
}

func (c *antigravityAICodeSurfaceConfig) equal(other *antigravityAICodeSurfaceConfig) bool {
	a := c.normalize()
	b := other.normalize()
	if a == nil || b == nil {
		return a == b
	}
	return a.ImageGenerationExperiences.equal(b.ImageGenerationExperiences) &&
		a.CommitMessageExperiences.equal(b.CommitMessageExperiences) &&
		a.WebSearchExperiences.equal(b.WebSearchExperiences) &&
		a.AgentExperiences.equal(b.AgentExperiences) &&
		a.TieredFlashLiteExperiences.equal(b.TieredFlashLiteExperiences) &&
		a.TieredFlashExperiences.equal(b.TieredFlashExperiences) &&
		a.TieredProExperiences.equal(b.TieredProExperiences) &&
		a.AudioTranscriptionExperiences.equal(b.AudioTranscriptionExperiences)
}

// antigravityAICodeCatalogMetadata holds v1alpha control-plane metadata persisted
// alongside credential-scoped model enums.
type antigravityAICodeCatalogMetadata struct {
	Experiences      map[string]string
	SurfaceConfig    *antigravityAICodeSurfaceConfig
	UserTier         string
	UserTierEndpoint string
	ExperimentFlags  map[string]bool
	FlagsLoaded      bool
	RouteFingerprint string
}

func (m antigravityAICodeCatalogMetadata) isEmpty() bool {
	return len(m.Experiences) == 0 &&
		m.SurfaceConfig.isEmpty() &&
		strings.TrimSpace(m.UserTier) == "" &&
		len(m.ExperimentFlags) == 0 &&
		!m.FlagsLoaded
}

func (m antigravityAICodeCatalogMetadata) clone() antigravityAICodeCatalogMetadata {
	return antigravityAICodeCatalogMetadata{
		Experiences:      maps.Clone(m.Experiences),
		SurfaceConfig:    m.SurfaceConfig.clone(),
		UserTier:         strings.Clone(m.UserTier),
		UserTierEndpoint: strings.Clone(m.UserTierEndpoint),
		ExperimentFlags:  maps.Clone(m.ExperimentFlags),
		FlagsLoaded:      m.FlagsLoaded,
		RouteFingerprint: strings.Clone(m.RouteFingerprint),
	}
}

func normalizeAntigravityAICodeCatalogMetadata(meta *antigravityAICodeCatalogMetadata) antigravityAICodeCatalogMetadata {
	if meta == nil {
		return antigravityAICodeCatalogMetadata{}
	}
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
	surfaceConfig := meta.SurfaceConfig.normalize()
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
		tierEndpoint = antigravityAICodeEndpointFingerprint(rawTierEP)
	}
	return antigravityAICodeCatalogMetadata{
		Experiences:      experiences,
		SurfaceConfig:    surfaceConfig,
		UserTier:         userTier,
		UserTierEndpoint: strings.Clone(tierEndpoint),
		ExperimentFlags:  flags,
		FlagsLoaded:      meta.FlagsLoaded,
		RouteFingerprint: strings.Clone(routeFP),
	}
}

type antigravityAICodeExperimentFlag struct {
	Name            string
	BoolValue       *bool
	FloatValue      *float64
	IntValue        *int64
	StringValue     *string
	Int32ListValue  []int32
	Int64ListValue  []int64
	StringListValue []string
}

type antigravityAICodeConfigModel struct {
	ModelID                                      string
	Name                                         string
	BaseModelID                                  string
	InputTokenLimit                              int
	OutputTokenLimit                             int
	SupportedThinkingLevels                      []string
	SupportedFeatures                            []string
	ModelProvider                                string
	AgySupportedMimeTypes                        []string
	Disabled                                     bool
	SupportsAdaptiveThinking                     bool
	SupportsThoughtCirculation                   bool
	SupportsDeferredToolLoading                  bool
	SupportsMidConversationDeveloperInstructions bool
}

type antigravityAICodeExperience struct {
	Name                string
	Model               *antigravityAICodeConfigModel
	ClientModelEnumName string
	Disabled            bool
	HasSurfaceConfig    bool
}

type antigravityAICodeConfigResponse struct {
	EnabledExperimentIDs []int32
	ExperimentFlags      []antigravityAICodeExperimentFlag
	BoolFlags            map[string]bool
	AvailableExperiences []antigravityAICodeExperience
	AvailableModels      []antigravityAICodeConfigModel
	SurfaceConfig        *antigravityAICodeSurfaceConfig
	ModelToExperience    map[string]string
}

// canonicalizeAntigravityAICodeBoolFlags normalizes boolean experiment flags into a
// single canonical map. Duplicate entries with conflicting boolean values return ok=false
// so contradictory payloads are rejected as parse/transient errors.
func canonicalizeAntigravityAICodeBoolFlags(flags []antigravityAICodeExperimentFlag) (map[string]bool, bool) {
	if len(flags) == 0 {
		return nil, true
	}
	var out map[string]bool
	for _, flag := range flags {
		name := strings.TrimSpace(flag.Name)
		if name == "" {
			continue
		}
		var (
			val bool
			ok  bool
		)
		if flag.BoolValue != nil {
			val, ok = *flag.BoolValue, true
		} else if flag.StringValue != nil {
			val, ok = parseAntigravityStrictBoolString(*flag.StringValue)
		}
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		if existing, exists := out[name]; exists && existing != val {
			return nil, false
		}
		out[name] = val
	}
	return out, true
}

func (r *antigravityAICodeConfigResponse) resolvedBoolFlags() map[string]bool {
	if r == nil {
		return nil
	}
	if r.BoolFlags != nil {
		return r.BoolFlags
	}
	canonical, ok := canonicalizeAntigravityAICodeBoolFlags(r.ExperimentFlags)
	if !ok {
		return nil
	}
	return canonical
}

func (r *antigravityAICodeConfigResponse) boolFlag(name string) (bool, bool) {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return false, false
	}
	flags := r.resolvedBoolFlags()
	if len(flags) == 0 {
		return false, false
	}
	val, ok := flags[trimmedName]
	return val, ok
}

func (r *antigravityAICodeConfigResponse) experimentBoolFlags() map[string]bool {
	return maps.Clone(r.resolvedBoolFlags())
}

type antigravityAICodeLicense struct {
	UserTier        string
	TierDisplayName string
}

type antigravityAICodeLicensesResponse struct {
	UserTier string
	Licenses []antigravityAICodeLicense
}

func (r *antigravityAICodeLicensesResponse) primaryUserTier() string {
	if r == nil {
		return ""
	}
	for _, lic := range r.Licenses {
		if tier := strings.TrimSpace(lic.UserTier); tier != "" {
			return tier
		}
	}
	return strings.TrimSpace(r.UserTier)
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
	StrictDenialReason     string
	ErrorInfoReasons       []string
}

func isStrictAntigravityAICodeDenialReason(raw string) bool {
	return agauth.IsStrictAICodeDenialReason(raw)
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

// parseAntigravityExactJSONInt64 parses an exact int64 value from a JSON number or
// a string matching RFC 8259 JSON number grammar.
func parseAntigravityExactJSONInt64(res ojson.Result) (int64, bool) {
	if !res.Exists() || res.Type == ojson.Null {
		return 0, false
	}
	var raw string
	switch res.Type {
	case ojson.Number:
		raw = strings.TrimSpace(res.Raw)
	case ojson.String:
		raw = res.Str
	default:
		return 0, false
	}
	if !isAntigravityStrictJSONNumber(raw) {
		return 0, false
	}
	if n, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil {
		return n, true
	}
	return parseAntigravityExactDecimalInt64(raw)
}

func isAntigravityStrictJSONNumber(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i == n {
			return false
		}
	}
	if s[i] == '0' {
		i++
	} else if s[i] >= '1' && s[i] <= '9' {
		i++
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < n && s[i] == '.' {
		i++
		if i == n || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i == n || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	return i == n
}

func parseAntigravityExactDecimalInt64(raw string) (int64, bool) {
	if !strings.ContainsAny(raw, ".eE") {
		return 0, false
	}
	s := raw
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		return 0, false
	}
	if s == "" {
		return 0, false
	}
	mantissa := s
	var exp int64
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		expPart := s[idx+1:]
		if expPart == "" {
			return 0, false
		}
		parsedExp, errExp := strconv.ParseInt(expPart, 10, 64)
		if errExp != nil {
			return 0, false
		}
		exp = parsedExp
	}
	intPart := mantissa
	fracPart := ""
	if dot := strings.IndexByte(mantissa, '.'); dot >= 0 {
		if strings.IndexByte(mantissa[dot+1:], '.') >= 0 {
			return 0, false
		}
		intPart = mantissa[:dot]
		fracPart = mantissa[dot+1:]
		if intPart == "" || fracPart == "" {
			return 0, false
		}
	}
	if intPart == "" {
		return 0, false
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, false
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, false
		}
	}
	digits := strings.TrimLeft(intPart+fracPart, "0")
	if digits == "" {
		return 0, true
	}
	fracLen := int64(len(fracPart))
	if exp < math.MinInt64+fracLen {
		return 0, false
	}
	shift := exp - fracLen
	if shift < 0 {
		if shift < -int64(len(digits)) {
			return 0, false
		}
		cut := len(digits) + int(shift)
		for i := cut; i < len(digits); i++ {
			if digits[i] != '0' {
				return 0, false
			}
		}
		digits = digits[:cut]
		if digits == "" {
			return 0, true
		}
	} else if shift > 0 {
		if shift > 19 || int64(len(digits))+shift > 19 {
			return 0, false
		}
		digits += strings.Repeat("0", int(shift))
	}
	if neg {
		digits = "-" + digits
	}
	n, errParse := strconv.ParseInt(digits, 10, 64)
	if errParse != nil {
		return 0, false
	}
	return n, true
}

// parseAntigravityGoogleRPCError inspects an HTTP response payload for either an object
// ({"error":{...}}) or array-wrapped ([{"error":{...}}]) Google RPC error envelope.
func parseAntigravityGoogleRPCError(body []byte) (antigravityGoogleInBandRPCError, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return antigravityGoogleInBandRPCError{}, false
	}
	top := ojson.ParseBytes(trimmed)
	var obj ojson.Result
	switch {
	case top.IsObject():
		obj = top
	case top.IsArray():
		arr := top.Array()
		if len(arr) == 0 || !arr[0].IsObject() {
			return antigravityGoogleInBandRPCError{}, false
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

	var out antigravityGoogleInBandRPCError
	if parsedCode, okCode := parseAntigravityExactJSONInt64(errNode.Get("code")); okCode && parsedCode >= 0 && parsedCode <= math.MaxInt {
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
	if out.Code == 0 && out.Status == "" && out.Message == "" && !hasDetails {
		return antigravityGoogleInBandRPCError{}, false
	}
	if hasDetails {
		for _, detail := range details.Array() {
			if !detail.IsObject() {
				continue
			}
			detailType := strings.TrimSpace(detail.Get("@type").String())
			if detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			out.HasErrorInfo = true
			reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").String()))
			if reason == "" {
				continue
			}
			out.ErrorInfoReasons = append(out.ErrorInfoReasons, strings.Clone(reason))
			if isStrictAntigravityAICodeDenialReason(reason) {
				out.HasStrictDenial = true
				if out.StrictDenialReason == "" || reason == "TOS_VIOLATION" {
					out.StrictDenialReason = strings.Clone(reason)
				}
			}
			if reason == "ACCESS_TOKEN_SCOPE_INSUFFICIENT" || reason == "INVALID_SCOPE" {
				out.IsScopeInsufficient = true
			}
			if reason == "LOCATION_NOT_ELIGIBLE" {
				out.IsLocationNotEligible = true
				if loc := strings.TrimSpace(detail.Get("metadata.detected_location").String()); loc != "" && out.DetectedLocation == "" {
					out.DetectedLocation = strings.Clone(loc)
				}
			}
		}
	}
	// Structured strict denials always take precedence over scope/location markers.
	if out.HasStrictDenial {
		out.IsScopeInsufficient = false
		out.IsLocationNotEligible = false
	} else if !out.IsScopeInsufficient && !out.HasErrorInfo &&
		(strings.Contains(strings.ToUpper(out.Message), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") ||
			strings.Contains(strings.ToUpper(out.Status), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")) {
		out.IsScopeInsufficient = true
	}
	return out, true
}

// mapAntigravityGoogleRPCErrorToHTTPCode preserves explicit HTTP 4xx/5xx error codes and
// maps standard Google canonical RPC codes (1-16) and status names to HTTP status codes.
// Only when neither yields a mapped HTTP code and isScopeInsufficient is true does it
// fall back to 403 Forbidden instead of 502 Bad Gateway.
func mapAntigravityGoogleRPCErrorToHTTPCode(rpcCode int, rpcStatus string, isScopeInsufficient bool) int {
	if rpcCode >= http.StatusBadRequest && rpcCode <= 599 {
		return rpcCode
	}
	switch rpcCode {
	case 1:
		return 499
	case 2:
		return http.StatusInternalServerError
	case 3:
		return http.StatusBadRequest
	case 4:
		return http.StatusGatewayTimeout
	case 5:
		return http.StatusNotFound
	case 6:
		return http.StatusConflict
	case 7:
		return http.StatusForbidden
	case 8:
		return http.StatusTooManyRequests
	case 9:
		return http.StatusBadRequest
	case 10:
		return http.StatusConflict
	case 11:
		return http.StatusBadRequest
	case 12:
		return http.StatusNotImplemented
	case 13:
		return http.StatusInternalServerError
	case 14:
		return http.StatusServiceUnavailable
	case 15:
		return http.StatusInternalServerError
	case 16:
		return http.StatusUnauthorized
	}
	switch strings.ToUpper(strings.TrimSpace(rpcStatus)) {
	case "CANCELLED":
		return 499
	case "UNKNOWN":
		return http.StatusInternalServerError
	case "INVALID_ARGUMENT":
		return http.StatusBadRequest
	case "DEADLINE_EXCEEDED":
		return http.StatusGatewayTimeout
	case "NOT_FOUND":
		return http.StatusNotFound
	case "ALREADY_EXISTS":
		return http.StatusConflict
	case "PERMISSION_DENIED":
		return http.StatusForbidden
	case "RESOURCE_EXHAUSTED":
		return http.StatusTooManyRequests
	case "FAILED_PRECONDITION":
		return http.StatusBadRequest
	case "ABORTED":
		return http.StatusConflict
	case "OUT_OF_RANGE":
		return http.StatusBadRequest
	case "UNIMPLEMENTED":
		return http.StatusNotImplemented
	case "INTERNAL":
		return http.StatusInternalServerError
	case "UNAVAILABLE":
		return http.StatusServiceUnavailable
	case "DATA_LOSS":
		return http.StatusInternalServerError
	case "UNAUTHENTICATED":
		return http.StatusUnauthorized
	default:
		if isScopeInsufficient {
			return http.StatusForbidden
		}
		return http.StatusBadGateway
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
			mappedHTTP := mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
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
	if !rpcErr.HasStrictDenial || len(rpcErr.ErrorInfoReasons) == 0 {
		return false
	}
	sawExpired := false
	for _, reason := range rpcErr.ErrorInfoReasons {
		if !isStrictAntigravityAICodeDenialReason(reason) {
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
		scopeHTTP = mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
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

	effectiveHTTP := httpStatus
	if effectiveHTTP == http.StatusOK {
		effectiveHTTP = 0
	}
	return classifyAntigravityAICodeHTTPStatus(effectiveHTTP, rpcErr.Code, rpcErr.Status, false)
}

func classifyAntigravityAICodeHTTPStatus(httpStatus, rpcCode int, rpcStatus string, isScopeInsufficient bool) antigravityAICodeHTTPStatus {
	if isScopeInsufficient {
		return antigravityAICodeHTTPStatusScopeInsufficient
	}
	effectiveHTTP := httpStatus
	if effectiveHTTP == 0 {
		effectiveHTTP = mapAntigravityGoogleRPCErrorToHTTPCode(rpcCode, rpcStatus, isScopeInsufficient)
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

// normalizeAntigravityQuotaProjectID extracts the bare Google Cloud project ID from raw,
// rejecting any control characters before trimming outer ASCII spaces, stripping at most
// one leading "projects/" prefix without re-trimming, and rejecting empty values,
// embedded "/" path separators, whitespace, and control characters so normalization is idempotent.
func normalizeAntigravityQuotaProjectID(raw string) string {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return ""
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return ""
	}
	if len(trimmed) >= len("projects/") && strings.EqualFold(trimmed[:len("projects/")], "projects/") {
		trimmed = trimmed[len("projects/"):]
	}
	if trimmed == "" {
		return ""
	}
	for _, r := range trimmed {
		if r == '/' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return ""
		}
	}
	return trimmed
}

// resolveAntigravityAICodeQuotaProject resolves the normalized quota project ID used
// consistently for both AICode HTTP probe headers (X-Goog-User-Project) and KV snapshot
// routeFingerprints. Each candidate is normalized via normalizeAntigravityQuotaProjectID
// and empty/invalid candidates (such as bare "projects/") are skipped in strict order:
// Attributes["quota_project"] -> Metadata["quota_project"] -> Metadata["project_id"] ->
// Metadata["quotaProject"] -> Metadata["projectId"] -> Metadata["project"].
func resolveAntigravityAICodeQuotaProject(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if qp := normalizeAntigravityQuotaProjectID(auth.Attributes["quota_project"]); qp != "" {
			return qp
		}
	}
	if auth.Metadata != nil {
		for _, key := range []string{"quota_project", "project_id", "quotaProject", "projectId", "project"} {
			if raw, ok := auth.Metadata[key].(string); ok {
				if qp := normalizeAntigravityQuotaProjectID(raw); qp != "" {
					return qp
				}
			}
		}
	}
	return ""
}

func isAntigravityEndpointFingerprint(value string) bool {
	if !strings.HasPrefix(value, antigravityEndpointFingerprintPrefix) {
		return false
	}
	hexPart := value[len(antigravityEndpointFingerprintPrefix):]
	if len(hexPart) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// antigravityAICodeEndpointFingerprint returns a non-reversible SHA-256 provenance
// fingerprint ("sha256:<hex>") for an AICode endpoint URL so raw URLs and embedded
// userinfo credentials are never persisted into auth metadata or KV snapshots.
func antigravityAICodeEndpointFingerprint(rawURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if trimmed == "" {
		return ""
	}
	if lower := strings.ToLower(trimmed); isAntigravityEndpointFingerprint(lower) {
		return strings.Clone(lower)
	}
	normalized := trimmed
	if parsed, errParse := url.Parse(trimmed); errParse == nil && parsed != nil && parsed.User != nil {
		parsed.User = nil
		normalized = strings.TrimRight(parsed.String(), "/")
	}
	sum := sha256.Sum256([]byte(normalized))
	return fmt.Sprintf("%s%x", antigravityEndpointFingerprintPrefix, sum)
}

// antigravityCredentialGrantFingerprint computes a non-reversible domain-separated
// SHA-256 fingerprint for an Antigravity credential, preferring refreshGrant and
// falling back to accessToken.
func antigravityCredentialGrantFingerprint(refreshGrant, accessToken string) string {
	if grant := strings.TrimSpace(refreshGrant); grant != "" {
		sum := sha256.Sum256([]byte("refresh:" + grant))
		return fmt.Sprintf("%x", sum)
	}
	if tok := strings.TrimSpace(accessToken); tok != "" {
		sum := sha256.Sum256([]byte("access:" + tok))
		return fmt.Sprintf("%x", sum)
	}
	return ""
}

func antigravityAuthGrantFingerprint(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return antigravityCredentialGrantFingerprint(extractAntigravityRefreshToken(auth), extractAccessToken(auth))
}

func antigravityNormalizedURLHostAndPort(rawURL string) (host, port string, loopback, isIP bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", "", false, false
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	parsed, errParse := url.Parse(candidate)
	if errParse != nil || parsed == nil {
		return "", "", false, false
	}
	rawHost := strings.TrimSpace(parsed.Hostname())
	if rawHost == "" {
		return "", "", false, false
	}
	port = parsed.Port()
	if port == "" {
		switch strings.ToLower(parsed.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	} else if parsedPort, errPort := strconv.ParseUint(port, 10, 16); errPort == nil && parsedPort >= 1 {
		port = strconv.FormatUint(parsedPort, 10)
	}
	if addr, errAddr := netip.ParseAddr(rawHost); errAddr == nil {
		addr = addr.Unmap()
		return addr.String(), port, addr.IsLoopback(), true
	}
	trimmedHost := strings.TrimSuffix(rawHost, ".")
	if trimmedHost == "" {
		return "", "", false, false
	}
	if ascii, errIDNA := idna.Lookup.ToASCII(trimmedHost); errIDNA == nil && ascii != "" {
		host = strings.TrimSuffix(strings.ToLower(ascii), ".")
	} else {
		host = strings.TrimSuffix(strings.ToLower(trimmedHost), ".")
	}
	if host == "" {
		return "", "", false, false
	}
	return host, port, host == "localhost", false
}

// isAntigravityAICodeHost reports whether rawURL targets a known Google AICode host
// after IDNA/Punycode and trailing-dot normalization.
func isAntigravityAICodeHost(rawURL string) bool {
	host, _, _, isIP := antigravityNormalizedURLHostAndPort(rawURL)
	if host == "" || isIP {
		return false
	}
	switch host {
	case "aicode.googleapis.com",
		"businessaicode.googleapis.com",
		"preprod-aicode.sandbox.googleapis.com":
		return true
	}
	return strings.HasSuffix(host, "-aicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".aicode.googleapis.com") ||
		strings.HasSuffix(host, "-businessaicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".businessaicode.googleapis.com")
}

func isValidAntigravityAICodeHost(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	if _, errIP := netip.ParseAddr(host); errIP == nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			isLower := ch >= 'a' && ch <= 'z'
			isDigit := ch >= '0' && ch <= '9'
			if !isLower && !isDigit && ch != '-' {
				return false
			}
		}
	}
	switch host {
	case "aicode.googleapis.com",
		"businessaicode.googleapis.com",
		"preprod-aicode.sandbox.googleapis.com":
		return true
	}
	return strings.HasSuffix(host, "-aicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".aicode.googleapis.com") ||
		strings.HasSuffix(host, "-businessaicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".businessaicode.googleapis.com")
}

// validateAntigravityCustomAICodeBaseURL validates and reconstructs a credential-supplied
// AICode base URL, strictly requiring HTTPS on a trusted Google AICode host without
// control characters, userinfo, path, query, fragment, non-443 port, or trailing dot.
func validateAntigravityCustomAICodeBaseURL(rawURL string) (string, bool) {
	if strings.IndexFunc(rawURL, unicode.IsControl) >= 0 {
		return "", false
	}
	trimmed := strings.Trim(rawURL, " ")
	if trimmed == "" || strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 || strings.ContainsAny(trimmed, "?#") {
		return "", false
	}
	trimmed = strings.TrimRight(trimmed, "/")
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return "", false
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", false
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return "", false
	}
	if parsed.Path != "" || parsed.RawPath != "" || parsed.Opaque != "" {
		return "", false
	}
	if parsed.Host == "" {
		return "", false
	}
	if strings.Contains(parsed.Host, ":") {
		splitHost, port, errSplit := net.SplitHostPort(parsed.Host)
		if errSplit != nil || splitHost == "" || port != "443" {
			return "", false
		}
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if !isValidAntigravityAICodeHost(host) {
		return "", false
	}
	return "https://" + host, true
}

// matchesAntigravityAICodeTargetHost reports whether candidateURL targets either a known
// Google AICode host or the resolved custom AICode target host (canonicalizing IPv4/IPv6
// literals, numeric ports, and IDNA/Punycode hostnames).
func matchesAntigravityAICodeTargetHost(candidateURL, aicodeTargetURL string) bool {
	if isAntigravityAICodeHost(candidateURL) {
		return true
	}
	candHost, candPort, candLoopback, candIsIP := antigravityNormalizedURLHostAndPort(candidateURL)
	targetHost, targetPort, targetLoopback, targetIsIP := antigravityNormalizedURLHostAndPort(aicodeTargetURL)
	if candHost == "" || targetHost == "" || candHost != targetHost {
		return false
	}
	if (candLoopback && targetLoopback) || (candIsIP && targetIsIP) {
		return candPort == targetPort
	}
	return true
}

// filterAntigravityNonAICodeBaseURLs strips Google AICode hosts and the resolved custom
// AICode target host from v1internal candidate URLs, falling back to defaultBaseURL
// when every candidate is excluded.
func filterAntigravityNonAICodeBaseURLs(baseURLs []string, aicodeTargetURL, defaultBaseURL string) []string {
	var out []string
	for _, raw := range baseURLs {
		if trimmed := strings.TrimRight(strings.TrimSpace(raw), "/"); trimmed != "" && !matchesAntigravityAICodeTargetHost(trimmed, aicodeTargetURL) {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		fallback := strings.TrimRight(strings.TrimSpace(defaultBaseURL), "/")
		if fallback != "" && !matchesAntigravityAICodeTargetHost(fallback, aicodeTargetURL) {
			return []string{fallback}
		}
	}
	return out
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
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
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
		mappedHTTP := mapAntigravityGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
		if mappedHTTP == http.StatusUnauthorized || mappedHTTP == http.StatusForbidden || rpcErr.IsScopeInsufficient {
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

// shouldOmitAntigravityUserProjectHeader delegates to the unified Hub 2.36.0
// host normalization and omission rules shared across Home and Quota.
func shouldOmitAntigravityUserProjectHeader(authMode, targetURL string) bool {
	return agauth.ShouldOmitUserProjectHeader(authMode, targetURL)
}

func doAntigravityAICodeGET(ctx context.Context, baseURL, path, proxyURL, accessToken, quotaProject, userAgent string) ([]byte, antigravityAICodeHTTPStatus, error) {
	return doAntigravityAICodeGETWithAuthMode(ctx, baseURL, path, proxyURL, accessToken, quotaProject, "", userAgent)
}

func doAntigravityAICodeGETWithAuthMode(ctx context.Context, baseURL, path, proxyURL, accessToken, quotaProject, authMode, userAgent string) ([]byte, antigravityAICodeHTTPStatus, error) {
	resolvedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if resolvedBase == "" {
		resolvedBase = strings.TrimRight(strings.TrimSpace(antigravityAICodeProdEndpoint), "/")
	}
	token := strings.TrimSpace(accessToken)
	if token == "" {
		return nil, antigravityAICodeHTTPStatusUnauthorized, fmt.Errorf("aicode probe %s: missing access token", path)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, cleanup, errClient := newAntigravityProbeHTTPClient(proxyURL)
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
	if ua := strings.TrimSpace(userAgent); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if qp := normalizeAntigravityQuotaProjectID(quotaProject); qp != "" && !shouldOmitAntigravityUserProjectHeader(authMode, targetURL) {
		req.Header.Set("X-Goog-User-Project", qp)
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
		errBody, errRead := io.ReadAll(io.LimitReader(resp.Body, maxErrBytes))
		if errRead != nil {
			return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode probe %s: read error response: %w", path, errRead)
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

func fetchAntigravityAICodeConfig(ctx context.Context, baseURL, proxyURL, accessToken, quotaProject, userAgent string) (*antigravityAICodeConfigResponse, antigravityAICodeHTTPStatus, error) {
	return fetchAntigravityAICodeConfigWithAuthMode(ctx, baseURL, proxyURL, accessToken, quotaProject, "", userAgent)
}

func fetchAntigravityAICodeConfigWithAuthMode(ctx context.Context, baseURL, proxyURL, accessToken, quotaProject, authMode, userAgent string) (*antigravityAICodeConfigResponse, antigravityAICodeHTTPStatus, error) {
	data, status, errGet := doAntigravityAICodeGETWithAuthMode(ctx, baseURL, antigravityAICodeFetchConfigPath, proxyURL, accessToken, quotaProject, authMode, userAgent)
	if errGet != nil {
		return nil, status, errGet
	}
	parsed, ok := parseAntigravityAICodeConfig(data)
	if !ok {
		return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode fetchConfig: invalid JSON response")
	}
	return parsed, antigravityAICodeHTTPStatusSuccess, nil
}

func fetchAntigravityAICodeLicenses(ctx context.Context, baseURL, proxyURL, accessToken, quotaProject, userAgent string) (*antigravityAICodeLicensesResponse, antigravityAICodeHTTPStatus, error) {
	return fetchAntigravityAICodeLicensesWithAuthMode(ctx, baseURL, proxyURL, accessToken, quotaProject, "", userAgent)
}

func fetchAntigravityAICodeLicensesWithAuthMode(ctx context.Context, baseURL, proxyURL, accessToken, quotaProject, authMode, userAgent string) (*antigravityAICodeLicensesResponse, antigravityAICodeHTTPStatus, error) {
	data, status, errGet := doAntigravityAICodeGETWithAuthMode(ctx, baseURL, antigravityAICodeFetchLicensesPath, proxyURL, accessToken, quotaProject, authMode, userAgent)
	if errGet != nil {
		return nil, status, errGet
	}
	parsed, invalidUserTier, ok := parseAntigravityAICodeLicensesDetailed(data)
	if invalidUserTier {
		return nil, antigravityAICodeHTTPStatusInvalidPayload, fmt.Errorf("AI Code FetchLicenses response has invalid or missing userTier")
	}
	if !ok {
		return nil, antigravityAICodeHTTPStatusTransientError, fmt.Errorf("aicode fetchLicenses: invalid JSON response")
	}
	if parsed.primaryUserTier() == "" {
		return nil, antigravityAICodeHTTPStatusInvalidPayload, fmt.Errorf("AI Code FetchLicenses response is missing userTier")
	}
	return parsed, antigravityAICodeHTTPStatusSuccess, nil
}

func parseAntigravityStrictBoolString(raw string) (bool, bool) {
	trimmed := strings.TrimSpace(raw)
	if strings.EqualFold(trimmed, "true") {
		return true, true
	}
	if strings.EqualFold(trimmed, "false") {
		return false, true
	}
	return false, false
}

func parseOptionalOJSONString(parent ojson.Result, key string) (string, bool) {
	node := parent.Get(key)
	if !node.Exists() || node.Type == ojson.Null {
		return "", true
	}
	if node.Type != ojson.String {
		return "", false
	}
	return strings.TrimSpace(node.String()), true
}

func parseOptionalOJSONBool(parent ojson.Result, key string) (bool, bool) {
	node := parent.Get(key)
	if !node.Exists() || node.Type == ojson.Null {
		return false, true
	}
	if node.Type != ojson.True && node.Type != ojson.False {
		return false, false
	}
	return node.Type == ojson.True, true
}

func parseOJSONInt32(res ojson.Result) (int32, bool) {
	v, ok := parseAntigravityExactJSONInt64(res)
	if !ok || v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false
	}
	return int32(v), true
}

func canonicalizeAntigravityAICodeModelProviderEnum(v int64) string {
	switch v {
	case 0:
		return "MODEL_PROVIDER_UNSPECIFIED"
	case 1:
		return "GOOGLE"
	case 2:
		return "ANTHROPIC"
	case 3:
		return "OTHER"
	case 4:
		return "OPENAI"
	default:
		return strconv.FormatInt(v, 10)
	}
}

func canonicalizeAntigravityAICodeThinkingLevelEnum(v int64) string {
	switch v {
	case 0:
		return "THINKING_LEVEL_UNSPECIFIED"
	case 1:
		return "MINIMAL"
	case 2:
		return "LOW"
	case 3:
		return "MEDIUM"
	case 4:
		return "HIGH"
	case 5:
		return "EXTRA_HIGH"
	case 6:
		return "XHIGH"
	default:
		return strconv.FormatInt(v, 10)
	}
}

func canonicalizeAntigravityAICodeModelFeatureEnum(v int64) string {
	switch v {
	case 0:
		return "FEATURE_UNSPECIFIED"
	case 1:
		return "IMAGE_INPUT"
	case 2:
		return "IMAGE_OUTPUT"
	case 3:
		return "JSON_SCHEMA_OUTPUT"
	case 4:
		return "BROWSE_AS_A_TOOL"
	case 5:
		return "SEARCH_AS_A_TOOL"
	case 6:
		return "TOP_P"
	case 7:
		return "AUDIO_INPUT"
	case 8:
		return "AUDIO_OUTPUT"
	case 9:
		return "CODE_EXECUTION"
	case 10:
		return "FUNCTION_CALLING"
	case 11:
		return "THINKING"
	case 12:
		return "THINKING_LEVEL"
	case 13:
		return "VIDEO_INPUT"
	case 14:
		return "DOCUMENT_INPUT"
	default:
		return strconv.FormatInt(v, 10)
	}
}

func parseOJSONEnumValue(node ojson.Result, canonicalize func(int64) string) (string, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return "", false
	}
	switch node.Type {
	case ojson.String:
		return strings.TrimSpace(node.String()), true
	case ojson.Number:
		v, ok := parseAntigravityExactJSONInt64(node)
		if !ok || v < math.MinInt32 || v > math.MaxInt32 {
			return "", false
		}
		if canonicalize != nil {
			return canonicalize(v), true
		}
		return strconv.FormatInt(v, 10), true
	default:
		return "", false
	}
}

// parseAICodeProtoFieldPair parses both the ProtoJSON camelCase field name and
// its proto snake_case alias using parseNode. When both are present and
// non-null, both are validated so a malformed snake_case field can never hide
// behind an absent or valid camelCase field, and camelCase takes precedence.
func parseAICodeProtoFieldPair[T any](obj ojson.Result, camelName, snakeName string, parseNode func(ojson.Result) (T, bool)) (T, bool, bool) {
	var zero T
	camelNode := obj.Get(camelName)
	snakeNode := obj.Get(snakeName)
	hasCamel := camelNode.Exists() && camelNode.Type != ojson.Null
	hasSnake := snakeNode.Exists() && snakeNode.Type != ojson.Null
	if !hasCamel && !hasSnake {
		return zero, false, true
	}
	var snakeVal T
	if hasSnake {
		v, okSnake := parseNode(snakeNode)
		if !okSnake {
			return zero, false, false
		}
		snakeVal = v
	}
	if hasCamel {
		v, okCamel := parseNode(camelNode)
		if !okCamel {
			return zero, false, false
		}
		return v, true, true
	}
	return snakeVal, true, true
}

func parseOJSONStringValue(node ojson.Result) (string, bool) {
	if node.Type != ojson.String {
		return "", false
	}
	return strings.TrimSpace(node.String()), true
}

func parseOJSONRawStringValue(node ojson.Result) (string, bool) {
	if node.Type != ojson.String {
		return "", false
	}
	return strings.Clone(node.String()), true
}

func parseOJSONBoolValue(node ojson.Result) (bool, bool) {
	if node.Type != ojson.True && node.Type != ojson.False {
		return false, false
	}
	return node.Type == ojson.True, true
}

func parseOJSONFlagBoolValue(node ojson.Result) (bool, bool) {
	switch node.Type {
	case ojson.True:
		return true, true
	case ojson.False:
		return false, true
	case ojson.String:
		return parseAntigravityStrictBoolString(node.Str)
	default:
		return false, false
	}
}

func parseOJSONFlagFloatValue(node ojson.Result) (float64, bool) {
	switch node.Type {
	case ojson.Number:
		v, errFloat := strconv.ParseFloat(strings.TrimSpace(node.Raw), 64)
		if errFloat != nil {
			return 0, false
		}
		return v, true
	case ojson.String:
		v, errFloat := strconv.ParseFloat(strings.TrimSpace(node.Str), 64)
		if errFloat != nil {
			return 0, false
		}
		return v, true
	default:
		return 0, false
	}
}

func parseOptionalOJSONStringArray(node ojson.Result, trimAndDropEmpty bool) ([]string, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return nil, true
	}
	if !node.IsArray() {
		return nil, false
	}
	var out []string
	for _, item := range node.Array() {
		if item.Type != ojson.String {
			return nil, false
		}
		if trimAndDropEmpty {
			if s := strings.TrimSpace(item.String()); s != "" {
				out = append(out, strings.Clone(s))
			}
			continue
		}
		out = append(out, strings.Clone(item.String()))
	}
	return out, true
}

func parseOptionalOJSONEnumArray(node ojson.Result, canonicalize func(int64) string) ([]string, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return nil, true
	}
	if !node.IsArray() {
		return nil, false
	}
	var out []string
	for _, item := range node.Array() {
		val, okVal := parseOJSONEnumValue(item, canonicalize)
		if !okVal {
			return nil, false
		}
		if val != "" {
			out = append(out, strings.Clone(val))
		}
	}
	return out, true
}

func parseAntigravityAICodeInt32Array(node ojson.Result) ([]int32, bool) {
	if !node.IsArray() {
		return nil, false
	}
	var out []int32
	for _, item := range node.Array() {
		parsedID, okID := parseOJSONInt32(item)
		if !okID {
			return nil, false
		}
		out = append(out, parsedID)
	}
	return out, true
}

func parseAntigravityAICodeInt32ListValue(node ojson.Result) ([]int32, bool) {
	if !node.IsObject() {
		return nil, false
	}
	vals := node.Get("values")
	if !vals.Exists() || vals.Type == ojson.Null {
		return nil, true
	}
	return parseAntigravityAICodeInt32Array(vals)
}

func parseAntigravityAICodeInt64ListValue(node ojson.Result) ([]int64, bool) {
	if !node.IsObject() {
		return nil, false
	}
	vals := node.Get("values")
	if !vals.Exists() || vals.Type == ojson.Null {
		return nil, true
	}
	if !vals.IsArray() {
		return nil, false
	}
	var out []int64
	for _, elem := range vals.Array() {
		parsedInt, okInt := parseAntigravityExactJSONInt64(elem)
		if !okInt {
			return nil, false
		}
		out = append(out, parsedInt)
	}
	return out, true
}

func parseAntigravityAICodeStringListValue(node ojson.Result) ([]string, bool) {
	if !node.IsObject() {
		return nil, false
	}
	return parseOptionalOJSONStringArray(node.Get("values"), false)
}

func parseAntigravityAICodeExperimentFlags(node ojson.Result) ([]antigravityAICodeExperimentFlag, bool) {
	if !node.IsArray() {
		return nil, false
	}
	var out []antigravityAICodeExperimentFlag
	for _, fItem := range node.Array() {
		if !fItem.IsObject() {
			return nil, false
		}
		flagName, okFlagName := parseOptionalOJSONString(fItem, "name")
		if !okFlagName {
			return nil, false
		}
		flag := antigravityAICodeExperimentFlag{
			Name: flagName,
		}
		if bv, hasBV, okBV := parseAICodeProtoFieldPair(fItem, "boolValue", "bool_value", parseOJSONFlagBoolValue); !okBV {
			return nil, false
		} else if hasBV {
			v := bv
			flag.BoolValue = &v
		}
		if fv, hasFV, okFV := parseAICodeProtoFieldPair(fItem, "floatValue", "float_value", parseOJSONFlagFloatValue); !okFV {
			return nil, false
		} else if hasFV {
			v := fv
			flag.FloatValue = &v
		}
		intVal, hasIntVal, okIntVal := parseAICodeProtoFieldPair(fItem, "intValue", "int_value", parseAntigravityExactJSONInt64)
		if !okIntVal {
			return nil, false
		}
		int32Val, hasInt32Val, okInt32Val := parseAICodeProtoFieldPair(fItem, "int32Value", "int32_value", parseOJSONInt32)
		if !okInt32Val {
			return nil, false
		}
		int64Val, hasInt64Val, okInt64Val := parseAICodeProtoFieldPair(fItem, "int64Value", "int64_value", parseAntigravityExactJSONInt64)
		if !okInt64Val {
			return nil, false
		}
		if hasIntVal {
			v := intVal
			flag.IntValue = &v
		} else if hasInt64Val {
			v := int64Val
			flag.IntValue = &v
		} else if hasInt32Val {
			v := int64(int32Val)
			flag.IntValue = &v
		}
		if sv, hasSV, okSV := parseAICodeProtoFieldPair(fItem, "stringValue", "string_value", parseOJSONRawStringValue); !okSV {
			return nil, false
		} else if hasSV {
			v := sv
			flag.StringValue = &v
		}
		if ilVals, hasIL, okIL := parseAICodeProtoFieldPair(fItem, "int32ListValue", "int32_list_value", parseAntigravityAICodeInt32ListValue); !okIL {
			return nil, false
		} else if hasIL {
			flag.Int32ListValue = ilVals
		}
		if i64Vals, hasI64L, okI64L := parseAICodeProtoFieldPair(fItem, "int64ListValue", "int64_list_value", parseAntigravityAICodeInt64ListValue); !okI64L {
			return nil, false
		} else if hasI64L {
			flag.Int64ListValue = i64Vals
		}
		if strVals, hasSL, okSL := parseAICodeProtoFieldPair(fItem, "stringListValue", "string_list_value", parseAntigravityAICodeStringListValue); !okSL {
			return nil, false
		} else if hasSL {
			flag.StringListValue = strVals
		}
		out = append(out, flag)
	}
	return out, true
}

type parsedAntigravityAICodeExperimentConfig struct {
	enabledExperimentIDs []int32
	experimentFlags      []antigravityAICodeExperimentFlag
}

func parseAntigravityAICodeExperimentConfig(node ojson.Result) (parsedAntigravityAICodeExperimentConfig, bool) {
	if !node.IsObject() {
		return parsedAntigravityAICodeExperimentConfig{}, false
	}
	ids, _, okIDs := parseAICodeProtoFieldPair(node, "enabledExperimentIds", "enabled_experiment_ids", parseAntigravityAICodeInt32Array)
	if !okIDs {
		return parsedAntigravityAICodeExperimentConfig{}, false
	}
	flags, _, okFlags := parseAICodeProtoFieldPair(node, "experimentFlags", "experiment_flags", parseAntigravityAICodeExperimentFlags)
	if !okFlags {
		return parsedAntigravityAICodeExperimentConfig{}, false
	}
	return parsedAntigravityAICodeExperimentConfig{
		enabledExperimentIDs: ids,
		experimentFlags:      flags,
	}, true
}

type parsedAntigravityAICodeExperienceSurfaceConfig struct {
	clientModelEnumName string
	disabled            bool
}

func parseAntigravityAICodeExperienceSurfaceConfig(node ojson.Result) (parsedAntigravityAICodeExperienceSurfaceConfig, bool) {
	if !node.IsObject() {
		return parsedAntigravityAICodeExperienceSurfaceConfig{}, false
	}
	scEnum, _, okSCEnum := parseAICodeProtoFieldPair(node, "clientModelEnumName", "client_model_enum_name", parseOJSONRawStringValue)
	scDisabled, okSCDisabled := parseOptionalOJSONBool(node, "disabled")
	if !okSCEnum || !okSCDisabled {
		return parsedAntigravityAICodeExperienceSurfaceConfig{}, false
	}
	return parsedAntigravityAICodeExperienceSurfaceConfig{
		clientModelEnumName: scEnum,
		disabled:            scDisabled,
	}, true
}

func parseAntigravityAICodeAvailableExperiences(node ojson.Result) ([]antigravityAICodeExperience, bool) {
	if !node.IsArray() {
		return nil, false
	}
	var out []antigravityAICodeExperience
	for _, eItem := range node.Array() {
		if !eItem.IsObject() {
			return nil, false
		}
		expName, okExpName := parseOptionalOJSONString(eItem, "name")
		topDisabled, okTopDisabled := parseOptionalOJSONBool(eItem, "disabled")
		topEnum, _, okTopEnum := parseAICodeProtoFieldPair(eItem, "clientModelEnumName", "client_model_enum_name", parseOJSONRawStringValue)
		if !okExpName || !okTopDisabled || !okTopEnum {
			return nil, false
		}
		var modelPtr *antigravityAICodeConfigModel
		if modelNode := eItem.Get("model"); modelNode.Exists() && modelNode.Type != ojson.Null {
			parsedModel, okModel := parseAntigravityAICodeConfigModel(modelNode)
			if !okModel {
				return nil, false
			}
			modelPtr = &parsedModel
		}
		sc, hasSC, okSC := parseAICodeProtoFieldPair(eItem, "surfaceConfig", "surface_config", parseAntigravityAICodeExperienceSurfaceConfig)
		if !okSC {
			return nil, false
		}
		clientEnum := sc.clientModelEnumName
		if clientEnum == "" {
			clientEnum = topEnum
		}
		out = append(out, antigravityAICodeExperience{
			Name:                expName,
			Model:               modelPtr,
			ClientModelEnumName: clientEnum,
			Disabled:            topDisabled || sc.disabled,
			HasSurfaceConfig:    hasSC,
		})
	}
	return out, true
}

func parseAntigravityAICodeAvailableModels(node ojson.Result) ([]antigravityAICodeConfigModel, bool) {
	if !node.IsArray() {
		return nil, false
	}
	var out []antigravityAICodeConfigModel
	for _, mItem := range node.Array() {
		if !mItem.IsObject() {
			return nil, false
		}
		parsedModel, okModel := parseAntigravityAICodeConfigModel(mItem)
		if !okModel {
			return nil, false
		}
		out = append(out, parsedModel)
	}
	return out, true
}

func parseAntigravityAICodeConfigModel(node ojson.Result) (antigravityAICodeConfigModel, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return antigravityAICodeConfigModel{}, true
	}
	if !node.IsObject() {
		return antigravityAICodeConfigModel{}, false
	}
	modelID, _, okModelID := parseAICodeProtoFieldPair(node, "modelId", "model_id", parseOJSONStringValue)
	name, okName := parseOptionalOJSONString(node, "name")
	modelName, _, okModelName := parseAICodeProtoFieldPair(node, "modelName", "model_name", parseOJSONStringValue)
	_, _, okClientEnum := parseAICodeProtoFieldPair(node, "clientModelEnumName", "client_model_enum_name", parseOJSONStringValue)
	_, _, okDisplayName := parseAICodeProtoFieldPair(node, "displayName", "display_name", parseOJSONStringValue)
	baseModelID, _, okBaseModelID := parseAICodeProtoFieldPair(node, "baseModelId", "base_model_id", parseOJSONStringValue)
	_, okVersion := parseOptionalOJSONString(node, "version")
	_, okDescription := parseOptionalOJSONString(node, "description")
	modelProvider, _, okProvider := parseAICodeProtoFieldPair(node, "modelProvider", "model_provider", func(n ojson.Result) (string, bool) {
		return parseOJSONEnumValue(n, canonicalizeAntigravityAICodeModelProviderEnum)
	})
	if !okModelID || !okName || !okModelName || !okClientEnum || !okDisplayName || !okBaseModelID || !okVersion || !okDescription || !okProvider {
		return antigravityAICodeConfigModel{}, false
	}
	if modelID == "" && modelName != "" {
		modelID = strings.TrimSpace(strings.TrimPrefix(modelName, "models/"))
	}
	if name == "" && modelName != "" {
		name = modelName
	}
	disabled, okDisabled := parseOptionalOJSONBool(node, "disabled")
	adaptiveThinking, _, okAdaptive := parseAICodeProtoFieldPair(node, "supportsAdaptiveThinking", "supports_adaptive_thinking", parseOJSONBoolValue)
	thoughtCirculation, _, okCirculation := parseAICodeProtoFieldPair(node, "supportsThoughtCirculation", "supports_thought_circulation", parseOJSONBoolValue)
	deferredTools, _, okDeferred := parseAICodeProtoFieldPair(node, "supportsDeferredToolLoading", "supports_deferred_tool_loading", parseOJSONBoolValue)
	midConvDev, _, okMidConvDev := parseAICodeProtoFieldPair(node, "supportsMidConversationDeveloperInstructions", "supports_mid_conversation_developer_instructions", parseOJSONBoolValue)
	if !okDisabled || !okAdaptive || !okCirculation || !okDeferred || !okMidConvDev {
		return antigravityAICodeConfigModel{}, false
	}
	levels, _, okLevels := parseAICodeProtoFieldPair(node, "supportedThinkingLevels", "supported_thinking_levels", func(n ojson.Result) ([]string, bool) {
		return parseOptionalOJSONEnumArray(n, canonicalizeAntigravityAICodeThinkingLevelEnum)
	})
	feats, _, okFeats := parseAICodeProtoFieldPair(node, "supportedFeatures", "supported_features", func(n ojson.Result) ([]string, bool) {
		return parseOptionalOJSONEnumArray(n, canonicalizeAntigravityAICodeModelFeatureEnum)
	})
	mimes, _, okMimes := parseAICodeProtoFieldPair(node, "agySupportedMimeTypes", "agy_supported_mime_types", func(n ojson.Result) ([]string, bool) {
		return parseOptionalOJSONStringArray(n, true)
	})
	if !okLevels || !okFeats || !okMimes {
		return antigravityAICodeConfigModel{}, false
	}
	inputLimit, _, okInputLimit := parseAICodeProtoFieldPair(node, "inputTokenLimit", "input_token_limit", parseOJSONInt32)
	outputLimit, _, okOutputLimit := parseAICodeProtoFieldPair(node, "outputTokenLimit", "output_token_limit", parseOJSONInt32)
	if !okInputLimit || !okOutputLimit {
		return antigravityAICodeConfigModel{}, false
	}
	return antigravityAICodeConfigModel{
		ModelID:                     modelID,
		Name:                        name,
		BaseModelID:                 baseModelID,
		InputTokenLimit:             int(inputLimit),
		OutputTokenLimit:            int(outputLimit),
		SupportedThinkingLevels:     levels,
		SupportedFeatures:           feats,
		ModelProvider:               modelProvider,
		AgySupportedMimeTypes:       mimes,
		Disabled:                    disabled,
		SupportsAdaptiveThinking:    adaptiveThinking,
		SupportsThoughtCirculation:  thoughtCirculation,
		SupportsDeferredToolLoading: deferredTools,
		SupportsMidConversationDeveloperInstructions: midConvDev,
	}, true
}

func parseAntigravityAICodeExperienceGroup(node ojson.Result) (*antigravityAICodeExperienceGroup, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return nil, true
	}
	if !node.IsObject() {
		return nil, false
	}
	defExp, _, okDef := parseAICodeProtoFieldPair(node, "defaultExperience", "default_experience", parseOJSONStringValue)
	if !okDef {
		return nil, false
	}
	names, _, okNames := parseAICodeProtoFieldPair(node, "experienceNames", "experience_names", func(n ojson.Result) ([]string, bool) {
		return parseOptionalOJSONStringArray(n, true)
	})
	if !okNames {
		return nil, false
	}
	group := &antigravityAICodeExperienceGroup{
		DefaultExperience: strings.Clone(defExp),
		ExperienceNames:   names,
	}
	if group.isEmpty() {
		return nil, true
	}
	return group, true
}

func parseAntigravityAICodeSurfaceConfig(node ojson.Result) (*antigravityAICodeSurfaceConfig, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return nil, true
	}
	if !node.IsObject() {
		return nil, false
	}
	getGroup := func(camel, snake string) (*antigravityAICodeExperienceGroup, bool) {
		group, _, okGroup := parseAICodeProtoFieldPair(node, camel, snake, parseAntigravityAICodeExperienceGroup)
		return group, okGroup
	}
	imgGen, okImgGen := getGroup("imageGenerationExperiences", "image_generation_experiences")
	commitMsg, okCommitMsg := getGroup("commitMessageExperiences", "commit_message_experiences")
	webSearch, okWebSearch := getGroup("webSearchExperiences", "web_search_experiences")
	agentExp, okAgentExp := getGroup("agentExperiences", "agent_experiences")
	flashLite, okFlashLite := getGroup("tieredFlashLiteExperiences", "tiered_flash_lite_experiences")
	flash, okFlash := getGroup("tieredFlashExperiences", "tiered_flash_experiences")
	pro, okPro := getGroup("tieredProExperiences", "tiered_pro_experiences")
	audio, okAudio := getGroup("audioTranscriptionExperiences", "audio_transcription_experiences")
	if !okImgGen || !okCommitMsg || !okWebSearch || !okAgentExp || !okFlashLite || !okFlash || !okPro || !okAudio {
		return nil, false
	}
	sc := &antigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    imgGen,
		CommitMessageExperiences:      commitMsg,
		WebSearchExperiences:          webSearch,
		AgentExperiences:              agentExp,
		TieredFlashLiteExperiences:    flashLite,
		TieredFlashExperiences:        flash,
		TieredProExperiences:          pro,
		AudioTranscriptionExperiences: audio,
	}
	if sc.isEmpty() {
		return nil, true
	}
	return sc, true
}

func parseAntigravityAICodeConfig(body []byte) (*antigravityAICodeConfigResponse, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return nil, false
	}
	top := ojson.ParseBytes(body)
	if !top.IsObject() {
		return nil, false
	}
	out := &antigravityAICodeConfigResponse{
		ModelToExperience: make(map[string]string),
	}
	if expCfg, hasExpCfg, okExpCfg := parseAICodeProtoFieldPair(top, "experimentConfig", "experiment_config", parseAntigravityAICodeExperimentConfig); !okExpCfg {
		return nil, false
	} else if hasExpCfg {
		out.EnabledExperimentIDs = expCfg.enabledExperimentIDs
		out.ExperimentFlags = expCfg.experimentFlags
	}
	boolFlags, okFlags := canonicalizeAntigravityAICodeBoolFlags(out.ExperimentFlags)
	if !okFlags {
		return nil, false
	}
	out.BoolFlags = boolFlags

	if exps, hasExps, okExps := parseAICodeProtoFieldPair(top, "availableExperiences", "available_experiences", parseAntigravityAICodeAvailableExperiences); !okExps {
		return nil, false
	} else if hasExps {
		out.AvailableExperiences = exps
		for _, exp := range exps {
			if !exp.Disabled && (exp.Model == nil || !exp.Model.Disabled) && exp.Name != "" {
				var keys []string
				if exp.Model != nil {
					keys = append(keys,
						normalizeAntigravityFetchedModelID(exp.Model.ModelID),
						normalizeAntigravityFetchedModelID(exp.Model.BaseModelID),
					)
				}
				if isKnownAntigravityAICodeClientModelEnumName(exp.ClientModelEnumName) {
					keys = append(keys, normalizeAntigravityFetchedModelID(exp.ClientModelEnumName))
				}
				for _, key := range keys {
					if key != "" {
						if _, exists := out.ModelToExperience[key]; !exists {
							out.ModelToExperience[key] = exp.Name
						}
					}
				}
			}
		}
	}
	if models, hasModels, okModels := parseAICodeProtoFieldPair(top, "availableModels", "available_models", parseAntigravityAICodeAvailableModels); !okModels {
		return nil, false
	} else if hasModels {
		out.AvailableModels = models
	}
	sc, _, okSC := parseAICodeProtoFieldPair(top, "agySurfaceConfig", "agy_surface_config", parseAntigravityAICodeSurfaceConfig)
	if !okSC {
		return nil, false
	}
	if !sc.isEmpty() {
		out.SurfaceConfig = sc
	}
	return out, true
}

func parseAntigravityAICodeLicenses(body []byte) (*antigravityAICodeLicensesResponse, bool) {
	parsed, invalidUserTier, ok := parseAntigravityAICodeLicensesDetailed(body)
	if invalidUserTier || !ok {
		return nil, false
	}
	return parsed, true
}

func parseAntigravityAICodeLicensesDetailed(body []byte) (*antigravityAICodeLicensesResponse, bool, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return nil, false, false
	}
	top := ojson.ParseBytes(body)
	if !top.IsObject() {
		return nil, false, false
	}
	out := &antigravityAICodeLicensesResponse{}
	if licenses := top.Get("licenses"); licenses.Exists() && licenses.Type != ojson.Null {
		if !licenses.IsArray() {
			return nil, false, false
		}
		for _, item := range licenses.Array() {
			if !item.IsObject() {
				return nil, false, false
			}
			userTier, _, okTier := parseAICodeProtoFieldPair(item, "userTier", "user_tier", parseOJSONStringValue)
			if !okTier {
				return nil, true, false
			}
			tierDisplayName, _, okDisplay := parseAICodeProtoFieldPair(item, "tierDisplayName", "tier_display_name", parseOJSONStringValue)
			if !okDisplay {
				return nil, false, false
			}
			lic := antigravityAICodeLicense{
				UserTier:        userTier,
				TierDisplayName: tierDisplayName,
			}
			if out.UserTier == "" && lic.UserTier != "" {
				out.UserTier = lic.UserTier
			}
			out.Licenses = append(out.Licenses, lic)
		}
	}
	return out, false, true
}

// validateAntigravityAICodeConfigCatalog enforces all 4 Hub 2.36.0 fetchConfig catalog gates:
//  1. Non-empty agySurfaceConfig
//  2. Non-empty availableExperiences
//  3. At least one experience carrying surfaceConfig
//  4. At least one enabled agent experience resolving to a known case-sensitive MODEL_* enum
func validateAntigravityAICodeConfigCatalog(cfg *antigravityAICodeConfigResponse) error {
	if cfg == nil || cfg.SurfaceConfig == nil || cfg.SurfaceConfig.isEmpty() {
		return fmt.Errorf("aicode fetchConfig response missing agySurfaceConfig")
	}
	if len(cfg.AvailableExperiences) == 0 {
		return fmt.Errorf("aicode fetchConfig response has no availableExperiences")
	}
	hasAnySurfaceConfig := false
	for _, exp := range cfg.AvailableExperiences {
		if exp.HasSurfaceConfig {
			hasAnySurfaceConfig = true
			break
		}
	}
	if !hasAnySurfaceConfig {
		return fmt.Errorf("aicode fetchConfig response has no experiences with surfaceConfig")
	}
	agentNames := make(map[string]struct{})
	if ag := cfg.SurfaceConfig.AgentExperiences; ag != nil {
		for _, name := range ag.ExperienceNames {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				agentNames[trimmed] = struct{}{}
			}
		}
		if def := strings.TrimSpace(ag.DefaultExperience); def != "" {
			agentNames[def] = struct{}{}
		}
	}
	for _, exp := range cfg.AvailableExperiences {
		if exp.Disabled || (exp.Model != nil && exp.Model.Disabled) || !exp.HasSurfaceConfig {
			continue
		}
		name := strings.TrimSpace(exp.Name)
		if name == "" {
			continue
		}
		if _, inAgent := agentNames[name]; !inAgent {
			continue
		}
		if isKnownAntigravityAICodeClientModelEnumName(exp.ClientModelEnumName) {
			return nil
		}
	}
	return fmt.Errorf("aicode fetchConfig response has no enabled agent experiences with known model enum")
}

// knownAntigravityModelEnums enumerates the exact case-sensitive Antigravity
// Model proto enum names shipped in Hub 2.36.0's model descriptor.
var knownAntigravityModelEnums = map[string]struct{}{
	"MODEL_GOOGLE_GEMINI_2_0_FLASH":          {},
	"MODEL_GOOGLE_GEMINI_2_5_PRO":            {},
	"MODEL_GOOGLE_GEMINI_2_5_FLASH":          {},
	"MODEL_GOOGLE_GEMINI_2_5_FLASH_LITE":     {},
	"MODEL_GOOGLE_GEMINI_2_5_FLASH_THINKING": {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH":          {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH_MINIMAL":  {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH_LOW":      {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH_MEDIUM":   {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH_HIGH":     {},
	"MODEL_GOOGLE_GEMINI_3_0_PRO":            {},
	"MODEL_GOOGLE_GEMINI_3_0_PRO_LOW":        {},
	"MODEL_GOOGLE_GEMINI_3_0_PRO_HIGH":       {},
	"MODEL_GOOGLE_GEMINI_3_0_PRO_IMAGE":      {},
	"MODEL_GEMINI_2_5_PRO":                   {},
	"MODEL_GEMINI_2_5_FLASH":                 {},
	"MODEL_GEMINI_2_5_FLASH_LITE":            {},
	"MODEL_GEMINI_2_5_FLASH_THINKING":        {},
	"MODEL_GEMINI_3_FLASH":                   {},
	"MODEL_GEMINI_3_FLASH_PREVIEW":           {},
	"MODEL_GEMINI_3_PRO":                     {},
	"MODEL_GEMINI_3_PRO_LOW":                 {},
	"MODEL_GEMINI_3_PRO_HIGH":                {},
	"MODEL_GEMINI_3_PRO_IMAGE":               {},
	"MODEL_GEMINI_3_1_PRO_LOW":               {},
	"MODEL_GEMINI_3_1_PRO_HIGH":              {},
	"MODEL_GEMINI_3_1_PRO_LOW_THINKING":      {},
	"MODEL_GEMINI_3_1_FLASH_IMAGE":           {},
	"MODEL_GEMINI_3_1_FLASH_LITE":            {},
	"MODEL_GEMINI_3_1_FLASH_LITE_PREVIEW":    {},
	"MODEL_GEMINI_3_5_FLASH_LITE":            {},
	"MODEL_GEMINI_3_6_FLASH":                 {},
	"MODEL_GEMINI_3_7_FLASH_MEDIUM":          {},
	"MODEL_GEMINI_3_8_FLASH_HIGH":            {},
	"MODEL_GEMINI_3_8_FLASH_TIERED":          {},
	"MODEL_GEMINI_4_ARGON_LOW":               {},
	"MODEL_GEMINI_4_ARGON_MEDIUM":            {},
	"MODEL_GEMINI_4_ARGON_HIGH":              {},
	"MODEL_GEMINI_4_CARBON_LOW":              {},
	"MODEL_GEMINI_4_CARBON_MEDIUM":           {},
	"MODEL_GEMINI_4_CARBON_HIGH":             {},
	"MODEL_GEMINI_4_HYDROGEN_LOW":            {},
	"MODEL_GEMINI_4_HYDROGEN_MEDIUM":         {},
	"MODEL_GEMINI_4_HYDROGEN_HIGH":           {},
	"MODEL_GEMINI_4_HYDROGEN_XHIGH":          {},
	"MODEL_GEMINI_4_NEON_LOW":                {},
	"MODEL_GEMINI_4_NEON_MEDIUM":             {},
	"MODEL_GEMINI_4_NEON_HIGH":               {},
	"MODEL_GEMINI_4_NEON_XHIGH":              {},
	"MODEL_CLAUDE_3_5_SONNET":                {},
	"MODEL_CLAUDE_3_7_SONNET":                {},
	"MODEL_CLAUDE_3_7_SONNET_THINKING":       {},
	"MODEL_CLAUDE_4_SONNET":                  {},
	"MODEL_CLAUDE_4_SONNET_THINKING":         {},
	"MODEL_CLAUDE_4_OPUS":                    {},
	"MODEL_CLAUDE_4_OPUS_THINKING":           {},
	"MODEL_CLAUDE_4_5_SONNET":                {},
	"MODEL_CLAUDE_4_5_SONNET_THINKING":       {},
	"MODEL_CLAUDE_4_5_OPUS":                  {},
	"MODEL_CLAUDE_4_5_OPUS_THINKING":         {},
	"MODEL_CLAUDE_4_6_SONNET":                {},
	"MODEL_CLAUDE_4_6_SONNET_THINKING":       {},
	"MODEL_CLAUDE_4_6_OPUS":                  {},
	"MODEL_CLAUDE_4_6_OPUS_THINKING":         {},
	"MODEL_CLAUDE_SONNET_4_5":                {},
	"MODEL_CLAUDE_SONNET_4_5_THINKING":       {},
	"MODEL_CLAUDE_OPUS_4_5":                  {},
	"MODEL_CLAUDE_OPUS_4_5_THINKING":         {},
	"MODEL_CLAUDE_SONNET_4_6":                {},
	"MODEL_CLAUDE_SONNET_4_6_THINKING":       {},
	"MODEL_CLAUDE_OPUS_4_6":                  {},
	"MODEL_CLAUDE_OPUS_4_6_THINKING":         {},
	"MODEL_CLAUDE_SONNET_5_5_LOW":            {},
	"MODEL_CLAUDE_SONNET_5_5_MEDIUM":         {},
	"MODEL_CLAUDE_SONNET_5_5_HIGH":           {},
	"MODEL_CLAUDE_SONNET_5_5_MAX":            {},
	"MODEL_CLAUDE_OPUS_5_5_LOW":              {},
	"MODEL_CLAUDE_OPUS_5_5_MEDIUM":           {},
	"MODEL_CLAUDE_OPUS_5_5_HIGH":             {},
	"MODEL_CLAUDE_OPUS_5_5_MAX":              {},
	"MODEL_OPENAI_GPT_OSS_120B_MEDIUM":       {},
	"MODEL_GPT_OSS_120B_MEDIUM":              {},
	"MODEL_CHAT_GPT_4_1_2025_04_14":          {},
	"MODEL_CHAT_20706":                       {},
	"MODEL_CHAT_23310":                       {},
	"MODEL_PLACEHOLDER_M18":                  {},
	"MODEL_PLACEHOLDER_M35":                  {},
	"MODEL_PLACEHOLDER_M36":                  {},
	"MODEL_PLACEHOLDER_M37":                  {},
	"MODEL_PLACEHOLDER_M47":                  {},
	"MODEL_PLACEHOLDER_M50":                  {},
	"MODEL_PLACEHOLDER_M99":                  {},
	"MODEL_PLACEHOLDER_M260":                 {},
	"MODEL_PLACEHOLDER_M354":                 {},
	"MODEL_PLACEHOLDER_M417":                 {},
	"MODEL_PLACEHOLDER_M418":                 {},
	"MODEL_PLACEHOLDER_M419":                 {},
	"MODEL_PLACEHOLDER_M422":                 {},
	"MODEL_PLACEHOLDER_M468":                 {},
	"MODEL_PLACEHOLDER_M526":                 {},
	"MODEL_PLACEHOLDER_M650":                 {},
	"MODEL_PLACEHOLDER_M660":                 {},
	"MODEL_PLACEHOLDER_M667":                 {},
	"MODEL_PLACEHOLDER_M669":                 {},
	"MODEL_PLACEHOLDER_M700":                 {},
	"MODEL_PLACEHOLDER_M701":                 {},
}

func isKnownAntigravityAICodeClientModelEnumName(raw string) bool {
	if raw == "" || raw == "MODEL_UNSPECIFIED" {
		return false
	}
	_, ok := knownAntigravityModelEnums[raw]
	return ok
}

func filterAntigravityAICodeExperienceGroup(g *antigravityAICodeExperienceGroup, disabledExpNames map[string]struct{}) *antigravityAICodeExperienceGroup {
	normalized := g.normalize()
	if normalized == nil {
		return nil
	}
	if len(disabledExpNames) == 0 {
		return normalized
	}
	var names []string
	for _, name := range normalized.ExperienceNames {
		if _, isDisabled := disabledExpNames[name]; isDisabled {
			continue
		}
		names = append(names, strings.Clone(name))
	}
	defaultExp := normalized.DefaultExperience
	if _, isDisabled := disabledExpNames[defaultExp]; isDisabled {
		defaultExp = ""
	}
	filtered := &antigravityAICodeExperienceGroup{
		ExperienceNames:   names,
		DefaultExperience: defaultExp,
	}
	if filtered.isEmpty() {
		return nil
	}
	return filtered
}

func filterAntigravityAICodeSurfaceConfig(c *antigravityAICodeSurfaceConfig, disabledExpNames map[string]struct{}) *antigravityAICodeSurfaceConfig {
	if c == nil {
		return nil
	}
	filtered := &antigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    filterAntigravityAICodeExperienceGroup(c.ImageGenerationExperiences, disabledExpNames),
		CommitMessageExperiences:      filterAntigravityAICodeExperienceGroup(c.CommitMessageExperiences, disabledExpNames),
		WebSearchExperiences:          filterAntigravityAICodeExperienceGroup(c.WebSearchExperiences, disabledExpNames),
		AgentExperiences:              filterAntigravityAICodeExperienceGroup(c.AgentExperiences, disabledExpNames),
		TieredFlashLiteExperiences:    filterAntigravityAICodeExperienceGroup(c.TieredFlashLiteExperiences, disabledExpNames),
		TieredFlashExperiences:        filterAntigravityAICodeExperienceGroup(c.TieredFlashExperiences, disabledExpNames),
		TieredProExperiences:          filterAntigravityAICodeExperienceGroup(c.TieredProExperiences, disabledExpNames),
		AudioTranscriptionExperiences: filterAntigravityAICodeExperienceGroup(c.AudioTranscriptionExperiences, disabledExpNames),
	}
	if filtered.isEmpty() {
		return nil
	}
	return filtered
}

func mergeAntigravityAICodeConfigIntoHints(base antigravityModelCapabilityHints, cfg *antigravityAICodeConfigResponse, licenses *antigravityAICodeLicensesResponse, allowAuthoritativeEmpty bool) antigravityModelCapabilityHints {
	out := base.clone()
	out.modelEnums = maps.Clone(base.modelEnums)
	if len(base.thinkingGroups) > 0 {
		out.thinkingGroups = make(map[string]map[string]int, len(base.thinkingGroups))
		for group, levels := range base.thinkingGroups {
			out.thinkingGroups[group] = maps.Clone(levels)
		}
	}
	out.thinkingWebSearch = maps.Clone(base.thinkingWebSearch)

	if cfg != nil {
		var disabledExpNames map[string]struct{}
		enabledModelsAdded := 0
		mergeModel := func(m antigravityAICodeConfigModel, clientEnum string) {
			if m.Disabled {
				return
			}
			modelID := strings.TrimSpace(m.ModelID)
			if modelID == "" && strings.TrimSpace(m.Name) != "" {
				modelID = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Name), "models/"))
			}
			normID := normalizeAntigravityFetchedModelID(modelID)
			if normID == "" {
				return
			}
			if out.ModelIDs == nil {
				out.ModelIDs = make(map[string]struct{})
			}
			out.ModelIDs[normID] = struct{}{}
			enabledModelsAdded++

			// Enforce exact case-sensitive Hub 2.36.0 proto enum whitelist per entry
			// without TrimSpace so padded/unknown/placeholder enums are never published.
			if isKnownAntigravityAICodeClientModelEnumName(clientEnum) && len(clientEnum) <= antigravityMaxModelIDBytes {
				if out.modelEnums == nil {
					out.modelEnums = make(map[string]string)
				}
				if out.modelEnums[modelID] == "" && out.modelEnums[normID] == "" {
					out.modelEnums[strings.Clone(modelID)] = strings.Clone(clientEnum)
				}
			}

			for _, feat := range m.SupportedFeatures {
				if strings.EqualFold(strings.TrimSpace(feat), "SEARCH_AS_A_TOOL") {
					if out.WebSearchModelIDs == nil {
						out.WebSearchModelIDs = make(map[string]struct{})
					}
					out.WebSearchModelIDs[normID] = struct{}{}
					break
				}
			}
			if m.SupportsAdaptiveThinking {
				if out.AdaptiveThinkingModelIDs == nil {
					out.AdaptiveThinkingModelIDs = make(map[string]struct{})
				}
				out.AdaptiveThinkingModelIDs[normID] = struct{}{}
			}
			if m.SupportsThoughtCirculation {
				if out.ThoughtCirculationModelIDs == nil {
					out.ThoughtCirculationModelIDs = make(map[string]struct{})
				}
				out.ThoughtCirculationModelIDs[normID] = struct{}{}
			}
			if m.SupportsDeferredToolLoading {
				if out.DeferredToolLoadingModelIDs == nil {
					out.DeferredToolLoadingModelIDs = make(map[string]struct{})
				}
				out.DeferredToolLoadingModelIDs[normID] = struct{}{}
			}
			if m.SupportsMidConversationDeveloperInstructions {
				if out.MidConversationDeveloperInstructionsModelIDs == nil {
					out.MidConversationDeveloperInstructionsModelIDs = make(map[string]struct{})
				}
				out.MidConversationDeveloperInstructionsModelIDs[normID] = struct{}{}
			}
		}

		hasAvailableExperiences := len(cfg.AvailableExperiences) > 0
		var freshExperiences map[string]string
		if hasAvailableExperiences {
			freshExperiences = make(map[string]string)
		}
		var disabledModelKeys map[string]struct{}
		for _, exp := range cfg.AvailableExperiences {
			var expKeys []string
			if exp.Model != nil {
				trimmedName := strings.TrimSpace(exp.Model.Name)
				strippedName := strings.TrimPrefix(trimmedName, "models/")
				expKeys = append(expKeys, exp.Model.ModelID, strippedName, trimmedName, exp.Model.BaseModelID)
			}
			if isKnownAntigravityAICodeClientModelEnumName(exp.ClientModelEnumName) {
				expKeys = append(expKeys, exp.ClientModelEnumName)
			}

			if exp.Disabled || (exp.Model != nil && exp.Model.Disabled) {
				if expName := strings.TrimSpace(exp.Name); expName != "" {
					if disabledExpNames == nil {
						disabledExpNames = make(map[string]struct{})
					}
					disabledExpNames[expName] = struct{}{}
				}
				for _, rawKey := range expKeys {
					if normKey := normalizeAntigravityFetchedModelID(rawKey); normKey != "" {
						if disabledModelKeys == nil {
							disabledModelKeys = make(map[string]struct{})
						}
						disabledModelKeys[normKey] = struct{}{}
					}
				}
				continue
			}
			if exp.Model != nil {
				mergeModel(*exp.Model, exp.ClientModelEnumName)
			}
			expName := strings.TrimSpace(exp.Name)
			if expName == "" {
				continue
			}
			for _, rawKey := range expKeys {
				normKey := normalizeAntigravityFetchedModelID(rawKey)
				if normKey == "" {
					continue
				}
				if freshExperiences == nil {
					freshExperiences = make(map[string]string)
				}
				if _, exists := freshExperiences[normKey]; !exists {
					freshExperiences[normKey] = strings.Clone(expName)
				}
			}
		}
		for rawKey, rawExp := range cfg.ModelToExperience {
			normKey := normalizeAntigravityFetchedModelID(rawKey)
			expName := strings.TrimSpace(rawExp)
			if normKey == "" || expName == "" {
				continue
			}
			if _, isDisabledExp := disabledExpNames[expName]; isDisabledExp {
				continue
			}
			if _, isDisabledKey := disabledModelKeys[normKey]; isDisabledKey {
				continue
			}
			if freshExperiences == nil {
				freshExperiences = make(map[string]string)
			}
			if _, exists := freshExperiences[normKey]; !exists {
				freshExperiences[normKey] = strings.Clone(expName)
			}
		}
		if hasAvailableExperiences || len(freshExperiences) > 0 {
			out.AICodeExperiences = freshExperiences
		}
		for _, m := range cfg.AvailableModels {
			mergeModel(m, "")
		}
		if enabledModelsAdded > 0 {
			synthesizeAntigravityOrchestratorModels(out.ModelIDs, out.modelEnums, out.WebSearchModelIDs)
		}
		// Authoritative empty catalog (either empty lists or all items disabled) produces
		// a non-nil empty ModelIDs map and clears stale model capabilities.
		if allowAuthoritativeEmpty && enabledModelsAdded == 0 {
			out.ModelIDs = make(map[string]struct{})
			out.modelEnums = make(map[string]string)
			out.WebSearchModelIDs = make(map[string]struct{})
			out.thinkingGroups = nil
			out.thinkingWebSearch = nil
			out.DeprecatedModelReroutes = nil
			out.DeprecatedModelEnums = nil
			out.AdaptiveThinkingModelIDs = nil
			out.ThoughtCirculationModelIDs = nil
			out.DeferredToolLoadingModelIDs = nil
			out.MidConversationDeveloperInstructionsModelIDs = nil
			out.ModelThinkingLevels = nil
			out.AICodeExperiences = nil
		}
		out.AICodeSurfaceConfig = filterAntigravityAICodeSurfaceConfig(cfg.SurfaceConfig, disabledExpNames)
		out.AICodeExperimentFlags = cfg.experimentBoolFlags()
		out.AICodeFlagsLoaded = true
	}
	if licenses != nil {
		out.AICodeUserTier = licenses.primaryUserTier()
	}
	return out
}

func parseAntigravityModelCapabilityHints(body []byte) (antigravityModelCapabilityHints, bool) {
	if !ojson.ValidBytes(body) {
		return antigravityModelCapabilityHints{}, false
	}
	root := ojson.ParseBytes(body)
	if !root.IsObject() {
		return antigravityModelCapabilityHints{}, false
	}

	var hints antigravityModelCapabilityHints
	var webSearchItems []ojson.Result
	hints.WebSearchModelIDs = make(map[string]struct{})
	if webSearch := root.Get("webSearchModelIds"); webSearch.Exists() && webSearch.Type != ojson.Null {
		webSearchItems = webSearch.Array()
		if !webSearch.IsArray() || len(webSearchItems) > antigravityMaxCatalogModels {
			return antigravityModelCapabilityHints{}, false
		}
		for _, item := range webSearchItems {
			if item.Type != ojson.String {
				return antigravityModelCapabilityHints{}, false
			}
			if id := normalizeAntigravityFetchedModelID(item.Str); id != "" {
				hints.WebSearchModelIDs[id] = struct{}{}
			}
		}
	}

	if catalog := root.Get("models"); catalog.Exists() && catalog.Type != ojson.Null {
		items := catalog.Map()
		if !catalog.IsObject() || len(items) > antigravityMaxCatalogModels {
			return antigravityModelCapabilityHints{}, false
		}
		hints.ModelIDs = make(map[string]struct{}, len(items))
		hints.modelEnums = make(map[string]string)
		for id, item := range items {
			if normalized := normalizeAntigravityFetchedModelID(id); normalized != "" {
				hints.ModelIDs[normalized] = struct{}{}
				if item.IsObject() {
					if item.Get("supportsAdaptiveThinking").Type == ojson.True {
						if hints.AdaptiveThinkingModelIDs == nil {
							hints.AdaptiveThinkingModelIDs = make(map[string]struct{})
						}
						hints.AdaptiveThinkingModelIDs[normalized] = struct{}{}
					}
					if item.Get("supportsThoughtCirculation").Type == ojson.True {
						if hints.ThoughtCirculationModelIDs == nil {
							hints.ThoughtCirculationModelIDs = make(map[string]struct{})
						}
						hints.ThoughtCirculationModelIDs[normalized] = struct{}{}
					}
					if item.Get("supportsDeferredToolLoading").Type == ojson.True {
						if hints.DeferredToolLoadingModelIDs == nil {
							hints.DeferredToolLoadingModelIDs = make(map[string]struct{})
						}
						hints.DeferredToolLoadingModelIDs[normalized] = struct{}{}
					}
					if item.Get("supportsMidConversationDeveloperInstructions").Type == ojson.True ||
						item.Get("supports_mid_conversation_developer_instructions").Type == ojson.True {
						if hints.MidConversationDeveloperInstructionsModelIDs == nil {
							hints.MidConversationDeveloperInstructionsModelIDs = make(map[string]struct{})
						}
						hints.MidConversationDeveloperInstructionsModelIDs[normalized] = struct{}{}
					}
					if level := parseAntigravityModelThinkingLevel(item); level != "" {
						if hints.ModelThinkingLevels == nil {
							hints.ModelThinkingLevels = make(map[string]string)
						}
						hints.ModelThinkingLevels[normalized] = level
					}
				}
			}
			if id == "" || len(id) > antigravityMaxModelIDBytes {
				continue
			}
			value := item.Get("model")
			if value.Type == ojson.String && len(value.Str) <= antigravityMaxModelIDBytes && strings.TrimSpace(value.Str) != "" {
				hints.modelEnums[strings.Clone(id)] = strings.Clone(value.Str)
			}
		}
		hints.thinkingGroups = parseAntigravityThinkingGroups(root.Get("groupedModels"), items)
		hints.thinkingWebSearch = antigravityThinkingWebSearch(hints.thinkingGroups, webSearchItems)
		synthesizeAntigravityOrchestratorModels(hints.ModelIDs, hints.modelEnums, hints.WebSearchModelIDs)
	}

	deprecatedReroutes, deprecatedEnums, okDeprecated := parseAntigravityDeprecatedModels(root)
	if !okDeprecated {
		return antigravityModelCapabilityHints{}, false
	}
	hints.DeprecatedModelReroutes = deprecatedReroutes
	hints.DeprecatedModelEnums = deprecatedEnums
	return hints, true
}

func parseAntigravityDeprecatedModels(top ojson.Result) (map[string]string, map[string]string, bool) {
	deprecatedResult := top.Get("deprecatedModelIds")
	if !deprecatedResult.Exists() {
		deprecatedResult = top.Get("deprecated_model_ids")
	}
	if !deprecatedResult.Exists() || deprecatedResult.Type == ojson.Null {
		return nil, nil, true
	}
	if !deprecatedResult.IsObject() {
		return nil, nil, false
	}
	depMap := deprecatedResult.Map()
	if len(depMap) > antigravityMaxCatalogModels {
		return nil, nil, false
	}
	var reroutes map[string]string
	var enums map[string]string
	for oldID, entry := range depMap {
		if !entry.IsObject() {
			continue
		}
		normOld := normalizeAntigravityFetchedModelID(oldID)
		if normOld == "" {
			continue
		}
		newIDVal := entry.Get("newModelId")
		if !newIDVal.Exists() {
			newIDVal = entry.Get("new_model_id")
		}
		if newIDVal.Type != ojson.String {
			continue
		}
		newID := strings.TrimSpace(newIDVal.Str)
		normNew := normalizeAntigravityFetchedModelID(newID)
		if normNew == "" || normNew == normOld {
			continue
		}
		if reroutes == nil {
			reroutes = make(map[string]string)
		}
		reroutes[normOld] = strings.Clone(newID)
		newEnumVal := entry.Get("newModelEnum")
		if !newEnumVal.Exists() {
			newEnumVal = entry.Get("new_model_enum")
		}
		if newEnumVal.Type == ojson.String {
			newEnum := strings.TrimSpace(newEnumVal.Str)
			if newEnum != "" && len(newEnum) <= antigravityMaxModelIDBytes {
				if enums == nil {
					enums = make(map[string]string)
				}
				enums[normOld] = strings.Clone(newEnum)
			}
		}
	}
	return reroutes, enums, true
}

func synthesizeAntigravityOrchestratorModels(modelIDs map[string]struct{}, modelEnums map[string]string, webSearchModels map[string]struct{}) {
	if modelIDs == nil {
		return
	}
	type synthSpec struct {
		baseID      string
		synthID     string
		defaultEnum string
	}
	specs := []synthSpec{
		{baseID: antigravityOrchestratorBaseProModelID, synthID: antigravityOrchestratorProModelID, defaultEnum: antigravityOrchestratorProModelEnum},
		{baseID: antigravityOrchestratorBaseProModelID, synthID: antigravityOrchestratorProG1ModelID, defaultEnum: antigravityOrchestratorProModelEnum},
		{baseID: antigravityOrchestratorBaseFlashModelID, synthID: antigravityOrchestratorWorkerModelID, defaultEnum: antigravityOrchestratorWorkerModelEnum},
	}
	for _, spec := range specs {
		if _, hasBase := modelIDs[spec.baseID]; !hasBase {
			continue
		}
		modelIDs[spec.synthID] = struct{}{}
		if modelEnums != nil {
			if existing := strings.TrimSpace(modelEnums[spec.synthID]); existing == "" {
				modelEnums[spec.synthID] = spec.defaultEnum
			}
		}
		if webSearchModels != nil {
			if _, hasWebSearch := webSearchModels[spec.baseID]; hasWebSearch {
				webSearchModels[spec.synthID] = struct{}{}
			}
		}
	}
}

func buildPersistedAntigravityModelSet(set map[string]struct{}) []any {
	if len(set) == 0 {
		return nil
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		if normalized := normalizeAntigravityFetchedModelID(id); normalized != "" {
			ids = append(ids, normalized)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	items := make([]any, len(ids))
	for i, id := range ids {
		items[i] = id
	}
	return items
}

func buildPersistedAntigravityAICodeExperienceGroup(g *antigravityAICodeExperienceGroup) map[string]any {
	normalized := g.normalize()
	if normalized == nil {
		return nil
	}
	out := make(map[string]any)
	if len(normalized.ExperienceNames) > 0 {
		names := make([]any, len(normalized.ExperienceNames))
		for i, name := range normalized.ExperienceNames {
			names[i] = name
		}
		out["experienceNames"] = names
	}
	if normalized.DefaultExperience != "" {
		out["defaultExperience"] = normalized.DefaultExperience
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildPersistedAntigravityAICodeSurfaceConfig(sc *antigravityAICodeSurfaceConfig) map[string]any {
	if sc.isEmpty() {
		return nil
	}
	out := make(map[string]any)
	add := func(key string, g *antigravityAICodeExperienceGroup) {
		if persisted := buildPersistedAntigravityAICodeExperienceGroup(g); len(persisted) > 0 {
			out[key] = persisted
		}
	}
	add("imageGenerationExperiences", sc.ImageGenerationExperiences)
	add("commitMessageExperiences", sc.CommitMessageExperiences)
	add("webSearchExperiences", sc.WebSearchExperiences)
	add("agentExperiences", sc.AgentExperiences)
	add("tieredFlashLiteExperiences", sc.TieredFlashLiteExperiences)
	add("tieredFlashExperiences", sc.TieredFlashExperiences)
	add("tieredProExperiences", sc.TieredProExperiences)
	add("audioTranscriptionExperiences", sc.AudioTranscriptionExperiences)
	if len(out) == 0 {
		return nil
	}
	return out
}

func appendPersistedAntigravityDeprecatedHints(value map[string]any, hints antigravityModelCapabilityHints) {
	if value == nil {
		return
	}
	if routeFP := strings.TrimSpace(hints.routeFingerprint); routeFP != "" {
		value["route_fingerprint"] = routeFP
	}
	if grantFP := strings.TrimSpace(hints.grantFingerprint); grantFP != "" {
		value["grant_fingerprint"] = grantFP
	}
	if len(hints.DeprecatedModelReroutes) > 0 {
		reroutes := make(map[string]any, len(hints.DeprecatedModelReroutes))
		for oldID, newID := range hints.DeprecatedModelReroutes {
			normOld := normalizeAntigravityFetchedModelID(oldID)
			trimmedNew := strings.TrimSpace(newID)
			normNew := normalizeAntigravityFetchedModelID(trimmedNew)
			if normOld != "" && normNew != "" && normNew != normOld {
				reroutes[normOld] = trimmedNew
			}
		}
		if len(reroutes) > 0 {
			value["deprecated_model_reroutes"] = reroutes
		}
	}
	if len(hints.DeprecatedModelEnums) > 0 {
		enums := make(map[string]any, len(hints.DeprecatedModelEnums))
		for oldID, newEnum := range hints.DeprecatedModelEnums {
			normOld := normalizeAntigravityFetchedModelID(oldID)
			trimmedEnum := strings.TrimSpace(newEnum)
			if normOld != "" && trimmedEnum != "" && len(trimmedEnum) <= antigravityMaxModelIDBytes {
				enums[normOld] = trimmedEnum
			}
		}
		if len(enums) > 0 {
			value["deprecated_model_enums"] = enums
		}
	}
	if items := buildPersistedAntigravityModelSet(hints.AdaptiveThinkingModelIDs); len(items) > 0 {
		value["adaptiveThinkingModelIds"] = items
	}
	if items := buildPersistedAntigravityModelSet(hints.ThoughtCirculationModelIDs); len(items) > 0 {
		value["thoughtCirculationModelIds"] = items
	}
	if items := buildPersistedAntigravityModelSet(hints.DeferredToolLoadingModelIDs); len(items) > 0 {
		value["deferredToolLoadingModelIds"] = items
	}
	if items := buildPersistedAntigravityModelSet(hints.MidConversationDeveloperInstructionsModelIDs); len(items) > 0 {
		value["midConversationDeveloperInstructionsModelIds"] = items
	}
	if len(hints.ModelThinkingLevels) > 0 {
		levels := make(map[string]any, len(hints.ModelThinkingLevels))
		for k, v := range hints.ModelThinkingLevels {
			normKey := normalizeAntigravityFetchedModelID(k)
			normVal := normalizeAntigravityThinkingLevel(v)
			if normKey != "" && normVal != "" {
				levels[normKey] = normVal
			}
		}
		if len(levels) > 0 {
			value["modelThinkingLevels"] = levels
		}
	}
	if len(hints.AICodeExperiences) > 0 {
		exps := make(map[string]any, len(hints.AICodeExperiences))
		for k, v := range hints.AICodeExperiences {
			normKey := normalizeAntigravityFetchedModelID(k)
			trimmedVal := strings.TrimSpace(v)
			if normKey != "" && trimmedVal != "" && len(trimmedVal) <= antigravityMaxModelIDBytes {
				exps[normKey] = trimmedVal
			}
		}
		if len(exps) > 0 {
			value["aicode_experiences"] = exps
		}
	}
	if tier := strings.TrimSpace(hints.AICodeUserTier); tier != "" {
		value["aicode_user_tier"] = tier
		if tierEP := antigravityAICodeEndpointFingerprint(hints.AICodeUserTierEndpoint); tierEP != "" {
			value["aicode_user_tier_endpoint"] = tierEP
		}
	}
	if len(hints.AICodeExperimentFlags) > 0 {
		flags := make(map[string]any, len(hints.AICodeExperimentFlags))
		for k, v := range hints.AICodeExperimentFlags {
			if trimmedKey := strings.TrimSpace(k); trimmedKey != "" {
				flags[trimmedKey] = v
			}
		}
		if len(flags) > 0 {
			value["aicode_experiment_flags"] = flags
		}
	}
	if hints.AICodeFlagsLoaded {
		value["aicode_flags_loaded"] = true
	}
	if persistedSC := buildPersistedAntigravityAICodeSurfaceConfig(hints.AICodeSurfaceConfig); len(persistedSC) > 0 {
		value["aicode_surface_config"] = persistedSC
	}
	if hints.aicodeKVVersion > 0 && hints.hasAICodeMetadata() {
		value["aicode_kv_version"] = hints.aicodeKVVersion
	}
}

func populatePersistedAntigravityExtendedHints(rawMap map[string]any, hints *antigravityModelCapabilityHints) {
	if rawMap == nil || hints == nil {
		return
	}
	hints.DeprecatedModelReroutes = parsePersistedAntigravityStringMap(rawMap["deprecated_model_reroutes"], true)
	hints.DeprecatedModelEnums = parsePersistedAntigravityStringMap(rawMap["deprecated_model_enums"], false)
	hints.AdaptiveThinkingModelIDs = parsePersistedOptionalAntigravityModelSet(rawMap, "adaptiveThinkingModelIds", "adaptive_thinking_model_ids")
	hints.ThoughtCirculationModelIDs = parsePersistedOptionalAntigravityModelSet(rawMap, "thoughtCirculationModelIds", "thought_circulation_model_ids")
	hints.DeferredToolLoadingModelIDs = parsePersistedOptionalAntigravityModelSet(rawMap, "deferredToolLoadingModelIds", "deferred_tool_loading_model_ids")
	hints.MidConversationDeveloperInstructionsModelIDs = parsePersistedOptionalAntigravityModelSet(rawMap, "midConversationDeveloperInstructionsModelIds", "mid_conversation_developer_instructions_model_ids")
	rawThinkingLevels := rawMap["modelThinkingLevels"]
	if rawThinkingLevels == nil {
		rawThinkingLevels = rawMap["model_thinking_levels"]
	}
	hints.ModelThinkingLevels = parsePersistedAntigravityThinkingLevelMap(rawThinkingLevels)
	hints.AICodeExperiences = parsePersistedAntigravityStringMap(rawMap["aicode_experiences"], false)
	hints.AICodeSurfaceConfig = parsePersistedAntigravityAICodeSurfaceConfig(rawMap["aicode_surface_config"])
	if tier, okTier := rawMap["aicode_user_tier"].(string); okTier {
		hints.AICodeUserTier = strings.TrimSpace(tier)
	}
	if tierEP, okEP := rawMap["aicode_user_tier_endpoint"].(string); okEP && hints.AICodeUserTier != "" {
		hints.AICodeUserTierEndpoint = antigravityAICodeEndpointFingerprint(tierEP)
	}
	hints.AICodeExperimentFlags = parsePersistedAntigravityBoolMap(rawMap["aicode_experiment_flags"])
	if loaded, okLoaded := rawMap["aicode_flags_loaded"].(bool); okLoaded {
		hints.AICodeFlagsLoaded = loaded
	}
	if hints.hasAICodeMetadata() {
		if kvVer := parsePersistedAntigravityInt64(rawMap["aicode_kv_version"]); kvVer > 0 {
			hints.aicodeKVVersion = kvVer
		}
	}
	if routeFP, okRoute := rawMap["route_fingerprint"].(string); okRoute {
		hints.routeFingerprint = strings.TrimSpace(routeFP)
	}
	if grantFP, okGrant := rawMap["grant_fingerprint"].(string); okGrant {
		hints.grantFingerprint = strings.TrimSpace(grantFP)
	}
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

func parsePersistedOptionalAntigravityModelSet(rawMap map[string]any, keys ...string) map[string]struct{} {
	for _, key := range keys {
		raw, exists := rawMap[key]
		if !exists || raw == nil {
			continue
		}
		if set, ok := parsePersistedAntigravityModelSet(raw); ok && len(set) > 0 {
			return set
		}
	}
	return nil
}

func parsePersistedAntigravityModelSet(raw any) (map[string]struct{}, bool) {
	switch items := raw.(type) {
	case []any:
		set := make(map[string]struct{}, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			if normalized := normalizeAntigravityFetchedModelID(s); normalized != "" {
				set[normalized] = struct{}{}
			}
		}
		return set, true
	case []string:
		set := make(map[string]struct{}, len(items))
		for _, s := range items {
			if normalized := normalizeAntigravityFetchedModelID(s); normalized != "" {
				set[normalized] = struct{}{}
			}
		}
		return set, true
	default:
		return nil, false
	}
}

func parsePersistedAntigravityBoolMap(raw any) map[string]bool {
	if raw == nil {
		return nil
	}
	var out map[string]bool
	switch entries := raw.(type) {
	case map[string]any:
		for k, v := range entries {
			trimmedKey := strings.TrimSpace(k)
			if trimmedKey == "" {
				continue
			}
			if b, ok := v.(bool); ok {
				if out == nil {
					out = make(map[string]bool)
				}
				out[trimmedKey] = b
			}
		}
	case map[string]bool:
		for k, v := range entries {
			trimmedKey := strings.TrimSpace(k)
			if trimmedKey == "" {
				continue
			}
			if out == nil {
				out = make(map[string]bool)
			}
			out[trimmedKey] = v
		}
	}
	return out
}

func parsePersistedAntigravityAICodeExperienceGroup(raw any) *antigravityAICodeExperienceGroup {
	rawMap, ok := raw.(map[string]any)
	if !ok || len(rawMap) == 0 {
		return nil
	}
	group := &antigravityAICodeExperienceGroup{}
	if def, okDef := rawMap["defaultExperience"].(string); okDef {
		group.DefaultExperience = strings.Clone(strings.TrimSpace(def))
	}
	switch items := rawMap["experienceNames"].(type) {
	case []any:
		for _, item := range items {
			if s, okStr := item.(string); okStr {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					group.ExperienceNames = append(group.ExperienceNames, strings.Clone(trimmed))
				}
			}
		}
	case []string:
		for _, s := range items {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				group.ExperienceNames = append(group.ExperienceNames, strings.Clone(trimmed))
			}
		}
	}
	if group.isEmpty() {
		return nil
	}
	return group
}

func parsePersistedAntigravityAICodeSurfaceConfig(raw any) *antigravityAICodeSurfaceConfig {
	rawMap, ok := raw.(map[string]any)
	if !ok || len(rawMap) == 0 {
		return nil
	}
	sc := &antigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    parsePersistedAntigravityAICodeExperienceGroup(rawMap["imageGenerationExperiences"]),
		CommitMessageExperiences:      parsePersistedAntigravityAICodeExperienceGroup(rawMap["commitMessageExperiences"]),
		WebSearchExperiences:          parsePersistedAntigravityAICodeExperienceGroup(rawMap["webSearchExperiences"]),
		AgentExperiences:              parsePersistedAntigravityAICodeExperienceGroup(rawMap["agentExperiences"]),
		TieredFlashLiteExperiences:    parsePersistedAntigravityAICodeExperienceGroup(rawMap["tieredFlashLiteExperiences"]),
		TieredFlashExperiences:        parsePersistedAntigravityAICodeExperienceGroup(rawMap["tieredFlashExperiences"]),
		TieredProExperiences:          parsePersistedAntigravityAICodeExperienceGroup(rawMap["tieredProExperiences"]),
		AudioTranscriptionExperiences: parsePersistedAntigravityAICodeExperienceGroup(rawMap["audioTranscriptionExperiences"]),
	}
	if sc.isEmpty() {
		return nil
	}
	return sc
}

func parsePersistedAntigravityStringMap(raw any, rejectSelfReroute bool) map[string]string {
	if raw == nil {
		return nil
	}
	var out map[string]string
	add := func(k, v string) {
		normKey := normalizeAntigravityFetchedModelID(k)
		trimmedVal := strings.TrimSpace(v)
		if normKey == "" || trimmedVal == "" || len(trimmedVal) > antigravityMaxModelIDBytes {
			return
		}
		if rejectSelfReroute {
			normVal := normalizeAntigravityFetchedModelID(trimmedVal)
			if normVal == "" || normVal == normKey {
				return
			}
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[normKey] = strings.Clone(trimmedVal)
	}
	switch entries := raw.(type) {
	case map[string]any:
		for k, v := range entries {
			if s, ok := v.(string); ok {
				add(k, s)
			}
		}
	case map[string]string:
		for k, v := range entries {
			add(k, v)
		}
	}
	return out
}

func antigravityThinkingWebSearch(groups map[string]map[string]int, webSearchItems []ojson.Result) map[string]bool {
	if len(groups) == 0 || len(webSearchItems) == 0 {
		return nil
	}
	// Match exact upstream variant IDs rather than the normalized registration hints.
	declared := make(map[string]struct{}, len(webSearchItems))
	for _, item := range webSearchItems {
		declared[item.Str] = struct{}{}
	}
	var supported map[string]bool
	for group, levels := range groups {
		for level := range levels {
			id := group + "-" + level
			if _, ok := declared[id]; ok {
				if supported == nil {
					supported = make(map[string]bool)
				}
				supported[id] = true
			}
		}
	}
	return supported
}

func parseAntigravityThinkingGroups(groupedModels ojson.Result, models map[string]ojson.Result) map[string]map[string]int {
	if !groupedModels.IsObject() || len(models) == 0 {
		return nil
	}
	var groups map[string]map[string]int
	groupedModels.ForEach(func(key, entry ojson.Result) bool {
		group := key.Str
		if group == "" || len(group) >= antigravityMaxModelIDBytes || !entry.IsObject() {
			return true
		}
		declared := entry.Get("supportedThinkingLevels")
		if !declared.IsArray() {
			return true
		}
		var levels map[string]int
		declared.ForEach(func(_, item ojson.Result) bool {
			if !item.IsObject() {
				return true
			}
			suffix := item.Get("thinkingSuffix")
			if suffix.Type != ojson.String || len(group)+1+len(suffix.Str) > antigravityMaxModelIDBytes || !validAntigravityThinkingSuffix(suffix.Str) {
				return true
			}
			level := strings.ToLower(suffix.Str)
			member := models[group+"-"+level]
			if !member.IsObject() {
				return true
			}
			// Zero records a declared member that is not eligible as a switch target.
			limit := 0
			if value := member.Get("maxOutputTokens"); value.Type == ojson.Number {
				if n, errLimit := strconv.Atoi(value.Raw); errLimit == nil && n > 0 {
					limit = n
				}
			}
			if levels == nil {
				levels = make(map[string]int)
			}
			levels[strings.Clone(level)] = limit
			return true
		})
		if len(levels) > 0 {
			if groups == nil {
				groups = make(map[string]map[string]int)
			}
			groups[strings.Clone(group)] = levels
		}
		return true
	})
	return groups
}

func normalizeAntigravityThinkingLevel(raw any) string {
	switch v := raw.(type) {
	case string:
		upper := strings.ToUpper(strings.TrimSpace(v))
		upper = strings.TrimPrefix(upper, "THINKING_LEVEL_")
		switch upper {
		case "MINIMAL":
			return "minimal"
		case "LOW":
			return "low"
		case "MEDIUM":
			return "medium"
		case "HIGH":
			return "high"
		case "EXTRA_HIGH", "XHIGH":
			return "xhigh"
		case "MAX":
			return "max"
		default:
			return ""
		}
	case int:
		return normalizeAntigravityThinkingLevelInt(int64(v))
	case int32:
		return normalizeAntigravityThinkingLevelInt(int64(v))
	case int64:
		return normalizeAntigravityThinkingLevelInt(v)
	case float64:
		if math.Trunc(v) != v {
			return ""
		}
		return normalizeAntigravityThinkingLevelInt(int64(v))
	default:
		return ""
	}
}

func normalizeAntigravityThinkingLevelInt(v int64) string {
	switch v {
	case 1:
		return "low"
	case 2:
		return "medium"
	case 3:
		return "high"
	case 4:
		return "minimal"
	case 5:
		return "xhigh"
	case 6:
		return "max"
	case 7:
		return "xhigh"
	default:
		return ""
	}
}

func parseAntigravityModelThinkingLevel(entry ojson.Result) string {
	node := entry.Get("thinkingLevel")
	if !node.Exists() || node.Type == ojson.Null {
		node = entry.Get("thinking_level")
	}
	if !node.Exists() || node.Type == ojson.Null {
		return ""
	}
	switch node.Type {
	case ojson.String:
		return normalizeAntigravityThinkingLevel(node.Str)
	case ojson.Number:
		if v, ok := parseAntigravityExactJSONInt64(node); ok {
			return normalizeAntigravityThinkingLevelInt(v)
		}
	}
	return ""
}

func parsePersistedAntigravityThinkingLevelMap(raw any) map[string]string {
	if raw == nil {
		return nil
	}
	var out map[string]string
	add := func(k string, v any) {
		normKey := normalizeAntigravityFetchedModelID(k)
		normVal := normalizeAntigravityThinkingLevel(v)
		if normKey == "" || normVal == "" {
			return
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[normKey] = normVal
	}
	switch entries := raw.(type) {
	case map[string]any:
		for k, v := range entries {
			add(k, v)
		}
	case map[string]string:
		for k, v := range entries {
			add(k, v)
		}
	}
	return out
}

func validAntigravityThinkingSuffix(suffix string) bool {
	lastAlnum := false
	for i := range len(suffix) {
		switch ch := suffix[i]; {
		case ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9':
			lastAlnum = true
		case ch == '-' && lastAlnum:
			lastAlnum = false
		default:
			return false
		}
	}
	return lastAlnum
}
