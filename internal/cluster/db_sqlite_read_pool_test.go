package cluster

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestOpenSQLiteReadPoolIsDistinctAndReadOnly(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "home.db")

	db, errOpen := OpenSQLite(ctx, dbPath)
	if errOpen != nil {
		t.Fatalf("OpenSQLite() error = %v", errOpen)
	}
	defer func() {
		if errClose := CloseDB(db); errClose != nil {
			t.Errorf("CloseDB() error = %v", errClose)
		}
	}()

	if errMigrate := AutoMigrate(db); errMigrate != nil {
		t.Fatalf("AutoMigrate() error = %v", errMigrate)
	}

	readDB := ReadDB(db)
	if readDB == nil {
		t.Fatal("ReadDB(db) returned nil")
	}
	if readDB == db {
		t.Fatal("ReadDB(db) returned write db for file-backed WAL SQLite")
	}

	readSQLDB, errReadSQL := readDB.DB()
	if errReadSQL != nil {
		t.Fatalf("readDB.DB() error = %v", errReadSQL)
	}
	writeSQLDB, errWriteSQL := db.DB()
	if errWriteSQL != nil {
		t.Fatalf("db.DB() error = %v", errWriteSQL)
	}
	if readSQLDB == writeSQLDB {
		t.Fatal("ReadDB(db) shares underlying *sql.DB with write pool")
	}

	if got := readSQLDB.Stats().MaxOpenConnections; got != sqliteReadPoolMaxOpenConns {
		t.Fatalf("read pool MaxOpenConnections = %d, want %d", got, sqliteReadPoolMaxOpenConns)
	}

	// Verify ReadDB never escapes an active transaction onto the read pool.
	if errTx := db.Transaction(func(tx *gorm.DB) error {
		if ReadDB(tx) != tx {
			t.Fatal("ReadDB(tx) escaped active transaction")
		}
		return nil
	}); errTx != nil {
		t.Fatalf("Transaction() error = %v", errTx)
	}

	// Hold sqliteReadPoolMaxOpenConns distinct connections open simultaneously so
	// every connection created by the pool is checked for query_only and busy_timeout.
	conns := make([]*sql.Conn, 0, sqliteReadPoolMaxOpenConns)
	closeConns := func() {
		for _, conn := range conns {
			if errCloseConn := conn.Close(); errCloseConn != nil {
				t.Errorf("conn.Close() error = %v", errCloseConn)
			}
		}
		conns = nil
	}
	defer closeConns()
	for i := 0; i < sqliteReadPoolMaxOpenConns; i++ {
		conn, errConn := readSQLDB.Conn(ctx)
		if errConn != nil {
			t.Fatalf("readSQLDB.Conn(%d) error = %v", i, errConn)
		}
		conns = append(conns, conn)

		var queryOnly int
		if errQuery := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); errQuery != nil {
			t.Fatalf("conn[%d] PRAGMA query_only error = %v", i, errQuery)
		}
		if queryOnly != 1 {
			t.Fatalf("conn[%d] PRAGMA query_only = %d, want 1", i, queryOnly)
		}

		var busyTimeout int
		if errTimeout := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); errTimeout != nil {
			t.Fatalf("conn[%d] PRAGMA busy_timeout error = %v", i, errTimeout)
		}
		if busyTimeout != 30000 {
			t.Fatalf("conn[%d] PRAGMA busy_timeout = %d, want 30000", i, busyTimeout)
		}

		_, errInsert := conn.ExecContext(
			ctx,
			`INSERT INTO "log" ("timestamp", "client_ip", "level", "line", "created_at") VALUES (?, ?, ?, ?, ?)`,
			time.Now().UTC(), "127.0.0.1", "info", "should fail", time.Now().UTC(),
		)
		if errInsert == nil {
			t.Fatalf("conn[%d] write succeeded on query_only read pool", i)
		}
		if !strings.Contains(strings.ToLower(errInsert.Error()), "readonly") {
			t.Fatalf("conn[%d] write error = %v, want readonly error", i, errInsert)
		}
	}
	closeConns()

	// Verify writes through GORM on ReadDB(db) also fail.
	if errExec := readDB.Exec(`CREATE TABLE should_not_exist (id INTEGER PRIMARY KEY)`).Error; errExec == nil {
		t.Fatal("CREATE TABLE succeeded on ReadDB(db)")
	}
}

func TestOpenSQLiteReadPoolConcurrentReadsAndWrites(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")

	db, errOpen := OpenSQLite(ctx, dbPath)
	if errOpen != nil {
		t.Fatalf("OpenSQLite() error = %v", errOpen)
	}
	defer func() {
		if errClose := CloseDB(db); errClose != nil {
			t.Errorf("CloseDB() error = %v", errClose)
		}
	}()

	if errMigrate := AutoMigrate(db); errMigrate != nil {
		t.Fatalf("AutoMigrate() error = %v", errMigrate)
	}

	repo := NewRepository(db)
	now := time.Now().UTC()
	// Seed initial records so analytics queries execute non-trivial scans.
	for i := 0; i < 20; i++ {
		payload := fmt.Sprintf(
			`{"timestamp":"%s","provider":"openai","model":"gpt-4o","request_id":"seed-req-%d","session_id":"seed-session","tokens":{"input_tokens":10,"output_tokens":5,"total_tokens":15},"latency_ms":120}`,
			now.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano), i,
		)
		if _, errAppend := repo.AppendUsage(ctx, payload, "127.0.0.1"); errAppend != nil {
			t.Fatalf("seed AppendUsage(%d) error = %v", i, errAppend)
		}
		logPayload := fmt.Sprintf(`{"level":"info","line":"seed log %d","request_id":"seed-req-%d"}`, i, i)
		if _, errLog := repo.AppendAppLog(ctx, "127.0.0.1", "127.0.0.1", logPayload); errLog != nil {
			t.Fatalf("seed AppendAppLog(%d) error = %v", i, errLog)
		}
	}

	const writerCount = 2
	const writesPerWriter = 15
	const readerCount = 6
	const readsPerReader = 10

	errCh := make(chan error, writerCount*writesPerWriter+readerCount*readsPerReader)
	startCh := make(chan struct{})
	var wg sync.WaitGroup

	for w := 0; w < writerCount; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-startCh
			for i := 0; i < writesPerWriter; i++ {
				payload := fmt.Sprintf(
					`{"timestamp":"%s","provider":"openai","model":"gpt-4o","request_id":"w-%d-req-%d","session_id":"seed-session","tokens":{"input_tokens":20,"output_tokens":10,"total_tokens":30},"latency_ms":80}`,
					now.Add(time.Duration(100+worker*writesPerWriter+i)*time.Second).Format(time.RFC3339Nano), worker, i,
				)
				if _, errAppend := repo.AppendUsage(ctx, payload, "127.0.0.1"); errAppend != nil {
					errCh <- fmt.Errorf("writer %d AppendUsage %d: %w", worker, i, errAppend)
					return
				}
				logPayload := fmt.Sprintf(`{"level":"info","line":"writer %d log %d","request_id":"w-%d-req-%d"}`, worker, i, worker, i)
				if _, errLog := repo.AppendAppLog(ctx, "127.0.0.1", "127.0.0.1", logPayload); errLog != nil {
					errCh <- fmt.Errorf("writer %d AppendAppLog %d: %w", worker, i, errLog)
					return
				}
			}
		}(w)
	}

	for r := 0; r < readerCount; r++ {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			<-startCh
			for i := 0; i < readsPerReader; i++ {
				var errRead error
				switch (reader + i) % 7 {
				case 0:
					_, errRead = repo.ListUsageObservabilityRecords(ctx, UsageObservabilityRecordQuery{Limit: 20})
				case 1:
					_, errRead = repo.UsageObservabilityOverview(ctx, UsageObservabilityOverviewQuery{})
				case 2:
					_, errRead = repo.ListUsageObservabilityAggregates(ctx, UsageObservabilityAggregateQuery{GroupBy: "model", Limit: 10})
				case 3:
					_, errRead = repo.ListAppLogs(ctx, AppLogQuery{Limit: 20})
				case 4:
					_, errRead = repo.GetSessionTree(ctx, "seed-session")
				case 5:
					_, errRead = repo.ListBillingCharges(ctx, BillingChargeQuery{Limit: 20})
				case 6:
					_, errRead = repo.BillingOverview(ctx, BillingOverviewQuery{})
				}
				if errRead != nil {
					errCh <- fmt.Errorf("reader %d iter %d: %w", reader, i, errRead)
					return
				}
			}
		}(r)
	}

	close(startCh)
	wg.Wait()
	close(errCh)

	for errRun := range errCh {
		t.Errorf("concurrent read/write error: %v", errRun)
	}

	expectedLogs := int64(20 + writerCount*writesPerWriter)
	result, errList := repo.ListAppLogs(ctx, AppLogQuery{Limit: 10})
	if errList != nil {
		t.Fatalf("final ListAppLogs() error = %v", errList)
	}
	if result.Total != expectedLogs {
		t.Fatalf("final app log count = %d, want %d", result.Total, expectedLogs)
	}
}

func TestOpenSQLiteMemoryUsesSinglePool(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		path string
	}{
		{name: "colon_memory", path: ":memory:"},
		{name: "uri_mode_memory", path: "file:mempooltest?mode=memory&cache=shared"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, errOpen := OpenSQLite(ctx, tc.path)
			if errOpen != nil {
				t.Fatalf("OpenSQLite(%q) error = %v", tc.path, errOpen)
			}
			defer func() {
				if errClose := CloseDB(db); errClose != nil {
					t.Errorf("CloseDB() error = %v", errClose)
				}
			}()
			if ReadDB(db) != db {
				t.Fatalf("ReadDB(db) returned distinct handle for in-memory SQLite %q", tc.path)
			}
		})
	}
}

func TestCloseDBClosesBothPools(t *testing.T) {
	if errNil := CloseDB(nil); errNil != nil {
		t.Fatalf("CloseDB(nil) error = %v", errNil)
	}
	if ReadDB(nil) != nil {
		t.Fatal("ReadDB(nil) returned non-nil")
	}

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "close.db")
	db, errOpen := OpenSQLite(ctx, dbPath)
	if errOpen != nil {
		t.Fatalf("OpenSQLite() error = %v", errOpen)
	}

	readDB := ReadDB(db)
	if readDB == db {
		t.Fatal("expected distinct read pool for file-backed SQLite")
	}
	writeSQLDB, errWriteDB := db.DB()
	if errWriteDB != nil {
		t.Fatalf("db.DB() error = %v", errWriteDB)
	}
	readSQLDB, errReadDB := readDB.DB()
	if errReadDB != nil {
		t.Fatalf("readDB.DB() error = %v", errReadDB)
	}

	if errClose := CloseDB(db); errClose != nil {
		t.Fatalf("CloseDB() error = %v", errClose)
	}
	if errPingWrite := writeSQLDB.PingContext(ctx); errPingWrite == nil {
		t.Fatal("write pool PingContext succeeded after CloseDB")
	}
	if errPingRead := readSQLDB.PingContext(ctx); errPingRead == nil {
		t.Fatal("read pool PingContext succeeded after CloseDB")
	}
}
