package cluster

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A brief write lock held by another process must not stop the coordinator.
func TestCoordinatorSurvivesTransientSQLiteLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "home.db")
	db, errOpen := OpenSQLite(ctx, path)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	if errMigrate := AutoMigrate(db); errMigrate != nil {
		t.Fatal(errMigrate)
	}
	sqlDB, errDB := db.DB()
	if errDB != nil {
		t.Fatal(errDB)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	coordinator := NewCoordinator(NewRepository(db), NodeIdentity{IP: "10.0.0.7", Port: 8317}, CoordinatorOptions{
		HeartbeatInterval: 5 * time.Millisecond,
		HeartbeatTimeout:  4 * time.Second,
	})
	if errInitialize := coordinator.Initialize(ctx); errInitialize != nil {
		t.Fatal(errInitialize)
	}
	startCtx, cancelStart := context.WithCancel(ctx)
	startDone := make(chan error, 1)
	go func() { startDone <- coordinator.Start(startCtx) }()
	stop := func() error {
		cancelStart()
		return <-startDone
	}

	// Another process, such as Litestream, takes the write lock between heartbeats.
	other, errOther := sql.Open("sqlite", path+"?_pragma=busy_timeout(0)")
	if errOther != nil {
		t.Fatal(errOther)
	}
	t.Cleanup(func() { _ = other.Close() })
	other.SetMaxOpenConns(1)
	conn, errConn := other.Conn(ctx)
	if errConn != nil {
		t.Fatal(errConn)
	}
	defer conn.Close()
	time.Sleep(50 * time.Millisecond)
	for range 20 {
		if _, errBegin := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); errBegin != nil {
			t.Fatal(errBegin)
		}
		if _, errWrite := conn.ExecContext(ctx, "UPDATE home_process_incarnation SET last_seen_at = last_seen_at"); errWrite != nil {
			t.Fatal(errWrite)
		}
		time.Sleep(20 * time.Millisecond)
		if _, errCommit := conn.ExecContext(ctx, "COMMIT"); errCommit != nil {
			t.Fatal(errCommit)
		}
		select {
		case errStart := <-startDone:
			t.Fatalf("coordinator stopped on transient lock contention: %v", errStart)
		default:
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for !coordinator.IsMaster() {
		if time.Now().After(deadline) {
			_ = stop()
			t.Fatal("coordinator did not hold mastership after the lock was released")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if errStart := stop(); errStart != nil {
		t.Fatal(errStart)
	}
}

type codedTestError int

func (e codedTestError) Error() string { return "sqlite test error" }
func (e codedTestError) Code() int     { return int(e) }

func TestIsSQLiteLockContention(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{codedTestError(5), true},
		{codedTestError(517), true}, // SQLITE_BUSY_SNAPSHOT
		{codedTestError(6), true},
		{errors.Join(codedTestError(5), context.Canceled), true},
		{codedTestError(19), false}, // SQLITE_CONSTRAINT
		{errors.New("database is locked"), false},
		{nil, false},
	} {
		if got := isSQLiteLockContention(tc.err); got != tc.want {
			t.Errorf("isSQLiteLockContention(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}

func TestOpenSQLiteAppliesBusyTimeoutToNewConnections(t *testing.T) {
	db, errOpen := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "home.db"))
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	sqlDB, errDB := db.DB()
	if errDB != nil {
		t.Fatal(errDB)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxIdleConns(0) // a fresh connection per query
	for range 2 {
		var timeout int
		if errQuery := db.Raw("PRAGMA busy_timeout").Scan(&timeout).Error; errQuery != nil {
			t.Fatal(errQuery)
		}
		if timeout != 30000 {
			t.Fatalf("busy_timeout = %d on a new connection, want 30000", timeout)
		}
	}
}
