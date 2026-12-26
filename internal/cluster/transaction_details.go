package cluster

import (
	"context"
	"errors"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// The newest event in this scope is the cluster setting. Version is the absolute
// database expiry in Unix milliseconds, or zero for an explicit disable.
const TransactionDetailsEventScope = "transaction-details"

type TransactionDetailsStatus struct {
	Enabled   bool       `json:"enabled"`
	Effective bool       `json:"effective"`
	ExpiresAt *time.Time `json:"expires_at"`
}

type transactionDetailsState struct {
	eventID   uint
	expiresAt time.Time
	deadline  time.Time
}

func (s *transactionStats) applyDetails(next *transactionDetailsState) *transactionDetailsState {
	// A delayed watcher or concurrent management response must not undo a newer change.
	for {
		current := s.details.Load()
		if current != nil && current.eventID >= next.eventID {
			return current
		}
		if s.details.CompareAndSwap(current, next) {
			return next
		}
	}
}

func (s *transactionStats) detailsEnabled(now time.Time) bool {
	state := s.details.Load()
	return state != nil && now.Before(state.deadline) && log.IsLevelEnabled(log.DebugLevel)
}

func (r *Repository) applyTransactionDetails(state *transactionDetailsState) TransactionDetailsStatus {
	stats, _ := transactionDiagnostics(r.db.Logger)
	if stats != nil {
		state = stats.applyDetails(state)
	}
	now := time.Now()
	if !now.Before(state.deadline) {
		return TransactionDetailsStatus{}
	}
	expires := state.expiresAt
	return TransactionDetailsStatus{Enabled: true, Effective: stats != nil && stats.detailsEnabled(now), ExpiresAt: &expires}
}

// TransactionDetails reloads the latest setting at startup, on cluster changes
// and on management reads. Transaction logging itself never queries the database.
func (r *Repository) TransactionDetails(ctx context.Context) (TransactionDetailsStatus, error) {
	db, errDB := r.database()
	if errDB != nil {
		return TransactionDetailsStatus{}, errDB
	}
	ctx = contextOrBackground(ctx)
	var event ClusterEventRecord
	if errRead := db.WithContext(ctx).Where("scope = ?", TransactionDetailsEventScope).Order("id DESC").Limit(1).Find(&event).Error; errRead != nil {
		return TransactionDetailsStatus{}, errRead
	}
	state := &transactionDetailsState{eventID: event.ID}
	if event.Version > 0 {
		// Anchor before the round trip so clock skew or network delay cannot extend the lease.
		anchor := time.Now()
		now, errNow := DatabaseNow(ctx, db)
		if errNow != nil {
			return TransactionDetailsStatus{}, errNow
		}
		state.expiresAt = time.UnixMilli(event.Version).UTC()
		state.deadline = anchor.Add(state.expiresAt.Sub(now))
	}
	return r.applyTransactionDetails(state), nil
}

// SetTransactionDetails publishes a temporary cluster-wide lease. Zero disables it.
func (r *Repository) SetTransactionDetails(ctx context.Context, duration time.Duration) (TransactionDetailsStatus, error) {
	if duration < 0 || duration > 24*time.Hour {
		return TransactionDetailsStatus{}, errors.New("invalid transaction details duration")
	}
	db, errDB := r.database()
	if errDB != nil {
		return TransactionDetailsStatus{}, errDB
	}
	state := &transactionDetailsState{}
	errWrite := db.WithContext(contextOrBackground(ctx)).Transaction(func(tx *gorm.DB) error {
		if errLock := lockClusterEventTransaction(tx); errLock != nil {
			return errLock
		}
		anchor := time.Now()
		now, errNow := DatabaseNow(ctx, tx)
		if errNow != nil {
			return errNow
		}
		event := ClusterEventRecord{Scope: TransactionDetailsEventScope, Op: "set", CreatedAt: now}
		if duration > 0 {
			state.expiresAt = now.Add(duration).Truncate(time.Millisecond)
			state.deadline = anchor.Add(state.expiresAt.Sub(now))
			event.Version = state.expiresAt.UnixMilli()
		}
		if errCreate := tx.Create(&event).Error; errCreate != nil {
			return errCreate
		}
		state.eventID = event.ID
		return nil
	})
	if errWrite != nil {
		return TransactionDetailsStatus{}, errWrite
	}
	return r.applyTransactionDetails(state), nil
}
