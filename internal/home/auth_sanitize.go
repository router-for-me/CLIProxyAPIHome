package home

import (
	"fmt"
	"strings"
	"time"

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

	antigravitySigGrant := ""
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") && !auth.RuntimeProjection {
		antigravitySigGrant = coreauth.AntigravitySignatureGrantIdentity(auth)
	}

	out := auth.Clone()
	out.LastRefreshError = nil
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
	if raw := out.Metadata["credential_options"]; raw != nil {
		if len(out.Attributes) == 0 {
			out.Attributes = make(map[string]string)
		}
		if err := credentials.DispatchOptions(out.Provider, raw, out.Attributes, out.Metadata, &out.ProxyConnectionPool); err != nil {
			return nil, fmt.Errorf("project credential execution options: %w", err)
		}
	}
	if cfg != nil && coreauth.OAuthModelAliasChannel(out.Provider, out.AuthKind()) == "vertex" {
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

	credentials.StripRenewalSecrets(out.Metadata, out.Attributes)
	if out.Attributes != nil {
		delete(out.Attributes, "__home_refresh_lease")
		if strings.EqualFold(strings.TrimSpace(out.Provider), "antigravity") {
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
		if strings.EqualFold(strings.TrimSpace(out.Provider), "antigravity") {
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
			delete(out.Metadata, coreauth.AntigravitySignatureGrantScopeMetadataKey)
			delete(out.Metadata, coreauth.AntigravitySignatureGrantBindingMetadataKey)
			delete(out.Metadata, coreauth.AntigravitySignatureGrantHomeBindingMetadataKey)
			if antigravitySigGrant != "" {
				if downstreamBinding := coreauth.AntigravitySignatureGrantBinding(out); downstreamBinding != "" {
					out.Metadata[coreauth.AntigravitySignatureGrantScopeMetadataKey] = antigravitySigGrant
					out.Metadata[coreauth.AntigravitySignatureGrantBindingMetadataKey] = downstreamBinding
				}
			}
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
