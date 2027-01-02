package home

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

type privateModelResolver struct {
	fakeAntigravityClusterAdapter
	checks int
	denied bool
}

func (r *privateModelResolver) CheckPrivateProxy(context.Context, *coreauth.Auth) error {
	r.checks++
	if r.denied {
		return errors.New("binding unavailable")
	}
	return nil
}

func TestPrivateModelRequestsCheckProxyBinding(t *testing.T) {
	ctx := t.Context()
	owner := uint(1)
	for _, tc := range []struct {
		name       string
		denied     bool
		wantModels int
	}{
		{"available", false, 1},
		{"unavailable", true, 0},
	} {
		t.Run("copilot/"+tc.name, func(t *testing.T) {
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			guard := &privateModelResolver{denied: tc.denied}
			manager.SetFullAuthResolver(guard)
			rt := &Runtime{cfg: &config.Config{}, coreManager: manager, copilotAccounts: make(map[string]copilotAccountModels)}
			a := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "copilot", OwnerUserID: &owner,
				ProxyURL: "socks5://127.0.0.1:1", Status: coreauth.StatusActive,
				Metadata: map[string]any{"access_token": "fixture", "base_url": copilotTestBase}}
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
			rt.applyCoreAuthAddOrUpdate(ctx, a)
			manager.SetRoundTripperProvider(copilotTestTransport(func(req *http.Request) (*http.Response, error) {
				if tc.denied {
					t.Error("model request used a disabled binding")
				}
				if req.URL.Path != "/models" {
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"` + copilotTestX + `"}]}`))}, nil
			}))
			rt.discoverCopilotModels(ctx, a.ID)
			models := registry.GetGlobalRegistry().GetModelsForClient(a.ID)
			if guard.checks != 1 || len(models) != tc.wantModels {
				t.Fatalf("proxy checks=%d, models=%d, want 1 and %d", guard.checks, len(models), tc.wantModels)
			}
		})
	}
	t.Run("antigravity/unavailable", func(t *testing.T) {
		manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		guard := &privateModelResolver{denied: true}
		manager.SetFullAuthResolver(guard)
		rt := &Runtime{cfg: &config.Config{}, coreManager: manager}
		a := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "antigravity", OwnerUserID: &owner,
			ProxyURL: "socks5://127.0.0.1:1", Status: coreauth.StatusActive,
			Metadata: map[string]any{"access_token": "fixture", "refresh_token": "fixture-refresh"}}
		if _, errRegister := manager.Register(coreauth.WithSkipPersist(ctx), a); errRegister != nil {
			t.Fatal(errRegister)
		}
		_, status, publish := rt.probeAntigravityModelCatalog(ctx, a, rt.cfg, "", nil, a.ProxyURL, "fixture", "", "", "", "")
		if status != antigravityProbeStatusTransientError || publish || guard.checks != 1 {
			t.Fatal("catalog probe did not stop at the missing proxy binding")
		}
		if _, errMint := rt.MintAntigravityAICodeToken(ctx, a.ID, "", coreauth.AccessTokenSHA256(a)); errMint == nil || guard.checks != 2 {
			t.Fatalf("secondary grant did not check the proxy binding: %v", errMint)
		}
	})
}
