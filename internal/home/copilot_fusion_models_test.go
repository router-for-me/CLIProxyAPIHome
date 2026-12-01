package home

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	copilotauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

const fixtureFusionHigh = "copilot/fusion-high"

func TestCopilotFusionPublicationUsesOAuthModelConfig(t *testing.T) {
	cfg := &config.Config{
		OAuthExcludedModels: map[string][]string{"copilot": {"copilot/fusion-max"}},
		OAuthModelAlias:     map[string][]config.OAuthModelAlias{"copilot": {{Name: fixtureFusionHigh, Alias: "friendly", ForceMapping: true}}},
		OAuthSettings:       map[string][]config.OAuthModelSetting{"copilot": {{Name: "friendly", MaxContextLength: 8192}}},
	}
	cfg.ForceModelPrefix = true
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetOAuthModelAlias(cfg.OAuthModelAlias)
	rt := &Runtime{cfg: cfg, coreManager: manager, copilotAccounts: make(map[string]copilotAccountModels)}
	account := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Prefix: "team", Provider: copilotauth.Provider,
		Metadata: map[string]any{"base_url": copilotTestBase, "access_token": "fixture"}}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(account.ID) })
	ctx := coreauth.WithSkipPersist(t.Context())
	rt.applyCoreAuthAddOrUpdate(ctx, account)
	manager.SetRoundTripperProvider(copilotTestTransport(func(req *http.Request) (*http.Response, error) {
		body := `{"data":[]}`
		if req.URL.Path == "/meta" {
			body = `{"auto":{"tiers":[{"id":"hydrafusion","enabled":true},{"id":"hydrafusion-max","enabled":true}]}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	rt.discoverCopilotModels(ctx, account.ID)
	models := registry.GetGlobalRegistry().GetModelsForClient(account.ID)
	if len(models) != 1 || models[0].ID != "team/friendly" {
		t.Fatalf("published routes = %+v", models)
	}
	got, err := rt.dispatchWithOptions(ctx, "team/friendly", coreauth.Options{}, DispatchConcurrencyContext{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != fixtureFusionHigh || got.OriginalAlias != "friendly" || got.ModelInfo.ContextLength != 8192 || got.CopilotCatalog == nil {
		t.Fatalf("configured alias dispatch = %+v", got)
	}
	if aliases := got.CopilotCatalog.Fusion.Aliases; len(aliases) != 1 || !slices.Equal(aliases["hydrafusion"], []string{"team/friendly"}) {
		t.Fatalf("dispatch aliases = %v", aliases)
	}
}

func TestCopilotFusionDiscoveryTransitions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		metaStatus int
		meta       string
		wantHigh   bool
		wantMax    bool
	}{
		{"tier change", 200, `{"auto":{"default_tier":"hydrafusion","tiers":[{"id":"hydrafusion","enabled":true,"status":{"enabled":false}},{"id":"hydrafusion-max","status":{"state":"enabled"}},{"id":"other","enabled":true}]}}`, false, true},
		{"global disable", 200, `{"auto":{"enabled":false,"tiers":[{"id":"hydrafusion","enabled":true}]}}`, false, false},
		{"default only", 200, `{"auto":{"default_tier":"hydrafusion","tiers":[{"id":"hydrafusion"}]}}`, false, false},
		{"unauthorized", 401, `{}`, false, false},
		{"forbidden", 403, `{}`, false, false},
		{"not found", 404, `{}`, false, false},
		{"temporary failure", 503, `{}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
				rt := &Runtime{cfg: &config.Config{}, coreManager: manager, copilotAccounts: make(map[string]copilotAccountModels)}
				auth := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: copilotauth.Provider,
					Metadata: map[string]any{"base_url": copilotTestBase, "access_token": "fixture"}}
				ctx := coreauth.WithSkipPersist(t.Context())
				rt.applyCoreAuthAddOrUpdate(ctx, auth)
				reg := registry.GetGlobalRegistry()
				t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
				meta := `{"auto":{"tiers":[{"id":"hydrafusion","enabled":true}]}}`
				metaStatus, modelsStatus, metaCalls := http.StatusOK, http.StatusOK, 0
				manager.SetRoundTripperProvider(copilotTestTransport(func(req *http.Request) (*http.Response, error) {
					status, body := modelsStatus, fmt.Sprintf(`{"data":[{"id":%q}]}`, copilotTestX)
					if req.URL.Path == "/meta" {
						metaCalls++
						status, body = metaStatus, meta
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
				}))
				check := func(high, max bool) {
					t.Helper()
					for model, want := range map[string]bool{
						fixtureFusionHigh: high, "copilot/fusion-max": max,
						"copilot/fusion-standard": false, "copilot/" + copilotTestX: true,
					} {
						if visible := reg.ClientSupportsModel(auth.ID, model); visible != want {
							t.Errorf("visibility of %s = %v, want %v", model, visible, want)
						}
						got, err := rt.dispatchWithOptions(ctx, model, coreauth.Options{}, DispatchConcurrencyContext{})
						if (err == nil) != want {
							t.Errorf("dispatch of %s: %v, want availability %t", model, err, want)
						}
						if want && copilotauth.ModelTier(model) != "" && (got == nil || got.CopilotCatalog == nil) {
							t.Errorf("dispatch of %s has no account directory", model)
						}
					}
				}
				rt.discoverCopilotModels(ctx, auth.ID)
				check(true, false)
				originalExpiry := rt.copilotAccounts[auth.ID].catalog.ExpiresAt()
				meta, metaStatus = tc.meta, tc.metaStatus
				// synctest advances virtual time without a wall-clock sleep.
				time.Sleep(copilotModelRefreshInterval)
				rt.discoverCopilotModels(ctx, auth.ID)
				check(tc.wantHigh, tc.wantMax)
				if tc.metaStatus == http.StatusServiceUnavailable {
					time.Sleep(originalExpiry.Sub(time.Now()) - time.Minute)
					rt.discoverCopilotModels(ctx, auth.ID)
					dispatch, err := rt.dispatchWithOptions(ctx, fixtureFusionHigh, coreauth.Options{}, DispatchConcurrencyContext{})
					if err != nil || dispatch.CopilotCatalog.Fusion.ExpiresAt != originalExpiry {
						t.Fatalf("temporary failures changed the entitlement expiry: %v", err)
					}
					time.Sleep(time.Minute)
					rt.PruneCopilotModels()
					check(false, false)
				}
				probes := metaCalls
				modelsStatus = http.StatusForbidden
				time.Sleep(copilotModelRefreshInterval)
				rt.discoverCopilotModels(ctx, auth.ID)
				if metaCalls != probes || len(reg.GetModelsForClient(auth.ID)) != 0 {
					t.Fatal("denied /models retained publication or queried /meta")
				}
			})
		})
	}
}

func TestCopilotFusionIgnoresSupersededProbe(t *testing.T) {
	for _, change := range []string{"grant", "host", "disable and reenable", "expire"} {
		t.Run(change, func(t *testing.T) {
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			rt := &Runtime{cfg: &config.Config{}, coreManager: manager, copilotAccounts: make(map[string]copilotAccountModels)}
			ctx := coreauth.WithSkipPersist(t.Context())
			account := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: copilotauth.Provider,
				Metadata: map[string]any{"base_url": copilotTestBase, "access_token": "fixture", "refresh_token": "original-grant"}}
			reg := registry.GetGlobalRegistry()
			t.Cleanup(func() { reg.UnregisterClient(account.ID) })
			rt.applyCoreAuthAddOrUpdate(ctx, account)
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			manager.SetRoundTripperProvider(copilotTestTransport(func(req *http.Request) (*http.Response, error) {
				body := `{"data":[]}`
				switch req.URL.Path {
				case "/meta":
					close(started)
					<-release
					body = `{"auto":{"tiers":[{"id":"hydrafusion","enabled":true}]}}`
				case "/copilot_internal/user":
					body = `{"copilot_plan":"individual"}`
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			}))
			go func() {
				defer close(done)
				rt.discoverCopilotModels(ctx, account.ID)
			}()
			defer func() { unblock(); <-done }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(5 * time.Second):
				t.Fatal("metadata request did not start")
			}
			updated := account.Clone()
			switch change {
			case "grant":
				updated.Metadata["refresh_token"] = "replacement-grant"
			case "host":
				updated.Metadata["base_url"] = "https://api.business.githubcopilot.com"
			case "disable and reenable":
				updated.Disabled = true
				rt.applyCoreAuthAddOrUpdate(ctx, updated)
				updated = account.Clone()
			case "expire":
				updated.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
			}
			rt.applyCoreAuthAddOrUpdate(ctx, updated)
			// Unblock the old result only after the account change has been registered.
			unblock()
			<-done
			if reg.ClientSupportsModel(account.ID, fixtureFusionHigh) || rt.copilotAccounts[account.ID].catalog != nil {
				t.Fatal("superseded discovery granted Fusion")
			}
		})
	}
}
