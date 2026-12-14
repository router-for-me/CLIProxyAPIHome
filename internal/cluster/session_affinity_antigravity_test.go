package cluster

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func TestSessionAffinityDatabaseAntigravityCrossModelAcrossNodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "home.db")
	nodeA := openRefreshTestRepositoryAt(t, path, true)
	nodeB := openRefreshTestRepositoryAt(t, path, false)

	enabled := true
	selectorA := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Store:            nodeA,
		Fallback:         &coreauth.FillFirstSelector{},
		TTL:              time.Hour,
		SubagentAffinity: &enabled,
	})
	selectorB := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Store:            nodeB,
		Fallback:         &coreauth.FillFirstSelector{},
		TTL:              time.Hour,
		SubagentAffinity: &enabled,
	})

	authA := &coreauth.Auth{ID: "ag-a", Provider: "antigravity", Status: coreauth.StatusActive}
	authB := &coreauth.Auth{ID: "ag-b", Provider: "antigravity", Status: coreauth.StatusActive}

	rootOpts := coreauth.Options{Headers: http.Header{"X-Session-ID": {"session:c-root"}}}
	// Node A binds the root session on gemini-4-carbon-high to ag-b.
	picked1, err1 := selectorA.Pick(t.Context(), "antigravity", "gemini-4-carbon-high", rootOpts, []*coreauth.Auth{authB})
	if err1 != nil || picked1 == nil || picked1.ID != authB.ID {
		t.Fatalf("node A turn 1 pick = (%v, %v), want %q", picked1, err1, authB.ID)
	}

	// Node B handles turn 2 on gemini-4-hydrogen-high; must inherit ag-b via DB v19 LoadLatestSessionBinding.
	picked2, err2 := selectorB.Pick(t.Context(), "antigravity", "gemini-4-hydrogen-high", rootOpts, []*coreauth.Auth{authA, authB})
	if err2 != nil || picked2 == nil || picked2.ID != authB.ID {
		t.Fatalf("node B turn 2 pick = (%v, %v), want %q", picked2, err2, authB.ID)
	}

	// Node B handles a custom_agent subagent switching to claude-sonnet-5-5-high.
	subOpts := coreauth.Options{Headers: http.Header{
		"X-Session-ID":        {"session:c-child"},
		"X-Parent-Session-ID": {"session:c-root"},
	}}
	pickedSub, errSub := selectorB.Pick(t.Context(), "antigravity", "claude-sonnet-5-5-high", subOpts, []*coreauth.Auth{authA, authB})
	if errSub != nil || pickedSub == nil || pickedSub.ID != authB.ID {
		t.Fatalf("node B subagent pick = (%v, %v), want %q", pickedSub, errSub, authB.ID)
	}
}

func TestSessionAffinityDatabaseAntigravityParentSessionAndCascadeIDAcrossNodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "home.db")
	nodeA := openRefreshTestRepositoryAt(t, path, true)
	nodeB := openRefreshTestRepositoryAt(t, path, false)

	enabled := true
	selectorA := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Store:            nodeA,
		Fallback:         &coreauth.FillFirstSelector{},
		TTL:              time.Hour,
		SubagentAffinity: &enabled,
	})
	selectorB := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Store:            nodeB,
		Fallback:         &coreauth.FillFirstSelector{},
		TTL:              time.Hour,
		SubagentAffinity: &enabled,
	})

	authA := &coreauth.Auth{ID: "ag-a", Provider: "antigravity", Status: coreauth.StatusActive}
	authB := &coreauth.Auth{ID: "ag-b", Provider: "antigravity", Status: coreauth.StatusActive}

	// Parent on Node A carries both sessionId=S and labels.cascade_id=C (S != C)
	// and binds to non-first candidate ag-b.
	parentOpts := coreauth.Options{
		OriginalRequest: []byte(`{"requestType":"agent","request":{"sessionId":"session-S","labels":{"cascade_id":"cascade-C","root_cascade_id":"cascade-C"},"contents":[{"role":"user","parts":[{"text":"plan"}]}]}}`),
	}
	pickedParent, errParent := selectorA.Pick(t.Context(), "antigravity", "gemini-pro-orchestrator", parentOpts, []*coreauth.Auth{authB})
	if errParent != nil || pickedParent == nil || pickedParent.ID != authB.ID {
		t.Fatalf("node A parent pick = (%v, %v), want %q", pickedParent, errParent, authB.ID)
	}

	// Child subagent on Node B carries labels.parent_cascade_id=C on another model
	// and must resolve parent account ag-b from the shared DB v19 session_affinity store.
	childOpts := coreauth.Options{
		OriginalRequest: []byte(`{"requestType":"custom_agent","request":{"sessionId":"session-child","labels":{"cascade_id":"cascade-child","parent_cascade_id":"cascade-C","root_cascade_id":"cascade-C"},"contents":[{"role":"user","parts":[{"text":"work"}]}]}}`),
	}
	pickedChild, errChild := selectorB.Pick(t.Context(), "antigravity", "gemini-flash-worker-agy", childOpts, []*coreauth.Auth{authA, authB})
	if errChild != nil || pickedChild == nil || pickedChild.ID != authB.ID {
		t.Fatalf("node B subagent pick = (%v, %v), want %q", pickedChild, errChild, authB.ID)
	}

	// Also verify header-forwarded parent_cascade_id on Node B resolves ag-b.
	headerChildOpts := coreauth.Options{
		Headers: http.Header{
			"X-Session-ID":        {"session-child-2"},
			"X-Parent-Session-ID": {"cascade-C"},
		},
	}
	pickedHeaderChild, errHeaderChild := selectorB.Pick(t.Context(), "antigravity", "claude-sonnet-5-5-high", headerChildOpts, []*coreauth.Auth{authA, authB})
	if errHeaderChild != nil || pickedHeaderChild == nil || pickedHeaderChild.ID != authB.ID {
		t.Fatalf("node B header subagent pick = (%v, %v), want %q", pickedHeaderChild, errHeaderChild, authB.ID)
	}

	// When the parent rebinds on Node A (e.g., quota failover to ag-a), the cascade alias
	// updates in DB v19 so a new subagent on Node B inherits the updated account ag-a.
	blockedB := &coreauth.Auth{
		ID:       "ag-b",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		ModelStates: map[string]*coreauth.ModelState{
			"gemini-pro-orchestrator": {
				Unavailable:    true,
				NextRetryAfter: time.Now().Add(time.Hour),
				Quota:          coreauth.QuotaState{Exceeded: true, NextRecoverAt: time.Now().Add(time.Hour)},
				LastError:      &coreauth.Error{HTTPStatus: http.StatusTooManyRequests},
			},
		},
	}
	reboundParent, errRebind := selectorA.Pick(t.Context(), "antigravity", "gemini-pro-orchestrator", parentOpts, []*coreauth.Auth{blockedB, authA})
	if errRebind != nil || reboundParent == nil || reboundParent.ID != authA.ID {
		t.Fatalf("node A parent rebind = (%v, %v), want %q", reboundParent, errRebind, authA.ID)
	}
	nextChildOpts := coreauth.Options{
		OriginalRequest: []byte(`{"requestType":"custom_agent","request":{"sessionId":"session-child-3","labels":{"cascade_id":"cascade-child-3","parent_cascade_id":"cascade-C"},"contents":[{"role":"user","parts":[{"text":"work2"}]}]}}`),
	}
	pickedNextChild, errNextChild := selectorB.Pick(t.Context(), "antigravity", "gemini-flash-worker-agy", nextChildOpts, []*coreauth.Auth{authB, authA})
	if errNextChild != nil || pickedNextChild == nil || pickedNextChild.ID != authA.ID {
		t.Fatalf("node B post-rebind subagent pick = (%v, %v), want %q", pickedNextChild, errNextChild, authA.ID)
	}
}

func TestSessionAffinityDatabaseAntigravityConcurrentColdStartDifferentModelsConverge(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	path := filepath.Join(t.TempDir(), "home.db")
	repoA := openRefreshTestRepositoryAt(t, path, true)
	repoB := openRefreshTestRepositoryAt(t, path, false)

	const (
		credA  = "11111111-1111-4111-8111-000000000101"
		credB  = "11111111-1111-4111-8111-000000000102"
		model1 = "gemini-pro-orchestrator"
		model2 = "gemini-flash-worker-agy"
	)
	modelInfos := []*registry.ModelInfo{
		{ID: model1, Object: "model"},
		{ID: model2, Object: "model"},
	}
	for _, id := range []string{credA, credB} {
		auth := &coreauth.Auth{
			ID:       id,
			Index:    id,
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "ag-test-token", "project_id": "ag-test-project"},
		}
		if _, errUpsert := repoA.UpsertAuth(ctx, auth, "upsert"); errUpsert != nil {
			t.Fatal(errUpsert)
		}
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	seedConcurrencyAdmissionLifetime(t, repoA, "fp-ag-race", "home-ag-race")
	lifetime := concurrencyAdmissionLifetime(t, repoA, "fp-ag-race", "home-ag-race")

	newNode := func(repo *Repository, name string) *home.Runtime {
		t.Helper()
		cfg := &config.Config{Routing: config.RoutingConfig{
			Strategy:        "round-robin",
			SessionAffinity: true,
		}}
		rt, errRT := home.NewRuntime(cfg)
		if errRT != nil {
			t.Fatal(errRT)
		}
		t.Cleanup(rt.Stop)
		rt.SetClusterAdapter(NewRuntimeAdapter(repo, name))
		if errReload := rt.ReloadAuths(ctx); errReload != nil {
			t.Fatal(errReload)
		}
		for _, id := range []string{credA, credB} {
			registry.GetGlobalRegistry().RegisterClient(id, "antigravity", modelInfos)
			rt.CoreManager().RefreshSchedulerEntry(id)
		}
		return rt
	}
	nodeA := newNode(repoA, "home-a")
	nodeB := newNode(repoB, "home-b")

	// Advance nodeB's round-robin cursor for model2 so its first cold pick chooses credB
	// while nodeA's first cold pick for model1 chooses credA.
	if warm, errWarm := nodeB.DispatchForAPIKey(ctx, model2, http.Header{"X-Session-ID": {"warmup-other"}}, ""); errWarm != nil || warm == nil || warm.AuthID != credA {
		t.Fatalf("warmup dispatch = (%+v, %v), want %q", warm, errWarm, credA)
	}

	var (
		arrived       atomic.Int32
		conflictCount atomic.Int32
		firstPickedMu sync.Mutex
		firstPicked   = make(map[string]string, 2)
		barrier       = make(chan struct{})
	)
	wrapAdmitter := func(repo *Repository, tag string) home.ConcurrencyAdmitter {
		return home.ConcurrencyAdmitterFunc(func(admitCtx context.Context, req home.ConcurrencyAdmissionRequest) (home.ConcurrencyAdmissionResult, error) {
			firstPickedMu.Lock()
			_, seen := firstPicked[tag]
			if !seen {
				firstPicked[tag] = req.CredentialID
			}
			firstPickedMu.Unlock()
			if !seen {
				if arrived.Add(1) == 2 {
					close(barrier)
				}
				select {
				case <-barrier:
				case <-admitCtx.Done():
					return home.ConcurrencyAdmissionResult{}, admitCtx.Err()
				}
			}
			res, errAdmit := repo.AdmitCredentialConcurrency(admitCtx, ConcurrencyAdmissionRequest{
				CredentialID:    req.CredentialID,
				Model:           req.Model,
				Lifetime:        lifetime,
				ProtocolVersion: 1,
				SessionAffinity: req.SessionAffinity,
			})
			if errors.Is(errAdmit, coreauth.ErrSessionAffinityConflict) {
				conflictCount.Add(1)
			}
			return home.ConcurrencyAdmissionResult{
				CredentialID: res.CredentialID,
				Model:        res.Model,
				Accounted:    res.Accounted,
			}, errAdmit
		})
	}
	nodeA.SetConcurrencyAdmitter(wrapAdmitter(repoA, "nodeA"))
	nodeB.SetConcurrencyAdmitter(wrapAdmitter(repoB, "nodeB"))

	headers := http.Header{"X-Session-ID": {"agy:concurrent-cold-session"}}
	var (
		res1, res2 *home.DispatchResult
		err1, err2 error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		res1, err1 = nodeA.DispatchForAPIKey(ctx, model1, headers, "")
	}()
	go func() {
		defer wg.Done()
		res2, err2 = nodeB.DispatchForAPIKey(ctx, model2, headers, "")
	}()
	wg.Wait()

	if err1 != nil || err2 != nil || res1 == nil || res2 == nil {
		t.Fatalf("concurrent dispatches failed: res1=%+v err1=%v res2=%+v err2=%v", res1, err1, res2, err2)
	}
	if firstPicked["nodeA"] == "" || firstPicked["nodeB"] == "" || firstPicked["nodeA"] == firstPicked["nodeB"] {
		t.Fatalf("test setup did not force distinct cold-start picks before barrier: %+v", firstPicked)
	}
	if conflictCount.Load() == 0 {
		t.Fatal("expected at least one ErrSessionAffinityConflict during concurrent cold-start race")
	}
	if res1.AuthID != res2.AuthID {
		t.Fatalf("concurrent cold-start dispatches split across accounts: model1=%q model2=%q", res1.AuthID, res2.AuthID)
	}

	// Verify both model rows for this session in DB v19 session_affinity converge
	// to the exact same winning account (grouped by session_key; warmup used a
	// separate session_key with 1 binding row).
	var records []SessionAffinityRecord
	if errFind := repoA.db.Where("credential_id <> '' AND provider = ?", "antigravity").Find(&records).Error; errFind != nil {
		t.Fatal(errFind)
	}
	bySession := make(map[string][]SessionAffinityRecord)
	for _, rec := range records {
		bySession[rec.SessionKey] = append(bySession[rec.SessionKey], rec)
	}
	foundConvergedSession := false
	for _, group := range bySession {
		if len(group) == 2 {
			foundConvergedSession = true
			for _, rec := range group {
				if rec.CredentialID != res1.AuthID {
					t.Fatalf("DB binding row diverged: got %q, want %q (group=%+v)", rec.CredentialID, res1.AuthID, group)
				}
			}
		}
	}
	if !foundConvergedSession {
		t.Fatalf("expected 2 converged model binding rows sharing one session_key, got records=%+v", records)
	}
}

func TestSessionAffinityDatabaseAntigravityAliasConflictConverges(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	path := filepath.Join(t.TempDir(), "home.db")
	repoA := openRefreshTestRepositoryAt(t, path, true)
	repoB := openRefreshTestRepositoryAt(t, path, false)

	const (
		credA  = "11111111-1111-4111-8111-000000000201"
		credB  = "11111111-1111-4111-8111-000000000202"
		model1 = "gemini-pro-orchestrator"
		model2 = "gemini-flash-worker-agy"
	)
	modelInfos := []*registry.ModelInfo{
		{ID: model1, Object: "model"},
		{ID: model2, Object: "model"},
	}
	for _, id := range []string{credA, credB} {
		auth := &coreauth.Auth{
			ID:       id,
			Index:    id,
			Provider: "antigravity",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "ag-test-token", "project_id": "ag-test-project"},
		}
		if _, errUpsert := repoA.UpsertAuth(ctx, auth, "upsert"); errUpsert != nil {
			t.Fatal(errUpsert)
		}
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	seedConcurrencyAdmissionLifetime(t, repoA, "fp-ag-alias-race", "home-ag-alias-race")
	lifetime := concurrencyAdmissionLifetime(t, repoA, "fp-ag-alias-race", "home-ag-alias-race")

	newNode := func(repo *Repository, name string) *home.Runtime {
		t.Helper()
		cfg := &config.Config{Routing: config.RoutingConfig{
			Strategy:        "round-robin",
			SessionAffinity: true,
		}}
		rt, errRT := home.NewRuntime(cfg)
		if errRT != nil {
			t.Fatal(errRT)
		}
		t.Cleanup(rt.Stop)
		rt.SetClusterAdapter(NewRuntimeAdapter(repo, name))
		if errReload := rt.ReloadAuths(ctx); errReload != nil {
			t.Fatal(errReload)
		}
		for _, id := range []string{credA, credB} {
			registry.GetGlobalRegistry().RegisterClient(id, "antigravity", modelInfos)
			rt.CoreManager().RefreshSchedulerEntry(id)
		}
		return rt
	}
	nodeA := newNode(repoA, "home-alias-a")
	nodeB := newNode(repoB, "home-alias-b")

	// Advance nodeB's cursor for model2 so its cold pick pre-selects credB while nodeA selects credA.
	if warm, errWarm := nodeB.DispatchForAPIKey(ctx, model2, http.Header{"X-Session-ID": {"warmup-alias-other"}}, ""); errWarm != nil || warm == nil || warm.AuthID != credA {
		t.Fatalf("warmup dispatch = (%+v, %v), want %q", warm, errWarm, credA)
	}

	model2Preselected := make(chan struct{})
	model1Committed := make(chan struct{})
	var (
		model2Attempts atomic.Int32
		conflictCount  atomic.Int32
	)
	nodeA.SetConcurrencyAdmitter(home.ConcurrencyAdmitterFunc(func(admitCtx context.Context, req home.ConcurrencyAdmissionRequest) (home.ConcurrencyAdmissionResult, error) {
		res, errAdmit := repoA.AdmitCredentialConcurrency(admitCtx, ConcurrencyAdmissionRequest{
			CredentialID:    req.CredentialID,
			Model:           req.Model,
			Lifetime:        lifetime,
			ProtocolVersion: 1,
			SessionAffinity: req.SessionAffinity,
		})
		return home.ConcurrencyAdmissionResult{CredentialID: res.CredentialID, Model: res.Model, Accounted: res.Accounted}, errAdmit
	}))
	nodeB.SetConcurrencyAdmitter(home.ConcurrencyAdmitterFunc(func(admitCtx context.Context, req home.ConcurrencyAdmissionRequest) (home.ConcurrencyAdmissionResult, error) {
		if model2Attempts.Add(1) == 1 {
			if req.CredentialID != credB {
				t.Errorf("expected nodeB initial cold pick %q, got %q", credB, req.CredentialID)
			}
			close(model2Preselected)
			select {
			case <-model1Committed:
			case <-admitCtx.Done():
				return home.ConcurrencyAdmissionResult{}, admitCtx.Err()
			}
		}
		res, errAdmit := repoB.AdmitCredentialConcurrency(admitCtx, ConcurrencyAdmissionRequest{
			CredentialID:    req.CredentialID,
			Model:           req.Model,
			Lifetime:        lifetime,
			ProtocolVersion: 1,
			SessionAffinity: req.SessionAffinity,
		})
		if errors.Is(errAdmit, coreauth.ErrSessionAffinityConflict) {
			conflictCount.Add(1)
		}
		return home.ConcurrencyAdmissionResult{CredentialID: res.CredentialID, Model: res.Model, Accounted: res.Accounted}, errAdmit
	}))

	var (
		res1, res2 *home.DispatchResult
		err1, err2 error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		res2, err2 = nodeB.DispatchForAPIKeyWithConcurrency(ctx, model2, http.Header{"X-Session-ID": {"session:sess-S"}}, "", "", nil, "", home.DispatchConcurrencyContext{
			ProtocolVersion: 1,
			SessionAliases:  []string{"session:casc-C"},
		})
	}()
	go func() {
		defer wg.Done()
		<-model2Preselected
		res1, err1 = nodeA.DispatchForAPIKeyWithConcurrency(ctx, model1, http.Header{"X-Session-ID": {"session:casc-C"}}, "", "", nil, "", home.DispatchConcurrencyContext{
			ProtocolVersion: 1,
		})
		close(model1Committed)
	}()
	wg.Wait()

	if err1 != nil || err2 != nil || res1 == nil || res2 == nil {
		t.Fatalf("alias race dispatches failed: res1=(%+v, %v) res2=(%+v, %v)", res1, err1, res2, err2)
	}
	if conflictCount.Load() == 0 {
		t.Fatal("expected ErrSessionAffinityConflict on alias C commit check")
	}
	if res1.AuthID != credA || res2.AuthID != credA {
		t.Fatalf("alias race diverged: model1=%q model2=%q, want both %q", res1.AuthID, res2.AuthID, credA)
	}
}

func TestSessionAffinityDatabaseAntigravityMixedPoolConcurrentColdStartNeverRebind(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	path := filepath.Join(t.TempDir(), "home.db")
	repoA := openRefreshTestRepositoryAt(t, path, true)
	repoB := openRefreshTestRepositoryAt(t, path, false)

	const (
		credAgA     = "11111111-1111-4111-8111-000000000211"
		credClaudeB = "11111111-1111-4111-8111-000000000212"
		model1      = "gemini-pro-orchestrator"
		model2      = "claude-sonnet-5-5-high"
	)
	for _, spec := range []struct {
		id       string
		provider string
	}{
		{id: credAgA, provider: "antigravity"},
		{id: credClaudeB, provider: "claude"},
	} {
		auth := &coreauth.Auth{
			ID:       spec.id,
			Index:    spec.id,
			Provider: spec.provider,
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "test-token", "project_id": "test-project"},
		}
		if _, errUpsert := repoA.UpsertAuth(ctx, auth, "upsert"); errUpsert != nil {
			t.Fatal(errUpsert)
		}
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(spec.id) })
	}

	seedConcurrencyAdmissionLifetime(t, repoA, "fp-ag-mixed-race", "home-ag-mixed-race")
	lifetime := concurrencyAdmissionLifetime(t, repoA, "fp-ag-mixed-race", "home-ag-mixed-race")

	newNode := func(repo *Repository, name string) *home.Runtime {
		t.Helper()
		cfg := &config.Config{Routing: config.RoutingConfig{
			Strategy:                "round-robin",
			SessionAffinity:         true,
			SessionAffinityRebindOn: "never",
		}}
		rt, errRT := home.NewRuntime(cfg)
		if errRT != nil {
			t.Fatal(errRT)
		}
		t.Cleanup(rt.Stop)
		rt.SetClusterAdapter(NewRuntimeAdapter(repo, name))
		if errReload := rt.ReloadAuths(ctx); errReload != nil {
			t.Fatal(errReload)
		}
		registry.GetGlobalRegistry().RegisterClient(credAgA, "antigravity", []*registry.ModelInfo{
			{ID: model1, Object: "model"},
			{ID: model2, Object: "model"},
		})
		registry.GetGlobalRegistry().RegisterClient(credClaudeB, "claude", []*registry.ModelInfo{
			{ID: model2, Object: "model"},
		})
		rt.CoreManager().RefreshSchedulerEntry(credAgA)
		rt.CoreManager().RefreshSchedulerEntry(credClaudeB)
		return rt
	}
	nodeA := newNode(repoA, "home-mixed-a")
	nodeB := newNode(repoB, "home-mixed-b")

	// Advance nodeB's round-robin cursor on model2 until the next cold pick chooses credClaudeB.
	for attempt := 0; attempt < 4; attempt++ {
		warm, errWarm := nodeB.DispatchForAPIKey(ctx, model2, http.Header{"X-Session-ID": {"warmup-mixed-" + string(rune('a'+attempt))}}, "")
		if errWarm != nil || warm == nil {
			t.Fatalf("warmup dispatch = (%+v, %v)", warm, errWarm)
		}
		if warm.AuthID == credAgA {
			break
		}
	}

	model2Preselected := make(chan struct{})
	model1Committed := make(chan struct{})
	var (
		model2Attempts atomic.Int32
		conflictCount  atomic.Int32
	)
	nodeA.SetConcurrencyAdmitter(home.ConcurrencyAdmitterFunc(func(admitCtx context.Context, req home.ConcurrencyAdmissionRequest) (home.ConcurrencyAdmissionResult, error) {
		res, errAdmit := repoA.AdmitCredentialConcurrency(admitCtx, ConcurrencyAdmissionRequest{
			CredentialID:    req.CredentialID,
			Model:           req.Model,
			Lifetime:        lifetime,
			ProtocolVersion: 1,
			SessionAffinity: req.SessionAffinity,
		})
		return home.ConcurrencyAdmissionResult{CredentialID: res.CredentialID, Model: res.Model, Accounted: res.Accounted}, errAdmit
	}))
	nodeB.SetConcurrencyAdmitter(home.ConcurrencyAdmitterFunc(func(admitCtx context.Context, req home.ConcurrencyAdmissionRequest) (home.ConcurrencyAdmissionResult, error) {
		if model2Attempts.Add(1) == 1 {
			if req.CredentialID != credClaudeB {
				t.Errorf("expected nodeB cold pre-selection %q, got %q", credClaudeB, req.CredentialID)
			}
			close(model2Preselected)
			select {
			case <-model1Committed:
			case <-admitCtx.Done():
				return home.ConcurrencyAdmissionResult{}, admitCtx.Err()
			}
		}
		res, errAdmit := repoB.AdmitCredentialConcurrency(admitCtx, ConcurrencyAdmissionRequest{
			CredentialID:    req.CredentialID,
			Model:           req.Model,
			Lifetime:        lifetime,
			ProtocolVersion: 1,
			SessionAffinity: req.SessionAffinity,
		})
		if errors.Is(errAdmit, coreauth.ErrSessionAffinityConflict) {
			conflictCount.Add(1)
		}
		return home.ConcurrencyAdmissionResult{CredentialID: res.CredentialID, Model: res.Model, Accounted: res.Accounted}, errAdmit
	}))

	headers := http.Header{"X-Session-ID": {"agy:mixed-db-never"}}
	var (
		res1, res2 *home.DispatchResult
		err1, err2 error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		res2, err2 = nodeB.DispatchForAPIKey(ctx, model2, headers, "")
	}()
	go func() {
		defer wg.Done()
		<-model2Preselected
		res1, err1 = nodeA.DispatchForAPIKey(ctx, model1, headers, "")
		close(model1Committed)
	}()
	wg.Wait()

	if err1 != nil || err2 != nil || res1 == nil || res2 == nil {
		t.Fatalf("mixed pool dispatches failed: res1=(%+v, %v) res2=(%+v, %v)", res1, err1, res2, err2)
	}
	if conflictCount.Load() == 0 {
		t.Fatal("expected ErrSessionAffinityConflict when Claude B raced Antigravity A commit")
	}
	if res1.AuthID != credAgA || res2.AuthID != credAgA {
		t.Fatalf("mixed pool cold start diverged under rebindOn=never: model1=%q model2=%q, want both %q", res1.AuthID, res2.AuthID, credAgA)
	}
}
