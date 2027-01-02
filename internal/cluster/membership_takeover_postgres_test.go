package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func postgresTakeoverRequest(t *testing.T, repo *Repository, lifetime ConnectionLifetime) SubscribeMembershipRequest {
	t.Helper()
	var member CPANodeMembershipRecord
	if errRead := repo.db.First(&member, "certificate_fingerprint = ?", lifetime.Fingerprint).Error; errRead != nil {
		t.Fatal(errRead)
	}
	return SubscribeMembershipRequest{
		Fingerprint: lifetime.Fingerprint, NodeID: member.NodeID, Home: lifetime.Home,
		ProtocolVersion: 1, LifecycleConfigRevision: member.LifecycleConfigRevision, Takeover: true,
	}
}

func TestPostgresTakeoverGuards(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	request := postgresTakeoverRequest(t, repo, lifetime)
	exec := func(db *gorm.DB, query string, args ...any) {
		t.Helper()
		if errExec := db.Exec(query, args...).Error; errExec != nil {
			t.Fatal(errExec)
		}
	}
	check := func(candidate SubscribeMembershipRequest, want error) {
		t.Helper()
		if _, errTakeover := repo.SubscribeMembership(ctx, candidate); !errors.Is(errTakeover, want) {
			t.Fatalf("takeover error = %v, want %v", errTakeover, want)
		}
	}

	// Invalid configurations must not wait on the membership row.
	holder := beginTimestampLockHolder(t, ctx, repo)
	exec(holder, "SELECT 1 FROM cpa_node_membership FOR UPDATE")
	stale := request
	stale.LifecycleConfigRevision++
	check(stale, ErrLifecycleConfigRevisionMismatch)
	legacy := request
	legacy.ProtocolVersion = 0
	exec(repo.db, "UPDATE concurrency_activation_gate SET active_policy_count = 1")
	check(legacy, ErrConcurrencyProtocolRequired)
	if errCommit := holder.Commit().Error; errCommit != nil {
		t.Fatal(errCommit)
	}

	// Invalid memberships must not even attempt the Home lock.
	holder = beginTimestampLockHolder(t, ctx, repo)
	exec(holder, "SELECT 1 FROM home_process_incarnation FOR UPDATE")
	other := request
	other.NodeID += "-other"
	check(other, ErrDuplicateCPACertificate)
	other = request
	other.Fingerprint += "-missing"
	check(other, ErrMembershipTakeoverUnavailable)
	exec(repo.db, "UPDATE cpa_node_membership SET lifecycle_config_revision = ?", stale.LifecycleConfigRevision)
	check(request, ErrMembershipTakeoverUnavailable)
	exec(repo.db, "UPDATE cpa_node_membership SET state = ?, lifecycle_config_revision = ?", MembershipStateClosed, request.LifecycleConfigRevision)
	check(request, ErrMembershipTakeoverUnavailable)
	if errCommit := holder.Commit().Error; errCommit != nil {
		t.Fatal(errCommit)
	}
	exec(repo.db, "UPDATE cpa_node_membership SET state = ?", MembershipStateActive)
	other = request
	other.Home.StartedAt = other.Home.StartedAt.Add(time.Nanosecond)
	check(other, ErrHomeIncarnationNotFound)
	other.Home.Port++
	other.Home.StartedAt = request.Home.StartedAt
	check(other, ErrHomeIncarnationNotFound)
	exec(repo.db, "UPDATE home_process_incarnation SET state = ?", HomeIncarnationExpired)
	check(request, ErrHomeIncarnationInactive)
	exec(repo.db, "UPDATE home_process_incarnation SET state = ?", HomeIncarnationFenced)
	check(request, ErrHomeIncarnationFenced)
	exec(repo.db, "UPDATE home_process_incarnation SET state = ?", HomeIncarnationActive)
	if errHeartbeat := repo.RefreshCPALiveness(ctx, lifetime); errHeartbeat != nil {
		t.Fatalf("rejected takeover changed the old lifetime: %v", errHeartbeat)
	}
	exec(repo.db, "UPDATE concurrency_activation_gate SET active_policy_count = 0")
	check(legacy, nil)
	exec(repo.db, "UPDATE lifecycle_config SET payload = '[]'::jsonb")
	var invalidConfig *json.UnmarshalTypeError
	if _, errConfig := repo.SubscribeMembership(ctx, stale); !errors.As(errConfig, &invalidConfig) {
		t.Fatalf("expected a configuration error before revision validation, got %v", errConfig)
	}
	exec(repo.db, "DELETE FROM lifecycle_config")
	check(request, gorm.ErrRecordNotFound)
}

func TestPostgresTakeoverRechecksLockedRows(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		want         error
	}{
		{"gate", "INSERT INTO concurrency_activation_gate (id, active_policy_count) VALUES (1, 1)", ErrConcurrencyProtocolRequired},
		{"policy", "UPDATE concurrency_activation_gate SET active_policy_count = 1", ErrConcurrencyProtocolRequired},
		{"lifecycle", "UPDATE lifecycle_config SET revision = revision + 1", ErrLifecycleConfigRevisionMismatch},
		{"membership", "UPDATE cpa_node_membership SET node_id = 'changed'", ErrDuplicateCPACertificate},
		{"fence", "UPDATE home_process_incarnation SET state = 'fenced'", ErrHomeIncarnationFenced},
		{"cleanup", "SELECT 1 FROM cpa_node_participation FOR UPDATE", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ctx, lifetime := newPostgresLifecycleFixture(t)
			request := postgresTakeoverRequest(t, repo, lifetime)
			if errRecord := repo.RecordParticipation(ctx, lifetime); errRecord != nil {
				t.Fatal(errRecord)
			}
			if tc.name == "gate" || tc.name == "policy" {
				request.ProtocolVersion = 0
			}
			if tc.name == "gate" {
				if errDelete := repo.db.Delete(&ConcurrencyActivationGateRecord{ID: 1}).Error; errDelete != nil {
					t.Fatal(errDelete)
				}
			}
			holder := beginTimestampLockHolder(t, ctx, repo)
			if tc.name == "fence" {
				if errLock := holder.Exec("SELECT 1 FROM home_process_incarnation FOR UPDATE").Error; errLock != nil {
					t.Fatal(errLock)
				}
			}
			if errChange := holder.Exec(tc.change).Error; errChange != nil {
				t.Fatal(errChange)
			}
			observeLifecycleTransitionPID(t, repo)
			observer := &lifecycleTransitionPIDObserver{results: make(chan postgresBackendPIDResult, 1)}
			takeoverCtx := context.WithValue(ctx, lifecycleTransitionPIDContextKey{}, observer)
			done := make(chan error, 1)
			go func() {
				_, errTakeover := repo.SubscribeMembership(takeoverCtx, request)
				done <- errTakeover
			}()
			marker := commitTimestampLockAfterWait(t, ctx, repo, holder, observer.results)
			if errTakeover := <-done; !errors.Is(errTakeover, tc.want) {
				t.Fatalf("takeover error = %v, want %v", errTakeover, tc.want)
			}
			var current CPANodeMembershipRecord
			if errRead := repo.db.First(&current).Error; errRead != nil {
				t.Fatal(errRead)
			}
			if tc.want == nil {
				if current.LastSeenAt.Before(marker) || !current.ConnectedAt.After(lifetime.ConnectedAt) {
					t.Fatal("takeover sampled time before the blocked cleanup completed")
				}
			} else if !current.ConnectedAt.Equal(lifetime.ConnectedAt) {
				t.Fatal("rejected takeover replaced the lifetime")
			}
		})
	}
}

func TestPostgresTakeoverIndependentFingerprints(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 2)
	ctx, repo := t.Context(), f.repo
	if !lifecycleQueueEnabled(repo.db) {
		var supported bool
		if errCheck := repo.db.Raw(`SELECT has_function_privilege('pg_catalog.pg_advisory_xact_lock(integer,integer)', 'EXECUTE')
			AND has_function_privilege('pg_catalog.pg_advisory_xact_lock_shared(integer,integer)', 'EXECUTE')`).Scan(&supported).Error; errCheck == nil && supported {
			t.Fatal("lifecycle queue disabled despite advisory lock privileges")
		}
		t.Skip("PostgreSQL role lacks lifecycle queue support")
	}
	for _, lifetime := range f.lifetimes {
		if errRecord := repo.RecordParticipation(ctx, lifetime); errRecord != nil {
			t.Fatal(errRecord)
		}
	}
	first := postgresTakeoverRequest(t, repo, f.lifetimes[0])
	second := postgresTakeoverRequest(t, repo, f.lifetimes[1])
	first.Home, second.Home = f.homes[0], f.homes[0]

	// After the first UPDATE, commit a different fingerprint through the pool
	// while the first transaction still holds all its locks. Then roll it back.
	type firstTakeoverKey struct{}
	abort := errors.New("roll back the first takeover")
	var taken CPANodeMembershipRecord
	var errSecond error
	if errRegister := repo.db.Callback().Query().After("gorm:query").Register("test:parallel-takeover", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(firstTakeoverKey{}) == nil || tx.Statement.SQL.String() != takeoverMembershipSQL || tx.Error != nil {
			return
		}
		taken, errSecond = repo.SubscribeMembership(ctx, second)
		tx.AddError(abort)
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	if _, errFirst := repo.SubscribeMembership(context.WithValue(ctx, firstTakeoverKey{}, true), first); !errors.Is(errFirst, abort) {
		t.Fatalf("expected the first takeover to roll back: %v", errFirst)
	}
	if errSecond != nil || !taken.ConnectedAt.After(f.lifetimes[1].ConnectedAt) {
		t.Fatalf("second takeover could not commit independently: %v", errSecond)
	}
	if errHeartbeat := repo.RefreshCPALiveness(ctx, f.lifetimes[0]); errHeartbeat != nil {
		t.Fatalf("rollback lost the first lifetime: %v", errHeartbeat)
	}
	if errHeartbeat := repo.RefreshCPALiveness(ctx, f.lifetimes[1]); !errors.Is(errHeartbeat, ErrMembershipNotActive) {
		t.Fatalf("second lifetime was not replaced: %v", errHeartbeat)
	}
	var remaining []CPANodeParticipationRecord
	if errRead := repo.db.Find(&remaining).Error; errRead != nil || len(remaining) != 1 ||
		remaining[0].CertificateFingerprint != first.Fingerprint || !remaining[0].MembershipConnectedAt.Equal(f.lifetimes[0].ConnectedAt) {
		t.Fatalf("unexpected participation after independent commit and rollback: rows=%d error=%v", len(remaining), errRead)
	}
}

func TestPostgresTakeoverSerializesWriters(t *testing.T) {
	for _, action := range []string{"same fingerprint", "old heartbeat", "old cancellation", "legacy first", "policy first", "lifecycle change", "Home fence", "serial fallback"} {
		t.Run(action, func(t *testing.T) {
			f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 2)
			repo, lifetime := f.repo, f.lifetimes[0]
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if action == "serial fallback" {
				repo.db = repo.db.Set(homeWritePoolKey, postgresHomePool{pool: postgresHomeWritePool(repo.db)}).Session(&gorm.Session{})
			}
			request := postgresTakeoverRequest(t, repo, lifetime)
			if action == "legacy first" || action == "policy first" {
				seedConcurrencyPolicyAuth(t, repo, "new-policy")
			}
			if action == "legacy first" {
				request.ProtocolVersion = 0
			}

			// Pause only the first transaction with all its locks held. Prove
			// the second writer is waiting on that backend before releasing it.
			observeLifecycleTransitionPID(t, repo)
			first := &lifecycleTransitionPIDObserver{results: make(chan postgresBackendPIDResult, 1)}
			second := &lifecycleTransitionPIDObserver{results: make(chan postgresBackendPIDResult, 1)}
			locked, release := make(chan struct{}), make(chan struct{})
			if errRegister := repo.db.Callback().Query().After("gorm:query").Register("test:hold-takeover", func(tx *gorm.DB) {
				if _, ok := tx.Statement.Dest.(*postgresTakeoverLocks); !ok || tx.Statement.Context.Value(lifecycleTransitionPIDContextKey{}) != first {
					return
				}
				close(locked)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			var taken, next CPANodeMembershipRecord
			firstDone, secondDone := make(chan error, 1), make(chan error, 1)
			var laterDone chan error
			go func() {
				var errTakeover error
				taken, errTakeover = repo.SubscribeMembership(context.WithValue(ctx, lifecycleTransitionPIDContextKey{}, first), request)
				firstDone <- errTakeover
			}()
			select {
			case <-locked:
			case errTakeover := <-firstDone:
				t.Fatalf("takeover returned before locking: %v", errTakeover)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			func() {
				defer close(release)
				for _, table := range []string{"concurrency_activation_gate", "lifecycle_config"} {
					errShare := repo.db.Exec("SELECT 1 FROM " + table + " FOR SHARE NOWAIT").Error
					if lifecycleQueueEnabled(repo.db) {
						if errShare != nil {
							t.Fatalf("takeover blocked another reader of %s: %v", table, errShare)
						}
					} else if !rebalanceLockUnavailable(errShare) {
						t.Fatalf("fallback did not lock %s exclusively: %v", table, errShare)
					}
					if errProbe := repo.db.Exec("SELECT 1 FROM " + table + " FOR NO KEY UPDATE NOWAIT").Error; !rebalanceLockUnavailable(errProbe) {
						t.Fatalf("takeover did not exclude writes to %s: %v", table, errProbe)
					}
				}
				if errProbe := repo.db.Exec("SELECT 1 FROM cpa_node_membership FOR KEY SHARE NOWAIT").Error; !rebalanceLockUnavailable(errProbe) {
					t.Fatalf("missing FOR UPDATE lock on the membership: %v", errProbe)
				}
				if errProbe := repo.db.Exec("SELECT 1 FROM home_process_incarnation FOR NO KEY UPDATE NOWAIT").Error; errProbe != nil {
					t.Fatalf("takeover blocked a compatible Home heartbeat: %v", errProbe)
				}
				if errProbe := repo.db.Exec("SELECT 1 FROM home_process_incarnation FOR UPDATE NOWAIT").Error; !rebalanceLockUnavailable(errProbe) {
					t.Fatalf("takeover did not pin the Home: %v", errProbe)
				}
				go func() {
					writeCtx := context.WithValue(ctx, lifecycleTransitionPIDContextKey{}, second)
					var errWrite error
					switch action {
					case "old heartbeat":
						errWrite = repo.RefreshCPALiveness(writeCtx, lifetime)
					case "old cancellation":
						_, errWrite = repo.BeginFingerprintCancellationForLifetime(writeCtx, lifetime)
					case "legacy first", "policy first":
						patch := ConcurrencyPolicyPatch{MaxInFlight: OptionalLimit{Set: true, Value: 1}}
						_, errWrite = repo.PatchCredentialConcurrencyPolicy(writeCtx, "new-policy", patch, nil)
					case "lifecycle change":
						cfg := config.DefaultCredentialConcurrencyConfig()
						cfg.CPAHeartbeatTimeout += time.Second
						_, errWrite = repo.UpdateLifecycleConfig(writeCtx, DefaultHeartbeatTimeout(), cfg)
					case "Home fence":
						errWrite = repo.FenceHomeIncarnation(writeCtx, request.Home, "test")
					default:
						next, errWrite = repo.SubscribeMembership(writeCtx, request)
					}
					secondDone <- errWrite
				}()
				holder := waitForPostgresBackendPID(t, ctx, first.results, "takeover")
				writer := waitForPostgresBackendPID(t, ctx, second.results, "writer")
				waitForPostgresBlockingPIDs(t, ctx, repo, holder, writer)
				if lifecycleQueueEnabled(repo.db) && (action == "policy first" || action == "lifecycle change") {
					// A later reader must queue behind the pending writer, even
					// though its fingerprint differs from the first reader's.
					later := &lifecycleTransitionPIDObserver{results: make(chan postgresBackendPIDResult, 1)}
					candidate := postgresTakeoverRequest(t, repo, f.lifetimes[1])
					if action == "policy first" {
						candidate.ProtocolVersion = 0
					}
					laterDone = make(chan error, 1)
					go func() {
						_, errLater := repo.SubscribeMembership(context.WithValue(ctx, lifecycleTransitionPIDContextKey{}, later), candidate)
						laterDone <- errLater
					}()
					waitForPostgresBlockingPIDs(t, ctx, repo, writer, waitForPostgresBackendPID(t, ctx, later.results, "later takeover"))
				}
			}()
			errFirst, errSecond := <-firstDone, <-secondDone
			if errFirst != nil || !taken.ConnectedAt.After(lifetime.ConnectedAt) {
				t.Fatalf("first takeover failed to advance identity: %v", errFirst)
			}
			expected := taken
			var want error
			switch action {
			case "old heartbeat", "old cancellation":
				want = ErrMembershipNotActive
			case "legacy first":
				want = ErrConcurrencyLegacyMembershipActive
			case "lifecycle change":
				want = ErrLifecycleConfigInUse
			case "same fingerprint", "serial fallback":
				expected = next
				if next.CertificateFingerprint != request.Fingerprint || !next.ConnectedAt.After(taken.ConnectedAt) {
					t.Fatalf("serialized takeover did not advance identity: %v", errSecond)
				}
			}
			if !errors.Is(errSecond, want) {
				t.Fatalf("competing writer returned %v, want %v", errSecond, want)
			}
			if laterDone != nil {
				var wantLater error
				if action == "policy first" {
					wantLater = ErrConcurrencyProtocolRequired
				}
				if errLater := <-laterDone; !errors.Is(errLater, wantLater) {
					t.Fatalf("later takeover returned %v, want %v", errLater, wantLater)
				}
			}
			var current CPANodeMembershipRecord
			if errRead := repo.db.First(&current, "certificate_fingerprint = ?", lifetime.Fingerprint).Error; errRead != nil ||
				current.State != MembershipStateActive || !current.ConnectedAt.Equal(expected.ConnectedAt) || !current.LastSeenAt.Equal(expected.LastSeenAt) {
				t.Fatalf("wrong lifetime after competing writes: %v", errRead)
			}
		})
	}
}

func TestPostgresTakeoverTransactionScope(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	request := postgresTakeoverRequest(t, repo, lifetime)
	postgresHomeWritePool(repo.db).SetMaxOpenConns(1)
	if errRecord := repo.RecordParticipation(ctx, lifetime); errRecord != nil {
		t.Fatal(errRecord)
	}
	takeover := func(db *gorm.DB) error {
		if postgresHomeWritePool(db) != nil {
			t.Fatal("unexpected optimized pool for caller-owned session")
		}
		member, errTakeover := NewRepository(db).SubscribeMembership(ctx, request)
		if errTakeover != nil {
			return errTakeover
		}
		var count int64
		if errCount := db.Model(&CPANodeParticipationRecord{}).Count(&count).Error; errCount != nil {
			return errCount
		}
		if !member.ConnectedAt.After(lifetime.ConnectedAt) || count != 0 {
			t.Fatal("caller could not see takeover and cleanup together")
		}
		return nil
	}
	rollback := errors.New("roll back outer transaction")
	if errTx := repo.db.Transaction(func(tx *gorm.DB) error {
		if errTakeover := takeover(tx); errTakeover != nil {
			return errTakeover
		}
		return rollback
	}); !errors.Is(errTx, rollback) {
		t.Fatal(errTx)
	}
	if errHeartbeat := repo.RefreshCPALiveness(ctx, lifetime); errHeartbeat != nil {
		t.Fatalf("takeover escaped the outer transaction: %v", errHeartbeat)
	}
	if errRead := repo.db.First(&CPANodeParticipationRecord{}).Error; errRead != nil {
		t.Fatalf("cleanup escaped the outer transaction: %v", errRead)
	}
	if errPinned := repo.db.Connection(takeover); errPinned != nil {
		t.Fatal(errPinned)
	}

	// A plain pgx pool does not install Home's lifecycle connector.
	external, errOpen := gorm.Open(postgres.Open(repo.db.Dialector.(*postgres.Dialector).DSN), databaseGORMConfig(defaultDatabaseSlowQueryThreshold))
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	pool, errPool := external.DB()
	if errPool != nil {
		t.Fatal(errPool)
	}
	t.Cleanup(func() {
		if errClose := pool.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	if errExternal := takeover(external); errExternal != nil {
		t.Fatal(errExternal)
	}
}

func TestPostgresTakeoverSessionProbe(t *testing.T) {
	tracer := postgresTransactionTracer{}
	startup := postgresTransactionStartup{nowFunc: time.Now, takeover: true}
	ctx := context.WithValue(t.Context(), postgresTransactionStartupKey{}, &startup)
	for _, tc := range []struct {
		tag   string
		err   error
		match bool
	}{
		{"SELECT 1", nil, true},
		{"SELECT 0", nil, false}, // A pooler advertised a different backend PID.
		{"SELECT 1", io.ErrUnexpectedEOF, false},
		{"", nil, false},
	} {
		begin := tracer.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "begin; " + membershipTimeoutSQL})
		tracer.TraceQueryEnd(begin, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag(tc.tag), Err: tc.err})
		if startup.backendMatched != tc.match {
			t.Fatalf("command tag %q, error %v: backend match = %t", tc.tag, tc.err, startup.backendMatched)
		}
	}
}

func TestPostgresTakeoverPreparedSession(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	request := postgresTakeoverRequest(t, repo, lifetime)
	pool := postgresHomeWritePool(repo.db)
	pool.SetMaxOpenConns(1)
	var wire recoveryWireCounter
	raw := func(fn func(*pgconn.PgConn) error) {
		t.Helper()
		if errConn := repo.db.Connection(func(tx *gorm.DB) error {
			return tx.Statement.ConnPool.(*sql.Conn).Raw(func(v any) error {
				return fn(v.(*lifecyclePostgresConn).Conn.Conn().PgConn())
			})
		}); errConn != nil {
			t.Fatal(errConn)
		}
	}
	connect := func() {
		t.Helper()
		pool.SetMaxIdleConns(0)
		pool.SetMaxIdleConns(1)
		if errPing := pool.PingContext(ctx); errPing != nil {
			t.Fatal(errPing)
		}
		raw(func(pg *pgconn.PgConn) error {
			pg.Frontend().Trace(&wire, pgproto3.TracerOptions{SuppressTimestamps: true})
			return nil
		})
	}
	take := func(parses int) {
		t.Helper()
		wire = recoveryWireCounter{}
		member, errTake := repo.SubscribeMembership(ctx, request)
		if errTake != nil || !member.ConnectedAt.After(lifetime.ConnectedAt) ||
			wire.ready != 5 || wire.parses != parses || wire.binds != 3 {
			t.Fatalf("want five exchanges, %d parses, three binds and a new lifetime: wire=%+v error=%v", parses, wire, errTake)
		}
		lifetime.ConnectedAt = member.ConnectedAt
	}
	connect()
	take(3)
	pgConfig, errConfig := pgx.ParseConfig(repo.db.Dialector.(*postgres.Dialector).DSN)
	if errConfig != nil {
		t.Fatal(errConfig)
	}
	if pgConfig.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement || pgConfig.StatementCacheCapacity == 0 {
		take(3)
		return
	}
	take(0)
	// Matching SQL alone must not override an ordinary query's execution mode.
	wire = recoveryWireCounter{}
	var id, count int64
	gateQuery := takeoverGateSQL
	if !lifecycleQueueEnabled(repo.db) {
		gateQuery = serialTakeoverGateSQL
	}
	if errGate := pool.QueryRowContext(ctx, gateQuery, pgx.QueryExecModeExec).Scan(&id, &count); errGate != nil || wire.parses != 1 {
		t.Fatalf("ordinary Exec query: wire=%+v, error=%v", wire, errGate)
	}
	take(0)
	for _, reset := range []string{"DEALLOCATE ALL", "DISCARD ALL"} {
		if errReset := repo.db.Exec(reset).Error; errReset != nil {
			t.Fatal(errReset)
		}
		take(3)
		take(0)
	}
	// A single DEALLOCATE leaves some names in use. Avoid re-preparing
	// those statements on this connection.
	if errReset := repo.db.Exec("DEALLOCATE home_takeover_write_v1").Error; errReset != nil {
		t.Fatal(errReset)
	}
	take(3)
	take(3)
	connect()
	take(3)
	take(0)
	if lifecycleQueueEnabled(repo.db) {
		// A different lock mode must never reuse plans for the other SQL.
		repo.db = repo.db.Set(homeWritePoolKey, postgresHomePool{pool: pool}).Session(&gorm.Session{})
		take(2)
		connect()
		take(3)
		take(0)
	}

	// Simulate losing a statement outside pgx's query tracer. The failed
	// transaction must not be replayed, even when the pool retires the session.
	if errRecord := repo.RecordParticipation(ctx, lifetime); errRecord != nil {
		t.Fatal(errRecord)
	}
	raw(func(pg *pgconn.PgConn) error { return pg.Deallocate(ctx, "home_takeover_write_v1") })
	var pgErr *pgconn.PgError
	if _, errTake := repo.SubscribeMembership(ctx, request); !errors.As(errTake, &pgErr) || pgErr.Code != "26000" {
		t.Fatalf("expected a missing prepared statement, got %v", errTake)
	}
	if pool.Stats().OpenConnections != 0 {
		t.Fatal("connection with stale statements returned to the pool")
	}
	if errHeartbeat := repo.RefreshCPALiveness(ctx, lifetime); errHeartbeat != nil {
		t.Fatalf("failed takeover changed the previous lifetime: %v", errHeartbeat)
	}
	if errRead := repo.db.First(&CPANodeParticipationRecord{}).Error; errRead != nil {
		t.Fatalf("failed takeover removed participation: %v", errRead)
	}
	if _, errRetry := repo.SubscribeMembership(ctx, request); errRetry != nil {
		t.Fatalf("new takeover on a fresh connection: %v", errRetry)
	}
}

// Deliver a successful COMMIT to PostgreSQL but lose its reply at the driver
// boundary. Any retry would commit another identity and return success.
type lostTakeoverReplyConnector struct {
	driver.Connector
	commits int
}

func (c *lostTakeoverReplyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, errConnect := c.Connector.Connect(ctx)
	if errConnect != nil {
		return nil, errConnect
	}
	return &lostTakeoverReplyConn{conn.(*lifecyclePostgresConn), c}, nil
}

type lostTakeoverReplyConn struct {
	*lifecyclePostgresConn
	owner *lostTakeoverReplyConnector
}

func (c *lostTakeoverReplyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, errBegin := c.lifecyclePostgresConn.BeginTx(ctx, opts)
	if errBegin != nil {
		return nil, errBegin
	}
	return lostTakeoverReplyTx{tx, c.owner}, nil
}

type lostTakeoverReplyTx struct {
	driver.Tx
	owner *lostTakeoverReplyConnector
}

func (tx lostTakeoverReplyTx) Commit() error {
	if errCommit := tx.Tx.Commit(); errCommit != nil {
		return errCommit
	}
	tx.owner.commits++
	if tx.owner.commits == 1 {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func TestPostgresTakeoverLostCommitReplyIsNotReplayed(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	request := postgresTakeoverRequest(t, repo, lifetime)
	cfg, errConfig := pgx.ParseConfig(repo.db.Dialector.(*postgres.Dialector).DSN)
	if errConfig != nil {
		t.Fatal(errConfig)
	}
	cfg.Tracer = postgresTransactionTracer{}
	connector := &lostTakeoverReplyConnector{Connector: &lifecyclePostgresConnector{
		Connector: stdlib.GetConnector(*cfg), probeTakeover: new(true),
	}}
	pool := sql.OpenDB(connector)
	t.Cleanup(func() {
		if errClose := pool.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	db, errOpen := gorm.Open(postgres.New(postgres.Config{Conn: pool}), databaseGORMConfig(defaultDatabaseSlowQueryThreshold))
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	homePool := postgresHomePool{pool: pool, canQueue: lifecycleQueueEnabled(repo.db)}
	client := NewRepository(db.Set(homeWritePoolKey, homePool).Session(&gorm.Session{}))
	if _, errTakeover := client.SubscribeMembership(ctx, request); !errors.Is(errTakeover, io.ErrUnexpectedEOF) || connector.commits != 1 {
		t.Fatalf("commits = %d, error = %v, want one ambiguous commit", connector.commits, errTakeover)
	}
	var current CPANodeMembershipRecord
	if errRead := repo.db.First(&current).Error; errRead != nil || !current.ConnectedAt.After(lifetime.ConnectedAt) {
		t.Fatalf("missing committed takeover: %v", errRead)
	}
}
