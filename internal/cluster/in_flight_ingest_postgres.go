package cluster

import (
	"fmt"

	"github.com/MoeForge/moego/json"
	"gorm.io/gorm"
)

// The strict decoder has already checked the single part's index, byte limits
// and fields. Keep empty arrays consistent with completeInFlightPayload. A nil
// result leaves rejection, replay and watermark handling to the regular path.
func prepareSingleInFlightPayload(frame InFlightSnapshotFrame, limits InFlightLimits) []byte {
	payload := InFlightSnapshotPayload{
		Aggregates:       frame.Aggregates,
		Details:          frame.Details,
		DetailsTruncated: frame.DetailsTruncated,
	}
	if payload.Aggregates == nil {
		payload.Aggregates = []InFlightAggregate{}
	}
	if payload.Details == nil {
		payload.Details = []InFlightRequestDetail{}
	}
	if errValidate := validateCompleteInFlightPayload(payload, limits); errValidate != nil {
		return nil
	}
	encoded, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return nil
	}
	return encoded
}

// The membership and attempt are already locked. Sample database time once,
// retain the original bytes for exact replay, and chain writes via RETURNING.
// A missing result at any step must roll back the preceding parts deletion.
func publishSingleInFlightPostgres(tx *gorm.DB, identity InFlightIngestIdentity, frame InFlightSnapshotFrame, raw, payload []byte) error {
	const statement = `WITH stamp AS (SELECT clock_timestamp() AS ts),
	inserted_part AS (
		INSERT INTO cpa_in_flight_snapshot_parts
			(certificate_fingerprint, membership_connected_at, revision, part_index, payload, encoded_bytes, created_at, updated_at)
		SELECT ?, ?, ?, 0, ?, ?, ts, ts FROM stamp
		RETURNING certificate_fingerprint, membership_connected_at, revision, encoded_bytes, updated_at
	), published AS (
		INSERT INTO cpa_in_flight_snapshots
			(certificate_fingerprint, node_id, membership_connected_at, revision, observed_at, barrier_revision, details_truncated, payload, updated_at)
		SELECT certificate_fingerprint, ?, membership_connected_at, revision, ?, ?, ?, ?, updated_at FROM inserted_part
		ON CONFLICT (certificate_fingerprint) DO UPDATE SET
			node_id = EXCLUDED.node_id, membership_connected_at = EXCLUDED.membership_connected_at,
			revision = EXCLUDED.revision, observed_at = EXCLUDED.observed_at, barrier_revision = EXCLUDED.barrier_revision,
			details_truncated = EXCLUDED.details_truncated, payload = EXCLUDED.payload, updated_at = EXCLUDED.updated_at
		RETURNING certificate_fingerprint, membership_connected_at, revision, observed_at, barrier_revision, details_truncated, updated_at
	)
	UPDATE cpa_in_flight_snapshot_attempts AS a SET
		highest_seen_revision = p.revision, state = 'complete', observed_at = p.observed_at,
		barrier_revision = p.barrier_revision, part_count = 1, received_part_count = 1,
		encoded_bytes = (SELECT encoded_bytes FROM inserted_part), aggregate_group_count = 0,
		details_truncated = p.details_truncated, updated_at = p.updated_at
	FROM published AS p
	WHERE a.certificate_fingerprint = p.certificate_fingerprint
		AND a.membership_connected_at = p.membership_connected_at AND a.highest_seen_revision < p.revision`
	write := tx.Exec(statement, identity.CertificateFingerprint, identity.MembershipConnectedAt, frame.Revision, raw, len(raw),
		identity.NodeID, frame.ObservedAt.UTC(), frame.BarrierRevision, frame.DetailsTruncated, string(payload))
	if write.Error != nil {
		return write.Error
	}
	if write.RowsAffected != 1 {
		return fmt.Errorf("single-part in-flight publication updated %d attempts, expected one", write.RowsAffected)
	}
	return nil
}
