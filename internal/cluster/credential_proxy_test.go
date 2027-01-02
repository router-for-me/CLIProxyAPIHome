package cluster

import (
	"errors"
	"strings"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"gorm.io/gorm"
)

func TestUnifiedProxyPerCredential(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner := privateTestUser(t, r, "owner")
		pool := privateTestPoolKey(t, r, owner)
		a := privateTestProxy(t, r, 1, 1, 10)
		b := privateTestProxy(t, r, 2, 2, 0)
		if finishPrivateLogin(t, r, owner, "alpha") != a.ProxyURL || finishPrivateLogin(t, r, owner, "beta") != b.ProxyURL {
			t.Fatal("credentials of the same user did not split across available exits")
		}
		for _, p := range []*ProxyPoolRecord{a, b} {
			info, errRead := r.UserProxyInfo(ctx, 0, p.ID)
			if errRead != nil || info[owner].Status != "mixed" || info[owner].ProxyID != "" || len(info[owner].Assignments) != 2 {
				t.Fatalf("missing split assignments: %v", errRead)
			}
		}
		public := privateTestAuth("public", "shared")
		const original = "socks5://192.0.2.9:1080"
		setCredentialProxy(public, original)
		if _, errSave := r.UpsertAuth(ctx, public, "upsert"); errSave != nil {
			t.Fatal(errSave)
		}
		checkOccupancy(t, r, b.ID, 1, 0, 1)
		if errAssign := r.SetCredentialProxy(ctx, public.ID, b.ID); errAssign != nil {
			t.Fatal(errAssign)
		}
		peer := NewRuntimeAdapter(r, "peer")
		if !errors.Is(peer.VerifyPublicDispatch(ctx, public), ErrProxyUnavailable) {
			t.Fatal("peer dispatched an old unassigned cache entry")
		}
		counts, errCount := r.ProxyOccupancy(ctx)
		if errCount != nil || counts[b.ID].PublicCredentials != 1 || counts[b.ID].Remaining(b) != 0 {
			t.Fatalf("mixed pool occupancy: %v", errCount)
		}
		// Reauthorization does not consume another slot, even when both exits are full.
		if claimPrivateLogin(t, r, owner, "renew-alpha", "alpha") != a.ProxyURL ||
			claimPrivateLogin(t, r, owner, "renew-beta", "beta") != b.ProxyURL {
			t.Fatal("reauthorization switched exits")
		}
		checkOccupancy(t, r, a.ID, 1, 0, 1)
		checkOccupancy(t, r, b.ID, 2, 0, 2)
		if errMove := r.SetUserProxy(ctx, owner, b.ID); !errors.Is(errMove, ErrProxyCapacity) {
			t.Fatalf("batch move exceeded capacity: %v", errMove)
		}
		if errMove := r.SetCredentialProxy(ctx, "alpha", b.ID); !errors.Is(errMove, ErrProxyCapacity) {
			t.Fatalf("single move exceeded capacity: %v", errMove)
		}
		for _, state := range []string{"renew-alpha", "renew-beta"} {
			s, errStatus := r.UserOAuthStatus(ctx, owner, state)
			if errStatus != nil || s.Status != "exchanging" {
				t.Fatalf("failed move cancelled a login: %v", errStatus)
			}
		}
		current, _, errGet := r.GetAuth(ctx, public.ID)
		if errGet != nil || current.PoolProxyID != b.ID || current.ProxyURL != b.ProxyURL || current.OwnerUserID != nil {
			t.Fatalf("wrong public routing: %v", errGet)
		}
		configured := ConfiguredCredential(current)
		if configured.ProxyURL != original || configured.Metadata["proxy_url"] != original || current.Metadata["proxy_url"] != b.ProxyURL {
			t.Fatal("config export exposed or mutated the override")
		}
		disabled := false
		if _, errDisable := r.PatchProxyPoolItem(ctx, b.ID, ProxyPoolPatch{Enabled: &disabled}); errDisable != nil {
			t.Fatal(errDisable)
		}
		assertPrivateScope(t, ctx, r, pool.APIKey, "alpha")
		if _, _, errAccess := r.AllowedDispatchIDsForAPIKeyModel(ctx, "key-beta", "gpt-5"); !errors.Is(errAccess, ErrProxyUnavailable) {
			t.Fatalf("dedicated key failed open: %v", errAccess)
		}
		if !errors.Is(r.CheckPrivateProxy(ctx, current), ErrProxyUnavailable) {
			t.Fatal("managed public credential used a disabled exit")
		}
		checkOccupancy(t, r, b.ID, 2, 0, 2)
		enabled := true
		replacement := "socks5://192.0.2.3:1080"
		if _, errChange := r.PatchProxyPoolItem(ctx, b.ID, ProxyPoolPatch{Enabled: &enabled, ProxyURL: &replacement}); errChange != nil {
			t.Fatal(errChange)
		}
		if !errors.Is(r.CheckPrivateProxy(ctx, current), ErrProxyUnavailable) {
			t.Fatal("cached public credential used a stale exit")
		}
		for _, id := range []string{"public", "beta"} {
			auth, _, errRead := r.GetAuth(ctx, id)
			if errRead != nil || auth.ProxyURL != replacement || r.CheckPrivateProxy(ctx, auth) != nil {
				t.Fatalf("new exit not applied to %s: %v", id, errRead)
			}
		}
		if errRelease := r.SetCredentialProxy(ctx, public.ID, ""); errRelease != nil {
			t.Fatal(errRelease)
		}
		restored, _, errRestored := r.GetAuth(ctx, public.ID)
		if errRestored != nil || restored.ProxyURL != original || restored.PoolProxyID != "" || restored.OriginalProxyURL != "" {
			t.Fatalf("lost original route: %v", errRestored)
		}
		claimPrivateLogin(t, r, owner, "second-renew-beta", "beta")
		if errMove := r.SetCredentialProxy(ctx, "alpha", b.ID); errMove != nil {
			t.Fatal(errMove)
		}
		for state, expected := range map[string]string{"renew-alpha": "cancelled", "second-renew-beta": "exchanging"} {
			s, errStatus := r.UserOAuthStatus(ctx, owner, state)
			if errStatus != nil || s.Status != expected {
				t.Fatalf("incorrect cancellation for %s: %v", state, errStatus)
			}
		}
		checkOccupancy(t, r, a.ID, 0, 0, 0)
		checkOccupancy(t, r, b.ID, 2, 0, 2)
		if errRelease := r.SetCredentialProxy(ctx, "alpha", ""); errRelease != nil {
			t.Fatal(errRelease)
		}
		assertPrivateScope(t, ctx, r, pool.APIKey, "beta")
		checkOccupancy(t, r, b.ID, 1, 0, 1)
	})
}

func TestUnifiedProxyDispatchAcrossSOCKSNormalization(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		p := privateTestProxy(t, r, 1, 2, 0)
		legacy := p.ProxyURL + "/"
		if errSeed := r.db.Model(&ProxyPoolRecord{}).Where("id = ?", p.ID).Update("proxy_url", legacy).Error; errSeed != nil {
			t.Fatal(errSeed)
		}
		owner := privateTestUser(t, r, "owner")
		finishPrivateLogin(t, r, owner, "private")
		if _, errCreate := r.UpsertAuth(ctx, privateTestAuth("public", "shared"), "upsert"); errCreate != nil {
			t.Fatal(errCreate)
		}
		if errBind := r.SetCredentialProxy(ctx, "public", p.ID); errBind != nil {
			t.Fatal(errBind)
		}

		// Keep the peer's cached public credential and an in-flight private dispatch.
		peer := NewRuntimeAdapter(NewRepository(r.db), "peer")
		public, errPublic := peer.GetFullAuth(ctx, "public")
		if errPublic != nil || public == nil || public.ProxyURL != legacy {
			t.Fatalf("expected legacy public binding: %v", errPublic)
		}
		private, errPrivate := peer.GetFullAuth(ctx, "private")
		if errPrivate != nil || private == nil || private.ProxyURL != legacy {
			t.Fatalf("expected legacy private binding: %v", errPrivate)
		}
		note := "edited"
		otherScheme := "socks5h://192.0.2.1:1080"
		otherHost := "socks5://192.0.2.2:1080"
		for _, tc := range []struct {
			name    string
			patch   ProxyPoolPatch
			wantURL string
			wantErr error
		}{
			{"note only", ProxyPoolPatch{Note: &note}, p.ProxyURL, nil},
			{"scheme changed", ProxyPoolPatch{ProxyURL: &otherScheme}, otherScheme, ErrProxyUnavailable},
			{"host changed", ProxyPoolPatch{ProxyURL: &otherHost}, otherHost, ErrProxyUnavailable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, errPatch := r.PatchProxyPoolItem(ctx, p.ID, tc.patch)
				if errPatch != nil || got == nil || got.ProxyURL != tc.wantURL {
					t.Fatalf("unexpected stored proxy after edit: %v", errPatch)
				}
				if errVerify := peer.VerifyPublicDispatch(ctx, public); !errors.Is(errVerify, tc.wantErr) {
					t.Errorf("public dispatch error = %v, want %v", errVerify, tc.wantErr)
				}
				if errVerify := peer.VerifyPrivateDispatch(ctx, "key-private", private); !errors.Is(errVerify, tc.wantErr) {
					t.Errorf("private dispatch error = %v, want %v", errVerify, tc.wantErr)
				}
			})
		}
	})
}

func TestUnifiedPublicConfiguredRoutes(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner := privateTestUser(t, r, "owner")
		p := privateTestProxy(t, r, 1, 2, 0)
		if errSet := r.UpsertConfigValue(ctx, "requests", map[string]any{"proxy-url": p.ProxyURL}); errSet != nil {
			t.Fatal(errSet)
		}
		for _, id := range []string{"explicit", "inherited", "outside"} {
			auth := privateTestAuth(id, id)
			switch id {
			case "explicit":
				setCredentialProxy(auth, strings.Replace(p.ProxyURL, "socks5:", "socks5h:", 1)+"/")
			case "outside":
				setCredentialProxy(auth, "socks5://192.0.2.9:1080")
			}
			if saved, errSave := r.UpsertAuth(ctx, auth, "upsert"); errSave != nil || saved.ProxyID != "" {
				t.Fatalf("public credential auto-assigned: %v", errSave)
			}
		}
		checkOccupancy(t, r, p.ID, 2, 0, 2)
		if _, _, errBegin := r.BeginUserOAuth(ctx, owner, "codex", "overfull", ""); !errors.Is(errBegin, ErrProxyCapacity) {
			t.Fatalf("ignored configured public routes: %v", errBegin)
		}
		if _, errImport := r.UpsertAuth(ctx, privateTestAuth("extra", "extra"), "upsert"); !errors.Is(errImport, ErrProxyCapacity) {
			t.Fatalf("a new inherited route exceeded capacity: %v", errImport)
		}
		outside, _, errGet := r.GetAuth(ctx, "outside")
		if errGet != nil {
			t.Fatal(errGet)
		}
		setCredentialProxy(outside, p.ProxyURL)
		if errPatch := r.PatchAuthAndConcurrency(ctx, AuthConcurrencyPatchRequest{CredentialID: outside.ID, Auth: outside, AuthChanged: true}); !errors.Is(errPatch, ErrProxyCapacity) {
			t.Fatalf("a public URL edit exceeded capacity: %v", errPatch)
		}
		if _, _, errMissing := r.GetAuth(ctx, "extra"); !errors.Is(errMissing, gorm.ErrRecordNotFound) {
			t.Fatalf("failed import was not rolled back: %v", errMissing)
		}
		checkOccupancy(t, r, p.ID, 2, 0, 2)
		if errPin := r.SetCredentialProxy(ctx, "explicit", p.ID); errPin != nil {
			t.Fatal(errPin)
		}
		checkOccupancy(t, r, p.ID, 2, 0, 2)
		q := privateTestProxy(t, r, 2, 1, 0)
		if errMove := r.SetCredentialProxy(ctx, "inherited", q.ID); errMove != nil {
			t.Fatal(errMove)
		}
		finishPrivateLogin(t, r, owner, "alpha")
		if errRestore := r.SetCredentialProxy(ctx, "inherited", ""); !errors.Is(errRestore, ErrProxyCapacity) {
			t.Fatalf("restoring a full fallback succeeded: %v", errRestore)
		}
		checkOccupancy(t, r, q.ID, 1, 0, 1)
		if errDelete := r.SoftDeleteAuth(ctx, "explicit"); errDelete != nil {
			t.Fatal(errDelete)
		}
		if errRestore := r.SetCredentialProxy(ctx, "inherited", ""); errRestore != nil {
			t.Fatal(errRestore)
		}
		checkOccupancy(t, r, p.ID, 2, 0, 2)
		checkOccupancy(t, r, q.ID, 0, 0, 0)
	})
}

func TestUnifiedConcurrentAssignment(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner := privateTestUser(t, r, "alice")
		p := privateTestProxy(t, r, 1, 1, 0)
		if _, errCreate := r.UpsertAuth(ctx, privateTestAuth("public", "admin"), "upsert"); errCreate != nil {
			t.Fatal(errCreate)
		}
		peer := NewRepository(r.db.Session(&gorm.Session{NewDB: true}))
		start := make(chan struct{})
		done := make(chan error, 2)
		go func() {
			<-start
			done <- peer.SetCredentialProxy(ctx, "public", p.ID)
		}()
		go func() {
			<-start
			_, _, errStart := r.BeginUserOAuth(ctx, owner, "codex", "race", "")
			done <- errStart
		}()
		close(start)
		first, second := <-done, <-done
		if (first == nil) == (second == nil) || !errors.Is(errors.Join(first, second), ErrProxyCapacity) {
			t.Fatalf("one slot should admit exactly one assignment: %v, %v", first, second)
		}
		counts, errCount := r.ProxyOccupancy(ctx)
		if errCount != nil || counts[p.ID].Used() != 1 || counts[p.ID].PublicCredentials+counts[p.ID].ReservedUsers != 1 {
			t.Fatalf("incorrect final occupancy: %v", errCount)
		}
	})
}

func TestUnifiedCapacityReductionKeepsAssignments(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner := privateTestUser(t, r, "alice")
		p := privateTestProxy(t, r, 1, 3, 0)
		finishPrivateLogin(t, r, owner, "alpha")
		finishPrivateLogin(t, r, owner, "beta")
		public := privateTestAuth("public", "shared")
		setCredentialProxy(public, p.ProxyURL)
		if _, errSave := r.UpsertAuth(ctx, public, "upsert"); errSave != nil {
			t.Fatal(errSave)
		}
		reduced := 1
		if _, errPatch := r.PatchProxyPoolItem(ctx, p.ID, ProxyPoolPatch{MaxUsers: &reduced}); errPatch != nil {
			t.Fatal(errPatch)
		}
		for _, id := range []string{"alpha", "beta", "public"} {
			auth, _, errGet := r.GetAuth(ctx, id)
			if errGet != nil || auth.ProxyURL != p.ProxyURL || (auth.PoolProxyID == p.ID) != (id != "public") {
				t.Fatalf("capacity reduction changed binding for %s: %v", id, errGet)
			}
		}
		checkOccupancy(t, r, p.ID, 3, 0, 3)
		if _, _, errBegin := r.BeginUserOAuth(ctx, owner, "codex", "overfull", ""); !errors.Is(errBegin, ErrProxyCapacity) {
			t.Fatalf("overfull proxy admitted another grant: %v", errBegin)
		}
	})
}

func TestUnifiedPublicProviderBatch(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		a := privateTestProxy(t, r, 1, 1, 0)
		b := privateTestProxy(t, r, 2, 1, 0)
		const first = "11111111-1111-4111-8111-111111111111"
		const second = "22222222-2222-4222-8222-222222222222"
		write := func(one, two string) error {
			auths := []*coreauth.Auth{
				{ID: first, Index: first, Provider: "gemini", ProxyURL: one, Attributes: map[string]string{"source": "config:gemini[first]", "api_key": "first"}},
				{ID: second, Index: second, Provider: "gemini", ProxyURL: two, Attributes: map[string]string{"source": "config:gemini[second]", "api_key": "second"}},
			}
			return r.ReconcileProviderAuths(ctx, "gemini-api-key", auths, nil)
		}
		if errStart := write(a.ProxyURL, b.ProxyURL); errStart != nil {
			t.Fatal(errStart)
		}
		if errSwap := write(b.ProxyURL, a.ProxyURL); errSwap != nil {
			t.Fatalf("an equal swap must be atomic: %v", errSwap)
		}
		if errOver := write(a.ProxyURL, a.ProxyURL); !errors.Is(errOver, ErrProxyCapacity) {
			t.Fatalf("over-capacity config accepted: %v", errOver)
		}
		for id, p := range map[string]*ProxyPoolRecord{first: b, second: a} {
			auth, _, errGet := r.GetAuth(ctx, id)
			if errGet != nil || auth.ProxyURL != p.ProxyURL || auth.PoolProxyID != "" {
				t.Fatalf("rejected swap changed public source: %v", errGet)
			}
			checkOccupancy(t, r, p.ID, 1, 0, 1)
		}
		if errAssign := r.SetCredentialProxy(ctx, first, b.ID); errAssign != nil {
			t.Fatal(errAssign)
		}
		if errEdit := write("direct", a.ProxyURL); errEdit != nil {
			t.Fatal(errEdit)
		}
		pinned, _, errPinned := r.GetAuth(ctx, first)
		if errPinned != nil || pinned.PoolProxyID != b.ID || pinned.ProxyURL != b.ProxyURL || ConfiguredCredential(pinned).ProxyURL != "direct" {
			t.Fatalf("provider reconciliation overwrote the assignment: %v", errPinned)
		}
		if errRelease := r.SetCredentialProxy(ctx, first, ""); errRelease != nil {
			t.Fatal(errRelease)
		}
		checkOccupancy(t, r, b.ID, 0, 0, 0)
	})
}

func TestUnifiedProxyAddressChanges(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner := privateTestUser(t, r, "owner")
		a := privateTestProxy(t, r, 1, 1, 0)
		finishPrivateLogin(t, r, owner, "alpha")
		public := privateTestAuth("public", "admin")
		// The original OAuth import format stored a hyphenated metadata key.
		legacyURL := "socks5://192.0.2.9:1080"
		public.Metadata["proxy-url"] = legacyURL
		if _, errWrite := r.UpsertAuth(ctx, public, "upsert"); errWrite != nil {
			t.Fatal(errWrite)
		}
		if _, errEdit := r.PatchProxyPoolItem(ctx, a.ID, ProxyPoolPatch{ProxyURL: &legacyURL}); !errors.Is(errEdit, ErrProxyCapacity) {
			t.Fatalf("moving to an occupied address exceeded capacity: %v", errEdit)
		}
		original, _, errOriginal := r.GetAuth(ctx, "alpha")
		if errOriginal != nil || original.ProxyURL != a.ProxyURL {
			t.Fatalf("failed address change was not atomic: %v", errOriginal)
		}
		first := privateTestProxy(t, r, 9, 0, 0)
		second := privateTestProxy(t, r, 9, 0, 0)
		creds, errList := r.ListAuths(ctx)
		if errList != nil {
			t.Fatal(errList)
		}
		info, errInfo := r.CredentialProxies(ctx, creds)
		if errInfo != nil || info["public"].ProxyID != "" || info["public"].EffectiveProxyID == "" {
			t.Fatalf("missing configured route on a legacy public credential: %v", errInfo)
		}
		if first.ID != info["public"].EffectiveProxyID {
			first, second = second, first
		}
		checkOccupancy(t, r, first.ID, 1, 0, 1)
		checkOccupancy(t, r, second.ID, 0, 0, 0)
		if errDelete := r.DeleteProxyPoolItem(ctx, second.ID); errDelete != nil {
			t.Fatal(errDelete)
		}
		if errBusy := r.DeleteProxyPoolItem(ctx, first.ID); !errors.Is(errBusy, ErrProxyInUse) {
			t.Fatalf("deleted an active public route: %v", errBusy)
		}
	})
}
