package registry

import (
	"slices"
	"sync"
	"testing"
)

func TestGetModelCandidatesByProvider(t *testing.T) {
	reg := &ModelRegistry{
		models:           make(map[string]*ModelRegistration),
		clientModels:     make(map[string][]string),
		clientModelInfos: make(map[string]map[string]*ModelInfo),
		clientProviders:  make(map[string]string),
		mutex:            &sync.RWMutex{},
	}

	reg.RegisterClientWithCandidates("ag-b", "antigravity",
		[]*ModelInfo{{ID: "routed-only"}},
		[]*ModelInfo{{ID: "gemini-4-hydrogen-medium"}, {ID: "gemini-4-hydrogen-low"}},
	)
	// Wildcard exclusion leaves routable models empty while preserving candidates for provider queries.
	reg.RegisterClientWithCandidates("ag-a", "antigravity",
		nil,
		[]*ModelInfo{{ID: "gemini-4-hydrogen-low"}, {ID: "gemini-4-hydrogen-sonar"}},
	)
	reg.RegisterClientWithCandidates("claude-1", "claude",
		nil,
		[]*ModelInfo{{ID: "claude-sonnet-5-5"}},
	)

	got := reg.GetModelCandidatesByProvider("antigravity")
	gotIDs := make([]string, 0, len(got))
	for _, m := range got {
		gotIDs = append(gotIDs, m.ID)
	}
	wantIDs := []string{"gemini-4-hydrogen-low", "gemini-4-hydrogen-medium", "gemini-4-hydrogen-sonar"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("GetModelCandidatesByProvider(antigravity) = %v, want %v", gotIDs, wantIDs)
	}

	// Caller mutations must not leak into registry.
	got[0].ID = "mutated"
	if reg.GetModelCandidatesByProvider("antigravity")[0].ID != "gemini-4-hydrogen-low" {
		t.Fatal("caller mutation leaked into registry candidates")
	}

	// Nil candidates clear the entry for ag-b.
	reg.RegisterClientWithCandidates("ag-b", "antigravity", nil, nil)
	afterClear := reg.GetModelCandidatesByProvider("antigravity")
	afterClearIDs := make([]string, 0, len(afterClear))
	for _, m := range afterClear {
		afterClearIDs = append(afterClearIDs, m.ID)
	}
	if !slices.Equal(afterClearIDs, []string{"gemini-4-hydrogen-low", "gemini-4-hydrogen-sonar"}) {
		t.Fatalf("after clearing ag-b: got %v", afterClearIDs)
	}

	// Unregistering an all-excluded client removes its candidates.
	reg.UnregisterClient("ag-a")
	if remaining := reg.GetModelCandidatesByProvider("antigravity"); len(remaining) != 0 {
		t.Fatalf("expected empty candidates after UnregisterClient, got %+v", remaining)
	}
}
