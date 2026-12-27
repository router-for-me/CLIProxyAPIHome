package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"gopkg.in/yaml.v3"
)

type refreshLeadCounter struct{ calls int }

func (c *refreshLeadCounter) RefreshLead() *time.Duration {
	c.calls++
	return nil
}

func TestPreferredRefreshIntervalSkipsProviderLookup(t *testing.T) {
	now := time.Now().UTC()
	runtime := &refreshLeadCounter{}
	a := &Auth{ID: t.Name(), Provider: "custom", LastRefreshedAt: now, Runtime: runtime,
		Metadata: map[string]any{"email": "fixture@example.com", "refresh_interval_seconds": 900}}
	manager := NewManager(nil, nil, nil)
	due := now.Add(15 * time.Minute)
	next, ok := manager.nextRefreshCheckAt(now, a, time.Minute)
	if !ok || !next.Equal(due) || manager.ShouldRefreshCredential(a, now) || !manager.ShouldRefreshCredential(a, due) {
		t.Fatalf("explicit interval was not applied: next=%v scheduled=%t", next, ok)
	}
	if runtime.calls != 0 {
		t.Fatalf("provider lead consulted %d times", runtime.calls)
	}
}

func TestLazyRefreshRetriesBlockedCredentialAfterBackoff(t *testing.T) {
	now := time.Now().UTC()
	failedAt := now.Add(-time.Hour)
	a := newHomeTestAntigravityAuthForTOSSkip(t.Name(), failedAt)
	var cfg internalconfig.Config
	if errUnmarshal := yaml.Unmarshal([]byte("config-version: 8\noauth:\n  providers:\n    antigravity:\n      refresh-mode: lazy\n"), &cfg); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	manager := NewManager(nil, nil, nil)
	t.Cleanup(manager.Shutdown)
	manager.SetConfig(&cfg)
	if _, scheduled := manager.nextRefreshCheckAt(now, a, time.Minute); scheduled {
		t.Fatal("lazy mode scheduled routine refresh for an expired token")
	}

	ApplyRefreshFailureState(a, errors.New("temporary token endpoint outage"), failedAt)
	due := a.NextRefreshAfter
	if !RefreshBlocksDispatch(a) || !manager.ShouldRefreshCredential(a, now) {
		t.Fatal("fixture must be refresh-blocked and due after backoff")
	}
	beforeDue := due.Add(-time.Nanosecond)
	if next, scheduled := manager.nextRefreshCheckAt(beforeDue, a, time.Minute); !scheduled || !next.Equal(due) {
		t.Fatalf("failed lazy refresh schedule = (%v, %t), want backoff deadline %v", next, scheduled, due)
	}
	if manager.ShouldRefreshCredential(a, beforeDue) {
		t.Fatal("lazy recovery bypassed refresh backoff")
	}
	if next, scheduled := manager.nextRefreshCheckAt(due, a, time.Minute); !scheduled || !next.Equal(due) {
		t.Fatalf("failed lazy refresh has no recovery at backoff expiry: (%v, %t)", next, scheduled)
	}
	if _, errRegister := manager.Register(WithSkipPersist(t.Context()), a); errRegister != nil {
		t.Fatal(errRegister)
	}
	calls := 0
	manager.SetAutoRefreshHandler(func(ctx context.Context, selected *Auth) error {
		calls++
		selected.Metadata["access_token"] = "refreshed-access-token"
		selected.Metadata["expired"] = now.Add(time.Hour).Format(time.RFC3339Nano)
		ApplyRefreshSuccessState(selected, now)
		_, errUpdate := manager.Update(ctx, selected)
		return errUpdate
	})
	loop := newAuthAutoRefreshLoop(manager, time.Minute, 1)
	loop.rebuild(failedAt)
	loop.handleDue(t.Context(), beforeDue)
	if len(loop.jobs) != 0 {
		t.Fatal("refresh was enqueued before backoff expiry")
	}
	loop.handleDue(t.Context(), due)
	select {
	case authID := <-loop.jobs:
		resolved := manager.refreshAuth(t.Context(), authID)
		loop.rescheduleAfterRefresh(now, authID, resolved)
	default:
		t.Fatal("refresh was not enqueued after backoff expiry")
	}
	if calls != 1 {
		t.Fatalf("recovery refresh calls = %d, want 1", calls)
	}
	recovered, ok := manager.GetByID(a.ID)
	if !ok || RefreshBlocksDispatch(recovered) || recovered.LastRefreshError != nil {
		t.Fatal("successful retry did not clear the refresh block")
	}
	if _, scheduled := manager.nextRefreshCheckAt(now, recovered, time.Minute); scheduled || len(loop.index) != 0 {
		t.Fatal("successful recovery enabled routine proactive refresh in lazy mode")
	}
}

func TestAntigravityRefreshModeAndLeadFromSDK(t *testing.T) {
	expiry := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	now := expiry.Add(-15 * time.Minute)
	a := newHomeTestAntigravityAuthForTOSSkip("refresh-policy", now)
	a.Metadata["expired"] = expiry.Format(time.RFC3339)
	manager := NewManager(nil, nil, nil)
	for _, mode := range []string{"lazy", "proactive"} {
		t.Run(mode, func(t *testing.T) {
			var cfg internalconfig.Config
			if err := yaml.Unmarshal([]byte("config-version: 8\noauth:\n  providers:\n    antigravity:\n      refresh-mode: "+mode+"\n      refresh-lead: 7m\n"), &cfg); err != nil {
				t.Fatal(err)
			}
			manager.SetConfig(&cfg)
			due := expiry.Add(-7 * time.Minute)
			next, scheduled := manager.nextRefreshCheckAt(now, a, time.Minute)
			if mode == "lazy" && scheduled || mode == "proactive" && (!scheduled || !next.Equal(due)) {
				t.Fatalf("background check for %s: %v, scheduled %t", mode, next, scheduled)
			}
			if manager.ShouldRefreshCredential(a, due.Add(-time.Second)) || !manager.ShouldRefreshCredential(a, due) {
				t.Fatalf("on-demand refresh did not switch at %v", due)
			}
		})
	}
}

type autoRefreshTestResolver struct {
	auth  *Auth
	err   error
	calls int
}

func (r *autoRefreshTestResolver) GetFullAuth(_ context.Context, uuid string) (*Auth, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	if r.auth == nil || r.auth.ID != uuid {
		return nil, ErrFullAuthNotFound
	}
	return r.auth.Clone(), nil
}

func TestNextRefreshCheckAtExcludesIneligibleAuths(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		auth *Auth
	}{
		{
			name: "API key",
			auth: &Auth{
				Provider:   "codex",
				Status:     StatusActive,
				Attributes: map[string]string{"auth_kind": "api_key", "api_key": "test-key"},
			},
		},
		{
			name: "disabled OAuth flag",
			auth: &Auth{
				Provider:   "codex",
				Status:     StatusActive,
				Disabled:   true,
				Attributes: map[string]string{"auth_kind": "oauth"},
			},
		},
		{
			name: "disabled OAuth status",
			auth: &Auth{
				Provider:   "codex",
				Status:     StatusDisabled,
				Attributes: map[string]string{"auth_kind": "oauth"},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if next, ok := nextRefreshCheckAt(now, test.auth, 15*time.Minute); ok || !next.IsZero() {
				t.Fatalf("nextRefreshCheckAt() = (%v, %t), want zero, false", next, ok)
			}
		})
	}
}

func TestNextRefreshCheckAtUsesProviderExpiryLead(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		provider string
		lead     time.Duration
		expiry   time.Time
		want     time.Time
		wantDue  bool
	}{
		{name: "Claude", provider: "claude", lead: 4 * time.Hour, expiry: now.Add(10 * 24 * time.Hour), want: now.Add(10*24*time.Hour - 4*time.Hour)},
		{name: "Antigravity", provider: "antigravity", lead: 30 * time.Minute, expiry: now.Add(10 * 24 * time.Hour), want: now.Add(10*24*time.Hour - 30*time.Minute)},
		{name: "Kimi", provider: "kimi", lead: 5 * time.Minute, expiry: now.Add(10 * 24 * time.Hour), want: now.Add(10*24*time.Hour - 5*time.Minute)},
		{name: "xAI", provider: "xai", lead: 5 * time.Minute, expiry: now.Add(10 * 24 * time.Hour), want: now.Add(10*24*time.Hour - 5*time.Minute)},
		{name: "boundary is due", provider: "xai", lead: 5 * time.Minute, expiry: now.Add(5 * time.Minute), want: now, wantDue: true},
	}
	manager := NewManager(nil, nil, nil)

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			auth := &Auth{
				Provider: test.provider,
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "test-access",
					"refresh_token": "test-refresh",
					"expires_at":    test.expiry.Format(time.RFC3339Nano),
				},
			}
			next, ok := nextRefreshCheckAt(now, auth, 15*time.Minute)
			if !ok || !next.Equal(test.want) {
				t.Fatalf("nextRefreshCheckAt() = (%v, %t), want %v, true", next, ok, test.want)
			}
			if gotDue := manager.ShouldRefreshCredential(auth, now); gotDue != test.wantDue {
				t.Fatalf("ShouldRefreshCredential() = %t, want %t", gotDue, test.wantDue)
			}
			if gotLead := sdk.ProviderRefreshLead(test.provider, nil); gotLead == nil || *gotLead != test.lead {
				t.Fatalf("ProviderRefreshLead() = %v, want %v", gotLead, test.lead)
			}
		})
	}
}

func TestNextRefreshCheckAtUsesRelativeAntigravityExpiry(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	issuedAt := now.Add(-15 * time.Minute)
	auth := &Auth{
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "test-access",
			"refresh_token": "test-refresh",
			"expires_in":    3600,
			"timestamp":     int(issuedAt.UnixMilli()),
		},
	}

	next, ok := nextRefreshCheckAt(now, auth, 15*time.Minute)
	want := issuedAt.Add(time.Hour - *sdk.ProviderRefreshLead("antigravity", nil))
	if !ok || !next.Equal(want) {
		t.Fatalf("nextRefreshCheckAt() = (%v, %t), want %v, true", next, ok, want)
	}
	if manager := NewManager(nil, nil, nil); manager.ShouldRefreshCredential(auth, now) {
		t.Fatal("ShouldRefreshCredential() = true before the relative expiry refresh lead")
	}
}

func TestBuiltInRefreshWithoutExpiryPolicy(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	interval := 15 * time.Minute
	tests := []struct {
		name    string
		auth    *Auth
		want    time.Time
		wantDue bool
	}{
		{
			name: "missing access token refreshes immediately",
			auth: &Auth{
				Provider: "kimi",
				Status:   StatusActive,
				Metadata: map[string]any{"refresh_token": "test-refresh"},
			},
			want:    now,
			wantDue: true,
		},
		{
			name: "unknown Kimi expiry is rechecked without using lead as lifetime",
			auth: &Auth{
				Provider:        "kimi",
				Status:          StatusActive,
				LastRefreshedAt: now.Add(-24 * time.Hour),
				Metadata: map[string]any{
					"access_token":  "test-access",
					"refresh_token": "test-refresh",
				},
			},
			want: now.Add(interval),
		},
		{
			name: "explicit interval remains authoritative",
			auth: &Auth{
				Provider:        "kimi",
				Status:          StatusActive,
				LastRefreshedAt: now.Add(-30 * time.Minute),
				Attributes:      map[string]string{"refresh_interval_seconds": "1h"},
				Metadata: map[string]any{
					"access_token":  "test-access",
					"refresh_token": "test-refresh",
				},
			},
			want: now.Add(30 * time.Minute),
		},
		{
			name: "minimal OAuth remains initially due",
			auth: &Auth{
				Provider:   "kimi",
				Status:     StatusActive,
				Attributes: map[string]string{"auth_kind": "oauth"},
			},
			want:    now,
			wantDue: true,
		},
	}
	manager := NewManager(nil, nil, nil)

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			next, ok := nextRefreshCheckAt(now, test.auth, interval)
			if !ok || !next.Equal(test.want) {
				t.Fatalf("nextRefreshCheckAt() = (%v, %t), want %v, true", next, ok, test.want)
			}
			if gotDue := manager.ShouldRefreshCredential(test.auth, now); gotDue != test.wantDue {
				t.Fatalf("ShouldRefreshCredential() = %t, want %t", gotDue, test.wantDue)
			}
		})
	}
}

func TestRefreshScheduleHonorsRefreshBackoff(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		backoff time.Duration
	}{
		{name: "pending", backoff: refreshPendingBackoff},
		{name: "ineffective refresh", backoff: refreshIneffectiveBackoff},
		{name: "transient failure", backoff: refreshFailureBackoff},
		{name: "cluster lease", backoff: 5 * time.Minute},
	}
	manager := NewManager(nil, nil, nil)

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			auth := &Auth{
				Provider:         "codex",
				Status:           StatusActive,
				NextRefreshAfter: now.Add(test.backoff),
				Metadata: map[string]any{
					"access_token":  "test-access",
					"refresh_token": "test-refresh",
					"expires_at":    now.Format(time.RFC3339Nano),
				},
			}
			next, ok := nextRefreshCheckAt(now, auth, 15*time.Minute)
			if !ok || !next.Equal(auth.NextRefreshAfter) {
				t.Fatalf("nextRefreshCheckAt() = (%v, %t), want %v, true", next, ok, auth.NextRefreshAfter)
			}
			if manager.ShouldRefreshCredential(auth, now) {
				t.Fatal("ShouldRefreshCredential() = true during refresh backoff")
			}
		})
	}
}

func TestAutoRefreshReschedulesResolvedFullAuth(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Millisecond)
	expiry := start.Add(7 * 24 * time.Hour)
	minimal := &Auth{
		ID:           "resolved-not-due",
		Index:        "resolved-not-due",
		StateVersion: 7,
		Provider:     "codex",
		Status:       StatusActive,
		Attributes:   map[string]string{"auth_kind": "oauth"},
	}
	full := minimal.Clone()
	full.Metadata = map[string]any{
		"access_token":  "test-access",
		"refresh_token": "test-refresh",
		"expires_at":    expiry.Format(time.RFC3339Nano),
	}
	minimal.Metadata = full.SchedulingMetadata()

	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(context.Background(), minimal); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	resolver := &autoRefreshTestResolver{auth: full}
	manager.SetFullAuthResolver(resolver)
	providerCalls := 0
	manager.SetAutoRefreshHandler(func(context.Context, *Auth) error {
		providerCalls++
		return nil
	})
	loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)

	loop.handleDueAuth(context.Background(), start, minimal.ID)
	authID := <-loop.jobs
	resolved := manager.refreshAuth(context.Background(), authID)
	loop.rescheduleAfterRefresh(start.Add(time.Second), authID, resolved)

	if resolver.calls != 1 {
		t.Fatalf("full auth resolver calls = %d, want 1", resolver.calls)
	}
	if providerCalls != 0 {
		t.Fatalf("provider refresh calls = %d, want 0", providerCalls)
	}
	want := expiry.Add(-*sdk.ProviderRefreshLead("codex", nil))
	item := loop.index[minimal.ID]
	if item == nil || !item.next.Equal(want) {
		t.Fatalf("scheduled refresh = %#v, want %v", item, want)
	}
	select {
	case <-loop.wakeCh:
	default:
		t.Fatal("resolved schedule did not wake the timer loop")
	}
	loop.queueReschedule(minimal.ID)
	loop.applyDirty(start.Add(time.Second))
	item = loop.index[minimal.ID]
	if item == nil || !item.next.Equal(want) {
		t.Fatalf("scheduled refresh after matching dirty state = %#v, want %v", item, want)
	}
	if due := loop.popDue(start.Add(refreshPendingBackoff)); len(due) != 0 {
		t.Fatalf("due auths after pending backoff = %v, want none", due)
	}
}

func TestAutoRefreshRefreshesTrulyDueFullAuthOnce(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Millisecond)
	minimal := &Auth{
		ID:           "resolved-due",
		Index:        "resolved-due",
		StateVersion: 11,
		Provider:     "antigravity",
		Status:       StatusActive,
		Attributes:   map[string]string{"auth_kind": "oauth"},
	}
	full := minimal.Clone()
	full.Metadata = map[string]any{
		"access_token":  "test-access",
		"refresh_token": "test-refresh",
		"expires_at":    start.Add(*sdk.ProviderRefreshLead("antigravity", nil)).Format(time.RFC3339Nano),
	}

	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(context.Background(), minimal); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	resolver := &autoRefreshTestResolver{auth: full}
	manager.SetFullAuthResolver(resolver)
	providerCalls := 0
	refreshedExpiry := start.Add(time.Hour)
	manager.SetAutoRefreshHandler(func(ctx context.Context, selected *Auth) error {
		providerCalls++
		updated := selected.Clone()
		updated.Metadata["access_token"] = "refreshed-access"
		updated.Metadata["expires_at"] = refreshedExpiry.Format(time.RFC3339Nano)
		_, errUpdate := manager.Update(ctx, updated)
		return errUpdate
	})
	loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)

	loop.handleDueAuth(context.Background(), start, minimal.ID)
	authID := <-loop.jobs
	resolved := manager.refreshAuth(context.Background(), authID)
	loop.rescheduleAfterRefresh(start.Add(time.Second), authID, resolved)

	if providerCalls != 1 {
		t.Fatalf("provider refresh calls = %d, want 1", providerCalls)
	}
	want := refreshedExpiry.Add(-*sdk.ProviderRefreshLead("antigravity", nil))
	item := loop.index[minimal.ID]
	if item == nil || !item.next.Equal(want) {
		t.Fatalf("scheduled refresh = %#v, want %v", item, want)
	}
	if due := loop.popDue(start.Add(refreshPendingBackoff)); len(due) != 0 {
		t.Fatalf("due auths after one minute = %v, want none", due)
	}
}

func TestResolvedRefreshScheduleRejectsStaleStateVersion(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	currentNext := now.Add(2 * time.Minute)
	current := &Auth{
		ID:               "stale-resolved",
		Index:            "stale-resolved",
		StateVersion:     2,
		Provider:         "codex",
		Status:           StatusActive,
		NextRefreshAfter: currentNext,
		Attributes:       map[string]string{"auth_kind": "oauth"},
		Metadata:         (&Auth{Provider: "codex", Metadata: map[string]any{"refresh_token": "current-refresh"}}).SchedulingMetadata(),
	}
	resolved := current.Clone()
	resolved.StateVersion = 1
	resolved.NextRefreshAfter = time.Time{}
	resolved.Metadata = map[string]any{
		"access_token":  "stale-access",
		"refresh_token": "stale-refresh",
		"expires_at":    now.Add(30 * 24 * time.Hour).Format(time.RFC3339Nano),
	}

	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(context.Background(), current); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)
	loop.rescheduleAfterRefresh(now, current.ID, resolved)

	item := loop.index[current.ID]
	if item == nil || !item.next.Equal(currentNext) {
		t.Fatalf("scheduled refresh = %#v, want current index deadline %v", item, currentNext)
	}
}

func TestDirtyRescheduleVersionOrdering(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name             string
		committedVersion int64
		dirtyVersion     int64
		wantDirty        bool
	}{
		{name: "older dirty is rejected", committedVersion: 2, dirtyVersion: 1},
		{name: "matching dirty is rejected", committedVersion: 2, dirtyVersion: 2},
		{name: "newer dirty supersedes", committedVersion: 1, dirtyVersion: 2, wantDirty: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)
			committedNext := now.Add(24 * time.Hour)
			dirtyNext := now.Add(time.Minute)

			loop.upsertAfterRefresh("version-ordering", committedNext, test.committedVersion)
			loop.upsertDirty("version-ordering", dirtyNext, test.dirtyVersion)

			want := committedNext
			if test.wantDirty {
				want = dirtyNext
			}
			item := loop.index["version-ordering"]
			if item == nil || !item.next.Equal(want) {
				t.Fatalf("scheduled refresh = %#v, want %v", item, want)
			}
		})
	}
}

func TestDirtyRescheduleSupersedesOlderResolvedStateVersion(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	current := &Auth{
		ID:           "newer-dirty-state",
		Index:        "newer-dirty-state",
		StateVersion: 1,
		Provider:     "codex",
		Status:       StatusActive,
		Attributes:   map[string]string{"auth_kind": "oauth"},
	}
	resolved := current.Clone()
	resolved.Metadata = map[string]any{
		"access_token":  "resolved-access",
		"refresh_token": "resolved-refresh",
		"expires_at":    now.Add(30 * 24 * time.Hour).Format(time.RFC3339Nano),
	}
	current.Metadata = resolved.SchedulingMetadata()

	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(context.Background(), current); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)
	loop.rescheduleAfterRefresh(now, current.ID, resolved)

	currentNext := now.Add(2 * time.Minute)
	newer := current.Clone()
	newer.StateVersion = 2
	newer.NextRefreshAfter = currentNext
	if _, errUpdate := manager.Update(context.Background(), newer); errUpdate != nil {
		t.Fatalf("Update() error = %v", errUpdate)
	}
	loop.queueReschedule(current.ID)
	loop.applyDirty(now)

	item := loop.index[current.ID]
	if item == nil || !item.next.Equal(currentNext) {
		t.Fatalf("scheduled refresh = %#v, want newer index deadline %v", item, currentNext)
	}
}

func TestAutoRefreshResolverErrorKeepsPendingBackoff(t *testing.T) {
	t.Parallel()

	start := time.Now().UTC().Truncate(time.Millisecond)
	minimal := &Auth{
		ID:           "resolver-error",
		Index:        "resolver-error",
		StateVersion: 3,
		Provider:     "codex",
		Status:       StatusActive,
		Attributes:   map[string]string{"auth_kind": "oauth"},
		Metadata:     (&Auth{Provider: "codex", Metadata: map[string]any{"refresh_token": "test-refresh"}}).SchedulingMetadata(),
	}
	manager := NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(context.Background(), minimal); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	resolver := &autoRefreshTestResolver{err: errors.New("transient lookup failure")}
	manager.SetFullAuthResolver(resolver)
	loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)

	loop.handleDueAuth(context.Background(), start, minimal.ID)
	authID := <-loop.jobs
	resolved := manager.refreshAuth(context.Background(), authID)
	loop.rescheduleAfterRefresh(start.Add(time.Second), authID, resolved)

	if resolver.calls != 1 {
		t.Fatalf("full auth resolver calls = %d, want 1", resolver.calls)
	}
	want := start.Add(refreshPendingBackoff)
	item := loop.index[minimal.ID]
	if item == nil || !item.next.Equal(want) {
		t.Fatalf("scheduled refresh = %#v, want pending backoff %v", item, want)
	}
	if due := loop.popDue(start.Add(time.Second)); len(due) != 0 {
		t.Fatalf("due auths during pending backoff = %v, want none", due)
	}
}

func TestManagerStartAutoRefreshUsesConfiguredWorkerCount(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	t.Cleanup(manager.Shutdown)

	manager.SetConfig(&internalconfig.Config{AuthAutoRefreshWorkers: 5})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	manager.StartAutoRefresh(ctx, time.Minute)
	manager.mu.RLock()
	initialLoop := manager.refreshLoop
	manager.mu.RUnlock()
	if initialLoop == nil || initialLoop.concurrency != 5 {
		t.Fatalf("initial refreshLoop concurrency = %+v, want 5", initialLoop)
	}

	manager.SetConfig(&internalconfig.Config{AuthAutoRefreshWorkers: 7})
	manager.mu.RLock()
	reloadedLoop := manager.refreshLoop
	manager.mu.RUnlock()
	if reloadedLoop == nil || reloadedLoop.concurrency != 7 {
		t.Fatalf("reloaded refreshLoop concurrency = %+v, want 7", reloadedLoop)
	}

	manager.SetConfig(&internalconfig.Config{AuthAutoRefreshWorkers: 0})
	manager.mu.RLock()
	defaultLoop := manager.refreshLoop
	manager.mu.RUnlock()
	if defaultLoop == nil || defaultLoop.concurrency != refreshMaxConcurrency {
		t.Fatalf("default refreshLoop concurrency = %+v, want %d", defaultLoop, refreshMaxConcurrency)
	}
}

func TestCodexRefreshMatchesStandaloneSDK(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(10 * 24 * time.Hour)
	a := &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "access", "refresh_token": "refresh", "expired": expiry.Format(time.RFC3339)}}
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.Shutdown)
	want := (sdk.RefreshPolicy{}).CredentialCheck(a.policyCredential(), now, time.Minute, true, sdk.RefreshCapabilities{})
	next, scheduled := m.nextRefreshCheckAt(now, a, time.Minute)
	if !scheduled || !next.Equal(want.Next) || m.ShouldRefreshCredential(a, next.Add(-time.Nanosecond)) || !m.ShouldRefreshCredential(a, next) {
		t.Fatalf("Home refresh boundary %v, SDK boundary %v", next, want.Next)
	}
}
