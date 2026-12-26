package home

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	homeerrors "github.com/router-for-me/CLIProxyAPIHome/internal/errors"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

type modelChannelDispatchTestAdapter struct {
	allowedAuthIDs  []string
	allowedModelIDs []string
	requestedModel  string
}

func (a *modelChannelDispatchTestAdapter) Enabled() bool { return true }

func (a *modelChannelDispatchTestAdapter) LoadAuthIndex(context.Context) error { return nil }

func (a *modelChannelDispatchTestAdapter) ListMinimalAuths() []*coreauth.Auth { return nil }

func (a *modelChannelDispatchTestAdapter) GetFullAuth(context.Context, string) (*coreauth.Auth, error) {
	return nil, errors.New("not implemented")
}

func (a *modelChannelDispatchTestAdapter) LoadConfigYAML(context.Context) ([]byte, error) {
	return nil, errors.New("not implemented")
}

func (a *modelChannelDispatchTestAdapter) AllowedDispatchIDsForAPIKeyModel(_ context.Context, _ string, modelID string) ([]string, []string, error) {
	a.requestedModel = modelID
	return a.allowedAuthIDs, a.allowedModelIDs, nil
}

type pricingDispatchAdapter struct {
	modelChannelDispatchTestAdapter
	manager   *coreauth.Manager
	loads     int
	policies  int
	checked   []string
	allow     string
	errTarget string
	err       error
}

func (a *pricingDispatchAdapter) DispatchPriceCheck(_ context.Context, key, alias string) (func(provider, model string) (bool, error), error) {
	a.policies++
	return func(provider, model string) (bool, error) {
		target := provider + "/" + model
		a.checked = append(a.checked, target)
		if a.err != nil && (a.errTarget == "" || target == a.errTarget) {
			return false, a.err
		}
		return key == "client" && (target == a.allow || provider+"/"+alias == a.allow), nil
	}, nil
}

func (a *pricingDispatchAdapter) GetFullAuth(_ context.Context, id string) (*coreauth.Auth, error) {
	a.loads++
	auth, ok := a.manager.GetByID(id)
	if !ok {
		return nil, coreauth.ErrFullAuthNotFound
	}
	return auth, nil
}

func TestDispatchPricingPerTarget(t *testing.T) {
	for _, selector := range []coreauth.Selector{&coreauth.FillFirstSelector{}, &coreauth.WeightedRoundRobinSelector{}} {
		t.Run(fmt.Sprintf("%T", selector), func(t *testing.T) {
			manager := coreauth.NewManager(nil, selector, nil)
			manager.SetConfig(&config.Config{RequestRetry: 1})
			adapter := &pricingDispatchAdapter{manager: manager, allow: "codex/paid"}
			manager.SetFullAuthResolver(adapter)
			rt := &Runtime{coreManager: manager, clusterAdapter: adapter}
			const alias = "pricing-shared"
			register := func(id, model string, cooldown time.Duration) {
				t.Helper()
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: alias}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				auth := &coreauth.Auth{
					ID: id, Provider: "codex", Status: coreauth.StatusActive,
					Attributes: map[string]string{"auth_kind": "apikey"},
					Metadata:   map[string]any{"home_config_models": []map[string]any{{"id": alias, "name": model, "user_defined": true}}},
				}
				if model == "unpriced" {
					auth.Attributes["priority"] = "10"
				}
				if cooldown > 0 {
					next := time.Now().Add(cooldown)
					auth.ModelStates = map[string]*coreauth.ModelState{model: {
						Status: coreauth.StatusError, Unavailable: true, NextRetryAfter: next,
						Quota: coreauth.QuotaState{Exceeded: true, NextRecoverAt: next},
					}}
				}
				if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
					t.Fatal(errRegister)
				}
			}

			// A cooling target can exhaust the pool without ever being picked.
			register("pricing-cold-only", "cold-unpriced", time.Minute)
			_, errCold := rt.DispatchForAPIKey(t.Context(), alias, nil, "client")
			var coldDenied *coreauth.Error
			if !errors.As(errCold, &coldDenied) || coldDenied.Code != homeerrors.TypeModelNotFound || !slices.Equal(adapter.checked, []string{"codex/cold-unpriced"}) {
				t.Fatalf("cooling-only dispatch: err=%v checks=%v", errCold, adapter.checked)
			}
			for i := range 200 {
				register(fmt.Sprintf("pricing-unpriced-%d", i), "unpriced", 0)
			}
			adapter.checked = nil
			adapter.policies = 0
			_, err := rt.DispatchForAPIKey(t.Context(), alias+"(high)", nil, "client")
			var denied *coreauth.Error
			if !errors.As(err, &denied) || denied.Code != homeerrors.TypeModelNotFound || adapter.policies != 1 || !slices.Equal(adapter.checked, []string{"codex/unpriced", "codex/cold-unpriced"}) || adapter.loads != 1 {
				t.Fatalf("err=%v policies=%d checks=%v loads=%d", err, adapter.policies, adapter.checked, adapter.loads)
			}

			adapter.errTarget = "codex/cold-unpriced"
			adapter.err = errors.New("cooldown price lookup failed")
			if _, errLookup := rt.DispatchForAPIKey(t.Context(), alias, nil, "client"); !errors.Is(errLookup, adapter.err) {
				t.Fatalf("cooldown price error = %v, want lookup failure", errLookup)
			}
			adapter.err = nil

			// Neither a known rejection nor a distinct unpriced target may shorten the cooldown.
			register("pricing-blocked", "unpriced", time.Minute)
			register("pricing-cooling", "paid", time.Hour)
			for _, excluded := range [][]string{nil, {"previous-attempt"}} {
				adapter.checked = nil
				_, errCooldown := rt.DispatchForAPIKeyWithConcurrency(t.Context(), alias, nil, "client", "", excluded, "", DispatchConcurrencyContext{RetryRoundPresent: true})
				var cooldown interface {
					ErrorCode() string
					RetryAfter() *time.Duration
				}
				if !errors.As(errCooldown, &cooldown) || cooldown.ErrorCode() != "model_cooldown" || cooldown.RetryAfter() == nil || *cooldown.RetryAfter() < 30*time.Minute {
					t.Fatalf("excluded=%v: expected the paid target's cooldown, got %v", excluded, errCooldown)
				}
				slices.Sort(adapter.checked)
				if !slices.Equal(adapter.checked, []string{"codex/cold-unpriced", "codex/paid", "codex/unpriced"}) {
					t.Fatalf("excluded=%v: expected one check per target, got %v", excluded, adapter.checked)
				}
			}

			// Retry a busy credential without another lookup for the same target.
			register("pricing-ready-a", "paid", 0)
			register("pricing-ready-b", "paid", 0)
			adapter.checked = nil
			busy := true
			rt.concurrencyAdmitter = ConcurrencyAdmitterFunc(func(_ context.Context, req ConcurrencyAdmissionRequest) (ConcurrencyAdmissionResult, error) {
				if busy {
					busy = false
					return ConcurrencyAdmissionResult{}, weightedDispatchIneligibleError{}
				}
				return ConcurrencyAdmissionResult{CredentialID: req.CredentialID, Model: req.Model}, nil
			})
			got, errRetry := rt.DispatchForAPIKey(t.Context(), alias+"(high)", nil, "client")
			if errRetry != nil || got == nil || busy || !reflect.DeepEqual(adapter.checked, []string{"codex/unpriced", "codex/paid"}) {
				t.Fatalf("err=%v checked=%v busy=%v", errRetry, adapter.checked, busy)
			}
		})
	}
}

func TestDispatchPricingRetryRounds(t *testing.T) {
	for _, selector := range []coreauth.Selector{&coreauth.FillFirstSelector{}, &coreauth.WeightedRoundRobinSelector{}} {
		t.Run(fmt.Sprintf("%T", selector), func(t *testing.T) {
			ctx := t.Context()
			manager := coreauth.NewManager(nil, selector, nil)
			manager.SetConfig(&config.Config{RequestRetry: 1})
			adapter := &pricingDispatchAdapter{allow: "codex/paid"}
			rt := &Runtime{coreManager: manager, clusterAdapter: adapter}
			const alias = "pricing-retry"
			register := func(id, model, priority string, retry int) {
				t.Helper()
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: alias}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				auth := &coreauth.Auth{
					ID: id, Provider: "codex", Status: coreauth.StatusActive,
					Attributes: map[string]string{"auth_kind": "apikey", "priority": priority},
					Metadata: map[string]any{
						"request_retry":      retry,
						"home_config_models": []map[string]any{{"id": alias, "name": model, "user_defined": true}},
					},
				}
				if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			register("pricing-first", "paid", "10", 0)
			register("pricing-unpriced", "unpriced", "0", 5)
			t.Run("retry-budget", func(t *testing.T) {
				got, err := rt.DispatchForAPIKey(ctx, alias, nil, "client")
				if err != nil || got == nil || got.AuthID != "pricing-first" || got.RequestRetry != 0 {
					t.Fatalf("dispatch=%+v err=%v, want priced credential with no retries", got, err)
				}
			})
			t.Run("budget-lookup-error", func(t *testing.T) {
				adapter.errTarget = "codex/unpriced"
				adapter.err = errors.New("retry budget pricing failed")
				t.Cleanup(func() { adapter.err = nil })
				got, err := rt.DispatchForAPIKey(ctx, alias, nil, "client")
				if got != nil || !errors.Is(err, adapter.err) {
					t.Fatalf("dispatch=%+v err=%v, want pricing lookup failure", got, err)
				}
			})
			register("pricing-next", "paid", "5", 1)
			t.Run("priced-aggregate", func(t *testing.T) {
				// An attempted credential still contributes to the next round's budget.
				got, err := rt.DispatchForAPIKeyWithConcurrency(ctx, alias, nil, "client", "", []string{"pricing-next"}, "", DispatchConcurrencyContext{RetryRoundPresent: true})
				if err != nil || got == nil || got.AuthID != "pricing-first" || got.RequestRetry != 1 {
					t.Fatalf("dispatch=%+v err=%v, want maximum priced budget of one retry", got, err)
				}
			})
			excluded := []string{"pricing-first", "pricing-next"}
			t.Run("priced-next-round", func(t *testing.T) {
				got, err := rt.DispatchForAPIKeyWithConcurrency(ctx, alias, nil, "client", "", excluded, "", DispatchConcurrencyContext{RetryRoundPresent: true})
				var unavailable *coreauth.Error
				if got != nil || !errors.As(err, &unavailable) || unavailable.Code != "auth_unavailable" {
					t.Fatalf("dispatch=%+v err=%v, want auth_unavailable", got, err)
				}
				next, errNext := rt.DispatchForAPIKeyWithConcurrency(ctx, alias, nil, "client", "", nil, "", DispatchConcurrencyContext{RetryRound: 1})
				if errNext != nil || next == nil || next.AuthID != "pricing-next" || next.RequestRetry != 1 {
					t.Fatalf("next dispatch=%+v err=%v, want pricing-next with one retry", next, errNext)
				}
			})
			t.Run("exhausted-priced-retries", func(t *testing.T) {
				got, err := rt.DispatchForAPIKeyWithConcurrency(ctx, alias, nil, "client", "", excluded, "", DispatchConcurrencyContext{RetryRound: 1})
				var denied *coreauth.Error
				if got != nil || !errors.As(err, &denied) || denied.Code != homeerrors.TypeModelNotFound {
					t.Fatalf("dispatch=%+v err=%v, want no priced route", got, err)
				}
			})
		})
	}
}

func TestDispatchForAPIKeyChecksEachUpstreamPrice(t *testing.T) {
	ctx := t.Context()
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	adapter := &pricingDispatchAdapter{}
	rt := &Runtime{coreManager: manager, clusterAdapter: adapter}
	const alias = "pricing-friendly"
	manager.SetOAuthModelAlias(map[string][]config.OAuthModelAlias{
		"claude": {{Name: "model-a", Alias: alias}},
		"codex":  {{Name: "model-b", Alias: alias}},
	})
	for _, provider := range []string{"claude", "codex"} {
		id := "pricing-" + provider
		registry.GetGlobalRegistry().RegisterClient(id, provider, []*registry.ModelInfo{{ID: alias}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		attrs := map[string]string{"auth_kind": "oauth"}
		if provider == "claude" {
			// Force the unpriced route first regardless of provider iteration order.
			attrs["priority"] = "10"
		}
		if _, errRegister := manager.Register(ctx, &coreauth.Auth{ID: id, Provider: provider, Status: coreauth.StatusActive, Attributes: attrs}); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	adapter.allow = "codex/model-b"
	got, err := rt.DispatchForAPIKey(ctx, alias+"(high)", nil, "client")
	if err != nil || got == nil || got.Provider != "codex" || !reflect.DeepEqual(adapter.checked, []string{"claude/model-a", "codex/model-b"}) || adapter.requestedModel != alias {
		t.Fatalf("dispatch=%+v err=%v checked=%v access=%s", got, err, adapter.checked, adapter.requestedModel)
	}
	adapter.allow = "codex/original"
	got, err = rt.DispatchForAPIKeyWithConcurrency(ctx, alias, nil, "client", "", nil, "", DispatchConcurrencyContext{RequestedModel: "original"})
	if err != nil || got == nil || got.Provider != "codex" {
		t.Fatalf("original alias price: dispatch=%+v err=%v", got, err)
	}

	// A subsequent unpriced fallback must not hide the priced route's retry hint.
	adapter.allow = "claude/model-a"
	rt.concurrencyAdmitter = ConcurrencyAdmitterFunc(func(context.Context, ConcurrencyAdmissionRequest) (ConcurrencyAdmissionResult, error) {
		return ConcurrencyAdmissionResult{}, weightedDispatchIneligibleError{}
	})
	got, err = rt.DispatchForAPIKey(ctx, alias, nil, "client")
	if got != nil || concurrencyAdmissionErrorType(err) != "credential_concurrency_exceeded" {
		t.Fatalf("busy priced route: dispatch=%+v err=%v", got, err)
	}
	adapter.checked = nil
	adapter.err = errors.New("price lookup failed")
	got, err = rt.DispatchForAPIKey(ctx, alias, nil, "client")
	if got != nil || !errors.Is(err, adapter.err) || len(adapter.checked) != 1 {
		t.Fatalf("lookup failure: dispatch=%+v err=%v checked=%v", got, err, adapter.checked)
	}
}

func TestAdmitLocalExecutorPricesRegisteredModel(t *testing.T) {
	adapter := &pricingDispatchAdapter{allow: "plugin/team/native"}
	rt := &Runtime{clusterAdapter: adapter}
	route := LocalExecutorRoute{Plugin: "plugin", Model: registry.ModelInfo{SourceModelID: "team/native"}}
	const public = "acp/team/native"
	allowed, err := rt.AdmitLocalExecutor(t.Context(), "client", public, route)
	if err != nil || !allowed || adapter.requestedModel != public {
		t.Fatalf("registered model: allowed=%v err=%v access=%s", allowed, err, adapter.requestedModel)
	}
	adapter.allow = "plugin/" + public
	allowed, err = rt.AdmitLocalExecutor(t.Context(), "client", public, route)
	if err != nil || !allowed {
		t.Fatalf("public price only: allowed=%v err=%v", allowed, err)
	}
	adapter.allow = ""
	allowed, err = rt.AdmitLocalExecutor(t.Context(), "client", public, route)
	var denied *coreauth.Error
	if allowed || !errors.As(err, &denied) || denied.Code != homeerrors.TypeModelNotFound {
		t.Fatalf("unpriced: allowed=%v err=%v", allowed, err)
	}
}

func TestDispatchForAPIKeyAppliesModelSpecificAuthIDs(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	modelID := "gpt-test-model"
	for _, authID := range []string{"auth-a", "auth-b"} {
		registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID, Object: "model", Type: "openai"}})
		auth := &coreauth.Auth{ID: authID, Provider: "codex", Status: coreauth.StatusActive}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", authID, errRegister)
		}
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(authID)
		})
	}

	adapter := &modelChannelDispatchTestAdapter{
		allowedAuthIDs:  []string{"auth-b"},
		allowedModelIDs: []string{modelID},
	}
	runtime := &Runtime{coreManager: manager, clusterAdapter: adapter}
	result, errDispatch := runtime.DispatchForAPIKey(context.Background(), modelID+"(high)", nil, "client-key")
	if errDispatch != nil {
		t.Fatalf("DispatchForAPIKey() error = %v", errDispatch)
	}
	if result == nil || result.AuthID != "auth-b" {
		t.Fatalf("DispatchForAPIKey() auth = %#v, want auth-b", result)
	}
	if adapter.requestedModel != modelID {
		t.Fatalf("policy model = %q, want %q", adapter.requestedModel, modelID)
	}
	if !reflect.DeepEqual(adapter.allowedAuthIDs, []string{"auth-b"}) {
		t.Fatalf("adapter allowed auth IDs mutated: %v", adapter.allowedAuthIDs)
	}
}

func TestDispatchForAPIKeyFailsClosedForEmptyModelChannel(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	modelID := "gpt-empty-model"
	authID := "auth-empty"
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID, Object: "model", Type: "openai"}})
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{ID: authID, Provider: "codex", Status: coreauth.StatusActive}); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})

	adapter := &modelChannelDispatchTestAdapter{
		allowedAuthIDs:  []string{},
		allowedModelIDs: []string{modelID},
	}
	runtime := &Runtime{coreManager: manager, clusterAdapter: adapter}
	result, errDispatch := runtime.DispatchForAPIKey(context.Background(), modelID, nil, "client-key")
	if errDispatch == nil {
		t.Fatalf("DispatchForAPIKey() result = %#v, want error", result)
	}
	if result != nil {
		t.Fatalf("DispatchForAPIKey() result = %#v, want nil", result)
	}
}

func TestDispatchForAPIKeyIntersectsPinnedAuthWithChannel(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	modelID := "gpt-pinned-model"
	for _, authID := range []string{"auth-a", "auth-b"} {
		registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelID, Object: "model", Type: "openai"}})
		if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{ID: authID, Provider: "codex", Status: coreauth.StatusActive}); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", authID, errRegister)
		}
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}

	adapter := &modelChannelDispatchTestAdapter{
		allowedAuthIDs:  []string{"auth-b"},
		allowedModelIDs: []string{modelID},
	}
	runtime := &Runtime{coreManager: manager, clusterAdapter: adapter}
	result, errDispatch := runtime.dispatchForAPIKey(context.Background(), modelID, nil, "client-key", "", nil, "auth-b", DispatchConcurrencyContext{})
	if errDispatch != nil || result == nil || result.AuthID != "auth-b" {
		t.Fatalf("allowed pinned dispatch = (%#v, %v), want auth-b", result, errDispatch)
	}

	result, errDispatch = runtime.dispatchForAPIKey(context.Background(), modelID, nil, "client-key", "", nil, "auth-a", DispatchConcurrencyContext{})
	if errDispatch == nil || result != nil {
		t.Fatalf("channel-disallowed pinned dispatch = (%#v, %v), want fail-closed error", result, errDispatch)
	}
}
