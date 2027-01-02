package cluster

import (
	"context"
	"database/sql"
	"errors"
	"hash/maphash"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

var participationSeed = maphash.MakeSeed()

type participationHints [256]atomic.Uint64

// This bounded hint chooses a query plan only. A hit still checks the owner,
// lifetime and locks in PostgreSQL. A miss keeps the small read-only lookup
// cheap for new and foreign connections. Collisions cannot grant access.
func (r *Repository) participationHint(fingerprint string, home HomeIncarnationID) (*atomic.Uint64, uint64) {
	// Short-lived transaction repositories and SQLite never need this table.
	hints := r.participationHints.Load()
	if hints == nil {
		r.participationHints.CompareAndSwap(nil, new(participationHints))
		hints = r.participationHints.Load()
	}
	home.IP = strings.TrimSpace(home.IP)
	home.StartedAt = home.StartedAt.UTC()
	key := maphash.Comparable(participationSeed, struct {
		fingerprint string
		home        HomeIncarnationID
	}{fingerprint, home})
	return &hints[uint8(key)], key | 1
}

func (r *Repository) noteParticipation(fingerprint string, home HomeIncarnationID) {
	slot, key := r.participationHint(fingerprint, home)
	slot.Store(key)
}

// Classification observes the owner before waiting for any locks. A foreign or
// missing membership stays uncontrolled. If takeover wins the lock, the locked
// row must still match this snapshot; never bind a socket to its replacement.
const classifyParticipationSQL = `WITH candidate AS (
 SELECT connected_at, cpa_heartbeat_timeout FROM cpa_node_membership
 WHERE certificate_fingerprint = $1 AND state = $6 AND btrim(home_ip, $2) = $3
   AND home_port = $4 AND home_started_at = $5
)` + participationSQL

// Direct registration pins the caller's lifetime. Other Homes can participate
// in quiescence without owning the subscription.
const recordParticipationSQL = `WITH candidate AS (
 SELECT $2::timestamptz AS connected_at, 0::bigint AS cpa_heartbeat_timeout
)` + participationSQL

// Lock the member before the exact Home, then sample the registration time.
// A conflict on the participation key is an idempotent success.
const participationSQL = `, locked_member AS (
 SELECT state, connected_at FROM cpa_node_membership
 WHERE certificate_fingerprint = $1 AND EXISTS (SELECT FROM candidate) FOR KEY SHARE
), member_check AS (
 SELECT c.*, coalesce(m.state = $6 AND m.connected_at = c.connected_at, false) AS valid,
  clock_timestamp() AS member_at
 FROM candidate c LEFT JOIN locked_member m ON true
), locked_home AS (
 SELECT state FROM home_process_incarnation
 WHERE home_ip = $3 AND home_port = $4 AND started_at = $5
   AND (SELECT valid FROM member_check) FOR KEY SHARE
), checked AS (
 SELECT m.*, h.state, clock_timestamp() AS home_at
 FROM member_check m LEFT JOIN locked_home h ON true
), registered AS (
 INSERT INTO cpa_node_participation
   (certificate_fingerprint, membership_connected_at, home_ip, home_port, home_started_at, created_at)
 SELECT $1, connected_at, $3, $4, $5, home_at FROM checked WHERE valid AND state = $7
 ON CONFLICT DO NOTHING RETURNING true
)
SELECT c.valid, c.state,
 (extract(epoch FROM c.member_at - statement_timestamp()) * 1000000)::bigint,
 (extract(epoch FROM c.home_at - c.member_at) * 1000000)::bigint,
 (extract(epoch FROM clock_timestamp() - c.home_at) * 1000000)::bigint,
 (extract(epoch FROM c.connected_at) * 1000000)::bigint, c.cpa_heartbeat_timeout
FROM checked c LEFT JOIN registered ON true`

func registerParticipationPostgres(ctx context.Context, db *gorm.DB, pool *sql.DB, lifetime *ConnectionLifetime) error {
	// Never round a different membership or Home incarnation into an exact match.
	if lifetime.ConnectedAt.Nanosecond()%1000 != 0 {
		return ErrMembershipNotActive
	}
	if lifetime.Home.StartedAt.Nanosecond()%1000 != 0 {
		return ErrHomeIncarnationNotFound
	}
	classify := lifetime.ConnectedAt.IsZero()
	query, input := classifyParticipationSQL, postgresTrimSpaces
	if !classify {
		query, input = recordParticipationSQL, lifetime.ConnectedAt.UTC().Format(time.RFC3339Nano)
	}
	args := [][]byte{
		[]byte(strings.TrimSpace(lifetime.Fingerprint)), []byte(input),
		[]byte(strings.TrimSpace(lifetime.Home.IP)), []byte(strconv.Itoa(lifetime.Home.Port)), []byte(lifetime.Home.StartedAt.UTC().Format(time.RFC3339Nano)),
		[]byte(MembershipStateActive), []byte(HomeIncarnationActive),
	}
	trace := gateTransactionTrace{operation: "membership_participation"}
	trace.membershipLock.wait, trace.homeLock.wait = stageUnavailable, stageUnavailable
	return trace.runLifecycleBatch(ctx, db, pool, lifecycleTimeoutSQL, query, args, func(rows [][][]byte) error {
		if classify && len(rows) == 0 {
			trace.operation = "membership_classify"
			return nil
		}
		if len(rows) != 1 || len(rows[0]) != 7 {
			return errors.New("membership participation returned no unique verdict")
		}
		row := rows[0]
		trace.observeParticipationLocks(row)
		switch {
		case string(row[0]) != "t":
			return ErrMembershipNotActive
		case row[1] == nil:
			return ErrHomeIncarnationNotFound
		case string(row[1]) == HomeIncarnationFenced:
			return ErrHomeIncarnationFenced
		case string(row[1]) != HomeIncarnationActive:
			return ErrHomeIncarnationInactive
		}
		if classify {
			connected, errTime := strconv.ParseInt(string(row[5]), 10, 64)
			timeout, errTimeout := strconv.ParseInt(string(row[6]), 10, 64)
			if errTime != nil || errTimeout != nil {
				return errors.New("invalid membership participation metadata")
			}
			lifetime.ConnectedAt = time.UnixMicro(connected).UTC()
			lifetime.HeartbeatTimeout = time.Duration(timeout)
			lifetime.Controlled = true
		}
		return nil
	})
}

func (t *gateTransactionTrace) observeParticipationLocks(row [][]byte) {
	memberWait, errMember := strconv.ParseInt(string(row[2]), 10, 64)
	homeWait, errHome := strconv.ParseInt(string(row[3]), 10, 64)
	held, errHeld := strconv.ParseInt(string(row[4]), 10, 64)
	if errMember == nil && errHome == nil && errHeld == nil && memberWait >= 0 && homeWait >= 0 && held >= 0 {
		t.membershipLock.wait = time.Duration(memberWait) * time.Microsecond
		t.membershipLock.serverHeld = time.Duration(homeWait+held) * time.Microsecond
		if row[1] != nil {
			t.homeLock.wait = time.Duration(homeWait) * time.Microsecond
			t.homeLock.serverHeld = time.Duration(held) * time.Microsecond
		}
	}
}
