package cluster

import (
	"cmp"
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"
)

// Read the five inputs at one snapshot. Keep the API key order and the
// soft-delete predicate that GORM normally supplies for APIKeyRecord.
const runtimeConfigSnapshotSQL = `SELECT 'config' AS source, key AS name, value AS payload, 0::bigint AS sequence FROM config
UNION ALL SELECT 'key', api_key, NULL, id FROM api_key
	WHERE auth_id IS NULL AND NOT private_pool AND deleted_at IS NULL
UNION ALL SELECT 'lifecycle', '', payload, revision FROM lifecycle_config WHERE id = 1
UNION ALL SELECT 'barrier', '', NULL, revision FROM credential_concurrency_observation_barrier WHERE id = 1
UNION ALL SELECT 'plugins', '', NULL, COALESCE(MAX(id), 0) FROM cluster_events WHERE scope = $1::text`

func runtimeConfigRootPostgres(ctx context.Context, db *gorm.DB) (map[string]any, int64, error) {
	var rows []struct {
		Source   string
		Name     string
		Payload  JSONB
		Sequence int64
	}
	// Native placeholders let pgx consume the execution mode without binding
	// it as a SQL argument. Avoid a separate Prepare on a cold connection.
	if errRead := db.WithContext(contextOrBackground(ctx)).Raw(runtimeConfigSnapshotSQL,
		pgx.QueryExecModeExec, pluginStoreAuthEventScope).Find(&rows).Error; errRead != nil {
		return nil, 0, errRead
	}
	var records []ConfigRecord
	var keyRows []int
	var lifecycle LifecycleConfigRecord
	var barrier, authRevision int64
	for i, row := range rows {
		switch row.Source {
		case "config":
			records = append(records, ConfigRecord{Key: row.Name, Value: row.Payload})
		case "key":
			keyRows = append(keyRows, i)
		case "lifecycle":
			lifecycle = LifecycleConfigRecord{ID: 1, Revision: row.Sequence, Payload: row.Payload}
		case "barrier":
			barrier = row.Sequence
		case "plugins":
			authRevision = row.Sequence
		}
	}
	// Preserve id order without sorting configuration blobs in PostgreSQL.
	slices.SortFunc(keyRows, func(i, j int) int { return cmp.Compare(rows[i].Sequence, rows[j].Sequence) })
	keys := make([]string, len(keyRows))
	for i, index := range keyRows {
		keys[i] = rows[index].Name
	}
	snapshot, errSnapshot := configSnapshotFromRecords(records, keys)
	if errSnapshot != nil {
		return nil, 0, errSnapshot
	}
	root, errRoot := ConfigRootFromSnapshot(snapshot)
	if errRoot != nil {
		return nil, 0, errRoot
	}
	if lifecycle.ID == 0 {
		return nil, 0, gorm.ErrRecordNotFound
	}
	cfg, errConfig := lifecycleConfigFromRecord(lifecycle)
	if errConfig != nil {
		return nil, 0, errConfig
	}
	cfg.ObservationBarrierRevision = barrier
	root["credential-concurrency"] = cfg
	return root, authRevision, nil
}
