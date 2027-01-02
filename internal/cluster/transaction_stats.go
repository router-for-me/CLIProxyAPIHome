package cluster

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	log "github.com/sirupsen/logrus"
	gormlogger "gorm.io/gorm/logger"
)

const (
	transactionSampleLimit   = 1024
	transactionWarningWindow = 10 * time.Second
)

// Each database logger owns its counters. Keys are internal operation names and
// fixed diagnostic categories, never request data, error text or SQL parameters.
type transactionStats struct {
	mu         sync.Mutex
	details    atomic.Pointer[transactionDetailsState]
	operations map[string]*transactionSummary
	warnings   map[transactionWarningKey]*transactionSummary
}

// Unlike a skipped stage (zero), this stage could not be measured.
const stageUnavailable time.Duration = -1

const batchHeartbeatTimingSources = " lock_wait_source=postgres lock_held_source=postgres_until_statement_end"
const postgresLockTimingSources = " lock_wait_source=postgres lock_held_source=postgres_plus_completion"

// The same stage list drives individual logs and both summary windows.
var transactionStages = [...]string{
	"connection_acquire", "begin", "gate_acquire", "gate_held",
	"rebalance_acquire", "rebalance_held", "membership_lock_wait", "membership_lock_held",
	"home_lock_wait", "home_lock_held", "heartbeat_sql", "heartbeat_db", "batch",
	"takeover_lock_sql", "takeover_config_db", "takeover_write_sql", "takeover_cleanup_db", "commit", "rollback",
}

func optionalTransactionStage(stage string) bool {
	return stage == "batch" || strings.HasPrefix(stage, "heartbeat_") || strings.HasPrefix(stage, "takeover_")
}

type transactionSample struct {
	elapsed             time.Duration
	failed, timedOut    bool
	ack                 ackOutcome
	sqlCount, planCount int
	source              string
	implicitBatch       bool
	takeoverRounds      int
	stages              [len(transactionStages)]time.Duration
}

type transactionSummary struct {
	count, failed, timeouts int64
	ackOutcomes             map[ackOutcome]int64
	total, maximum          time.Duration
	samples                 []time.Duration
	sqlCount, planCount     int64
	batches, batchSQL       int64
	takeoverRounds          int64
	sources                 map[string]int64
	stages                  [len(transactionStages)]struct {
		count, unavailable int64
		total, maximum     time.Duration
	}
}

type transactionWarningKey struct{ operation, reason string }

func milliseconds(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func transactionDiagnostics(logger gormlogger.Interface) (*transactionStats, time.Duration) {
	if wrapped, ok := logger.(parameterizedGORMLogger); ok {
		logger = wrapped.inner
	}
	if home, ok := logger.(homeGORMLogger); ok {
		return home.transactions, home.slowThreshold
	}
	return nil, defaultDatabaseSlowQueryThreshold
}

func (s *transactionStats) record(operation string, sample transactionSample) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.operations == nil {
		s.operations = make(map[string]*transactionSummary)
	}
	v := s.operations[operation]
	if v == nil {
		v = &transactionSummary{}
		s.operations[operation] = v
	}
	v.add(sample)
}

func (v *transactionSummary) add(sample transactionSample) {
	v.count++
	v.total += sample.elapsed
	v.maximum = max(v.maximum, sample.elapsed)
	if sample.failed {
		v.failed++
	}
	if sample.timedOut {
		v.timeouts++
	}
	if sample.ack != "" {
		if v.ackOutcomes == nil {
			v.ackOutcomes = make(map[ackOutcome]int64)
		}
		v.ackOutcomes[sample.ack]++
	}
	if sample.implicitBatch {
		v.batches++
		v.batchSQL += int64(sample.sqlCount)
	}
	v.sqlCount += int64(sample.sqlCount)
	v.takeoverRounds += int64(sample.takeoverRounds)
	v.planCount += int64(sample.planCount)
	if sample.source != "" {
		if v.sources == nil {
			v.sources = make(map[string]int64)
		}
		v.sources[sample.source]++
	}
	for i, duration := range sample.stages {
		stage := &v.stages[i]
		if duration < 0 {
			stage.unavailable++
			continue
		}
		if duration == 0 {
			continue
		}
		stage.count++
		stage.total += duration
		stage.maximum = max(stage.maximum, duration)
	}
	// Only p95 is sampled. All other statistics cover the entire window.
	if len(v.samples) < transactionSampleLimit {
		v.samples = append(v.samples, sample.elapsed)
	} else if i := rand.Int64N(v.count); i < transactionSampleLimit {
		v.samples[i] = sample.elapsed
	}
}

// Called only after the window has been detached from the active map.
func (v *transactionSummary) fields() string {
	slices.Sort(v.samples)
	p95 := v.samples[(95*len(v.samples)-1)/100]
	var fields strings.Builder
	fmt.Fprintf(&fields, "avg_ms=%.3f p95_ms=%.3f max_ms=%.3f success=%d failed=%d timeouts=%d sql_count=%d plan_count=%d",
		milliseconds(v.total)/float64(v.count), milliseconds(p95), milliseconds(v.maximum),
		v.count-v.failed, v.failed, v.timeouts, v.sqlCount, v.planCount)
	if v.ackOutcomes != nil {
		for _, outcome := range [...]ackOutcome{ackSuccess, ackStale, ackNoRow, ackUpdateMissed, ackExpectedRejection, ackUnexpectedError} {
			fmt.Fprintf(&fields, " ack_%s=%d", outcome, v.ackOutcomes[outcome])
		}
	}
	for _, source := range slices.Sorted(maps.Keys(v.sources)) {
		fmt.Fprintf(&fields, " connection_source_%s=%d", source, v.sources[source])
	}
	if v.batches > 0 {
		if v.batches == v.count {
			fields.WriteString(" transaction_mode=implicit_batch")
		}
		fmt.Fprintf(&fields, " implicit_batch_count=%d batch_sql_count=%d", v.batches, v.batchSQL)
	}
	if v.takeoverRounds > 0 {
		fmt.Fprintf(&fields, " business_round_trips=%d", v.takeoverRounds)
	}
	for i, stage := range v.stages {
		name := transactionStages[i]
		if stage.unavailable > 0 {
			fmt.Fprintf(&fields, " %s_unavailable=%d", name, stage.unavailable)
		}
		if name == "heartbeat_db" && v.batches == v.count && (stage.unavailable > 0 || stage.count > 0) {
			fields.WriteString(batchHeartbeatTimingSources)
		}
		if stage.count == 0 {
			continue
		}
		if name == "heartbeat_sql" || name == "takeover_lock_sql" {
			fields.WriteString(postgresLockTimingSources)
		}
		// Do not dilute the mean with transactions that skipped this stage.
		if stage.count != v.count {
			fmt.Fprintf(&fields, " %s_count=%d", name, stage.count)
		}
		fmt.Fprintf(&fields, " %s_avg_ms=%.3f %s_max_ms=%.3f", name, milliseconds(stage.total)/float64(stage.count), name, milliseconds(stage.maximum))
	}
	return fields.String()
}

func (s *transactionStats) flush() {
	s.mu.Lock()
	window := s.operations
	s.operations = nil
	s.mu.Unlock()
	if !log.IsLevelEnabled(log.DebugLevel) {
		return
	}
	for _, operation := range slices.Sorted(maps.Keys(window)) {
		v := window[operation]
		log.Debugf("cluster transaction summary | operation=%s count=%d %s", operation, v.count, v.fields())
	}
}

// Emit the first warning immediately. A single timer per active key reports
// repeats even if the incident ends without another transaction.
func (s *transactionStats) allowWarning(operation, reason string, sample transactionSample) bool {
	if s == nil {
		return true
	}
	key := transactionWarningKey{operation, reason}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warnings == nil {
		s.warnings = make(map[transactionWarningKey]*transactionSummary)
	}
	if repeats := s.warnings[key]; repeats != nil {
		repeats.add(sample)
		return false
	}
	repeats := &transactionSummary{}
	s.warnings[key] = repeats
	time.AfterFunc(transactionWarningWindow, func() {
		s.mu.Lock()
		delete(s.warnings, key)
		s.mu.Unlock()
		if repeats.count > 0 {
			if reason == "running" {
				log.Warnf("cluster transaction repeated | operation=%s reason=running suppressed=%d max_ms=%.3f interval_ms=%d", operation, repeats.count, milliseconds(repeats.maximum), transactionWarningWindow.Milliseconds())
				return
			}
			log.Warnf("cluster transaction repeated | operation=%s reason=%s suppressed=%d interval_ms=%d %s", operation, reason, repeats.count, transactionWarningWindow.Milliseconds(), repeats.fields())
		}
	})
	return true
}

func transactionWarningReason(err error, timedOut, slow, gateHeld bool) string {
	if timedOut {
		if errors.Is(err, errMasterGateWorkTimeout) {
			return "gate_work_timeout"
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch {
			case pgErr.Code == postgresLockNotAvailable:
				return "lock_timeout"
			case gateHeld && pgErr.Code == postgresIdleTransactionTimeout:
				return "gate_idle_timeout"
			case gateHeld && pgErr.Code == postgresQueryCanceled:
				return "gate_query_canceled"
			}
		}
		return "timeout"
	}
	if err != nil && !expectedTransactionFailure(err) {
		var networkErr net.Error
		if errors.As(err, &networkErr) {
			return "connection"
		}
		return "failure"
	}
	if slow {
		return "slow"
	}
	return ""
}

// ACK outcomes partition the existing success/failed counts. A timeout is
// still counted in timeouts, and a missing row is not proof of a safe fence.
type ackOutcome string

const (
	ackSuccess           ackOutcome = "success"
	ackStale             ackOutcome = "stale"
	ackNoRow             ackOutcome = "no_row"
	ackUpdateMissed      ackOutcome = "update_missed"
	ackExpectedRejection ackOutcome = "expected_rejection"
	ackUnexpectedError   ackOutcome = "unexpected_error"
)

func classifyAckOutcome(err error, timedOut bool, mismatch ackOutcome) ackOutcome {
	switch {
	case err == nil:
		return ackSuccess
	case timedOut:
		return ackUnexpectedError
	case errors.Is(err, ErrQuiescenceRevisionMismatch):
		if mismatch != "" {
			return mismatch
		}
		return ackStale
	case expectedTransactionFailure(err):
		return ackExpectedRejection
	default:
		return ackUnexpectedError
	}
}

func expectedTransactionFailure(err error) bool {
	for _, expected := range []error{
		context.Canceled, ErrMembershipNotActive, ErrMembershipTakeoverUnavailable,
		ErrDuplicateCPACertificate, ErrConcurrencyProtocolRequired, ErrLifecycleConfigRevisionMismatch,
		ErrQuiescenceRevisionMismatch, ErrFingerprintNotQuiescent, ErrInFlightLifetimeMismatch,
		ErrConcurrencyNodeUnavailable, ErrHomeIncarnationInactive, ErrHomeIncarnationFenced,
	} {
		if errors.Is(err, expected) {
			return true
		}
	}
	return false
}
