package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	log "github.com/sirupsen/logrus"
)

func TestTransactionStatsSummary(t *testing.T) {
	var output bytes.Buffer
	logger := log.StandardLogger()
	oldOutput, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&output)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() { logger.SetOutput(oldOutput); logger.SetLevel(oldLevel) })
	var stats transactionStats
	for i := 1; i <= 20; i++ {
		sample := transactionSample{elapsed: time.Duration(2*i) * time.Millisecond, failed: i <= 2, timedOut: i == 1, sqlCount: 3, planCount: 1, source: "pool"}
		sample.stages[0] = time.Duration(2*i) * time.Microsecond
		if i == 1 {
			sample.stages[len(sample.stages)-1] = 2356 * time.Microsecond
			sample.source = "pinned"
		}
		stats.record("heartbeat", sample)
	}
	stats.record("election", transactionSample{elapsed: time.Second})
	stats.flush()
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "operation=election count=1 avg_ms=1000.000 p95_ms=1000.000 max_ms=1000.000 success=1 failed=0 timeouts=0") ||
		!strings.Contains(lines[1], "operation=heartbeat count=20 avg_ms=21.000 p95_ms=38.000 max_ms=40.000 success=18 failed=2 timeouts=1 sql_count=60 plan_count=20 connection_source_pinned=1 connection_source_pool=19") ||
		!strings.Contains(lines[1], "connection_acquire_avg_ms=0.021 connection_acquire_max_ms=0.040 rollback_count=1 rollback_avg_ms=2.356 rollback_max_ms=2.356") {
		t.Fatalf("unexpected summaries: %s", output.String())
	}
	output.Reset()
	stats.flush()
	if output.Len() != 0 {
		t.Fatal("emitted a stale window")
	}
	var writers sync.WaitGroup
	for range 4 {
		writers.Go(func() {
			for range transactionSampleLimit {
				stats.record("heartbeat", transactionSample{elapsed: time.Millisecond})
			}
		})
	}
	writers.Wait()
	window := stats.operations["heartbeat"]
	if window.count != 4*transactionSampleLimit || len(window.samples) != transactionSampleLimit || window.total != 4*transactionSampleLimit*time.Millisecond {
		t.Fatal("high volume window lost counts or exceeded the sample limit")
	}
}

func TestTransactionStatsOptionalDetails(t *testing.T) {
	var output bytes.Buffer
	logger := log.StandardLogger()
	oldOutput, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&output)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() { logger.SetOutput(oldOutput); logger.SetLevel(oldLevel) })
	trace := gateTransactionTrace{Interface: databaseGORMConfig(time.Second).Logger, operation: "test", connectionSource: "pool", startedAt: time.Now(), commitDuration: 1234 * time.Microsecond}
	stats, _ := transactionDiagnostics(trace.Interface)
	stats.applyDetails(&transactionDetailsState{eventID: 1, deadline: time.Now().Add(time.Minute)})
	logger.SetLevel(log.InfoLevel)
	trace.logResult(nil)
	if output.Len() != 0 {
		t.Fatal("details bypassed global debug")
	}
	logger.SetLevel(log.DebugLevel)
	trace.logResult(nil)
	trace.logResult(context.DeadlineExceeded)
	trace.logResult(context.DeadlineExceeded)
	if strings.Count(output.String(), "cluster transaction | operation=test") != 3 || strings.Count(output.String(), "timeout=true") != 2 {
		t.Fatalf("expected a single detail for every transaction: %s", output.String())
	}
	for _, stage := range transactionStages {
		if optionalTransactionStage(stage) {
			continue
		}
		if strings.Count(output.String(), " "+stage+"_ms=") != 3 {
			t.Fatalf("missing phase %s: %s", stage, output.String())
		}
	}
	if !strings.Contains(output.String(), "commit_ms=1.234 rollback_ms=0.000 timeout=false") {
		t.Fatalf("lost precision or zero values: %s", output.String())
	}
}

func TestTransactionStatsCombinedHeartbeat(t *testing.T) {
	var output bytes.Buffer
	logger := log.StandardLogger()
	oldOutput, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&output)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() { logger.SetOutput(oldOutput); logger.SetLevel(oldLevel) })
	client := time.Now()
	server := client.Add(-24 * time.Hour)
	trace := gateTransactionTrace{Interface: databaseGORMConfig(time.Second).Logger, operation: "membership_heartbeat", startedAt: client.Add(-100 * time.Millisecond), sqlCount: 1}
	stats, _ := transactionDiagnostics(trace.Interface)
	stats.applyDetails(&transactionDetailsState{eventID: 1, deadline: client.Add(time.Minute)})
	trace.observeHeartbeat(trace.startedAt, client, postgresHeartbeatResult{
		StartedAt: server, MemberAt: server.Add(2 * time.Millisecond), HomeAt: server.Add(5 * time.Millisecond), FinishedAt: server.Add(6 * time.Millisecond),
		Found: true, Valid: true, HomeState: sql.NullString{Valid: true, String: HomeIncarnationActive},
	}, true)
	if trace.membershipLock.held(client) != 4*time.Millisecond || trace.homeLock.held(client) != time.Millisecond {
		t.Fatal("held times must not include network latency or clock skew")
	}
	trace.logResult(nil)
	trace.observeHeartbeat(trace.startedAt, client, postgresHeartbeatResult{}, false)
	trace.logResult(context.DeadlineExceeded)
	stats.flush()
	for _, field := range []string{"lock_wait_source=postgres", "lock_held_source=postgres_plus_completion", "membership_lock_wait_ms=2.000", "home_lock_wait_ms=3.000", "heartbeat_sql_ms=100.000 heartbeat_db_ms=6.000", "heartbeat_db_ms=unavailable", "membership_lock_wait_ms=unavailable", "membership_lock_held_ms=unavailable", "home_lock_wait_ms=unavailable", "home_lock_held_ms=unavailable", "membership_lock_wait_unavailable=1 membership_lock_wait_count=1 membership_lock_wait_avg_ms=2.000", "heartbeat_sql_avg_ms=100.000", "heartbeat_db_unavailable=1"} {
		if !strings.Contains(output.String(), field) {
			t.Fatalf("missing %q: %s", field, output.String())
		}
	}
}

func TestTransactionStatsTakeover(t *testing.T) {
	var output bytes.Buffer
	logger := log.StandardLogger()
	oldOutput, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&output)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() { logger.SetOutput(oldOutput); logger.SetLevel(oldLevel) })
	client := time.Now()
	server := client.Add(-24 * time.Hour)
	trace := gateTransactionTrace{
		Interface: databaseGORMConfig(time.Second).Logger, operation: "membership_takeover",
		startedAt: client.Add(-100 * time.Millisecond), sqlCount: 3, takeoverRounds: 3,
		takeoverWriteSQL: 32 * time.Millisecond, takeoverCleanupDB: 2 * time.Millisecond,
	}
	stats, _ := transactionDiagnostics(trace.Interface)
	stats.applyDetails(&transactionDetailsState{eventID: 1, deadline: client.Add(time.Minute)})
	trace.observeTakeoverLocks(client.Add(-40*time.Millisecond), client, postgresTakeoverLocks{
		StartedAt: server, ConfigAt: server.Add(time.Millisecond), MemberAt: server.Add(3 * time.Millisecond), HomeAt: server.Add(6 * time.Millisecond),
		Allowed: true, Found: true, Valid: true, HomeState: sql.NullString{Valid: true, String: HomeIncarnationActive},
	}, true)
	completed := client.Add(67 * time.Millisecond)
	if trace.membershipLock.held(completed) != 70*time.Millisecond || trace.homeLock.held(completed) != 67*time.Millisecond {
		t.Fatal("combined locks lost the Home wait or transaction completion time")
	}
	trace.logResult(nil)
	trace.observeTakeoverLocks(client, client.Add(time.Millisecond), postgresTakeoverLocks{}, false)
	trace.takeoverRounds, trace.sqlCount, trace.takeoverWriteSQL, trace.takeoverCleanupDB = 2, 2, 0, 0
	trace.logResult(context.DeadlineExceeded)
	stats.flush()
	for _, field := range []string{
		"business_round_trips=3", "business_round_trips=5", "takeover_lock_sql_ms=40.000",
		"takeover_config_db_ms=1.000", "membership_lock_wait_ms=2.000", "home_lock_wait_ms=3.000",
		"takeover_write_sql_ms=32.000", "takeover_cleanup_db_ms=2.000", "takeover_config_db_unavailable=1",
		"membership_lock_held_ms=unavailable", "home_lock_wait_ms=unavailable", "takeover_write_sql_count=1",
	} {
		if !strings.Contains(output.String(), field) {
			t.Fatalf("missing %q: %s", field, output.String())
		}
	}
}

func TestTransactionStatsHomeWriteBatch(t *testing.T) {
	var output bytes.Buffer
	logger := log.StandardLogger()
	oldOutput, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&output)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() { logger.SetOutput(oldOutput); logger.SetLevel(oldLevel) })

	trace := gateTransactionTrace{
		Interface: databaseGORMConfig(time.Second).Logger, operation: "home_heartbeat", connectionSource: "pool",
		startedAt: time.Now(), sqlCount: 1, batchDuration: 31567 * time.Microsecond,
		beginDuration: stageUnavailable, commitDuration: stageUnavailable, rollbackDuration: stageUnavailable,
	}
	stats, _ := transactionDiagnostics(trace.Interface)
	stats.applyDetails(&transactionDetailsState{eventID: 1, deadline: time.Now().Add(time.Minute)})
	if err := trace.homeHeartbeatVerdict([][][]byte{{[]byte("active"), []byte("t"), []byte("131"), []byte("403")}}); err != nil {
		t.Fatal(err)
	}
	trace.logResult(nil)
	trace.homeLock.wait, trace.heartbeatDB = stageUnavailable, stageUnavailable
	trace.logResult(context.DeadlineExceeded)
	stats.flush()
	for _, field := range []string{
		"transaction_mode=implicit_batch batch_sql_count=1", batchHeartbeatTimingSources, "batch_ms=31.567",
		"home_lock_wait_ms=0.131", "home_lock_held_ms=0.403", "heartbeat_db_ms=0.534",
		"begin_ms=unavailable", "commit_ms=unavailable", "rollback_ms=unavailable",
		"home_lock_held_ms=unavailable", "heartbeat_db_ms=unavailable", "implicit_batch_count=2 batch_sql_count=2",
		"begin_unavailable=2", "commit_unavailable=2", "rollback_unavailable=2", "batch_avg_ms=31.567",
		"home_lock_held_unavailable=1 home_lock_held_count=1 home_lock_held_avg_ms=0.403",
	} {
		if !strings.Contains(output.String(), field) {
			t.Fatalf("missing %q: %s", field, output.String())
		}
	}
}

func TestTransactionStatsRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var initial, output bytes.Buffer
		logger := log.StandardLogger()
		oldOutput, oldLevel := logger.Out, logger.GetLevel()
		logger.SetOutput(&initial)
		logger.SetLevel(log.WarnLevel)
		defer func() { logger.SetOutput(oldOutput); logger.SetLevel(oldLevel) }()
		stats := &transactionStats{}
		trace := gateTransactionTrace{Interface: homeGORMLogger{transactions: stats, slowThreshold: 2 * time.Second}, operation: "election", startedAt: time.Now().Add(-3 * time.Second)}
		trace.sqlCount, trace.connectionSource, trace.gateWait = 3, "pool", 1456*time.Microsecond
		trace.logResult(nil)
		trace.logResult(nil)
		trace.startedAt = time.Now().Add(-4 * time.Second)
		trace.logResult(nil)
		trace.logResult(context.DeadlineExceeded)
		trace.logResult(&pgconn.PgError{Code: postgresLockNotAvailable})
		trace.operation = "home_heartbeat"
		trace.logResult(nil)
		// Switch under the logger lock before inspecting the synchronous
		// warnings. The timer writes its summary to a separate buffer.
		logger.SetOutput(&output)
		if strings.Count(initial.String(), "cluster transaction | ") != 4 || !strings.Contains(initial.String(), "reason=lock_timeout") {
			t.Fatalf("warnings were not independent: %s", initial.String())
		}
		<-time.After(transactionWarningWindow)
		synctest.Wait()
		if strings.Count(output.String(), "cluster transaction repeated | ") != 1 || !strings.Contains(output.String(), "operation=election reason=slow suppressed=2 interval_ms=10000 avg_ms=3500.000 p95_ms=4000.000 max_ms=4000.000") ||
			!strings.Contains(output.String(), "sql_count=6 plan_count=0 connection_source_pool=2 gate_acquire_avg_ms=1.456 gate_acquire_max_ms=1.456") {
			t.Fatalf("missing suppressed warning summary: %s", output.String())
		}
		trace.operation = "election"
		trace.logResult(nil)
		if !strings.Contains(output.String(), "cluster transaction | operation=election") {
			t.Fatal("warning did not resume")
		}
	})
}
