package management

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

const patchContractID = "a711a140-14d8-4d64-b696-52984da53803"

type patchContractFixture struct {
	h             *Handler
	engine        *gin.Engine
	common, extra string
}

func newPatchContractFixture(t *testing.T) *patchContractFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.Routing.Strategy = "weighted-round-robin"
	rt, errRuntime := home.NewRuntime(cfg)
	if errRuntime != nil {
		t.Fatal(errRuntime)
	}
	h, engine, closeDB := newAPIKeyManagementTestServerWithRuntime(t, rt)
	t.Cleanup(closeDB)
	t.Cleanup(rt.Stop)
	rt.SetClusterAdapter(cluster.NewRuntimeAdapter(h.repo, "patch-contract"))
	engine.POST("/v8/management/credentials", h.UploadAuthFile)
	engine.PATCH("/v8/management/credentials/fields", h.PatchAuthFileFields)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(patchContractID) })
	f := &patchContractFixture{h: h, engine: engine}
	free := map[string]bool{}
	for _, m := range registry.GetCodexFreeModels() {
		free[m.ID] = true
	}
	for _, m := range registry.GetCodexProModels() {
		if !free[m.ID] && f.extra == "" {
			f.extra = m.ID
		}
		if free[m.ID] && f.common == "" {
			f.common = m.ID
		}
	}
	if f.common == "" || f.extra == "" {
		t.Fatal("need one shared model and one model in Pro only")
	}
	return f
}

func (f *patchContractFixture) upload(t *testing.T, plan string, weight string) int {
	t.Helper()
	body := fmt.Sprintf(`{"type":"codex","uuid":"%s","access_token":"fixture","plan_type":"%s","weight":%s}`, patchContractID, plan, weight)
	return performRawAPIKeyManagementRequest(t, f.engine, http.MethodPost, "/v8/management/credentials", body, nil).Code
}

func (f *patchContractFixture) patch(t *testing.T, field string) int {
	t.Helper()
	return performRawAPIKeyManagementRequest(t, f.engine, http.MethodPatch, "/v8/management/credentials/fields", `{"id":"`+patchContractID+`",`+field+`}`, nil).Code
}

type patchContractState struct {
	metadataPlan, selectedPlan string
	weight                     int64
	common, extra              bool
	models                     int
}

func (f *patchContractFixture) observe(t *testing.T) patchContractState {
	t.Helper()
	rt := f.h.runtime
	if err := rt.ReloadAuths(t.Context()); err != nil {
		t.Fatal(err)
	}
	stored, _, errRead := f.h.repo.GetAuth(t.Context(), patchContractID)
	if errRead != nil || stored == nil {
		t.Fatalf("cannot read stored credential, error=%v", errRead)
	}
	a, ok := rt.CoreManager().GetByID(patchContractID)
	if !ok {
		t.Fatal("missing scheduled credential")
	}
	w := sdk.CandidateWeight(&sdk.Auth{Attributes: a.Attributes, Metadata: a.Metadata})
	common, errCommon := rt.DispatchForAPIKey(t.Context(), f.common, nil, "")
	extra, errExtra := rt.DispatchForAPIKey(t.Context(), f.extra, nil, "")
	plan, _ := stored.Metadata["plan_type"].(string)
	return patchContractState{plan, a.Attributes["plan_type"], w,
		errCommon == nil && common != nil && common.AuthID == patchContractID,
		errExtra == nil && extra != nil && extra.AuthID == patchContractID,
		len(registry.GetGlobalRegistry().GetModelsForClient(patchContractID))}
}

func TestCredentialSDKWeightPatchAndReload(t *testing.T) {
	f := newPatchContractFixture(t)
	if f.upload(t, "free", "2") != http.StatusOK {
		t.Fatal("valid upload failed")
	}
	first := f.observe(t)
	if !first.common || first.weight != 2 {
		t.Fatalf("invalid control %+v", first)
	}
	if f.patch(t, `"model_aliases":[null],"plan_type":"pro"`) != http.StatusBadRequest || f.observe(t) != first {
		t.Fatal("invalid alias accepted")
	}
	for _, raw := range []string{"1.5", "1.00000000000000001", "1.0", "1e0", strconv.Itoa(sdkconfig.MaxCredentialWeight + 1), `"7"`} {
		// A generated UUID must not re-encode or round the submitted number.
		response := performRawAPIKeyManagementRequest(t, f.engine, http.MethodPost, "/v8/management/credentials", `{"type":"codex","weight":`+raw+`}`, nil)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("invalid upload without UUID accepted, weight=%s", raw)
		}
		if f.upload(t, "free", raw) != http.StatusBadRequest {
			t.Fatalf("invalid upload accepted, weight=%s", raw)
		}
		code := f.patch(t, `"plan_type":"pro","weight":`+raw)
		after := f.observe(t)
		if code != http.StatusBadRequest || after != first {
			t.Fatalf("weight %s: got HTTP %d, state %+v, want HTTP 400 and unchanged %+v", raw, code, after, first)
		}
	}
	for _, tc := range []struct {
		raw    string
		weight int64
	}{
		{strconv.Itoa(sdkconfig.MaxCredentialWeight), int64(sdkconfig.MaxCredentialWeight)},
		{"0", 0}, {"-1", 0}, {"null", 1},
	} {
		code := f.patch(t, `"weight":`+tc.raw)
		after := f.observe(t)
		if code != http.StatusOK || after.weight != tc.weight || after.common != (tc.weight > 0) {
			t.Fatalf("weight %s: got HTTP %d and %+v, want weight %d", tc.raw, code, after, tc.weight)
		}
	}
}

func TestCredentialSDKPlanPatchAndReload(t *testing.T) {
	f := newPatchContractFixture(t)
	for _, pair := range [][2]string{{"free", "pro"}, {"pro", "free"}} {
		start, target := pair[0], pair[1]
		if f.upload(t, start, "2") != http.StatusOK {
			t.Fatal("valid upload failed")
		}
		before := f.observe(t)
		if before.selectedPlan != start || before.extra != (start == "pro") || !before.common {
			t.Fatalf("invalid control %+v", before)
		}
		code := f.patch(t, `"plan_type":"`+target+`"`)
		after := f.observe(t)
		if code != http.StatusOK || after.metadataPlan != target || after.selectedPlan != target || after.extra != (target == "pro") || !after.common {
			t.Fatalf("plan %s to %s: got HTTP %d, state %+v", start, target, code, after)
		}
		// A replacement upload must produce the same catalog and dispatch decision.
		if f.upload(t, target, "2") != http.StatusOK || f.observe(t) != after {
			t.Fatalf("re-upload disagrees with %s PATCH", target)
		}
	}
}

func TestCredentialSDKAtomicPolicyPatch(t *testing.T) {
	f := newPatchContractFixture(t)
	if f.upload(t, "free", "2") != http.StatusOK {
		t.Fatal("valid upload failed")
	}
	before := f.observe(t)
	ctx := t.Context()
	repo := f.h.repo
	stale, original, errRead := repo.GetAuth(ctx, patchContractID)
	if errRead != nil || stale == nil || original == nil {
		t.Fatal("missing initial record")
	}
	if code := f.patch(t, `"weight":1.5,"max_in_flight":8`); code != http.StatusBadRequest {
		t.Fatalf("invalid weight with valid limit: HTTP %d", code)
	}
	_, current, errAfter := repo.GetAuth(ctx, patchContractID)
	if errAfter != nil || current == nil || current.Version != original.Version || f.observe(t) != before {
		t.Fatal("invalid patch changed stored state")
	}
	if p := mustManagementPolicy(t, repo, patchContractID); p.MaxInFlight != nil || p.Version != 0 {
		t.Fatal("invalid weight changed the limiter policy")
	}
	// Simulate a second Home rotating the grant after the request read it.
	if code := f.patch(t, `"access_token":"rotated-fixture","max_in_flight":3`); code != http.StatusOK {
		t.Fatalf("valid combined patch: HTTP %d", code)
	}
	stale.Metadata["note"] = "stale edit"
	errPatch := repo.PatchAuthAndConcurrency(ctx, cluster.AuthConcurrencyPatchRequest{
		CredentialID: patchContractID, Auth: stale, AuthChanged: true,
		PolicyPatch: cluster.ConcurrencyPolicyPatch{MaxInFlight: cluster.OptionalLimit{Set: true, Value: 8}},
	})
	if !errors.Is(errPatch, cluster.ErrCredentialVersionConflict) {
		t.Fatalf("stale patch: %v", errPatch)
	}
	if code := f.patch(t, `"weight":0,"max_in_flight":7,"version":0`); code != http.StatusConflict {
		t.Fatalf("stale policy version: HTTP %d", code)
	}
	updated, record, errUpdated := repo.GetAuth(ctx, patchContractID)
	if errUpdated != nil || updated == nil || record == nil || record.Version != original.Version+1 ||
		updated.Metadata["access_token"] != "rotated-fixture" || updated.Metadata["note"] != nil || f.observe(t) != before {
		t.Fatal("stale edit changed the rotated grant or its routing state")
	}
	if p := mustManagementPolicy(t, repo, patchContractID); p.MaxInFlight == nil || *p.MaxInFlight != 3 || p.Version != 1 {
		t.Fatal("stale edit changed the limiter policy")
	}
}

func TestCredentialSDKListFieldsMatchDispatch(t *testing.T) {
	f := newPatchContractFixture(t)
	if f.upload(t, "free", "2") != http.StatusOK {
		t.Fatal("valid upload failed")
	}
	for _, tc := range []struct {
		fields  string
		present bool
	}{
		{`"weight":0,"websockets":false,"http-to-websockets":false`, true},
		{`"weight":null,"http_to_websockets":null`, false},
	} {
		if code := f.patch(t, tc.fields); code != http.StatusOK {
			t.Fatalf("patch failed: HTTP %d", code)
		}
		state := f.observe(t)
		stored, _, err := f.h.repo.GetAuth(t.Context(), patchContractID)
		if err != nil || stored == nil {
			t.Fatal("cannot load credential")
		}
		entry := authFileEntry(stored)
		weight, hasWeight := entry["weight"]
		httpWS, hasHTTPWS := entry["http_to_websockets"]
		if hasWeight != tc.present || hasHTTPWS != tc.present || entry["websockets"] != false || state.common == tc.present {
			t.Fatal("list and dispatch disagree on absent fields and explicit zero values")
		}
		if tc.present && (weight != 0 || httpWS != false || state.weight != 0) {
			t.Fatal("list did not preserve explicit zero or false")
		}
	}
}
