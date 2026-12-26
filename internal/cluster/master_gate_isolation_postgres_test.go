package cluster

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

func TestMasterGateTimeoutReasons(t *testing.T) {
	for _, tt := range []struct {
		err  error
		held bool
		want string
	}{
		{&pgconn.PgError{Code: postgresLockNotAvailable}, false, "lock_timeout"},
		{&pgconn.PgError{Code: postgresQueryCanceled}, false, "timeout"},
		{&pgconn.PgError{Code: postgresQueryCanceled}, true, "gate_query_canceled"},
		{&pgconn.PgError{Code: postgresIdleTransactionTimeout}, true, "gate_idle_timeout"},
		{errMasterGateWorkTimeout, true, "gate_work_timeout"},
	} {
		if reason := transactionWarningReason(tt.err, IsLifecycleTimeout(tt.err), false, tt.held); reason != tt.want {
			t.Errorf("reason = %s, want %s", reason, tt.want)
		}
	}
}

func TestPostgresMasterGateStalledOwnerDoesNotTimeoutPeer(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 0)
	owner, peer := f.coordinators[0], f.coordinators[1]
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var before ClusterMasterGateRecord
	if errRead := f.repo.db.First(&before, 1).Error; errRead != nil {
		t.Fatal(errRead)
	}
	// Stall the owner immediately after the locking statement, before the
	// client can send anything else (including ROLLBACK). Run a real election
	// on another connection with the ordinary one-second lock timeout.
	type stalledOwner struct{}
	paused := false
	if errRegister := f.repo.db.Callback().Query().After("gorm:query").Register("test:stall-gate-owner", func(tx *gorm.DB) {
		if !isMasterGateLockQuery(tx) || tx.Statement.Context.Value(stalledOwner{}) == nil || tx.Error != nil {
			return
		}
		paused = true
		if errElect := peer.elect(ctx, electionRequest{home: f.homes[1], epoch: peer.currentElectionEpoch()}); errElect != nil {
			t.Fatal(errElect)
		}
		if peer.electionFailures != 0 || peer.IsMaster() {
			t.Fatalf("peer timed out or stole an unexpired lease: failures=%d master=%t", peer.electionFailures, peer.IsMaster())
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	if errElect := owner.elect(context.WithValue(ctx, stalledOwner{}, true), electionRequest{home: f.homes[0], epoch: owner.currentElectionEpoch()}); errElect != nil {
		t.Fatal(errElect)
	}
	if !paused || owner.IsMaster() || owner.electionFailures != 1 {
		t.Fatal("stalled owner did not fail closed")
	}
	var after ClusterMasterGateRecord
	if errRead := f.repo.db.First(&after, 1).Error; errRead != nil {
		t.Fatal(errRead)
	}
	if after.Term != before.Term || after.MasterKey != before.MasterKey || !after.LeaseUntil.Equal(before.LeaseUntil) {
		t.Fatal("abandoned or follower transaction changed the existing lease")
	}
	if errBeat := owner.heartbeatAndElect(ctx, f.homes[0]); errBeat != nil || !owner.IsMaster() || owner.electionFailures != 0 {
		t.Fatalf("owner did not recover on the next heartbeat: %v", errBeat)
	}
}

func TestPostgresMasterGateClockAfterWait(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if errSeed := repo.db.FirstOrCreate(&ClusterMasterGateRecord{ID: 1}).Error; errSeed != nil {
		t.Fatal(errSeed)
	}
	holder := beginTimestampLockHolder(t, ctx, repo)
	if errChange := holder.Model(&ClusterMasterGateRecord{ID: 1}).Update("term", 42).Error; errChange != nil {
		t.Fatal(errChange)
	}
	pid := make(chan postgresBackendPIDResult, 1)
	done := make(chan error, 1)
	var sampled time.Time
	go func() {
		done <- repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if errPID := postgresContenderBackendPIDHook(pid)(tx); errPID != nil {
				return errPID
			}
			gate, now, errLock := lockMasterGate(tx)
			if errLock != nil {
				return errLock
			}
			if gate.Term != 42 {
				return errors.New("gate read stale term after wait")
			}
			sampled = now
			return nil
		})
	}()
	marker := commitTimestampLockAfterWait(t, ctx, repo, holder, pid)
	if errLock := <-done; errLock != nil || sampled.Before(marker) {
		t.Fatalf("gate clock=%s release marker=%s err=%v", sampled, marker, errLock)
	}
}

func TestPostgresMasterGateTimeoutScope(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	const settings = `SELECT (current_setting('lock_timeout')::interval = interval '1 second') AS lock_ok,
		current_setting('statement_timeout')::interval = ?::interval AS statement_ok,
		current_setting('idle_in_transaction_session_timeout')::interval = ?::interval AS idle_ok`
	check := func(tx *gorm.DB, statement, idle string) error {
		var result struct{ LockOK, StatementOK, IdleOK bool }
		if errRead := tx.Raw(settings, statement, idle).Scan(&result).Error; errRead != nil {
			return errRead
		}
		if !result.LockOK || !result.StatementOK || !result.IdleOK {
			t.Errorf("unexpected settings: %+v, want lock=1s statement=%s idle=%s", result, statement, idle)
		}
		return nil
	}
	if errPin := repo.db.Connection(func(conn *gorm.DB) error {
		for _, shorter := range []bool{false, true} {
			trace := gateTransactionTrace{Interface: conn.Logger, operation: "election", startedAt: time.Now()}
			errTx := trace.transaction(t.Context(), conn, func(tx *gorm.DB) error {
				if errCheck := check(tx, "5s", "5s"); errCheck != nil {
					return errCheck
				}
				statement, idle := "300ms", "400ms"
				if shorter {
					statement, idle = "200ms", "250ms"
					if errSet := tx.Exec(`SET LOCAL statement_timeout = '200ms'; SET LOCAL idle_in_transaction_session_timeout = '250ms'`).Error; errSet != nil {
						return errSet
					}
				}
				if _, _, errLock := lockMasterGate(tx); errLock != nil {
					return errLock
				}
				deadline, ok := tx.Statement.Context.Deadline()
				if !ok || deadline.Sub(trace.lockedAt) != 500*time.Millisecond {
					t.Error("missing cumulative post-lock deadline")
				}
				return check(tx, statement, idle)
			})
			if errTx != nil {
				return errTx
			}
		}
		return runLifecycleTransaction(t.Context(), conn, "test", func(tx *gorm.DB) error { return check(tx, "5s", "5s") })
	}); errPin != nil {
		t.Fatal(errPin)
	}
}

func TestPostgresMasterGateStatementAndWorkBudgetsRollback(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	if errSeed := repo.db.FirstOrCreate(&ClusterMasterGateRecord{ID: 1}).Error; errSeed != nil {
		t.Fatal(errSeed)
	}
	for _, scenario := range []string{"statement", "work"} {
		t.Run(scenario, func(t *testing.T) {
			trace := gateTransactionTrace{Interface: repo.db.Logger, operation: "election", startedAt: time.Now()}
			errTx := trace.transaction(t.Context(), repo.db, func(tx *gorm.DB) error {
				gate, _, errLock := lockMasterGate(tx)
				if errLock != nil {
					return errLock
				}
				if errUpdate := tx.Model(&gate).Update("term", 99).Error; errUpdate != nil {
					return errUpdate
				}
				if scenario == "statement" {
					return tx.Exec("SELECT pg_sleep(2)").Error
				}
				// Isolate the client deadline from the independent server guard.
				if errDisable := tx.Exec("SET LOCAL idle_in_transaction_session_timeout = 0").Error; errDisable != nil {
					return errDisable
				}
				<-tx.Statement.Context.Done()
				return nil
			})
			var pgErr *pgconn.PgError
			if scenario == "statement" && (!errors.As(errTx, &pgErr) || pgErr.Code != postgresQueryCanceled) {
				t.Fatalf("expected server statement timeout: %v", errTx)
			}
			if scenario == "work" && (!errors.Is(errTx, errMasterGateWorkTimeout) || !errors.Is(errTx, context.DeadlineExceeded)) {
				t.Fatalf("expected client work deadline: %v", errTx)
			}
			if !IsLifecycleTimeout(errTx) || trace.commitDuration != 0 || trace.rollbackDuration == 0 {
				t.Fatalf("gate timeout was not observed as rollback: %v", errTx)
			}
			var gate ClusterMasterGateRecord
			if errRead := repo.db.First(&gate, 1).Error; errRead != nil || gate.Term == 99 {
				t.Fatalf("timed out transaction changed term: %+v %v", gate, errRead)
			}
		})
	}
}
