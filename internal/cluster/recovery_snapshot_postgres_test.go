package cluster

import (
	"bytes"
	"database/sql"
	"errors"
	"maps"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"gorm.io/gorm"
)

func TestPostgresRuntimeConfigSnapshot(t *testing.T) {
	repo, ctx, _ := newPostgresLifecycleFixture(t)
	db := repo.db
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Exec(`INSERT INTO api_key (api_key, private_pool, auth_id, deleted_at, created_at, updated_at) VALUES
		('public-z', false, NULL, NULL, now(), now()), ('removed-one', false, NULL, now(), now(), now()),
		('private-one', true, NULL, NULL, now(), now()), ('linked-one', false, 'linked', NULL, now(), now()),
		(' public-z ', false, NULL, NULL, now(), now()), ('public-a', false, NULL, NULL, now(), now())`).Error)
	must(db.Create(&ConfigRecord{Key: configAPIKeysRootKey, Value: JSONB(`["ignored-key"]`)}).Error)
	must(repo.UpsertConfigValue(ctx, "debug", true))
	must(repo.UpsertConfigValue(ctx, "plugins", map[string]any{"enabled": true, "sync-revision": 999,
		"store-auth": []any{map[string]any{"match": "https://downloads.example/", "token-env": "TEST_STORE_AUTH"}}}))
	must(repo.AppendEvent(ctx, pluginStoreAuthEventScope, "update", "9", 1))
	must(repo.AppendEvent(ctx, "unrelated", "update", "10", 2))
	must(db.Exec(`INSERT INTO credential_concurrency_observation_barrier (id, revision, updated_at)
		VALUES (1, 4567, now()) ON CONFLICT (id) DO UPDATE SET revision = excluded.revision`).Error)
	check := func() {
		t.Helper()
		// A pinned connection uses the original projection and reads.
		var want []byte
		must(db.Connection(func(tx *gorm.DB) error {
			var errLoad error
			_, want, errLoad = NewRepository(tx).LoadConfigAsRuntimeConfig(ctx)
			return errLoad
		}))
		_, got, errLoad := repo.LoadConfigAsRuntimeConfig(ctx)
		must(errLoad)
		if !bytes.Equal(got, want) {
			t.Fatal("combined runtime configuration differs from the pinned connection")
		}
		if bytes.Count(got, []byte("public-z")) != 1 || bytes.Index(got, []byte("public-z")) >= bytes.Index(got, []byte("public-a")) {
			t.Fatal("ordinary key ordering or normalization changed")
		}
		for _, invalid := range []string{"private-one", "linked-one", "ignored-key", "removed-one", "TEST_STORE_AUTH", "store-auth", "sync-revision"} {
			if bytes.Contains(got, []byte(invalid)) {
				t.Fatal("runtime configuration included an excluded key or plugin store setting")
			}
		}
	}
	check()
	must(db.Exec("DELETE FROM credential_concurrency_observation_barrier").Error)
	check()
	must(db.Exec("DELETE FROM lifecycle_config").Error)
	if _, _, errLoad := repo.LoadConfigAsRuntimeConfig(ctx); !errors.Is(errLoad, gorm.ErrRecordNotFound) {
		t.Fatalf("missing lifecycle configuration: %v", errLoad)
	}
}

func TestPostgresDiscoverySnapshot(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 0)
	ctx, db, handler := t.Context(), f.repo.db, f.handlers[0]
	check := func(name string, master bool) {
		t.Helper()
		got, current, errRead := handler.ClusterNodes(ctx, nil)
		if errRead != nil {
			t.Fatal(errRead)
		}
		// Changed-set notifications still use the separate master lookup.
		want, homes, errNotify := handler.ClusterNodes(ctx, HomeSet{})
		if errNotify != nil || !bytes.Equal(got, want) || !maps.Equal(current, homes) {
			t.Fatalf("%s: discovery differs from the notification path, error %v", name, errNotify)
		}
		if bytes.Contains(got, []byte(`"is_master":true`)) != master {
			t.Fatalf("%s: expected master present = %t", name, master)
		}
		if duplicate, _, errRepeat := handler.ClusterNodes(ctx, current); errRepeat != nil || duplicate != nil {
			t.Fatalf("%s: unchanged discovery was not suppressed: %v", name, errRepeat)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if errExec := db.Exec(query, args...).Error; errExec != nil {
			t.Fatal(errExec)
		}
	}
	check("valid", true)
	exec("UPDATE cluster SET is_master = true WHERE ip = ?", f.homes[1].IP)
	check("duplicate", false)
	if errFence := f.repo.FenceHomeIncarnation(ctx, f.homes[1], "test"); errFence != nil {
		t.Fatal(errFence)
	}
	exec("UPDATE cluster SET is_master = true WHERE ip = ?", f.homes[1].IP)
	check("duplicate on fenced process", false)
	exec("UPDATE cluster SET is_master = false WHERE ip = ?", f.homes[1].IP)
	check("single", true)
	exec("UPDATE cluster_master_gate SET lease_until = clock_timestamp() - interval '1 second'")
	check("expired lease", false)
	exec("UPDATE cluster_master_gate SET lease_until = clock_timestamp() + interval '1 minute', term = 0")
	check("invalid term", false)
	exec("UPDATE cluster_master_gate SET term = 2, master_key = 'other'")
	check("different incarnation", false)
	exec("DELETE FROM cluster_master_gate")
	check("missing gate", false)
}

// Count protocol exchanges, including standalone prepares and transaction
// boundaries, without retaining SQL, configuration values or bind parameters.
type recoveryWireCounter struct{ ready, parses, binds int }

func (w *recoveryWireCounter) Write(p []byte) (int, error) {
	switch {
	case bytes.HasPrefix(p, []byte("B\tReadyForQuery\t")):
		w.ready++
	case bytes.HasPrefix(p, []byte("F\tParse\t")):
		w.parses++
	case bytes.HasPrefix(p, []byte("F\tBind\t")):
		w.binds++
	}
	return len(p), nil
}

func TestPostgresRecoveryExchanges(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 1)
	ctx, db := t.Context(), f.repo.db
	pool, errDB := db.DB()
	if errDB != nil {
		t.Fatal(errDB)
	}
	// Drop the fixture's prepared statements. Let the pool do its initial
	// health check before tracing the first use of each recovery query.
	pool.SetMaxIdleConns(0)
	pool.SetMaxIdleConns(1)
	pool.SetMaxOpenConns(1)
	if errPing := pool.PingContext(ctx); errPing != nil {
		t.Fatal(errPing)
	}
	var takeover *gateTransactionTrace
	if errRegister := db.Callback().Query().Before("gorm:query").Register("test:takeover-trace", func(tx *gorm.DB) {
		if trace, ok := tx.Logger.(*gateTransactionTrace); ok && trace.operation == "membership_takeover" {
			takeover = trace
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	var wire recoveryWireCounter
	if errTrace := db.Connection(func(tx *gorm.DB) error {
		return tx.Statement.ConnPool.(*sql.Conn).Raw(func(v any) error {
			v.(*lifecyclePostgresConn).Conn.Conn().PgConn().Frontend().Trace(&wire, pgproto3.TracerOptions{SuppressTimestamps: true})
			return nil
		})
	}); errTrace != nil {
		t.Fatal(errTrace)
	}
	member := f.members[0]
	request := SubscribeMembershipRequest{
		Fingerprint: member.CertificateFingerprint, NodeID: member.NodeID, Home: f.homes[0],
		ProtocolVersion: 1, LifecycleConfigRevision: member.LifecycleConfigRevision, Takeover: true,
	}
	for i := range 2 {
		wire.ready = 0
		if _, _, errLoad := f.repo.LoadConfigAsRuntimeConfig(ctx); errLoad != nil || wire.ready != 1 {
			t.Fatalf("config pass %d: exchanges=%d, error=%v", i, wire.ready, errLoad)
		}
		wire.ready = 0
		if _, _, errNodes := f.handlers[0].ClusterNodes(ctx, nil); errNodes != nil || wire.ready != 1 {
			t.Fatalf("discovery pass %d: exchanges=%d, error=%v", i, wire.ready, errNodes)
		}
		wire = recoveryWireCounter{}
		takeover = nil
		taken, errTakeover := f.repo.SubscribeMembership(ctx, request)
		// BEGIN with limits, activation gate, dependent locks, cleanup with
		// UPDATE, COMMIT. A cold connection must not need a prepare round trip.
		if errTakeover != nil || wire.ready != 5 || wire.binds != 3 {
			t.Fatalf("takeover pass %d: wire=%+v, error=%v", i, wire, errTakeover)
		}
		if takeover == nil || takeover.takeoverRounds != wire.ready-2 || takeover.lockedAt.IsZero() ||
			takeover.membershipLock.acquiredAt.IsZero() || takeover.homeLock.acquiredAt.IsZero() {
			t.Fatalf("takeover pass %d: missing lock timings or incorrect business round trips", i)
		}
		identity := InFlightIngestIdentity{
			CertificateFingerprint: taken.CertificateFingerprint, NodeID: taken.NodeID, MembershipConnectedAt: taken.ConnectedAt,
		}
		for _, revision := range []int64{3, 4} {
			wire.ready = 0
			raw := mustInFlightJSON(t, inFlightPart(revision, 0, 1, nil, nil))
			result, errIngest := f.repo.IngestInFlightFrame(ctx, identity, raw, DefaultInFlightLimits())
			if errIngest != nil || !result.Published || i > 0 && wire.ready != 6 {
				t.Fatalf("snapshot pass %d revision %d: exchanges=%d, error=%v", i, revision, wire.ready, errIngest)
			}
		}
	}
}
