package config

import (
	"fmt"
	"strings"

	cpaconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// OAuthModelSetting remains typed because Home publishes the authoritative model catalog.
type OAuthModelSetting = cpaconfig.OAuthModelSetting

// ValidateHomePolicies validates only policies that Home actually executes.
func (cfg *Config) ValidateHomePolicies() error {
	mode := strings.ToLower(strings.TrimSpace(cfg.Routing.SessionAffinityRebindOn))
	if mode != "" && mode != "any" && mode != "quota" && mode != "never" {
		return fmt.Errorf("routing.session-affinity-rebind-on must be any, quota, or never")
	}
	cfg.Routing.SessionAffinityRebindOn = mode
	if errValidate := cfg.Antigravity.Validate(); errValidate != nil {
		return errValidate
	}
	cfg.Antigravity.AICodeEndpointMode = strings.ToLower(strings.TrimSpace(cfg.Antigravity.AICodeEndpointMode))
	settings := cpaconfig.Config{OAuthSettings: cfg.OAuthSettings}
	settings.SanitizeOAuthSettings()
	cfg.OAuthSettings = settings.OAuthSettings
	return nil
}
