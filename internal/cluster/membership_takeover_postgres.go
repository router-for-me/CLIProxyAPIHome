package cluster

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

// The caller has locked and checked both lifetimes and cleared the old
// participation and snapshots. Sample the database clock only after those
// writes. A backwards clock must advance identity, never liveness.
const takeoverMembershipSQL = `WITH stamp AS (SELECT clock_timestamp() AS ts)
UPDATE cpa_node_membership AS m SET
	node_id = ?, home_ip = ?, home_port = ?, home_started_at = ?, protocol_version = ?,
	state = ?, cancel_revision = 0, cancel_started_at = NULL, expected_quiescence_count = 0,
	connected_at = GREATEST(stamp.ts, m.connected_at + interval '1 microsecond'),
	lifecycle_config_revision = ?, cpa_heartbeat_timeout = ?, cpa_cancel_bound = ?, reclaim_grace = ?,
	last_seen_at = stamp.ts, updated_at = stamp.ts
FROM stamp WHERE m.certificate_fingerprint = ? AND m.connected_at = ?
RETURNING m.connected_at, m.last_seen_at, m.updated_at`

func updateTakenOverMembership(tx *gorm.DB, previous time.Time, member *CPANodeMembershipRecord) error {
	var times struct {
		ConnectedAt, LastSeenAt, UpdatedAt time.Time
	}
	updated := tx.Raw(takeoverMembershipSQL, member.NodeID, member.HomeIP, member.HomePort,
		member.HomeStartedAt, member.ProtocolVersion, member.State, member.LifecycleConfigRevision,
		int64(member.CPAHeartbeatTimeout), int64(member.CPACancelBound), int64(member.ReclaimGrace),
		member.CertificateFingerprint, previous).Find(&times)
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
