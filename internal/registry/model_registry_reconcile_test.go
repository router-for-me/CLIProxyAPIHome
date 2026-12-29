package registry

import (
	"reflect"
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestLocalExecutorRouteOwnersFollowRegistration(t *testing.T) {
	reg := &ModelRegistry{
		models: make(map[string]*ModelRegistration), clientModels: make(map[string][]string),
		clientModelInfos: make(map[string]map[string]*ModelInfo), clientProviders: make(map[string]string),
		mutex: &sync.RWMutex{},
	}
	reg.RegisterClient("b", "gemini", []*ModelInfo{{ID: "ACP/Shared"}, {ID: "acp/shared"}, {ID: "acp/shared"}, {ID: "plain"}})
	reg.RegisterClient("a", "codex", []*ModelInfo{{ID: "acp/shared"}})
	for _, tt := range []struct {
		query string
		want  map[string][]string
	}{
		{"", map[string][]string{"acp/shared": {"a", "b"}}},
		{"acp/SHARED", map[string][]string{"acp/shared": {"a", "b"}}},
		{"plain", map[string][]string{}},
	} {
		if got := reg.LocalExecutorRouteOwners(tt.query); !reflect.DeepEqual(got, tt.want) {
			t.Fatalf("owners(%q) = %v, want %v", tt.query, got, tt.want)
		}
	}
	reg.RegisterClient("b", "gemini", []*ModelInfo{{ID: "AcP/SHARED"}, {ID: "acp/new"}})
	reg.UnregisterClient("a")
	want := map[string][]string{"acp/shared": {"b"}, "acp/new": {"b"}}
	if got := reg.LocalExecutorRouteOwners(""); !reflect.DeepEqual(got, want) {
		t.Fatalf("owners after replacement = %v, want %v", got, want)
	}
	reg.RegisterClientWithCandidates("b", "gemini", []*ModelInfo{{ID: "acp/new"}}, []*ModelInfo{{ID: "acp/shared"}})
	want = map[string][]string{"acp/new": {"b"}}
	if got := reg.LocalExecutorRouteOwners(""); !reflect.DeepEqual(got, want) {
		t.Fatalf("owners after exclusion = %v, want %v", got, want)
	}
	reg.RegisterClient("b", "gemini", nil)
	if got := reg.LocalExecutorRouteOwners(""); len(got) != 0 {
		t.Fatalf("empty registration retained routes: %v", got)
	}
}

func TestModelRegistryStateLogsOnlyTransitions(t *testing.T) {
	const clientID = "state-client"
	const modelID = "state-model"
	modelRegistry := &ModelRegistry{
		models: make(map[string]*ModelRegistration), clientModels: make(map[string][]string),
		clientModelInfos: make(map[string]map[string]*ModelInfo), clientProviders: make(map[string]string),
		mutex: &sync.RWMutex{},
	}
	modelRegistry.RegisterClient(clientID, "gemini", []*ModelInfo{{ID: modelID}})

	savedLevel := log.GetLevel()
	savedHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	hook := logtest.NewGlobal()
	log.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		log.SetLevel(savedLevel)
		log.StandardLogger().ReplaceHooks(savedHooks)
	})

	modelRegistry.SetModelQuotaExceeded(clientID, modelID)
	registration := modelRegistry.models[modelID]
	oldQuotaTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	registration.QuotaExceededClients[clientID] = &oldQuotaTime
	beforeRefresh := time.Now()
	modelRegistry.SetModelQuotaExceeded(clientID, modelID)
	quotaTime := registration.QuotaExceededClients[clientID]
	if quotaTime == nil || quotaTime.Before(beforeRefresh) {
		t.Fatalf("quota timestamp = %v, want refreshed timestamp", quotaTime)
	}
	if !quotaTime.Add(modelQuotaExceededWindow).After(beforeRefresh) {
		t.Fatal("repeated quota marker did not renew the quota window")
	}

	modelRegistry.SuspendClientModel(clientID, modelID, "quota")
	registration.LastUpdated = oldQuotaTime
	modelRegistry.SuspendClientModel(clientID, modelID, "quota")
	if !registration.LastUpdated.Equal(oldQuotaTime) {
		t.Fatal("identical suspension changed LastUpdated")
	}
	modelRegistry.SuspendClientModel(clientID, modelID, "forbidden")
	if registration.SuspendedClients[clientID] != "forbidden" || !registration.LastUpdated.After(oldQuotaTime) {
		t.Fatal("suspension reason transition was not applied")
	}
	modelRegistry.SuspendClientModel(clientID, modelID, "forbidden")
	modelRegistry.ResumeClientModel(clientID, modelID)
	modelRegistry.ResumeClientModel(clientID, modelID)
	if _, exists := registration.SuspendedClients[clientID]; exists {
		t.Fatal("resume retained suspension state")
	}
	modelRegistry.ClearModelQuotaExceeded(clientID, modelID)
	modelRegistry.SetModelQuotaExceeded(clientID, modelID)

	var messages []string
	for _, entry := range hook.AllEntries() {
		messages = append(messages, entry.Message)
	}
	want := []string{
		"Marked model state-model as quota exceeded for client state-client",
		"Suspended client state-client for model state-model: quota",
		"Updated suspension reason for client state-client for model state-model: quota -> forbidden",
		"Resumed client state-client for model state-model",
		"Marked model state-model as quota exceeded for client state-client",
	}
	if !reflect.DeepEqual(messages, want) {
		t.Fatalf("state logs = %#v, want %#v", messages, want)
	}
}

func TestRegisterClientPreservesUnchangedBindingState(t *testing.T) {
	for _, tc := range []struct {
		name         string
		initialCount int
		nextCount    int
	}{
		{name: "metadata-only", initialCount: 1, nextCount: 1},
		{name: "duplicate-added", initialCount: 1, nextCount: 2},
		{name: "duplicate-removed", initialCount: 2, nextCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const clientID = "preserved-client"
			const modelID = "preserved-model"
			modelRegistry := &ModelRegistry{
				models: make(map[string]*ModelRegistration), clientModels: make(map[string][]string),
				clientModelInfos: make(map[string]map[string]*ModelInfo), clientProviders: make(map[string]string),
				mutex: &sync.RWMutex{},
			}
			models := make([]*ModelInfo, tc.initialCount)
			for i := range models {
				models[i] = &ModelInfo{ID: modelID, Name: "before"}
			}
			modelRegistry.RegisterClient(clientID, "gemini", models)
			modelRegistry.SetModelQuotaExceeded(clientID, modelID)
			modelRegistry.SuspendClientModel(clientID, modelID, "quota")
			quotaTime := modelRegistry.models[modelID].QuotaExceededClients[clientID]

			models = make([]*ModelInfo, tc.nextCount)
			for i := range models {
				models[i] = &ModelInfo{ID: modelID, Name: "after"}
			}
			modelRegistry.RegisterClient(clientID, "gemini", models)
			registration := modelRegistry.models[modelID]
			if registration.QuotaExceededClients[clientID] != quotaTime || registration.SuspendedClients[clientID] != "quota" {
				t.Fatal("re-registration cleared unchanged binding state")
			}
			if registration.Count != tc.nextCount || registration.Providers["gemini"] != tc.nextCount || registration.Info.Name != "after" {
				t.Fatalf("registration metadata/counts not updated: %#v", registration)
			}
		})
	}
}

func TestSharedModelDefinitionAfterWithdrawal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*ModelRegistry)
		wantGlobal int
	}{
		{"unregister", func(r *ModelRegistry) { r.UnregisterClient("private") }, 12000},
		{"empty", func(r *ModelRegistry) { r.RegisterClient("private", "claude", nil) }, 12000},
		{"excluded", func(r *ModelRegistry) {
			r.RegisterClient("private", "claude", []*ModelInfo{{ID: "other"}})
		}, 12000},
		{"provider-change", func(r *ModelRegistry) {
			r.RegisterClient("private", "new", []*ModelInfo{{ID: "shared", ContextLength: 32000}})
		}, 32000},
		{"newer-global", func(r *ModelRegistry) {
			r.RegisterClient("peer", "second", []*ModelInfo{{ID: "shared", ContextLength: 16000}})
			r.UnregisterClient("private")
		}, 16000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &ModelRegistry{
				models: make(map[string]*ModelRegistration), clientModels: make(map[string][]string),
				clientModelInfos: make(map[string]map[string]*ModelInfo), clientProviders: make(map[string]string),
				mutex: &sync.RWMutex{},
			}
			r.RegisterClient("z-public", "claude", []*ModelInfo{{ID: "shared", ContextLength: 4000}})
			// Reusing the caller's model must not overwrite an earlier publication.
			model := &ModelInfo{ID: "shared", ContextLength: 8000}
			r.RegisterClient("a-public", "claude", []*ModelInfo{model})
			r.RegisterClient("peer", "second", []*ModelInfo{{ID: "shared", ContextLength: 12000}})
			model.ContextLength = 200000
			r.RegisterClient("private", "claude", []*ModelInfo{model, {ID: "shared"}})
			tc.change(r)

			if info := r.GetModelInfo("shared", ""); info == nil || info.ContextLength != tc.wantGlobal {
				t.Errorf("global definition = %+v, want context length %d", info, tc.wantGlobal)
			}
			if info := r.GetModelInfo("shared", "claude"); info == nil || info.ContextLength != 8000 {
				t.Errorf("claude definition = %+v, want context length 8000", info)
			}
		})
	}
}

func TestRegisterClientClearsRemovedBindingState(t *testing.T) {
	for _, operation := range []string{"provider-change", "provider-removed", "model-removed", "empty-models", "unregister"} {
		t.Run(operation, func(t *testing.T) {
			const clientID = "removed-client"
			const peerID = "retained-peer"
			const modelID = "shared-state-model"
			modelRegistry := &ModelRegistry{
				models: make(map[string]*ModelRegistration), clientModels: make(map[string][]string),
				clientModelInfos: make(map[string]map[string]*ModelInfo), clientProviders: make(map[string]string),
				mutex: &sync.RWMutex{},
			}
			models := []*ModelInfo{{ID: modelID}}
			for _, id := range []string{clientID, peerID} {
				modelRegistry.RegisterClient(id, "gemini", models)
				modelRegistry.SetModelQuotaExceeded(id, modelID)
				modelRegistry.SuspendClientModel(id, modelID, "quota")
			}
			peerQuotaTime := modelRegistry.models[modelID].QuotaExceededClients[peerID]
			switch operation {
			case "provider-change":
				modelRegistry.RegisterClient(clientID, "vertex", models)
			case "provider-removed":
				modelRegistry.RegisterClient(clientID, "", models)
			case "model-removed":
				modelRegistry.RegisterClient(clientID, "gemini", []*ModelInfo{{ID: "replacement-model"}})
			case "empty-models":
				modelRegistry.RegisterClient(clientID, "gemini", nil)
			case "unregister":
				modelRegistry.UnregisterClient(clientID)
			}
			registration := modelRegistry.models[modelID]
			if _, exists := registration.QuotaExceededClients[clientID]; exists {
				t.Fatal("removed binding retained quota state")
			}
			if _, exists := registration.SuspendedClients[clientID]; exists {
				t.Fatal("removed binding retained suspension state")
			}
			if registration.QuotaExceededClients[peerID] != peerQuotaTime || registration.SuspendedClients[peerID] != "quota" {
				t.Fatal("removed binding changed peer state")
			}
		})
	}
}
