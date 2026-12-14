package dynamic

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	appconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/dispatch"
	"github.com/tidwall/gjson"
)

func TestRESPDispatchAntigravitySessionAliasesAcrossNodes(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "home.db")

	openNode := func(migrate bool, nodeIP string) (*home.Runtime, *cluster.Repository) {
		t.Helper()
		db, errOpen := cluster.OpenSQLite(ctx, dbPath)
		if errOpen != nil {
			t.Fatalf("OpenSQLite(%s) error = %v", nodeIP, errOpen)
		}
		sqlDB, errDB := db.DB()
		if errDB != nil {
			t.Fatalf("get sqlite db(%s): %v", nodeIP, errDB)
		}
		t.Cleanup(func() {
			if errClose := sqlDB.Close(); errClose != nil {
				t.Errorf("close sqlite db(%s): %v", nodeIP, errClose)
			}
		})
		if migrate {
			if errMigrate := cluster.AutoMigrate(db); errMigrate != nil {
				t.Fatalf("AutoMigrate() error = %v", errMigrate)
			}
		}
		repo := cluster.NewRepository(db)
		if migrate {
			allowUnpriced := true
			if _, errSettings := repo.UpdateBillingSettings(ctx, cluster.BillingSettingsPatch{AllowUnpricedModels: &allowUnpriced}); errSettings != nil {
				t.Fatalf("UpdateBillingSettings() error = %v", errSettings)
			}
			username := "ag-alias-user"
			creditsUnlimited := true
			user, errUser := repo.CreateUser(ctx, cluster.UserUpdate{Username: &username, CreditsUnlimited: &creditsUnlimited})
			if errUser != nil {
				t.Fatalf("CreateUser() error = %v", errUser)
			}
			apiKey := "dispatch-client-key"
			if _, errKey := repo.CreateAPIKeyForUser(ctx, user.ID, cluster.APIKeyUserUpdate{APIKey: &apiKey}); errKey != nil {
				t.Fatalf("CreateAPIKeyForUser() error = %v", errKey)
			}
		}

		subagentEnabled := true
		cfg := &appconfig.Config{
			AuthDir: t.TempDir(),
			Routing: appconfig.RoutingConfig{
				Strategy:        "fill-first",
				SessionAffinity: true,
			},
		}
		rt, errRT := home.NewRuntime(cfg)
		if errRT != nil {
			t.Fatalf("NewRuntime(%s) error = %v", nodeIP, errRT)
		}
		t.Cleanup(rt.Stop)
		adapter := cluster.NewRuntimeAdapter(repo, nodeIP)
		rt.SetClusterAdapter(adapter)
		rt.CoreManager().SetFullAuthResolver(nil)
		rt.CoreManager().SetSelector(coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
			Store:            adapter.SessionAffinityStore(),
			Fallback:         &coreauth.FillFirstSelector{},
			TTL:              time.Hour,
			SubagentAffinity: &subagentEnabled,
		}))
		return rt, repo
	}

	nodeA, repoA := openNode(true, "192.0.2.10")
	nodeB, _ := openNode(false, "192.0.2.11")

	const (
		credA  = "11111111-1111-4111-8111-000000000301"
		credB  = "11111111-1111-4111-8111-000000000302"
		model1 = "gemini-pro-orchestrator"
		model2 = "gemini-flash-worker-agy"
		model3 = "claude-sonnet-5-5-high"
	)
	models := []*registry.ModelInfo{
		{ID: model1, Object: "model"},
		{ID: model2, Object: "model"},
		{ID: model3, Object: "model"},
	}
	for _, id := range []string{credA, credB} {
		auth := &coreauth.Auth{
			ID:       id,
			Index:    id,
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "ag-token", "project_id": "ag-project"},
		}
		if _, errUpsert := repoA.UpsertAuth(ctx, auth, "upsert"); errUpsert != nil {
			t.Fatalf("UpsertAuth(%s) error = %v", id, errUpsert)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "antigravity", models)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		for _, node := range []*home.Runtime{nodeA, nodeB} {
			if _, errReg := node.CoreManager().Register(coreauth.WithSkipPersist(ctx), auth.Clone()); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
			node.CoreManager().RefreshSchedulerEntry(id)
		}
	}

	dispatchRESP := func(node *home.Runtime, req map[string]any) (string, string) {
		t.Helper()
		req["type"] = "auth"
		if req["headers"] == nil {
			req["headers"] = map[string]string{"x-api-key": "dispatch-client-key"}
		}
		raw, errMarshal := json.Marshal(req)
		if errMarshal != nil {
			t.Fatalf("marshal request: %v", errMarshal)
		}
		reply := handleAuth(context.Background(), dispatch.Env{Runtime: node}, []string{"RPOP", "auth", string(raw)})
		return gjson.GetBytes(reply.BulkString, "auth.id").String(), gjson.GetBytes(reply.BulkString, "error.message").String()
	}

	// 1. Parent request with S != C dispatched via RESP to nodeA (OriginalRequest is nil).
	// Pin to credB (non-first candidate under fill-first so a cold miss on nodeB would pick credA).
	parentAuth, parentErr := dispatchRESP(nodeA, map[string]any{
		"model":           model1,
		"session_id":      "session:sess-S",
		"session_aliases": []string{"session:casc-C"},
		"pinned_auth_id":  credB,
	})
	if parentErr != "" || parentAuth != credB {
		t.Fatalf("nodeA parent dispatch = (%q, %q), want (%q, empty)", parentAuth, parentErr, credB)
	}

	// 2. Child subagent carrying parent_session_id = session:casc-C arrives on nodeB
	// on a different model and must inherit credB from shared DB v19 session_affinity.
	childAuth, childErr := dispatchRESP(nodeB, map[string]any{
		"model":             model2,
		"session_id":        "session:sess-child-1",
		"parent_session_id": "session:casc-C",
	})
	if childErr != "" || childAuth != credB {
		t.Fatalf("nodeB child dispatch (session:casc-C) = (%q, %q), want (%q, empty)", childAuth, childErr, credB)
	}

	// 3. Child carrying unprefixed parent_session_id = casc-C on nodeB also inherits credB.
	rawChildAuth, rawChildErr := dispatchRESP(nodeB, map[string]any{
		"model":             model3,
		"session_id":        "sess-child-2",
		"parent_session_id": "casc-C",
	})
	if rawChildErr != "" || rawChildAuth != credB {
		t.Fatalf("nodeB child dispatch (unprefixed casc-C) = (%q, %q), want (%q, empty)", rawChildAuth, rawChildErr, credB)
	}

	// 4. Unprefixed RESP parent (S != C) -> unprefixed child across nodes also works.
	rawParentAuth, rawParentErr := dispatchRESP(nodeA, map[string]any{
		"model":           model1,
		"session_id":      "raw-sess-S",
		"session_aliases": []string{"raw-casc-C"},
		"pinned_auth_id":  credB,
	})
	if rawParentErr != "" || rawParentAuth != credB {
		t.Fatalf("nodeA raw parent dispatch = (%q, %q), want (%q, empty)", rawParentAuth, rawParentErr, credB)
	}
	rawInheritAuth, rawInheritErr := dispatchRESP(nodeB, map[string]any{
		"model":             model2,
		"session_id":        "raw-sess-child",
		"parent_session_id": "raw-casc-C",
	})
	if rawInheritErr != "" || rawInheritAuth != credB {
		t.Fatalf("nodeB raw child dispatch = (%q, %q), want (%q, empty)", rawInheritAuth, rawInheritErr, credB)
	}

	// 5. Validation and backward compatibility for session_aliases.
	if badAuth, errMsg := dispatchRESP(nodeA, map[string]any{
		"model":           model1,
		"session_id":      "session:bad-aliases-type",
		"session_aliases": "not-an-array",
	}); badAuth != "" || errMsg == "" {
		t.Fatalf("non-array session_aliases dispatch = (%q, %q), want invalid JSON error", badAuth, errMsg)
	}
	if badAuth, errMsg := dispatchRESP(nodeA, map[string]any{
		"model":           model1,
		"session_id":      "session:bad-aliases-elem",
		"session_aliases": []any{"ok", 123},
	}); badAuth != "" || errMsg == "" {
		t.Fatalf("non-string session_aliases element dispatch = (%q, %q), want invalid JSON error", badAuth, errMsg)
	}
	if nullAuth, nullErr := dispatchRESP(nodeA, map[string]any{
		"model":           model1,
		"session_id":      "session:null-aliases",
		"session_aliases": nil,
	}); nullErr != "" || nullAuth == "" {
		t.Fatalf("null session_aliases dispatch = (%q, %q), want success", nullAuth, nullErr)
	}
}
