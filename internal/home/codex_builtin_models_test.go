package home

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
)

func TestCodexImageAliasSurvivesSynthesisAndRegistration(t *testing.T) {
	for _, id := range []string{
		"gpt-image-2.5", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
		"gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst",
	} {
		t.Run(id, func(t *testing.T) {
			const upstream = "vendor/upstream-image-25"
			cfg := &config.Config{CodexKey: []config.CodexKey{{APIKey: "test-codex-image-key", Models: []config.CodexModel{{
				Name: upstream, Alias: id, DisplayName: "Custom Image", ForceMapping: true,
			}}}}}
			checkModel := func(models []*ModelInfo) {
				t.Helper()
				if len(models) != 1 || models[0].ID != id {
					t.Fatalf("expected only the configured alias %s, got %+v", id, models)
				}
				model := models[0]
				if model.Name != upstream || model.DisplayName != "Custom Image" || model.ConfigDisplayName != "Custom Image" || !model.UserDefined || !model.ForceMapping {
					t.Errorf("configured image mapping changed: %+v", model)
				}
			}
			checkModel(buildCodexConfigModels(&cfg.CodexKey[0]))
			auths, errSynthesize := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{
				Config: cfg, Now: time.Unix(1, 0), IDGenerator: synthesizer.NewStableIDGenerator(),
			})
			if errSynthesize != nil || len(auths) != 1 {
				t.Fatalf("Synthesize() = (%d auths, %v), want 1 auth", len(auths), errSynthesize)
			}
			// Match database JSON serialization, without retaining a runtime config fallback.
			data, errMarshal := json.Marshal(auths[0])
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			var restored coreauth.Auth
			if errUnmarshal := json.Unmarshal(data, &restored); errUnmarshal != nil {
				t.Fatal(errUnmarshal)
			}
			checkModel(modelInfosFromAuthMetadata(&restored, homeConfigModelsMetadataKey))
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(&config.Config{})
			if _, errRegister := manager.Register(t.Context(), &restored); errRegister != nil {
				t.Fatal(errRegister)
			}
			runtime := &Runtime{coreManager: manager, cfg: &config.Config{}}
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(restored.ID) })
			runtime.registerModelsForAuth(&restored)
			manager.RefreshSchedulerEntry(restored.ID)
			checkModel(registry.GetGlobalRegistry().GetModelsForClient(restored.ID))
			if got := manager.ResolveExecutionModel(&restored, id); got != upstream {
				t.Errorf("ResolveExecutionModel() = %q, want %q", got, upstream)
			}
			decision, errDispatch := manager.Dispatch(t.Context(), []string{"codex"}, id, coreauth.Options{})
			if errDispatch != nil {
				t.Fatal(errDispatch)
			}
			if decision == nil || decision.UpstreamModel != upstream || !decision.ForceMapping || decision.OriginalAlias != id {
				t.Fatalf("Dispatch() lost configured mapping: %+v", decision)
			}
		})
	}
}

func TestCodexAPIKeyModelRegistration(t *testing.T) {
	var defaults, without25, without26 []string
	for _, model := range registry.GetCodexProModels() {
		defaults = append(defaults, model.ID)
		if !strings.HasPrefix(model.ID, "gpt-image-2.5") {
			without25 = append(without25, model.ID)
		}
		if !strings.HasPrefix(model.ID, "gpt-image-2.6") {
			without26 = append(without26, model.ID)
		}
	}
	const image = "gpt-image-2.5"
	implicit := map[string]any{"id": "gpt-image-2", "version": "gpt-image-2", "user_defined": false}
	override := map[string]any{
		"id": image, "name": "vendor/image", "user_defined": false, "thinking": map[string]any{"levels": []string{"low"}},
		"config_display_name": "Custom Image", "force_mapping": true, "support_configuration_update": true,
	}

	for _, tc := range []struct {
		name     string
		models   []config.CodexModel
		legacy   []map[string]any
		excluded []string
		want     []string
	}{
		{name: "omitted", want: defaults},
		{name: "empty", models: []config.CodexModel{}, want: defaults},
		{name: "explicit text only", models: []config.CodexModel{{Name: "text-only"}}, want: []string{"text-only"}},
		{name: "explicit without usable aliases", models: []config.CodexModel{{}}},
		{name: "legacy defaults", legacy: []map[string]any{implicit}, want: defaults},
		{name: "legacy defaults with exclusions", legacy: []map[string]any{implicit}, excluded: []string{"gpt-image-2.5*"}, want: without25},
		{name: "legacy defaults with 2.6 exclusions", legacy: []map[string]any{implicit}, excluded: []string{"gpt-image-2.6*"}, want: without26},
		{name: "legacy explicit image", legacy: []map[string]any{implicit, override}, want: []string{image}},
		{name: "legacy explicit image excluded", legacy: []map[string]any{implicit, override}, excluded: []string{image}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := config.CodexKey{APIKey: "test-key", Models: tc.models, ExcludedModels: tc.excluded}
			auths, errSynthesize := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{
				Config: &config.Config{CodexKey: []config.CodexKey{entry}}, Now: time.Unix(1, 0), IDGenerator: synthesizer.NewStableIDGenerator(),
			})
			if errSynthesize != nil || len(auths) != 1 {
				t.Fatalf("synthesized %d credentials: %v", len(auths), errSynthesize)
			}
			auth := auths[0]
			if tc.legacy != nil {
				auth.Metadata = map[string]any{homeConfigModelsMetadataKey: tc.legacy}
				auth.Attributes["auth_kind"] = "api_key"
			}
			// The database index retains routing metadata but has no live config entry.
			var stored coreauth.Auth
			raw, errMarshal := json.Marshal(auth)
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			if errRestore := json.Unmarshal(raw, &stored); errRestore != nil {
				t.Fatal(errRestore)
			}
			stored.Attributes["plan_type"] = "free"
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(&config.Config{})
			if _, errRegister := manager.Register(t.Context(), &stored); errRegister != nil {
				t.Fatal(errRegister)
			}
			runtime := &Runtime{coreManager: manager, cfg: &config.Config{}}
			reg := registry.GetGlobalRegistry()
			t.Cleanup(func() { reg.UnregisterClient(stored.ID) })
			before, errBefore := json.Marshal(stored.Metadata)
			if errBefore != nil {
				t.Fatal(errBefore)
			}
			for range 2 {
				runtime.registerModelsForAuth(&stored)
				got := reg.GetModelsForClient(stored.ID)
				if len(got) != len(tc.want) {
					t.Fatalf("registered %d models, want %d", len(got), len(tc.want))
				}
				for _, model := range got {
					if !slices.Contains(tc.want, model.ID) {
						t.Errorf("unexpected model %q", model.ID)
					}
					if tc.legacy != nil && model.ID == image && len(tc.want) == 1 {
						if model.Name != "vendor/image" || !model.ForceMapping || model.ConfigDisplayName != "Custom Image" || model.Thinking == nil || !model.SupportConfigurationUpdate {
							t.Errorf("lost stored image override: %+v", model)
						}
					} else if model.SupportConfigurationUpdate {
						t.Errorf("%s unexpectedly supports configuration updates", model.ID)
					}
				}
			}
			after, errAfter := json.Marshal(stored.Metadata)
			if errAfter != nil || !bytes.Equal(before, after) {
				t.Fatal("registration changed stored metadata")
			}
			manager.RefreshSchedulerEntry(stored.ID)
			for _, id := range []string{"text-only", "gpt-image-1.5", image, "gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "gpt-6.2-sol"} {
				decision, errDispatch := manager.Dispatch(t.Context(), []string{"codex"}, id, coreauth.Options{})
				if got, want := errDispatch == nil && decision != nil, slices.Contains(tc.want, id); got != want {
					t.Errorf("dispatch(%s) = %t, want %t (error %v)", id, got, want, errDispatch)
				}
			}
		})
	}
}
