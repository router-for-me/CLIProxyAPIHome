package home

import (
	"context"
	"reflect"
	"testing"

	cpaauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkpluginhost "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func TestCredentialModelCandidatesSurviveExclusionsAliasesAndPrefixes(t *testing.T) {
	runtime := &Runtime{cfg: &config.Config{
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			"claude": {{Name: "source-a", Alias: "friendly"}},
		},
	}}
	runtime.cfg.ForceModelPrefix = true
	auth := &coreauth.Auth{
		ID: t.Name(), Provider: "claude", Prefix: "team",
		Attributes: map[string]string{"auth_kind": "oauth", "excluded_models": "source-b"},
		Metadata: map[string]any{homeConfigModelsMetadataKey: []map[string]any{
			{"id": "source-a"}, {"id": "source-b"},
		}},
	}
	modelRegistry := registry.GetGlobalRegistry()
	t.Cleanup(func() { modelRegistry.UnregisterClient(auth.ID) })
	ids := func(models []*ModelInfo) []string {
		result := make([]string, 0, len(models))
		for _, model := range models {
			result = append(result, model.ID)
		}
		return result
	}
	runtime.registerModelsForAuth(auth)
	if got := ids(modelRegistry.GetModelsForClient(auth.ID)); !reflect.DeepEqual(got, []string{"team/friendly"}) {
		t.Fatalf("routed models = %v", got)
	}
	candidates := modelRegistry.GetModelCandidatesForClient(auth.ID)
	if got := ids(candidates); !reflect.DeepEqual(got, []string{"source-a", "source-b"}) {
		t.Fatalf("exclusion candidates = %v", got)
	}

	// Saving the candidate ID must remove the alias and prefixed route.
	auth.Attributes["excluded_models"] = candidates[0].ID + ",source-b"
	runtime.registerModelsForAuth(auth)
	if got := modelRegistry.GetModelsForClient(auth.ID); len(got) != 0 {
		t.Fatalf("excluded models still routed: %+v", got)
	}
	candidates = modelRegistry.GetModelCandidatesForClient(auth.ID)
	if len(candidates) != 2 {
		t.Fatalf("all-excluded credential lost its candidates: %+v", candidates)
	}
	candidates[0].ID = "mutated-copy"
	if got := modelRegistry.GetModelCandidatesForClient(auth.ID)[0].ID; got != "source-a" {
		t.Fatalf("candidate reader mutated registry: %s", got)
	}

	auth.Attributes["excluded_models"] = "*"
	runtime.registerModelsForAuth(auth)
	if got := modelRegistry.GetModelCandidatesForClient(auth.ID); len(got) != 2 {
		t.Fatalf("wildcard exclusions removed candidates: %+v", got)
	}
	modelRegistry.UnregisterClient(auth.ID)
	if got := modelRegistry.GetModelCandidatesForClient(auth.ID); got != nil {
		t.Fatalf("unregistered client retained candidates: %+v", got)
	}
}

func TestPluginOAuthModelCandidatesSurviveWildcardExclusionAndClearOnDisable(t *testing.T) {
	const provider = "workbuddy-home-8939"
	runtime := &Runtime{cfg: &config.Config{
		OAuthExcludedModels: map[string][]string{
			provider: {"*"},
		},
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			provider: {{Name: "wb-keep", Alias: "wb-alias"}},
		},
	}}
	runtime.cfg.ForceModelPrefix = true
	auth := &coreauth.Auth{
		ID:       t.Name(),
		Provider: provider,
		Prefix:   "corp",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": "oauth",
		},
	}
	modelRegistry := registry.GetGlobalRegistry()
	t.Cleanup(func() { modelRegistry.UnregisterClient(auth.ID) })

	plugin := publicationTestPlugin{
		result: sdkpluginhost.AuthModelResult{
			Handled:  true,
			Provider: provider,
			Models: []sdkpluginhost.ModelInfo{
				{ID: "wb-excluded", DisplayName: "WB Excluded"},
				{ID: "wb-keep", DisplayName: "WB Keep"},
			},
		},
	}
	runtime.publishModelsForAuth(auth, plugin)
	if routed := modelRegistry.GetModelsForClient(auth.ID); len(routed) != 0 {
		t.Fatalf("wildcard exclusion still routed models: %+v", routed)
	}
	candidates := modelRegistry.GetModelCandidatesByProvider(provider)
	if len(candidates) != 2 || candidates[0].ID != "wb-excluded" || candidates[1].ID != "wb-keep" {
		t.Fatalf("GetModelCandidatesByProvider(%q) = %+v, want [wb-excluded wb-keep]", provider, candidates)
	}

	// Coexisting API-key credential on the same provider keeps per-credential candidates
	// without polluting channel-level OAuth picker candidates.
	apiKeyAuth := &coreauth.Auth{
		ID:       t.Name() + "-apikey",
		Provider: provider,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindAPIKey,
			"api_key":   "sk-home-test",
		},
	}
	t.Cleanup(func() { modelRegistry.UnregisterClient(apiKeyAuth.ID) })
	apiKeyPlugin := publicationTestPlugin{
		result: sdkpluginhost.AuthModelResult{
			Handled:  true,
			Provider: provider,
			Models:   []sdkpluginhost.ModelInfo{{ID: "wb-apikey-only"}},
		},
	}
	runtime.publishModelsForAuth(apiKeyAuth, apiKeyPlugin)
	if perCred := modelRegistry.GetModelCandidatesForClient(apiKeyAuth.ID); len(perCred) != 1 || perCred[0].ID != "wb-apikey-only" {
		t.Fatalf("GetModelCandidatesForClient(apiKeyAuth) = %+v, want [wb-apikey-only]", perCred)
	}
	channelCandidates := modelRegistry.GetChannelModelCandidatesByProvider(provider)
	if len(channelCandidates) != 2 || channelCandidates[0].ID != "wb-excluded" || channelCandidates[1].ID != "wb-keep" {
		t.Fatalf("GetChannelModelCandidatesByProvider(%q) = %+v, want only OAuth [wb-excluded wb-keep]", provider, channelCandidates)
	}

	disabled := auth.Clone()
	disabled.Disabled = true
	disabled.Status = coreauth.StatusDisabled
	runtime.publishModelsForAuth(disabled, plugin)
	if remaining := modelRegistry.GetChannelModelCandidatesByProvider(provider); len(remaining) != 0 {
		t.Fatalf("disabled plugin auth retained channel candidates: %+v", remaining)
	}
}

func TestPluginModelsForAuthDisabledUpdateClearsCandidatesUnderWildcardExclusion(t *testing.T) {
	const provider = "workbuddy-home-disable-update-8939"
	cfg := &config.Config{
		OAuthExcludedModels: map[string][]string{
			provider: {"*"},
		},
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	runtime := &Runtime{cfg: cfg, coreManager: manager}
	auth := &coreauth.Auth{
		ID:         t.Name(),
		Provider:   provider,
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"auth_kind": "oauth"},
	}
	modelRegistry := registry.GetGlobalRegistry()
	t.Cleanup(func() { modelRegistry.UnregisterClient(auth.ID) })

	registered, errReg := manager.Register(t.Context(), auth)
	if errReg != nil {
		t.Fatalf("manager.Register: %v", errReg)
	}

	// Seed candidates under wildcard exclusion.
	runtime.publishModelsForAuth(registered, publicationTestPlugin{
		result: sdkpluginhost.AuthModelResult{
			Handled:  true,
			Provider: provider,
			Models:   []sdkpluginhost.ModelInfo{{ID: "wb-a"}, {ID: "wb-b"}},
		},
	})
	if got := modelRegistry.GetChannelModelCandidatesByProvider(provider); len(got) != 2 {
		t.Fatalf("initial channel candidates = %+v, want 2", got)
	}

	// Plugin returns both models and Disabled=true in AuthUpdate.
	runtime.publishModelsForAuth(registered, publicationTestPlugin{
		result: sdkpluginhost.AuthModelResult{
			Handled:  true,
			Provider: provider,
			Models:   []sdkpluginhost.ModelInfo{{ID: "wb-a"}, {ID: "wb-b"}},
			Auth:     &cpaauth.Auth{Provider: provider, Disabled: true, Status: cpaauth.StatusDisabled},
		},
	})
	current, ok := manager.GetByID(auth.ID)
	if !ok || !current.Disabled {
		t.Fatalf("expected auth disabled in manager, got ok=%t auth=%+v", ok, current)
	}
	if routed := modelRegistry.GetModelsForClient(auth.ID); len(routed) != 0 {
		t.Fatalf("expected 0 routable models, got %+v", routed)
	}
	if remaining := modelRegistry.GetModelCandidatesByProvider(provider); len(remaining) != 0 {
		t.Fatalf("AuthUpdate.Disabled=true leaked candidates: %+v", remaining)
	}
	if remaining := modelRegistry.GetChannelModelCandidatesByProvider(provider); len(remaining) != 0 {
		t.Fatalf("AuthUpdate.Disabled=true leaked channel candidates: %+v", remaining)
	}
}

type blockingPublicationTestPlugin struct {
	started chan struct{}
	release chan struct{}
	result  sdkpluginhost.AuthModelResult
}

func (p blockingPublicationTestPlugin) ModelsForAuth(context.Context, *cpaauth.Auth) sdkpluginhost.AuthModelResult {
	close(p.started)
	<-p.release
	return p.result
}

func (p blockingPublicationTestPlugin) ModelsForProvider(string) []sdkpluginhost.ModelInfo {
	return nil
}

func TestPluginModelsForAuthStaleResultDiscardedAfterDisableOrRemoval(t *testing.T) {
	for _, mode := range []string{"disable", "remove", "unregister"} {
		t.Run(mode, func(t *testing.T) {
			provider := "workbuddy-home-race-8939-" + mode
			cfg := &config.Config{
				OAuthExcludedModels: map[string][]string{
					provider: {"*"},
				},
			}
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			runtime := &Runtime{cfg: cfg, coreManager: manager}
			auth := &coreauth.Auth{
				ID:         t.Name(),
				Provider:   provider,
				Status:     coreauth.StatusActive,
				Attributes: map[string]string{"auth_kind": "oauth"},
			}
			modelRegistry := registry.GetGlobalRegistry()
			t.Cleanup(func() { modelRegistry.UnregisterClient(auth.ID) })

			registered, errReg := manager.Register(t.Context(), auth)
			if errReg != nil {
				t.Fatalf("manager.Register: %v", errReg)
			}

			plugin := blockingPublicationTestPlugin{
				started: make(chan struct{}),
				release: make(chan struct{}),
				result: sdkpluginhost.AuthModelResult{
					Handled:  true,
					Provider: provider,
					Models:   []sdkpluginhost.ModelInfo{{ID: "wb-stale"}},
					Auth:     &cpaauth.Auth{Provider: provider, Label: "stale-update", Status: cpaauth.StatusActive},
				},
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				runtime.publishModelsForAuth(registered, plugin)
			}()

			<-plugin.started
			switch mode {
			case "disable":
				disabled := registered.Clone()
				disabled.Disabled = true
				disabled.Status = coreauth.StatusDisabled
				runtime.applyCoreAuthAddOrUpdate(t.Context(), disabled)
			case "remove":
				runtime.applyCoreAuthRemove(t.Context(), registered.ID)
			case "unregister":
				modelRegistry.UnregisterClient(registered.ID)
			}
			close(plugin.release)
			<-done

			if routed := modelRegistry.GetModelsForClient(registered.ID); len(routed) != 0 {
				t.Fatalf("%s: stale discovery wrote routable models: %+v", mode, routed)
			}
			if got := modelRegistry.GetModelCandidatesByProvider(provider); len(got) != 0 {
				t.Fatalf("%s: stale discovery resurrected candidates: %+v", mode, got)
			}
			if got := modelRegistry.GetChannelModelCandidatesByProvider(provider); len(got) != 0 {
				t.Fatalf("%s: stale discovery resurrected channel candidates: %+v", mode, got)
			}
			if mode == "disable" {
				current, ok := manager.GetByID(registered.ID)
				if !ok || !current.Disabled {
					t.Fatalf("disable: stale AuthUpdate re-enabled credential: ok=%t auth=%+v", ok, current)
				}
			}
		})
	}
}
