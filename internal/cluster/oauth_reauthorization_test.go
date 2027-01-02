package cluster

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"gorm.io/gorm"
)

func startPublicRenewal(t *testing.T, r *Repository, id, state string) *OAuthSessionRecord {
	t.Helper()
	target, errTarget := r.PublicOAuthTarget(t.Context(), id)
	if errTarget != nil {
		t.Fatal(errTarget)
	}
	provider := grants.OAuthSessionProvider(target.Provider)
	if provider == "" {
		provider = target.Provider
	}
	session, errSession := NewOAuthSessionRecord(provider, state, map[string]any{"code_verifier": "test-pkce"}, time.Now().UTC())
	if errSession != nil {
		t.Fatal(errSession)
	}
	if errBind := target.Bind(session); errBind != nil {
		t.Fatal(errBind)
	}
	if errSave := r.UpsertOAuthSession(t.Context(), session); errSave != nil {
		t.Fatal(errSave)
	}
	return session
}

func renewalGrant(account, grant string) *sdk.Auth {
	return &sdk.Auth{ID: "provider-generated-id", Provider: "codex", Metadata: map[string]any{
		"account_id": account, "email": account + "@example.org", "uuid": "untrusted",
		"access_token": "access-" + grant, "refresh_token": "refresh-" + grant,
	}}
}

func TestPublicOAuthReauthorization(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		p := privateTestProxy(t, r, 1, 1, 0)
		if errSeed := r.db.Model(&ProxyPoolRecord{}).Where("id = ?", p.ID).Update("proxy_url", p.ProxyURL+"/").Error; errSeed != nil {
			t.Fatal(errSeed)
		}
		original := privateTestAuth("public", "account")
		original.Label, original.Prefix = "custom", "group"
		original.Metadata["filename"] = "uploaded.json"
		original.Metadata["expired"], original.Metadata["last_refresh"] = "old", "old"
		original.Metadata["id_token"] = "stale"
		original.Metadata["token"] = map[string]any{"access_token": "old-nested", "expires_at": "2000-01-01T00:00:00Z"}
		original.Metadata["expires_at"] = "2000-01-01T00:00:00Z"
		original.Metadata[grants.CodexRefreshOutcomeMetadataKey] = map[string]any{"outer": "failed"}
		original.Metadata["chatgptAccountId"] = "ACCOUNT"
		delete(original.Metadata, "account_id")
		original.Metadata["siwc"] = map[string]any{"access_token": "inner-access", "refresh_token": "inner-refresh"}
		original.Renewal = sdk.RenewalSnapshot{RejectedOuter: sdk.OAuthGrantFingerprint("", "test-refresh", "", ""), Failures: 2}
		original.Attributes = map[string]string{"priority": "7", "source": "public.json", "path": "public.json", "access_token": "old-copy"}
		setCredentialProxy(original, "direct")
		if _, errCreate := r.UpsertAuth(ctx, original, "upsert"); errCreate != nil {
			t.Fatal(errCreate)
		}
		if errProxy := r.SetCredentialProxy(ctx, original.ID, p.ID); errProxy != nil {
			t.Fatal(errProxy)
		}
		s := startPublicRenewal(t, r, original.ID, "renew")
		if s.AuthID != original.ID || s.ProxyID != p.ID || s.UserID != nil || strings.Contains(string(s.Data), "test-refresh") || strings.Contains(string(s.Data), p.ProxyURL) {
			t.Fatal("incorrect login binding")
		}
		note := "edited while signing in"
		if _, errPatch := r.PatchProxyPoolItem(ctx, p.ID, ProxyPoolPatch{Note: &note}); errPatch != nil {
			t.Fatal(errPatch)
		}
		nextNode := NewRepository(r.db)
		if errCallback := nextNode.MergeOAuthSessionData(ctx, s.State, map[string]any{"callback_received_at": "received"}); errCallback != nil {
			t.Fatal(errCallback)
		}
		if errRepeat := r.MergeOAuthSessionData(ctx, s.State, map[string]any{"callback_received_at": "again"}); !errors.Is(errRepeat, ErrOAuthSessionNotPending) {
			t.Fatalf("duplicate callback: %v", errRepeat)
		}
		_, before, _, errEdit := r.MutateAuth(ctx, original.ID, "update", func(a *coreauth.Auth) bool {
			a.SetCredentialDisabled(true)
			a.Metadata["note"] = "edited while signing in"
			a.Attributes[refreshLeaseAttribute] = "old-lease"
			return true
		})
		if errEdit != nil {
			t.Fatal(errEdit)
		}
		grant := renewalGrant("account", "new")
		grant.Metadata["siwc"] = map[string]any{"refresh_token": "unexpected"}
		grant.Metadata["use_siwc"] = true
		grant.Metadata["disabled"] = false
		grant.Metadata["plan_type"] = "updated-plan"
		if errCommit := nextNode.CompletePublicOAuthReauthorization(ctx, s.State, grant); errCommit != nil {
			t.Fatal(errCommit)
		}
		if errReplay := r.CompletePublicOAuthReauthorization(ctx, s.State, renewalGrant("account", "replay")); !errors.Is(errReplay, ErrOAuthSessionNotPending) {
			t.Fatalf("replay: %v", errReplay)
		}
		got, after, errGet := r.GetAuth(ctx, original.ID)
		if errGet != nil {
			t.Fatal(errGet)
		}
		if after.Version != before.Version+1 || after.QuotaIdentityVersion != before.QuotaIdentityVersion || !after.CreatedAt.Equal(before.CreatedAt) ||
			got.OwnerUserID != nil || got.PoolProxyID != p.ID || got.ProxyURL != p.ProxyURL || got.OriginalProxyURL != "direct" ||
			!got.Disabled || got.Metadata["disabled"] != true || got.Status != coreauth.StatusDisabled || got.Label != original.Label || got.Prefix != original.Prefix ||
			got.Attributes["priority"] != "7" || got.Metadata["filename"] != "uploaded.json" || got.Metadata["note"] != "edited while signing in" {
			t.Fatal("renewal changed the credential identity, assignment or latest operator settings")
		}
		if got.Metadata["access_token"] != "access-new" || got.Metadata["refresh_token"] != "refresh-new" || got.Metadata["uuid"] != original.ID ||
			got.Renewal.RejectedOuter != "" || got.Renewal.Failures != 0 || got.Attributes[refreshLeaseAttribute] != "" ||
			got.Metadata["siwc"].(map[string]any)["refresh_token"] != "inner-refresh" {
			t.Fatal("renewal did not replace just the outer grant")
		}
		if got.Attributes["access_token"] != "" || got.Attributes["plan_type"] != "updated-plan" || coreauth.IsCodexUseSIWC(got) {
			t.Fatal("stale execution fields or unexpected change of the active grant")
		}
		for _, key := range []string{"expired", "last_refresh", "id_token", "token", "expires_at", grants.CodexRefreshOutcomeMetadataKey} {
			if _, inherited := got.Metadata[key]; inherited {
				t.Fatalf("inherited stale %s", key)
			}
		}
		var events int64
		if errEvents := r.db.Model(&ClusterEventRecord{}).Where("scope = 'auth' AND entity_uuid = ? AND version = ?", original.ID, after.Version).Count(&events).Error; errEvents != nil || events != 1 {
			t.Fatalf("expected one published auth update: %v", errEvents)
		}
		complete, errSession := r.GetOAuthSession(ctx, s.State)
		if errSession != nil || complete == nil || complete.Status != "complete" || complete.AuthID != original.ID || len(complete.Data) != 0 {
			t.Fatalf("completion was not persisted with the credential: %v", errSession)
		}
		rows, errList := r.ListAuths(ctx)
		if errList != nil || len(rows) != 1 {
			t.Fatalf("renewal created another credential: %v", errList)
		}
	})
}

func TestOAuthReauthorizationNeverCreatesOrRevives(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		original := privateTestAuth("public", "account")
		if _, errCreate := r.UpsertAuth(ctx, original, "upsert"); errCreate != nil {
			t.Fatal(errCreate)
		}
		s := startPublicRenewal(t, r, original.ID, "bound")
		// Before targeted logins, every public row with empty status could
		// be exchanged and saved as a new credential by an older node.
		var legacyPending int64
		if errLegacy := r.db.Model(&OAuthSessionRecord{}).Where("user_id IS NULL AND state = ? AND status = ''", s.State).Count(&legacyPending).Error; errLegacy != nil || legacyPending != 0 {
			t.Fatalf("legacy login could consume a reauthorization: %v", errLegacy)
		}
		if errNormal := r.CompleteOAuthSessionWithAuths(ctx, s.State, []*coreauth.Auth{privateTestAuth("other", "account")}); !errors.Is(errNormal, ErrOAuthSessionNotPending) {
			t.Fatalf("ordinary login consumed a targeted session: %v", errNormal)
		}
		if errOverwrite := r.UpsertOAuthSession(ctx, &OAuthSessionRecord{Provider: "codex", State: s.State}); !errors.Is(errOverwrite, ErrOAuthSessionNotPending) {
			t.Fatalf("ordinary login replaced a targeted session: %v", errOverwrite)
		}
		if errDelete := r.SoftDeleteAuth(ctx, original.ID); errDelete != nil {
			t.Fatal(errDelete)
		}
		if errCommit := r.CompletePublicOAuthReauthorization(ctx, s.State, renewalGrant("account", "late")); errCommit == nil {
			t.Fatal("completed a deleted target")
		}
		rows, errList := r.ListAuths(ctx)
		if errList != nil || len(rows) != 0 {
			t.Fatalf("revived deleted credential or created an unrelated one: %v", errList)
		}
		if _, errRestore := r.UpsertAuth(ctx, original, "upsert"); errRestore != nil {
			t.Fatal(errRestore)
		}
		if errCommit := r.CompletePublicOAuthReauthorization(ctx, s.State, renewalGrant("account", "late")); !errors.Is(errCommit, ErrAccountConflict) {
			t.Fatalf("accepted a stale callback after delete and restore: %v", errCommit)
		}
		owner := privateTestUser(t, r, "private")
		privateTestProxy(t, r, 1, 2, 0)
		finishPrivateLogin(t, r, owner, "owned")
		if _, errLookup := r.PublicOAuthTarget(ctx, "owned"); !errors.Is(errLookup, gorm.ErrRecordNotFound) {
			t.Fatalf("private credential accessible to management OAuth: %v", errLookup)
		}
	})
}

func TestAntigravityReauthorizationBindsNestedRefreshToken(t *testing.T) {
	for _, tc := range []struct{ container, key string }{{"token", "refresh_token"}, {"Token", "refreshToken"}} {
		t.Run(tc.container+"/"+tc.key, func(t *testing.T) {
			token := map[string]any{tc.key: "original"}
			a := &coreauth.Auth{ID: "existing", Provider: "antigravity", Metadata: map[string]any{
				"antigravity_account_binding": "account", "access_token": "unchanged", tc.container: token,
			}}
			a.OwnerUserID = new(uint(1))
			before, errBefore := prepareReauthorization(nil, a)
			if errBefore != nil {
				t.Fatal(errBefore)
			}
			token[tc.key] = "rotated"
			after, errAfter := prepareReauthorization(nil, a)
			if errAfter != nil {
				t.Fatal(errAfter)
			}
			if before.digest == after.digest {
				t.Fatal("nested refresh token rotation did not invalidate the login binding")
			}
		})
	}
}

func TestOAuthReauthorizationRejectsStaleSessions(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		original := privateTestAuth("public", "account")
		delete(original.Metadata, "access_token")
		original.Metadata["token"] = map[string]any{"access_token": "nested-original"}
		if _, errCreate := r.UpsertAuth(ctx, original, "upsert"); errCreate != nil {
			t.Fatal(errCreate)
		}
		p := privateTestProxy(t, r, 1, 3, 0)
		for _, state := range []string{"cancelled", "expired", "rotated", "nested", "proxy", "exit", "unavailable"} {
			s := startPublicRenewal(t, r, "public", state)
			switch state {
			case "cancelled":
				if ok, errCancel := r.CancelOAuthSession(ctx, state); errCancel != nil || !ok {
					t.Fatalf("cancel: %v", errCancel)
				}
			case "expired":
				expired := s.CreatedAt.Add(-time.Minute).In(time.FixedZone("UTC+8", 8*60*60))
				if errExpire := r.db.Model(s).Update("expires_at", expired).Error; errExpire != nil {
					t.Fatal(errExpire)
				}
			case "rotated", "nested":
				if _, _, _, errUpdate := r.MutateAuth(ctx, s.AuthID, "update", func(a *coreauth.Auth) bool {
					if state == "nested" {
						a.Metadata["token"] = map[string]any{"access_token": "nested-rotated"}
					} else {
						a.Metadata["refresh_token"] = "already-refreshed"
					}
					return true
				}); errUpdate != nil {
					t.Fatal(errUpdate)
				}
			case "proxy":
				if errSet := r.SetCredentialProxy(ctx, s.AuthID, p.ID); errSet != nil {
					t.Fatal(errSet)
				}
			case "exit":
				replacement := "socks5://192.0.2.2:1080/"
				if _, errMove := r.PatchProxyPoolItem(ctx, p.ID, ProxyPoolPatch{ProxyURL: &replacement}); errMove != nil {
					t.Fatal(errMove)
				}
			case "unavailable":
				if errDisable := r.db.Model(p).Update("enabled", false).Error; errDisable != nil {
					t.Fatal(errDisable)
				}
			}
			_, before, errBefore := r.GetAuth(ctx, s.AuthID)
			if errBefore != nil {
				t.Fatal(errBefore)
			}
			errCommit := NewRepository(r.db).CompletePublicOAuthReauthorization(ctx, state, renewalGrant("account", "late"))
			if errCommit == nil || (state == "exit" && !errors.Is(errCommit, ErrAccountConflict)) {
				t.Fatalf("unexpected callback result after %s: %v", state, errCommit)
			}
			_, after, errAfter := r.GetAuth(ctx, s.AuthID)
			if errAfter != nil || before.Version != after.Version || string(before.AuthJSON) != string(after.AuthJSON) {
				t.Fatalf("invalid session changed the target after %s: %v", state, errAfter)
			}
		}
	})
}

func TestPublicOAuthReauthorizationPreUpgradeBinding(t *testing.T) {
	const base = "socks5://192.0.2.1:1080"
	const socks5h = "socks5h://192.0.2.1:1080"
	for _, tc := range []struct {
		name, explicit, effective, replacement string
		rotate                                 bool
		wantErr                                error
	}{
		{name: "canonical", explicit: base, effective: base},
		{name: "explicit root", explicit: base + "/", effective: base + "/"},
		{name: "explicit socks5h root", explicit: socks5h + "/", effective: socks5h + "/"},
		{name: "inherited root", effective: base + "/"},
		{name: "inherited socks5h root removed", effective: socks5h + "/", replacement: socks5h},
		{name: "inherited root removed", effective: base + "/", replacement: base},
		{name: "inherited root added", effective: base, replacement: base + "/"},
		{name: "scheme changed", effective: base + "/", replacement: socks5h, wantErr: ErrAccountConflict},
		{name: "HTTP root removed", effective: "http://192.0.2.1:8080/", replacement: "http://192.0.2.1:8080", wantErr: ErrAccountConflict},
		{name: "route changed", effective: base + "/", replacement: "socks5://192.0.2.2:1080/", wantErr: ErrAccountConflict},
		{name: "grant changed", explicit: base + "/", effective: base + "/", rotate: true, wantErr: ErrAccountConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ctx := newOAuthSessionTestRepository(t)
			original := privateTestAuth("public", "account")
			setCredentialProxy(original, tc.explicit)
			if _, errSave := r.UpsertAuth(ctx, original, "upsert"); errSave != nil {
				t.Fatal(errSave)
			}
			if tc.explicit == "" {
				if errSet := r.UpsertConfigValue(ctx, "requests", map[string]any{"proxy-url": tc.effective}); errSet != nil {
					t.Fatal(errSet)
				}
			}
			a, _, errGet := r.GetAuth(ctx, original.ID)
			if errGet != nil {
				t.Fatal(errGet)
			}
			// Reproduce the pre-normalization wire format independently of Bind.
			target, errTarget := reauthorizationTarget(a)
			if errTarget != nil {
				t.Fatal(errTarget)
			}
			raw, errMarshal := json.Marshal([]any{a.ID, a.Provider, a.OwnerUserID, a.CredentialIdentityVersion,
				target, sdk.AuthGrantFingerprint(a.OAuthCredential()), coreauth.AccessTokenSHA256(a),
				a.PoolProxyID, tc.explicit, tc.effective, a.LastRefreshedAt.UTC()})
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			// An older peer checks exactly one digest, using the stored URL spelling.
			startPublicRenewal(t, r, a.ID, "renew")
			peer := NewRepository(r.db)
			s, errSession := peer.GetOAuthSession(ctx, "renew")
			if errSession != nil || s == nil {
				t.Fatalf("missing session on peer: %v", errSession)
			}
			data, errData := OAuthSessionData(s)
			if errData != nil {
				t.Fatal(errData)
			}
			if data[oauthBindingKey] != hashValue(string(raw)) {
				t.Fatal("pre-upgrade peer would reject the stored binding")
			}
			if tc.replacement != "" {
				if errSet := r.UpsertConfigValue(ctx, "requests", map[string]any{"proxy-url": tc.replacement}); errSet != nil {
					t.Fatal(errSet)
				}
			}
			if tc.rotate {
				a.Metadata["access_token"] = "rotated"
				if _, errSave := r.UpsertAuth(ctx, a, "update"); errSave != nil {
					t.Fatal(errSave)
				}
			}
			if errCommit := peer.CompletePublicOAuthReauthorization(ctx, s.State, renewalGrant("account", "new")); !errors.Is(errCommit, tc.wantErr) {
				t.Fatalf("completion error = %v, want %v", errCommit, tc.wantErr)
			}
		})
	}
}

func TestReviewOAuthTargetDuringProxyNormalization(t *testing.T) {
	r, ctx := newOAuthSessionTestRepository(t)
	p := privateTestProxy(t, r, 1, 1, 0)
	if errSeed := r.db.Model(&ProxyPoolRecord{}).Where("id = ?", p.ID).Update("proxy_url", p.ProxyURL+"/").Error; errSeed != nil {
		t.Fatal(errSeed)
	}
	original := privateTestAuth("public", "account")
	if _, errSave := r.UpsertAuth(ctx, original, "upsert"); errSave != nil {
		t.Fatal(errSave)
	}
	if errBind := r.SetCredentialProxy(ctx, original.ID, p.ID); errBind != nil {
		t.Fatal(errBind)
	}
	session := startPublicRenewal(t, r, original.ID, "renew")

	// Commit normalization between the credential and proxy reads.
	const callback = "test:normalize-oauth-proxy"
	patched := false
	queries := r.db.Callback().Query()
	if errRegister := queries.After("gorm:query").Register(callback, func(db *gorm.DB) {
		if patched || db.Statement.Table != "auth" || db.Error != nil {
			return
		}
		patched = true
		note := "edited while signing in"
		if _, errPatch := r.PatchProxyPoolItem(ctx, p.ID, ProxyPoolPatch{Note: &note}); errPatch != nil {
			t.Fatal(errPatch)
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() {
		if errRemove := queries.Remove(callback); errRemove != nil {
			t.Error(errRemove)
		}
	})
	target, errTarget := r.PublicOAuthTarget(ctx, original.ID)
	if errTarget != nil {
		t.Fatal(errTarget)
	}
	if !patched || !target.Matches(session) {
		t.Fatal("expected the original OAuth binding to match after concurrent proxy normalization")
	}
}

func TestPublicOAuthReauthorizationLegacySOCKSRoot(t *testing.T) {
	note := "edited while signing in"
	for _, tc := range []struct {
		name    string
		scheme  string
		mutate  func(t *testing.T, r *Repository, p, other *ProxyPoolRecord, authID string)
		wantErr error
	}{
		{
			name:   "socks5 note edit",
			scheme: "socks5",
			mutate: func(t *testing.T, r *Repository, p, _ *ProxyPoolRecord, _ string) {
				if _, errPatch := r.PatchProxyPoolItem(t.Context(), p.ID, ProxyPoolPatch{Note: &note}); errPatch != nil {
					t.Fatal(errPatch)
				}
			},
		},
		{
			name:   "socks5h note edit",
			scheme: "socks5h",
			mutate: func(t *testing.T, r *Repository, p, _ *ProxyPoolRecord, _ string) {
				if _, errPatch := r.PatchProxyPoolItem(t.Context(), p.ID, ProxyPoolPatch{Note: &note}); errPatch != nil {
					t.Fatal(errPatch)
				}
			},
		},
		{
			name:   "socks5 real address change",
			scheme: "socks5",
			mutate: func(t *testing.T, r *Repository, p, _ *ProxyPoolRecord, _ string) {
				replacement := "socks5://192.0.2.9:1080/"
				if _, errPatch := r.PatchProxyPoolItem(t.Context(), p.ID, ProxyPoolPatch{ProxyURL: &replacement}); errPatch != nil {
					t.Fatal(errPatch)
				}
			},
			wantErr: ErrAccountConflict,
		},
		{
			name:   "socks5h real address change",
			scheme: "socks5h",
			mutate: func(t *testing.T, r *Repository, p, _ *ProxyPoolRecord, _ string) {
				replacement := "socks5h://192.0.2.9:1080/"
				if _, errPatch := r.PatchProxyPoolItem(t.Context(), p.ID, ProxyPoolPatch{ProxyURL: &replacement}); errPatch != nil {
					t.Fatal(errPatch)
				}
			},
			wantErr: ErrAccountConflict,
		},
		{
			name:   "socks5 to socks5h scheme change",
			scheme: "socks5",
			mutate: func(t *testing.T, r *Repository, p, _ *ProxyPoolRecord, _ string) {
				replacement := "socks5h://192.0.2.1:1080"
				if _, errPatch := r.PatchProxyPoolItem(t.Context(), p.ID, ProxyPoolPatch{ProxyURL: &replacement}); errPatch != nil {
					t.Fatal(errPatch)
				}
			},
			wantErr: ErrAccountConflict,
		},
		{
			name:   "socks5h to socks5 scheme change",
			scheme: "socks5h",
			mutate: func(t *testing.T, r *Repository, p, _ *ProxyPoolRecord, _ string) {
				replacement := "socks5://192.0.2.1:1080"
				if _, errPatch := r.PatchProxyPoolItem(t.Context(), p.ID, ProxyPoolPatch{ProxyURL: &replacement}); errPatch != nil {
					t.Fatal(errPatch)
				}
			},
			wantErr: ErrAccountConflict,
		},
		{
			name:   "socks5h rebind to another proxy",
			scheme: "socks5h",
			mutate: func(t *testing.T, r *Repository, _, other *ProxyPoolRecord, authID string) {
				if errRebind := r.SetCredentialProxy(t.Context(), authID, other.ID); errRebind != nil {
					t.Fatal(errRebind)
				}
			},
			wantErr: ErrAccountConflict,
		},
		{
			name:   "socks5h release proxy binding",
			scheme: "socks5h",
			mutate: func(t *testing.T, r *Repository, _, _ *ProxyPoolRecord, authID string) {
				if errRelease := r.SetCredentialProxy(t.Context(), authID, ""); errRelease != nil {
					t.Fatal(errRelease)
				}
			},
			wantErr: ErrAccountConflict,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ctx := newOAuthSessionTestRepository(t)
			baseURL := tc.scheme + "://192.0.2.1:1080"
			legacyURL := baseURL + "/"
			p, errProxy := r.CreateProxyPoolItem(ctx, ProxyPoolUpdate{Name: "primary", ProxyURL: baseURL, MaxUsers: 1})
			if errProxy != nil {
				t.Fatal(errProxy)
			}
			other, errOther := r.CreateProxyPoolItem(ctx, ProxyPoolUpdate{Name: "secondary", ProxyURL: tc.scheme + "://192.0.2.2:1080", MaxUsers: 1})
			if errOther != nil {
				t.Fatal(errOther)
			}
			if errSeed := r.db.Model(&ProxyPoolRecord{}).Where("id = ?", p.ID).Update("proxy_url", legacyURL).Error; errSeed != nil {
				t.Fatal(errSeed)
			}
			original := privateTestAuth("public", "account")
			setCredentialProxy(original, "direct")
			if _, errSave := r.UpsertAuth(ctx, original, "upsert"); errSave != nil {
				t.Fatal(errSave)
			}
			if errBind := r.SetCredentialProxy(ctx, original.ID, p.ID); errBind != nil {
				t.Fatal(errBind)
			}

			session := startPublicRenewal(t, r, original.ID, "renew")
			tc.mutate(t, r, p, other, original.ID)

			_, before, errBefore := r.GetAuth(ctx, original.ID)
			if errBefore != nil {
				t.Fatal(errBefore)
			}
			target, errTarget := r.PublicOAuthTarget(ctx, original.ID)
			if errTarget != nil {
				t.Fatal(errTarget)
			}
			if tc.wantErr == nil {
				if !target.Matches(session) {
					t.Fatal("note edit on legacy SOCKS proxy invalidated OAuth reauthorization binding")
				}
			} else if target.Matches(session) {
				t.Fatal("non-equivalent change preserved OAuth reauthorization binding")
			}

			errCommit := NewRepository(r.db).CompletePublicOAuthReauthorization(ctx, session.State, renewalGrant("account", "new"))
			if tc.wantErr != nil {
				if !errors.Is(errCommit, tc.wantErr) {
					t.Fatalf("CompletePublicOAuthReauthorization() error = %v, want %v", errCommit, tc.wantErr)
				}
				_, after, errAfter := r.GetAuth(ctx, original.ID)
				if errAfter != nil || after.Version != before.Version || string(after.AuthJSON) != string(before.AuthJSON) {
					t.Fatalf("rejected callback mutated credential: %v", errAfter)
				}
				return
			}
			if errCommit != nil {
				t.Fatalf("CompletePublicOAuthReauthorization() error = %v", errCommit)
			}
			got, after, errAfter := r.GetAuth(ctx, original.ID)
			if errAfter != nil || after.Version != before.Version+1 ||
				got.PoolProxyID != p.ID || got.ProxyURL != baseURL || got.OriginalProxyURL != "direct" ||
				got.Metadata["access_token"] != "access-new" || got.Metadata["refresh_token"] != "refresh-new" {
				t.Fatalf("reauthorization did not persist normalized binding and grant: auth=%+v err=%v", got, errAfter)
			}
			storedProxy, errGetProxy := r.GetProxyPoolItem(ctx, p.ID)
			if errGetProxy != nil || storedProxy.ProxyURL != baseURL || storedProxy.Note != note {
				t.Fatalf("proxy record did not persist normalized URL and note: proxy=%+v err=%v", storedProxy, errGetProxy)
			}
			completed, errSession := r.GetOAuthSession(ctx, session.State)
			if errSession != nil || completed == nil || completed.Status != "complete" || completed.AuthID != original.ID {
				t.Fatalf("session completion was not persisted: %v", errSession)
			}
		})
	}
}

func TestOAuthReauthorizationCompetingLogins(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		if _, errCreate := r.UpsertAuth(ctx, privateTestAuth("public", "account"), "upsert"); errCreate != nil {
			t.Fatal(errCreate)
		}
		first := startPublicRenewal(t, r, "public", "first")
		second := startPublicRenewal(t, r, "public", "second")
		start, results := make(chan struct{}), make(chan error, 2)
		for _, state := range []string{first.State, second.State} {
			go func() {
				<-start
				results <- NewRepository(r.db).CompletePublicOAuthReauthorization(ctx, state, renewalGrant("account", state))
			}()
		}
		close(start)
		var successes int
		for range 2 {
			if errCommit := <-results; errCommit == nil {
				successes++
			} else if !errors.Is(errCommit, ErrAccountConflict) {
				t.Fatalf("unexpected error from competing login: %v", errCommit)
			}
		}
		a, record, errGet := r.GetAuth(ctx, "public")
		if errGet != nil || successes != 1 || record.Version != 2 {
			t.Fatalf("competing logins committed %d times: %v", successes, errGet)
		}
		for _, state := range []string{first.State, second.State} {
			s, errSession := r.GetOAuthSession(ctx, state)
			if errSession != nil || s == nil || (s.Status == "complete") != (a.Metadata["refresh_token"] == "refresh-"+state) {
				t.Fatalf("session and grant disagree: %v", errSession)
			}
		}
	})
}

func TestPrivateReauthorizationFencesOldGrants(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		privateTestProxy(t, r, 1, 1, 0)
		owner := privateTestUser(t, r, "owner")
		finishPrivateLogin(t, r, owner, "account")
		for _, state := range []string{"old", "new"} {
			claimPrivateLogin(t, r, owner, state, "account")
			var s OAuthSessionRecord
			if errGet := r.db.Where("state = ?", state).Take(&s).Error; errGet != nil || strings.Contains(string(s.Data), "test-pkce") {
				t.Fatalf("private claim retained exchange data: %v", errGet)
			}
			if errManage := r.CompletePublicOAuthReauthorization(ctx, state, renewalGrant("account", "public")); !errors.Is(errManage, ErrOAuthSessionNotPending) {
				t.Fatalf("public login accepted private state: %v", errManage)
			}
		}
		if errUpgrade := r.CompleteUserOAuth(ctx, owner, "new", renewalAuth("new"), ""); errUpgrade != nil {
			t.Fatal(errUpgrade)
		}
		if errStale := r.CompleteUserOAuth(ctx, owner, "old", renewalAuth("old"), ""); !errors.Is(errStale, ErrAccountConflict) {
			t.Fatalf("stale private login accepted: %v", errStale)
		}
		items, errGet := r.UserCredentials(ctx, owner, "account")
		if errGet != nil || len(items) != 1 || items[0].Key.APIKey != "key-account" || items[0].Auth.Metadata["refresh_token"] != "new" {
			t.Fatalf("credential changed after a stale callback: %v", errGet)
		}
	})
}

func renewalAuth(token string) *coreauth.Auth {
	a := privateTestAuth("account", "account")
	a.Metadata["refresh_token"] = token
	return a
}

func TestKimiReauthorizationAcrossPools(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner := privateTestUser(t, r, "owner")
		p := privateTestProxy(t, r, 1, 1, 0)
		grant := func(id, device string) *coreauth.Auth {
			return &coreauth.Auth{ID: id, Index: id, Provider: "kimi", Status: coreauth.StatusActive, Metadata: map[string]any{
				"type": "kimi", "domain": "kimi.com", "device_id": device, "access_token": "access-" + device, "refresh_token": "refresh-" + device,
			}}
		}
		claim := func(state, target string) {
			t.Helper()
			if _, _, errBegin := r.BeginUserOAuth(ctx, owner, "kimi", state, target); errBegin != nil {
				t.Fatal(errBegin)
			}
			if errPrepare := r.PrepareUserOAuth(ctx, owner, state, nil); errPrepare != nil {
				t.Fatal(errPrepare)
			}
			if _, _, errClaim := r.ClaimUserOAuth(ctx, owner, state); errClaim != nil {
				t.Fatal(errClaim)
			}
		}
		claim("new", "")
		if errSave := r.CompleteUserOAuth(ctx, owner, "new", grant("private", "first"), "key-private"); errSave != nil {
			t.Fatal(errSave)
		}
		original := grant("public", "second")
		original.Metadata["base_url"] = "https://custom.example.org"
		original.Metadata["scope"] = "previous"
		original.Attributes = map[string]string{"device_id": "previous", "scope": "previous"}
		original.SetCredentialDisabled(true)
		if _, errSave := r.UpsertAuth(ctx, original, "upsert"); errSave != nil {
			t.Fatal(errSave)
		}
		claim("private-login", "private")
		s := startPublicRenewal(t, r, "public", "public-login")

		// Fail the final session write after the new fingerprint was bound.
		injected := errors.New("session write failed")
		if errRegister := r.db.Callback().Update().Before("gorm:update").Register("test:fail-kimi", func(db *gorm.DB) {
			if db.Statement.Table == (OAuthSessionRecord{}).TableName() {
				db.AddError(injected)
			}
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
		if errSave := r.CompleteUserOAuth(ctx, owner, "private-login", grant("private", "discarded"), ""); !errors.Is(errSave, injected) {
			t.Fatalf("expected session write failure: %v", errSave)
		}
		if errRemove := r.db.Callback().Update().Remove("test:fail-kimi"); errRemove != nil {
			t.Fatal(errRemove)
		}
		stored, record, errRead := r.GetAuth(ctx, "private")
		if errRead != nil || record.Version != 1 || stored.Metadata["device_id"] != "first" ||
			stored.PrivateGrantIdentity != privateIdentity(grant("private", "first")) {
			t.Fatalf("rollback lost the original private grant: %v", errRead)
		}

		// A single device grant cannot be adopted into both pools.
		start, results := make(chan struct{}), make(chan error, 2)
		go func() {
			<-start
			results <- NewRepository(r.db).CompleteUserOAuth(ctx, owner, "private-login", grant("private", "shared"), "")
		}()
		go func() {
			<-start
			results <- NewRepository(r.db).CompletePublicOAuthReauthorization(ctx, s.State, grant("generated", "shared").OAuthCredential())
		}()
		close(start)
		first, second := <-results, <-results
		if !((first == nil && errors.Is(second, ErrAccountConflict)) || (second == nil && errors.Is(first, ErrAccountConflict))) {
			t.Fatalf("expected exactly one grant adoption, got %v and %v", first, second)
		}
		checkOccupancy(t, r, p.ID, 1, 0, 1)
		assertPrivateScope(t, ctx, r, "key-private", "private")
		for _, device := range []string{"third", "fourth"} {
			next := startPublicRenewal(t, r, "public", device)
			incoming := grant("generated", device)
			incoming.Metadata["base_url"] = "https://api.kimi.com"
			if errCommit := r.CompletePublicOAuthReauthorization(ctx, next.State, incoming.OAuthCredential()); errCommit != nil {
				t.Fatal(errCommit)
			}
		}
		current, _, errGet := r.GetAuth(ctx, "public")
		if errGet != nil || !current.Disabled || current.Metadata["base_url"] != "https://custom.example.org" || current.Metadata["device_id"] != "fourth" ||
			current.Metadata["scope"] != nil || current.Attributes["device_id"] != "" || current.Attributes["scope"] != "" {
			t.Fatalf("repeated recovery lost public credential settings: %v", errGet)
		}
	})
}

func TestOAuthReauthorizationRequiresCompleteMatchingGrant(t *testing.T) {
	r, ctx := newOAuthSessionTestRepository(t)
	for _, tc := range []struct {
		provider   string
		old, fresh map[string]any
	}{
		{"codex", map[string]any{"account_id": "account"}, map[string]any{"account_id": "different", "refresh_token": "rotated"}},
		{"codex", map[string]any{"account_id": "account"}, map[string]any{"account_id": "account"}},
		{"codex", map[string]any{"account_id": "account", "email": "owner@example.org"}, map[string]any{"account_id": "account", "refresh_token": "rotated", "email": "other@example.org"}},
		{"claude", map[string]any{"account_uuid": "user", "organization_uuid": "tenant"}, map[string]any{"account_uuid": "user", "organization_uuid": "other", "refresh_token": "rotated"}},
		{"xai", map[string]any{"sub": "Subject"}, map[string]any{"sub": "subject", "refresh_token": "rotated"}},
		{"devin", map[string]any{"user_id": "user", "session_token": "old-session"}, map[string]any{"user_id": "user"}},
		{"meta", map[string]any{"email": "user@example.org", "dca_token": "dca:old"}, map[string]any{"email": "user@example.org", "refresh_token": "rotated"}},
		{"kimi", map[string]any{"domain": "kimi.com"}, map[string]any{"domain": "kimi.ai", "refresh_token": "rotated"}},
		{"kimi-ai", map[string]any{"domain": "kimi.ai"}, map[string]any{"domain": "kimi.com", "refresh_token": "rotated"}},
		{"kimi", map[string]any{"email": "owner@example.org"}, map[string]any{"email": "other@example.org", "refresh_token": "rotated"}},
		{"kimi-ai", map[string]any{"device_id": "first"}, map[string]any{"device_id": "second"}},
		{"kimi", map[string]any{}, map[string]any{"access_token": "", "refresh_token": "rotated"}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			id := t.Name()
			tc.old["type"], tc.old["auth_kind"] = tc.provider, "oauth"
			tc.old["access_token"], tc.old["refresh_token"] = "old", "old-refresh"
			tc.fresh["auth_kind"] = "oauth"
			if _, set := tc.fresh["access_token"]; !set {
				tc.fresh["access_token"] = "new"
			}
			before, errSave := r.UpsertAuth(ctx, &coreauth.Auth{ID: id, Index: id, Provider: tc.provider, Metadata: tc.old}, "upsert")
			if errSave != nil {
				t.Fatal(errSave)
			}
			s := startPublicRenewal(t, r, id, id)
			errCommit := r.CompletePublicOAuthReauthorization(ctx, s.State, &sdk.Auth{Provider: tc.provider, Metadata: tc.fresh})
			if !errors.Is(errCommit, ErrAccountConflict) {
				t.Fatalf("accepted an incomplete or unrelated login: %v", errCommit)
			}
			_, after, errAfter := r.GetAuth(ctx, id)
			if errAfter != nil || after.Version != before.Version || string(after.AuthJSON) != string(before.AuthJSON) {
				t.Fatalf("rejected login changed the original grant: %v", errAfter)
			}
		})
	}
}

func TestOAuthReauthorizationRollsBackGrantAndEvent(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		before, errCreate := r.UpsertAuth(ctx, privateTestAuth("public", "account"), "upsert")
		if errCreate != nil {
			t.Fatal(errCreate)
		}
		s := startPublicRenewal(t, r, "public", "rollback")
		injected := errors.New("session write failed")
		if errRegister := r.db.Callback().Update().Before("gorm:update").Register("test:fail-reauthorization", func(db *gorm.DB) {
			if db.Statement.Table == (OAuthSessionRecord{}).TableName() {
				db.AddError(injected)
			}
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
		if errComplete := r.CompletePublicOAuthReauthorization(ctx, s.State, renewalGrant("account", "new")); !errors.Is(errComplete, injected) {
			t.Fatalf("expected session write failure: %v", errComplete)
		}
		a, after, errGet := r.GetAuth(ctx, s.AuthID)
		if errGet != nil || after.Version != before.Version || a.Metadata["refresh_token"] != "test-refresh" {
			t.Fatalf("rolled back login changed the credential: %v", errGet)
		}
		var count int64
		if errEvents := r.db.Model(&ClusterEventRecord{}).Where("scope = 'auth' AND entity_uuid = ? AND version > ?", s.AuthID, before.Version).Count(&count).Error; errEvents != nil || count != 0 {
			t.Fatalf("rolled back login published an auth event: %v", errEvents)
		}
		pending, errSession := r.GetOAuthSession(ctx, s.State)
		if errSession != nil || !pending.PendingManagementOAuth() || len(pending.Data) == 0 {
			t.Fatalf("rolled back login closed the session: %v", errSession)
		}
	})
}

func TestOAuthReauthorizationRepairsOnlyRenewedGrant(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		for _, useSIWC := range []bool{false, true} {
			id := "outer"
			if useSIWC {
				id = "siwc"
			}
			original := privateTestAuth(id, "account")
			original.Status, original.StatusMessage, original.Unavailable = coreauth.StatusError, "unauthorized", true
			original.LastError = &coreauth.Error{Code: "unauthorized", HTTPStatus: 401}
			original.LastRefreshError = &coreauth.Error{Code: "authentication_error", HTTPStatus: 401}
			original.NextRetryAfter = time.Now().UTC().Add(time.Hour)
			original.Metadata["siwc"] = map[string]any{"refresh_token": "inner", "access_token": "siwc-access", "client_id": "issued"}
			original.Metadata["use_siwc"] = useSIWC
			original.Renewal.RejectedOuter = sdk.OAuthGrantFingerprint("", "test-refresh", "", "")
			if useSIWC {
				original.Renewal.RejectedSIWC = sdk.OAuthGrantFingerprint("", "inner", "", "")
			}
			if _, errSave := r.UpsertAuth(ctx, original, "upsert"); errSave != nil {
				t.Fatal(errSave)
			}
			s := startPublicRenewal(t, r, id, id)
			if errCommit := r.CompletePublicOAuthReauthorization(ctx, s.State, renewalGrant("account", "new")); errCommit != nil {
				t.Fatal(errCommit)
			}
			got, _, errGet := r.GetAuth(ctx, id)
			if errGet != nil || got.Renewal.RejectedOuter != "" || got.Renewal.RejectedSIWC != original.Renewal.RejectedSIWC || coreauth.IsCodexUseSIWC(got) != useSIWC {
				t.Fatalf("incorrect active grant or rejection state after %s: %v", id, errGet)
			}
			if useSIWC {
				if !got.Unavailable || got.LastError == nil || got.LastRefreshError == nil {
					t.Fatal("outer renewal cleared an active SIWC rejection")
				}
			} else if got.Unavailable || got.Status != coreauth.StatusActive || got.LastError != nil || got.LastRefreshError != nil || !got.NextRetryAfter.IsZero() {
				t.Fatal("renewed primary grant still unavailable after login")
			}
		}
	})
}
