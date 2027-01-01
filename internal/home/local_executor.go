package home

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	homeerrors "github.com/router-for-me/CLIProxyAPIHome/internal/errors"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

const LocalExecutorPrefix = registry.LocalExecutorPrefix

// IsLocalExecutorUsage distinguishes a local account index from a Home credential.
func IsLocalExecutorUsage(provider, executorType, authID, alias string) bool {
	return provider != "" && executorType == "plugin:"+provider && strings.TrimSpace(authID) == "" &&
		strings.HasPrefix(alias, LocalExecutorPrefix)
}

// LocalExecutorRoute binds a public ModelInfo to the installed plugin and its exact registered ID.
type LocalExecutorRoute struct {
	Plugin       string
	Version      string
	ConfigDigest string
	Model        registry.ModelInfo
}

// LocalExecutorRoutes resolves the installed ACP catalogs before applying any caller policy.
// A non-nil second result reserves the requested ID for a credential model or explicit alias.
func (r *Runtime) LocalExecutorRoutes(ctx context.Context, requestedModel string) (map[string]LocalExecutorRoute, []string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, plugins, errConfig := r.observeLocalExecutorCatalogs(ctx)
	if errConfig != nil {
		return nil, nil, errConfig
	}
	requestedModel = coreauth.CanonicalModelID(requestedModel)
	if requestedModel == "" && len(plugins) == 0 {
		return nil, nil, nil
	}
	reserved := make(map[string][]string)
	if manager := r.CoreManager(); manager != nil {
		reserved = registry.GetGlobalRegistry().LocalExecutorRouteOwners(requestedModel)
		for name, ids := range reserved {
			ids = slices.DeleteFunc(ids, func(id string) bool { return !manager.CredentialEnabled(id) })
			if len(ids) == 0 {
				delete(reserved, name)
			} else {
				reserved[name] = ids
			}
		}
	}
	if cfg != nil {
		for _, aliases := range cfg.OAuthModelAlias {
			for _, alias := range aliases {
				name := strings.ToLower(coreauth.CanonicalModelID(alias.Alias))
				if strings.HasPrefix(name, LocalExecutorPrefix) {
					if _, registered := reserved[name]; !registered {
						reserved[name] = []string{}
					}
				}
			}
		}
	}

	if authIDs, exists := reserved[strings.ToLower(requestedModel)]; exists {
		return nil, authIDs, nil
	}
	if len(plugins) == 0 {
		return nil, nil, nil
	}

	excluded := sdkconfig.NormalizeExcludedModels(cfg.OAuthExcludedModels["acp"])
	routes := make(map[string]LocalExecutorRoute)
	for _, plugin := range plugins {
		if !plugin.available(ctx) {
			if errContext := ctx.Err(); errContext != nil {
				return nil, nil, errContext
			}
			continue
		}
		id := plugin.manifest.ID
		version := normalizeDesiredPluginFileVersion(plugin.manifest.Version)
		for _, model := range plugin.models {
			if model.ID == "" || strings.TrimSpace(model.ID) != model.ID {
				continue
			}
			public := LocalExecutorPrefix + model.ID
			if _, exists := reserved[strings.ToLower(public)]; exists || (requestedModel != "" && requestedModel != public) {
				continue
			}
			if _, exists := routes[public]; exists || publication.MatchesExcludedModel(excluded, public, model.ID) {
				continue
			}
			model.SourceModelID = model.ID
			model.ID = public
			model.Providers = []string{id}
			routes[public] = LocalExecutorRoute{Plugin: id, Version: version, Model: model, ConfigDigest: plugin.configDigest}
			if requestedModel != "" {
				return routes, nil, nil
			}
		}
	}
	return routes, nil, nil
}

// AdmitLocalExecutor applies the same model, channel, and billing checks as
// credential dispatch. An empty credential ID cannot satisfy channel scope.
func (r *Runtime) AdmitLocalExecutor(ctx context.Context, apiKey, model string, route LocalExecutorRoute) (bool, error) {
	authIDs, modelIDs, errAllowed := r.allowedDispatchIDsForAPIKey(ctx, apiKey, model)
	if errAllowed != nil {
		return false, errAllowed
	}
	if !coreauth.NewModelAccess(authIDs, modelIDs, nil).Allows("", model) {
		// The public credential allowlist also excludes all private accounts.
		// A credential-free executor only needs the original channel/model policy.
		if _, ok := r.clusterAdapter.(apiKeyModelAccessStore); !ok {
			return false, nil
		}
		policy, errAccess := r.ModelAccessForAPIKey(ctx, apiKey)
		if errAccess != nil || !policy.Allows("", model) {
			return false, errAccess
		}
	}
	checkPrice, errPolicy := r.dispatchPriceCheck(ctx, apiKey, model)
	if errPolicy != nil {
		return false, errPolicy
	}
	if checkPrice == nil {
		return true, nil
	}
	allowed, errPrice := checkPrice(route.Plugin, route.Model.SourceModelID)
	if errPrice != nil {
		return false, errPrice
	}
	if !allowed {
		return false, &coreauth.Error{Code: homeerrors.TypeModelNotFound, Message: fmt.Sprintf(homeerrors.MessageModelPriceNotConfiguredFmt, model)}
	}
	return true, nil
}
