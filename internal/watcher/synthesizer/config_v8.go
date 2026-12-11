package synthesizer

import (
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials"
	appconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"gopkg.in/yaml.v3"
)

// addV8CredentialOptions keeps provider options lossless across the database
// credential projection and publishes the names expected by CPA execution.
func addV8CredentialOptions(provider string, entry any, attrs map[string]string, metadata map[string]any) error {
	fields, errOptions := appconfig.CredentialExecutionOptions(entry)
	if errOptions != nil {
		return fmt.Errorf("project credential execution options: %w", errOptions)
	}
	// Keep the original credential separately from the CPA execution projection.
	// It is stripped before dispatch and used directly for database exports.
	data, errMarshal := yaml.Marshal(entry)
	if errMarshal != nil {
		return fmt.Errorf("encode original credential configuration: %w", errMarshal)
	}
	var source map[string]any
	if errDecode := yaml.Unmarshal(data, &source); errDecode != nil {
		return fmt.Errorf("decode original credential configuration: %w", errDecode)
	}
	for _, field := range appconfig.HomeCredentialFields {
		delete(source, field)
	}
	if scoped, ok := entry.(interface{ V8GroupScope() map[string]any }); ok && scoped.V8GroupScope() != nil {
		metadata[appconfig.HomeCredentialGroupMetadataKey] = scoped.V8GroupScope()
	}
	switch entry.(type) {
	case appconfig.OpenAICompatibility, *appconfig.OpenAICompatibility:
		delete(source, "api-key-entries")
		metadata[appconfig.HomeCredentialConfigMetadataKey] = source
	case appconfig.OpenAICompatibilityAPIKey, *appconfig.OpenAICompatibilityAPIKey:
		group, ok := metadata[appconfig.HomeCredentialConfigMetadataKey].(map[string]any)
		if !ok || group == nil {
			return fmt.Errorf("compatibility key has no original provider configuration")
		}
		group["api-key-entries"] = []any{source}
	default:
		metadata[appconfig.HomeCredentialConfigMetadataKey] = source
	}
	options, _ := metadata["credential_options"].(map[string]any)
	options = credentials.MergeExecutionOptions(options, fields)
	if len(options) > 0 {
		metadata["credential_options"] = options
	}
	return credentials.ApplyStoredOptions(provider, options, attrs, metadata)
}
