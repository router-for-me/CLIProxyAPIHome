package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	HomeIncarnationActive  = "active"
	HomeIncarnationExpired = "expired"
	HomeIncarnationRetired = "retired"
	HomeIncarnationFenced  = "fenced"
)

var (
	ErrConcurrencyHomeCapabilityRequired = errors.New("Home concurrency capability is required")
	ErrConcurrencySQLiteMultiHome        = errors.New("active concurrency limits require a single SQLite Home")
	ErrHomeIncarnationFenced             = errors.New("Home incarnation is fenced")
	ErrHomeIncarnationNotFound           = errors.New("Home incarnation not found")
	ErrHomeIncarnationInactive           = errors.New("Home incarnation is not active")
)

// HomeIncarnationID identifies one append-only Home process incarnation.
type HomeIncarnationID struct {
	IP        string
	Port      int
	StartedAt time.Time
}

const credentialConcurrencyLimitsCapability = "credential_concurrency_limits_v2"

// RegisterHomeIncarnation records a new active Home incarnation using database time.
func (r *Repository) RegisterHomeIncarnation(ctx context.Context, ip string, port int, capabilities []string) (HomeIncarnationID, error) {
	db, errDB := r.database()
	if errDB != nil {
		return HomeIncarnationID{}, errDB
	}
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return HomeIncarnationID{}, fmt.Errorf("Home incarnation ip is required")
	}
	if port <= 0 {
		return HomeIncarnationID{}, fmt.Errorf("Home incarnation port must be greater than 0")
	}

	var id HomeIncarnationID
	errTransaction := runLifecycleTransaction(ctx, db, "home_register", func(tx *gorm.DB) error {
		gate := ConcurrencyActivationGateRecord{ID: 1}
		if errCreate := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&gate).Error; errCreate != nil {
			return errCreate
		}
		if errLock := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&gate, "id = ?", 1).Error; errLock != nil {
			return errLock
		}

		lifecycle, errLifecycle := homeIncarnationLifecycleConfig(tx)
		if errLifecycle != nil {
			return errLifecycle
		}
		now, errNow := DatabaseNow(tx.Statement.Context, tx)
		if errNow != nil {
			return errNow
		}
		if errExpire := expireStaleHomeIncarnations(tx.Statement.Context, tx, lifecycle.NodeHeartbeatTimeout); errExpire != nil {
			return errExpire
		}
		if gate.ActivePolicyCount > 0 && !slices.Contains(capabilities, credentialConcurrencyLimitsCapability) {
			return ErrConcurrencyHomeCapabilityRequired
		}
		if gate.ActivePolicyCount > 0 && tx.Dialector != nil && tx.Dialector.Name() == "sqlite" {
			var liveHomes int64
			if errCount := tx.Model(&HomeProcessIncarnationRecord{}).Where("state = ?", HomeIncarnationActive).Count(&liveHomes).Error; errCount != nil {
				return errCount
			}
			if liveHomes > 0 {
				return ErrConcurrencySQLiteMultiHome
			}
		}

		var latest HomeProcessIncarnationRecord
		errLatest := tx.Where("home_ip = ? AND home_port = ?", ip, port).Order("started_at DESC").First(&latest).Error
		if errLatest == nil && !now.After(latest.StartedAt) {
			now = latest.StartedAt.Add(databaseTimestampStep(tx))
		} else if errLatest != nil && !errors.Is(errLatest, gorm.ErrRecordNotFound) {
			return errLatest
		}

		normalizedCapabilities := slices.Clone(capabilities)
		slices.Sort(normalizedCapabilities)
		normalizedCapabilities = slices.Compact(normalizedCapabilities)
		encodedCapabilities, errCapabilities := json.Marshal(normalizedCapabilities)
		if errCapabilities != nil {
			return errCapabilities
		}
		record := HomeProcessIncarnationRecord{
			HomeIP:       ip,
			HomePort:     port,
			StartedAt:    now,
			LastSeenAt:   now,
			State:        HomeIncarnationActive,
			Capabilities: JSONB(encodedCapabilities),
		}
		if errCreate := tx.Create(&record).Error; errCreate != nil {
			return errCreate
		}
		id = HomeIncarnationID{IP: record.HomeIP, Port: record.HomePort, StartedAt: record.StartedAt}
		return nil
	})
	return id, errTransaction
}

// HeartbeatHomeIncarnation refreshes an active incarnation with database time.
func (r *Repository) HeartbeatHomeIncarnation(ctx context.Context, id HomeIncarnationID) error {
	return r.heartbeatHomeIncarnation(ctx, id, nil)
}

// Publish the node only after the exact process has passed its fencing check.
// Neither heartbeat needs the master gate.
func (r *Repository) heartbeatHomeIncarnation(ctx context.Context, id HomeIncarnationID, node *ClusterNodeRecord) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	if node != nil {
		if pool := postgresHomeWritePool(db); pool != nil {
			return writeHomeNodePostgres(ctx, db, pool, id, node.ClientCount, &node.SecretHash)
		}
	}
	return runLifecycleTransaction(ctx, db, "home_heartbeat", func(tx *gorm.DB) error {
		// Acquire the liveness writer lock before evaluating database time. It remains compatible
		// with lifecycle KEY SHARE readers, but serializes heartbeats and state transitions.
		var record HomeProcessIncarnationRecord
		errFind := firstLifecycleRow(tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}), &record, "home_ip = ? AND home_port = ? AND started_at = ?", strings.TrimSpace(id.IP), id.Port, id.StartedAt)
		if errors.Is(errFind, gorm.ErrRecordNotFound) {
			return ErrHomeIncarnationNotFound
		}
		if errFind != nil {
			return errFind
		}
		if record.State == HomeIncarnationFenced {
			return ErrHomeIncarnationFenced
		}
		if record.State != HomeIncarnationActive {
			return ErrHomeIncarnationInactive
		}
		var lastSeenAt any = gorm.Expr(strings.TrimPrefix(databaseNowQuery(tx), "SELECT "))
		if tx.Dialector.Name() == "sqlite" {
			// Bind UTC time.Time like lifecycle cutoffs; bare CURRENT_TIMESTAMP has a different text representation.
			now, errNow := DatabaseNow(tx.Statement.Context, tx)
			if errNow != nil {
				return errNow
			}
			lastSeenAt = now
		}
		update := tx.Model(&record)
		if node != nil {
			update = update.Clauses(clause.Returning{Columns: []clause.Column{{Name: "last_seen_at"}}})
		}
		if errUpdate := update.Update("last_seen_at", lastSeenAt).Error; errUpdate != nil || node == nil {
			return errUpdate
		}
		node.IP, node.Port, node.StartedAt = record.HomeIP, record.HomePort, record.StartedAt
		node.LastSeenAt = record.LastSeenAt
		result := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "ip"}, {Name: "port"}},
			DoUpdates: clause.AssignmentColumns([]string{"started_at", "last_seen_at", "secret_hash", "client_count"}),
			Where:     clause.Where{Exprs: []clause.Expression{gorm.Expr("cluster.started_at IS NULL OR cluster.started_at <= excluded.started_at")}},
		}).Create(node)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrHomeIncarnationInactive
		}
		return nil
	})
}

// RetireHomeIncarnation permanently retires an active incarnation.
func (r *Repository) RetireHomeIncarnation(ctx context.Context, id HomeIncarnationID) error {
	return r.updateHomeIncarnation(ctx, id, func(tx *gorm.DB, record *HomeProcessIncarnationRecord, _ time.Time) error {
		if record.State == HomeIncarnationFenced {
			return ErrHomeIncarnationFenced
		}
		if record.State != HomeIncarnationActive {
			return ErrHomeIncarnationInactive
		}
		return tx.Model(&HomeProcessIncarnationRecord{}).
			Where("home_ip = ? AND home_port = ? AND started_at = ? AND state = ?", id.IP, id.Port, id.StartedAt, HomeIncarnationActive).
			Update("state", HomeIncarnationRetired).Error
	})
}

// FenceHomeIncarnation prevents an incarnation from accepting further heartbeats.
func (r *Repository) FenceHomeIncarnation(ctx context.Context, id HomeIncarnationID, reason string) error {
	return r.updateHomeIncarnation(ctx, id, func(tx *gorm.DB, record *HomeProcessIncarnationRecord, now time.Time) error {
		if record.State == HomeIncarnationFenced {
			return nil
		}
		if record.State != HomeIncarnationActive {
			return ErrHomeIncarnationInactive
		}
		return tx.Model(&HomeProcessIncarnationRecord{}).
			Where("home_ip = ? AND home_port = ? AND started_at = ? AND state = ?", id.IP, id.Port, id.StartedAt, HomeIncarnationActive).
			Updates(map[string]any{
				"state":        HomeIncarnationFenced,
				"fenced_at":    now,
				"fence_reason": strings.TrimSpace(reason),
			}).Error
	})
}

func expireStaleHomeIncarnations(ctx context.Context, tx *gorm.DB, nodeHeartbeatTimeout time.Duration) error {
	if nodeHeartbeatTimeout <= 0 {
		return fmt.Errorf("node heartbeat timeout must be positive")
	}
	now, errNow := DatabaseNow(ctx, tx)
	if errNow != nil {
		return errNow
	}
	cutoff := now.Add(-nodeHeartbeatTimeout)
	return homeIncarnationTransitionQuery(tx, "state = ? AND last_seen_at < ?", HomeIncarnationActive, cutoff).
		Update("state", HomeIncarnationExpired).Error
}

// homeIncarnationTransitionQuery locks eligible incarnations exclusively before changing non-key state.
// A plain UPDATE only takes NO KEY UPDATE, which would not conflict with lifecycle KEY SHARE readers.
// Keep the eligibility predicate inside the locking subquery so fresh heartbeats are rechecked after waiting.
func homeIncarnationTransitionQuery(tx *gorm.DB, predicate string, args ...any) *gorm.DB {
	candidates := tx.Model(&HomeProcessIncarnationRecord{}).
		Select("home_ip, home_port, started_at").Where(predicate, args...).
		Order("home_ip, home_port, started_at").Clauses(clause.Locking{Strength: "UPDATE"})
	return tx.Model(&HomeProcessIncarnationRecord{}).
		Where("(home_ip, home_port, started_at) IN (?)", candidates)
}

func homeIncarnationLifecycleConfig(tx *gorm.DB) (LifecycleConfigRecord, error) {
	lifecycle := LifecycleConfigRecord{}
	errFirst := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lifecycle, "id = ?", 1).Error
	if errors.Is(errFirst, gorm.ErrRecordNotFound) {
		return ensureLifecycleConfigTx(tx, DefaultHeartbeatTimeout())
	}
	if errFirst != nil {
		return LifecycleConfigRecord{}, errFirst
	}
	return lifecycle, nil
}

func (r *Repository) updateHomeIncarnation(ctx context.Context, id HomeIncarnationID, update func(*gorm.DB, *HomeProcessIncarnationRecord, time.Time) error) error {
	if update == nil {
		return fmt.Errorf("Home incarnation update is required")
	}
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	var wasActive bool
	errTransition := runLifecycleTransaction(ctx, db, "home_transition", func(tx *gorm.DB) error {
		record := HomeProcessIncarnationRecord{}
		errFirst := firstLifecycleRow(tx.Clauses(clause.Locking{Strength: "UPDATE"}), &record, "home_ip = ? AND home_port = ? AND started_at = ?", strings.TrimSpace(id.IP), id.Port, id.StartedAt)
		if errors.Is(errFirst, gorm.ErrRecordNotFound) {
			return ErrHomeIncarnationNotFound
		}
		if errFirst != nil {
			return errFirst
		}
		now, errNow := DatabaseNow(tx.Statement.Context, tx)
		if errNow != nil {
			return errNow
		}
		wasActive = record.State == HomeIncarnationActive
		return update(tx, &record, now)
	})
	if errTransition == nil && wasActive {
		r.notifyHomeChange(ctx, id)
	}
	return errTransition
}
