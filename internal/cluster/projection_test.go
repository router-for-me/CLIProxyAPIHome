package cluster

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

func TestCopilotProjectionPreservesTokenExpiry(t *testing.T) {
	ctx := t.Context()
	repo := newQuotaTestRepository(t)
	expiry := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	auth := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "copilot", Status: coreauth.StatusActive,
		Metadata: map[string]any{"access_token": "fixture-access", "refresh_token": "fixture-refresh",
			"base_url": "https://api.individual.githubcopilot.com", "account_id": "account", "expired": expiry}}
	if _, errUpsert := repo.UpsertAuth(ctx, auth, "register"); errUpsert != nil {
		t.Fatal(errUpsert)
	}
	adapter := NewRuntimeAdapter(repo, "127.0.0.1")
	if errLoad := adapter.LoadIndex(ctx); errLoad != nil {
		t.Fatal(errLoad)
	}
	minimal := adapter.ListMinimalAuths()[0]
	got, ok := minimal.ExpirationTime()
	if !minimal.RuntimeProjection || !ok || got.UTC().Format(time.RFC3339Nano) != expiry ||
		minimal.Metadata["base_url"] != auth.Metadata["base_url"] || minimal.Metadata["account_id"] != "account" {
		t.Fatal("database projection lost the Copilot identity or expiry")
	}
	if minimal.Metadata["access_token"] != nil || minimal.Metadata["refresh_token"] != nil {
		t.Fatal("database projection retained a token")
	}
}

func TestProjectionPreservesCredentialAndExistingSharedTransitions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]any
	}{
		{name: "none"},
		{name: "weight", metadata: map[string]any{"weight": 5}},
		{name: "retry", metadata: map[string]any{"request_retry": 2}},
		{name: "both", metadata: map[string]any{"weight": 5, "request_retry": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo := newQuotaTestRepository(t)
			metadata := map[string]any{"type": "codex", "access_token": "access", "refresh_token": "refresh", "unknown": map[string]any{"field": "preserved"}}
			for key, value := range tc.metadata {
				metadata[key] = value
			}
			seed := &coreauth.Auth{ID: "projection", Index: "projection", Provider: "codex", Status: coreauth.StatusActive, Metadata: metadata}
			if _, errUpsert := repo.UpsertAuth(ctx, seed, "register"); errUpsert != nil {
				t.Fatal(errUpsert)
			}
			before, recordBefore, errBefore := repo.GetAuth(ctx, seed.ID)
			if errBefore != nil {
				t.Fatal(errBefore)
			}
			adapter := NewRuntimeAdapter(repo, "127.0.0.1")
			if errLoad := adapter.LoadIndex(ctx); errLoad != nil {
				t.Fatal(errLoad)
			}
			minimal := adapter.ListMinimalAuths()[0]
			if !minimal.RuntimeProjection || minimal.Metadata["access_token"] != nil {
				t.Fatal("index did not produce an explicitly marked secret-free projection")
			}
			if tc.metadata["weight"] != nil && minimal.Metadata["weight"] != float64(5) {
				t.Fatal("weight projection was lost")
			}
			if tc.metadata["request_retry"] != nil {
				if retry, ok := minimal.RequestRetryOverride(); !ok || retry != 2 {
					t.Fatal("request retry projection was lost")
				}
			}
			manager := coreauth.NewManager(adapter, nil, nil)
			t.Cleanup(manager.Shutdown)
			if _, errRegister := manager.Register(coreauth.WithSkipPersist(ctx), minimal); errRegister != nil {
				t.Fatal(errRegister)
			}
			manager.MarkResult(ctx, coreauth.Result{AuthID: seed.ID, Model: "local", Error: &coreauth.Error{HTTPStatus: http.StatusInternalServerError}})
			manager.MarkResult(ctx, coreauth.Result{AuthID: seed.ID, Model: "clean", Success: true})
			for _, save := range []func() error{
				func() error { _, errSave := adapter.Save(ctx, minimal); return errSave },
				func() error { _, _, errSave := adapter.SaveWithStateVersion(ctx, minimal); return errSave },
				func() error { _, errSave := repo.UpsertAuth(ctx, minimal, "update"); return errSave },
			} {
				if errSave := save(); !errors.Is(errSave, coreauth.ErrRuntimeProjectionPersist) {
					t.Fatalf("full save error = %v, want projection rejection", errSave)
				}
			}
			after, recordAfter, errAfter := repo.GetAuth(ctx, seed.ID)
			if errAfter != nil || recordBefore.Version != recordAfter.Version || !reflect.DeepEqual(before, after) {
				t.Fatal("local projection state overwrote the complete database credential")
			}
			// Existing shared transitions still mutate authoritative records.
			for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
				manager.MarkResult(ctx, coreauth.Result{AuthID: seed.ID, Model: "shared", Error: &coreauth.Error{HTTPStatus: status}})
			}
			after, _, errAfter = repo.GetAuth(ctx, seed.ID)
			if errAfter != nil || after.ModelStates["shared"] == nil || !after.ModelStates["shared"].Quota.Exceeded || !reflect.DeepEqual(before.Metadata, after.Metadata) {
				t.Fatal("shared state mutation lost quota state or credential metadata")
			}
			// Complete saves must still permit token rotation and field deletion.
			after.Metadata["refresh_token"] = "rotated"
			delete(after.Metadata, "unknown")
			if _, errSave := adapter.Save(ctx, after); errSave != nil {
				t.Fatal(errSave)
			}
			full, errFull := adapter.GetFullAuth(ctx, seed.ID)
			if errFull != nil || full.RuntimeProjection || full.Metadata["refresh_token"] != "rotated" || full.Metadata["unknown"] != nil {
				t.Fatal("complete credential save/cache behavior regressed")
			}
		})
	}
}

func TestProjectionPreservesAntigravityCapabilityHintsAndRouteMetadata(t *testing.T) {
	ctx := context.Background()
	repo := newQuotaTestRepository(t)
	hints := map[string]any{
		"endpoint":             "https://daily-cloudcode-pa.googleapis.com",
		"project_id":           "proj-123",
		"model_ids":            []any{"claude-sonnet-4-6", "gemini-3-flash"},
		"web_search_model_ids": []any{"gemini-3-flash"},
	}
	seed := &coreauth.Auth{
		ID:       "antigravity-proj",
		Index:    "antigravity-proj",
		Provider: "antigravity",
		ProxyURL: "http://proxy.example.test:8080",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":         "antigravity",
			"oauth_client": "unified", "account_track": "business",
			"access_token":                 "secret-access",
			"refresh_token":                "secret-refresh",
			"project_id":                   "proj-123",
			"quota_project":                "projects/billing-123",
			"base_url":                     "https://daily-cloudcode-pa.googleapis.com",
			"user_agent":                   "antigravity/1.104.0 darwin/arm64",
			"antigravity_capability_hints": hints,
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, seed, "register"); errUpsert != nil {
		t.Fatal(errUpsert)
	}
	adapter := NewRuntimeAdapter(repo, "127.0.0.1")
	if errLoad := adapter.LoadIndex(ctx); errLoad != nil {
		t.Fatal(errLoad)
	}
	minimal := adapter.ListMinimalAuths()[0]
	if !minimal.RuntimeProjection || minimal.Metadata["access_token"] != nil || minimal.Metadata["refresh_token"] != nil {
		t.Fatal("expected a tokenless Antigravity projection")
	}
	if minimal.ProxyURL != "http://proxy.example.test:8080" {
		t.Fatalf("ProxyURL = %q, want http://proxy.example.test:8080", minimal.ProxyURL)
	}
	if minimal.Metadata["oauth_client"] != "unified" || minimal.Metadata["account_track"] != "business" ||
		minimal.Metadata["project_id"] != "proj-123" ||
		minimal.Metadata["quota_project"] != "billing-123" ||
		minimal.Metadata["base_url"] != "https://daily-cloudcode-pa.googleapis.com" ||
		minimal.Metadata["user_agent"] != "antigravity/1.104.0 darwin/arm64" {
		t.Fatal("minimal projection lost Antigravity route metadata")
	}
	if !reflect.DeepEqual(minimal.Metadata["antigravity_capability_hints"], hints) {
		t.Fatalf("minimal projection hints = %#v, want %#v", minimal.Metadata["antigravity_capability_hints"], hints)
	}

	delete(seed.Metadata, "quota_project")
	if _, errUpdate := repo.UpsertAuth(ctx, seed, "update"); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if errRefresh := adapter.RefreshAuthIndex(ctx, seed.ID); errRefresh != nil {
		t.Fatal(errRefresh)
	}
	refreshed := adapter.ListMinimalAuths()[0]
	if got := sdk.ResolveAntigravityAICodeQuotaProject(refreshed.AntigravityCredential()); got != "proj-123" {
		t.Fatalf("quota project after removing override = %q, want proj-123", got)
	}
}

func TestAntigravityProjectionPreservesQuotaProjectRoute(t *testing.T) {
	for _, tc := range []struct {
		name       string
		attributes map[string]string
		metadata   map[string]any
	}{
		{name: "metadata override", metadata: map[string]any{"quota_project": "projects/billing", "project_id": "account"}},
		{name: "legacy alias", metadata: map[string]any{"quotaProject": "projects/legacy"}},
		{name: "attribute override", attributes: map[string]string{"quota_project": "override"}, metadata: map[string]any{"quota_project": "billing"}},
		{name: "invalid override", metadata: map[string]any{"quota_project": "invalid\n", "project_id": "account"}},
		{name: "invalid project with legacy fallback", metadata: map[string]any{"project_id": "invalid\t", "quotaProject": "legacy"}},
		{name: "invalid project only", metadata: map[string]any{"project_id": "invalid\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "antigravity", Attributes: tc.attributes, Metadata: tc.metadata}
			record, err := AuthToRecord(auth)
			if err != nil {
				t.Fatal(err)
			}
			full := auth.AntigravityCredential()
			minimal := authFromIndex(authIndexFromRecord(record, auth)).AntigravityCredential()
			for _, mode := range []string{"auto", "v1alpha"} {
				want := sdk.AntigravitySnapshotRouteFingerprintForMode(full, mode)
				if got := sdk.AntigravitySnapshotRouteFingerprintForMode(minimal, mode); got != want {
					t.Errorf("%s quota project changed during projection: %q -> %q", mode,
						sdk.ResolveAntigravityAICodeQuotaProject(full), sdk.ResolveAntigravityAICodeQuotaProject(minimal))
				}
			}
		})
	}
}
