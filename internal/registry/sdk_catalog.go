package registry

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginhost"
)

// SDKModel projects a read-only catalog view. Home-only routing and billing fields
// stay on the original model. Publication and plugin callbacks clone mutable data.
func (m *ModelInfo) SDKModel() *metadata.ModelInfo {
	if m == nil {
		return nil
	}
	return &metadata.ModelInfo{
		ID:                         m.ID,
		SourceModelID:              m.SourceModelID,
		MetadataModelID:            m.MetadataModelID,
		OAuthAliasSource:           m.OAuthAliasSource,
		Object:                     m.Object,
		Created:                    m.Created,
		OwnedBy:                    m.OwnedBy,
		Type:                       m.Type,
		DisplayName:                m.DisplayName,
		Name:                       m.Name,
		Version:                    m.Version,
		Description:                m.Description,
		InputTokenLimit:            m.InputTokenLimit,
		OutputTokenLimit:           m.OutputTokenLimit,
		SupportedGenerationMethods: m.SupportedGenerationMethods,
		ContextLength:              m.ContextLength,
		MaxCompletionTokens:        m.MaxCompletionTokens,
		SupportedParameters:        m.SupportedParameters,
		SupportedInputModalities:   m.SupportedInputModalities,
		SupportedOutputModalities:  m.SupportedOutputModalities,
		SupportsDecisions:          m.SupportsDecisions,
		Thinking:                   m.Thinking,
		NativeCapabilities:         m.NativeCapabilities,
		SupportConfigurationUpdate: m.SupportConfigurationUpdate,
		UserDefined:                m.UserDefined,
		SupportsWebSearch:          m.NativeCapabilities != nil && m.NativeCapabilities.WebSearch != nil && *m.NativeCapabilities.WebSearch,
	}
}

// ModelFromSDK takes ownership of a newly published model.
func ModelFromSDK(m *metadata.ModelInfo) *ModelInfo {
	if m == nil {
		return nil
	}
	return &ModelInfo{
		ID:                         m.ID,
		SourceModelID:              m.SourceModelID,
		MetadataModelID:            m.MetadataModelID,
		OAuthAliasSource:           m.OAuthAliasSource,
		Object:                     m.Object,
		Created:                    m.Created,
		OwnedBy:                    m.OwnedBy,
		Type:                       m.Type,
		DisplayName:                m.DisplayName,
		Name:                       m.Name,
		Version:                    m.Version,
		Description:                m.Description,
		InputTokenLimit:            m.InputTokenLimit,
		OutputTokenLimit:           m.OutputTokenLimit,
		SupportedGenerationMethods: m.SupportedGenerationMethods,
		ContextLength:              m.ContextLength,
		MaxCompletionTokens:        m.MaxCompletionTokens,
		SupportedParameters:        m.SupportedParameters,
		SupportedInputModalities:   m.SupportedInputModalities,
		SupportedOutputModalities:  m.SupportedOutputModalities,
		SupportsDecisions:          m.SupportsDecisions,
		Thinking:                   m.Thinking,
		NativeCapabilities:         m.NativeCapabilities,
		SupportConfigurationUpdate: m.SupportConfigurationUpdate,
		UserDefined:                m.UserDefined,
	}
}

// PluginModelCatalog takes one consistent snapshot of Home's published routes.
// A suspended provider must not become visible through another provider's route.
func (r *ModelRegistry) PluginModelCatalog(ctx context.Context, provider string) ([]pluginhost.ModelCatalogEntry, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	now := time.Now()
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	out := make([]pluginhost.ModelCatalogEntry, 0, len(r.models))
	for _, reg := range r.models {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if available, _ := modelRegistrationAvailability(reg, now); !available || reg.Info == nil {
			continue
		}
		providers := modelRegistrationProviders(reg)
		if len(providers) != 0 && len(reg.SuspendedClients) != 0 {
			counts := maps.Clone(reg.Providers)
			for client, reason := range reg.SuspendedClients {
				if !strings.EqualFold(reason, "quota") {
					counts[r.clientProviders[client]]--
				}
			}
			providers = slices.DeleteFunc(providers, func(p string) bool { return counts[p] <= 0 })
		}
		info := reg.Info
		if provider != "" {
			if !slices.Contains(providers, provider) {
				continue
			}
			if specific := reg.InfoByProvider[provider]; specific != nil {
				info = specific
			}
		}
		out = append(out, pluginhost.ModelCatalogEntry{Info: cloneModelInfo(info).SDKModel(), Providers: providers})
	}
	return out, nil
}
