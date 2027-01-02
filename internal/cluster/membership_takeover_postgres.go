package cluster

import (
	"database/sql"
	"errors"
	"time"

	"gorm.io/gorm"
)

// The private marker selects one extended-protocol exchange per statement.
// GORM owns the transaction and can still reject the RETURNING row.
func takeoverQuery(tx *gorm.DB, query string, args ...any) *gorm.DB {
	if trace, ok := tx.Logger.(*gateTransactionTrace); ok {
		trace.takeoverRounds++
	}
	// These fixed PostgreSQL statements already use positional $n parameters.
	// Let GORM create the raw statement, then copy the SQL and bindings once.
	raw := tx.Raw("")
	raw.Statement.SQL.WriteString(query)
	raw.Statement.Vars = make([]any, len(args)+1)
	raw.Statement.Vars[0] = takeoverQueryMarker{}
	copy(raw.Statement.Vars[1:], args)
	return raw
}

// Takeovers only read the gate and lifecycle config. FOR SHARE lets them
// overlap while blocking even non-key updates to either row until commit.
// Keep FOR UPDATE on the membership to serialize changes to one fingerprint.
const (
	takeoverGateSelect    = "SELECT id, active_policy_count FROM concurrency_activation_gate WHERE id = 1"
	takeoverGateSQL       = takeoverGateSelect + lifecycleReaderLock
	serialTakeoverGateSQL = takeoverGateSelect + " FOR UPDATE"
)

func lockTakeoverGatePostgres(tx *gorm.DB) (*ConcurrencyActivationGateRecord, error) {
	start := time.Now()
	var gate ConcurrencyActivationGateRecord
	query := takeoverGateSQL
	if !lifecycleQueueEnabled(tx) {
		query = serialTakeoverGateSQL
	}
	lock := func() error {
		return takeoverQuery(tx, query).Take(&gate).Error
	}
	errLock := lock()
	if errors.Is(errLock, gorm.ErrRecordNotFound) {
		// The next statement needs a fresh snapshot if a concurrent creator won.
		if trace, ok := tx.Logger.(*gateTransactionTrace); ok {
			trace.takeoverRounds++
		}
		errLock = tx.Exec("INSERT INTO concurrency_activation_gate (id, active_policy_count) VALUES (1, 0) ON CONFLICT DO NOTHING").Error
		if errLock == nil {
			errLock = lock()
		}
	}
	if trace, ok := tx.Logger.(*gateTransactionTrace); ok {
		trace.gateWait = time.Since(start)
		if errLock == nil {
			trace.lockedAt = time.Now()
		}
	}
	return &gate, errLock
}

// Each locking SELECT depends on the preceding locked row. A failed check
// skips the next lock. Return the inputs to Go for the usual validation and
// error precedence, including protocol 0 and canceling memberships.
const lockTakeoverRowsSQL = takeoverConfigSelect + lifecycleReaderLock + takeoverRowsSQLSuffix
const serialTakeoverRowsSQL = takeoverConfigSelect + " FOR UPDATE" + takeoverRowsSQLSuffix
const takeoverConfigSelect = `WITH locked_config AS (
	SELECT revision, payload FROM lifecycle_config WHERE id = 1`
const takeoverRowsSQLSuffix = `
), config_check AS (
	SELECT *, CASE WHEN $1::int = 1 THEN revision = $2 ELSE $3::boolean END AS allowed,
		clock_timestamp() AS config_at
	FROM locked_config
), locked_member AS (
	SELECT node_id, state, connected_at, lifecycle_config_revision FROM cpa_node_membership
	WHERE certificate_fingerprint = $4 AND (SELECT allowed FROM config_check) FOR UPDATE
), member_check AS (
	SELECT c.*, m.*, m.state IS NOT NULL AS found,
		coalesce(m.state <> $5 AND m.node_id = $6 AND m.lifecycle_config_revision = $2, false) AS valid,
		clock_timestamp() AS member_at
	FROM config_check c LEFT JOIN locked_member m ON true
), locked_home AS (
	SELECT state FROM home_process_incarnation
	WHERE home_ip = $7 AND home_port = $8 AND started_at = $9 AND $10::boolean
		AND (SELECT valid FROM member_check) FOR KEY SHARE
)
SELECT m.*, h.state AS home_state, statement_timestamp() AS started_at, clock_timestamp() AS home_at
FROM member_check m LEFT JOIN locked_home h ON true`

type postgresTakeoverLocks struct {
	Revision                              int64
	Payload                               JSONB
	Member                                CPANodeMembershipRecord `gorm:"embedded"`
	HomeState                             sql.NullString
	Allowed, Found, Valid                 bool
	StartedAt, ConfigAt, MemberAt, HomeAt time.Time
}

func lockTakeoverRowsPostgres(tx *gorm.DB, request SubscribeMembershipRequest, activePolicyCount int64) (postgresTakeoverLocks, error) {
	var locked postgresTakeoverLocks
	home := request.Home
	start := time.Now()
	statement := lockTakeoverRowsSQL
	if !lifecycleQueueEnabled(tx) {
		statement = serialTakeoverRowsSQL
	}
	query := takeoverQuery(tx.Model(&CPANodeMembershipRecord{}), statement,
		request.ProtocolVersion, request.LifecycleConfigRevision, activePolicyCount == 0, request.Fingerprint,
		MembershipStateClosed, request.NodeID, home.IP, home.Port, home.StartedAt, home.StartedAt.Nanosecond()%1000 == 0)
	errLock := query.Take(&locked).Error
	if trace, ok := tx.Logger.(*gateTransactionTrace); ok {
		trace.observeTakeoverLocks(start, time.Now(), locked, errLock == nil)
	}
	return locked, errLock
}

func (l *postgresTakeoverLocks) homeError() error {
	switch {
	case !l.HomeState.Valid:
		return ErrHomeIncarnationNotFound
	case l.HomeState.String == HomeIncarnationFenced:
		return ErrHomeIncarnationFenced
	case l.HomeState.String != HomeIncarnationActive:
		return ErrHomeIncarnationInactive
	}
	return nil
}

// Use only server deltas to attribute waits. Extend held intervals on the
// client from receipt of the lock result through commit or rollback.
func (t *gateTransactionTrace) observeTakeoverLocks(start, received time.Time, l postgresTakeoverLocks, measured bool) {
	t.takeoverLockSQL = received.Sub(start)
	if !measured || l.ConfigAt.Before(l.StartedAt) || l.MemberAt.Before(l.ConfigAt) || l.HomeAt.Before(l.MemberAt) {
		t.takeoverConfigDB, t.membershipLock.wait, t.homeLock.wait = stageUnavailable, stageUnavailable, stageUnavailable
		return
	}
	t.takeoverConfigDB = l.ConfigAt.Sub(l.StartedAt)
	if l.Allowed {
		t.membershipLock.wait = l.MemberAt.Sub(l.ConfigAt)
		if l.Found {
			t.membershipLock.acquiredAt = received.Add(l.MemberAt.Sub(l.HomeAt))
		}
	}
	if l.Valid {
		t.homeLock.wait = l.HomeAt.Sub(l.MemberAt)
		if l.HomeState.Valid {
			t.homeLock.acquiredAt = received
		}
	}
}

// The five sets are independent. Materialize the aggregate so PostgreSQL
// cannot prune the count and sample the clock before consuming each DELETE.
const takeoverCleanupSQL = `WITH participants AS (
	DELETE FROM cpa_node_participation
	WHERE certificate_fingerprint = $1 AND membership_connected_at = $2 RETURNING 1
), acknowledgements AS (
	DELETE FROM cpa_node_quiescence
	WHERE certificate_fingerprint = $1 AND membership_connected_at = $2 RETURNING 1
), parts AS (
	DELETE FROM cpa_in_flight_snapshot_parts
	WHERE certificate_fingerprint = $1 AND membership_connected_at = $2 RETURNING 1
), attempts AS (
	DELETE FROM cpa_in_flight_snapshot_attempts
	WHERE certificate_fingerprint = $1 AND membership_connected_at = $2 RETURNING 1
), snapshots AS (
	DELETE FROM cpa_in_flight_snapshots
	WHERE certificate_fingerprint = $1 AND membership_connected_at = $2 RETURNING 1
), cleared AS MATERIALIZED (
	SELECT count(*) AS removed FROM (
		TABLE participants UNION ALL TABLE acknowledgements UNION ALL TABLE parts
		UNION ALL TABLE attempts UNION ALL TABLE snapshots
	) AS deleted
)`

// A backwards clock must advance identity, never liveness.
const takeoverMembershipSQL = takeoverCleanupSQL + `, stamp AS (SELECT clock_timestamp() AS ts FROM cleared)
UPDATE cpa_node_membership AS m SET
	node_id = $3, home_ip = $4, home_port = $5, home_started_at = $6, protocol_version = $7,
	state = $8, cancel_revision = 0, cancel_started_at = NULL, expected_quiescence_count = 0,
	connected_at = GREATEST(stamp.ts, m.connected_at + interval '1 microsecond'),
	lifecycle_config_revision = $9, cpa_heartbeat_timeout = $10, cpa_cancel_bound = $11, reclaim_grace = $12,
	last_seen_at = stamp.ts, updated_at = stamp.ts
FROM stamp WHERE m.certificate_fingerprint = $1 AND m.connected_at = $2
RETURNING m.connected_at, m.last_seen_at, m.updated_at, statement_timestamp() AS started_at`

func updateTakenOverMembership(tx *gorm.DB, previous time.Time, member *CPANodeMembershipRecord) error {
	var times struct {
		ConnectedAt, LastSeenAt, UpdatedAt, StartedAt time.Time
	}
	start := time.Now()
	updated := takeoverQuery(tx, takeoverMembershipSQL, member.CertificateFingerprint, previous,
		member.NodeID, member.HomeIP, member.HomePort, member.HomeStartedAt, member.ProtocolVersion,
		member.State, member.LifecycleConfigRevision, int64(member.CPAHeartbeatTimeout),
		int64(member.CPACancelBound), int64(member.ReclaimGrace)).Find(&times)
	if trace, ok := tx.Logger.(*gateTransactionTrace); ok {
		trace.takeoverWriteSQL = time.Since(start)
		trace.takeoverCleanupDB = stageUnavailable
		if updated.Error == nil && updated.RowsAffected == 1 && !times.LastSeenAt.Before(times.StartedAt) {
			trace.takeoverCleanupDB = times.LastSeenAt.Sub(times.StartedAt)
		}
	}
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 || !times.ConnectedAt.After(previous) {
		return errors.New("membership takeover did not advance the locked lifetime")
	}
	member.ConnectedAt = times.ConnectedAt.UTC()
	member.LastSeenAt = times.LastSeenAt.UTC()
	member.UpdatedAt = times.UpdatedAt.UTC()
	return nil
}
