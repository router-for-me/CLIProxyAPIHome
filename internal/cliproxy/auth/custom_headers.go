package auth

import (
	"maps"
	"strings"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// ApplyOAuthFileMetadata projects the SDK file fields without replacing
// Home identity, plugin storage, runtime state or database versions.
func (a *Auth) ApplyOAuthFileMetadata(metadata map[string]any, plugin bool) error {
	if a == nil {
		return nil
	}
	view := a.policyCredential()
	if plugin {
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
	a.Attributes, a.Metadata = view.Attributes, view.Metadata
	a.Prefix, a.ProxyURL = view.Prefix, view.ProxyURL
	a.Disabled, a.Status = view.Disabled, Status(view.Status)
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
