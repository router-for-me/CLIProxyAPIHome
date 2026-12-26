package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Stop the client while reading the first response, not after the transaction
// has returned to the coordinator. Do not retain protocol data or parameters.
type homeWriteWire struct {
	paused, resume chan struct{}
	parses, ready  int
}

func (w *homeWriteWire) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("B\tParseComplete\t")) {
		w.parses++
		if w.parses == 1 {
			close(w.paused)
			<-w.resume
		}
	}
	if w.parses > 0 && bytes.Contains(p, []byte("B\tReadyForQuery\t")) {
		w.ready++
	}
	return len(p), nil
}

func TestPostgresHomeWriteStalledReaderAllowsTakeover(t *testing.T) {
	for _, operation := range []string{"home_client_count", "home_heartbeat"} {
		t.Run(operation, func(t *testing.T) {
			f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 0)
			db := f.repo.db
			owner, peer := f.coordinators[0], f.coordinators[1]
			owner.setMaster(false)
			if errExpire := db.Exec("UPDATE cluster_master_gate SET lease_until = to_timestamp(1) WHERE id = 1").Error; errExpire != nil {
				t.Fatal(errExpire)
			}
			wire := &homeWriteWire{paused: make(chan struct{}), resume: make(chan struct{})}
			if errTrace := db.Connection(func(tx *gorm.DB) error {
				return tx.Statement.ConnPool.(*sql.Conn).Raw(func(raw any) error {
					raw.(*lifecyclePostgresConn).Conn.Conn().PgConn().Frontend().Trace(wire, pgproto3.TracerOptions{SuppressTimestamps: true})
					return nil
				})
			}); errTrace != nil {
				t.Fatal(errTrace)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if operation == "home_client_count" {
					done <- owner.UpdateClientCount(ctx, 7)
				} else {
					done <- f.repo.heartbeatHomeIncarnation(ctx, f.homes[0], &ClusterNodeRecord{SecretHash: "test", ClientCount: 7})
				}
			}()
			defer func() {
				close(wire.resume)
				if errWrite := <-done; errWrite != nil {
					t.Error(errWrite)
				}
				if wire.parses != 2 || wire.ready != 1 {
					t.Errorf("expected settings and one business statement in one exchange, parses=%d ready=%d", wire.parses, wire.ready)
				}
				if operation == "home_client_count" && len(owner.snapshotRefresh) != 1 {
					t.Error("successful count update did not notify the snapshot worker")
				}
			}()
			select {
			case <-wire.paused:
			case <-ctx.Done():
				t.Fatal("client did not receive batch response")
			}
			if len(owner.snapshotRefresh) != 0 {
				t.Fatal("snapshot notification before batch completion")
			}
			if errElect := peer.elect(ctx, electionRequest{home: f.homes[1], epoch: peer.currentElectionEpoch()}); errElect != nil || !peer.IsMaster() {
				t.Fatalf("stalled writer blocked takeover: %v", errElect)
			}
			var old ClusterNodeRecord
			if errRead := db.First(&old, "ip = ?", f.homes[0].IP).Error; errRead != nil || old.IsMaster || old.ClientCount != 7 {
				t.Fatalf("write and takeover not both visible: count=%d master=%t err=%v", old.ClientCount, old.IsMaster, errRead)
			}
		})
	}
}

func TestPostgresHomeWriteLockedIdentity(t *testing.T) {
	for _, scenario := range []string{"active", "fenced", "replaced"} {
		t.Run(scenario, func(t *testing.T) {
			repo := newPostgresQuiescenceRepository(t)
			owner := newSnapshotTestCoordinator(t, repo)
			home, _ := owner.HomeIncarnation()
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			t.Cleanup(cancel)
			var original HomeProcessIncarnationRecord
			if errRead := repo.db.First(&original).Error; errRead != nil {
				t.Fatal(errRead)
			}
			holder := beginTimestampLockHolder(t, ctx, repo)
			var want, errLock error
			switch scenario {
			case "active":
				errLock = holder.Exec("SELECT * FROM home_process_incarnation FOR NO KEY UPDATE").Error
			case "fenced":
				errLock = holder.Exec("UPDATE home_process_incarnation SET state = ?", HomeIncarnationFenced).Error
				want = ErrHomeIncarnationFenced
			case "replaced":
				errLock = holder.Exec("UPDATE cluster SET started_at = started_at + interval '1 hour'").Error
				want = ErrHomeIncarnationInactive
			}
			if errLock != nil {
				t.Fatal(errLock)
			}
			pid := make(chan postgresBackendPIDResult, 1)
			if errPID := repo.db.Connection(postgresContenderBackendPIDHook(pid)); errPID != nil {
				t.Fatal(errPID)
			}
			done := make(chan error, 1)
			go func() {
				done <- repo.heartbeatHomeIncarnation(ctx, home, &ClusterNodeRecord{SecretHash: "new", ClientCount: 17})
			}()
			marker := commitTimestampLockAfterWait(t, ctx, repo, holder, pid)
			if errBeat := <-done; !errors.Is(errBeat, want) {
				t.Fatalf("heartbeat error = %v, want %v", errBeat, want)
			}
			var process HomeProcessIncarnationRecord
			var node ClusterNodeRecord
			if errRead := repo.db.First(&process).Error; errRead != nil {
				t.Fatal(errRead)
			}
			if errRead := repo.db.First(&node).Error; errRead != nil {
				t.Fatal(errRead)
			}
			if want != nil {
				if !process.LastSeenAt.Equal(original.LastSeenAt) || node.ClientCount == 17 || node.SecretHash == "new" {
					t.Fatal("invalidated heartbeat modified the node or process")
				}
			} else if process.LastSeenAt.Before(marker) || !node.LastSeenAt.Equal(process.LastSeenAt) || node.ClientCount != 17 || node.SecretHash != "new" || !node.IsMaster {
				t.Fatal("heartbeat lost post-lock time, identity, count or leadership")
			}
		})
	}
}

func TestPostgresHomeWriteTimeoutScope(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	owner := newSnapshotTestCoordinator(t, repo)
	home, _ := owner.HomeIncarnation()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	t.Cleanup(cancel)
	holder := beginTimestampLockHolder(t, ctx, repo)
	if errLock := holder.Exec("SELECT * FROM cluster FOR NO KEY UPDATE").Error; errLock != nil {
		t.Fatal(errLock)
	}
	pool, errDB := repo.db.DB()
	if errDB != nil {
		t.Fatal(errDB)
	}
	pool.SetMaxOpenConns(2)
	if errSet := repo.db.Exec("SET lock_timeout='100ms'").Error; errSet != nil {
		t.Fatal(errSet)
	}
	for _, errWrite := range []error{owner.publishHeartbeat(ctx, home), owner.UpdateClientCount(ctx, 3)} {
		var pgErr *pgconn.PgError
		if !errors.As(errWrite, &pgErr) || pgErr.Code != postgresLockNotAvailable {
			t.Fatalf("expected a bounded lock wait: %v", errWrite)
		}
	}
	var timeout string
	if errRead := repo.db.Raw("SHOW lock_timeout").Scan(&timeout).Error; errRead != nil || timeout != "100ms" {
		t.Fatalf("batch leaked session settings: %s, %v", timeout, errRead)
	}
	if errRollback := holder.Rollback().Error; errRollback != nil {
		t.Fatal(errRollback)
	}
	if errBeat := owner.publishHeartbeat(ctx, home); errBeat != nil {
		t.Fatalf("failed to recover after lock release: %v", errBeat)
	}
}

func TestPostgresHomeWriteRollbackAndBudgets(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	owner := newSnapshotTestCoordinator(t, repo)
	home, _ := owner.HomeIncarnation()
	ctx := t.Context()
	if postgresHomeWritePool(repo.db) == nil {
		t.Fatal("expected Home write fast path")
	}
	counter := &lifecycleSQLCounter{Interface: repo.db.Logger}
	repo.db = repo.db.Session(&gorm.Session{Logger: counter})
	if errBeat := owner.publishHeartbeat(ctx, home); errBeat != nil || counter.statements.Swap(0) != 1 {
		t.Fatalf("expected a single heartbeat statement: %v", errBeat)
	}
	if errCount := owner.UpdateClientCount(ctx, -1); errCount != nil || counter.statements.Swap(0) != 1 {
		t.Fatalf("expected a single count statement: %v", errCount)
	}
	select {
	case <-owner.snapshotRefresh:
	default:
		t.Fatal("missing snapshot notification")
	}
	var before ClusterNodeRecord
	if errRead := repo.db.First(&before).Error; errRead != nil || before.ClientCount != 0 {
		t.Fatalf("negative count was not clamped: %v", errRead)
	}
	missing := home
	missing.StartedAt = home.StartedAt.Add(time.Second)
	if errBeat := owner.publishHeartbeat(ctx, missing); !errors.Is(errBeat, ErrHomeIncarnationNotFound) {
		t.Fatalf("missing incarnation: %v", errBeat)
	}
	// Fail after the node UPSERT. The implicit transaction must roll it back.
	if errDDL := repo.db.Exec(`ALTER TABLE home_process_incarnation ADD CONSTRAINT reject_beat CHECK (false) NOT VALID;
		ALTER TABLE cluster ADD CONSTRAINT reject_count CHECK (client_count <> 8) NOT VALID`).Error; errDDL != nil {
		t.Fatal(errDDL)
	}
	for _, errWrite := range []error{
		repo.heartbeatHomeIncarnation(ctx, home, &ClusterNodeRecord{SecretHash: "replacement", ClientCount: 7}),
		owner.UpdateClientCount(ctx, 8),
	} {
		var pgErr *pgconn.PgError
		if !errors.As(errWrite, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("database error not preserved: %v", errWrite)
		}
	}
	var after ClusterNodeRecord
	if errRead := repo.db.First(&after).Error; errRead != nil || after != before || len(owner.snapshotRefresh) != 0 {
		t.Fatalf("failed writes escaped transaction or notified the snapshot worker: %v", errRead)
	}
	// A deferred error arrives after CommandComplete, at the implicit commit.
	if errDDL := repo.db.Exec(`CREATE FUNCTION reject_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'test commit rejected'; END $$;
		CREATE CONSTRAINT TRIGGER reject_commit AFTER UPDATE ON cluster
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_commit()`).Error; errDDL != nil {
		t.Fatal(errDDL)
	}
	var pgErr *pgconn.PgError
	if errCommit := owner.UpdateClientCount(ctx, 9); !errors.As(errCommit, &pgErr) || pgErr.Code != "P0001" || len(owner.snapshotRefresh) != 0 {
		t.Fatalf("commit failure was not propagated: %v", errCommit)
	}
	if errTx := repo.db.Transaction(func(tx *gorm.DB) error {
		if postgresHomeWritePool(tx) != nil {
			t.Fatal("batch would escape the outer transaction")
		}
		return nil
	}); errTx != nil {
		t.Fatal(errTx)
	}
}

// Compare the original lifecycle transaction with the same pooled batch path.
func BenchmarkPostgresHomeWrite(b *testing.B) {
	repo := newPostgresQuiescenceTestRepository(b)
	pool, errDB := repo.db.DB()
	if errDB != nil {
		b.Fatal(errDB)
	}
	pool.SetMaxOpenConns(1)
	db := repo.db.Session(&gorm.Session{Logger: logger.Discard})
	owner := NewCoordinator(repo, NodeIdentity{IP: "benchmark", Port: 8327}, CoordinatorOptions{})
	if errInit := owner.Initialize(b.Context()); errInit != nil {
		b.Fatal(errInit)
	}
	owner.setMaster(false)
	home, _ := owner.HomeIncarnation()
	for _, operation := range []string{"count", "heartbeat"} {
		for _, mode := range []string{"explicit", "batch"} {
			b.Run(operation+"/"+mode, func(b *testing.B) {
				repo.db = db
				if mode == "explicit" {
					repo.db = db.Set(homeWritePoolKey, nil).Session(&gorm.Session{})
				}
				if (postgresHomeWritePool(repo.db) != nil) != (mode == "batch") {
					b.Fatal("wrong benchmark path")
				}
				b.ReportAllocs()
				for b.Loop() {
					var errWrite error
					if operation == "count" {
						errWrite = owner.UpdateClientCount(b.Context(), 1)
					} else {
						errWrite = owner.publishHeartbeat(b.Context(), home)
					}
					if errWrite != nil {
						b.Fatal(errWrite)
					}
				}
			})
		}
	}
}
