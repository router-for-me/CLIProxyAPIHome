package cluster

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ClusterRebalanceGateRecord serializes plan transitions and load reservations,
// independently of election and lease renewal.
type ClusterRebalanceGateRecord struct {
	ID int `gorm:"column:id;primaryKey;autoIncrement:false"`
}

func (ClusterRebalanceGateRecord) TableName() string { return "cluster_rebalance_gate" }

var errRebalanceStale = errors.New("rebalance leadership or snapshot changed")

func (gate ClusterMasterGateRecord) validFor(key string, now time.Time) bool {
	return gate.Term > 0 && now.Before(gate.LeaseUntil) && key != "" && key == gate.MasterKey
}

// Keep the gate holder's next statement and idle gaps shorter than a peer's
// lock wait. The work budget covers successive round trips, not acquisition.
const (
	masterGateStatementBudget = 300 * time.Millisecond
	masterGateIdleBudget      = 400 * time.Millisecond
	masterGateWorkBudget      = 500 * time.Millisecond
)

// A locking subquery ensures that the clock and transaction-local limits are
// evaluated after the lock wait. The outer row also guards first-row recovery.
// Keep the subsequent eligibility query separate: it needs a fresh snapshot.
const postgresMasterGateSQL = `WITH locked AS (
	SELECT * FROM cluster_master_gate WHERE id = 1 FOR NO KEY UPDATE
)
SELECT locked.*, clock_timestamp() AS sampled_at,
	set_config('idle_in_transaction_session_timeout', LEAST(NULLIF(EXTRACT(EPOCH FROM
		current_setting('idle_in_transaction_session_timeout')::interval) * 1000, 0), ?)::bigint::text, true) AS idle_limit,
	set_config('statement_timeout', LEAST(NULLIF(EXTRACT(EPOCH FROM
		current_setting('statement_timeout')::interval) * 1000, 0), ?)::bigint::text, true) AS statement_limit
FROM (VALUES (1)) AS anchor(n) LEFT JOIN locked ON true`

type lockedMasterGate struct {
	ClusterMasterGateRecord
	SampledAt time.Time
}

// lockMasterGate excludes election writers only for election itself or the final
// rebalance fence. NO KEY UPDATE remains compatible with the legacy guard below.
func lockMasterGate(tx *gorm.DB) (ClusterMasterGateRecord, time.Time, error) {
	startedAt := time.Now()
	postgres := tx.Dialector.Name() == "postgres"
	var row lockedMasterGate
	lock := func() error {
		if !postgres {
			return tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).First(&row.ClusterMasterGateRecord, "id = ?", 1).Error
		}
		query := tx.Table("cluster_master_gate").Raw(postgresMasterGateSQL,
			masterGateIdleBudget.Milliseconds(), masterGateStatementBudget.Milliseconds())
		if errQuery := query.Take(&row).Error; errQuery != nil {
			return errQuery
		}
		if row.ID == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	}
	errLock := lock()
	if errors.Is(errLock, gorm.ErrRecordNotFound) {
		errLock = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ClusterMasterGateRecord{ID: 1}).Error
		if errLock == nil {
			errLock = lock()
		}
	}
	if trace, ok := tx.Logger.(*gateTransactionTrace); ok {
		trace.gateWait += time.Since(startedAt)
		if errLock == nil && trace.lockedAt.IsZero() {
			trace.lockedAt = time.Now()
			if postgres {
				tx.Statement.Context, trace.gateWorkCancel = context.WithDeadline(tx.Statement.Context, trace.lockedAt.Add(masterGateWorkBudget))
			}
		}
	}
	if errLock != nil {
		return row.ClusterMasterGateRecord, time.Time{}, errLock
	}
	if postgres {
		return row.ClusterMasterGateRecord, row.SampledAt.UTC(), nil
	}
	now, errNow := DatabaseNow(tx.Statement.Context, tx)
	return row.ClusterMasterGateRecord, now, errNow
}

// lockRebalanceGate protects both new and old Home writers during rolling
// upgrades. Old Homes use FOR UPDATE on the master gate; KEY SHARE blocks them,
// but permits new NO KEY UPDATE elections throughout planning and local waits.
// All new plan writers acquire the independent mutex before this guard.
func lockRebalanceGate(tx *gorm.DB) (ClusterMasterGateRecord, time.Time, error) {
	startedAt := time.Now()
	state := ClusterRebalanceGateRecord{ID: 1}
	errLock := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&state, "id = ?", 1).Error
	if errors.Is(errLock, gorm.ErrRecordNotFound) {
		if errCreate := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&state).Error; errCreate != nil {
			return ClusterMasterGateRecord{}, time.Time{}, errCreate
		}
		errLock = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&state, "id = ?", 1).Error
	}
	if trace, ok := tx.Logger.(*gateTransactionTrace); ok {
		trace.rebalanceWait = time.Since(startedAt)
		if errLock == nil {
			trace.rebalanceLockedAt = time.Now()
		}
	}
	if errLock != nil {
		return ClusterMasterGateRecord{}, time.Time{}, errLock
	}
	return lockRebalanceLegacyGuard(tx)
}

// A pre-split Home still writes client cooldowns under FOR UPDATE on the
// master row. Keep that compatibility guard even for per-client registration.
func lockRebalanceLegacyGuard(tx *gorm.DB) (ClusterMasterGateRecord, time.Time, error) {
	var gate ClusterMasterGateRecord
	errGuard := tx.Clauses(clause.Locking{Strength: "KEY SHARE"}).First(&gate, "id = ?", 1).Error
	if errors.Is(errGuard, gorm.ErrRecordNotFound) {
		// Only recovery takes the stronger lock early; normal startup seeds both rows.
		return lockMasterGate(tx)
	}
	if errGuard != nil {
		return gate, time.Time{}, errGuard
	}
	now, errNow := DatabaseNow(tx.Statement.Context, tx)
	return gate, now, errNow
}

// fenceRebalanceLeadership is the last database work before commit. All plan,
// client and confirmation writes (and their potentially blocking locks) happen
// before it. A failed fence rolls those writes back rather than authorizing a
// decision made by an old master or from an expired snapshot.
func fenceRebalanceLeadership(tx *gorm.DB, expected ClusterMasterGateRecord, snapshot rebalanceHomeSnapshot, validUntil time.Time, timeout time.Duration, balanceAt time.Time) error {
	gate, now, errGate := lockMasterGate(tx)
	if errGate != nil {
		return errGate
	}
	if gate.Term != expected.Term || !gate.validFor(expected.MasterKey, now) || !now.Before(validUntil) {
		return errRebalanceStale
	}
	current, errHomes := loadRebalanceHomes(tx, now, timeout)
	if errHomes != nil {
		return errHomes
	}
	if !current.leaderValid(gate, now) || len(current.homes) != len(snapshot.homes) {
		return errRebalanceStale
	}
	for key, home := range snapshot.homes {
		// The key already identifies the address and process-start instant.
		candidate, exists := current.homes[key]
		if !exists || candidate.capable != home.capable || candidate.latencyCapable != home.latencyCapable {
			return errRebalanceStale
		}
	}
	if !balanceAt.IsZero() {
		// Keep cadence visible to legacy planners too. Election never takes the
		// rebalance mutex, so this final small write cannot invert lock ordering.
		return tx.Model(&gate).Update("last_balance_at", balanceAt).Error
	}
	return nil
}
