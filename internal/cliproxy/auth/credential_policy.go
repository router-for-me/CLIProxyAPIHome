package auth

import (
	"strings"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	// CredentialPolicyMetadataKey stores the dispatch credential policy in Options.Metadata.
	CredentialPolicyMetadataKey = "credential_policy"
	// CredentialPolicyCodexAlphaSearchV1 selects credentials supported by Codex Alpha Search.
	CredentialPolicyCodexAlphaSearchV1 = sdk.CredentialPolicyCodexAlphaSearchV1

	// AttributeCodexAlphaSearch marks an opted-in Codex API key.
	AttributeCodexAlphaSearch = sdk.AttributeCodexAlphaSearch

	// AttributePluginAuth identifies plugin records persisted by older Home versions.
	AttributePluginAuth = "plugin_auth"

	AuthKindAPIKey = sdk.AuthKindAPIKey
	AuthKindOAuth  = sdk.AuthKindOAuth
)

// storedCredential keeps management edits on the original credential shape.
func (a *Auth) storedCredential() *sdk.Auth {
	if a == nil {
		return nil
	}
	return &sdk.Auth{
		ID: a.ID, Index: a.Index, FileName: a.FileName, Prefix: a.Prefix, ProxyURL: a.ProxyURL,
		Provider: a.Provider, Metadata: a.Metadata, Attributes: a.Attributes, Runtime: a.Runtime,
		Status: sdk.Status(a.Status), Disabled: a.Disabled, Unavailable: a.Unavailable,
		StatusMessage: a.StatusMessage, LastError: sdkError(a.LastError), RefreshError: sdkError(a.LastRefreshError),
		NextRetryAfter: a.NextRetryAfter, NextRefreshAfter: a.NextRefreshAfter, LastRefreshedAt: a.LastRefreshedAt,
		CodexRefreshPatch: a.CodexRefreshPatch,
	}
}

func (a *Auth) policyCredential() *sdk.Auth {
	view := a.storedCredential()
	if view == nil {
		return nil
	}
	if !a.RuntimeProjection && strings.EqualFold(strings.TrimSpace(a.Provider), "antigravity") {
		sdk.ProjectAntigravityTokens(view)
	}
	if a.Renewal != (sdk.RenewalSnapshot{}) {
		a.Renewal.Restore(view)
	}
	return view
}

func (a *Auth) AuthKind() string { return a.policyCredential().AuthKind() }

// OAuthCredential returns the stored SDK view for identity and grant checks.
// The maps belong to the caller's Home credential.
func (a *Auth) OAuthCredential() *sdk.Auth { return a.storedCredential() }

// IsPluginCredential includes older files without the SDK ownership flag.
func (a *Auth) IsPluginCredential() bool { return a != nil && hasPluginAuthProvenance(a) }

// IsCodexUseSIWC reads the effective Codex grant mode from Home's record.
func IsCodexUseSIWC(a *Auth) bool {
	return sdk.IsCodexUseSIWC(a.policyCredential())
}

// AllowsConfigLookup honors the SDK source. Older rows without a source
// may refer to a config entry unless Home recorded plugin ownership.
func (a *Auth) AllowsConfigLookup() bool {
	if a == nil {
		return false
	}
	view := sdk.Auth{FileName: a.FileName, Attributes: a.Attributes}
	source := view.AuthSourceKind()
	return source == sdk.AuthSourceConfig || (source == "" && !hasPluginAuthProvenance(a))
}

// CanExposeConfigKey excludes plugin-owned keys from exports and usage
// responses even when a legacy config source allows model lookup.
func (a *Auth) CanExposeConfigKey() bool {
	return a.AllowsConfigLookup() && !hasPluginAuthProvenance(a)
}

// ReconcileLegacyFileAuthKind repairs native file rows that older Home
// versions stamped as OAuth even when the file declared a static key.
func ReconcileLegacyFileAuthKind(a *Auth) bool {
	if a == nil {
		return false
	}
	if IsCodexUseSIWC(a) {
		if kind := strings.TrimSpace(a.Attributes[sdk.AttributeAuthKind]); kind != "" && kind != AuthKindOAuth {
			a.Attributes[sdk.AttributeAuthKind] = AuthKindOAuth
			return true
		}
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(a.Attributes[sdk.AttributeAuthKind]), AuthKindOAuth) ||
		strings.TrimSpace(a.Attributes[sdk.AttributeAPIKey]) != "" || strings.TrimSpace(a.Attributes[sdk.AttributePath]) == "" ||
		strings.TrimSpace(a.Attributes[sdk.AttributeSource]) == "" || a.AllowsConfigLookup() || hasPluginAuthProvenance(a) ||
		!isLegacyNativeFileProvider(a.Provider) {
		return false
	}
	provider, _ := a.Metadata["type"].(string)
	kind, _ := a.Metadata[sdk.AttributeAuthKind].(string)
	if strings.TrimSpace(provider) == "" || !sdk.IsExplicitAPIKeyAuth(&sdk.Auth{Attributes: map[string]string{sdk.AttributeAuthKind: kind}}) {
		return false
	}
	a.Attributes[sdk.AttributeAuthKind] = AuthKindAPIKey
	ClearAPIKeyRefreshBlock(a, time.Time{})
	return true
}

func hasPluginAuthProvenance(a *Auth) bool {
	if strings.EqualFold(strings.TrimSpace(a.Attributes[AttributePluginAuth]), "true") ||
		strings.EqualFold(strings.TrimSpace(a.Attributes[sdk.AttributePluginOwned]), "true") {
		return true
	}
	for _, key := range []string{"plugin_id", "oauth_provider", "portal"} {
		value, _ := a.Metadata[key].(string)
		if strings.TrimSpace(a.Attributes[key]) != "" || strings.TrimSpace(value) != "" {
			return true
		}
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

func credentialPolicyFromOptions(opts Options) string {
	if opts.Metadata == nil {
		return ""
	}
	policy, _ := opts.Metadata[CredentialPolicyMetadataKey].(string)
	return strings.TrimSpace(policy)
}

func credentialPolicyAllows(policy string, auth *Auth) bool {
	return sdk.CredentialPolicyAllows(policy, auth.policyCredential())
}

// SchedulingMetadata keeps the SDK projection independent from the stored grant.
func (a *Auth) SchedulingMetadata() map[string]any {
	return a.policyCredential().SchedulingMetadata()
}
