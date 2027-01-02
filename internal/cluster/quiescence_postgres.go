package cluster

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Each locking read depends on the preceding one. Keep the same order as
// cancellation: membership, exact acknowledgement, then Home incarnation.
// Use the locked Home's state, not a second read from the statement snapshot.
const acknowledgeQuiescenceSQL = `WITH member AS (
	SELECT 1 FROM cpa_node_membership
	WHERE certificate_fingerprint = $1 AND connected_at = $2 AND cancel_revision = $3 AND state = $7
	FOR UPDATE
), locked AS (
	SELECT clock_timestamp() AS acquired FROM member
), acknowledgement AS (
	SELECT 1 FROM cpa_node_quiescence
	WHERE certificate_fingerprint = $1 AND membership_connected_at = $2 AND cancel_revision = $3
		AND home_ip = $4 AND home_port = $5 AND home_started_at = $6 AND EXISTS (SELECT FROM locked)
	FOR UPDATE
), owner AS (
	SELECT state FROM home_process_incarnation
	WHERE home_ip = $4 AND home_port = $5 AND started_at = $6 AND EXISTS (SELECT FROM acknowledgement)
	FOR KEY SHARE
), changed AS (
	UPDATE cpa_node_quiescence SET status = $9, updated_at = clock_timestamp()
	WHERE certificate_fingerprint = $1 AND membership_connected_at = $2 AND cancel_revision = $3
		AND home_ip = $4 AND home_port = $5 AND home_started_at = $6 AND (SELECT state FROM owner) = $8
	RETURNING true AS updated
)
SELECT EXISTS (SELECT FROM acknowledgement), (SELECT state FROM owner), EXISTS (SELECT FROM changed),
	(extract(epoch FROM acquired - statement_timestamp()) * 1000000)::bigint,
	(extract(epoch FROM clock_timestamp() - acquired) * 1000000)::bigint,
	EXISTS (SELECT FROM locked)
FROM (VALUES (1)) AS anchor(n) LEFT JOIN locked ON true`

func acknowledgeQuiescencePostgres(ctx context.Context, db *gorm.DB, pool *sql.DB, fingerprint string, connectedAt time.Time, revision int64, home HomeIncarnationID) error {
	// PostgreSQL rounds timestamp parameters to microseconds. Never turn a
	// different lifetime into a match by rounding it to an existing one.
	if connectedAt.Nanosecond()%1000 != 0 || home.StartedAt.Nanosecond()%1000 != 0 {
		return ErrQuiescenceRevisionMismatch
	}
	args := [][]byte{
		[]byte(fingerprint), []byte(connectedAt.UTC().Format(time.RFC3339Nano)), []byte(strconv.FormatInt(revision, 10)),
		[]byte(strings.TrimSpace(home.IP)), []byte(strconv.Itoa(home.Port)), []byte(home.StartedAt.UTC().Format(time.RFC3339Nano)),
		[]byte(MembershipStateCanceling), []byte(HomeIncarnationActive), []byte(QuiescenceStatusAcknowledged),
	}
	trace := gateTransactionTrace{operation: "quiescence_ack"}
	trace.membershipLock.wait, trace.homeLock.wait = stageUnavailable, stageUnavailable
	return trace.runLifecycleBatch(ctx, db, pool, membershipTimeoutSQL, acknowledgeQuiescenceSQL, args, func(rows [][][]byte) error {
		if len(rows) != 1 || len(rows[0]) != 6 {
			return errors.New("quiescence acknowledgement returned no unique verdict")
		}
		row := rows[0]
		wait, errWait := strconv.ParseInt(string(row[3]), 10, 64)
		held, errHeld := strconv.ParseInt(string(row[4]), 10, 64)
		if errWait == nil && errHeld == nil && wait >= 0 && held >= 0 {
			trace.membershipLock.wait = time.Duration(wait) * time.Microsecond
			trace.membershipLock.serverHeld = time.Duration(held) * time.Microsecond
		}
		switch {
		case string(row[5]) != "t":
			return ErrQuiescenceRevisionMismatch
		case string(row[0]) != "t":
			trace.ackMismatch = ackNoRow
			return ErrQuiescenceRevisionMismatch
		case row[1] == nil:
			return ErrHomeIncarnationNotFound
		case string(row[1]) == HomeIncarnationFenced:
			return ErrHomeIncarnationFenced
		case string(row[1]) != HomeIncarnationActive:
			return ErrHomeIncarnationInactive
		case string(row[2]) != "t":
			trace.ackMismatch = ackUpdateMissed
			return ErrQuiescenceRevisionMismatch
		}
		return nil
	})
}
