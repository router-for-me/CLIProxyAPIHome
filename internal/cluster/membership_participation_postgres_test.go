package cluster

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"gorm.io/gorm"
)

func TestPostgresParticipationClassificationAndBudgets(t *testing.T) {
	repo, ctx, owner := newPostgresLifecycleFixture(t)
	other, errHome := repo.RegisterHomeIncarnation(ctx, "peer", 8318, nil)
	if errHome != nil {
		t.Fatal(errHome)
	}
	// Legacy members and padded addresses use the same classification rules.
	if errUpdate := repo.db.Exec("UPDATE cpa_node_membership SET protocol_version = 0, home_ip = ?", "\u2002"+owner.Home.IP+"\t").Error; errUpdate != nil {
		t.Fatal(errUpdate)
	}
	var member CPANodeMembershipRecord
	if errRead := repo.db.First(&member).Error; errRead != nil {
		t.Fatal(errRead)
	}
	pool := postgresHomeWritePool(repo.db)
	pool.SetMaxOpenConns(1)
	// Count protocol completions without capturing any argument values.
	wire := &homeWriteWire{paused: make(chan struct{}), resume: make(chan struct{})}
	close(wire.resume)
	if errTrace := repo.db.Connection(func(tx *gorm.DB) error {
		return tx.Statement.ConnPool.(*sql.Conn).Raw(func(raw any) error {
			raw.(*lifecyclePostgresConn).Conn.Conn().PgConn().Frontend().Trace(wire, pgproto3.TracerOptions{SuppressTimestamps: true})
			return nil
		})
	}); errTrace != nil {
		t.Fatal(errTrace)
	}
	check := func(fingerprint string, home HomeIncarnationID, controlled bool, trips int) {
		t.Helper()
		before := wire.ready
		lifetime, errClassify := repo.ClassifyConnection(ctx, fingerprint, home)
		if errClassify != nil || lifetime.Controlled != controlled || lifetime.Home != home {
			t.Fatalf("controlled = %v, want %v: %v", lifetime.Controlled, controlled, errClassify)
		}
		if controlled && (!lifetime.ConnectedAt.Equal(owner.ConnectedAt) || lifetime.HeartbeatTimeout != member.CPAHeartbeatTimeout || lifetime.Fingerprint != owner.Fingerprint) {
			t.Fatalf("wrong lifetime metadata: %+v", lifetime)
		}
		if trips >= 0 && wire.ready-before != trips {
			t.Fatalf("protocol completions = %d, want %d", wire.ready-before, trips)
		}
	}
	check(" "+owner.Fingerprint+" ", owner.Home, true, 1)
	if wire.parses != 2 {
		t.Fatalf("batch statements = %d, want timeout setup and registration", wire.parses)
	}
	var original CPANodeParticipationRecord
	if errRead := repo.db.First(&original).Error; errRead != nil {
		t.Fatal(errRead)
	}
	check(owner.Fingerprint, owner.Home, true, 1)
	// Neither a stale hint nor a missing hint may decide ownership.
	repo.noteParticipation(owner.Fingerprint, other)
	check(owner.Fingerprint, other, false, 1)
	check("absent", owner.Home, false, -1)
	slot, _ := repo.participationHint(owner.Fingerprint, owner.Home)
	slot.Store(0)
	check(owner.Fingerprint, owner.Home, true, -1)
	check(owner.Fingerprint, owner.Home, true, 1)
	var rows []CPANodeParticipationRecord
	if errRead := repo.db.Find(&rows).Error; errRead != nil || len(rows) != 1 || !rows[0].CreatedAt.Equal(original.CreatedAt) {
		t.Fatalf("duplicate or foreign registration changed the original: %v %v", rows, errRead)
	}

	// Direct registration also supports real participants other than the owner.
	participant := ConnectionLifetime{Fingerprint: owner.Fingerprint, ConnectedAt: owner.ConnectedAt, Home: other}
	before := wire.ready
	if errRecord := repo.RecordParticipation(ctx, participant); errRecord != nil || wire.ready-before != 1 {
		t.Fatalf("direct registration took %d trips: %v", wire.ready-before, errRecord)
	}
	revision, errCancel := repo.BeginFingerprintCancellationForLifetime(ctx, owner)
	if errCancel != nil {
		t.Fatal(errCancel)
	}
	check(owner.Fingerprint, owner.Home, false, 1)
	if errAck := repo.AcknowledgeQuiescence(ctx, owner.Fingerprint, owner.ConnectedAt, revision, owner.Home); errAck != nil {
		t.Fatal(errAck)
	}
	if errComplete := repo.CompleteFingerprintCancellation(ctx, owner.Fingerprint, owner.ConnectedAt, revision); !errors.Is(errComplete, ErrFingerprintNotQuiescent) {
		t.Fatalf("missing participant did not block completion: %v", errComplete)
	}
	if errAck := repo.AcknowledgeQuiescence(ctx, owner.Fingerprint, owner.ConnectedAt, revision, other); errAck != nil {
		t.Fatal(errAck)
	}
	if errComplete := repo.CompleteFingerprintCancellation(ctx, owner.Fingerprint, owner.ConnectedAt, revision); errComplete != nil {
		t.Fatal(errComplete)
	}
}

func TestPostgresParticipationConcurrentColdClassification(t *testing.T) {
	repo, ctx, owner := newPostgresLifecycleFixture(t)
	// Start without a local subscription hint, as after replacing a repository.
	cold := NewRepository(repo.db)
	if cold.participationHints.Load() != nil {
		t.Fatal("a new repository allocated hints before classification")
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			<-start
			lifetime, errClassify := cold.ClassifyConnection(ctx, owner.Fingerprint, owner.Home)
			if errClassify != nil || !lifetime.Controlled || !lifetime.ConnectedAt.Equal(owner.ConnectedAt) {
				t.Errorf("concurrent classification failed: %v", errClassify)
			}
		})
	}
	close(start)
	workers.Wait()
	var count int64
	if errRead := repo.db.Model(&CPANodeParticipationRecord{}).Count(&count).Error; errRead != nil || count != 1 {
		t.Fatalf("participation count = %d, want 1: %v", count, errRead)
	}
	slot, key := cold.participationHint(owner.Fingerprint, owner.Home)
	if slot.Load() != key {
		t.Fatal("successful classifications did not retain their query hint")
	}
}

func TestPostgresParticipationRechecksLockedRows(t *testing.T) {
	for _, tc := range []struct {
		name, lock, change string
		want               error
	}{
		{"takeover", "cpa_node_membership", "UPDATE cpa_node_membership SET connected_at = connected_at + interval '1 microsecond'", ErrMembershipNotActive},
		{"cancel", "cpa_node_membership", "UPDATE cpa_node_membership SET state = 'canceling'", ErrMembershipNotActive},
		{"fence", "home_process_incarnation", "UPDATE home_process_incarnation SET state = 'fenced'", ErrHomeIncarnationFenced},
		{"retire", "home_process_incarnation", "UPDATE home_process_incarnation SET state = 'retired'", ErrHomeIncarnationInactive},
		{"timestamp", "home_process_incarnation", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ctx, owner := newPostgresLifecycleFixture(t)
			holder := beginTimestampLockHolder(t, ctx, repo)
			if errLock := holder.Exec("SELECT 1 FROM " + tc.lock + " FOR UPDATE").Error; errLock != nil {
				t.Fatal(errLock)
			}
			if tc.change != "" {
				if errChange := holder.Exec(tc.change).Error; errChange != nil {
					t.Fatal(errChange)
				}
			}
			// One other session, reserved for the classifier. Observe its wait
			// from the holder itself so the monitor cannot borrow that session.
			postgresHomeWritePool(repo.db).SetMaxOpenConns(2)
			var pid int
			if errPID := repo.db.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; errPID != nil {
				t.Fatal(errPID)
			}
			done := make(chan error, 1)
			go func() {
				_, errClassify := repo.ClassifyConnection(ctx, owner.Fingerprint, owner.Home)
				done <- errClassify
			}()
			waitForParticipationLock(t, ctx, holder, pid, done)
			if tc.name == "timestamp" {
				// A writer must not be able to take over while registration
				// is still waiting for the Home lock.
				postgresHomeWritePool(repo.db).SetMaxOpenConns(3)
				errProbe := repo.db.Exec("SELECT 1 FROM cpa_node_membership FOR UPDATE NOWAIT").Error
				var pgErr *pgconn.PgError
				if !errors.As(errProbe, &pgErr) || pgErr.Code != postgresLockNotAvailable {
					t.Fatalf("membership was not locked before the Home: %v", errProbe)
				}
			}
			marker, errNow := DatabaseNow(ctx, holder)
			if errNow != nil {
				t.Fatal(errNow)
			}
			if errCommit := holder.Commit().Error; errCommit != nil {
				t.Fatal(errCommit)
			}
			if errClassify := <-done; !errors.Is(errClassify, tc.want) {
				t.Fatalf("classification error = %v, want %v", errClassify, tc.want)
			}
			var rows []CPANodeParticipationRecord
			if errRead := repo.db.Find(&rows).Error; errRead != nil {
				t.Fatal(errRead)
			}
			if tc.want != nil && len(rows) != 0 {
				t.Fatal("registered an invalidated lifetime")
			}
			if tc.want == nil && (len(rows) != 1 || rows[0].CreatedAt.Before(marker)) {
				t.Fatal("registration did not sample time after both locks")
			}
		})
	}
}

func waitForParticipationLock(t *testing.T, ctx context.Context, holder *gorm.DB, pid int, done <-chan error) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if errWait := holder.Raw("SELECT pg_backend_pid() = ANY(pg_blocking_pids(?))", pid).Scan(&blocked).Error; errWait != nil {
			t.Fatal(errWait)
		}
		if blocked {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("classification finished before lock release: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestPostgresParticipationLifetimeAndTransactionScope(t *testing.T) {
	repo, ctx, owner := newPostgresLifecycleFixture(t)
	for _, delta := range []time.Duration{time.Nanosecond, time.Second} {
		stale := owner
		stale.ConnectedAt = stale.ConnectedAt.Add(delta)
		if errRecord := repo.RecordParticipation(ctx, stale); !errors.Is(errRecord, ErrMembershipNotActive) {
			t.Fatalf("stale member: %v", errRecord)
		}
		stale = owner
		stale.Home.StartedAt = stale.Home.StartedAt.Add(delta)
		if errRecord := repo.RecordParticipation(ctx, stale); !errors.Is(errRecord, ErrHomeIncarnationNotFound) {
			t.Fatalf("unknown incarnation: %v", errRecord)
		}
		if classified, errClassify := repo.ClassifyConnection(ctx, stale.Fingerprint, stale.Home); errClassify != nil || classified.Controlled {
			t.Fatalf("unknown Home acquired a controlled connection: %v", errClassify)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if errRecord := repo.RecordParticipation(canceled, owner); !errors.Is(errRecord, context.Canceled) {
		t.Fatalf("ignored cancellation: %v", errRecord)
	}
	checkRows := func(db *gorm.DB, want int64) {
		t.Helper()
		var count int64
		if errRead := db.Model(&CPANodeParticipationRecord{}).Count(&count).Error; errRead != nil || count != want {
			t.Fatalf("participation count = %d, want %d: %v", count, want, errRead)
		}
	}
	rollback := errors.New("rollback test registration")
	errTransaction := repo.db.Transaction(func(tx *gorm.DB) error {
		nested := &Repository{db: tx}
		nested.noteParticipation(owner.Fingerprint, owner.Home)
		if postgresHomeWritePool(tx) != nil {
			t.Fatal("batch escaped the enclosing transaction")
		}
		lifetime, errClassify := nested.ClassifyConnection(ctx, owner.Fingerprint, owner.Home)
		if errClassify != nil || !lifetime.Controlled {
			t.Fatalf("nested classification: %v", errClassify)
		}
		checkRows(tx, 1)
		return rollback
	})
	if !errors.Is(errTransaction, rollback) {
		t.Fatal(errTransaction)
	}
	checkRows(repo.db, 0)
	if errPinned := repo.db.Connection(func(pinned *gorm.DB) error {
		if postgresHomeWritePool(pinned) != nil {
			t.Fatal("pinned connection would use another session")
		}
		return (&Repository{db: pinned}).RecordParticipation(ctx, owner)
	}); errPinned != nil {
		t.Fatal(errPinned)
	}
	checkRows(repo.db, 1)
}

func TestPostgresParticipationCommitFailureIsNotReplayed(t *testing.T) {
	repo, ctx, owner := newPostgresLifecycleFixture(t)
	// The sequence survives rollback. A second execution would commit and
	// incorrectly promote a socket after an ambiguous first response.
	if errDDL := repo.db.Exec(`CREATE SEQUENCE registration_attempts;
		CREATE FUNCTION reject_registration() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('registration_attempts') = 1 THEN RAISE EXCEPTION 'commit rejected'; END IF;
			RETURN NEW;
		END $$;
		CREATE CONSTRAINT TRIGGER reject_registration AFTER INSERT ON cpa_node_participation
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_registration()`).Error; errDDL != nil {
		t.Fatal(errDDL)
	}
	lifetime, errClassify := repo.ClassifyConnection(ctx, owner.Fingerprint, owner.Home)
	if errClassify == nil || lifetime.Controlled {
		t.Fatalf("commit failure accepted or retried: %v", errClassify)
	}
	var attempts int
	if errRead := repo.db.Raw("SELECT last_value FROM registration_attempts").Scan(&attempts).Error; errRead != nil || attempts != 1 {
		t.Fatalf("registration executions = %d: %v", attempts, errRead)
	}
	if errRecord := repo.RecordParticipation(ctx, owner); errRecord != nil {
		t.Fatalf("new explicit attempt did not recover: %v", errRecord)
	}
}
