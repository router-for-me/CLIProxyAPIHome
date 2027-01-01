package auth

import (
	"maps"
	"strings"
	"time"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

// CodexAccountID accepts the account field spellings found in older OAuth files.
func (a *Auth) CodexAccountID() string {
	for _, field := range []string{"account_id", "accountId", "chatgpt_account_id", "chatgptAccountId"} {
		if value, ok := a.Metadata[field].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// ApplyOAuthFileMetadata projects the SDK file fields without replacing
// Home identity, plugin storage, runtime state or database versions.
func (a *Auth) ApplyOAuthFileMetadata(metadata map[string]any, plugin bool) error {
	if a == nil {
		return nil
	}
	view := a.storedCredential()
	if plugin {
		if view.Attributes == nil {
			view.Attributes = make(map[string]string)
		}
		sdk.InheritFileAuthKind(view, metadata)
		// Plugin routing overrides are authoritative for each parsed account.
		metadata = maps.Clone(metadata)
		for _, key := range []string{"priority", "using_api"} {
			if strings.TrimSpace(view.Attributes[key]) != "" {
				delete(metadata, key)
			}
		}
		if note, _ := metadata["note"].(string); strings.TrimSpace(view.Attributes["note"]) == "" && strings.TrimSpace(note) != "" {
			view.Attributes["note"] = strings.TrimSpace(note)
		}
	}
	if err := grants.ApplyOAuthFileMetadata(view, metadata, plugin); err != nil {
		return err
	}
	a.applyCredentialChanges(view)
	return nil
}

// ApplyCustomHeadersFromMetadata keeps legacy storage loads on the SDK header policy.
func ApplyCustomHeadersFromMetadata(auth *Auth) {
	if auth == nil {
		return
	}
	view := auth.policyCredential()
	sdk.ApplyCustomHeadersFromMetadata(view)
	auth.Attributes = view.Attributes
}

// ApplyCredentialFieldPatch keeps Home's row identity and scheduling state while
// applying the same validated metadata changes as a standalone CPA credential.
func (a *Auth) ApplyCredentialFieldPatch(patch *grants.CredentialFieldPatch) {
	view := a.storedCredential()
	patch.Apply(view)
	a.applyCredentialChanges(view)
}

func (a *Auth) SetCredentialDisabled(disabled bool) {
	view := a.storedCredential()
	grants.SetCredentialDisabled(view, disabled)
	a.applyCredentialChanges(view)
}

func (a *Auth) applyCredentialChanges(view *sdk.Auth) {
	if a == nil || view == nil {
		return
	}
	a.Attributes, a.Metadata = view.Attributes, view.Metadata
	a.Prefix, a.ProxyURL = view.Prefix, view.ProxyURL
	a.Disabled, a.Status, a.StatusMessage = view.Disabled, Status(view.Status), view.StatusMessage
	a.Unavailable = view.Unavailable
	if view.LastError == nil {
		a.LastError = nil
	}
	ClearAPIKeyRefreshBlock(a, time.Time{})
}

// CredentialFields returns the SDK's public management fields for this row.
func (a *Auth) CredentialFields() grants.CredentialFields {
	return grants.ReadCredentialFields(a.policyCredential())
}

// AntigravityUserAgent keeps model discovery and quota collection on the
// same SDK client identity, including credentials with legacy metadata.
func (a *Auth) AntigravityUserAgent(cfgs ...*config.Config) string {
	var platform string
	if len(cfgs) != 0 && cfgs[0] != nil {
		platform = cfgs[0].Antigravity.UserAgentPlatform
	}
	return sdk.ResolveAntigravityUserAgent(a.AntigravityCredential(), platform)
}

// AntigravityCredential supplies the SDK with the same token fields used by
// Home's refresh policy, without exposing scheduling state to catalog probes.
func (a *Auth) AntigravityCredential() *sdk.Auth {
	if a == nil {
		return nil
	}
	view := &sdk.Auth{ID: a.ID, Provider: a.Provider, Attributes: a.Attributes, Metadata: a.Metadata}
	if !a.RuntimeProjection {
		sdk.ProjectAntigravityTokens(view)
	}
	return view
}
