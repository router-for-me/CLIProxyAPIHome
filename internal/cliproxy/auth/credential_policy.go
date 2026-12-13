package auth

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const (
	// CredentialPolicyMetadataKey stores the dispatch credential policy in Options.Metadata.
	CredentialPolicyMetadataKey = "credential_policy"
	// CredentialPolicyCodexAlphaSearchV1 selects credentials supported by Codex Alpha Search.
	CredentialPolicyCodexAlphaSearchV1 = "codex_alpha_search_v1"

	// AttributeCodexAlphaSearch marks an opted-in Codex API key.
	AttributeCodexAlphaSearch = "codex_alpha_search"

	// AttributePluginAuth marks credentials synthesized by a provider plugin parser.
	AttributePluginAuth = "plugin_auth"

	AuthKindAPIKey = "apikey"
	AuthKindOAuth  = "oauth"
)

// NormalizeCredentialPolicy validates and canonicalizes a dispatch credential policy.
func NormalizeCredentialPolicy(policy string) (string, bool) {
	policy = strings.TrimSpace(policy)
	switch policy {
	case "", CredentialPolicyCodexAlphaSearchV1:
		return policy, true
	default:
		return policy, false
	}
}

// IsCodexUseSIWC reports whether a Codex auth record is configured to use its nested "siwc" section.
func IsCodexUseSIWC(a *Auth) bool {
	if a == nil {
		return false
	}
	provider := strings.TrimSpace(a.Provider)
	if provider == "" && a.Metadata != nil {
		if rawType, ok := a.Metadata["type"].(string); ok {
			provider = strings.TrimSpace(rawType)
		}
	}
	if provider != "" && !strings.EqualFold(provider, "codex") {
		return false
	}
	if len(a.Attributes) > 0 {
		if raw := strings.TrimSpace(a.Attributes["use_siwc"]); raw != "" {
			if parsed, ok := parseBoolValue(raw); ok {
				return parsed
			}
		}
	}
	if a.Metadata != nil {
		if parsed, ok := parseBoolValue(a.Metadata["use_siwc"]); ok {
			return parsed
		}
	}
	return false
}

// ReconcileLegacyFileAuthKind repairs persisted native file records whose
// Attributes["auth_kind"] was previously stamped as "oauth" despite declaring
// an explicit API-key auth_kind in Metadata. Plugin-owned providers and Codex
// SIWC credentials are left untouched.
func ReconcileLegacyFileAuthKind(a *Auth) bool {
	if a == nil {
		return false
	}
	if IsCodexUseSIWC(a) {
		if a.Attributes != nil && normalizeCredentialAuthKind(a.Attributes["auth_kind"]) != AuthKindOAuth {
			a.Attributes["auth_kind"] = AuthKindOAuth
			return true
		}
		return false
	}
	if a.Attributes == nil || a.Metadata == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(a.Attributes["auth_kind"]), AuthKindOAuth) {
		return false
	}
	if strings.TrimSpace(a.Attributes["api_key"]) != "" {
		return false
	}
	if hasPluginAuthProvenance(a) {
		return false
	}
	if strings.TrimSpace(a.Attributes["path"]) == "" {
		return false
	}
	source := strings.TrimSpace(a.Attributes["source"])
	if source == "" || strings.HasPrefix(source, "config:") {
		return false
	}
	if !isLegacyNativeFileProvider(a.Provider) {
		return false
	}
	if authMetadataStringValue(a, "type") == "" {
		return false
	}
	if normalizeCredentialAuthKind(authMetadataStringValue(a, "auth_kind")) != AuthKindAPIKey {
		return false
	}
	a.Attributes["auth_kind"] = AuthKindAPIKey
	ClearAPIKeyRefreshBlock(a, time.Time{})
	return true
}

func hasPluginAuthProvenance(a *Auth) bool {
	if a == nil {
		return false
	}
	if a.Attributes != nil {
		if strings.EqualFold(strings.TrimSpace(a.Attributes[AttributePluginAuth]), "true") ||
			strings.TrimSpace(a.Attributes["plugin_id"]) != "" ||
			strings.TrimSpace(a.Attributes["oauth_provider"]) != "" ||
			strings.TrimSpace(a.Attributes["portal"]) != "" {
			return true
		}
	}
	if authMetadataStringValue(a, "plugin_id") != "" ||
		authMetadataStringValue(a, "oauth_provider") != "" ||
		authMetadataStringValue(a, "portal") != "" {
		return true
	}
	return false
}

func isLegacyNativeFileProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gemini", "gemini-cli", "gemini-interactions", "vertex", "aistudio",
		"antigravity", "claude", "anthropic", "codex", "kimi", "kimi-ai",
		"xai", "grok", "devin", "meta", "muse", "copilot", "qwen", "iflow":
		return true
	default:
		return false
	}
}

func parseBoolValue(val any) (bool, bool) {
	switch typed := val.(type) {
	case bool:
		return typed, true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return false, false
		}
		parsed, errParse := strconv.ParseBool(trimmed)
		if errParse != nil {
			return false, false
		}
		return parsed, true
	case float64:
		return typed != 0, true
	case json.Number:
		parsed, errParse := typed.Int64()
		if errParse != nil {
			return false, false
		}
		return parsed != 0, true
	default:
		return false, false
	}
}

// AuthKind returns the explicit credential kind or infers it from the credential shape.
func (a *Auth) AuthKind() string {
	if a == nil {
		return ""
	}
	if IsCodexUseSIWC(a) {
		return AuthKindOAuth
	}
	if kind := normalizeCredentialAuthKind(authAttributeValue(a, "auth_kind")); kind != "" {
		return kind
	}
	if kind := normalizeCredentialAuthKind(authMetadataStringValue(a, "auth_kind")); kind != "" {
		return kind
	}
	if authAttributeValue(a, "api_key") != "" {
		return AuthKindAPIKey
	}
	if authHasOAuthMetadata(a) {
		return AuthKindOAuth
	}
	return ""
}

func credentialPolicyFromOptions(opts Options) string {
	if opts.Metadata == nil {
		return ""
	}
	policy, _ := opts.Metadata[CredentialPolicyMetadataKey].(string)
	return strings.TrimSpace(policy)
}

func credentialPolicyAllows(policy string, auth *Auth) bool {
	if policy == "" {
		return true
	}
	if policy != CredentialPolicyCodexAlphaSearchV1 || auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	switch auth.AuthKind() {
	case AuthKindOAuth:
		return true
	case AuthKindAPIKey:
		return strings.EqualFold(authAttributeValue(auth, AttributeCodexAlphaSearch), "true")
	default:
		return false
	}
}

func normalizeCredentialAuthKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case AuthKindAPIKey, "api_key", "api-key":
		return AuthKindAPIKey
	case AuthKindOAuth, "oauth2":
		return AuthKindOAuth
	default:
		return ""
	}
}

func authHasOAuthMetadata(auth *Auth) bool {
	if auth == nil || len(auth.Metadata) == 0 {
		return false
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "token_type", "expires_at", "expired"} {
		if authMetadataStringValue(auth, key) != "" {
			return true
		}
	}
	if token, ok := auth.Metadata["token"].(map[string]any); ok && len(token) > 0 {
		return true
	}
	return false
}

func authAttributeValue(auth *Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

func authMetadataStringValue(auth *Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	value, _ := auth.Metadata[key].(string)
	return strings.TrimSpace(value)
}
