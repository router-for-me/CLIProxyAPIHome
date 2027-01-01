package registry

import (
	"reflect"
	"sync"
	"testing"
)

func TestPluginModelCatalogProviderScope(t *testing.T) {
	reg := &ModelRegistry{models: make(map[string]*ModelRegistration), clientModels: make(map[string][]string),
		clientModelInfos: make(map[string]map[string]*ModelInfo), clientProviders: make(map[string]string), mutex: &sync.RWMutex{}}
	reg.RegisterClient("a", "one", []*ModelInfo{{ID: "shared", ContextLength: 100, Thinking: &ThinkingSupport{Levels: []string{"high"}}}})
	reg.RegisterClient("b", "two", []*ModelInfo{{ID: "shared", ContextLength: 200}})
	models, err := reg.PluginModelCatalog(t.Context(), "One")
	if err != nil || len(models) != 1 || models[0].Info.ContextLength != 100 {
		t.Fatalf("wrong provider catalog: %v, %v", models, err)
	}
	models[0].Info.Thinking.Levels[0] = "mutated"
	if reg.GetModelInfo("shared", "one").Thinking.Levels[0] != "high" {
		t.Fatal("plugin catalog aliases live registry")
	}
	reg.SuspendClientModel("a", "shared", "disabled")
	if suspended, errSuspended := reg.PluginModelCatalog(t.Context(), "one"); errSuspended != nil || len(suspended) != 0 {
		t.Fatal("a different provider kept a suspended model visible")
	}
	if missing, errMissing := reg.PluginModelCatalog(t.Context(), "unknown"); errMissing != nil || len(missing) != 0 {
		t.Fatal("unregistered provider received models")
	}
}

func TestGetAvailableModelDefinitionsIncludesBillingProviders(t *testing.T) {
	modelRegistry := &ModelRegistry{
		models:           make(map[string]*ModelRegistration),
		clientModels:     make(map[string][]string),
		clientModelInfos: make(map[string]map[string]*ModelInfo),
		clientProviders:  make(map[string]string),
		mutex:            &sync.RWMutex{},
	}
	model := &ModelInfo{ID: "gpt-5.5", Type: "openai", OwnedBy: "openai"}

	modelRegistry.RegisterClient("codex-client", "codex", []*ModelInfo{model})
	modelRegistry.RegisterClient("compat-client", "OpenRouter", []*ModelInfo{model})

	models := modelRegistry.GetAvailableModelDefinitions()
	if len(models) != 1 {
		t.Fatalf("GetAvailableModelDefinitions() returned %d models, want 1", len(models))
	}
	wantProviders := []string{"codex", "openrouter"}
	if !reflect.DeepEqual(models[0].Providers, wantProviders) {
		t.Fatalf("providers = %#v, want %#v", models[0].Providers, wantProviders)
	}
	if models[0].Type != "openai" {
		t.Fatalf("type = %q, want openai", models[0].Type)
	}

	modelRegistry.UnregisterClient("compat-client")
	models = modelRegistry.GetAvailableModelDefinitions()
	if len(models) != 1 {
		t.Fatalf("GetAvailableModelDefinitions() after unregister returned %d models, want 1", len(models))
	}
	wantProviders = []string{"codex"}
	if !reflect.DeepEqual(models[0].Providers, wantProviders) {
		t.Fatalf("providers after unregister = %#v, want %#v", models[0].Providers, wantProviders)
	}
}

func TestStaticModelDefinitionsExposeCanonicalBillingProviders(t *testing.T) {
	tests := []struct {
		channel  string
		provider string
	}{
		{channel: "claude", provider: "claude"},
		{channel: "gemini", provider: "gemini"},
		{channel: "gemini-interactions", provider: "gemini-interactions"},
		{channel: "vertex", provider: "vertex"},
		{channel: "codex-free", provider: "codex"},
		{channel: "codex-pro", provider: "codex"},
		{channel: "kimi", provider: "kimi"},
		{channel: "antigravity", provider: "antigravity"},
		{channel: "xai", provider: "xai"},
		{channel: "x-ai", provider: "xai"},
		{channel: "grok", provider: "xai"},
		{channel: "devin", provider: "devin"},
		{channel: "meta", provider: "meta"},
		{channel: "muse", provider: "meta"},
	}

	for _, test := range tests {
		t.Run(test.channel, func(t *testing.T) {
			models := GetStaticModelDefinitionsByChannel(test.channel)
			if len(models) == 0 {
				t.Fatalf("GetStaticModelDefinitionsByChannel(%q) returned no models", test.channel)
			}
			for _, model := range models {
				if model == nil {
					continue
				}
				wantProviders := []string{test.provider}
				if !reflect.DeepEqual(model.Providers, wantProviders) {
					t.Fatalf("model %q providers = %#v, want %#v", model.ID, model.Providers, wantProviders)
				}
			}
		})
	}
}

func TestModelRegistrationProvidersNormalizesAndFiltersCounts(t *testing.T) {
	registration := &ModelRegistration{Providers: map[string]int{
		"Codex":        2,
		" codex ":      1,
		" OpenRouter ": 1,
		"zero":         0,
		"negative":     -1,
		"":             1,
	}}

	wantProviders := []string{"codex", "openrouter"}
	if providers := modelRegistrationProviders(registration); !reflect.DeepEqual(providers, wantProviders) {
		t.Fatalf("modelRegistrationProviders() = %#v, want %#v", providers, wantProviders)
	}
}

func TestAllStaticModelDefinitionsUseCanonicalCodexProvider(t *testing.T) {
	modelsByChannel := GetAllStaticModelDefinitions()
	for _, channel := range []string{"codex-free", "codex-team", "codex-plus", "codex-pro"} {
		models := modelsByChannel[channel]
		if len(models) == 0 {
			t.Fatalf("channel %q returned no models", channel)
		}
		for _, model := range models {
			if model == nil {
				continue
			}
			wantProviders := []string{"codex"}
			if !reflect.DeepEqual(model.Providers, wantProviders) {
				t.Fatalf("channel %q model %q providers = %#v, want %#v", channel, model.ID, model.Providers, wantProviders)
			}
		}
	}
}

func TestAllStaticModelDefinitionsIncludesGeminiInteractions(t *testing.T) {
	models := GetAllStaticModelDefinitions()["gemini-interactions"]
	if len(models) == 0 {
		t.Fatal("gemini-interactions static models are missing")
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		if !reflect.DeepEqual(model.Providers, []string{"gemini-interactions"}) {
			t.Fatalf("model %q providers = %#v, want gemini-interactions", model.ID, model.Providers)
		}
	}
}
