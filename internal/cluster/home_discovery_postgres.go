package cluster

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"
)

// Match liveHomeQuery: count live master flags even for a retired or fenced
// process. Filtering those rows in WHERE could hide a conflicting master.
const discoverHomesSQL = `WITH stamp AS (SELECT clock_timestamp() AS sampled_at)
SELECT n.ip, n.port, n.started_at, n.last_seen_at, n.is_master, n.client_count,
	(SELECT p.last_seen_at FROM home_process_incarnation AS p
	WHERE p.home_ip = n.ip AND p.home_port = n.port AND p.started_at = n.started_at
		AND p.state = $1::text AND p.last_seen_at > stamp.sampled_at - $2::bigint * interval '1 microsecond'
	) AS process_seen_at, g.term, g.master_key, g.lease_until, stamp.sampled_at
FROM cluster AS n CROSS JOIN stamp
LEFT JOIN cluster_master_gate AS g ON g.id = 1
WHERE n.last_seen_at > stamp.sampled_at - $2::bigint * interval '1 microsecond'`

func discoverHomesPostgres(ctx context.Context, db *gorm.DB, timeout time.Duration) ([]ClusterNodeRecord, *ClusterNodeRecord, error) {
	started := time.Now()
	var rows []masterLeaseSnapshot
	if errRead := db.WithContext(contextOrBackground(ctx)).Raw(discoverHomesSQL,
		pgx.QueryExecModeExec, HomeIncarnationActive, timeout.Microseconds()).Find(&rows).Error; errRead != nil {
		return nil, nil, errRead
	}
	nodes := make([]ClusterNodeRecord, 0, len(rows))
	var candidate *masterLeaseSnapshot
	flags := 0
	for i := range rows {
		row := &rows[i]
		if row.IsMaster {
			flags++
			candidate = row
		}
		if row.Port > 0 && row.ProcessSeenAt != nil {
			nodes = append(nodes, row.ClusterNodeRecord)
		}
	}
	if flags == 1 {
		// Apply the same conservative lease recheck as currentMasterSnapshot.
		now := candidate.SampledAt.Add(time.Since(started) + databaseTimestampStep(db))
		if candidate.currentAt(now, timeout) {
			return nodes, &candidate.ClusterNodeRecord, nil
		}
	}
	return nodes, nil, nil
}
