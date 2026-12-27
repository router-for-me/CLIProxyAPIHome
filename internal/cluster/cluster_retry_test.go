package cluster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestClusterRetryBoundAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lock := &pgconn.PgError{Code: "55P03"}
		for _, tc := range []struct {
			err      error
			attempts int
		}{
			{lock, 3},
			{context.DeadlineExceeded, 3},
			{errors.Join(sql.ErrTxDone, context.DeadlineExceeded), 3},
			{fmt.Errorf("election: %w", errors.Join(context.DeadlineExceeded, fmt.Errorf("commit: %w", sql.ErrTxDone))), 3},
			{sql.ErrTxDone, 1},
			{errors.Join(sql.ErrTxDone, lock), 1},
			{errors.Join(ErrHomeIncarnationFenced, context.DeadlineExceeded), 1},
			{errors.Join(&pgconn.PgError{Code: "28P01"}, context.DeadlineExceeded), 1},
			{errors.Join(errors.Join(sql.ErrTxDone, errors.New("permanent")), context.DeadlineExceeded), 1},
			{fmt.Errorf("read: %w", errors.Join(io.EOF, context.DeadlineExceeded)), 3},
			{errors.Join(lock, ErrHomeIncarnationFenced), 1},
			{fmt.Errorf("recovery: %w", errors.Join(lock, errors.New("invalid state"))), 1},
			{&pgconn.PgError{Code: "28P01"}, 1},
			{errors.New("conn closed"), 1},
		} {
			calls := 0
			err := retryClusterOperation(t.Context(), "test", func() error {
				calls++
				return tc.err
			})
			if !errors.Is(err, tc.err) || calls != tc.attempts {
				t.Fatalf("failure %v: calls=%d, error=%v", tc.err, calls, err)
			}
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		calls := 0
		go func() {
			done <- retryClusterOperation(ctx, "test", func() error {
				calls++
				return lock
			})
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("canceled retry: calls=%d, error=%v", calls, err)
		}
	})
}

func TestClusterRetryAfterDeadlineRollback(t *testing.T) {
	for _, operation := range []string{"lifecycle", "election"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				connector := &gateTraceConnector{}
				pool := sql.OpenDB(connector)
				defer func() {
					if errClose := pool.Close(); errClose != nil {
						t.Error(errClose)
					}
				}()
				db, errOpen := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{DisableAutomaticPing: true})
				if errOpen != nil {
					t.Fatal(errOpen)
				}
				body := func(tx *gorm.DB) error {
					// Let database/sql finish automatic rollback before GORM tries Commit.
					<-tx.Statement.Context.Done()
					synctest.Wait()
					return nil
				}
				var err error
				if operation == "election" {
					trace := gateTransactionTrace{Interface: db.Logger, operation: operation, startedAt: time.Now()}
					err = trace.transaction(t.Context(), db, body)
				} else {
					err = runLifecycleTransaction(t.Context(), db, operation, body)
				}
				if connector.rollbacks != 1 || connector.commits != 0 || !errors.Is(err, sql.ErrTxDone) || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected deadline rollback, got %v, driver: %+v", err, connector)
				}
				if !retryableCoordinatorError(err) {
					t.Fatalf("automatic rollback classified as permanent: %v", err)
				}
			})
		})
	}
}

func TestCoordinatorStartRecoversAfterDeadlineRollback(t *testing.T) {
	repo := newCredentialFoundationTestRepository(t)
	c := NewCoordinator(repo, NodeIdentity{IP: "home", Port: 8327}, CoordinatorOptions{HeartbeatInterval: 20 * time.Millisecond})
	if errInit := c.Initialize(t.Context()); errInit != nil {
		t.Fatal(errInit)
	}
	defer c.setMaster(false)
	if !c.IsMaster() {
		t.Fatal("initial election did not grant leadership")
	}
	var once sync.Once
	if errRegister := repo.db.Callback().Query().Before("gorm:query").Register("test:election-rollback", func(tx *gorm.DB) {
		if tx.Statement.Table == "cluster_master_gate" {
			once.Do(func() { tx.AddError(errors.Join(sql.ErrTxDone, context.DeadlineExceeded)) })
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	changes := make(chan bool, 2)
	c.SetOnMasterChanged(func(master bool) { changes <- master })
	done := make(chan struct{})
	var errStart error
	go func() {
		defer close(done)
		errStart = c.Start(ctx)
	}()
	defer func() {
		cancel()
		<-done
		if errStart != nil {
			t.Errorf("coordinator exited: %v", errStart)
		}
	}()
	// A failed election must demote first and regain authority only on a new heartbeat.
	for _, want := range []bool{false, true} {
		select {
		case got := <-changes:
			if got != want {
				t.Fatalf("master = %t, want %t", got, want)
			}
		case <-done:
			t.Fatalf("coordinator exited before master=%t", want)
		case <-ctx.Done():
			t.Fatalf("waiting for master=%t: %v", want, ctx.Err())
		}
	}
}

func TestEventWatcherRetriesOnlySafeOperationsInOrder(t *testing.T) {
	repo := newCredentialFoundationTestRepository(t)
	ctx := t.Context()
	maxID, errMax := repo.MaxEventID(ctx)
	if errMax != nil {
		t.Fatal(errMax)
	}
	for i, scope := range []string{"auth", "cpa-fence", "config"} {
		if errAppend := repo.AppendEvent(ctx, scope, "test", "entity", int64(i+1)); errAppend != nil {
			t.Fatal(errAppend)
		}
	}
	reads := 0
	if errRegister := repo.db.Callback().Query().Before("gorm:query").Register("test:fail-event-read", func(tx *gorm.DB) {
		reads++
		if reads == 1 {
			tx.AddError(io.ErrUnexpectedEOF)
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	var calls []string
	lock := &pgconn.PgError{Code: "55P03"}
	var cursor int64
	watcher := NewEventWatcherFrom(repo, time.Second, maxID, func(_ context.Context, event ClusterEventRecord) error {
		calls = append(calls, event.Scope)
		if event.Scope == "cpa-fence" {
			cursor = int64(event.ID)
			if len(calls) == 2 {
				return lock
			}
		}
		if event.Scope == "config" {
			return lock
		}
		return nil
	})
	if errPoll := watcher.poll(ctx); !errors.Is(errPoll, lock) {
		t.Fatalf("config callback failure: %v", errPoll)
	}
	if reads != 2 || !slices.Equal(calls, []string{"auth", "cpa-fence", "cpa-fence", "config"}) || watcher.lastSeenID != cursor {
		t.Fatalf("reads=%d callbacks=%v cursor=%d, want %d", reads, calls, watcher.lastSeenID, cursor)
	}
}

func TestCoordinatorRetriesRecoveryWithSameIdentity(t *testing.T) {
	repo := newCredentialFoundationTestRepository(t)
	var attempts []HomeIncarnationID
	c := NewCoordinator(repo, NodeIdentity{IP: "home", Port: 8327}, CoordinatorOptions{
		StartupRecovery: func(_ context.Context, id HomeIncarnationID) error {
			attempts = append(attempts, id)
			if len(attempts) == 1 {
				return context.DeadlineExceeded
			}
			return nil
		},
	})
	defer c.setMaster(false)
	if errInit := c.Initialize(t.Context()); errInit != nil {
		t.Fatal(errInit)
	}
	id, initialized := c.HomeIncarnation()
	if !initialized || len(attempts) != 2 || attempts[0] != id || attempts[1] != id {
		t.Fatalf("startup identities: %v, published %v", attempts, id)
	}
}
