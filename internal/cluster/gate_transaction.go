package cluster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// gateTransactionTrace observes one transaction without changing SQL logging or
// recording parameters. Separate locking queries include their round trips;
// combined PostgreSQL statements measure individual lock phases on the server.
// Held intervals include commit or rollback completion.
type gateTransactionTrace struct {
	gormlogger.Interface
	operation         string
	ackMismatch       ackOutcome
	startedAt         time.Time
	nowFunc           func() time.Time
	connectionAcquire time.Duration
	connectDuration   time.Duration
	beginDuration     time.Duration
	connectionSource  string
	pool              *sql.DB
	backendPID        uint32
	lockedAt          time.Time
	gateWait          time.Duration
	gateWorkCancel    context.CancelFunc
	rebalanceLockedAt time.Time
	rebalanceWait     time.Duration
	sqlCount          int
	planCount         int
	membershipLock    transactionLockTiming
	homeLock          transactionLockTiming
	heartbeatSQL      time.Duration
	heartbeatDB       time.Duration
	takeoverRounds    int
	takeoverLockSQL   time.Duration
	takeoverConfigDB  time.Duration
	takeoverWriteSQL  time.Duration
	takeoverCleanupDB time.Duration
	batchDuration     time.Duration
	commitDuration    time.Duration
	rollbackDuration  time.Duration
	rollbackRequested bool
}

type transactionLockTiming struct {
	wait       time.Duration
	serverHeld time.Duration
	acquiredAt time.Time
}

func (l transactionLockTiming) held(end time.Time) time.Duration {
	if l.wait == stageUnavailable {
		return stageUnavailable
	}
	if l.serverHeld != 0 {
		return l.serverHeld
	}
	return lockHeldDuration(l.acquiredAt, end)
}

func lockHeldDuration(acquiredAt, end time.Time) time.Duration {
	if acquiredAt.IsZero() {
		return 0
	}
	return end.Sub(acquiredAt)
}

// firstLifecycleRow measures the locking query, including its round trip. A
// skipped or missing row has query time but does not start a held interval.
func firstLifecycleRow(query *gorm.DB, dest any, conditions ...any) error {
	trace, observed := query.Logger.(*gateTransactionTrace)
	if !observed {
		return query.First(dest, conditions...).Error
	}
	start := time.Now()
	err := query.First(dest, conditions...).Error
	end := time.Now()
	var timing *transactionLockTiming
	switch dest.(type) {
	case *CPANodeMembershipRecord:
		timing = &trace.membershipLock
	case *HomeProcessIncarnationRecord:
		timing = &trace.homeLock
	default:
		return err
	}
	timing.wait += end.Sub(start)
	if err == nil && timing.acquiredAt.IsZero() {
		timing.acquiredAt = end
	}
	return err
}

// observeClusterTransaction only instruments the caller's transaction. Unlike
// election transactions it must not install a deadline or change session limits.
func observeClusterTransaction(ctx context.Context, db *gorm.DB, operation string, fn func(*gorm.DB) error) error {
	trace := gateTransactionTrace{Interface: db.Logger, operation: operation, startedAt: time.Now()}
	err := trace.observeTransaction(ctx, db, fn)
	trace.logResult(err)
	return err
}

var errMasterGateWorkTimeout = fmt.Errorf("master gate work budget exhausted: %w", context.DeadlineExceeded)

// Bound acquisition, execution and completion, including transactions on external
// pools that do not install the server-side limits as part of BEGIN.
func (t *gateTransactionTrace) transaction(ctx context.Context, db *gorm.DB, fn func(*gorm.DB) error) error {
	if db.Dialector.Name() != "postgres" {
		return t.observeTransaction(ctx, db, fn)
	}
	ctx, cancel := lifecycleContextWithTimeout(ctx, db.DefaultTransactionTimeout)
	defer cancel()
	// Report a stalled transaction before the overall deadline. Only capture
	// immutable values since the transaction is still updating the trace.
	operation, startedAt := t.operation, t.startedAt
	stats, _ := transactionDiagnostics(t.Interface)
	pending := time.AfterFunc(2*lifecycleLockTimeout, func() {
		elapsed := time.Since(startedAt)
		if stats.allowWarning(operation, "running", transactionSample{elapsed: elapsed}) {
			log.Warnf("cluster transaction still running | operation=%s elapsed_ms=%d", operation, elapsed.Milliseconds())
		}
	})
	defer pending.Stop()
	errTransaction := t.observeTransaction(ctx, db, func(tx *gorm.DB) error {
		if errConfigure := configureLifecycleTransaction(tx); errConfigure != nil {
			return errConfigure
		}
		// Keep the original transaction context for completion. Only statements
		// after lockMasterGate use the shorter cumulative work deadline.
		beforeGate := tx.Statement.Context
		defer func() {
			if t.gateWorkCancel != nil {
				t.gateWorkCancel()
				t.gateWorkCancel = nil
				tx.Statement.Context = beforeGate
			}
		}()
		errBody := fn(tx)
		// Check elapsed time too: a delayed timer must not authorize COMMIT.
		if t.gateWorkCancel != nil && time.Since(t.lockedAt) >= masterGateWorkBudget {
			return errors.Join(errBody, errMasterGateWorkTimeout)
		}
		return errBody
	})
	if errTransaction != nil && ctx.Err() != nil {
		return errors.Join(errTransaction, ctx.Err())
	}
	return errTransaction
}

// observeTransaction observes startup without taking over database/sql connection retries.
// PostgreSQL's query tracer measures BEGIN; the remaining startup time includes
// acquisition, dialing/authentication and framework overhead. GORM owns completion.
func (t *gateTransactionTrace) observeTransaction(ctx context.Context, db *gorm.DB, fn func(*gorm.DB) error) error {
	if t.nowFunc == nil {
		t.nowFunc = time.Now
	}
	db = db.Session(&gorm.Session{Logger: t, Context: contextOrBackground(ctx)})
	if db.Error != nil {
		return db.Error
	}
	// Measure GORM completion after the callback returns. A failed commit
	// includes any cleanup by GORM. Nested savepoints do not commit the outer tx.
	if _, nested := db.Statement.ConnPool.(gorm.TxCommitter); !nested {
		body := fn
		var completedAt time.Time
		fn = func(tx *gorm.DB) error {
			err := body(tx)
			t.rollbackRequested = err != nil
			completedAt = t.nowFunc()
			return err
		}
		defer func() {
			if completedAt.IsZero() {
				return
			}
			elapsed := t.nowFunc().Sub(completedAt)
			if t.rollbackRequested {
				t.rollbackDuration = elapsed
			} else {
				t.commitDuration = elapsed
			}
		}()
	}
	// Let GORM apply configured deadlines without instrumenting startup.
	if db.DefaultTransactionTimeout > 0 {
		t.connectionSource = "unavailable"
		return db.Transaction(fn)
	}
	pool, pooled := db.Statement.ConnPool.(*sql.DB)
	if !pooled {
		// Never acquire a second connection when a caller already pinned one or
		// opened a transaction. In particular, SQLite may have only one connection.
		if _, nested := db.Statement.ConnPool.(gorm.TxCommitter); nested {
			t.connectionSource = "transaction"
			return db.Transaction(fn)
		}
		if _, pinned := db.Statement.ConnPool.(*sql.Conn); pinned {
			t.connectionSource = "pinned"
			return t.beginTransaction(db, fn)
		}
		// Custom/prepared pools may hide acquisition inside BeginTx; do not report
		// their combined startup latency as a measured BEGIN-only duration.
		t.connectionSource = "unavailable"
		return db.Transaction(fn)
	}
	// DB.BeginTx owns the entire retry budget, including its final always-new
	// acquisition. Repeated DB.Conn calls cannot preserve that guarantee.
	t.connectionSource = "unavailable"
	t.pool = pool
	startup := postgresTransactionStartup{nowFunc: t.nowFunc, takeover: t.operation == "membership_takeover"}
	transactionCtx := db.Statement.Context
	db = db.WithContext(context.WithValue(transactionCtx, postgresTransactionStartupKey{}, &startup))
	started := t.nowFunc()
	recordStartup := func() {
		if startup.observed {
			t.connectionSource = "pool"
			t.backendPID = startup.backendPID
			t.connectDuration = startup.connectDuration
			t.beginDuration = startup.beginDuration
			t.connectionAcquire = t.nowFunc().Sub(started) - startup.beginDuration
		}
	}
	entered := false
	errTransaction := db.Transaction(func(tx *gorm.DB) error {
		recordStartup()
		entered = true
		// Do not observe statements from the body as transaction startup. Keep
		// the same GORM transaction object for callback and completion handling.
		tx.Statement.Context = transactionCtx
		return fn(tx)
	})
	if !entered {
		recordStartup()
	}
	return errTransaction
}

// beginTransaction records BEGIN failures too, but excludes all callback/commit work.
func (t *gateTransactionTrace) beginTransaction(db *gorm.DB, fn func(*gorm.DB) error) error {
	started := t.nowFunc()
	entered := false
	errTransaction := db.Transaction(func(tx *gorm.DB) error {
		t.beginDuration += t.nowFunc().Sub(started)
		entered = true
		return fn(tx)
	})
	if !entered {
		t.beginDuration += t.nowFunc().Sub(started)
	}
	return errTransaction
}

// ParamsFilter keeps the application's parameter-redaction boundary when GORM
// sees this observer instead of the underlying parameterized logger.
func (t *gateTransactionTrace) ParamsFilter(_ context.Context, sql string, _ ...interface{}) (string, []interface{}) {
	return sql, nil
}

func (t *gateTransactionTrace) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	t.sqlCount++
	t.Interface.Trace(ctx, begin, fc, err)
}

func (t *gateTransactionTrace) logResult(err error) {
	finishedAt := time.Now()
	total := finishedAt.Sub(t.startedAt)
	stats, threshold := transactionDiagnostics(t.Interface)
	timedOut := err != nil && IsLifecycleTimeout(err)
	debug := stats != nil && log.IsLevelEnabled(log.DebugLevel)
	reason := transactionWarningReason(err, timedOut, total >= threshold, !t.lockedAt.IsZero())
	if !debug && reason == "" {
		return
	}
	sample := transactionSample{
		elapsed: total, failed: err != nil, timedOut: timedOut,
		sqlCount: t.sqlCount, planCount: t.planCount, source: t.connectionSource, implicitBatch: t.batchDuration != 0,
		takeoverRounds: t.takeoverRounds,
		stages: [len(transactionStages)]time.Duration{
			t.connectionAcquire, t.beginDuration, t.gateWait, lockHeldDuration(t.lockedAt, finishedAt),
			t.rebalanceWait, lockHeldDuration(t.rebalanceLockedAt, finishedAt),
			t.membershipLock.wait, t.membershipLock.held(finishedAt),
			t.homeLock.wait, t.homeLock.held(finishedAt),
			t.heartbeatSQL, t.heartbeatDB, t.batchDuration,
			t.takeoverLockSQL, t.takeoverConfigDB, t.takeoverWriteSQL, t.takeoverCleanupDB,
			t.commitDuration, t.rollbackDuration,
		},
	}
	if t.operation == "quiescence_ack" {
		sample.ack = classifyAckOutcome(err, timedOut, t.ackMismatch)
	}
	if debug {
		stats.record(t.operation, sample)
	}
	warn := reason != "" && stats.allowWarning(t.operation, reason, sample)
	if !warn && !(debug && stats.detailsEnabled(finishedAt)) {
		return
	}

	// Opt-in detail includes suppressed warnings without raising their log level.
	var fields strings.Builder
	if reason != "" {
		fmt.Fprintf(&fields, " reason=%s", reason)
	}
	if sample.ack != "" {
		fmt.Fprintf(&fields, " ack_outcome=%s", sample.ack)
	}
	fmt.Fprintf(&fields, " total_ms=%.3f sql_count=%d plan_count=%d connection_source=%s", milliseconds(total), t.sqlCount, t.planCount, t.connectionSource)
	if t.connectDuration > 0 {
		fmt.Fprintf(&fields, " connection_open_ms=%.3f", milliseconds(t.connectDuration))
	}
	if t.pool != nil && (timedOut || t.connectionAcquire >= membershipLockBudget) {
		// Pool-wide totals, not time attributed to this particular acquisition.
		s := t.pool.Stats()
		fmt.Fprintf(&fields, " pool_open=%d pool_in_use=%d pool_idle=%d pool_max=%d pool_wait_count_total=%d pool_wait_ms_total=%.3f",
			s.OpenConnections, s.InUse, s.Idle, s.MaxOpenConnections, s.WaitCount, milliseconds(s.WaitDuration))
	}
	if t.backendPID != 0 {
		fmt.Fprintf(&fields, " pg_backend_pid=%d", t.backendPID)
	}
	if sample.implicitBatch {
		fmt.Fprintf(&fields, " transaction_mode=implicit_batch batch_sql_count=%d", t.sqlCount)
		if t.operation == "home_heartbeat" || t.operation == "quiescence_ack" || t.operation == "membership_participation" {
			fields.WriteString(batchHeartbeatTimingSources)
		}
	} else if t.heartbeatSQL > 0 || t.takeoverLockSQL > 0 {
		fields.WriteString(postgresLockTimingSources)
	}
	if t.takeoverRounds > 0 {
		fmt.Fprintf(&fields, " business_round_trips=%d", t.takeoverRounds)
	}
	for i, duration := range sample.stages {
		if duration < 0 {
			fmt.Fprintf(&fields, " %s_ms=unavailable", transactionStages[i])
			continue
		}
		if duration == 0 && optionalTransactionStage(transactionStages[i]) {
			continue
		}
		fmt.Fprintf(&fields, " %s_ms=%.3f", transactionStages[i], milliseconds(duration))
	}
	const message = "cluster transaction | operation=%s success=%t%s timeout=%t"
	if warn {
		log.Warnf(message, t.operation, err == nil, fields.String(), timedOut)
	} else {
		log.Debugf(message, t.operation, err == nil, fields.String(), timedOut)
	}
}
