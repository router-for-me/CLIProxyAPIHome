package cluster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	errMissingRebalanceGuard = errors.New("missing rebalance compatibility guard")
	errRebalanceEnableBusy   = errors.New("rebalance_enable_busy")
)

func rebalanceLockUnavailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == postgresLockNotAvailable
}

// ENABLE changes no plan or load reservation. Pin the exact active lifetime,
// then serialize only on this client's row with LATENCY and finishRebalancePlan.
func (r *Repository) enableRebalance(ctx context.Context, lifetime ConnectionLifetime) error {
	if !validControlledLifetime(lifetime) || lifetime.Fingerprint != strings.TrimSpace(lifetime.Fingerprint) {
		return ErrConcurrencyNodeUnavailable
	}
	if pool := postgresHomeWritePool(r.db); pool != nil {
		errEnable := enableRebalancePostgres(ctx, r.db, pool, lifetime)
		if !errors.Is(errEnable, errMissingRebalanceGuard) {
			return errEnable
		}
		// The statement proved it made no write. Recover the missing singleton
		// with the usual stronger lock and recheck the lifetime from scratch.
	}

	// SQLite, pinned connections and outer transactions stay on the caller's DB.
	trace := gateTransactionTrace{Interface: r.db.Logger, operation: "rebalance_enable", startedAt: time.Now()}
	verified := false
	errTransaction := trace.transaction(ctx, r.db, func(tx *gorm.DB) error {
		var member CPANodeMembershipRecord
		if errLock := lockActiveLifetimeTx(tx.Statement.Context, tx, lifetime, &member); errLock != nil {
			return errLock
		}
		if member.ProtocolVersion != 1 {
			return ErrConcurrencyProtocolRequired
		}
		verified = true
		_, now, errGuard := lockRebalanceLegacyGuard(tx)
		if errGuard != nil {
			return errGuard
		}
		client := CPARebalanceClientRecord{Fingerprint: member.CertificateFingerprint, ConnectedAt: member.ConnectedAt, UpdatedAt: now}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "fingerprint"}},
			DoUpdates: clause.AssignmentColumns([]string{"connected_at", "updated_at"}),
		}).Create(&client).Error
	})
	trace.logResult(errTransaction)
	if rebalanceLockUnavailable(errTransaction) {
		if !verified {
			return ErrConcurrencyNodeUnavailable
		}
		return errRebalanceEnableBusy
	}
	return errTransaction
}

// Each lock depends on the preceding locked row. Check the Home incarnation
// even on a command socket classified before a takeover. The only SQL fragment
// substituted here is the fixed NOWAIT option for a read-only error check.
const rebalanceEnableLifetimeSQL = `WITH member AS (
	SELECT protocol_version FROM cpa_node_membership
	WHERE certificate_fingerprint = $1 AND connected_at = $2 AND home_ip = $3
		AND home_port = $4 AND home_started_at = $5 AND state = $6
	FOR KEY SHARE%[1]s
), owner AS (
	SELECT m.protocol_version FROM member m CROSS JOIN home_process_incarnation h
	WHERE h.home_ip = $3 AND h.home_port = $4 AND h.started_at = $5 AND h.state = $7
	FOR KEY SHARE OF h%[1]s
)`

var enableRebalanceSQL = fmt.Sprintf(rebalanceEnableLifetimeSQL, "") + `, guard AS (
	SELECT 1 FROM cluster_master_gate WHERE id = 1
		AND EXISTS (SELECT FROM owner WHERE protocol_version = 1) FOR KEY SHARE
), registered AS (
	INSERT INTO cpa_rebalance_clients (fingerprint, connected_at, latency_connected_at,
		optimization_eligible_at, next_eligible_at, failure_backoff, failed_target, target_retry_at, updated_at)
	SELECT $1, $2, $8, $8, $8, 0, '', $8, clock_timestamp() FROM guard
	ON CONFLICT (fingerprint) DO UPDATE SET connected_at = excluded.connected_at, updated_at = clock_timestamp()
	RETURNING true
)
SELECT (SELECT protocol_version FROM owner), EXISTS (SELECT FROM guard), EXISTS (SELECT FROM registered)`

var verifyRebalanceOwnerSQL = fmt.Sprintf(rebalanceEnableLifetimeSQL, " NOWAIT") + `
SELECT (SELECT protocol_version FROM owner)`

func enableRebalancePostgres(ctx context.Context, db *gorm.DB, pool *sql.DB, lifetime ConnectionLifetime) error {
	// Do not let PostgreSQL's microsecond precision turn a different lifetime into a match.
	if lifetime.ConnectedAt.Nanosecond()%1000 != 0 || lifetime.Home.StartedAt.Nanosecond()%1000 != 0 {
		return ErrConcurrencyNodeUnavailable
	}
	ctx, cancel := lifecycleContextWithTimeout(ctx, db.DefaultTransactionTimeout)
	defer cancel()
	args := [][]byte{
		[]byte(lifetime.Fingerprint), []byte(lifetime.ConnectedAt.UTC().Format(time.RFC3339Nano)),
		[]byte(strings.TrimSpace(lifetime.Home.IP)), []byte(strconv.Itoa(lifetime.Home.Port)), []byte(lifetime.Home.StartedAt.UTC().Format(time.RFC3339Nano)),
		[]byte(MembershipStateActive), []byte(HomeIncarnationActive), []byte(time.Time{}.Format(time.RFC3339Nano)),
	}
	trace := gateTransactionTrace{operation: "rebalance_enable"}
	errEnable := trace.runLifecycleBatch(ctx, db, pool, lifecycleTimeoutSQL, enableRebalanceSQL, args, func(rows [][][]byte) error {
		if len(rows) != 1 || len(rows[0]) != 3 {
			return errors.New("rebalance registration returned no unique verdict")
		}
		switch {
		case rows[0][0] == nil:
			return ErrConcurrencyNodeUnavailable
		case string(rows[0][0]) != "1":
			return ErrConcurrencyProtocolRequired
		case string(rows[0][1]) == "f" && string(rows[0][2]) == "f":
			return errMissingRebalanceGuard
		case string(rows[0][1]) != "t" || string(rows[0][2]) != "t":
			return errors.New("rebalance registration was not confirmed")
		}
		return nil
	})
	if !rebalanceLockUnavailable(errEnable) {
		return errEnable
	}

	// A single statement cannot tell us which lock timed out. Only expose a
	// retryable lock refusal if the lifetime can still be pinned immediately.
	// Never replay the write, or grant readiness on an ambiguous transport error.
	check := gateTransactionTrace{operation: "rebalance_enable_check"}
	errCheck := check.runLifecycleBatch(ctx, db, pool, lifecycleTimeoutSQL, verifyRebalanceOwnerSQL, args[:7], func(rows [][][]byte) error {
		if len(rows) != 1 || len(rows[0]) != 1 || string(rows[0][0]) != "1" {
			return ErrConcurrencyNodeUnavailable
		}
		return nil
	})
	if errCheck != nil {
		return ErrConcurrencyNodeUnavailable
	}
	return errRebalanceEnableBusy
}
