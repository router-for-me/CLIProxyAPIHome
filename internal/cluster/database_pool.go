package cluster

import (
	"context"
	"database/sql"
	"time"

	log "github.com/sirupsen/logrus"
)

// The pool sample and transaction summaries share a minute tick. Neither
// acquires a connection nor queries the database.
func observeDatabasePool(ctx context.Context, db *sql.DB, backend string, ticks <-chan time.Time, stats *transactionStats) {
	if ctx.Err() != nil {
		return
	}
	previousAt := time.Now()
	previous := db.Stats()
	logDatabasePoolSample(backend, previous, previous, 0, true)
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok || ctx.Err() != nil {
				return
			}
		}
		now := time.Now()
		current := db.Stats()
		logDatabasePoolSample(backend, previous, current, now.Sub(previousAt), false)
		previous, previousAt = current, now
		if stats != nil {
			stats.flush()
		}
	}
}

func logDatabasePoolSample(backend string, previous, current sql.DBStats, interval time.Duration, initial bool) {
	wait := current.WaitDuration - previous.WaitDuration
	// Require two consecutive full samples, or significant cumulative waiting.
	saturated := !initial && current.MaxOpenConnections > 0 && current.InUse >= current.MaxOpenConnections &&
		previous.MaxOpenConnections > 0 && previous.InUse >= previous.MaxOpenConnections
	warn := saturated || wait >= time.Second
	if !initial && !warn && !log.IsLevelEnabled(log.DebugLevel) {
		return
	}
	const message = "cluster database pool | backend=%s initial=%t interval_ms=%.3f max_open=%d open=%d in_use=%d idle=%d wait_count=%d wait_count_delta=%d wait_ms=%.3f wait_ms_delta=%.3f max_idle_closed=%d max_idle_closed_delta=%d max_idle_time_closed=%d max_idle_time_closed_delta=%d max_lifetime_closed=%d max_lifetime_closed_delta=%d saturated=%t"
	args := []any{backend, initial, milliseconds(interval), current.MaxOpenConnections, current.OpenConnections, current.InUse, current.Idle,
		current.WaitCount, current.WaitCount - previous.WaitCount, milliseconds(current.WaitDuration), milliseconds(wait),
		current.MaxIdleClosed, current.MaxIdleClosed - previous.MaxIdleClosed, current.MaxIdleTimeClosed, current.MaxIdleTimeClosed - previous.MaxIdleTimeClosed,
		current.MaxLifetimeClosed, current.MaxLifetimeClosed - previous.MaxLifetimeClosed, saturated}
	switch {
	case initial:
		log.Infof(message, args...)
	case warn:
		log.Warnf(message, args...)
	default:
		log.Debugf(message, args...)
	}
}
