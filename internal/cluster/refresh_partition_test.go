package cluster

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

func TestSkippedCodexRefreshReleasesLeaseWithoutChangingAvailability(t *testing.T) {
	repo := newRefreshTestRepository(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	original := &coreauth.Auth{
		ID: t.Name(), Index: t.Name(), Provider: "codex",
		Status: coreauth.StatusError, Unavailable: true, StatusMessage: "unauthorized",
		LastError:       &coreauth.Error{HTTPStatus: 401, Code: "unauthorized"},
		LastRefreshedAt: now.Add(-time.Hour), NextRefreshAfter: now.Add(-time.Minute),
		Metadata: map[string]any{"type": "codex", "use_siwc": true, "siwc": map[string]any{
			"access_token": "inner", "refresh_token": t.Name(), "client_id": "client",
			"earliest_refresh_at": now.Add(20 * time.Minute).Format(time.RFC3339),
			"expires_at":          now.Add(time.Hour).Format(time.RFC3339),
		}},
	}
	if _, err := repo.UpsertAuth(ctx, original, "register"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	rt := refreshRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("unexpected provider call")
	})
	runtime := newRefreshTestRuntime(t, repo, original, rt)
	coordinator := NewCoordinator(repo, NodeIdentity{IP: "127.0.0.1", Port: 9310, Secret: "fixture"}, CoordinatorOptions{})
	markRefreshTestMaster(t, repo, coordinator)
	controller := NewRefreshController(coordinator, runtime, repo, nil)
	if _, err := controller.RefreshNow(ctx, original.ID); err != nil {
		t.Fatal(err)
	}
	stored, _, err := repo.GetAuth(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 || !stored.Unavailable || stored.Status != original.Status || stored.LastError == nil || stored.LastError.HTTPStatus != 401 ||
		!stored.LastRefreshedAt.Equal(original.LastRefreshedAt) || !stored.NextRefreshAfter.Equal(original.NextRefreshAfter) ||
		stored.Attributes[refreshLeaseAttribute] != "" {
		t.Fatalf("skipped refresh changed state: calls=%d, status=%s, unavailable=%t, last=%v, next=%v", calls, stored.Status, stored.Unavailable, stored.LastRefreshedAt, stored.NextRefreshAfter)
	}
}

func TestCodexFinalizeMergesOnlyCurrentPartitions(t *testing.T) {
	for _, tt := range []struct {
		name        string
		rotateOuter bool
		loseLease   bool
		switchToKey bool
	}{
		{name: "other partition rotated"},
		{name: "same partition replaced", rotateOuter: true},
		{name: "lease lost", loseLease: true},
		{name: "OAuth switched to API key", switchToKey: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			repo := newRefreshTestRepository(t)
			now := time.Now().UTC()
			before := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "codex", Status: coreauth.StatusActive,
				Metadata: map[string]any{
					"type": "codex", "access_token": "old", "refresh_token": t.Name(), "expired": now.Add(-time.Minute).Format(time.RFC3339),
					"siwc": map[string]any{"access_token": "inner", "refresh_token": "old-inner", "client_id": "client", "earliest_refresh_at": now.Add(time.Hour).Format(time.RFC3339)},
				},
			}
			leased := before.Clone()
			leased.Attributes = map[string]string{refreshLeaseAttribute: "lease"}
			leased.NextRefreshAfter = now.Add(refreshLeaseDuration)
			if _, err := repo.UpsertAuth(ctx, leased, "claim"); err != nil {
				t.Fatal(err)
			}
			rt := refreshRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if err := req.ParseForm(); err != nil || req.Form.Get("refresh_token") != t.Name() {
					t.Fatal("unexpected partition refreshed")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Request: req, Body: io.NopCloser(strings.NewReader(`{"access_token":"rotated","refresh_token":"new-outer","expires_in":3600}`))}, nil
			})
			runtime := newRefreshTestRuntime(t, repo, leased, rt)
			refreshed, err := runtime.CoreManager().RefreshAuthCredential(ctx, leased.Clone())
			if err != nil || refreshed == nil || refreshed.CodexRefreshPatch == nil || !refreshed.CodexRefreshPatch.Pending() {
				t.Fatalf("expected pending rotation, err=%v", err)
			}
			if _, _, _, errEdit := repo.MutateAuth(ctx, leased.ID, "edit", func(row *coreauth.Auth) bool {
				row.Metadata["siwc"] = map[string]any{"access_token": "other", "refresh_token": "new-inner", "client_id": "client"}
				row.Metadata["note"] = "preserve"
				if tt.rotateOuter {
					row.Metadata["refresh_token"] = "replacement"
					row.Attributes["plan_type"] = "edited"
				}
				if tt.switchToKey {
					row.Attributes["auth_kind"] = coreauth.AuthKindAPIKey
					row.Metadata["auth_kind"] = coreauth.AuthKindAPIKey
				}
				if tt.loseLease {
					row.Attributes[refreshLeaseAttribute] = "other"
				}
				return true
			}); errEdit != nil {
				t.Fatal(errEdit)
			}
			c := &RefreshController{repo: repo, runtime: runtime}
			_, finalized, superseded, disabled, errFinalize := c.finalizeRefreshLease(ctx, leased.ID, "lease", leased, before, refreshed, nil)
			if errFinalize != nil || finalized == tt.loseLease || superseded != (tt.rotateOuter || tt.switchToKey) || disabled {
				t.Fatalf("finalize=%t superseded=%t disabled=%t err=%v", finalized, superseded, disabled, errFinalize)
			}
			stored, _, errGet := repo.GetAuth(ctx, leased.ID)
			if errGet != nil {
				t.Fatal(errGet)
			}
			inner, _ := stored.Metadata["siwc"].(map[string]any)
			if inner["refresh_token"] != "new-inner" || stored.Metadata["note"] != "preserve" || stored.CodexRefreshPatch != nil {
				t.Fatal("concurrent updates lost or transaction patch persisted")
			}
			if refreshed.CodexRefreshPatch.Pending() != (tt.loseLease || tt.rotateOuter || tt.switchToKey) {
				t.Fatal("rotation acknowledgement disagreed with authoritative write")
			}
			switch {
			case tt.loseLease:
				if stored.Metadata["access_token"] != "old" || stored.Attributes[refreshLeaseAttribute] != "other" {
					t.Fatal("overwrote another lease")
				}
			case tt.switchToKey:
				if stored.AuthKind() != coreauth.AuthKindAPIKey || stored.Metadata["access_token"] != "old" ||
					stored.Metadata["refresh_token"] != t.Name() || stored.Attributes[refreshLeaseAttribute] != "" || !stored.NextRefreshAfter.IsZero() {
					t.Fatal("applied a pending Codex rotation after switching to an API key")
				}
			case tt.rotateOuter:
				if stored.Metadata["refresh_token"] != "replacement" || stored.Attributes["plan_type"] != "edited" || !stored.NextRefreshAfter.IsZero() {
					t.Fatal("overwrote replacement grant")
				}
			default:
				if stored.Metadata["access_token"] != "rotated" || stored.Metadata["refresh_token"] != "new-outer" || stored.Attributes[refreshLeaseAttribute] != "" || stored.LastRefreshedAt.IsZero() {
					t.Fatal("lost independent outer rotation")
				}
			}
		})
	}
}

func TestPartialCodexRefreshFencesFailedGrant(t *testing.T) {
	for _, tt := range []struct {
		name                             string
		failSIWC, useSIWC, replaceFailed bool
	}{
		{"outer rejected", false, false, false},
		{"SIWC rejected", true, true, false},
		{"new outer grant", false, false, true},
		{"new SIWC grant", true, true, true},
		{"inactive outer rejected", false, true, false},
		{"inactive SIWC rejected", true, false, false},
		{"inactive SIWC replaced", true, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			repo := newRefreshTestRepository(t)
			now := time.Now().UTC().Truncate(time.Second)
			expired := now.Add(-time.Hour).Format(time.RFC3339)
			before := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{
				"type": "codex", "access_token": "outer", "refresh_token": t.Name() + "-outer", "expired": expired, "use_siwc": tt.useSIWC,
				"siwc": map[string]any{"access_token": "inner", "refresh_token": t.Name() + "-inner", "client_id": "issued", "expired": expired},
			}}
			leased := before.Clone()
			leased.Attributes = map[string]string{refreshLeaseAttribute: "lease"}
			leased.NextRefreshAfter = now.Add(refreshLeaseDuration)
			if _, err := repo.UpsertAuth(ctx, leased, "claim"); err != nil {
				t.Fatal(err)
			}
			rt := refreshRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				status := http.StatusOK
				body := `{"access_token":"acquired","refresh_token":"rotated","expires_in":3600}`
				if (req.URL.Path == "/api/accounts/oauth/token") == tt.failSIWC {
					status = http.StatusBadRequest
					body = `{"error":"invalid_grant"}`
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			rtm := newRefreshTestRuntime(t, repo, leased, rt)
			updated, errRefresh := rtm.CoreManager().RefreshAuthCredential(ctx, leased.Clone())
			activeFailed := tt.failSIWC == tt.useSIWC
			if (errRefresh != nil) != activeFailed || updated == nil || updated.CodexRefreshPatch == nil || !updated.CodexRefreshPatch.Pending() {
				t.Fatalf("unexpected partial acquisition: active failed=%t, err=%v", activeFailed, errRefresh)
			}
			if tt.replaceFailed {
				if _, _, _, err := repo.MutateAuth(ctx, leased.ID, "replace", func(row *coreauth.Auth) bool {
					part := row.Metadata
					if tt.failSIWC {
						part = part["siwc"].(map[string]any)
					}
					part["access_token"] = "concurrent"
					part["refresh_token"] = "replacement"
					part["expired"] = now.Add(time.Hour).Format(time.RFC3339)
					return true
				}); err != nil {
					t.Fatal(err)
				}
			}
			c := &RefreshController{repo: repo, runtime: rtm}
			_, done, superseded, disabled, err := c.finalizeRefreshLease(ctx, leased.ID, "lease", leased, before, updated, errRefresh)
			if err != nil || !done || disabled || superseded != (tt.replaceFailed && activeFailed) || updated.CodexRefreshPatch.Pending() {
				t.Fatalf("commit=%t superseded=%t disabled=%t pending=%t err=%v", done, superseded, disabled, updated.CodexRefreshPatch.Pending(), err)
			}
			stored, _, err := repo.GetAuth(ctx, leased.ID)
			if err != nil {
				t.Fatal(err)
			}
			failed, success := stored.Metadata, stored.Metadata["siwc"].(map[string]any)
			if tt.failSIWC {
				failed, success = success, failed
			}
			if success["refresh_token"] != "rotated" || stored.Attributes[refreshLeaseAttribute] != "" || stored.Disabled {
				t.Fatal("lost a successful rotation or disabled the whole credential")
			}
			if tt.replaceFailed {
				if failed["refresh_token"] != "replacement" || stored.Renewal.RejectedOuter != "" || stored.Renewal.RejectedSIWC != "" || stored.LastRefreshError != nil || stored.Unavailable || stored.NextRefreshAfter.Equal(leased.NextRefreshAfter) {
					t.Fatal("stale failure or lease backoff applied to replacement")
				}
			} else if (stored.Renewal.RejectedSIWC != "") != tt.failSIWC || (stored.Renewal.RejectedOuter != "") == tt.failSIWC || stored.Unavailable != activeFailed || stored.LastRefreshError == nil {
				t.Fatalf("wrong partition rejection: outer=%t SIWC=%t unavailable=%t", stored.Renewal.RejectedOuter != "", stored.Renewal.RejectedSIWC != "", stored.Unavailable)
			}
		})
	}
}

func TestRefreshLeaseRejectsSupersededGrantWithoutTokenRotation(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		failed      bool
	}{
		{"success after sign-in", "refresh_token", false},
		{"failure after sign-in", "refresh_token", true},
		{"legacy token spelling", "refreshToken", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			repo := newRefreshTestRepository(t)
			now := time.Now().UTC().Truncate(time.Second)
			before := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "claude", Status: coreauth.StatusActive,
				NextRefreshAfter: now.Add(-time.Minute),
				Metadata:         map[string]any{"type": "claude", "access_token": "unchanged", tc.field: "original"},
			}
			leased := before.Clone()
			leased.Attributes = map[string]string{refreshLeaseAttribute: "lease"}
			leased.NextRefreshAfter = now.Add(refreshLeaseDuration)
			current := leased.Clone()
			current.Metadata[tc.field] = "replacement"
			if _, err := repo.UpsertAuth(ctx, current, "sign-in"); err != nil {
				t.Fatal(err)
			}
			refreshed := leased.Clone()
			var failure error
			if tc.failed {
				failure = coreauth.ApplyRefreshFailureState(refreshed, errors.New("invalid_grant"), now)
			} else {
				refreshed.Metadata["access_token"] = "obsolete"
				refreshed.LastRefreshedAt = now
			}
			c := &RefreshController{repo: repo}
			_, done, superseded, disabled, err := c.finalizeRefreshLease(ctx, leased.ID, "lease", leased, before, refreshed, failure)
			if err != nil || !done || !superseded || disabled {
				t.Fatalf("finalize=%t superseded=%t disabled=%t err=%v", done, superseded, disabled, err)
			}
			got, _, err := repo.GetAuth(ctx, leased.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Metadata[tc.field] != "replacement" || got.Metadata["access_token"] != "unchanged" ||
				got.LastRefreshError != nil || !got.LastRefreshedAt.IsZero() || got.Unavailable || got.Disabled ||
				got.Attributes[refreshLeaseAttribute] != "" || !got.NextRefreshAfter.Equal(before.NextRefreshAfter) {
				t.Fatal("superseded refresh changed replacement credentials, state or lease deadline")
			}
		})
	}
}
