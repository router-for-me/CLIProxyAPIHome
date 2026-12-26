package cluster

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"gorm.io/gorm"
)

func TestPostgresGateTransactionLimits(t *testing.T) {
	db := newLifecyclePostgresDB(t)
	trace := gateTransactionTrace{Interface: db.Logger, operation: "election", startedAt: time.Now()}
	errTransaction := trace.transaction(t.Context(), db, func(tx *gorm.DB) error {
		if deadline, ok := tx.Statement.Context.Deadline(); !ok || time.Until(deadline) > lifecycleTransactionBudget {
			t.Error("gate transaction has no bounded context")
		}
		var limits struct{ Lock, Statement, Idle int64 }
		if errRead := tx.Raw(`SELECT
			(SELECT setting::bigint FROM pg_settings WHERE name = 'lock_timeout') AS lock,
			(SELECT setting::bigint FROM pg_settings WHERE name = 'statement_timeout') AS statement,
			(SELECT setting::bigint FROM pg_settings WHERE name = 'idle_in_transaction_session_timeout') AS idle`).Scan(&limits).Error; errRead != nil {
			return errRead
		}
		if limits.Lock <= 0 || limits.Lock > 1000 || limits.Statement <= 0 || limits.Statement > 5000 || limits.Idle <= 0 || limits.Idle > 5000 {
			t.Errorf("unbounded gate transaction settings (ms): %+v", limits)
		}
		return nil
	})
	if errTransaction != nil {
		t.Fatal(errTransaction)
	}
	db.DefaultTransactionTimeout = time.Second
	checkDeadline := func(tx *gorm.DB) error {
		if deadline, ok := tx.Statement.Context.Deadline(); !ok || time.Until(deadline) > db.DefaultTransactionTimeout {
			t.Error("transaction extended a shorter configured timeout")
		}
		return nil
	}
	if errRun := trace.transaction(t.Context(), db, checkDeadline); errRun != nil {
		t.Fatal(errRun)
	}
	if errRun := runLifecycleTransaction(t.Context(), db, "test", checkDeadline); errRun != nil {
		t.Fatal(errRun)
	}
}

func TestPostgresAbandonedMasterGateReleasesWithoutClientRollback(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	if errSeed := repo.db.FirstOrCreate(&ClusterMasterGateRecord{ID: 1}).Error; errSeed != nil {
		t.Fatal(errSeed)
	}
	// Keep the holder's socket open with a longer client deadline. PostgreSQL
	// alone must release the gate while the client sends no more statements.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var acquired bool
	errHolder := repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if errDisable := tx.Exec("SET LOCAL idle_in_transaction_session_timeout = 0").Error; errDisable != nil {
			return errDisable
		}
		if errConfigure := configureLifecycleTransaction(tx); errConfigure != nil {
			return errConfigure
		}
		if _, _, errLock := lockMasterGate(tx); errLock != nil {
			return errLock
		}
		var gate ClusterMasterGateRecord
		if errWait := repo.db.WithContext(ctx).Raw("SELECT * FROM cluster_master_gate WHERE id = 1 FOR NO KEY UPDATE").Scan(&gate).Error; errWait != nil {
			return errWait
		}
		acquired = gate.ID == 1
		return nil
	})
	// Depending on the transport, COMMIT can observe either SQLSTATE 25P03
	// or a broken socket. The other backend must acquire before COMMIT runs.
	if !acquired || errHolder == nil || ctx.Err() != nil {
		t.Fatalf("expected server-side idle termination, acquired=%t holder=%v", acquired, errHolder)
	}
}

func TestCoordinatorRecoversFromElectionTimeoutButStopsWhenFenced(t *testing.T) {
	repo := newCredentialFoundationTestRepository(t)
	var once sync.Once
	if errRegister := repo.db.Callback().Query().Before("gorm:query").Register("test:timeout-election", func(tx *gorm.DB) {
		if tx.Statement.Table == "cluster_master_gate" {
			once.Do(func() { tx.AddError(context.DeadlineExceeded) })
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	c := NewCoordinator(repo, NodeIdentity{IP: "home-a", Port: 8327}, CoordinatorOptions{HeartbeatInterval: 10 * time.Millisecond})
	if errInit := c.Initialize(t.Context()); errInit != nil {
		t.Fatal(errInit)
	}
	defer c.setMaster(false)
	if c.IsMaster() || c.electionFailures != 1 || !c.lastElectionSuccess.IsZero() {
		t.Fatal("uncommitted election granted leadership")
	}
	home, _ := c.HomeIncarnation()
	if errBeat := c.heartbeatAndElect(t.Context(), home); errBeat != nil || !c.IsMaster() || c.electionFailures != 0 || c.lastElectionSuccess.IsZero() {
		t.Fatalf("leadership did not recover: %v", errBeat)
	}
	if errFence := repo.FenceHomeIncarnation(t.Context(), home, "test"); errFence != nil {
		t.Fatal(errFence)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if errStart := c.Start(ctx); !errors.Is(errStart, ErrHomeIncarnationFenced) || c.IsMaster() {
		t.Fatalf("fenced coordinator retained authority: %v", errStart)
	}
}

func TestFollowerCannotRenewAnotherHomesLease(t *testing.T) {
	for _, backend := range []struct {
		name string
		repo func(*testing.T) *Repository
	}{{"sqlite", newCredentialFoundationTestRepository}, {"postgres", newPostgresQuiescenceRepository}} {
		t.Run(backend.name, func(t *testing.T) {
			f := seedRebalanceFixture(t, backend.repo(t), 0)
			ctx := t.Context()
			owner, follower := f.coordinators[0], f.coordinators[1]
			var gate ClusterMasterGateRecord
			if errRead := f.repo.db.First(&gate, 1).Error; errRead != nil {
				t.Fatal(errRead)
			}
			// The owner's process heartbeat succeeds but its election times out.
			var once sync.Once
			if errRegister := f.repo.db.Callback().Query().Before("gorm:query").Register("test:owner-election-timeout", func(tx *gorm.DB) {
				if tx.Statement.Table == "cluster_master_gate" {
					once.Do(func() { tx.AddError(context.DeadlineExceeded) })
				}
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			if errBeat := owner.heartbeatAndElect(ctx, f.homes[0]); errBeat != nil || owner.IsMaster() {
				t.Fatalf("owner did not demote on timeout: %v", errBeat)
			}
			// Shorten the lease without making the owner's heartbeat stale.
			until := gate.LeaseUntil.Add(-5 * time.Second)
			if errUpdate := f.repo.db.Model(&gate).Update("lease_until", until).Error; errUpdate != nil {
				t.Fatal(errUpdate)
			}
			if errBeat := follower.heartbeatAndElect(ctx, f.homes[1]); errBeat != nil {
				t.Fatal(errBeat)
			}
			master, lease, errLease := f.repo.CurrentMasterLease(ctx, defaultHeartbeatTimeout)
			if errLease != nil || master == nil || !master.matches(f.homes[0]) || !lease.Equal(until) || follower.IsMaster() {
				t.Fatalf("follower extended or preempted the incumbent lease: %v, %v", lease, errLease)
			}
			if errExpire := f.repo.db.Model(&gate).Update("lease_until", time.Unix(1, 0)).Error; errExpire != nil {
				t.Fatal(errExpire)
			}
			if errBeat := follower.heartbeatAndElect(ctx, f.homes[1]); errBeat != nil {
				t.Fatal(errBeat)
			}
			var after ClusterMasterGateRecord
			if errRead := f.repo.db.First(&after, 1).Error; errRead != nil {
				t.Fatal(errRead)
			}
			if !follower.IsMaster() || after.Term != gate.Term+1 || after.MasterKey != rebalanceHomeKey(f.homes[1]) {
				t.Fatal("follower failed to claim the expired lease for itself")
			}
			if errBeat := owner.heartbeatAndElect(ctx, f.homes[0]); errBeat != nil || owner.IsMaster() {
				t.Fatalf("recovered owner preempted the new master: %v", errBeat)
			}
		})
	}
}

func TestDemotionInvalidatesOutstandingElections(t *testing.T) {
	for _, backend := range []struct {
		name string
		repo func(*testing.T) *Repository
	}{{"sqlite", newCredentialFoundationTestRepository}, {"postgres", newPostgresQuiescenceRepository}} {
		t.Run(backend.name, func(t *testing.T) {
			f := seedRebalanceFixture(t, backend.repo(t), 0)
			c := f.coordinators[0]
			request := electionRequest{home: f.homes[0], epoch: c.currentElectionEpoch()}
			var once sync.Once
			if errRegister := f.repo.db.Callback().Update().After("gorm:update").Register("test:demote-during-election", func(tx *gorm.DB) {
				if tx.Statement.Table == "cluster" {
					once.Do(func() { c.setMaster(false) })
				}
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			for _, phase := range []string{"in flight", "queued"} {
				if errElect := c.elect(t.Context(), request); errElect != nil || c.IsMaster() {
					t.Fatalf("%s request restored leadership: %v", phase, errElect)
				}
			}
			if errBeat := c.heartbeatAndElect(t.Context(), request.home); errBeat != nil || !c.IsMaster() {
				t.Fatalf("fresh heartbeat did not restore leadership: %v", errBeat)
			}
		})
	}
}

func TestMasterDeadlineEnforcedWithoutTimer(t *testing.T) {
	c := NewCoordinator(&Repository{}, NodeIdentity{}, CoordinatorOptions{})
	c.mu.Lock()
	_, promoted := c.updateMasterLocked(time.Now().Add(-time.Millisecond))
	c.isMaster = true // Simulate a delayed timer callback.
	c.mu.Unlock()
	if promoted || c.IsMaster() {
		t.Fatal("expired absolute deadline permitted leadership")
	}
}

func TestSQLiteLocalLeaseAccountsForClockPrecision(t *testing.T) {
	f := newRebalanceFixture(t, 0)
	c := f.coordinators[0]
	var gate ClusterMasterGateRecord
	if errRead := f.repo.db.First(&gate, 1).Error; errRead != nil {
		t.Fatal(errRead)
	}
	// Less than one SQLite clock tick remains, so the actual lease may already be over.
	now := gate.LeaseUntil.Add(-500 * time.Microsecond)
	setSQLiteLifecycleTestClock(t, f.repo, &now)
	if errElect := c.elect(t.Context(), electionRequest{home: f.homes[0], epoch: c.currentElectionEpoch()}); errElect != nil {
		t.Fatal(errElect)
	}
	if c.IsMaster() {
		t.Fatal("local leadership extended into the clock uncertainty window")
	}
}

func TestMasterLookupRechecksSnapshotAge(t *testing.T) {
	f := newRebalanceFixture(t, 0)
	now, errNow := DatabaseNow(t.Context(), f.repo.db)
	if errNow != nil {
		t.Fatal(errNow)
	}
	setSQLiteLifecycleTestClock(t, f.repo, &now)
	if errUpdate := f.repo.db.Model(&ClusterMasterGateRecord{}).Where("id = ?", 1).Update("lease_until", now.Add(time.Second)).Error; errUpdate != nil {
		t.Fatal(errUpdate)
	}
	synctest.Test(t, func(t *testing.T) {
		if errRegister := f.repo.db.Callback().Row().After("gorm:row").Register("test:slow-master-read", func(tx *gorm.DB) {
			if strings.Contains(tx.Statement.SQL.String(), "process_seen_at") {
				<-time.After(2 * time.Second)
			}
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
		master, errLookup := f.coordinators[1].CurrentMaster(t.Context())
		if errLookup != nil || master != nil {
			t.Fatalf("expired master returned after slow lookup: %v, %v", master != nil, errLookup)
		}
	})
}

func TestReplacedCoordinatorCannotOverwriteNewProcess(t *testing.T) {
	for _, backend := range []struct {
		name string
		repo func(*testing.T) *Repository
	}{{"sqlite", newCredentialFoundationTestRepository}, {"postgres", newPostgresQuiescenceRepository}} {
		t.Run(backend.name, func(t *testing.T) {
			testCoordinatorReplacement(t, backend.repo(t))
		})
	}
}

func testCoordinatorReplacement(t *testing.T, repo *Repository) {
	node := NodeIdentity{IP: "home-a", Port: 8327}
	old := NewCoordinator(repo, node, CoordinatorOptions{HeartbeatInterval: 10 * time.Millisecond})
	replacement := NewCoordinator(repo, node, CoordinatorOptions{})
	for _, c := range []*Coordinator{old, replacement} {
		if errInit := c.Initialize(t.Context()); errInit != nil {
			t.Fatal(errInit)
		}
		defer c.setMaster(false)
	}
	if replacement.IsMaster() || !old.IsMaster() {
		t.Fatal("replacement preempted a live process at the same address")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if errStart := old.Start(ctx); !errors.Is(errStart, ErrHomeIncarnationInactive) || old.IsMaster() {
		t.Fatalf("superseded Home did not stop: %v", errStart)
	}
	if errCount := old.UpdateClientCount(ctx, 42); errCount != nil {
		t.Fatal(errCount)
	}
	if errRetire := old.RetireHomeIncarnation(ctx); errRetire != nil {
		t.Fatal(errRetire)
	}
	home, _ := replacement.HomeIncarnation()
	if errBeat := replacement.heartbeatAndElect(ctx, home); errBeat != nil || !replacement.IsMaster() {
		t.Fatalf("retired owner blocked replacement: %v", errBeat)
	}
	master, errMaster := replacement.CurrentMaster(ctx)
	if errMaster != nil || master == nil || !master.matches(home) || master.ClientCount == 42 {
		t.Fatalf("old Home overwrote its replacement: %v", errMaster)
	}
}

func TestPostgresCoordinatorKeepsHeartbeatDuringElectionContention(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	coordinator := NewCoordinator(repo, NodeIdentity{IP: "home-a", Port: 8327}, CoordinatorOptions{HeartbeatInterval: 100 * time.Millisecond})
	if errInit := coordinator.Initialize(t.Context()); errInit != nil {
		t.Fatal(errInit)
	}
	defer coordinator.setMaster(false)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	holder := beginTimestampLockHolder(t, ctx, repo)
	// Simulate a legacy holder without the shorter gate idle limit.
	if errLock := holder.Exec("SELECT id FROM cluster_master_gate WHERE id = 1 FOR NO KEY UPDATE").Error; errLock != nil {
		t.Fatal(errLock)
	}
	holderPID := make(chan postgresBackendPIDResult, 1)
	if errPID := postgresContenderBackendPIDHook(holderPID)(holder); errPID != nil {
		t.Fatal(errPID)
	}
	contenderPID := make(chan postgresBackendPIDResult, 1)
	var once sync.Once
	if errRegister := repo.db.Callback().Query().Before("gorm:query").Register("test:observe-election", func(tx *gorm.DB) {
		if tx.Statement.Table == "cluster_master_gate" {
			once.Do(func() {
				if errPID := postgresContenderBackendPIDHook(contenderPID)(tx.Session(&gorm.Session{NewDB: true})); errPID != nil {
					tx.AddError(errPID)
				}
			})
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	changes := make(chan bool, 2)
	coordinator.SetOnMasterChanged(func(master bool) { changes <- master })
	done := make(chan struct{})
	var errStart error
	go func() {
		defer close(done)
		errStart = coordinator.Start(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	// Measure both heartbeats on the database clock after PostgreSQL confirms
	// the election is waiting for this specific lock holder.
	waitForPostgresContendersBlockedByHolder(t, ctx, repo, holderPID, contenderPID)
	firstWait, errNow := DatabaseNow(ctx, holder)
	if errNow != nil {
		t.Fatal(errNow)
	}
	waitMaster := func(want bool) {
		t.Helper()
		select {
		case got := <-changes:
			if got != want {
				t.Fatalf("master = %t, want %t", got, want)
			}
		case <-done:
			t.Fatalf("coordinator exited during contention: %v", errStart)
		case <-ctx.Done():
			t.Fatalf("no change to master=%t: %v", want, ctx.Err())
		}
	}
	waitMaster(false)
	var node ClusterNodeRecord
	var process HomeProcessIncarnationRecord
	if errNode := repo.db.First(&node).Error; errNode != nil {
		t.Fatal(errNode)
	}
	if errProcess := repo.db.First(&process).Error; errProcess != nil {
		t.Fatal(errProcess)
	}
	if !node.LastSeenAt.After(firstWait) || !process.LastSeenAt.After(firstWait) {
		t.Fatalf("heartbeats stalled after %s: node=%s process=%s", firstWait, node.LastSeenAt, process.LastSeenAt)
	}
	if errRollback := holder.Rollback().Error; errRollback != nil {
		t.Fatal(errRollback)
	}
	waitMaster(true)
}

func TestMasterRequiresLiveExactIncarnationAndLease(t *testing.T) {
	for _, scenario := range []string{"expired lease", "wrong process", "fenced", "stale process", "invalid term", "duplicate flags"} {
		t.Run(scenario, func(t *testing.T) {
			f := newRebalanceFixture(t, 0)
			db := f.repo.db
			gate := db.Model(&ClusterMasterGateRecord{}).Where("id = ?", 1)
			var errChange error
			switch scenario {
			case "expired lease":
				errChange = gate.Update("lease_until", time.Unix(1, 0)).Error
			case "wrong process":
				errChange = gate.Update("master_key", rebalanceHomeKey(f.homes[1])).Error
			case "fenced":
				errChange = f.repo.FenceHomeIncarnation(t.Context(), f.homes[0], "test")
			case "stale process":
				errChange = db.Model(&HomeProcessIncarnationRecord{}).Where("home_ip = ?", f.homes[0].IP).Update("last_seen_at", time.Unix(1, 0)).Error
			case "invalid term":
				errChange = gate.Update("term", 0).Error
			case "duplicate flags":
				errChange = db.Model(&ClusterNodeRecord{}).Where("ip = ?", f.homes[1].IP).Update("is_master", true).Error
			}
			if errChange != nil {
				t.Fatal(errChange)
			}
			for _, lookup := range []func(context.Context) (*ClusterNodeRecord, error){f.coordinators[1].CurrentMaster, f.repo.CurrentMasterNode} {
				if master, errLookup := lookup(t.Context()); errLookup != nil || master != nil {
					t.Errorf("invalid master accepted: master=%v error=%v", master != nil, errLookup)
				}
			}
			if scenario == "fenced" || scenario == "stale process" {
				if errElect := f.coordinators[1].heartbeatAndElect(t.Context(), f.homes[1]); errElect != nil {
					t.Fatal(errElect)
				}
				if !f.coordinators[1].IsMaster() {
					t.Error("ineligible process prevented takeover")
				}
			}
			if scenario == "stale process" {
				// A process that recovers without being fenced can resume as a
				// follower. Its earlier start time cannot revoke a newer valid lease.
				if errElect := f.coordinators[0].heartbeatAndElect(t.Context(), f.homes[0]); errElect != nil {
					t.Fatal(errElect)
				}
				if f.coordinators[0].IsMaster() {
					t.Fatal("recovered process preempted the active master's lease")
				}
			}
		})
	}
}
