package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type matchedPluginRefresher struct {
	refreshTestPluginRefresher
	provider string
}

func (p matchedPluginRefresher) CanRefreshAuth(a *sdk.Auth) bool {
	return a.Provider == p.provider
}

func TestPluginRenewalWithoutNativeGrant(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now().UTC()
			m := NewManager(nil, nil, nil)
			t.Cleanup(m.Shutdown)
			full := &Auth{
				ID: "plugin", Provider: provider, Status: StatusActive,
				Attributes: map[string]string{sdk.AttributePluginOwned: "true", sdk.AttributeAuthKind: AuthKindOAuth},
				Metadata: map[string]any{
					"access_token": "old", "expired": now.Add(-time.Hour).Format(time.RFC3339),
					"session_cookie": "grant", "refresh_interval_seconds": 60,
				},
			}
			calls := 0
			refresh := refreshTestPluginRefresher(func(_ context.Context, target *Auth) (*Auth, bool, error) {
				calls++
				if target.Metadata["session_cookie"] != "grant" {
					t.Fatal("plugin did not receive the full credential")
				}
				target.Metadata["access_token"] = "new"
				target.Metadata["expired"] = now.Add(time.Hour).Format(time.RFC3339)
				return target, true, nil
			})
			m.SetPluginAuthRefresher(matchedPluginRefresher{refresh, "other"})
			if _, ok := m.nextRefreshCheckAt(now, full, time.Minute); ok || m.ShouldRefreshCredential(full, now) {
				t.Fatal("unmatched plugin enabled automatic renewal")
			}
			m.SetPluginAuthRefresher(matchedPluginRefresher{refresh, provider})
			native := full.Clone()
			delete(native.Attributes, sdk.AttributePluginOwned)
			if _, ok := m.nextRefreshCheckAt(now, native, time.Minute); ok || m.ShouldRefreshCredential(native, now) {
				t.Fatal("plugin enabled automatic renewal for a native credential")
			}
			index := full.Clone()
			index.Metadata = full.SchedulingMetadata()
			index.RuntimeProjection = true
			if _, err := m.Register(t.Context(), index); err != nil {
				t.Fatal(err)
			}
			m.SetFullAuthResolver(&autoRefreshTestResolver{auth: full})
			loop := newAuthAutoRefreshLoop(m, time.Minute, 1)
			loop.rebuild(now)
			if due, ok := loop.peek(); !ok || due.After(now) || !m.ShouldRefreshCredential(full, now) || calls != 0 {
				t.Fatalf("expected due plugin renewal without execution: scheduled=%t due=%v calls=%d", ok, due, calls)
			}
			loop.handleDueAuth(t.Context(), now, index.ID)
			select {
			case id := <-loop.jobs:
				m.refreshAuth(t.Context(), id)
			default:
				t.Fatal("plugin renewal was not queued")
			}
			if calls != 1 {
				t.Fatalf("plugin renewals = %d, want 1", calls)
			}
		})
	}
}

func TestCredentialRefreshFollowsSDKAccessDecision(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tt := range []struct {
		name                       string
		failure                    string
		expiry                     time.Duration
		rejected, terminal, retain bool
	}{
		{name: "working token with rejected grant", failure: "invalid_grant", expiry: 2 * time.Hour, terminal: true, retain: true},
		{name: "working token with outage", failure: "connection refused", expiry: 2 * time.Hour, retain: true},
		{name: "outage capped by expiry", failure: "connection refused", expiry: time.Minute, retain: true},
		{name: "rejected access and grant", failure: "invalid_grant", expiry: 2 * time.Hour, rejected: true, terminal: true},
		{name: "expired token", failure: "connection refused", expiry: -time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{
				"refresh_token": "grant", "access_token": "access", "expired": now.Add(tt.expiry).Format(time.RFC3339),
			}}
			if tt.rejected {
				a.LastError = &Error{Code: "unauthorized", HTTPStatus: http.StatusUnauthorized}
				a.Unavailable = true
				a.Status = StatusError
			}
			view := a.policyCredential()
			err := errors.New(tt.failure)
			decision := sdk.ApplyCredentialRefreshFailure(view, err, now, sdk.RefreshFailureOptions{Force: true, ActiveAccessRejected: tt.rejected})
			failure := ApplyRefreshFailureState(a, builtInRefreshError("codex", "provider_refresh", err), now)
			if decision.RetainAccess != tt.retain || failure == nil || a.Disabled || a.Unavailable == tt.retain || !a.NextRefreshAfter.Equal(view.NextRefreshAfter) || a.policyCredential().RequiresSignIn != tt.terminal {
				t.Fatalf("refresh state differs from SDK: retained=%t disabled=%t unavailable=%t retry=%v sdk retry=%v", decision.RetainAccess, a.Disabled, a.Unavailable, a.NextRefreshAfter, view.NextRefreshAfter)
			}
			if tt.terminal && tt.retain {
				if a.LastError != nil || !a.NextRefreshAfter.Equal(now.Add(tt.expiry)) || a.Renewal.RejectedOuter == "grant" || a.Renewal.RejectedOuter == "" {
					t.Fatal("grant rejection was exposed as execution failure or persisted without fingerprint")
				}
				a.Metadata["refresh_token"] = "replacement"
				if a.policyCredential().RequiresSignIn || RefreshRetryBackoffOpen(a, now) {
					t.Fatal("replaced grant inherited a rejection")
				}
			}
		})
	}
}

func TestRejectedGrantRecheckedAtExpiryWithoutAcquisition(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(time.Hour)
	for _, useSIWC := range []bool{false, true} {
		name := "outer"
		if useSIWC {
			name = "siwc"
		}
		t.Run(name, func(t *testing.T) {
			fields := map[string]any{"access_token": "access", "refresh_token": "rejected", "expired": expires.Format(time.RFC3339)}
			metadata := fields
			if useSIWC {
				fields["client_id"] = "client"
				metadata = map[string]any{"use_siwc": true, "siwc": fields}
			}
			a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: metadata}
			ApplyRefreshFailureState(a, errors.New("invalid_grant"), now)
			if next, _ := nextRefreshCheckAt(now, a, time.Minute); !next.Equal(expires) {
				t.Fatalf("check = %v, want expiry %v", next, expires)
			}
			if !a.policyCredential().AllRefreshGrantsRejected() || a.Unavailable {
				t.Fatal("rejection lost or current access prematurely blocked")
			}
			fields["expired"] = now.Add(-time.Minute).Format(time.RFC3339)
			a.NextRefreshAfter = now.Add(-time.Minute)
			updated, err := refreshCredential(t.Context(), nil, a.Clone(), refreshTestRoundTripper(func(*http.Request) (*http.Response, error) {
				t.Fatal("reused rejected grant")
				return nil, errors.New("unexpected grant submission")
			}))
			if updated != nil || err == nil {
				t.Fatal("expected terminal grant result")
			}
			ApplyRefreshFailureState(a, err, now)
			if _, scheduled := nextRefreshCheckAt(now, a, time.Minute); !a.Unavailable || !RefreshBlocksDispatch(a) || scheduled {
				t.Fatal("expired credential did not stop dispatch and scheduled refresh")
			}
		})
	}
}

func TestLocalRefreshMergesUnversionedEdits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
		failure error
	}{
		{name: "success after sign-in", replace: true},
		{name: "failure after sign-in", replace: true, failure: errors.New("invalid_grant")},
		{name: "success after settings change"},
		{name: "failure after settings change", failure: errors.New("temporary outage")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			a := &Auth{ID: t.Name(), Index: t.Name(), Provider: "plugin-refresh-test", Status: StatusActive,
				Metadata: map[string]any{"access_token": "same", "refresh_token": "original"}}
			if _, err := m.Register(WithSkipPersist(t.Context()), a); err != nil {
				t.Fatal(err)
			}
			m.SetPluginAuthRefresher(refreshTestPluginRefresher(func(ctx context.Context, target *Auth) (*Auth, bool, error) {
				current := target.Clone()
				current.Label = "edited"
				current.ProxyURL = "http://proxy.test"
				current.Metadata["weight"] = 7
				if tc.replace {
					current.Metadata["refresh_token"] = "replacement"
				}
				if _, err := m.Update(WithSkipPersist(ctx), current); err != nil {
					t.Fatal(err)
				}
				target.Metadata["access_token"] = "refreshed"
				return target, true, tc.failure
			}))
			_, err := m.RefreshNowObserved(t.Context(), a.Index, AccessTokenSHA256(a))
			if (err != nil) != (tc.replace || tc.failure != nil) {
				t.Fatalf("unexpected refresh result: %v", err)
			}
			got, ok := m.GetByID(a.ID)
			if !ok || got.Label != "edited" || got.ProxyURL != "http://proxy.test" || got.Metadata["weight"] != 7 {
				t.Fatal("local refresh overwrote concurrent settings")
			}
			switch {
			case tc.replace:
				if got.Metadata["refresh_token"] != "replacement" || got.Metadata["access_token"] != "same" ||
					got.Disabled || got.Unavailable || got.LastRefreshError != nil || !got.LastRefreshedAt.IsZero() {
					t.Fatal("local refresh overwrote a concurrent sign-in")
				}
			case tc.failure != nil:
				if got.LastRefreshError == nil || got.Metadata["access_token"] != "same" || !got.LastRefreshedAt.IsZero() {
					t.Fatal("failed refresh did not preserve the original grant and record the error")
				}
			default:
				if got.Metadata["access_token"] != "refreshed" || got.LastRefreshedAt.IsZero() {
					t.Fatal("successful rotation was lost alongside the settings update")
				}
			}
		})
	}
}

type refreshContextStore struct{ nonVersionedUpdateStore }

func (s *refreshContextStore) Save(ctx context.Context, auth *Auth) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, bounded := ctx.Deadline(); !bounded {
		return "", errors.New("missing refresh save deadline")
	}
	return s.nonVersionedUpdateStore.Save(ctx, auth)
}

func TestLocalRefreshPersistsRotationAfterCallerCancellation(t *testing.T) {
	for _, mode := range []string{"manual", "automatic"} {
		t.Run(mode, func(t *testing.T) {
			store := &refreshContextStore{}
			manager := NewManager(store, nil, nil)
			t.Cleanup(manager.Shutdown)
			a := &Auth{ID: t.Name(), Index: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{
				"access_token": "expired", "refresh_token": "original", "expired": time.Now().Add(-time.Hour).Format(time.RFC3339),
			}}
			if _, err := manager.Register(WithSkipPersist(t.Context()), a); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			manager.SetPluginAuthRefresher(refreshTestPluginRefresher(func(_ context.Context, target *Auth) (*Auth, bool, error) {
				target.Metadata["refresh_token"] = "rotated"
				target.Metadata["access_token"] = "current"
				target.Metadata["expired"] = time.Now().Add(7 * 24 * time.Hour).Format(time.RFC3339)
				cancel()
				return target, true, nil
			}))
			if mode == "manual" {
				if _, err := manager.RefreshNow(ctx, a.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				manager.refreshAuth(ctx, a.ID)
			}
			stored, calls := store.snapshot()
			if calls != 1 || stored == nil || stored.Metadata["refresh_token"] != "rotated" {
				t.Fatalf("completed rotation lost after cancellation, saves = %d", calls)
			}
		})
	}
}
