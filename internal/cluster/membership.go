package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrDuplicateCPACertificate         = errors.New("CPA certificate is already owned by an active membership")
	ErrConcurrencyProtocolRequired     = errors.New("credential concurrency protocol version 1 is required")
	ErrLifecycleConfigRevisionMismatch = errors.New("lifecycle configuration revision does not match")
	ErrMembershipNotActive             = errors.New("CPA membership is not active")
	ErrMembershipTakeoverUnavailable   = errors.New("membership_takeover_unavailable")
)

// ConnectionLifetime identifies the membership lifetime associated with a connection.
type ConnectionLifetime struct {
	Fingerprint  string
	ConnectedAt  time.Time
	InstanceID   string
	Home         HomeIncarnationID
	Controlled   bool
	Subscription bool
	// HeartbeatTimeout is server-only subscription metadata, not part of lifetime identity.
	HeartbeatTimeout time.Duration `json:"-"`
}

// SubscribeMembershipRequest contains the subscription identity supplied by a CPA node.
type SubscribeMembershipRequest struct {
	Fingerprint             string
	NodeID                  string
	Home                    HomeIncarnationID
	ProtocolVersion         int
	LifecycleConfigRevision int64
	Takeover                bool
}

func membershipOwnedByHome(member CPANodeMembershipRecord, home HomeIncarnationID) bool {
	return strings.TrimSpace(member.HomeIP) == strings.TrimSpace(home.IP) &&
		member.HomePort == home.Port && member.HomeStartedAt.Equal(home.StartedAt)
}

// ClassifyConnection determines whether a connection belongs to an active membership.
func (r *Repository) ClassifyConnection(ctx context.Context, fingerprint string, home HomeIncarnationID) (ConnectionLifetime, error) {
	fingerprint = strings.TrimSpace(fingerprint)
	lifetime := ConnectionLifetime{Fingerprint: fingerprint, Home: home}
	if fingerprint == "" {
		return lifetime, nil
	}

	db, errDB := r.database()
	if errDB != nil {
		return ConnectionLifetime{}, errDB
	}
	ctx, cancel := context.WithTimeout(contextOrBackground(ctx), lifecycleTransactionBudget)
	defer cancel()
	pool := postgresHomeWritePool(db)
	if pool != nil && home.StartedAt.Nanosecond()%1000 == 0 {
		slot, key := r.participationHint(fingerprint, home)
		if slot.Load() == key {
			if errClassify := registerParticipationPostgres(ctx, db, pool, &lifetime); errClassify != nil {
				return ConnectionLifetime{}, errClassify
			}
			if !lifetime.Controlled {
				slot.CompareAndSwap(key, 0)
			}
			return lifetime, nil
		}
	}
	lookup := db.WithContext(ctx).Where("certificate_fingerprint = ?", fingerprint)
	if pool != nil {
		// A cold or foreign socket does not need the full lifecycle record.
		lookup = lookup.Select("state, home_ip, home_port, home_started_at, connected_at, cpa_heartbeat_timeout")
	}
	member := CPANodeMembershipRecord{}
	errFirst := lookup.First(&member).Error
	if errors.Is(errFirst, gorm.ErrRecordNotFound) {
		return lifetime, nil
	}
	if errFirst != nil {
		return ConnectionLifetime{}, errFirst
	}
	if member.State != MembershipStateActive || !membershipOwnedByHome(member, home) {
		return lifetime, nil
	}

	lifetime.ConnectedAt = member.ConnectedAt
	lifetime.HeartbeatTimeout = member.CPAHeartbeatTimeout
	lifetime.Controlled = true
	if errParticipation := r.RecordParticipation(ctx, lifetime); errParticipation != nil {
		return ConnectionLifetime{}, errParticipation
	}
	if pool != nil {
		r.noteParticipation(fingerprint, home)
	}
	return lifetime, nil
}

// SubscribeMembership creates a new active membership for a certificate fingerprint.
func (r *Repository) SubscribeMembership(ctx context.Context, request SubscribeMembershipRequest) (CPANodeMembershipRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return CPANodeMembershipRecord{}, errDB
	}
	request.Fingerprint = strings.TrimSpace(request.Fingerprint)
	request.NodeID = strings.TrimSpace(request.NodeID)
	request.Home.IP = strings.TrimSpace(request.Home.IP)
	if request.Fingerprint == "" {
		return CPANodeMembershipRecord{}, fmt.Errorf("CPA certificate fingerprint is required")
	}
	if request.NodeID == "" {
		return CPANodeMembershipRecord{}, fmt.Errorf("CPA node ID is required")
	}
	if request.Home.IP == "" || request.Home.Port <= 0 || request.Home.StartedAt.IsZero() {
		return CPANodeMembershipRecord{}, fmt.Errorf("Home incarnation is required")
	}
	if request.ProtocolVersion != 0 && request.ProtocolVersion != 1 {
		return CPANodeMembershipRecord{}, fmt.Errorf("unsupported membership protocol version %d", request.ProtocolVersion)
	}

	ctx, cancel := context.WithTimeout(contextOrBackground(ctx), lifecycleTransactionBudget)
	defer cancel()
	// Retry only a confirmed pre-write membership lock conflict, after the
	// global activation/configuration locks have been released. Never replay
	// a takeover, a nested transaction, or an ambiguous commit.
	for attempt := 0; ; attempt++ {
		member, lockConflict, errSubscribe := subscribeMembershipAttempt(ctx, db, request)
		if errSubscribe == nil && postgresHomeWritePool(db) != nil {
			r.noteParticipation(request.Fingerprint, request.Home)
		}
		if !lockConflict || attempt != 0 || request.Takeover || postgresHomeWritePool(db) == nil {
			return member, errSubscribe
		}
		select {
		case <-ctx.Done():
			return CPANodeMembershipRecord{}, ctx.Err()
		case <-time.After(50*time.Millisecond + rand.N(100*time.Millisecond)):
		}
	}
}

// Takeover normally finds the gate. An absent gate still needs a separate
// locking read after the insert so a concurrent creator is visible.
func lockSubscriptionGate(tx *gorm.DB, takeoverPostgres bool) (ConcurrencyActivationGateRecord, error) {
	gate := ConcurrencyActivationGateRecord{ID: 1}
	lock := func() error {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&gate, "id = ?", 1).Error
	}
	if takeoverPostgres {
		if errLock := lock(); !errors.Is(errLock, gorm.ErrRecordNotFound) {
			return gate, errLock
		}
	}
	if errCreate := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&gate).Error; errCreate != nil {
		return gate, errCreate
	}
	errLock := lock()
	return gate, errLock
}

func subscribeMembershipAttempt(ctx context.Context, db *gorm.DB, request SubscribeMembershipRequest) (CPANodeMembershipRecord, bool, error) {
	var lockConflict bool
	ctx, cancel := membershipTransactionContext(ctx)
	defer cancel()
	accepted := CPANodeMembershipRecord{}
	takeoverPostgres := request.Takeover && postgresHomeWritePool(db) != nil
	operation := "membership_subscribe"
	if request.Takeover {
		operation = "membership_takeover"
	}
	errTransaction := observeClusterTransaction(ctx, db, operation, func(tx *gorm.DB) error {
		if errConfigure := configureLifecycleTransaction(tx); errConfigure != nil {
			return errConfigure
		}
		gate, errGate := lockSubscriptionGate(tx, takeoverPostgres)
		if errGate != nil {
			return errGate
		}

		// Bound the work under the global gate independently of acquisition.
		// Keep the parent context for rollback/commit on the original tx.
		if tx.Dialector.Name() == "postgres" {
			workCtx, cancelWork := context.WithTimeout(ctx, subscriptionWorkBudget)
			defer cancelWork()
			tx = tx.WithContext(workCtx)
		}
		lifecycle := LifecycleConfigRecord{}
		if errLifecycle := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lifecycle, "id = ?", 1).Error; errLifecycle != nil {
			return errLifecycle
		}
		cfg := config.CredentialConcurrencyConfig{}
		if errUnmarshal := json.Unmarshal(lifecycle.Payload, &cfg); errUnmarshal != nil {
			return errUnmarshal
		}
		if request.ProtocolVersion == 0 && gate.ActivePolicyCount != 0 {
			return ErrConcurrencyProtocolRequired
		}
		if request.ProtocolVersion == 1 && request.LifecycleConfigRevision != lifecycle.Revision {
			return ErrLifecycleConfigRevisionMismatch
		}

		previous := CPANodeMembershipRecord{}
		errPrevious := firstLifecycleRow(tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("certificate_fingerprint = ?", request.Fingerprint), &previous)
		if request.Takeover && (errors.Is(errPrevious, gorm.ErrRecordNotFound) || (errPrevious == nil && previous.State == MembershipStateClosed)) {
			return ErrMembershipTakeoverUnavailable
		}
		if errPrevious == nil && previous.State != MembershipStateClosed {
			if !request.Takeover || previous.NodeID != request.NodeID {
				return ErrDuplicateCPACertificate
			}
			if previous.LifecycleConfigRevision != request.LifecycleConfigRevision {
				return ErrMembershipTakeoverUnavailable
			}
		}
		if errPrevious != nil && !errors.Is(errPrevious, gorm.ErrRecordNotFound) {
			var pgErr *pgconn.PgError
			lockConflict = errors.As(errPrevious, &pgErr) && pgErr.Code == postgresLockNotAvailable
			return errPrevious
		}
		if errHome := verifyActiveHomeIncarnation(tx, request.Home); errHome != nil {
			return errHome
		}
		if request.Takeover {
			if errCleanup := clearTakeoverLifetime(tx, previous); errCleanup != nil {
				return errCleanup
			}
		}

		accepted = CPANodeMembershipRecord{
			CertificateFingerprint:  request.Fingerprint,
			NodeID:                  request.NodeID,
			HomeIP:                  request.Home.IP,
			HomePort:                request.Home.Port,
			HomeStartedAt:           request.Home.StartedAt,
			ProtocolVersion:         request.ProtocolVersion,
			State:                   MembershipStateActive,
			LifecycleConfigRevision: lifecycle.Revision,
			CPAHeartbeatTimeout:     cfg.CPAHeartbeatTimeout,
			CPACancelBound:          cfg.CPACancelBound,
			ReclaimGrace:            cfg.ReclaimGrace,
		}
		if takeoverPostgres {
			if errUpdate := updateTakenOverMembership(tx, previous.ConnectedAt, &accepted); errUpdate != nil {
				return errUpdate
			}
		} else {
			dbNow, errNow := DatabaseNow(tx.Statement.Context, tx)
			if errNow != nil {
				return errNow
			}
			accepted.ConnectedAt = dbNow
			if !previous.ConnectedAt.IsZero() && !dbNow.After(previous.ConnectedAt) {
				accepted.ConnectedAt = previous.ConnectedAt.Add(databaseTimestampStep(tx))
			}
			accepted.LastSeenAt, accepted.UpdatedAt = dbNow, dbNow
			if errSave := tx.Save(&accepted).Error; errSave != nil {
				return errSave
			}
		}
		if deadline, ok := tx.Statement.Context.Deadline(); ok && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		return nil
	})
	return accepted, lockConflict, errTransaction
}

// The membership FOR UPDATE lock excludes writers for the old lifetime.
// PostgreSQL can delete the independent sets in one round trip. Counters
// belong to the fingerprint, not the lifetime, and survive the takeover.
func clearTakeoverLifetime(tx *gorm.DB, previous CPANodeMembershipRecord) error {
	if tx.Dialector.Name() == "postgres" {
		return tx.Exec(`WITH old_lifetime AS (
		SELECT ?::text AS certificate_fingerprint, ?::timestamptz AS membership_connected_at
	), participants AS (
		DELETE FROM cpa_node_participation WHERE (certificate_fingerprint, membership_connected_at) IN (SELECT * FROM old_lifetime)
	), acknowledgements AS (
		DELETE FROM cpa_node_quiescence WHERE (certificate_fingerprint, membership_connected_at) IN (SELECT * FROM old_lifetime)
	), parts AS (
		DELETE FROM cpa_in_flight_snapshot_parts WHERE (certificate_fingerprint, membership_connected_at) IN (SELECT * FROM old_lifetime)
	), attempts AS (
		DELETE FROM cpa_in_flight_snapshot_attempts WHERE (certificate_fingerprint, membership_connected_at) IN (SELECT * FROM old_lifetime)
	)
	DELETE FROM cpa_in_flight_snapshots WHERE (certificate_fingerprint, membership_connected_at) IN (SELECT * FROM old_lifetime)`,
			previous.CertificateFingerprint, previous.ConnectedAt).Error
	}
	for _, model := range []any{
		&CPANodeParticipationRecord{}, &CPANodeQuiescenceRecord{},
		&CPAInFlightSnapshotPartRecord{}, &CPAInFlightSnapshotAttemptRecord{}, &CPAInFlightSnapshotRecord{},
	} {
		if errDelete := tx.Where("certificate_fingerprint = ? AND membership_connected_at = ?",
			previous.CertificateFingerprint, previous.ConnectedAt).Delete(model).Error; errDelete != nil {
			return errDelete
		}
	}
	return nil
}

// RecordParticipation records a Home's connection to an active membership lifetime.
func (r *Repository) RecordParticipation(ctx context.Context, lifetime ConnectionLifetime) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	fingerprint := strings.TrimSpace(lifetime.Fingerprint)
	if fingerprint == "" || lifetime.ConnectedAt.IsZero() || strings.TrimSpace(lifetime.Home.IP) == "" || lifetime.Home.Port <= 0 || lifetime.Home.StartedAt.IsZero() {
		return fmt.Errorf("membership participation lifetime is invalid")
	}
	if pool := postgresHomeWritePool(db); pool != nil {
		return registerParticipationPostgres(ctx, db, pool, &lifetime)
	}
	ctx, cancel := lifecycleTransactionContext(ctx)
	defer cancel()
	return observeClusterTransaction(ctx, db, "membership_participation", func(tx *gorm.DB) error {
		if errConfigure := configureLifecycleTransaction(tx); errConfigure != nil {
			return errConfigure
		}
		member := CPANodeMembershipRecord{}
		errMember := firstLifecycleRow(tx.Clauses(clause.Locking{Strength: "KEY SHARE"}).
			Where("certificate_fingerprint = ?", fingerprint), &member)
		if errors.Is(errMember, gorm.ErrRecordNotFound) {
			return ErrMembershipNotActive
		}
		if errMember != nil {
			return errMember
		}
		if member.State != MembershipStateActive || !member.ConnectedAt.Equal(lifetime.ConnectedAt) {
			return ErrMembershipNotActive
		}

		home := HomeProcessIncarnationRecord{}
		errHome := firstLifecycleRow(tx.Clauses(clause.Locking{Strength: "KEY SHARE"}), &home, "home_ip = ? AND home_port = ? AND started_at = ?", strings.TrimSpace(lifetime.Home.IP), lifetime.Home.Port, lifetime.Home.StartedAt)
		if errors.Is(errHome, gorm.ErrRecordNotFound) {
			return ErrHomeIncarnationNotFound
		}
		if errHome != nil {
			return errHome
		}
		if home.State == HomeIncarnationFenced {
			return ErrHomeIncarnationFenced
		}
		if home.State != HomeIncarnationActive {
			return ErrHomeIncarnationInactive
		}

		now, errNow := DatabaseNow(ctx, tx)
		if errNow != nil {
			return errNow
		}
		record := CPANodeParticipationRecord{
			CertificateFingerprint: fingerprint,
			MembershipConnectedAt:  lifetime.ConnectedAt,
			HomeIP:                 strings.TrimSpace(lifetime.Home.IP),
			HomePort:               lifetime.Home.Port,
			HomeStartedAt:          lifetime.Home.StartedAt,
			CreatedAt:              now,
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&record).Error
	})
}
