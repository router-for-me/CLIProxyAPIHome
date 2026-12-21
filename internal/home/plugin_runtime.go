package home

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	cpaauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdkpluginhost "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginhost"
	homeauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

func newPluginHostForRuntime(cfg *config.Config) *sdkpluginhost.Host {
	_ = cfg
	return sdkpluginhost.New()
}

func (r *Runtime) applyPluginConfig(ctx context.Context, cfg *config.Config) {
	if r == nil || r.pluginHost == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.pluginHost.ApplyConfig(ctx, pluginRuntimeConfig(cfg))
}

// HasScheduler reports whether a Home-loaded plugin supplies auth scheduling. While a plugin
// instance requires a scheduler it stays true, so dispatch keeps asking PickAuth, which refuses.
func (r *Runtime) HasScheduler() bool {
	if r == nil {
		return false
	}
	if r.schedulerRequired() {
		return true
	}
	host := r.schedulerSource()
	return host != nil && host.HasScheduler()
}

// SchedulerWantsAcrossPriorities reports the active scheduler's candidate scope.
func (r *Runtime) SchedulerWantsAcrossPriorities() bool {
	return r != nil && r.pluginHost != nil && r.pluginHost.SchedulerWantsAcrossPriorities()
}

// ParseAuth lets Home auth synthesis use provider plugins.
func (r *Runtime) ParseAuth(ctx context.Context, req pluginapi.AuthParseRequest) (*homeauth.Auth, bool, error) {
	if r == nil || r.pluginHost == nil {
		return nil, false, nil
	}
	auth, handled, errParse := r.pluginHost.ParseAuth(ctx, req)
	if auth == nil {
		return nil, handled, errParse
	}
	return pluginAuthToHomeAuth(auth), handled, errParse
}

// ParseAuths lets Home auth synthesis use provider plugins that expand one file into multiple auths.
func (r *Runtime) ParseAuths(ctx context.Context, req pluginapi.AuthParseRequest) ([]*homeauth.Auth, bool, error) {
	if r == nil || r.pluginHost == nil {
		return nil, false, nil
	}
	auths, handled, errParse := r.pluginHost.ParseAuths(ctx, req)
	if errParse != nil || !handled {
		return nil, handled, errParse
	}
	return pluginAuthsToHomeAuths(auths), handled, nil
}

// RefreshAuth lets Home refresh provider plugin credentials.
func (r *Runtime) RefreshAuth(ctx context.Context, auth *homeauth.Auth) (*homeauth.Auth, bool, error) {
	if r == nil || r.pluginHost == nil || auth == nil {
		return nil, false, nil
	}
	refreshed, handled, errRefresh := r.pluginHost.RefreshAuth(ctx, homeAuthToPluginAuth(auth))
	if refreshed == nil {
		return nil, handled, errRefresh
	}
	next := pluginAuthToHomeAuth(refreshed)
	if next == nil {
		return nil, handled, errRefresh
	}
	if next.Runtime == nil {
		next.Runtime = auth.Runtime
	}
	return next, handled, errRefresh
}

// PickAuth lets Home dispatch use scheduler plugins. A required scheduler that is not active,
// because it never loaded or the host fused it, refuses the pick instead of letting the
// built-in selector choose.
func (r *Runtime) PickAuth(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	if r == nil {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	required := r.schedulerRequired()
	host := r.schedulerSource()
	if required && (host == nil || !host.HasScheduler()) {
		return pluginapi.SchedulerPickResponse{}, true, errSchedulerUnavailable
	}
	if host == nil {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	resp, handled, errPick := host.PickAuth(ctx, req)
	if errPick == nil && required && !host.HasScheduler() {
		// The host fuses a scheduler that panics during this pick and reports the pick unhandled.
		return pluginapi.SchedulerPickResponse{}, true, errSchedulerUnavailable
	}
	return resp, handled, errPick
}

// RegisteredPlugins returns Home-loaded plugin metadata for management clients.
func (r *Runtime) RegisteredPlugins() []sdkpluginhost.RegisteredPluginInfo {
	if r == nil || r.pluginHost == nil {
		return nil
	}
	return r.pluginHost.RegisteredPlugins()
}

// HasPluginAuthProvider reports whether a Home-loaded plugin owns provider login.
func (r *Runtime) HasPluginAuthProvider(provider string) bool {
	return r != nil && r.pluginHost != nil && r.pluginHost.HasAuthProvider(provider)
}

// StartPluginLogin starts an OAuth flow through a Home-loaded auth provider plugin.
func (r *Runtime) StartPluginLogin(ctx context.Context, provider, baseURL string) (pluginapi.AuthLoginStartResponse, bool, error) {
	if r == nil || r.pluginHost == nil {
		return pluginapi.AuthLoginStartResponse{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return r.pluginHost.StartLogin(ctx, provider, baseURL)
}

// PollPluginLogin polls an OAuth flow through a Home-loaded auth provider plugin.
func (r *Runtime) PollPluginLogin(ctx context.Context, provider, state string, metadata map[string]any) (pluginapi.AuthLoginPollResponse, bool, error) {
	if r == nil || r.pluginHost == nil {
		return pluginapi.AuthLoginPollResponse{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return r.pluginHost.PollLogin(ctx, provider, state, metadata)
}

// PluginLoginAuths converts auth records returned by a successful plugin login.
func (r *Runtime) PluginLoginAuths(resp pluginapi.AuthLoginPollResponse) ([]*homeauth.Auth, error) {
	if r == nil || r.pluginHost == nil {
		return nil, fmt.Errorf("plugin host is not available")
	}
	auths, errAuths := r.pluginLoginPollAuths(resp)
	if errAuths != nil {
		return nil, errAuths
	}
	if len(auths) == 0 {
		return nil, fmt.Errorf("plugin login returned no auth records")
	}
	for _, auth := range auths {
		if auth == nil || strings.TrimSpace(auth.ID) == "" {
			return nil, fmt.Errorf("plugin login returned auth without id")
		}
	}
	return auths, nil
}

func (r *Runtime) pluginLoginPollAuths(resp pluginapi.AuthLoginPollResponse) ([]*homeauth.Auth, error) {
	if r == nil || r.pluginHost == nil {
		return nil, fmt.Errorf("plugin host is not available")
	}
	authDatas := resp.Auths
	if len(authDatas) == 0 {
		authDatas = []pluginapi.AuthData{resp.Auth}
	}
	auths := make([]*homeauth.Auth, 0, len(authDatas))
	for _, authData := range authDatas {
		coreAuth := r.pluginHost.AuthDataToCoreAuth(authData, "", "")
		auth := pluginAuthToHomeAuth(coreAuth)
		if auth == nil {
			return nil, fmt.Errorf("plugin login returned invalid auth data")
		}
		auths = append(auths, auth)
	}
	return auths, nil
}

func pluginAuthRegistrationStillCurrent(current, expected *homeauth.Auth) bool {
	if current == nil || expected == nil {
		return false
	}
	if current.Disabled || current.Status == homeauth.StatusDisabled {
		return false
	}
	return current.StateVersion == expected.StateVersion &&
		current.CredentialIdentityVersion == expected.CredentialIdentityVersion &&
		strings.EqualFold(strings.TrimSpace(current.Provider), strings.TrimSpace(expected.Provider)) &&
		current.Prefix == expected.Prefix &&
		current.AuthKind() == expected.AuthKind() &&
		maps.Equal(current.Attributes, expected.Attributes)
}

func (r *Runtime) tryRegisterPluginModelsForAuth(auth *homeauth.Auth, provider string, excluded []string, result sdkpluginhost.AuthModelResult, expectedEpoch uint64) bool {
	if !result.Handled {
		return false
	}
	if result.Err != nil {
		log.Warnf("plugin models for auth %s failed: %v", auth.ID, result.Err)
		return true
	}

	activeAuth := auth
	if result.Auth != nil {
		update := pluginAuthToHomeAuth(result.Auth)
		if r.coreManager != nil {
			var committed bool
			activeAuth, committed = r.applyPluginModelAuthUpdateFenced(auth, update, expectedEpoch)
			if !committed {
				return true
			}
		} else if update != nil && (update.Disabled || update.Status == homeauth.StatusDisabled) {
			activeAuth = auth.Clone()
			activeAuth.Disabled = true
			activeAuth.Status = homeauth.StatusDisabled
		}
	}
	if activeAuth == nil || activeAuth.Disabled || activeAuth.Status == homeauth.StatusDisabled {
		if r.coreManager != nil {
			r.coreManager.PublishIfRegistrationCurrent(auth.ID, func(current *homeauth.Auth) bool {
				return current.Disabled || current.Status == homeauth.StatusDisabled
			}, func() bool {
				return registry.GetGlobalRegistry().UnregisterClientIfEpochCurrent(auth.ID, expectedEpoch)
			})
			r.coreManager.SetModelAliasHints(auth, nil)
		} else {
			registry.GetGlobalRegistry().UnregisterClientIfEpochCurrent(auth.ID, expectedEpoch)
		}
		return true
	}
	providerKey := strings.ToLower(strings.TrimSpace(result.Provider))
	if activeProvider := strings.ToLower(strings.TrimSpace(activeAuth.Provider)); activeProvider != "" {
		providerKey = activeProvider
	}
	if providerKey == "" {
		providerKey = strings.ToLower(strings.TrimSpace(provider))
	}
	cfg := r.Config()
	activeAuthKind, activeExcluded := r.modelRegistrationAuthSettings(cfg, providerKey, activeAuth)
	if auth == activeAuth && len(activeExcluded) == 0 {
		activeExcluded = excluded
	}

	models, candidates := applyOAuthModelConfig(cfg, providerKey, activeAuthKind, pluginModelsToHomeModels(result.Models), activeExcluded, activeAuth)
	forcePrefix := cfg != nil && cfg.ForceModelPrefix
	channelOAuthPicker := !strings.EqualFold(strings.TrimSpace(activeAuthKind), homeauth.AuthKindAPIKey)
	r.registerPluginResolvedModelsForAuthFenced(activeAuth, providerKey, expectedEpoch, applyModelPrefixes(models, activeAuth.Prefix, forcePrefix), candidates, channelOAuthPicker)
	return true
}

func (r *Runtime) registerPluginResolvedModelsForAuthFenced(a *homeauth.Auth, providerKey string, expectedEpoch uint64, models, candidates []*ModelInfo, channelOAuthPicker bool) {
	if r == nil || a == nil || a.ID == "" {
		return
	}
	publish := func() bool {
		return registry.GetGlobalRegistry().RegisterClientWithChannelCandidatesIfEpochCurrent(a.ID, providerKey, expectedEpoch, models, candidates, channelOAuthPicker, nil)
	}
	var published bool
	if r.coreManager != nil {
		published = r.coreManager.PublishIfRegistrationCurrent(a.ID, func(current *homeauth.Auth) bool {
			return pluginAuthRegistrationStillCurrent(current, a)
		}, publish)
	} else {
		published = publish()
	}
	if !published {
		return
	}
	if r.coreManager != nil {
		modelIDs := make([]string, 0, len(models))
		for _, model := range models {
			if model != nil {
				modelIDs = append(modelIDs, model.ID)
			}
		}
		r.coreManager.SetModelAliasHints(a, modelIDs)
	}
}

func (r *Runtime) applyPluginModelAuthUpdateFenced(auth, update *homeauth.Auth, expectedEpoch uint64) (*homeauth.Auth, bool) {
	if r == nil || r.coreManager == nil || auth == nil || update == nil {
		return auth, true
	}
	superseded := false
	updated, changed, errUpdate := r.coreManager.MutateByID(context.Background(), auth.ID, func(current *homeauth.Auth) (bool, error) {
		if !pluginAuthRegistrationStillCurrent(current, auth) || registry.GetGlobalRegistry().ClientRegistrationEpoch(auth.ID) != expectedEpoch {
			superseded = true
			return false, nil
		}
		if strings.TrimSpace(update.Provider) != "" {
			current.Provider = update.Provider
		}
		if strings.TrimSpace(update.FileName) != "" {
			current.FileName = update.FileName
		}
		if strings.TrimSpace(update.Label) != "" {
			current.Label = update.Label
		}
		if update.Prefix != "" {
			current.Prefix = update.Prefix
		}
		if update.ProxyURL != "" {
			current.ProxyURL = update.ProxyURL
		}
		if update.Status != "" {
			current.Status = update.Status
		}
		if update.StatusMessage != "" {
			current.StatusMessage = update.StatusMessage
		}
		current.Disabled = update.Disabled
		if current.Disabled {
			current.Status = homeauth.StatusDisabled
		}
		current.Unavailable = update.Unavailable
		if !update.NextRefreshAfter.IsZero() {
			current.NextRefreshAfter = update.NextRefreshAfter
		}
		if len(update.Metadata) > 0 {
			if current.Metadata == nil {
				current.Metadata = make(map[string]any, len(update.Metadata))
			}
			for key, value := range update.Metadata {
				current.Metadata[key] = value
			}
		}
		if len(update.Attributes) > 0 {
			if current.Attributes == nil {
				current.Attributes = make(map[string]string, len(update.Attributes))
			}
			for key, value := range update.Attributes {
				current.Attributes[key] = value
			}
		}
		return true, nil
	})
	if superseded {
		return nil, false
	}
	if errUpdate != nil {
		if _, exists := r.coreManager.GetByID(auth.ID); !exists {
			return nil, false
		}
		log.Warnf("plugin model registration for auth %s failed to commit auth update: %v", auth.ID, errUpdate)
		return auth, true
	}
	if changed && updated != nil {
		return updated, true
	}
	return auth, true
}

// PluginModelsForProvider returns static model definitions registered by Home-loaded plugins for providerKey.
func (r *Runtime) PluginModelsForProvider(providerKey string) []*ModelInfo {
	return r.pluginModelsForProvider(providerKey)
}

func (r *Runtime) pluginModelsForProvider(providerKey string) []*ModelInfo {
	if r == nil || r.pluginHost == nil {
		return nil
	}
	return pluginModelsToHomeModels(r.pluginHost.ModelsForProvider(providerKey))
}

func appendDistinctModels(models, extras []*ModelInfo) []*ModelInfo {
	if len(extras) == 0 {
		return models
	}
	out := make([]*ModelInfo, 0, len(models)+len(extras))
	seen := make(map[string]struct{}, len(models)+len(extras))
	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := strings.TrimSpace(model.ID)
		if modelID != "" {
			seen[modelID] = struct{}{}
		}
		out = append(out, model)
	}
	for _, model := range extras {
		if model == nil {
			continue
		}
		modelID := strings.TrimSpace(model.ID)
		if modelID == "" {
			continue
		}
		if _, exists := seen[modelID]; exists {
			continue
		}
		seen[modelID] = struct{}{}
		out = append(out, model)
	}
	return out
}

func pluginRuntimeConfig(cfg *config.Config) sdkpluginhost.RuntimeConfig {
	if cfg == nil {
		return sdkpluginhost.RuntimeConfig{}
	}
	return sdkpluginhost.RuntimeConfig{
		Enabled:             cfg.Plugins.Enabled,
		Dir:                 pluginRootFromConfigDir(cfg.Plugins.Dir),
		AuthDir:             cfg.AuthDir,
		ProxyURL:            cfg.ProxyURL,
		ForceModelPrefix:    cfg.ForceModelPrefix,
		OAuthExcludedModels: cloneStringSliceMap(cfg.OAuthExcludedModels),
		OAuthModelAlias:     pluginOAuthModelAlias(cfg.OAuthModelAlias),
		Configs:             pluginInstanceConfigs(cfg.Plugins.Configs),
	}
}

func pluginInstanceConfigs(in map[string]config.PluginInstanceConfig) map[string]sdkpluginhost.PluginInstanceConfig {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]sdkpluginhost.PluginInstanceConfig, len(in))
	for id, item := range in {
		if !pluginInstanceLoadsInHome(id, item) {
			continue
		}
		out[id] = sdkpluginhost.PluginInstanceConfig{
			Enabled:  item.Enabled,
			Priority: item.Priority,
			Raw:      item.Raw,
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func pluginInstanceLoadsInHome(id string, item config.PluginInstanceConfig) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	if item.Raw.Kind == 0 || yamlMappingValue(&item.Raw, "store") == nil {
		return true
	}
	return pluginConfigHomeLoadEnabled(item)
}

func pluginConfigHomeLoadEnabled(item config.PluginInstanceConfig) bool {
	if boolFromYAMLNode(yamlMappingValue(&item.Raw, "load-in-home")) {
		return true
	}
	homeNode := yamlMappingValue(&item.Raw, "home")
	if boolFromYAMLNode(homeNode) {
		return true
	}
	if homeNode != nil && homeNode.Kind == yaml.MappingNode {
		return boolFromYAMLNode(yamlMappingValue(homeNode, "enabled")) || boolFromYAMLNode(yamlMappingValue(homeNode, "load"))
	}
	return false
}

func boolFromYAMLNode(node *yaml.Node) bool {
	if node == nil || node.Kind == 0 {
		return false
	}
	var value bool
	if errDecode := node.Decode(&value); errDecode != nil {
		return false
	}
	return value
}

func pluginOAuthModelAlias(in map[string][]config.OAuthModelAlias) map[string][]sdkpluginhost.OAuthModelAlias {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]sdkpluginhost.OAuthModelAlias, len(in))
	for provider, aliases := range in {
		items := make([]sdkpluginhost.OAuthModelAlias, 0, len(aliases))
		for _, alias := range aliases {
			items = append(items, sdkpluginhost.OAuthModelAlias{
				Name:  alias.Name,
				Alias: alias.Alias,
				Fork:  alias.Fork,
			})
		}
		out[provider] = items
	}
	return out
}

func homeAuthToPluginAuth(auth *homeauth.Auth) *cpaauth.Auth {
	if auth == nil {
		return nil
	}
	return &cpaauth.Auth{
		ID:               auth.ID,
		Index:            auth.Index,
		Provider:         auth.Provider,
		Prefix:           auth.Prefix,
		FileName:         auth.FileName,
		Label:            auth.Label,
		Status:           cpaauth.Status(auth.Status),
		StatusMessage:    auth.StatusMessage,
		Disabled:         auth.Disabled,
		Unavailable:      auth.Unavailable,
		ProxyURL:         auth.ProxyURL,
		Attributes:       cloneStringMap(auth.Attributes),
		Metadata:         cloneAnyMap(auth.Metadata),
		CreatedAt:        auth.CreatedAt,
		UpdatedAt:        auth.UpdatedAt,
		LastRefreshedAt:  auth.LastRefreshedAt,
		NextRefreshAfter: auth.NextRefreshAfter,
		NextRetryAfter:   auth.NextRetryAfter,
		Runtime:          auth.Runtime,
		Success:          auth.Success,
		Failed:           auth.Failed,
	}
}

func pluginAuthToHomeAuth(auth *cpaauth.Auth) *homeauth.Auth {
	if auth == nil {
		return nil
	}
	metadata := metadataFromPluginAuth(auth)
	return &homeauth.Auth{
		ID:               auth.ID,
		Index:            auth.Index,
		Provider:         auth.Provider,
		Prefix:           auth.Prefix,
		FileName:         auth.FileName,
		Label:            auth.Label,
		Status:           homeauth.Status(auth.Status),
		StatusMessage:    auth.StatusMessage,
		Disabled:         auth.Disabled,
		Unavailable:      auth.Unavailable,
		ProxyURL:         auth.ProxyURL,
		Attributes:       cloneStringMap(auth.Attributes),
		Metadata:         metadata,
		CreatedAt:        auth.CreatedAt,
		UpdatedAt:        auth.UpdatedAt,
		LastRefreshedAt:  auth.LastRefreshedAt,
		NextRefreshAfter: auth.NextRefreshAfter,
		NextRetryAfter:   auth.NextRetryAfter,
		Runtime:          auth.Runtime,
		Success:          auth.Success,
		Failed:           auth.Failed,
	}
}

func pluginAuthsToHomeAuths(auths []*cpaauth.Auth) []*homeauth.Auth {
	if len(auths) == 0 {
		return nil
	}
	out := make([]*homeauth.Auth, 0, len(auths))
	for _, auth := range auths {
		converted := pluginAuthToHomeAuth(auth)
		if converted == nil {
			continue
		}
		out = append(out, converted)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func metadataFromPluginAuth(auth *cpaauth.Auth) map[string]any {
	if auth == nil {
		return nil
	}
	out := map[string]any{}
	if rawProvider, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
		if raw := rawProvider.RawJSON(); len(raw) > 0 {
			var decoded map[string]any
			if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal == nil {
				for key, value := range decoded {
					out[key] = value
				}
			}
		}
	}
	for key, value := range auth.Metadata {
		out[key] = value
	}
	if provider := strings.TrimSpace(auth.Provider); provider != "" {
		out["type"] = provider
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func pluginModelsToHomeModels(models []sdkpluginhost.ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if strings.TrimSpace(model.ID) == "" {
			continue
		}
		out = append(out, pluginModelToHomeModel(model))
	}
	return out
}

func pluginModelToHomeModel(model sdkpluginhost.ModelInfo) *ModelInfo {
	info := &ModelInfo{
		ID:                         model.ID,
		Object:                     model.Object,
		Created:                    model.Created,
		OwnedBy:                    model.OwnedBy,
		Type:                       model.Type,
		DisplayName:                model.DisplayName,
		Name:                       model.Name,
		Version:                    model.Version,
		Description:                model.Description,
		InputTokenLimit:            int(model.InputTokenLimit),
		OutputTokenLimit:           int(model.OutputTokenLimit),
		SupportedGenerationMethods: cloneStringSlice(model.SupportedGenerationMethods),
		ContextLength:              int(model.ContextLength),
		MaxCompletionTokens:        int(model.MaxCompletionTokens),
		SupportedParameters:        cloneStringSlice(model.SupportedParameters),
		SupportedInputModalities:   cloneStringSlice(model.SupportedInputModalities),
		SupportedOutputModalities:  cloneStringSlice(model.SupportedOutputModalities),
		Thinking:                   pluginThinkingToHomeThinking(model.Thinking),
		UserDefined:                model.UserDefined,
	}
	// The released SDK can predate plugin Decisions declarations.
	if declared, ok := any(model).(interface{ GetSupportsDecisions() bool }); ok {
		info.SupportsDecisions = declared.GetSupportsDecisions()
	}
	return info
}

func pluginThinkingToHomeThinking(thinking *sdkpluginhost.ThinkingSupport) *registry.ThinkingSupport {
	if thinking == nil {
		return nil
	}
	return &registry.ThinkingSupport{
		Min:            thinking.Min,
		Max:            thinking.Max,
		ZeroAllowed:    thinking.ZeroAllowed,
		DynamicAllowed: thinking.DynamicAllowed,
		DisableType:    thinking.DisableType,
		Levels:         cloneStringSlice(thinking.Levels),
	}
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return append([]string(nil), in...)
}

func cloneStringSliceMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for key, values := range in {
		out[key] = cloneStringSlice(values)
	}
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// PluginHost exposes the Home-owned host to management operations. Credentials
// supplied to it are loaded from the Home repository, not an SDK file store.
func (r *Runtime) PluginHost() *sdkpluginhost.Host {
	if r == nil {
		return nil
	}
	return r.pluginHost
}

type hostPluginAuthParser struct {
	host *sdkpluginhost.Host
}

func (p hostPluginAuthParser) ParseAuth(ctx context.Context, req pluginapi.AuthParseRequest) (*homeauth.Auth, bool, error) {
	if p.host == nil {
		return nil, false, nil
	}
	auth, handled, errParse := p.host.ParseAuth(ctx, req)
	if auth == nil {
		return nil, handled, errParse
	}
	return pluginAuthToHomeAuth(auth), handled, errParse
}

func (p hostPluginAuthParser) ParseAuths(ctx context.Context, req pluginapi.AuthParseRequest) ([]*homeauth.Auth, bool, error) {
	if p.host == nil {
		return nil, false, nil
	}
	auths, handled, errParse := p.host.ParseAuths(ctx, req)
	if errParse != nil || !handled {
		return nil, handled, errParse
	}
	return pluginAuthsToHomeAuths(auths), handled, nil
}

// NewImportPluginAuthParser initializes a short-lived plugin host for offline
// CLI local-state imports so plugin-owned auth files are parsed identically to runtime.
func NewImportPluginAuthParser(ctx context.Context, cfg *config.Config, authDir string) (synthesizer.PluginAuthParser, func()) {
	if cfg == nil || !cfg.Plugins.Enabled {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rtCfg := pluginRuntimeConfig(cfg)
	if trimmedAuthDir := strings.TrimSpace(authDir); trimmedAuthDir != "" {
		rtCfg.AuthDir = trimmedAuthDir
	}
	host := sdkpluginhost.New()
	host.ApplyConfig(ctx, rtCfg)
	return hostPluginAuthParser{host: host}, func() {
		host.ShutdownAll()
	}
}
