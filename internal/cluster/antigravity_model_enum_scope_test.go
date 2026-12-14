package cluster

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

const antigravityGroupedModelCatalog = `{
	"models":{"gemini-test-high":{"model":"MODEL_TEST_HIGH","maxOutputTokens":512}},
	"groupedModels":{"gemini-test":{"supportedThinkingLevels":[{"thinkingSuffix":"high"}]}}
}`

func TestAntigravityModelEnumScopeFencesRestoredCredential(t *testing.T) {
	ctx := t.Context()
	repo := newCredentialFoundationTestRepository(t)
	adapter := NewRuntimeAdapter(repo, "127.0.0.1")
	const id = "48d2e093-0c78-40d3-afbe-dd777be83d49"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, antigravityGroupedModelCatalog)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	auth := &coreauth.Auth{ID: id, Index: id, Provider: "antigravity", Status: coreauth.StatusActive,
		CreatedAt:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata:   map[string]any{"access_token": "access", "refresh_token": "refresh", "project_id": "project"}}
	if _, errInsert := repo.UpsertAuth(ctx, auth, "create"); errInsert != nil {
		t.Fatal(errInsert)
	}
	dispatchScope := func() string {
		t.Helper()
		full, errGet := adapter.GetFullAuth(ctx, id)
		if errGet != nil {
			t.Fatal(errGet)
		}
		dispatch, errSanitize := home.SanitizeAuthForDownstream(full, nil)
		if errSanitize != nil || dispatch == nil || dispatch.Attributes["antigravity_model_enum_scope"] == "" {
			t.Fatalf("missing dispatch scope (error = %v)", errSanitize)
		}
		return dispatch.Attributes["antigravity_model_enum_scope"]
	}
	rt, errRuntime := home.NewRuntime(&config.Config{})
	if errRuntime != nil {
		t.Fatal(errRuntime)
	}
	rt.SetClusterAdapter(adapter)
	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatal(errReload)
	}
	rt.WaitAntigravityProbes()
	old := dispatchScope()
	readSnapshot := func(scope string) ([]byte, bool) {
		t.Helper()
		key := fmt.Sprintf("antigravity:model-enums:v1:%x:%s", sha256.Sum256([]byte(id)), scope)
		value, found, errKV := repo.KVGet(ctx, key)
		if errKV != nil {
			t.Fatal(errKV)
		}
		return value, found
	}
	if snapshot, found := readSnapshot(old); !found || ojson.GetBytes(snapshot, "thinkingGroups.gemini-test.high").Int() != 512 {
		t.Fatalf("original credential has no thinking group snapshot: %s", snapshot)
	}
	if errDelete := adapter.Delete(ctx, id); errDelete != nil {
		t.Fatal(errDelete)
	}
	if _, errRestore := repo.UpsertAuth(ctx, auth, "create"); errRestore != nil {
		t.Fatal(errRestore)
	}
	if errIndex := adapter.RefreshAuthIndex(ctx, id); errIndex != nil {
		t.Fatal(errIndex)
	}
	restored := dispatchScope()
	if restored == old {
		t.Fatal("same-ID restoration inherited the original enum scope")
	}
	if _, found := readSnapshot(restored); found {
		t.Fatal("restored credential can read a snapshot before its first probe")
	}
	rotated := auth.Clone()
	rotated.Metadata["access_token"] = "rotated"
	if _, errSave := adapter.Save(ctx, rotated); errSave != nil {
		t.Fatal(errSave)
	}
	if dispatchScope() != restored {
		t.Fatal("saving a new access token lost the restored credential identity")
	}
}

func TestAntigravityModelEnumsWithProjectAliasesInDatabase(t *testing.T) {
	for _, alias := range []string{"projectId", "project"} {
		t.Run(alias, func(t *testing.T) {
			ctx := t.Context()
			repo := newCredentialFoundationTestRepository(t)
			adapter := NewRuntimeAdapter(repo, "127.0.0.1")
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_, _ = fmt.Fprint(w, antigravityGroupedModelCatalog)
			}))
			t.Cleanup(srv.Close)
			id := "project-alias-" + alias
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			credential := &coreauth.Auth{ID: id, Index: id, Provider: "antigravity", Status: coreauth.StatusActive,
				Attributes: map[string]string{"base_url": srv.URL},
				Metadata:   map[string]any{"access_token": "access", "refresh_token": "refresh", alias: "my-project"}}
			if _, errInsert := repo.UpsertAuth(ctx, credential, "create"); errInsert != nil {
				t.Fatal(errInsert)
			}
			rt, errRuntime := home.NewRuntime(&config.Config{})
			if errRuntime != nil {
				t.Fatal(errRuntime)
			}
			rt.SetClusterAdapter(adapter)
			if errReload := rt.ReloadAuths(ctx); errReload != nil {
				t.Fatal(errReload)
			}
			rt.WaitAntigravityProbes()
			full, errFull := adapter.GetFullAuth(ctx, id)
			if errFull != nil {
				t.Fatal(errFull)
			}
			dispatch, errSanitize := home.SanitizeAuthForDownstream(full, nil)
			if errSanitize != nil {
				t.Fatal(errSanitize)
			}
			key := fmt.Sprintf("antigravity:model-enums:v1:%x:%s", sha256.Sum256([]byte(id)), dispatch.Attributes["antigravity_model_enum_scope"])
			value, found, errKV := repo.KVGet(ctx, key)
			if errKV != nil || !found || ojson.GetBytes(value, "models.gemini-test-high").Str != "MODEL_TEST_HIGH" || requests.Load() != 1 {
				t.Fatalf("alias %s: mapping found = %v, probes = %d, error = %v", alias, found, requests.Load(), errKV)
			}
			if limit := ojson.GetBytes(value, "thinkingGroups.gemini-test.high").Int(); limit != 512 {
				t.Fatalf("alias %s: missing thinking group in database snapshot: %s", alias, value)
			}
		})
	}
}

func TestAntigravityTokenlessClusterProjectionGrantSwapRevokesStaleModelsOnProbeFailure(t *testing.T) {
	ctx := t.Context()
	repo := newCredentialFoundationTestRepository(t)
	adapter := NewRuntimeAdapter(repo, "127.0.0.1")

	var probePhase atomic.Int32 // 0 = grant1 200, 1 = 503, 2 = grant2 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch probePhase.Load() {
		case 0:
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = fmt.Fprint(w, `{"models":{"claude-sonnet-4-6":{"model":"MODEL_CLAUDE"}}}`)
		}
	}))
	t.Cleanup(srv.Close)

	const id = "8b2e2f7f-3a41-4c2b-9f1a-5d22e91f6c01"
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })

	grant1 := &coreauth.Auth{
		ID:         id,
		Index:      id,
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata: map[string]any{
			"access_token":  "access-grant-1",
			"refresh_token": "refresh-grant-1",
			"project_id":    "proj-cluster-swap",
		},
	}
	if _, errInsert := repo.UpsertAuth(ctx, grant1, "create"); errInsert != nil {
		t.Fatal(errInsert)
	}

	rt, errRuntime := home.NewRuntime(&config.Config{})
	if errRuntime != nil {
		t.Fatal(errRuntime)
	}
	rt.SetClusterAdapter(adapter)
	if errReload := rt.ReloadAuths(ctx); errReload != nil {
		t.Fatal(errReload)
	}
	rt.WaitAntigravityProbes()

	minimal1 := adapter.ListMinimalAuths()
	if len(minimal1) != 1 || !minimal1[0].RuntimeProjection || minimal1[0].Metadata["access_token"] != nil || minimal1[0].Metadata["refresh_token"] != nil {
		t.Fatalf("expected real tokenless cluster RuntimeProjection, got %#v", minimal1)
	}
	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) == 0 {
		t.Fatal("expected Grant 1 models to be registered before grant swap")
	}

	// Swap grant in DB on the same auth ID & CredentialIdentityVersion while preserving persisted hints, and fail upstream probes.
	full1, errFull1 := adapter.GetFullAuth(ctx, id)
	if errFull1 != nil || full1 == nil {
		t.Fatalf("GetFullAuth(grant1) failed: %v", errFull1)
	}
	grant2 := full1.Clone()
	grant2.Metadata["access_token"] = "access-grant-2"
	grant2.Metadata["refresh_token"] = "refresh-grant-2"
	if _, errSave := adapter.Save(ctx, grant2); errSave != nil {
		t.Fatalf("Save(grant2) failed: %v", errSave)
	}
	if errIndex := adapter.RefreshAuthIndex(ctx, id); errIndex != nil {
		t.Fatalf("RefreshAuthIndex(grant2) failed: %v", errIndex)
	}

	minimal2 := adapter.ListMinimalAuths()
	if len(minimal2) != 1 || !minimal2[0].RuntimeProjection || minimal2[0].Metadata["access_token"] != nil || minimal2[0].Metadata["refresh_token"] != nil {
		t.Fatalf("expected real tokenless cluster RuntimeProjection after grant swap, got %#v", minimal2)
	}

	probePhase.Store(1)
	if errReload2 := rt.ReloadAuths(ctx); errReload2 != nil {
		t.Fatal(errReload2)
	}
	rt.WaitAntigravityProbes()

	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
		t.Fatalf("expected old Grant 1 models to be revoked on 1st ReloadAuths after grant swap + probe failure, got %d models", len(got))
	}

	// A second ReloadAuths while Grant 2 continues receiving 503 must NOT re-register static or old-grant models.
	if errReload3 := rt.ReloadAuths(ctx); errReload3 != nil {
		t.Fatal(errReload3)
	}
	rt.WaitAntigravityProbes()

	if got := registry.GetGlobalRegistry().GetModelsForClient(id); len(got) != 0 {
		t.Fatalf("expected static/old-grant models to remain revoked on 2nd ReloadAuths while Grant 2 still returns 503, got %d models", len(got))
	}

	// Once Grant 2 succeeds (200) after refreshing its access token on the same refresh grant, its new models are registered.
	grant2Recovered := grant2.Clone()
	grant2Recovered.Metadata["access_token"] = "access-grant-2-refreshed"
	if _, errSaveRecovered := adapter.Save(ctx, grant2Recovered); errSaveRecovered != nil {
		t.Fatalf("Save(grant2Recovered) failed: %v", errSaveRecovered)
	}
	if errIndexRecovered := adapter.RefreshAuthIndex(ctx, id); errIndexRecovered != nil {
		t.Fatalf("RefreshAuthIndex(grant2Recovered) failed: %v", errIndexRecovered)
	}
	probePhase.Store(2)
	if errReload4 := rt.ReloadAuths(ctx); errReload4 != nil {
		t.Fatal(errReload4)
	}
	rt.WaitAntigravityProbes()

	gotRecovered := registry.GetGlobalRegistry().GetModelsForClient(id)
	if len(gotRecovered) != 1 || gotRecovered[0].ID != "claude-sonnet-4-6" {
		t.Fatalf("expected Grant 2 models [claude-sonnet-4-6] after probe recovery, got %#v", gotRecovered)
	}
}

func TestAntigravityColdStartAndDisableReenablePreserveGrantMismatchOnProbeFailure(t *testing.T) {
	ctx := t.Context()
	repo := newCredentialFoundationTestRepository(t)
	adapter := NewRuntimeAdapter(repo, "127.0.0.1")

	var probePhase atomic.Int32 // 0 = grant1 200, 1 = 503, 2 = grant2 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch probePhase.Load() {
		case 0:
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH"}}}`)
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = fmt.Fprint(w, `{"models":{"claude-sonnet-4-6":{"model":"MODEL_CLAUDE"}}}`)
		}
	}))
	t.Cleanup(srv.Close)

	// Seed a real Grant 1 persisted capability hints payload via a warmup credential.
	const seedID = "8b2e2f7f-3a41-4c2b-9f1a-5d22e91f6c11"
	const coldID = "8b2e2f7f-3a41-4c2b-9f1a-5d22e91f6c12"
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(seedID)
		registry.GetGlobalRegistry().UnregisterClient(coldID)
	})

	seedAuth := &coreauth.Auth{
		ID:         seedID,
		Index:      seedID,
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata: map[string]any{
			"access_token":  "access-cold-seed-1",
			"refresh_token": "refresh-cold-seed-1",
			"project_id":    "proj-cluster-cold",
		},
	}
	if _, errInsert := repo.UpsertAuth(ctx, seedAuth, "create"); errInsert != nil {
		t.Fatal(errInsert)
	}
	rtSeed, errSeedRT := home.NewRuntime(&config.Config{})
	if errSeedRT != nil {
		t.Fatal(errSeedRT)
	}
	rtSeed.SetClusterAdapter(adapter)
	if errReload := rtSeed.ReloadAuths(ctx); errReload != nil {
		t.Fatal(errReload)
	}
	rtSeed.WaitAntigravityProbes()

	fullSeed, errFullSeed := adapter.GetFullAuth(ctx, seedID)
	if errFullSeed != nil || fullSeed == nil || fullSeed.Metadata["antigravity_capability_hints"] == nil {
		t.Fatalf("expected persisted Grant 1 hints in DB, got full=%#v err=%v", fullSeed, errFullSeed)
	}
	persistedGrant1Hints := fullSeed.Metadata["antigravity_capability_hints"]
	if errDeleteSeed := adapter.Delete(ctx, seedID); errDeleteSeed != nil {
		t.Fatal(errDeleteSeed)
	}

	// Insert a brand-new auth ID (never seen in any in-memory cache -> true cold start)
	// whose DB record has Grant 2 credentials alongside stale Grant 1 persisted hints.
	coldGrant2 := &coreauth.Auth{
		ID:         coldID,
		Index:      coldID,
		Provider:   "antigravity",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata: map[string]any{
			"access_token":                 "access-cold-grant-2",
			"refresh_token":                "refresh-cold-grant-2",
			"project_id":                   "proj-cluster-cold",
			"antigravity_capability_hints": persistedGrant1Hints,
		},
	}
	if _, errInsertCold := repo.UpsertAuth(ctx, coldGrant2, "create"); errInsertCold != nil {
		t.Fatal(errInsertCold)
	}

	// Fresh node + adapter loading from DB while Grant 2 returns 503.
	coldAdapter := NewRuntimeAdapter(repo, "127.0.0.2")
	rtCold, errColdRT := home.NewRuntime(&config.Config{})
	if errColdRT != nil {
		t.Fatal(errColdRT)
	}
	rtCold.SetClusterAdapter(coldAdapter)

	probePhase.Store(1)
	if errReloadCold := rtCold.ReloadAuths(ctx); errReloadCold != nil {
		t.Fatal(errReloadCold)
	}
	rtCold.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(coldID); len(got) != 0 {
		t.Fatalf("cold node under 503 registered %d models (static or stale grant 1); want 0", len(got))
	}

	// Disable -> re-enable in DB while Grant 2 continues returning 503: must keep registry empty.
	disabledAuth := coldGrant2.Clone()
	disabledAuth.Disabled = true
	disabledAuth.Status = coreauth.StatusDisabled
	if _, errDisable := coldAdapter.Save(ctx, disabledAuth); errDisable != nil {
		t.Fatalf("Save(disabled) failed: %v", errDisable)
	}
	if errIndexDisable := coldAdapter.RefreshAuthIndex(ctx, coldID); errIndexDisable != nil {
		t.Fatalf("RefreshAuthIndex(disabled) failed: %v", errIndexDisable)
	}
	if errReloadDisable := rtCold.ReloadAuths(ctx); errReloadDisable != nil {
		t.Fatal(errReloadDisable)
	}
	rtCold.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(coldID); len(got) != 0 {
		t.Fatalf("disabled auth expected 0 models, got %d", len(got))
	}

	reenabledAuth := coldGrant2.Clone()
	reenabledAuth.Disabled = false
	reenabledAuth.Status = coreauth.StatusActive
	if _, errReenable := coldAdapter.Save(ctx, reenabledAuth); errReenable != nil {
		t.Fatalf("Save(reenabled) failed: %v", errReenable)
	}
	if errIndexReenable := coldAdapter.RefreshAuthIndex(ctx, coldID); errIndexReenable != nil {
		t.Fatalf("RefreshAuthIndex(reenabled) failed: %v", errIndexReenable)
	}
	if errReloadReenable := rtCold.ReloadAuths(ctx); errReloadReenable != nil {
		t.Fatal(errReloadReenable)
	}
	rtCold.WaitAntigravityProbes()
	if got := registry.GetGlobalRegistry().GetModelsForClient(coldID); len(got) != 0 {
		t.Fatalf("re-enabled auth under 503 registered %d models; want 0", len(got))
	}

	// Once Grant 2 succeeds (200) after token refresh on the same grant, its models are registered.
	recoveredAuth := reenabledAuth.Clone()
	recoveredAuth.Metadata["access_token"] = "access-cold-grant-2-refreshed"
	if _, errSaveRecovered := coldAdapter.Save(ctx, recoveredAuth); errSaveRecovered != nil {
		t.Fatalf("Save(recovered) failed: %v", errSaveRecovered)
	}
	if errIndexRecovered := coldAdapter.RefreshAuthIndex(ctx, coldID); errIndexRecovered != nil {
		t.Fatalf("RefreshAuthIndex(recovered) failed: %v", errIndexRecovered)
	}
	probePhase.Store(2)
	if errReloadRecovered := rtCold.ReloadAuths(ctx); errReloadRecovered != nil {
		t.Fatal(errReloadRecovered)
	}
	rtCold.WaitAntigravityProbes()

	gotRecovered := registry.GetGlobalRegistry().GetModelsForClient(coldID)
	if len(gotRecovered) != 1 || gotRecovered[0].ID != "claude-sonnet-4-6" {
		t.Fatalf("expected Grant 2 models [claude-sonnet-4-6] after recovery, got %#v", gotRecovered)
	}
}
