package home

import (
	"fmt"
	"strings"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

// SanitizeAuthForDownstream removes refresh-capable credentials and projects
// execution-only settings without forwarding Home's alias resolution table.
func SanitizeAuthForDownstream(auth *coreauth.Auth, cfg *config.Config) (*coreauth.Auth, error) {
	// Normalize auth state before updating runtime indexes.
	if auth == nil {
		return nil, nil
	}

	out := auth.Clone()
	antigravity := strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity")
	antigravitySigGrant := ""
	if antigravity && !auth.RuntimeProjection {
		antigravitySigGrant = coreauth.AntigravitySignatureGrantIdentity(auth)
		// Preserve the credential kind when projecting legacy token bundles
		// onto the canonical fields read by CPA executors.
		credential := auth.AntigravityCredential()
		for _, key := range []string{"access_token", sdk.AttributeAPIKey} {
			if value, ok := credential.Metadata[key].(string); ok && value != "" {
				out.Metadata[key] = value
			}
		}
	}

	out.LastRefreshError = nil
	out.Renewal = sdk.RenewalSnapshot{}
	out.CodexRefreshPatch = nil
	out.CredentialCooldowns = nil
	out.CredentialObservedAt = time.Time{}
	out.DevinQuotaObservedAt = time.Time{}
	out.QuotaResetAt = time.Time{}
	delete(out.Attributes, antigravityModelEnumScopeAttribute)
	if scope := antigravityModelEnumScopeForMode(auth, resolveAntigravityAICodeMode(cfg)); scope != "" {
		if len(out.Attributes) == 0 {
			out.Attributes = make(map[string]string)
		}
		out.Attributes[antigravityModelEnumScopeAttribute] = scope
	}
	provider, options, errOptions := config.CredentialExecutionOptions(out.Provider, out.Attributes, out.Metadata)
	if errOptions != nil {
		return nil, errOptions
	}
	if options != nil {
		if len(out.Attributes) == 0 {
			out.Attributes = make(map[string]string)
		}
		if err := credentials.DispatchOptions(provider, options, out.Attributes, out.Metadata, &out.ProxyConnectionPool); err != nil {
			return nil, fmt.Errorf("project credential execution options: %w", err)
		}
	}
	if cfg != nil && sdk.OAuthModelAliasChannel(out.Provider, out.AuthKind()) == "vertex" {
		var rules []credentials.VertexExecutionRule
		for _, a := range cfg.OAuthModelAlias["vertex"] {
			rules = append(rules, credentials.VertexExecutionRule{Name: a.Name, Alias: a.Alias, OpenAPI: a.OpenAPI})
		}
		if len(rules) > 0 {
			if len(out.Attributes) == 0 {
				out.Attributes = make(map[string]string)
			}
			if err := credentials.AppendVertexOAuthRules(out.Attributes, rules); err != nil {
				return nil, fmt.Errorf("project Vertex OAuth routing: %w", err)
			}
		}
	}
	if out.LastError != nil {
		switch strings.ToLower(strings.TrimSpace(out.LastError.Code)) {
		case "refresh_temporarily_unavailable", "refresh_unsupported", coreauth.ErrorCodeRefreshOutcomeUnknown:
			out.LastError = nil
		}
	}

	// CPA receives the resolved upstream route and only the Vertex execution flags.
	credentials.StripOAuthModelAliases(out.Metadata, out.Attributes)
	credentials.StripRenewalSecrets(out.Metadata, out.Attributes)
	if out.Attributes != nil {
		delete(out.Attributes, "__home_refresh_lease")
		if antigravity {
			if rawQP, exists := out.Attributes["quota_project"]; exists {
				if normalizedQP := normalizeAntigravityQuotaProjectID(rawQP); normalizedQP != "" {
					out.Attributes["quota_project"] = normalizedQP
				} else {
					delete(out.Attributes, "quota_project")
				}
			}
		}
	}

	if out.Metadata != nil {
		if antigravity {
			if rawQP, exists := out.Metadata["quota_project"]; exists {
				if strQP, okStr := rawQP.(string); okStr {
					if normalizedQP := normalizeAntigravityQuotaProjectID(strQP); normalizedQP != "" {
						out.Metadata["quota_project"] = normalizedQP
					} else {
						delete(out.Metadata, "quota_project")
					}
				}
			}
			for _, key := range []string{"project_id", "quotaProject", "projectId", "project"} {
				if rawPID, okStr := out.Metadata[key].(string); okStr {
					if normalizeAntigravityQuotaProjectID(rawPID) == "" {
						delete(out.Metadata, key)
					}
				}
			}
			view := sdk.Auth{Metadata: out.Metadata}
			view.BindAntigravitySignatureGrant(antigravitySigGrant, "")
		}
		if strings.EqualFold(out.Provider, "copilot") {
			delete(out.Metadata, "copilot_catalog")
			delete(out.Metadata, "supported_endpoints")
			delete(out.Metadata, coreauth.CopilotGrantFingerprintKey)
		}
		delete(out.Metadata, homeConfigModelsMetadataKey)
		delete(out.Metadata, config.HomeCredentialConfigMetadataKey)
		delete(out.Metadata, config.HomeCredentialGroupMetadataKey)
	}

	return out, nil
}
