package cluster

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func TestLifecycleTransactionTraceTracksOnlyAcquiredRows(t *testing.T) {
	ctx := t.Context()
	repo, home, member := newQuiescenceMembership(t, ctx, "trace-membership")
	var observed *gateTransactionTrace
	if errRegister := repo.db.Callback().Query().Before("gorm:query").Register("test:observe-lifecycle-trace", func(tx *gorm.DB) {
		observed, _ = tx.Logger.(*gateTransactionTrace)
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	lifetime := ConnectionLifetime{Fingerprint: member.CertificateFingerprint, ConnectedAt: member.ConnectedAt, Home: home}
	if errHeartbeat := repo.RefreshCPALiveness(ctx, lifetime); errHeartbeat != nil {
		t.Fatal(errHeartbeat)
	}
	if observed == nil || observed.operation != "membership_heartbeat" || observed.membershipLock.acquiredAt.IsZero() || observed.homeLock.acquiredAt.IsZero() {
		t.Fatalf("heartbeat did not observe both rows: %+v", observed)
	}
	if errCleanup := repo.cleanupStaleMembership(ctx, lifetime.Fingerprint, time.Hour); errCleanup != nil {
		t.Fatal(errCleanup)
	}
	if observed == nil || observed.operation != "membership_cleanup" || !observed.membershipLock.acquiredAt.IsZero() || !observed.homeLock.acquiredAt.IsZero() {
		t.Fatalf("cleanup of a fresh membership reported held locks: %+v", observed)
	}
}

func TestGateTransactionTracePreservesRedactionAndThreshold(t *testing.T) {
	repo := newCredentialFoundationTestRepository(t)
	var sqlOutput bytes.Buffer
	baseLogger := log.New()
	baseLogger.SetOutput(&sqlOutput)
	trace := gateTransactionTrace{
		Interface: newParameterizedGORMLogger(newHomeGORMLogger(baseLogger, 2*time.Second)),
		operation: "test", startedAt: time.Now(),
	}
	db := repo.db.Session(&gorm.Session{Logger: &trace})
	if _, ok := db.Logger.(gorm.ParamsFilter); !ok {
		t.Fatal("transaction observer lost SQL parameter filtering")
	}
	secret := "test-secret-must-not-appear"
	if errExec := db.Exec("SELECT * FROM missing_trace_table WHERE secret = ?", secret).Error; errExec == nil {
		t.Fatal("invalid query unexpectedly succeeded")
	}
	if trace.sqlCount != 1 || strings.Contains(sqlOutput.String(), secret) || !strings.Contains(sqlOutput.String(), "secret = ?") {
		t.Fatalf("observer lost trace counts or redaction: count=%d logs=%s", trace.sqlCount, sqlOutput.String())
	}
	var summary bytes.Buffer
	standard := log.StandardLogger()
	oldOutput, oldLevel := standard.Out, standard.GetLevel()
	log.SetOutput(&summary)
	log.SetLevel(log.InfoLevel)
	t.Cleanup(func() { log.SetOutput(oldOutput); log.SetLevel(oldLevel) })
	trace.startedAt = time.Now().Add(-time.Second)
	trace.logResult(nil)
	if summary.Len() != 0 {
		t.Fatal("transaction summary ignored the configured two-second threshold")
	}
	trace.startedAt = time.Now().Add(-3 * time.Second)
	trace.lockedAt = time.Now().Add(-time.Second)
	trace.gateWait, trace.planCount = 20*time.Millisecond, 2
	trace.connectionSource = "pool"
	trace.connectionAcquire = 400 * time.Millisecond
	trace.beginDuration = 65 * time.Millisecond
	trace.rebalanceWait = 30 * time.Millisecond
	trace.rebalanceLockedAt = time.Now().Add(-2 * time.Second)
	trace.membershipLock = transactionLockTiming{wait: 40 * time.Millisecond, acquiredAt: time.Now().Add(-time.Second)}
	trace.homeLock.wait = 50 * time.Millisecond
	trace.rollbackDuration = 60 * time.Millisecond
	trace.logResult(errors.New(secret))
	previousIndex := -1
	for _, expected := range []string{"cluster transaction | operation=test", "success=false", "reason=failure", "total_ms=", "sql_count=1", "plan_count=2", "connection_source=pool", "connection_acquire_ms=400.000", "begin_ms=65", "gate_acquire_ms=20", "gate_held_ms=", "rebalance_acquire_ms=30", "rebalance_held_ms=", "membership_lock_wait_ms=40", "membership_lock_held_ms=", "home_lock_wait_ms=50.000", "home_lock_held_ms=0.000", "commit_ms=0.000", "rollback_ms=60.000", "timeout=false"} {
		index := strings.Index(summary.String(), expected)
		if index <= previousIndex {
			t.Fatalf("missing or out-of-order transaction diagnostic %q: %s", expected, summary.String())
		}
		previousIndex = index
	}
	if strings.Contains(summary.String(), secret) {
		t.Fatal("transaction warning exposed error details")
	}
	summary.Reset()
	trace.startedAt = time.Now()
	trace.logResult(context.DeadlineExceeded)
	if !strings.Contains(summary.String(), "timeout=true") {
		t.Fatalf("short timeout lost its warning: %s", summary.String())
	}
	summary.Reset()
	log.SetLevel(log.DebugLevel)
	trace.startedAt = time.Now().Add(-time.Second)
	trace.logResult(nil)
	trace.logResult(ErrQuiescenceRevisionMismatch)
	if summary.Len() != 0 {
		t.Fatalf("regular transactions logged individually: %s", summary.String())
	}
	stats, _ := transactionDiagnostics(trace.Interface)
	stats.flush()
	if !strings.Contains(summary.String(), "cluster transaction summary | operation=test count=2 avg_ms=") || !strings.Contains(summary.String(), " failed=1") {
		t.Fatalf("missing aggregate: %s", summary.String())
	}
}
