package cluster

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"gorm.io/gorm"
)

func testCredentialStores(t *testing.T, run func(*testing.T, *Repository)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		repo, _ := newOAuthSessionTestRepository(t)
		run(t, repo)
	})
	t.Run("postgres", func(t *testing.T) {
		run(t, newPostgresQuiescenceRepository(t))
	})
}

func privateTestUser(t *testing.T, r *Repository, name string) uint {
	t.Helper()
	unlimited := true
	u, errCreate := r.CreateUser(t.Context(), UserUpdate{Username: &name, CreditsUnlimited: &unlimited})
	if errCreate != nil {
		t.Fatal(errCreate)
	}
	return u.ID
}

func privateTestProxy(t *testing.T, r *Repository, num, capacity, priority int) *ProxyPoolRecord {
	t.Helper()
	p, errCreate := r.CreateProxyPoolItem(t.Context(), ProxyPoolUpdate{Name: fmt.Sprintf("proxy-%d", num), ProxyURL: fmt.Sprintf("socks5://192.0.2.%d:1080", num), MaxUsers: capacity, Priority: priority})
	if errCreate != nil {
		t.Fatal(errCreate)
	}
	return p
}

func privateTestAuth(id, account string) *coreauth.Auth {
	return &coreauth.Auth{ID: id, Index: id, Status: coreauth.StatusActive, Provider: "codex", Metadata: map[string]any{
		"type": "codex", "account_id": account, "email": account + "@example.org", "access_token": "test-access", "refresh_token": "test-refresh",
	}}
}

func claimPrivateLogin(t *testing.T, r *Repository, user uint, state, target string) string {
	t.Helper()
	ctx := t.Context()
	_, proxy, errBegin := r.BeginUserOAuth(ctx, user, "codex", state, target)
	if errBegin != nil {
		t.Fatal(errBegin)
	}
	if errPrepare := r.PrepareUserOAuth(ctx, user, state, map[string]any{"code_verifier": "test-pkce"}); errPrepare != nil {
		t.Fatal(errPrepare)
	}
	session, address, errClaim := r.ClaimUserOAuth(ctx, user, state)
	if errClaim != nil || address != proxy || session.AuthID != target || !strings.Contains(string(session.Data), "test-pkce") {
		t.Fatalf("claim did not preserve login context: %v", errClaim)
	}
	return proxy
}

func finishPrivateLogin(t *testing.T, r *Repository, user uint, id string) string {
	t.Helper()
	proxy := claimPrivateLogin(t, r, user, "s-"+id, "")
	if errFinish := r.CompleteUserOAuth(t.Context(), user, "s-"+id, privateTestAuth(id, id), "key-"+id); errFinish != nil {
		t.Fatal(errFinish)
	}
	return proxy
}

func privateTestPoolKey(t *testing.T, r *Repository, user uint) *APIKeyRecord {
	t.Helper()
	secret := fmt.Sprintf("sk_pool_fixture_%d", user)
	key, errCreate := r.CreateAPIKeyForUser(t.Context(), user, APIKeyUserUpdate{PrivatePool: true, APIKey: &secret})
	if errCreate != nil || key.KeyType() != APIKeyPrivatePool || key.AuthID != nil {
		t.Fatalf("create private pool: %v", errCreate)
	}
	return key
}

func checkOccupancy(t *testing.T, r *Repository, id string, bound, reserved, creds int) {
	t.Helper()
	counts, errCount := r.ProxyOccupancy(t.Context())
	if errCount != nil {
		t.Fatal(errCount)
	}
	o := counts[id]
	if o.BoundUsers != bound || o.ReservedUsers != reserved || o.CredentialCount != creds {
		t.Fatalf("occupancy = %+v, want %d bound, %d reserved, %d credentials", o, bound, reserved, creds)
	}
}

func TestPrivateOAuthHundredUsers(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		lines := make([]string, 10)
		for i := range lines {
			lines[i] = fmt.Sprintf("socks5://account:example@192.0.2.%d:1080", i+1)
		}
		result, errImport := r.ImportProxies(ctx, lines, ProxyPoolUpdate{MaxUsers: 20})
		if errImport != nil || result.Imported != 10 {
			t.Fatalf("import %v: %v", result, errImport)
		}
		var first uint

		for i := range 100 {
			name := fmt.Sprintf("owner-%03d", i)
			owner := privateTestUser(t, r, name)
			finishPrivateLogin(t, r, owner, name)
			if i == 0 {
				first = owner

			}
		}
		counts, errCount := r.ProxyOccupancy(ctx)
		if errCount != nil || len(counts) != 10 {
			t.Fatalf("proxy count %d: %v", len(counts), errCount)
		}
		for _, o := range counts {
			if o.BoundUsers != 10 || o.ReservedUsers != 0 || o.CredentialCount != 10 {
				t.Fatalf("unbalanced: %+v", o)
			}
		}
		finishPrivateLogin(t, r, first, "extra")
		var keys []APIKeyRecord
		if errKeys := r.db.Where("auth_id IS NOT NULL").Find(&keys).Error; errKeys != nil || len(keys) != 101 {
			t.Fatalf("keys=%d: %v", len(keys), errKeys)
		}
		for _, key := range keys {
			ids, _, errIDs := r.AllowedDispatchIDsForAPIKeyModel(ctx, key.APIKey, "gpt-5")
			if errIDs != nil || !slices.Equal(ids, []string{*key.AuthID}) {
				t.Fatalf("unexpected credential scope %v: %v", ids, errIDs)
			}
		}
		info, errInfo := r.UserProxyInfo(ctx, 0, "")
		if errInfo != nil || len(info) != 100 || info[first].CredentialCount != 2 || len(info[first].Assignments) != 2 {
			t.Fatalf("invalid assignment summary: %v", errInfo)
		}
		extra, _, errExtra := r.GetAuth(ctx, "extra")
		if errExtra != nil {
			t.Fatal(errExtra)
		}
		checkOccupancy(t, r, extra.PoolProxyID, 11, 0, 11)
	})
}

func TestPrivateOAuthConcurrentReservation(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		p := privateTestProxy(t, r, 1, 1, 0)
		var users [10]uint
		for i := range users {
			users[i] = privateTestUser(t, r, fmt.Sprintf("user-%d", i))
		}
		type attempt struct {
			owner uint
			state string
			err   error
		}
		race := func(same uint) []attempt {
			wantErr := ErrProxyCapacity
			if same != 0 {
				wantErr = ErrUserOAuthLimit
			}
			start := make(chan struct{})
			done := make(chan attempt, len(users))
			for i, user := range users {
				if same != 0 {
					user = same
				}
				go func(owner uint, state string) {
					node := NewRepository(r.db.Session(&gorm.Session{NewDB: true}))
					<-start
					s, _, errBegin := node.BeginUserOAuth(ctx, owner, "codex", state, "")
					if errBegin == nil && s.ProxyID != p.ID {
						errBegin = errors.New("unrelated proxy")
					}
					done <- attempt{owner, state, errBegin}
				}(user, fmt.Sprintf("request-%d-%d", same, i))
			}
			close(start)
			var won []attempt
			for range users {
				a := <-done
				if a.err == nil {
					won = append(won, a)
				} else if !errors.Is(a.err, wantErr) {
					t.Fatal(a.err)
				}
			}
			return won
		}
		winners := race(0)
		if len(winners) != 1 {
			t.Fatalf("won=%d, capacity=1", len(winners))
		}
		winner := winners[0]
		if _, _, errFull := r.BeginUserOAuth(ctx, winner.owner, "codex", "same-owner-full", ""); !errors.Is(errFull, ErrProxyCapacity) {
			t.Fatalf("second credential reused a reservation: %v", errFull)
		}
		capacity := maxActiveUserLogins + 1
		if _, errRaise := r.PatchProxyPoolItem(ctx, p.ID, ProxyPoolPatch{MaxUsers: &capacity}); errRaise != nil {
			t.Fatal(errRaise)
		}
		more := race(winner.owner)
		if len(more) != maxActiveUserLogins-1 {
			t.Fatalf("independent reservations=%d", len(more))
		}
		checkOccupancy(t, r, p.ID, 0, maxActiveUserLogins, 0)
		if errPrepare := r.PrepareUserOAuth(ctx, winner.owner, winner.state, map[string]any{"code_verifier": "value"}); errPrepare != nil {
			t.Fatal(errPrepare)
		}
		claimed := make(chan error, 10)
		for range 10 {
			go func() {
				_, _, errClaim := NewRepository(r.db).ClaimUserOAuth(ctx, winner.owner, winner.state)
				claimed <- errClaim
			}()
		}
		var won int
		for range 10 {
			if errClaim := <-claimed; errClaim == nil {
				won++
			} else if !errors.Is(errClaim, ErrOAuthSessionNotPending) {
				t.Fatal(errClaim)
			}
		}
		if won != 1 {
			t.Fatalf("exchanges=%d", won)
		}
		if _, _, errStart := r.BeginUserOAuth(ctx, winner.owner, "codex", "overflow", ""); !errors.Is(errStart, ErrUserOAuthLimit) {
			t.Fatalf("exchanging session did not count toward limit: %v", errStart)
		}
		if errFinish := r.CompleteUserOAuth(ctx, winner.owner, winner.state, privateTestAuth("first", "first"), "assigned"); errFinish != nil {
			t.Fatal(errFinish)
		}
		if _, _, errStart := r.BeginUserOAuth(ctx, winner.owner, "codex", "replacement", ""); errStart != nil {
			t.Fatal(errStart)
		}
		for i, a := range append(more, attempt{state: "replacement"}) {
			if errCancel := r.FinishUserOAuth(ctx, winner.owner, a.state, i%2 == 0); errCancel != nil {
				t.Fatal(errCancel)
			}
		}
		checkOccupancy(t, r, p.ID, 1, 0, 1)
		if result := finishPrivateLogin(t, r, winner.owner, "second"); result != p.ProxyURL {
			t.Fatal("unexpected exit for new credential")
		}
		checkOccupancy(t, r, p.ID, 2, 0, 2)
	})
}

func TestPrivateOAuthProviderDeadlines(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		p := privateTestProxy(t, r, 1, 2, 0)
		owner := privateTestUser(t, r, "owner")
		reservedUntil := func(want time.Time) {
			t.Helper()
			info, errRead := r.UserProxyInfo(ctx, owner, "")
			if errRead != nil {
				t.Fatal(errRead)
			}
			binding := info[owner]
			if binding.ProxyID != p.ID || binding.Status != ProxyReserved || binding.ReservedUntil == nil || !binding.ReservedUntil.Equal(want) {
				t.Fatalf("reservation deadline = %v, want %v", binding.ReservedUntil, want)
			}
		}
		long, _, errBegin := r.BeginUserOAuth(ctx, owner, "google-ultra", "browser", "")
		if errBegin != nil {
			t.Fatal(errBegin)
		}
		longDeadline := long.CreatedAt.Add(10 * time.Minute)
		if errPrepare := r.PrepareUserOAuth(ctx, owner, long.State, nil, longDeadline); errPrepare != nil {
			t.Fatal(errPrepare)
		}
		reservedUntil(longDeadline)
		short, _, errDevice := r.BeginUserOAuth(ctx, owner, "copilot", "device", "")
		if errDevice != nil {
			t.Fatal(errDevice)
		}
		for _, invalid := range []time.Time{short.CreatedAt, short.ExpiresAt.Add(time.Minute)} {
			if errPrepare := r.PrepareUserOAuth(ctx, owner, short.State, nil, invalid); !errors.Is(errPrepare, ErrOAuthSessionNotPending) {
				t.Fatalf("invalid deadline accepted: %v", errPrepare)
			}
		}
		shortDeadline := short.CreatedAt.Add(2 * time.Minute)
		if errPrepare := r.PrepareUserOAuth(ctx, owner, short.State, nil, shortDeadline); errPrepare != nil {
			t.Fatal(errPrepare)
		}
		reservedUntil(longDeadline)
		checkOccupancy(t, r, p.ID, 0, 2, 0)
		if errCancel := r.FinishUserOAuth(ctx, owner, long.State, true); errCancel != nil {
			t.Fatal(errCancel)
		}
		reservedUntil(shortDeadline)
		rejected := errors.New("wrong flow")
		if _, _, errClaim := r.ClaimUserOAuth(ctx, owner, short.State, func(*OAuthSessionRecord) error { return rejected }); !errors.Is(errClaim, rejected) {
			t.Fatalf("claim ignored validation: %v", errClaim)
		}
		if current, errStatus := r.UserOAuthStatus(ctx, owner, short.State); errStatus != nil || current.Status != "pending" || !current.ExpiresAt.Equal(shortDeadline) {
			t.Fatalf("invalid callback consumed a pending device grant: %v", errStatus)
		}
		if errFinish := r.FinishUserOAuth(ctx, owner, short.State, false); errFinish != nil {
			t.Fatal(errFinish)
		}
		checkOccupancy(t, r, p.ID, 0, 0, 0)
	})
}

func TestPrivateOAuthExpiryAndLoad(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		a := privateTestProxy(t, r, 1, 4, 1)
		b := privateTestProxy(t, r, 2, 2, 2)
		c := privateTestProxy(t, r, 3, 100, 100)
		off := false
		if _, errDisable := r.PatchProxyPoolItem(ctx, c.ID, ProxyPoolPatch{Enabled: &off}); errDisable != nil {
			t.Fatal(errDisable)
		}
		d := privateTestProxy(t, r, 4, 100, 101)
		if _, errMark := r.MarkProxyPoolTestResult(ctx, d.ID, ProxyPoolTestResultFailed, time.Time{}); errMark != nil {
			t.Fatal(errMark)
		}
		for i, want := range []string{b.ID, a.ID, a.ID, b.ID, a.ID, a.ID} {
			user := privateTestUser(t, r, fmt.Sprintf("load-%d", i))
			session, _, errStart := r.BeginUserOAuth(ctx, user, "codex", fmt.Sprintf("state-%d", i), "")
			if errStart != nil || session.ProxyID != want {
				t.Fatalf("allocation %d ignored priority/load: %v", i, errStart)
			}
		}
		checkOccupancy(t, r, a.ID, 0, 4, 0)
		checkOccupancy(t, r, b.ID, 0, 2, 0)
		owner := privateTestUser(t, r, "blocked")
		if _, _, errBegin := r.BeginUserOAuth(ctx, owner, "codex", "full", ""); !errors.Is(errBegin, ErrProxyCapacity) {
			t.Fatalf("full: %v", errBegin)
		}
		now := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
		if errExpire := r.db.Model(&OAuthSessionRecord{}).Where("user_id IS NOT NULL").Update("expires_at", now).Error; errExpire != nil {
			t.Fatal(errExpire)
		}
		checkOccupancy(t, r, a.ID, 0, 0, 0)
		if n, errPurge := NewRepository(r.db).PurgeUserOAuth(ctx, now, 20); errPurge != nil || n != 6 {
			t.Fatalf("purge=%d: %v", n, errPurge)
		}
		checkOccupancy(t, r, b.ID, 0, 0, 0)
		for _, state := range []string{"x", "y"} {
			if _, _, errStart := r.BeginUserOAuth(ctx, owner, "codex", state, ""); errStart != nil {
				t.Fatal(errStart)
			}
		}
		if errFinish := r.FinishUserOAuth(ctx, owner, "x", false); errFinish != nil {
			t.Fatal(errFinish)
		}
		checkOccupancy(t, r, a.ID, 0, 1, 0)
		checkOccupancy(t, r, b.ID, 0, 0, 0)
		if errCancel := r.FinishUserOAuth(ctx, owner, "y", true); errCancel != nil {
			t.Fatal(errCancel)
		}
		checkOccupancy(t, r, b.ID, 0, 0, 0)
	})
}

func assertPrivateScope(t *testing.T, ctx context.Context, r *Repository, key string, allowed ...string) {
	t.Helper()
	ids, _, errAccess := r.AllowedDispatchIDsForAPIKeyModel(ctx, key, "gpt-5")
	if errAccess != nil || ids == nil || !slices.Equal(ids, allowed) {
		t.Fatalf("scope=%v want %v: %v", ids, allowed, errAccess)
	}
	policy, errModel := r.ModelAccessForAPIKey(ctx, key)
	if errModel != nil {
		t.Fatal(errModel)
	}
	for _, authID := range []string{"public", "alpha", "beta", "gamma", "unknown"} {
		if policy.Allows(authID, "gpt-5") != slices.Contains(allowed, authID) {
			t.Fatalf("model access diverged for %s", authID)
		}
	}
}

func TestPrivateKeyIsolationAndReauthorization(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		p := privateTestProxy(t, r, 1, 5, 0)
		first, second := privateTestUser(t, r, "alice"), privateTestUser(t, r, "bob")
		if _, errAuth := r.UpsertAuth(ctx, privateTestAuth("public", "admin"), "upsert"); errAuth != nil {
			t.Fatal(errAuth)
		}
		if _, errKey := r.CreateAPIKey(ctx, APIKeyEntryUpdate{APIKey: "legacy"}); errKey != nil {
			t.Fatal(errKey)
		}
		if ids, errIDs := r.AllowedAuthIDsForAPIKey(ctx, "legacy"); errIDs != nil || ids != nil {
			t.Fatalf("legacy scope=%v: %v", ids, errIDs)
		}
		finishPrivateLogin(t, r, first, "alpha")
		finishPrivateLogin(t, r, first, "beta")
		finishPrivateLogin(t, r, second, "gamma")
		checkOccupancy(t, r, p.ID, 3, 0, 3)
		for _, id := range []string{"alpha", "beta", "gamma"} {
			assertPrivateScope(t, ctx, r, "key-"+id, id)
		}
		assertPrivateScope(t, ctx, r, "legacy", "public")
		if _, errImport := r.UpsertAuth(ctx, privateTestAuth("public-copy", "alpha"), "upsert"); !errors.Is(errImport, ErrAccountConflict) {
			t.Fatalf("public import duplicated private identity: %v", errImport)
		}
		for _, id := range []string{"public", "gamma"} {
			if _, errList := r.UserCredentials(ctx, first, id); !errors.Is(errList, gorm.ErrRecordNotFound) {
				t.Fatalf("read %s: %v", id, errList)
			}
			if errPatch := r.ChangeUserCredential(ctx, first, id, new(bool)); !errors.Is(errPatch, gorm.ErrRecordNotFound) {
				t.Fatalf("patch %s: %v", id, errPatch)
			}
			if errDelete := r.ChangeUserCredential(ctx, first, id, nil); !errors.Is(errDelete, gorm.ErrRecordNotFound) {
				t.Fatalf("delete %s: %v", id, errDelete)
			}
			if _, _, errStart := r.BeginUserOAuth(ctx, first, "codex", "forged-"+id, id); !errors.Is(errStart, gorm.ErrRecordNotFound) {
				t.Fatalf("reauth %s: %v", id, errStart)
			}
		}
		rows, errRead := r.UserCredentials(ctx, first, "alpha")
		if errRead != nil || len(rows) != 1 || !rows[0].ServiceAvailable || rows[0].Key.APIKey != "key-alpha" {
			t.Fatalf("credential read failed: %v", errRead)
		}
		keyID := rows[0].Key.ID
		next := "new-secret"
		if _, errUpdate := r.UpdateAPIKey(ctx, APIKeySelector{ID: keyID}, APIKeyAdminUpdate{UserID: &second}); !errors.Is(errUpdate, ErrPrivateCredential) {
			t.Fatalf("reassigned: %v", errUpdate)
		}
		if _, errEdit := r.UpdateAPIKeyForUser(ctx, first, keyID, "", APIKeyUserUpdate{Channels: &[]uint{}}); errEdit == nil {
			t.Fatal("ordinary key edit accepted")
		}
		if errDelete := r.DeleteAPIKeyForUser(ctx, first, keyID, ""); !errors.Is(errDelete, ErrPrivateCredential) {
			t.Fatalf("deleted dedicated key: %v", errDelete)
		}
		if _, errOther := r.UpdateAPIKeyForUser(ctx, second, keyID, "", APIKeyUserUpdate{CredentialID: "alpha", APIKey: &next}); !errors.Is(errOther, gorm.ErrRecordNotFound) {
			t.Fatalf("rotated another owner's key: %v", errOther)
		}
		if _, errRotate := r.UpdateAPIKeyForUser(ctx, first, keyID, "", APIKeyUserUpdate{CredentialID: "alpha", APIKey: &next}); errRotate != nil {
			t.Fatal(errRotate)
		}
		if valid, errValid := r.ValidateAPIKey(ctx, "key-alpha"); valid || errValid != nil {
			t.Fatalf("old key remains valid: %v", errValid)
		}
		if _, errCreate := r.CreateAPIKey(ctx, APIKeyEntryUpdate{APIKey: "key-alpha"}); errCreate == nil {
			t.Fatal("recycled dedicated key through ordinary create")
		}
		assertPrivateScope(t, ctx, r, next, "alpha")
		for _, tc := range []struct{ state, target, account, id string }{
			{"take-admin", "", "admin", "other-a"}, {"take-other", "", "gamma", "other-b"}, {"again", "", "alpha", "other-c"}, {"swap", "alpha", "beta", "alpha"},
		} {
			claimPrivateLogin(t, r, first, tc.state, tc.target)
			if errSave := r.CompleteUserOAuth(ctx, first, tc.state, privateTestAuth(tc.id, tc.account), "unused"); !errors.Is(errSave, ErrAccountConflict) {
				t.Fatalf("%s: %v", tc.state, errSave)
			}
			if errFinish := r.FinishUserOAuth(ctx, first, tc.state, false); errFinish != nil {
				t.Fatal(errFinish)
			}
		}
		disabled := true
		if errDisable := r.ChangeUserCredential(ctx, first, "alpha", &disabled); errDisable != nil {
			t.Fatal(errDisable)
		}
		if raw := claimPrivateLogin(t, r, first, "renew", "alpha"); raw != p.ProxyURL {
			t.Fatal("reauthorization switched proxy")
		}
		renewed := privateTestAuth("alpha", "alpha")
		renewed.Metadata["refresh_token"] = "replaced"
		if errRenew := r.CompleteUserOAuth(ctx, first, "renew", renewed, "unused"); errRenew != nil {
			t.Fatal(errRenew)
		}
		after, errAfter := r.UserCredentials(ctx, first, "alpha")
		if errAfter != nil || len(after) != 1 || !after[0].Auth.Disabled || after[0].Key.ID != keyID || after[0].Key.APIKey != next || after[0].Auth.Metadata["refresh_token"] != "replaced" {
			t.Fatalf("reauthentication lost disabled state, key or grant: %v", errAfter)
		}
		if _, _, errReplay := r.ClaimUserOAuth(ctx, first, "renew"); !errors.Is(errReplay, ErrOAuthSessionNotPending) {
			t.Fatalf("replay: %v", errReplay)
		}
		if _, errUpsert := r.UpsertAuth(ctx, privateTestAuth("alpha", "alpha"), "update"); !errors.Is(errUpsert, ErrPrivateCredential) {
			t.Fatalf("declassified credential: %v", errUpsert)
		}
		if _, _, errDisabled := r.AllowedDispatchIDsForAPIKeyModel(ctx, next, "gpt-5"); !errors.Is(errDisabled, ErrProxyUnavailable) {
			t.Fatalf("disabled: %v", errDisabled)
		}
		assertPrivateScope(t, ctx, r, "key-beta", "beta")
		for _, id := range []string{"alpha", "beta"} {
			if errDelete := r.ChangeUserCredential(ctx, first, id, nil); errDelete != nil {
				t.Fatal(errDelete)
			}
		}
		checkOccupancy(t, r, p.ID, 1, 0, 1)
		for _, key := range []string{next, "key-beta"} {
			if valid, errValid := r.ValidateAPIKey(ctx, key); valid || errValid != nil {
				t.Fatalf("deleted key valid: %v", errValid)
			}
		}
		if errOwner := r.DeleteUser(ctx, second); errOwner != nil {
			t.Fatal(errOwner)
		}
		checkOccupancy(t, r, p.ID, 0, 0, 0)
		assertPrivateScope(t, ctx, r, "legacy", "public")
		if valid, errValid := r.ValidateAPIKey(ctx, "key-gamma"); valid || errValid != nil {
			t.Fatalf("deleted user key valid: %v", errValid)
		}
	})
}

func TestPrivateProviderOwnership(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		p := privateTestProxy(t, r, 1, 16, 0)
		owner, other := privateTestUser(t, r, "owner"), privateTestUser(t, r, "other")
		for _, tc := range []struct{ provider, field string }{
			{"codex", "account_id"}, {"claude", "account_uuid"}, {"antigravity", "antigravity_account_binding"},
			{"google-ultra", "account_id"}, {"xai", "sub"}, {"devin", "user_id"}, {"copilot", "account_id"},
			{"meta", "email"}, {"kimi", "refresh_token"}, {"kimi-ai", "refresh_token"},
		} {
			t.Run(tc.provider, func(t *testing.T) {
				id := tc.provider + "-private"
				credential := func(uuid, identity string) *coreauth.Auth {
					metadata := map[string]any{"type": tc.provider, "auth_kind": "oauth", "access_token": "test-access", "refresh_token": "test-refresh"}
					switch tc.provider {
					case "devin":
						metadata["session_token"] = "fixture-session"
					case "meta":
						metadata["dca_token"] = "dca:fixture"
					}
					metadata[tc.field] = identity
					return &coreauth.Auth{ID: uuid, Index: uuid, Provider: tc.provider, Status: coreauth.StatusActive, Metadata: metadata}
				}
				complete := func(user uint, action, target string, a *coreauth.Auth) error {
					t.Helper()
					state := tc.provider + "-" + action
					provider := tc.provider
					if target != "" {
						provider = ""
					}
					session, raw, errBegin := r.BeginUserOAuth(ctx, user, provider, state, target)
					if errBegin != nil || session.Provider != tc.provider || raw != p.ProxyURL {
						t.Fatalf("begin %s: %v", action, errBegin)
					}
					if errPrepare := r.PrepareUserOAuth(ctx, user, state, nil); errPrepare != nil {
						t.Fatal(errPrepare)
					}
					if _, _, errClaim := r.ClaimUserOAuth(ctx, user, state); errClaim != nil {
						t.Fatal(errClaim)
					}
					errSave := r.CompleteUserOAuth(ctx, user, state, a, "key-"+state)
					if errSave != nil {
						if errFinish := r.FinishUserOAuth(ctx, user, state, false); errFinish != nil {
							t.Fatal(errFinish)
						}
					}
					return errSave
				}
				if _, errPublic := r.UpsertAuth(ctx, credential(tc.provider+"-public", "public-id"), "upsert"); errPublic != nil {
					t.Fatal(errPublic)
				}
				if errPublic := complete(owner, "duplicate", "", credential(id, "public-id")); !errors.Is(errPublic, ErrAccountConflict) {
					t.Fatalf("private login with public identity: %v", errPublic)
				}
				if errNew := complete(owner, "new", "", credential(id, "same-id")); errNew != nil {
					t.Fatal(errNew)
				}
				if _, errCopy := r.UpsertAuth(ctx, credential(id+"-import", "same-id"), "upsert"); !errors.Is(errCopy, ErrAccountConflict) {
					t.Fatalf("public import of private identity: %v", errCopy)
				}
				if errTake := complete(other, "take", "", credential(id+"-other", "same-id")); !errors.Is(errTake, ErrAccountConflict) {
					t.Fatalf("account used by another owner: %v", errTake)
				}
				if _, _, errMismatch := r.BeginUserOAuth(ctx, owner, "wrong", "bad-"+id, id); !errors.Is(errMismatch, gorm.ErrRecordNotFound) {
					t.Fatalf("provider override: %v", errMismatch)
				}
				renewed := credential(id, "same-id")
				if tc.field == "refresh_token" {
					public := startPublicRenewal(t, r, tc.provider+"-public", tc.provider+"-claim-private")
					if errSwap := r.CompletePublicOAuthReauthorization(ctx, public.State, credential("incoming", "same-id").OAuthCredential()); !errors.Is(errSwap, ErrAccountConflict) {
						t.Fatalf("public renewal reused a private grant: %v", errSwap)
					}
					if errSwap := complete(owner, "swap", id, credential(id, "public-id")); !errors.Is(errSwap, ErrAccountConflict) {
						t.Fatalf("renewal reused a public grant: %v", errSwap)
					}
					wrongDomain := credential(id, "wrong-grant")
					wrongDomain.Metadata["domain"] = map[string]string{"kimi": "kimi.ai", "kimi-ai": "kimi.com"}[tc.provider]
					if errDomain := complete(owner, "wrong-domain", id, wrongDomain); !errors.Is(errDomain, ErrAccountConflict) {
						t.Fatalf("private renewal switched domains: %v", errDomain)
					}
					renewed.Metadata["refresh_token"] = "new-grant"
					renewed.Metadata["device_id"] = "new-device"
				} else if errSwap := complete(owner, "swap", id, credential(id, "different-id")); !errors.Is(errSwap, ErrAccountConflict) {
					t.Fatalf("account swap: %v", errSwap)
				}
				renewed.Metadata["access_token"] = "replacement"
				if errRenew := complete(owner, "renew", id, renewed); errRenew != nil {
					t.Fatal(errRenew)
				}
				rows, errRows := r.UserCredentials(ctx, owner, id)
				if errRows != nil || len(rows) != 1 || rows[0].Key.APIKey != "key-"+tc.provider+"-new" ||
					rows[0].Auth.ProxyURL != p.ProxyURL || rows[0].Auth.Metadata["access_token"] != "replacement" {
					t.Fatalf("reauthorization did not preserve binding: %v", errRows)
				}
				if tc.field == "refresh_token" {
					if rows[0].AccountID != "" || rows[0].Auth.Metadata["refresh_token"] != "new-grant" ||
						rows[0].Auth.Metadata["device_id"] != "new-device" || rows[0].Auth.PrivateGrantIdentity != privateIdentity(renewed) {
						t.Fatal("private device grant was not replaced or was exposed as an account ID")
					}
					if errReuse := complete(other, "reuse", "", credential(id+"-other", "new-grant")); !errors.Is(errReuse, ErrAccountConflict) {
						t.Fatalf("new grant was reused by another owner: %v", errReuse)
					}
					if _, _, _, errRotate := r.MutateAuth(ctx, id, "update", func(a *coreauth.Auth) bool {
						a.Metadata["refresh_token"] = "rotated"
						return true
					}); errRotate != nil {
						t.Fatal(errRotate)
					}
					if _, errImport := r.UpsertAuth(ctx, credential(id+"-rotated", "rotated"), "upsert"); !errors.Is(errImport, ErrAccountConflict) {
						t.Fatalf("public import of rotated grant: %v", errImport)
					}
					if _, errImport := r.UpsertAuth(ctx, credential(id+"-renewed", "new-grant"), "upsert"); !errors.Is(errImport, ErrAccountConflict) {
						t.Fatalf("renewed grant lost its binding after refresh: %v", errImport)
					}
				}
				assertPrivateScope(t, ctx, r, rows[0].Key.APIKey, id)
			})
		}
	})
}

func TestPrivateLegacyCodexAccounts(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		privateTestProxy(t, r, 1, 2, 0)
		owner := privateTestUser(t, r, "owner")
		finishPrivateLogin(t, r, owner, "owned")
		for i, field := range []string{"account_id", "accountId", "chatgpt_account_id", "chatgptAccountId"} {
			account := fmt.Sprintf("legacy-%d", i)
			legacy := privateTestAuth(account, account)
			legacy.Metadata["account_id"] = " "
			legacy.Metadata[field] = " " + strings.ToUpper(account) + " "
			if _, errSave := r.UpsertAuth(ctx, legacy, "create"); errSave != nil {
				t.Fatal(errSave)
			}
			claimPrivateLogin(t, r, owner, account, "")
			if errLogin := r.CompleteUserOAuth(ctx, owner, account, privateTestAuth("other", account), "unused"); !errors.Is(errLogin, ErrAccountConflict) {
				t.Fatalf("duplicate public account via %s: %v", field, errLogin)
			}
			if errFinish := r.FinishUserOAuth(ctx, owner, account, false); errFinish != nil {
				t.Fatal(errFinish)
			}
			legacy.Metadata[field] = "Owned"
			if _, errImport := r.UpsertAuth(ctx, legacy, "upsert"); !errors.Is(errImport, ErrAccountConflict) {
				t.Fatalf("duplicate private account via %s: %v", field, errImport)
			}
		}
	})
}

func TestPrivateCredentialAvailabilityAfterCooldown(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		privateTestProxy(t, r, 1, 1, 0)
		owner := privateTestUser(t, r, "owner")
		const id = "cooldown-auth"
		finishPrivateLogin(t, r, owner, id)
		selector := &coreauth.RoundRobinSelector{}
		now := time.Now().UTC()
		for _, tc := range []struct {
			name                                string
			retry                               time.Time
			refreshBlocked, disabled, available bool
		}{
			{name: "active", retry: now.Add(time.Hour)},
			{name: "expired", retry: now.Add(-time.Hour), available: true},
			{name: "refresh blocked", retry: now.Add(-time.Hour), refreshBlocked: true},
			{name: "disabled", retry: now.Add(-time.Hour), disabled: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, _, errMutate := r.MutateAuth(ctx, id, "update", func(a *coreauth.Auth) bool {
					a.Unavailable = true
					a.NextRetryAfter = tc.retry
					a.Quota.Exceeded = true
					a.Quota.NextRecoverAt = tc.retry
					a.Disabled = tc.disabled
					a.LastError = nil
					if tc.refreshBlocked {
						a.LastError = &coreauth.Error{Code: coreauth.ErrorCodeRefreshOutcomeUnknown}
					}
					return true
				})
				if errMutate != nil {
					t.Fatal(errMutate)
				}
				rows, errRead := r.UserCredentials(ctx, owner, id)
				if errRead != nil || len(rows) != 1 {
					t.Fatalf("credentials=%d, err=%v", len(rows), errRead)
				}
				row := rows[0]
				if tc.available && (!row.Auth.Unavailable || !row.Auth.Quota.Exceeded) {
					t.Fatal("expected stale cooldown flags")
				}
				_, errPick := selector.Pick(ctx, "codex", "gpt-5", coreauth.Options{}, []*coreauth.Auth{row.Auth})
				if (errPick == nil) != tc.available || row.ServiceAvailable != tc.available {
					t.Fatalf("service_available=%t, selection error=%v, want available=%t", row.ServiceAvailable, errPick, tc.available)
				}
			})
		}
	})
}

func TestPrivateReauthorizationKeepsCooldown(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		privateTestProxy(t, r, 1, 1, 0)
		owner := privateTestUser(t, r, "owner")
		finishPrivateLogin(t, r, owner, "alpha")
		manager := newQuotaTestNode(t, r, "alpha")
		retry := time.Hour
		result := clusterQuotaResult("alpha", "gpt-5")
		result.RetryAfter = &retry
		if errMark := manager.MarkResult(ctx, result); errMark != nil {
			t.Fatal(errMark)
		}
		_, _, _, errMutate := r.MutateAuth(ctx, "alpha", "update", func(a *coreauth.Auth) bool {
			a.ModelStates["expired-grant"] = &coreauth.ModelState{
				Status: coreauth.StatusError, StatusMessage: "unauthorized", Unavailable: true,
				LastError: &coreauth.Error{Code: "unauthorized"}, NextRetryAfter: time.Now().Add(retry),
			}
			return true
		})
		if errMutate != nil {
			t.Fatal(errMutate)
		}
		before, _, errBefore := r.GetAuth(ctx, "alpha")
		if errBefore != nil || before.ModelStates["gpt-5"] == nil || !before.ModelStates["gpt-5"].Quota.Exceeded ||
			before.ModelStates["expired-grant"] == nil || !before.ModelStates["expired-grant"].Unavailable {
			t.Fatalf("quota and authentication states not persisted: %v", errBefore)
		}
		claimPrivateLogin(t, r, owner, "renew", "alpha")
		next := privateTestAuth("alpha", "alpha")
		next.Metadata["refresh_token"] = "renewed"
		if errLogin := r.CompleteUserOAuth(ctx, owner, "renew", next, ""); errLogin != nil {
			t.Fatal(errLogin)
		}
		cold := NewRuntimeAdapter(NewRepository(r.db), "cold")
		if errLoad := cold.LoadIndex(ctx); errLoad != nil {
			t.Fatal(errLoad)
		}
		prior := before.ModelStates["gpt-5"]
		auths := cold.ListMinimalAuths()
		if len(auths) != 1 || auths[0].ID != "alpha" {
			t.Fatal("fresh runtime did not load the reauthorized credential")
		}
		after := auths[0]
		if after.ModelStates["gpt-5"] == nil || !after.ModelStates["gpt-5"].Quota.Exceeded ||
			!after.ModelStates["gpt-5"].NextRetryAfter.Equal(prior.NextRetryAfter) || len(after.CredentialCooldowns) != len(before.CredentialCooldowns) {
			t.Fatal("fresh runtime lost the independent quota cooldown")
		}
		full, errFull := cold.GetFullAuth(ctx, "alpha")
		if errFull != nil || full.Metadata["refresh_token"] != "renewed" || cold.fullCache["alpha"] != nil {
			t.Fatal("renewed private grant missing or cached")
		}
		if stale := full.ModelStates["expired-grant"]; stale != nil && (stale.Unavailable || stale.LastError != nil || !stale.NextRetryAfter.IsZero()) {
			t.Fatal("reauthorization kept obsolete authentication errors")
		}
	})
}

func TestPrivateProxyEventsAcrossRuntimes(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		const id = "private-event"
		owner := privateTestUser(t, r, "owner")
		first := privateTestProxy(t, r, 1, 1, 0)
		finishPrivateLogin(t, r, owner, id)
		second := privateTestProxy(t, r, 2, 1, 0)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		var nodes []*home.Runtime
		var watchers []*EventWatcher
		for _, name := range []string{"writer", "peer"} {
			rt, errNew := home.NewRuntime(&config.Config{})
			if errNew != nil {
				t.Fatal(errNew)
			}
			t.Cleanup(rt.Stop)
			repo := NewRepository(r.db)
			adapter := NewRuntimeAdapter(repo, name)
			rt.SetClusterAdapter(adapter)
			if errLoad := rt.ReloadAuths(ctx); errLoad != nil {
				t.Fatal(errLoad)
			}
			last, errLast := repo.MaxEventID(ctx)
			if errLast != nil {
				t.Fatal(errLast)
			}
			watcher := NewEventWatcherFrom(repo, time.Minute, last, func(ctx context.Context, event ClusterEventRecord) error {
				if event.Scope != "auth" {
					return nil
				}
				if errApply := adapter.ApplyEvent(ctx, event); errApply != nil {
					return errApply
				}
				return rt.ReloadAuths(ctx)
			})
			nodes = append(nodes, rt)
			watchers = append(watchers, watcher)
		}
		for _, target := range []*ProxyPoolRecord{first, second, nil} {
			if target == nil {
				if errDelete := r.ChangeUserCredential(ctx, owner, id, nil); errDelete != nil {
					t.Fatal(errDelete)
				}
			} else if errMove := r.SetUserProxy(ctx, owner, target.ID); errMove != nil {
				t.Fatal(errMove)
			}
			for i, watcher := range watchers {
				if errPoll := watcher.poll(ctx); errPoll != nil {
					t.Fatal(errPoll)
				}
				a, found := nodes[i].CoreManager().GetByID(id)
				if target == nil {
					if found {
						t.Fatalf("node %d retained a deleted credential", i)
					}
					continue
				}
				if !found || a.OwnerUserID == nil || *a.OwnerUserID != owner || a.ProxyURL != target.ProxyURL {
					t.Fatalf("node %d failed to apply the proxy projection", i)
				}
			}
		}
	})
}

func TestPrivateProxyMigrationAndHealth(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner := privateTestUser(t, r, "owner")
		a := privateTestProxy(t, r, 1, 1, 1)
		finishPrivateLogin(t, r, owner, "alpha")
		pool := privateTestPoolKey(t, r, owner)
		original, _, errGet := r.GetAuth(ctx, "alpha")
		if errGet != nil {
			t.Fatal(errGet)
		}
		other := NewRuntimeAdapter(NewRepository(r.db), "worker")
		if errVerify := other.VerifyPrivateDispatch(ctx, "key-alpha", original); errVerify != nil {
			t.Fatal(errVerify)
		}
		if errVerify := other.VerifyPrivateDispatch(ctx, "unrelated", original); errVerify == nil {
			t.Fatal("unrelated key accepted")
		}
		b := privateTestProxy(t, r, 2, 2, 99)
		if raw := finishPrivateLogin(t, r, owner, "beta"); raw != b.ProxyURL {
			t.Fatal("second credential did not use the other available exit")
		}
		zero := 0
		if _, errPatch := r.PatchProxyPoolItem(ctx, a.ID, ProxyPoolPatch{MaxUsers: &zero}); errPatch != nil {
			t.Fatal(errPatch)
		}
		assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
		claimPrivateLogin(t, r, owner, "in-flight", "")
		if errBind := r.SetUserProxy(ctx, owner, b.ID); errBind != nil {
			t.Fatal(errBind)
		}
		checkOccupancy(t, r, a.ID, 0, 0, 0)
		checkOccupancy(t, r, b.ID, 2, 0, 2)
		if errRebind := r.SetUserProxy(ctx, owner, a.ID); !errors.Is(errRebind, ErrProxyCapacity) {
			t.Fatalf("bound to full proxy: %v", errRebind)
		}
		if errDelete := r.DeleteProxyPoolItem(ctx, b.ID); !errors.Is(errDelete, ErrProxyInUse) {
			t.Fatalf("deleted assigned proxy: %v", errDelete)
		}
		if errOld := other.VerifyPrivateDispatch(ctx, "key-alpha", original); errOld == nil {
			t.Fatal("stale adapter dispatched old proxy")
		}
		if errOld := other.VerifyPrivateDispatch(ctx, pool.APIKey, original); errOld == nil {
			t.Fatal("pool dispatched through the previous exit")
		}
		if errCallback := r.CompleteUserOAuth(ctx, owner, "in-flight", privateTestAuth("third", "third"), "third"); !errors.Is(errCallback, ErrOAuthSessionNotPending) {
			t.Fatalf("migration did not cancel callback: %v", errCallback)
		}
		checkExit := func(want string) {
			t.Helper()
			rows, errRows := r.UserCredentials(ctx, owner, "")
			if errRows != nil || len(rows) != 2 {
				t.Fatalf("credentials %d: %v", len(rows), errRows)
			}
			for _, row := range rows {
				if row.Auth.ProxyURL != want {
					t.Fatal("credential did not follow binding")
				}
			}
		}
		checkExit(b.ProxyURL)
		raw := "socks5://192.0.2.20:1080"
		threshold := 2
		if _, errEdit := r.PatchProxyPoolItem(ctx, b.ID, ProxyPoolPatch{ProxyURL: &raw, FailureThreshold: &threshold}); errEdit != nil {
			t.Fatal(errEdit)
		}
		checkExit(raw)
		for i, result := range []string{ProxyPoolTestResultFailed, ProxyPoolTestResultFailed, ProxyPoolTestResultPassed} {
			if _, errMark := r.MarkProxyPoolTestResult(ctx, b.ID, result, time.Date(2025, 1, 1, 0, 0, i, 0, time.UTC)); errMark != nil {
				t.Fatal(errMark)
			}
			if i == 1 {
				if _, _, errStart := r.BeginUserOAuth(ctx, owner, "codex", "fault", "alpha"); !errors.Is(errStart, ErrProxyUnavailable) {
					t.Fatalf("faulty proxy assigned: %v", errStart)
				}
				for _, key := range []string{"key-alpha", pool.APIKey} {
					if _, _, errScope := r.AllowedDispatchIDsForAPIKeyModel(ctx, key, "gpt-5"); !errors.Is(errScope, ErrProxyUnavailable) {
						t.Fatalf("faulty dispatch: %v", errScope)
					}
				}
				checkExit(raw)
			} else {
				assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
				assertPrivateScope(t, ctx, r, pool.APIKey, "alpha", "beta")
			}
		}
		disabled := true
		if _, errDisable := r.UpdateUser(ctx, owner, UserUpdate{Disabled: &disabled}); errDisable != nil {
			t.Fatal(errDisable)
		}
		for _, key := range []string{"key-alpha", pool.APIKey} {
			if valid, errValid := r.ValidateAPIKey(ctx, key); valid || errValid != nil {
				t.Fatalf("disabled key valid: %v", errValid)
			}
		}
		checkOccupancy(t, r, b.ID, 2, 0, 2)
		disabled = false
		if _, errEnable := r.UpdateUser(ctx, owner, UserUpdate{Disabled: &disabled}); errEnable != nil {
			t.Fatal(errEnable)
		}
		if errUnbind := r.SetUserProxy(ctx, owner, ""); errUnbind != nil {
			t.Fatal(errUnbind)
		}
		checkOccupancy(t, r, b.ID, 0, 0, 0)
		checkExit("")
		for _, key := range []string{"key-alpha", pool.APIKey} {
			if _, _, errScope := r.AllowedDispatchIDsForAPIKeyModel(ctx, key, "gpt-5"); !errors.Is(errScope, ErrProxyUnavailable) {
				t.Fatalf("unbound dispatch: %v", errScope)
			}
		}
		if _, _, errStart := r.BeginUserOAuth(ctx, owner, "codex", "lost", ""); !errors.Is(errStart, ErrProxyUnavailable) {
			t.Fatalf("silently reassigned: %v", errStart)
		}
		if errBind := r.SetUserProxy(ctx, owner, b.ID); errBind != nil {
			t.Fatal(errBind)
		}
		assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
		assertPrivateScope(t, ctx, r, pool.APIKey, "alpha", "beta")
	})
}

func TestPrivateOAuthRollback(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		p := privateTestProxy(t, r, 1, 1, 0)
		owner := privateTestUser(t, r, "rollback")
		if _, errKey := r.CreateAPIKey(ctx, APIKeyEntryUpdate{APIKey: "collision"}); errKey != nil {
			t.Fatal(errKey)
		}
		claimPrivateLogin(t, r, owner, "pending", "")
		if errCommit := r.CompleteUserOAuth(ctx, owner, "pending", privateTestAuth("alpha", "alpha"), "collision"); errCommit == nil {
			t.Fatal("key collision committed")
		}
		checkOccupancy(t, r, p.ID, 0, 1, 0)
		if _, _, errGet := r.GetAuth(ctx, "alpha"); !errors.Is(errGet, gorm.ErrRecordNotFound) {
			t.Fatalf("orphan: %v", errGet)
		}
		if errFinish := r.FinishUserOAuth(ctx, owner, "pending", false); errFinish != nil {
			t.Fatal(errFinish)
		}
		checkOccupancy(t, r, p.ID, 0, 0, 0)
	})
}

func TestPrivateDatabaseUpgradeFromV22(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		// Rebuild the affected tables using the last versions without ownership.
		for _, model := range []any{&ProxyPoolRecord{}, &UserRecord{}, &UserProxyBinding{}, &AuthRecord{}, &APIKeyRecord{}, &ModelGroupDetailRecord{}, &OAuthSessionRecord{}} {
			if errDrop := r.db.Migrator().DropTable(model); errDrop != nil {
				t.Fatal(errDrop)
			}
		}
		if errSetup := r.db.AutoMigrate(&databaseSnapshotV22UserRecord{}, &databaseSnapshotV22ProxyPoolRecord{},
			&databaseSnapshotV22AuthRecord{}, &databaseSnapshotV22APIKeyRecord{}, &databaseSnapshotV22ModelGroupDetailRecord{}, &databaseSnapshotV22OAuthSessionRecord{}); errSetup != nil {
			t.Fatal(errSetup)
		}
		owner := databaseSnapshotV22UserRecord{Username: "legacy", CreditsUnlimited: true}
		if errInsert := r.db.Create(&owner).Error; errInsert != nil {
			t.Fatal(errInsert)
		}
		proxy := databaseSnapshotV22ProxyPoolRecord{ID: "old", Name: "preserved", ProxyURL: "socks5://192.0.2.7:1080", Enabled: true, LastTestResult: ProxyPoolTestResultPassed}
		if errInsert := r.db.Create(&proxy).Error; errInsert != nil {
			t.Fatal(errInsert)
		}
		if errInsert := r.db.Create(&databaseSnapshotV22APIKeyRecord{APIKey: "legacy", UserID: &owner.ID, Channels: JSONB("[]"), ModelGroups: JSONB("[]")}).Error; errInsert != nil {
			t.Fatal(errInsert)
		}
		if errInsert := r.db.Create(&databaseSnapshotV22AuthRecord{UUID: "public", ID: "public", Index: "public", Provider: "codex", AuthJSON: JSONB(`{"id":"public","provider":"codex","metadata":{"type":"codex"}}`)}).Error; errInsert != nil {
			t.Fatal(errInsert)
		}
		if errGate := r.db.Model(&schemaMigrationRecord{}).Where("id = ?", schemaMigrationRecordID).Update("version", 22).Error; errGate != nil {
			t.Fatal(errGate)
		}
		if r.db.Dialector.Name() == "postgres" {
			// Start the migration with fresh connections, as a new Home binary
			// would. No prepared plans from the initial v23 fixture may survive.
			pool, errPool := r.db.DB()
			if errPool != nil {
				t.Fatal(errPool)
			}
			pool.SetMaxIdleConns(0)
			pool.SetMaxIdleConns(8)
		}
		if errMigrate := AutoMigrate(r.db); errMigrate != nil {
			t.Fatal(errMigrate)
		}
		p, errGet := r.GetProxyPoolItem(ctx, "old")
		if errGet != nil || p.MaxUsers != 0 || p.HealthStatus != ProxyPoolTestResultPassed || p.Name != "preserved" || !p.Enabled {
			t.Fatalf("legacy proxy migration: %v", errGet)
		}
		if _, _, errStart := r.BeginUserOAuth(ctx, owner.ID, "codex", "should-reject", ""); !errors.Is(errStart, ErrProxyCapacity) {
			t.Fatalf("legacy proxy auto-enrolled: %v", errStart)
		}
		if auth, _, errAuth := r.GetAuth(ctx, "public"); errAuth != nil || auth.OwnerUserID != nil {
			t.Fatalf("public credential changed: %v", errAuth)
		}
		if ids, _, errAllowed := r.AllowedDispatchIDsForAPIKeyModel(ctx, "legacy", "model"); errAllowed != nil || ids != nil {
			t.Fatalf("old key restricted: %v", errAllowed)
		}
		checkOccupancy(t, r, "old", 0, 0, 0)
	})
}

func TestPrivateDatabaseSnapshotAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "test.db")
	db := openDatabaseSnapshotSQLiteTestDB(t, path)
	r := NewRepository(db)
	p := privateTestProxy(t, r, 1, 3, 0)
	owner, waiting := privateTestUser(t, r, "owner"), privateTestUser(t, r, "waiting")
	finishPrivateLogin(t, r, owner, "alpha")
	pool := privateTestPoolKey(t, r, owner)
	public := privateTestAuth("public", "shared")
	setCredentialProxy(public, "direct")
	if _, errSave := r.UpsertAuth(ctx, public, "upsert"); errSave != nil {
		t.Fatal(errSave)
	}
	if errAssign := r.SetCredentialProxy(ctx, public.ID, p.ID); errAssign != nil {
		t.Fatal(errAssign)
	}
	setExchangePolicy(t, r, "alpha", 3, map[string]int64{"gpt-5": 2})
	if _, _, errStart := r.BeginUserOAuth(ctx, waiting, "codex", "waiting", ""); errStart != nil {
		t.Fatal(errStart)
	}
	sqlDB, errDB := db.DB()
	if errDB != nil {
		t.Fatal(errDB)
	}
	if errClose := sqlDB.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	reopened := openDatabaseSnapshotSQLiteTestDB(t, path)
	r = NewRepository(reopened)
	assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
	assertPrivateScope(t, ctx, r, pool.APIKey, "alpha")
	checkOccupancy(t, r, p.ID, 2, 1, 2)
	file := filepath.Join(t.TempDir(), "backup.zip")
	if _, errExport := ExportDatabaseSnapshot(ctx, reopened, DatabaseSnapshotExportOptions{Path: file}); errExport != nil {
		t.Fatal(errExport)
	}
	snapshot, errOpen := OpenDatabaseSnapshot(ctx, file)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() {
		if errClose := snapshot.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	restored := openDatabaseSnapshotSQLiteRawTestDB(t, filepath.Join(t.TempDir(), "restored.db"))
	if _, errImport := ImportDatabaseSnapshot(ctx, restored, snapshot, nil); errImport != nil {
		t.Fatal(errImport)
	}
	copyRepo := NewRepository(restored)
	checkOccupancy(t, copyRepo, p.ID, 2, 0, 2)
	assertPrivateScope(t, ctx, copyRepo, "key-alpha", "alpha")
	assertPrivateScope(t, ctx, copyRepo, pool.APIKey, "alpha")
	assertExchangePolicy(t, copyRepo, "alpha", 3, map[string]int64{"gpt-5": 2})
	rows, errGet := copyRepo.UserCredentials(ctx, owner, "alpha")
	if errGet != nil || rows[0].Auth.ProxyURL != p.ProxyURL || rows[0].Key.APIKey != "key-alpha" {
		t.Fatal("lost private binding after restore")
	}
	exported, errExport := listAuthsForExportTx(ctx, restored)
	if errExport != nil || len(exported) != 1 || exported[0].ID != public.ID || exported[0].ProxyURL != "direct" {
		t.Fatalf("plain export did not preserve the public source only: %v", errExport)
	}
	assigned, _, errAssigned := copyRepo.GetAuth(ctx, public.ID)
	if errAssigned != nil || assigned.PoolProxyID != p.ID || assigned.ProxyURL != p.ProxyURL {
		t.Fatalf("lost public assignment after restore: %v", errAssigned)
	}
	if errRelease := copyRepo.SetCredentialProxy(ctx, public.ID, ""); errRelease != nil {
		t.Fatal(errRelease)
	}
	direct, _, errDirect := copyRepo.GetAuth(ctx, public.ID)
	if errDirect != nil || direct.ProxyURL != "direct" || direct.PoolProxyID != "" {
		t.Fatalf("lost public fallback after restore: %v", errDirect)
	}
	checkOccupancy(t, copyRepo, p.ID, 1, 0, 1)
	config, errConfig := copyRepo.LoadConfigSnapshot(ctx)
	if errConfig != nil || config["api-keys"] != nil {
		t.Fatalf("private API key in config: %v", errConfig)
	}
}
func TestPrivateProxyBatchAndCleanup(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		var ids []string
		for i := 1; i <= 3; i++ {
			ids = append(ids, privateTestProxy(t, r, i, 0, 0).ID)
		}
		duplicate, errCreate := r.CreateProxyPoolItem(ctx, ProxyPoolUpdate{Name: "Other", ProxyURL: "socks5h://192.0.2.1:1080"})
		if errCreate != nil {
			t.Fatal(errCreate)
		}
		limit := 1
		if _, errPatch := r.PatchProxyPoolItems(ctx, ids, ProxyPoolPatch{MaxUsers: &limit}); errPatch == nil {
			t.Fatal("opted a duplicate legacy proxy into allocation")
		}
		for _, id := range ids {
			p, errFind := r.GetProxyPoolItem(ctx, id)
			if errFind != nil || p.MaxUsers != 0 {
				t.Fatal("partially applied failed batch")
			}
		}
		if errDelete := r.DeleteProxyPoolItem(ctx, duplicate.ID); errDelete != nil {
			t.Fatal(errDelete)
		}
		if _, errPatch := r.PatchProxyPoolItems(ctx, ids, ProxyPoolPatch{MaxUsers: &limit}); errPatch != nil {
			t.Fatal(errPatch)
		}
		owners := []uint{privateTestUser(t, r, "first"), privateTestUser(t, r, "second"), privateTestUser(t, r, "third")}
		for i, owner := range owners {
			if _, _, errBegin := r.BeginUserOAuth(ctx, owner, "codex", fmt.Sprintf("login-%d", i), ""); errBegin != nil {
				t.Fatal(errBegin)
			}
		}
		// Simulate a restore that omitted one unfinished session.
		if errDelete := r.db.Where("user_id = ?", owners[2]).Delete(&OAuthSessionRecord{}).Error; errDelete != nil {
			t.Fatal(errDelete)
		}
		if _, errCleanup := r.PurgeUserOAuth(ctx, time.Time{}, 5); errCleanup != nil {
			t.Fatal(errCleanup)
		}
		counts, errCounts := r.ProxyOccupancy(ctx)
		if errCounts != nil {
			t.Fatal(errCounts)
		}
		reserved := 0
		for _, o := range counts {
			reserved += o.ReservedUsers
		}
		if reserved != 2 {
			t.Fatalf("active reservations = %d, want 2", reserved)
		}
		enabled := false
		if _, errDisable := r.PatchProxyPoolItems(ctx, ids, ProxyPoolPatch{Enabled: &enabled}); errDisable != nil {
			t.Fatal(errDisable)
		}
		for _, id := range ids {
			checkOccupancy(t, r, id, 0, 0, 0)
		}
		for i, owner := range owners[:2] {
			login, errGet := r.UserOAuthStatus(ctx, owner, fmt.Sprintf("login-%d", i))
			if errGet != nil || login.Status != "cancelled" {
				t.Fatal("batch disable left an active session")
			}
		}
	})
}

func TestPrivateProxyCheckLease(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		listener, errListen := net.Listen("tcp", "127.0.0.1:0")
		if errListen != nil {
			t.Fatal(errListen)
		}
		var connections atomic.Int32
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			for {
				c, errAccept := listener.Accept()
				if errAccept != nil {
					return
				}
				connections.Add(1)
				if errClose := c.Close(); errClose != nil {
					t.Errorf("close probe: %v", errClose)
				}
			}
		}()
		t.Cleanup(func() {
			if errClose := listener.Close(); errClose != nil {
				t.Errorf("close listener: %v", errClose)
			}
			<-exited
		})
		p, errCreate := r.CreateProxyPoolItem(ctx, ProxyPoolUpdate{Name: "local", ProxyURL: "socks5://" + listener.Addr().String(), MaxUsers: 2, CheckIntervalSeconds: 60, FailureThreshold: 2})
		if errCreate != nil {
			t.Fatal(errCreate)
		}
		user := privateTestUser(t, r, "owner")
		finishPrivateLogin(t, r, user, "alpha")
		start := make(chan struct{})
		results := make(chan error, 2)
		for range 2 {
			go func() {
				<-start
				results <- NewRepository(r.db).checkDueProxies(ctx)
			}()
		}
		close(start)
		for range 2 {
			if errCheck := <-results; errCheck != nil {
				t.Fatal(errCheck)
			}
		}
		first, errGet := r.GetProxyPoolItem(ctx, p.ID)
		if errGet != nil || connections.Load() != 1 || first.ConsecutiveFailures != 1 || first.LastTestResult != ProxyPoolTestResultFailed || first.NextCheckAt == nil || first.LastTestedAt == nil || !first.Available() {
			t.Fatalf("one probe and one failure expected, probes=%d, err=%v", connections.Load(), errGet)
		}
		newcomer := privateTestUser(t, r, "new")
		if _, _, errStart := r.BeginUserOAuth(ctx, newcomer, "codex", "blocked", ""); !errors.Is(errStart, ErrProxyCapacity) {
			t.Fatalf("latest failure admitted new user: %v", errStart)
		}
		assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
		if errDue := r.db.Model(p).UpdateColumn("next_check_at", time.Unix(1, 0).UTC()).Error; errDue != nil {
			t.Fatal(errDue)
		}
		if errCheck := r.checkDueProxies(ctx); errCheck != nil {
			t.Fatal(errCheck)
		}
		if _, _, errScope := r.AllowedDispatchIDsForAPIKeyModel(ctx, "key-alpha", "gpt-5"); !errors.Is(errScope, ErrProxyUnavailable) {
			t.Fatalf("health threshold did not block dispatch: %v", errScope)
		}
		if second, errLate := r.MarkProxyPoolTestResult(ctx, p.ID, ProxyPoolTestResultPassed, first.LastTestedAt.Add(-time.Second)); errLate != nil || second.HealthStatus != ProxyPoolTestResultFailed {
			t.Fatal("late success overwrote latest failure")
		}
		if _, errRecover := r.MarkProxyPoolTestResult(ctx, p.ID, ProxyPoolTestResultPassed, time.Time{}); errRecover != nil {
			t.Fatal(errRecover)
		}
		assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
		checkOccupancy(t, r, p.ID, 1, 0, 1)
	})
}
func TestPrivatePublicCatalogCache(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		privateTestProxy(t, r, 1, 1, 0)
		finishPrivateLogin(t, r, privateTestUser(t, r, "owner"), "private")
		if _, errKey := r.CreateAPIKey(ctx, APIKeyEntryUpdate{APIKey: "public-key"}); errKey != nil {
			t.Fatal(errKey)
		}
		// Cross a batch boundary without making a query-count check a load test.
		const size = 256
		rows := make([]AuthRecord, size)
		for i := range rows {
			id := fmt.Sprintf("public-%05d", i)
			rows[i] = AuthRecord{UUID: id, ID: id, Index: id, AuthJSON: JSONB(`{"id":"` + id + `"}`)}
		}
		if errSeed := r.db.CreateInBatches(&rows, 200).Error; errSeed != nil {
			t.Fatal(errSeed)
		}
		var catalogReads int
		if errHook := r.db.Callback().Query().After("gorm:query").Register("test:public-catalog-reads", func(db *gorm.DB) {
			if db.Statement.Table == "auth" && db.RowsAffected >= size {
				catalogReads++
			}
		}); errHook != nil {
			t.Fatal(errHook)
		}
		check := func(want, reads int) {
			t.Helper()
			ids, _, errScope := r.AllowedDispatchIDsForAPIKeyModel(ctx, "public-key", "gpt-5")
			if errScope != nil || len(ids) != want || slices.Contains(ids, "private") || catalogReads != reads {
				t.Fatalf("public IDs=%d, full reads=%d, want %d/%d: %v", len(ids), catalogReads, want, reads, errScope)
			}
			ids[0] = "private" // The caller cannot corrupt the shared catalog.
		}
		for range 10 {
			check(size, 1)
		}
		peer := NewRepository(r.db)
		if _, errAdd := peer.UpsertAuth(ctx, privateTestAuth("another", "another"), "create"); errAdd != nil {
			t.Fatal(errAdd)
		}
		check(size+1, 2)
		if errDelete := peer.SoftDeleteAuth(ctx, "another"); errDelete != nil {
			t.Fatal(errDelete)
		}
		check(size, 3)
	})
}

func TestPrivateChannelAndModelIntersections(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		privateTestProxy(t, r, 1, 2, 0)
		owner := privateTestUser(t, r, "owner")
		finishPrivateLogin(t, r, owner, "alpha")
		finishPrivateLogin(t, r, owner, "beta")
		pool := privateTestPoolKey(t, r, owner)
		if _, errCreate := r.CreateAPIKey(ctx, APIKeyEntryUpdate{APIKey: "legacy", UserID: &owner}); errCreate != nil {
			t.Fatal(errCreate)
		}
		assertPrivateScope(t, ctx, r, "legacy")
		policy, errPolicy := r.ModelAccessForAPIKey(ctx, "legacy")
		if errPolicy != nil || !policy.Allows("", "gpt-5") {
			t.Fatal("public key lost local executor access")
		}
		if ids, errIDs := r.PublicCatalogIDs(ctx); errIDs != nil || ids == nil || len(ids) != 0 {
			t.Fatal("private-only installation exposed public credentials")
		}
		if _, errSave := r.UpsertAuth(ctx, privateTestAuth("public", "public"), "upsert"); errSave != nil {
			t.Fatal(errSave)
		}
		channel := func(name string, targets ...string) uint {
			t.Helper()
			group, errGroup := r.CreateChannelGroup(ctx, name, false)
			if errGroup != nil {
				t.Fatal(errGroup)
			}
			for _, id := range targets {
				if _, errDetail := r.CreateChannelGroupDetail(ctx, group.ID, id); errDetail != nil {
					t.Fatal(errDetail)
				}
			}
			return group.ID
		}
		mixed := channel("mixed", "public", "alpha", "beta")
		excluded := channel("excluded", "public", "beta")
		empty := channel("empty")
		models, errModels := r.CreateModelGroup(ctx, "blocked", false)
		if errModels != nil {
			t.Fatal(errModels)
		}
		if _, errDetail := r.CreateModelGroupDetail(ctx, models.ID, "gpt-5", []uint{excluded}); errDetail != nil {
			t.Fatal(errDetail)
		}
		blocked := []uint{models.ID}
		for _, tc := range []struct {
			name, key        string
			channels, models []uint
			want             []string
		}{
			{"public mixed", "legacy", []uint{mixed}, nil, []string{"public"}},
			{"private mixed", "key-alpha", []uint{mixed}, nil, []string{"alpha"}},
			{"pool mixed", pool.APIKey, []uint{mixed}, nil, []string{"alpha", "beta"}},
			{"pool model scope", pool.APIKey, []uint{mixed}, blocked, []string{"beta"}},
			{"pool empty", pool.APIKey, []uint{empty}, nil, nil},
			{"pool model only", pool.APIKey, nil, blocked, []string{"beta"}},
			{"private without member", "key-alpha", []uint{excluded}, nil, nil},
			{"public empty", "legacy", []uint{empty}, nil, nil},
			{"private empty", "key-alpha", []uint{empty}, nil, nil},
			{"model excludes credential", "key-alpha", []uint{mixed}, blocked, nil},
			{"model includes credential", "key-beta", nil, blocked, []string{"beta"}},
			{"public model excludes private", "legacy", nil, blocked, []string{"public"}},
			{"cleared public", "legacy", nil, nil, []string{"public"}},
			{"cleared private", "key-alpha", nil, nil, []string{"alpha"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, errUpdate := r.UpdateAPIKeyBindings(ctx, tc.key, nil, &tc.channels, &tc.models); errUpdate != nil {
					t.Fatal(errUpdate)
				}
				assertPrivateScope(t, ctx, r, tc.key, tc.want...)
				if len(tc.models) > 0 {
					policy, errRead := r.ModelAccessForAPIKey(ctx, tc.key)
					if errRead != nil || policy.Allows("beta", "other-model") || policy.Allows("public", "other-model") {
						t.Fatalf("model group bypass: %v", errRead)
					}
				}
			})
		}
		if _, errUpdate := r.UpdateAPIKeyBindings(ctx, "key-alpha", nil, &[]uint{mixed}, nil); errUpdate != nil {
			t.Fatal(errUpdate)
		}
		if errDelete := r.DeleteChannelGroup(ctx, mixed); errDelete != nil {
			t.Fatal(errDelete)
		}
		assertPrivateScope(t, ctx, r, "key-alpha")
		assertPrivateScope(t, ctx, r, "key-beta", "beta")
		// Removing the final model-specific channel must not open the model
		// to a credential which that channel had excluded.
		if _, errUpdate := r.UpdateAPIKeyBindings(ctx, "key-alpha", nil, &[]uint{}, &blocked); errUpdate != nil {
			t.Fatal(errUpdate)
		}
		if _, errUpdate := r.UpdateAPIKeyBindings(ctx, "legacy", nil, nil, &blocked); errUpdate != nil {
			t.Fatal(errUpdate)
		}
		if errDelete := r.DeleteChannelGroup(ctx, excluded); errDelete != nil {
			t.Fatal(errDelete)
		}
		assertPrivateScope(t, ctx, r, "key-alpha")
		assertPrivateScope(t, ctx, r, "key-beta")
		assertPrivateScope(t, ctx, r, pool.APIKey)
		assertPrivateScope(t, ctx, r, "legacy", "public")
		if errDelete := r.DeleteModelGroup(ctx, models.ID); errDelete != nil {
			t.Fatal(errDelete)
		}
		if _, errReplace := r.ReplaceAPIKeyEntries(ctx, []APIKeyEntryUpdate{{APIKey: "legacy"}}); errReplace != nil {
			t.Fatal(errReplace)
		}
		for _, key := range []string{"key-alpha", "key-beta", pool.APIKey} {
			assertPrivateScope(t, ctx, r, key)
			ids, models, errScope := r.AllowedDispatchIDsForAPIKeyModel(ctx, key, "previously-forbidden")
			if errScope != nil || ids == nil || len(ids) > 0 || models == nil || len(models) > 0 {
				t.Fatalf("deleted model group must deny all: %v %v %v", ids, models, errScope)
			}
			if _, errReset := r.UpdateAPIKeyBindings(ctx, key, nil, nil, &[]uint{}); errReset != nil {
				t.Fatal(errReset)
			}
		}
		assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
		assertPrivateScope(t, ctx, r, "key-beta", "beta")
		assertPrivateScope(t, ctx, r, pool.APIKey, "alpha", "beta")
		assertPrivateScope(t, ctx, r, "legacy", "public")
		if _, errReplace := r.ReplaceAPIKeyEntries(ctx, []APIKeyEntryUpdate{{APIKey: "key-alpha", UserIDSet: true}}); !errors.Is(errReplace, ErrPrivateCredential) {
			t.Fatalf("cleared dedicated owner via replace: %v", errReplace)
		}
		assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
		config, errConfig := r.LoadConfigSnapshot(ctx)
		if errConfig != nil {
			t.Fatal(errConfig)
		}
		if strings.Contains(string(config[configAPIKeysRootKey]), "key-alpha") {
			t.Fatal("private key included in shared config")
		}
		cached := WithAPIKeyRequestCache(ctx)
		if ok, errValid := r.ValidateAPIKey(cached, "key-alpha"); errValid != nil || !ok {
			t.Fatal("dedicated key unavailable")
		}
		if errDelete := r.ChangeUserCredential(ctx, owner, "alpha", nil); errDelete != nil {
			t.Fatal(errDelete)
		}
		if _, _, errCached := r.AllowedDispatchIDsForAPIKeyModel(cached, "key-alpha", "gpt-5"); !errors.Is(errCached, ErrProxyUnavailable) {
			t.Fatalf("cached key after deletion: %v", errCached)
		}
		assertPrivateScope(t, ctx, r, "legacy", "public")
	})
}
