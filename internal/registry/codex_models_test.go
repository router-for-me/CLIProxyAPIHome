package registry

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestCodexEffortUpdatesFollowClientCatalog(t *testing.T) {
	original := GetCodexClientModelsJSON()
	t.Cleanup(func() {
		if _, err := codexCatalogUpdater.publish(original); err != nil {
			t.Error(err)
		}
		if _, err := publishCatalogBytes(embeddedModelsJSON); err != nil {
			t.Error(err)
		}
	})
	const id = "gpt-6.3-astra"
	assertPlan := func(channel, model string, want bool) {
		t.Helper()
		info := LookupStaticModelInfoByChannel(model, channel)
		if info == nil || info.SupportConfigurationUpdate != want {
			t.Fatalf("%s/%s = %+v, want support %t", channel, model, info, want)
		}
	}
	assertPlan("codex-team", id, true)
	assertPlan("codex-plus", id, true)
	assertPlan("codex-free", "gpt-6-chat-thinking", false)
	before := getModels()
	// Removing the template revokes support across all plans.
	doc := ojson.NewDoc(slices.Clone(original))
	for i, entry := range doc.Get("models").Array() {
		if entry.Get("slug").String() == id {
			if err := doc.Delete(fmt.Sprintf("models.%d", i)); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	providers, err := codexCatalogUpdater.publish(doc.Bytes())
	if err != nil || !slices.Equal(providers, []string{"codex"}) {
		t.Fatalf("client refresh = (%v, %v)", providers, err)
	}
	assertPlan("codex-team", id, false)
	assertPlan("codex-plus", id, false)
	if providers, err = publishCatalogBytes(embeddedModelsJSON); err != nil || len(providers) != 0 {
		t.Fatalf("reloading plan definitions changed support: %v, %v", providers, err)
	}
	assertPlan("codex-free", "gpt-6-chat-thinking", false)
	if old := findStaticModel(before.CodexPlus, id); old == nil || !old.SupportConfigurationUpdate {
		t.Fatal("client refresh changed the previous snapshot")
	}
	if providers, err = codexCatalogUpdater.publish(original); err != nil || !slices.Equal(providers, []string{"codex"}) {
		t.Fatalf("restoring client catalog = (%v, %v)", providers, err)
	}
	assertPlan("codex-plus", id, true)
	assertPlan("codex-team", id, true)
}

func TestCodexModeOnlyCatalogChange(t *testing.T) {
	model := &ModelInfo{ID: "test", Thinking: &ThinkingSupport{Levels: []string{"high"}, Modes: []string{"ultra"}}}
	updated := cloneModelInfo(model)
	updated.Thinking.Modes[0] = "persistent"
	if model.Thinking.Modes[0] != "ultra" {
		t.Fatal("cloned modes share storage with the catalog")
	}
	before, after := &staticModelsJSON{}, &staticModelsJSON{}
	before.CodexPlus = []*ModelInfo{model}
	after.CodexPlus = []*ModelInfo{updated}
	if got := detectChangedProviders(before, after); !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("changed providers = %v, want [codex]", got)
	}
}

func TestCodexChannelsIncludeImageBuiltins(t *testing.T) {
	wantIDs := []string{
		"gpt-image-1.5", "gpt-image-2", "gpt-image-2.5", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
		"gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst",
	}
	for _, channel := range []string{"codex", "codex-free", "codex-plus", "codex-team", "codex-pro"} {
		found := make(map[string]bool)
		for _, model := range GetStaticModelDefinitionsByChannel(channel) {
			if model != nil {
				found[model.ID] = true
			}
		}
		for _, id := range wantIDs {
			if !found[id] {
				t.Errorf("%s: missing builtin model %q", channel, id)
			}
			if !IsCodexBuiltinModelID(id) {
				t.Errorf("IsCodexBuiltinModelID(%q) = false, want true", id)
			}
		}
	}
	if IsCodexBuiltinModelID("gpt-5") {
		t.Fatal("IsCodexBuiltinModelID(gpt-5) = true, want false")
	}
}

func TestWithCodexBuiltinsPreservesExistingModels(t *testing.T) {
	for _, userDefined := range []bool{true, false} {
		// Explicit thinking can clear UserDefined; it is not configuration provenance.
		configured := &ModelInfo{
			ID: " GPT-IMAGE-2.5 ", Name: "vendor/upstream-image-25",
			DisplayName: "Custom Image", ConfigDisplayName: "Custom Image",
			UserDefined: userDefined, ForceMapping: true,
			Thinking: &ThinkingSupport{Levels: []string{"low"}},
		}
		input := []*ModelInfo{configured, {ID: "custom"}}
		before := cloneModelInfos(input)
		models := WithCodexBuiltins(input)
		if !reflect.DeepEqual(input, before) {
			t.Fatal("WithCodexBuiltins mutated its input")
		}
		if want := len(WithCodexBuiltins(nil)) + 1; len(models) != want {
			t.Fatalf("got %d models, want %d", len(models), want)
		}
		found := 0
		for _, model := range models {
			if strings.EqualFold(strings.TrimSpace(model.ID), "gpt-image-2.5") {
				found++
				if !reflect.DeepEqual(model, configured) {
					t.Errorf("configured model changed: got %+v, want %+v", model, configured)
				}
			}
		}
		if found != 1 {
			t.Errorf("got %d entries for gpt-image-2.5, want 1", found)
		}
		if again := WithCodexBuiltins(models); !reflect.DeepEqual(again, models) {
			t.Fatal("repeated injection changed the models")
		}
	}
}

func TestCodexCatalogBuiltinsOverrideRemoteDefinitions(t *testing.T) {
	original := getModels()
	catalog := *original
	stale := []*ModelInfo{{ID: "gpt-image-2.5", DisplayName: "Stale Remote Image"}}
	catalog.CodexFree, catalog.CodexPlus, catalog.CodexTeam, catalog.CodexPro = stale, stale, stale, stale
	modelsCatalogStore.mu.Lock()
	modelsCatalogStore.data = &catalog
	modelsCatalogStore.mu.Unlock()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
	})

	for _, channel := range []string{"codex-free", "codex-plus", "codex-team", "codex-pro"} {
		models := GetStaticModelDefinitionsByChannel(channel)
		if want := len(WithCodexBuiltins(nil)); len(models) != want {
			t.Fatalf("%s has %d models, want %d", channel, len(models), want)
		}
		for _, model := range models {
			if model.ID == "gpt-image-2.5" && model.DisplayName != "GPT Image 2.5" {
				t.Errorf("%s retained stale built-in: %+v", channel, model)
			}
		}
	}
}
