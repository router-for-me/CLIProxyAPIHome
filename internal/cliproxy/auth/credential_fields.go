package auth

import (
	"maps"
	"strings"
	"time"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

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
func (a *Auth) AntigravityUserAgent() string {
	var configured string
	if a != nil {
		configured = strings.TrimSpace(a.Attributes["user_agent"])
		if configured == "" {
			configured, _ = a.Metadata["user_agent"].(string)
		}
	}
	return grants.AntigravityRequestUserAgent(configured)
}

// AntigravityCredential supplies the SDK with the same token fields used by
// Home's refresh policy, without exposing scheduling state to catalog probes.
func (a *Auth) AntigravityCredential() *sdk.Auth {
	if a == nil {
		return nil
	}
	view := &sdk.Auth{ID: a.ID, Provider: a.Provider, Attributes: a.Attributes, Metadata: a.Metadata}
	if !a.RuntimeProjection {
		projectAntigravityTokens(view)
	}
	return view
}

// Refresh, signature binding and older CPA executors expect top-level strings.
// Keep these aliases on the SDK view and leave the source record untouched.
func projectAntigravityTokens(view *sdk.Auth) {
	metadata := view.Metadata
	if len(metadata) == 0 {
		return
	}
	access, _ := metadata["access_token"].(string)
	refresh, _ := metadata["refresh_token"].(string)
	access, refresh = strings.TrimSpace(access), strings.TrimSpace(refresh)
	if access != "" && refresh != "" {
		return
	}

	// The catalog SDK can fall back to a static API key. Resolve explicit
	// access tokens first so the fallback stays in its own field.
	apiKey := view.AuthKind() == sdk.AuthKindAPIKey
	var resolvedAccess, resolvedRefresh, legacyKey string
	var bundles []any
	if apiKey {
		bundles = append(bundles, metadata, metadata["token"])
	} else {
		resolvedAccess = sdk.AntigravityAccessToken(view)
		resolvedRefresh = sdk.AntigravityRefreshGrant(view)
		if token, ok := metadata["token"].(map[string]string); ok {
			bundles = append(bundles, token)
		}
	}
	if legacy := metadata["Token"]; legacy != nil {
		bundles = append(bundles, legacy)
	}

	needKey := apiKey && sdk.AntigravityAccessToken(view) == ""
	for _, raw := range bundles {
		if resolvedAccess != "" && (apiKey || resolvedRefresh != "") {
			break
		}
		bundle := antigravityTokenBundle(raw)
		if bundle == nil {
			continue
		}
		if resolvedAccess == "" {
			resolvedAccess = sdk.AntigravityAccessToken(bundle)
		}
		if !apiKey && resolvedRefresh == "" {
			resolvedRefresh = sdk.AntigravityRefreshGrant(bundle)
		}
		if needKey && legacyKey == "" && resolvedAccess == "" {
			bundle.Metadata[sdk.AttributeAuthKind] = sdk.AuthKindAPIKey
			legacyKey = sdk.AntigravityAccessToken(bundle)
		}
	}
	if resolvedAccess == access && (apiKey || resolvedRefresh == refresh) && legacyKey == "" {
		return
	}
	view.Metadata = maps.Clone(metadata)
	if resolvedAccess != "" {
		view.Metadata["access_token"] = resolvedAccess
	} else if legacyKey != "" {
		view.Metadata[sdk.AttributeAPIKey] = legacyKey
	}
	if resolvedRefresh != "" {
		view.Metadata["refresh_token"] = resolvedRefresh
	}
}

// The nested token form lets the SDK read aliases without treating fields
// inside the bundle as credential-level settings.
func antigravityTokenBundle(raw any) *sdk.Auth {
	var fields map[string]any
	switch token := raw.(type) {
	case map[string]any:
		fields = token
	case map[string]string:
		fields = make(map[string]any, len(token))
		for key, value := range token {
			fields[key] = value
		}
	default:
		return nil
	}
	return &sdk.Auth{Metadata: map[string]any{"token": fields}}
}
