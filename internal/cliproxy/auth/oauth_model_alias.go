package auth

import (
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

// SetOAuthModelAlias swaps the channel table and invalidates Home's route index.
func (m *Manager) SetOAuthModelAlias(aliases map[string][]internalconfig.OAuthModelAlias) {
	if m == nil {
		return
	}
	m.oauthModelAlias.Store(sdk.CompileOAuthModelAliasTable(aliases))
	if m.scheduler != nil {
		m.scheduler.resetModelShards()
	}
}
