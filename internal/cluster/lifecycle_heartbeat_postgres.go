package cluster

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Match strings.TrimSpace when comparing stored Home addresses.
const postgresTrimSpaces = "\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"

// Lock by fingerprint first, even for a stale lifetime. The scalar dependency
// prevents locking the Home until the member has been locked and validated.
// Each volatile clock is evaluated outside its locking SELECT, after any wait.
// The outer joins also return timing and a verdict for missing or inactive rows.
const refreshCPALivenessSQL = `WITH locked_member AS (
	SELECT certificate_fingerprint, state = ? AND connected_at = ? AND btrim(home_ip, ?) = ?
		AND home_port = ? AND home_started_at = ? AND ? AS valid
	FROM cpa_node_membership WHERE certificate_fingerprint = ? FOR NO KEY UPDATE
), member_check AS (
	SELECT m.certificate_fingerprint, coalesce(m.valid, false) AS valid, clock_timestamp() AS member_at
	FROM (VALUES (1)) AS anchor(n) LEFT JOIN locked_member m ON true
), locked_home AS (
	SELECT state FROM home_process_incarnation
	WHERE (SELECT valid FROM member_check) AND home_ip = ? AND home_port = ? AND started_at = ?
	FOR KEY SHARE
), home_check AS (
	SELECT m.*, h.state AS home_state, clock_timestamp() AS home_at
	FROM member_check m LEFT JOIN locked_home h ON true
), refreshed AS (
	UPDATE cpa_node_membership AS target SET last_seen_at = c.home_at, updated_at = c.home_at
	FROM home_check c WHERE c.valid AND c.home_state = ? AND target.certificate_fingerprint = c.certificate_fingerprint
	RETURNING true AS updated
)
SELECT statement_timestamp() AS started_at, c.member_at, c.home_at, clock_timestamp() AS finished_at,
	c.certificate_fingerprint IS NOT NULL AS found, c.valid, c.home_state, coalesce(r.updated, false) AS updated
FROM home_check c LEFT JOIN refreshed r ON true`

type postgresHeartbeatResult struct {
	StartedAt, MemberAt, HomeAt, FinishedAt time.Time
	Found, Valid, Updated                   bool
	HomeState                               sql.NullString
}

func refreshCPALivenessPostgres(tx *gorm.DB, fingerprint string, lifetime ConnectionLifetime) error {
	// Match membershipOwnedByHome's strings.TrimSpace and exact time equality.
	// PostgreSQL parameters would otherwise silently discard sub-microsecond differences.
	home := lifetime.Home
	ip := strings.TrimSpace(home.IP)
	exact := lifetime.ConnectedAt.Nanosecond()%1000 == 0 && home.StartedAt.Nanosecond()%1000 == 0
	var result postgresHeartbeatResult
	start := time.Now()
	// Find keeps the transaction's parameter-filtering logger for the raw query.
	query := tx.Raw(refreshCPALivenessSQL, MembershipStateActive, lifetime.ConnectedAt, postgresTrimSpaces, ip,
		home.Port, home.StartedAt, exact, fingerprint, ip, home.Port, home.StartedAt, HomeIncarnationActive).Find(&result)
	if trace, ok := tx.Logger.(*gateTransactionTrace); ok {
		trace.observeHeartbeat(start, time.Now(), result, query.Error == nil && query.RowsAffected == 1)
	}
	if query.Error != nil {
		return query.Error
	}
	switch {
	case query.RowsAffected != 1:
		return errors.New("CPA heartbeat returned no unique verdict")
	case !result.Valid:
		return ErrMembershipNotActive
	case !result.HomeState.Valid:
		return ErrHomeIncarnationNotFound
	case result.HomeState.String == HomeIncarnationFenced:
		return ErrHomeIncarnationFenced
	case result.HomeState.String != HomeIncarnationActive:
		return ErrHomeIncarnationInactive
	case !result.Updated:
		return errors.New("CPA heartbeat did not update the locked membership")
	}
	return nil
}

// Keep database phases separate from the client round trip. Extend each held
// interval by the measured server work after its lock, not by an estimated RTT.
// Only subtract timestamps from the same clock; no clock synchronization is needed.
func (t *gateTransactionTrace) observeHeartbeat(start, received time.Time, result postgresHeartbeatResult, measured bool) {
	t.heartbeatSQL = received.Sub(start)
	if !measured || result.MemberAt.Before(result.StartedAt) || result.HomeAt.Before(result.MemberAt) || result.FinishedAt.Before(result.HomeAt) {
		// A failed statement cannot tell us which lock was being acquired.
		t.heartbeatDB = stageUnavailable
		t.membershipLock.wait = stageUnavailable
		t.homeLock.wait = stageUnavailable
		return
	}
	t.heartbeatDB = result.FinishedAt.Sub(result.StartedAt)
	t.membershipLock.wait = result.MemberAt.Sub(result.StartedAt)
	if result.Found {
		t.membershipLock.acquiredAt = received.Add(result.MemberAt.Sub(result.FinishedAt))
	}
	if result.Valid {
		t.homeLock.wait = result.HomeAt.Sub(result.MemberAt)
		if result.HomeState.Valid {
			t.homeLock.acquiredAt = received.Add(result.HomeAt.Sub(result.FinishedAt))
		}
	}
}
