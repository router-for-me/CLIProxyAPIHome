package cluster

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func TestPrivatePoolConcurrentCreation(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		owner := privateTestUser(t, r, "alice")
		const attempts = 8
		start := make(chan struct{})
		results := make(chan error, attempts)
		for i := range attempts {
			go func() {
				peer := NewRepository(r.db)
				secret := fmt.Sprintf("sk_pool_candidate_%d", i)
				<-start
				_, errCreate := peer.CreateAPIKeyForUser(t.Context(), owner, APIKeyUserUpdate{PrivatePool: true, APIKey: &secret})
				results <- errCreate
			}()
		}
		close(start)
		created := 0
		for range attempts {
			if errCreate := <-results; errCreate == nil {
				created++
			} else if !errors.Is(errCreate, ErrAPIKeyExists) {
				t.Errorf("create pool: %v", errCreate)
			}
		}
		rows, errRead := r.ListAPIKeyRecordsForUser(t.Context(), owner)
		if errRead != nil || created != 1 || len(rows) != 1 || !rows[0].PrivatePool {
			t.Fatalf("created %d, active keys %d: %v", created, len(rows), errRead)
		}
	})
}

func TestPrivatePoolMembership(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner, other := privateTestUser(t, r, "alice"), privateTestUser(t, r, "bob")
		pool := privateTestPoolKey(t, r, owner)
		if _, errPublic := r.UpsertAuth(ctx, privateTestAuth("public", "admin"), "upsert"); errPublic != nil {
			t.Fatal(errPublic)
		}
		assertPrivateScope(t, ctx, r, pool.APIKey)
		policy, errPolicy := r.ModelAccessForAPIKey(ctx, pool.APIKey)
		if errPolicy != nil || policy.Allows("", "gpt-5") || policy.AllowLocalExecutors {
			t.Fatal("empty private pool permitted local execution")
		}
		privateTestProxy(t, r, 1, 3, 0)
		finishPrivateLogin(t, r, owner, "alpha")
		assertPrivateScope(t, ctx, r, pool.APIKey, "alpha")
		finishPrivateLogin(t, r, other, "gamma")
		finishPrivateLogin(t, r, owner, "beta")
		assertPrivateScope(t, ctx, r, pool.APIKey, "alpha", "beta")
		assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
		assertPrivateScope(t, ctx, r, privateTestPoolKey(t, r, other).APIKey, "gamma")
		adapter := NewRuntimeAdapter(r, "worker")
		for _, id := range []string{"alpha", "beta", "gamma", "public"} {
			auth, _, errGet := r.GetAuth(ctx, id)
			if errGet != nil {
				t.Fatal(errGet)
			}
			if ok := adapter.VerifyPrivateDispatch(ctx, pool.APIKey, auth) == nil; ok != (id == "alpha" || id == "beta") {
				t.Fatalf("unexpected final dispatch check for %s", id)
			}
		}
		disabled := true
		if errDisable := r.ChangeUserCredential(ctx, owner, "alpha", &disabled); errDisable != nil {
			t.Fatal(errDisable)
		}
		assertPrivateScope(t, ctx, r, pool.APIKey, "beta")
		ids, _, errUsage := r.AllowedUsageIDsForAPIKeyModel(ctx, pool.APIKey, "gpt-5")
		if errUsage != nil || !slices.Equal(ids, []string{"alpha", "beta"}) {
			t.Fatalf("completed usage scope = %v: %v", ids, errUsage)
		}
		if errDelete := r.ChangeUserCredential(ctx, owner, "beta", nil); errDelete != nil {
			t.Fatal(errDelete)
		}
		assertPrivateScope(t, ctx, r, pool.APIKey)
		if errDelete := r.ChangeUserCredential(ctx, owner, "alpha", nil); errDelete != nil {
			t.Fatal(errDelete)
		}
		assertPrivateScope(t, ctx, r, pool.APIKey)
		finishPrivateLogin(t, r, owner, "delta")
		assertPrivateScope(t, ctx, r, pool.APIKey, "delta")
		if errDelete := r.DeleteUser(ctx, owner); errDelete != nil {
			t.Fatal(errDelete)
		}
		if ok, errKey := r.ValidateAPIKey(ctx, pool.APIKey); ok || errKey != nil {
			t.Fatal("pool key survived owner deletion")
		}
	})
}

func TestPrivatePoolMutationAndRevocation(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		owner, other := privateTestUser(t, r, "alice"), privateTestUser(t, r, "bob")
		privateTestProxy(t, r, 1, 2, 0)
		finishPrivateLogin(t, r, owner, "alpha")
		key := privateTestPoolKey(t, r, owner)
		next := "sk_pool_rotated"
		update := APIKeyUserUpdate{APIKey: &next, PrivatePool: true}
		if _, errCreate := r.CreateAPIKeyForUser(ctx, owner, update); !errors.Is(errCreate, ErrAPIKeyExists) {
			t.Fatalf("duplicate pool: %v", errCreate)
		}
		if _, errOther := r.UpdateAPIKeyForUser(ctx, other, 0, "", update); !errors.Is(errOther, gorm.ErrRecordNotFound) {
			t.Fatalf("other user rotation: %v", errOther)
		}
		if _, errReassign := r.UpdateAPIKeyBindings(ctx, key.APIKey, &other, nil, nil); !errors.Is(errReassign, ErrPrivateCredential) {
			t.Fatalf("changed pool owner: %v", errReassign)
		}
		if _, errReplace := r.ReplaceAPIKeyEntries(ctx, []APIKeyEntryUpdate{{APIKey: key.APIKey, UserIDSet: true}}); !errors.Is(errReplace, ErrPrivateCredential) {
			t.Fatalf("unbound pool owner: %v", errReplace)
		}
		if _, errReplace := r.ReplaceAPIKeyEntries(ctx, []APIKeyEntryUpdate{{APIKey: "public-key"}}); errReplace != nil {
			t.Fatal(errReplace)
		}
		if errReplace := r.ReplaceConfigSnapshot(ctx, map[string]any{"api-keys": []string{"public-key"}}); errReplace != nil {
			t.Fatal(errReplace)
		}
		config, errConfig := r.LoadConfigSnapshot(ctx)
		if errConfig != nil || strings.Contains(string(config[configAPIKeysRootKey]), key.APIKey) {
			t.Fatalf("shared config failed to exclude private pool: %v", errConfig)
		}
		assertPrivateScope(t, ctx, r, key.APIKey, "alpha")
		cached := WithAPIKeyRequestCache(ctx)
		if ok, errKey := r.ValidateAPIKey(cached, key.APIKey); !ok || errKey != nil {
			t.Fatal("pool key not available")
		}
		rotated, errRotate := r.UpdateAPIKeyForUser(ctx, owner, 0, "", update)
		if errRotate != nil || rotated.ID != key.ID {
			t.Fatalf("rotation: %v", errRotate)
		}
		if _, _, errCached := r.AllowedDispatchIDsForAPIKeyModel(cached, key.APIKey, "gpt-5"); !errors.Is(errCached, ErrProxyUnavailable) {
			t.Fatalf("cached key admitted after rotation: %v", errCached)
		}
		assertPrivateScope(t, ctx, r, next, "alpha")
		if errDelete := r.DeleteUserPrivatePoolKey(ctx, owner); errDelete != nil {
			t.Fatal(errDelete)
		}
		for _, old := range []string{key.APIKey, next} {
			if _, errCreate := r.CreateAPIKeyForUser(ctx, other, APIKeyUserUpdate{APIKey: &old}); errCreate == nil {
				t.Fatal("recovered a retired private key as a public key")
			}
			if _, errImport := r.UpsertAPIKeys(ctx, []string{old}); !errors.Is(errImport, ErrPrivateCredential) {
				t.Fatalf("import of retired pool key: %v", errImport)
			}
		}
		assertPrivateScope(t, ctx, r, "key-alpha", "alpha")
	})
}

func TestAPIKeyPrefixCompatibility(t *testing.T) {
	ctx := t.Context()
	r, _ := newOAuthSessionTestRepository(t)
	owner := privateTestUser(t, r, "owner")
	privateTestProxy(t, r, 1, 1, 0)
	finishPrivateLogin(t, r, owner, "alpha")
	// A pre-upgrade custom value must retain its original public scope.
	legacy := APIKeyRecord{APIKey: "sk_pool_legacy", UserID: &owner, Channels: JSONB("[]"), ModelGroups: JSONB("[]")}
	if errInsert := r.db.Create(&legacy).Error; errInsert != nil {
		t.Fatal(errInsert)
	}
	assertPrivateScope(t, ctx, r, legacy.APIKey)
	if _, errReplace := r.ReplaceAPIKeyEntries(ctx, []APIKeyEntryUpdate{{APIKey: legacy.APIKey}}); errReplace != nil {
		t.Fatal(errReplace)
	}
	for _, value := range []string{"sk_pool_reserved", "sk_private_reserved"} {
		if _, errCreate := r.CreateAPIKey(ctx, APIKeyEntryUpdate{APIKey: value}); !errors.Is(errCreate, ErrAPIKeyPrefix) {
			t.Fatalf("accepted mismatched prefix at creation: %v", errCreate)
		}
		if _, errUpdate := r.UpdateAPIKey(ctx, APIKeySelector{ID: legacy.ID}, APIKeyAdminUpdate{APIKey: &value}); !errors.Is(errUpdate, ErrAPIKeyPrefix) {
			t.Fatalf("accepted mismatched prefix at update: %v", errUpdate)
		}
		if _, errReplace := r.ReplaceAPIKeyEntries(ctx, []APIKeyEntryUpdate{{APIKey: value}}); !errors.Is(errReplace, ErrAPIKeyPrefix) {
			t.Fatalf("accepted mismatched prefix in replacement: %v", errReplace)
		}
		if _, errImport := r.UpsertAPIKeys(ctx, []string{value}); !errors.Is(errImport, ErrAPIKeyPrefix) {
			t.Fatalf("accepted mismatched prefix in import: %v", errImport)
		}
	}
	pool := privateTestPoolKey(t, r, owner)
	value := "sk_public_reserved"
	if _, errUpdate := r.UpdateAPIKey(ctx, APIKeySelector{ID: pool.ID}, APIKeyAdminUpdate{APIKey: &value}); !errors.Is(errUpdate, ErrAPIKeyPrefix) {
		t.Fatalf("accepted public prefix on private key: %v", errUpdate)
	}
	assertPrivateScope(t, ctx, r, pool.APIKey, "alpha")
	assertPrivateScope(t, ctx, r, legacy.APIKey)
}

func TestDatabaseSnapshotV21PreservesPublicKeyScope(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	source := openDatabaseSnapshotSQLiteTestDB(t, filepath.Join(dir, "source.db"))
	repo := NewRepository(source)
	owner := privateTestUser(t, repo, "owner")
	// A legacy user key may already use the prefix reserved for new pool keys.
	legacy := APIKeyRecord{APIKey: "sk_pool_legacy", UserID: &owner, Channels: JSONB("[]"), ModelGroups: JSONB("[]")}
	if errCreate := source.Create(&legacy).Error; errCreate != nil {
		t.Fatal(errCreate)
	}
	path := filepath.Join(dir, "v21.zip")
	if _, errExport := exportDatabaseSnapshotVersion(ctx, source, path, 21); errExport != nil {
		t.Fatal(errExport)
	}
	snapshot, errOpen := OpenDatabaseSnapshot(ctx, path)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() {
		if errClose := snapshot.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	target := openDatabaseSnapshotSQLiteRawTestDB(t, filepath.Join(dir, "target.db"))
	if _, errImport := ImportDatabaseSnapshot(ctx, target, snapshot, nil); errImport != nil {
		t.Fatal(errImport)
	}
	restored := NewRepository(target)
	if _, errPublic := restored.UpsertAuth(ctx, privateTestAuth("public", "admin"), "upsert"); errPublic != nil {
		t.Fatal(errPublic)
	}
	privateTestProxy(t, restored, 1, 1, 0)
	finishPrivateLogin(t, restored, owner, "alpha")
	pool := privateTestPoolKey(t, restored, owner)
	assertPrivateScope(t, ctx, restored, legacy.APIKey, "public")
	assertPrivateScope(t, ctx, restored, "key-alpha", "alpha")
	assertPrivateScope(t, ctx, restored, pool.APIKey, "alpha")
}
