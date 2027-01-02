package cluster

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/router-for-me/CLIProxyAPIHome/internal/node"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultHeartbeatInterval = 5 * time.Second
	defaultHeartbeatTimeout  = 20 * time.Second
)

// DefaultHeartbeatTimeout returns the default cluster heartbeat timeout.
func DefaultHeartbeatTimeout() time.Duration {
	return defaultHeartbeatTimeout
}

// StartupRecovery completes pending work before listeners accept traffic.
// It must tolerate replay for the same incarnation after a transient failure.
type StartupRecovery func(context.Context, HomeIncarnationID) error

type CoordinatorOptions struct {
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	OnMasterChanged   func(bool)
	OnHomesChanged    func()
	StartupRecovery   StartupRecovery
}

type electionRequest struct {
	home  HomeIncarnationID
	epoch uint64
}

type Coordinator struct {
	repo              *Repository
	node              NodeIdentity
	heartbeatInterval time.Duration
	heartbeatTimeout  time.Duration
	onMasterChanged   func(bool)
	onHomesChanged    func()
	startupRecovery   StartupRecovery
	snapshotRefresh   chan struct{}

	mu                  sync.RWMutex
	masterCallbackMu    sync.Mutex
	isMaster            bool
	masterKnown         bool
	masterLease         uint64
	masterDeadline      time.Time
	masterTerm          int64
	masterLeaseUntil    time.Time
	electionEpoch       uint64
	masterTimer         *time.Timer
	lastElectionSuccess time.Time
	electionFailures    int
	initialized         bool
	retiring            bool
	heartbeatDeadline   time.Time
	homeIncarnation     HomeIncarnationID
	observedHomes       HomeSet
}

type NodeIdentity struct {
	IP        string
	Port      int
	Secret    string
	StartedAt time.Time
}

// NewCoordinator creates a new coordinator.
func NewCoordinator(repo *Repository, node NodeIdentity, opts CoordinatorOptions) *Coordinator {
	// Keep validation before state changes so failures leave existing data intact.
	interval := opts.HeartbeatInterval
	if interval <= 0 {
		interval = defaultHeartbeatInterval
	}
	timeout := opts.HeartbeatTimeout
	if timeout <= 0 {
		timeout = defaultHeartbeatTimeout
	}
	if !node.StartedAt.IsZero() {
		node.StartedAt = node.StartedAt.UTC()
	}
	node.IP = strings.TrimSpace(node.IP)
	node.Secret = strings.TrimSpace(node.Secret)
	if node.Secret == "" {
		node.Secret = generateNodeSecret()
	}

	return &Coordinator{
		repo:              repo,
		node:              node,
		heartbeatInterval: interval,
		heartbeatTimeout:  timeout,
		onMasterChanged:   opts.OnMasterChanged,
		onHomesChanged:    opts.OnHomesChanged,
		startupRecovery:   opts.StartupRecovery,
		snapshotRefresh:   make(chan struct{}, 1),
	}
}

// Initialize persists this Home process incarnation before listeners accept traffic.
func (c *Coordinator) Initialize(ctx context.Context) error {
	return c.InitializeWithBind(ctx, nil)
}

// InitializeWithBind runs bind once after startup recovery and before the
// address becomes visible to peers. Callers start accepting after it returns.
func (c *Coordinator) InitializeWithBind(ctx context.Context, bind func() error) error {
	if errValidate := c.validate(); errValidate != nil {
		return errValidate
	}
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.RLock()
	initialized := c.initialized
	c.mu.RUnlock()
	if initialized {
		if bind != nil {
			return fmt.Errorf("cluster coordinator already initialized")
		}
		return nil
	}
	db, errDB := c.repo.database()
	if errDB != nil {
		return errDB
	}
	var incarnation HomeIncarnationID
	errPrepare := retryClusterOperation(ctx, "coordinator preparation", func() error {
		var errRegister error
		incarnation, errRegister = c.prepareIncarnation(ctx, db)
		// A populated identity with a failed COMMIT has an unknown outcome.
		// Never register a second identity or publish the uncertain one.
		if errRegister != nil && !incarnation.StartedAt.IsZero() {
			return errors.Join(errRegister, errors.New("Home registration outcome unknown"))
		}
		return errRegister
	})
	if errPrepare != nil {
		return errPrepare
	}
	// Revalidate the same incarnation on every attempt. Never run recovery
	// under a replacement identity after an expiry or a fence.
	errRecovery := retryClusterOperation(ctx, "coordinator recovery", func() error {
		if errHeartbeat := c.repo.HeartbeatHomeIncarnation(ctx, incarnation); errHeartbeat != nil {
			return errHeartbeat
		}
		return c.runStartupRecovery(ctx, incarnation)
	})
	if errRecovery != nil {
		return c.retireFailedInitialization(ctx, incarnation, errRecovery)
	}
	if bind != nil {
		if errBind := bind(); errBind != nil {
			return c.retireFailedInitialization(ctx, incarnation, errBind)
		}
	}

	c.mu.Lock()
	c.node.StartedAt = incarnation.StartedAt
	c.mu.Unlock()
	if errBeat := retryClusterOperation(ctx, "initial heartbeat", func() error {
		return c.heartbeatAndElect(ctx, incarnation)
	}); errBeat != nil {
		return c.retireFailedInitialization(ctx, incarnation, errBeat)
	}
	if errSnapshot := c.syncCPANodeSnapshot(ctx, incarnation); errSnapshot != nil {
		log.Warnf("failed to sync initial CPA node snapshot: %v", errSnapshot)
	}
	c.mu.Lock()
	c.homeIncarnation = incarnation
	c.initialized = true
	c.mu.Unlock()
	return nil
}

func (c *Coordinator) prepareIncarnation(ctx context.Context, db *gorm.DB) (HomeIncarnationID, error) {
	if _, errEnsure := c.repo.EnsureLifecycleConfig(ctx, c.heartbeatTimeout); errEnsure != nil {
		return HomeIncarnationID{}, errEnsure
	}
	if errSeed := runLifecycleTransaction(ctx, db, "coordinator_seed", func(tx *gorm.DB) error {
		if errCreate := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ClusterMasterGateRecord{ID: 1}).Error; errCreate != nil {
			return errCreate
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ClusterRebalanceGateRecord{ID: 1}).Error
	}); errSeed != nil {
		return HomeIncarnationID{}, errSeed
	}
	return c.repo.RegisterHomeIncarnation(ctx, c.node.IP, c.node.Port, []string{"credential_concurrency_foundation_v1", "credential_concurrency_limits_v2", rebalanceCapability, rebalanceLatencyCapability})
}

func (c *Coordinator) runStartupRecovery(ctx context.Context, incarnation HomeIncarnationID) error {
	if c.startupRecovery == nil {
		return nil
	}
	return c.startupRecovery(ctx, incarnation)
}

func (c *Coordinator) runLifecycleCleanup(ctx context.Context) error {
	ctx = contextOrBackground(ctx)
	errCleanup := c.repo.CleanupStaleMemberships(ctx)
	if errContext := ctx.Err(); errContext != nil {
		return errors.Join(errCleanup, errContext)
	}
	home, initialized := c.HomeIncarnation()
	if !initialized {
		return errors.Join(errCleanup, fmt.Errorf("cluster coordinator is not initialized"))
	}
	// One blocked membership must not starve recovery of unrelated lifetimes.
	errRecovery := c.runStartupRecovery(ctx, home)
	if errContext := ctx.Err(); errContext != nil {
		return errors.Join(errCleanup, errRecovery, errContext)
	}
	errSnapshots := c.repo.DeleteExpiredCPANodeSnapshots(ctx, cpaNodeSnapshotRetention(c.heartbeatTimeout))
	return errors.Join(errCleanup, errRecovery, errSnapshots)
}

func (c *Coordinator) retireFailedInitialization(ctx context.Context, incarnation HomeIncarnationID, initializationErr error) error {
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(contextOrBackground(ctx)), c.heartbeatTimeout)
	defer cancelCleanup()
	if errRetire := c.repo.RetireHomeIncarnation(cleanupCtx, incarnation); errRetire != nil {
		return errors.Join(initializationErr, fmt.Errorf("retire Home incarnation: %w", errRetire))
	}
	return initializationErr
}

// HomeIncarnation returns the initialized Home process identity.
func (c *Coordinator) HomeIncarnation() (HomeIncarnationID, bool) {
	if c == nil {
		return HomeIncarnationID{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.homeIncarnation, c.initialized
}

// Ready checks the server lifetime and the last published heartbeat locally.
// Both leaders and followers can serve traffic.
func (c *Coordinator) Ready(ctx context.Context) bool {
	if c == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.initialized && !c.retiring && time.Now().Before(c.heartbeatDeadline)
}

// RetireHomeIncarnation retires the initialized Home process incarnation.
func (c *Coordinator) RetireHomeIncarnation(ctx context.Context) error {
	if c == nil {
		return fmt.Errorf("cluster coordinator is nil")
	}
	if c.repo == nil {
		return fmt.Errorf("cluster coordinator repository is nil")
	}
	c.mu.Lock()
	if !c.initialized {
		c.mu.Unlock()
		return nil
	}
	// A heartbeat already in flight must not restore readiness during retirement.
	c.retiring = true
	incarnation := c.homeIncarnation
	c.mu.Unlock()
	return c.repo.RetireHomeIncarnation(ctx, incarnation)
}

// Start starts subsequent coordinator heartbeats after initialization.
func (c *Coordinator) Start(ctx context.Context) error {
	if errValidate := c.validate(); errValidate != nil {
		return errValidate
	}
	c.mu.RLock()
	initialized := c.initialized
	c.mu.RUnlock()
	if !initialized {
		return fmt.Errorf("cluster coordinator is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cleanupCtx, cancelCleanup := context.WithCancel(ctx)
	defer cancelCleanup()
	if sqlDB, errDB := c.repo.db.DB(); errDB != nil {
		log.Warn("cluster database pool observation unavailable")
	} else {
		poolTicker := time.NewTicker(time.Minute)
		poolDone := make(chan struct{})
		go func() {
			defer close(poolDone)
			stats, _ := transactionDiagnostics(c.repo.db.Logger)
			observeDatabasePool(cleanupCtx, sqlDB, c.repo.db.Dialector.Name(), poolTicker.C, stats)
		}()
		defer func() {
			cancelCleanup()
			poolTicker.Stop()
			<-poolDone
		}()
	}
	go c.runLifecycleCleanupLoop(cleanupCtx)
	go c.runRebalanceLoop(cleanupCtx)
	go c.runProxyChecks(cleanupCtx)
	go c.runExpiredRecordsCleanupLoop(cleanupCtx, "user OAuth", c.repo.PurgeUserOAuth)
	go c.runExpiredRecordsCleanupLoop(cleanupCtx, "session affinity", c.repo.PurgeExpiredSessionBindings)
	go c.runExpiredRecordsCleanupLoop(cleanupCtx, "kv store", c.repo.KVPurgeExpired)
	go c.runExpiredRecordsCleanupLoop(cleanupCtx, "cpa latency summaries", c.repo.PurgeExpiredCPALatencySummaries)
	go c.runExpiredRecordsCleanupLoop(cleanupCtx, "cpa latency confirmations", c.repo.PurgeExpiredCPALatencyConfirmations)
	go c.runExpiredRecordsCleanupLoop(cleanupCtx, "cpa rebalance plans", c.repo.PurgeExpiredCPARebalancePlans)

	snapshotCtx, cancelSnapshot := context.WithCancel(ctx)
	snapshotTicker := time.NewTicker(min(time.Second, c.heartbeatInterval))
	snapshotDone := make(chan struct{})
	go func() {
		defer close(snapshotDone)
		c.runCPANodeSnapshotLoop(snapshotCtx, snapshotTicker.C, time.Now())
	}()
	defer func() {
		cancelSnapshot()
		snapshotTicker.Stop()
		<-snapshotDone
	}()

	// Keep at most one pending election. A slow or failed election must never
	// prevent the next process heartbeat or spawn overlapping elections.
	defer c.setMaster(false)
	workers, runCtx := errgroup.WithContext(ctx)
	elections := make(chan electionRequest, 1)
	workers.Go(func() error {
		return c.runHeartbeatLoop(runCtx, elections)
	})
	workers.Go(func() error {
		for {
			select {
			case <-runCtx.Done():
				return nil
			case request := <-elections:
				if errElect := c.elect(runCtx, request); errElect != nil && runCtx.Err() == nil {
					return errElect
				}
			}
		}
	})
	return workers.Wait()
}

func (c *Coordinator) runHeartbeatLoop(ctx context.Context, elections chan<- electionRequest) error {
	ticker := time.NewTicker(c.heartbeatInterval)
	defer func() {
		ticker.Stop()
		c.mu.Lock()
		c.heartbeatDeadline = time.Time{}
		c.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			epoch := c.currentElectionEpoch()
			home, errHeartbeat := c.heartbeatHomeIncarnation(ctx)
			if ctx.Err() != nil {
				return nil
			}
			if errHeartbeat != nil {
				c.setMaster(false)
				if !retryableCoordinatorError(errHeartbeat) {
					return errHeartbeat
				}
				log.Warn("cluster heartbeat unavailable, retrying on the next tick")
				continue
			}
			c.requestCPANodeSnapshotRefresh()
			select {
			case elections <- electionRequest{home: home, epoch: epoch}:
			default:
			}
		}
	}
}

// Call only for reads or operations that can safely replay after an ambiguous
// response. A persistent outage must still stop startup or event processing.
func retryClusterOperation(ctx context.Context, operation string, run func() error) error {
	for attempt := 1; ; attempt++ {
		if errContext := ctx.Err(); errContext != nil {
			return errContext
		}
		err := run()
		if err == nil || attempt >= 3 || ctx.Err() != nil || !retryableCoordinatorError(err) {
			return err
		}
		log.Warnf("transient cluster database failure | operation=%s retry=%d", operation, attempt)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
		}
	}
}

// A timeout in one branch must not hide a permanent failure in another.
func retryableCoordinatorError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrHomeIncarnationFenced) || errors.Is(err, ErrHomeIncarnationInactive) || errors.Is(err, ErrHomeIncarnationNotFound) {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		deadline := errors.Is(err, context.DeadlineExceeded)
		for _, cause := range causes {
			// database/sql may finish automatic rollback before GORM calls
			// Commit. Only the accompanying deadline makes ErrTxDone transient.
			if deadline && onlyTxDone(cause) {
				continue
			}
			if !retryableCoordinatorError(cause) {
				return false
			}
		}
		return len(causes) > 0
	}
	if cause := errors.Unwrap(err); cause != nil {
		if _, network := err.(net.Error); !network {
			return retryableCoordinatorError(cause)
		}
	}
	if IsLifecycleTimeout(err) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40001", "40P01", "53300", "57P01", "57P02", "57P03":
			return true
		}
		return strings.HasPrefix(pgErr.Code, "08")
	}
	var netErr net.Error
	// pgx reports a closed connection before send via an unexported
	// connLockError. Use its retry contract rather than matching log text.
	return pgconn.SafeToRetry(err) || errors.As(err, &netErr) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

// Follow single-error wrappers only. errors.Is would also match a nested
// join containing ErrTxDone alongside an unrelated permanent failure.
func onlyTxDone(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if err == sql.ErrTxDone {
			return true
		}
	}
	return false
}

func (c *Coordinator) runLifecycleCleanupLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		cleanupInterval := c.heartbeatInterval
		lifecycle, errLifecycle := c.repo.LifecycleConfig(ctx)
		if errLifecycle != nil {
			log.Warnf("failed to load lifecycle configuration for cleanup: %v", errLifecycle)
		} else if lifecycle.CleanupInterval > 0 {
			cleanupInterval = lifecycle.CleanupInterval
		} else {
			log.Warn("lifecycle cleanup interval must be positive")
		}

		timer := time.NewTimer(cleanupInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}

		if errCleanup := c.runLifecycleCleanup(ctx); errCleanup != nil {
			log.Warnf("failed to run lifecycle cleanup: %v", errCleanup)
		}
	}
}

// IsMaster reports whether is master.
func (c *Coordinator) IsMaster() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isMaster && time.Now().Before(c.masterDeadline)
}

// NodeSecret handles a node secret.
func (c *Coordinator) NodeSecret() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.node.Secret)
}

// UpdateClientCount stores the current active CPA client count for this node.
func (c *Coordinator) UpdateClientCount(ctx context.Context, clientCount int) error {
	if c == nil {
		return fmt.Errorf("cluster coordinator is nil")
	}
	if c.repo == nil {
		return fmt.Errorf("cluster coordinator repository is nil")
	}
	if clientCount < 0 {
		clientCount = 0
	}
	home, initialized := c.HomeIncarnation()
	if !initialized {
		return fmt.Errorf("cluster coordinator is not initialized")
	}
	db, errDB := c.repo.database()
	if errDB != nil {
		return errDB
	}
	var errUpdate error
	if pool := postgresHomeWritePool(db); pool != nil {
		errUpdate = writeHomeNodePostgres(ctx, db, pool, home, clientCount, nil)
	} else {
		errUpdate = runLifecycleTransaction(ctx, db, "home_client_count", func(tx *gorm.DB) error {
			return tx.Model(&ClusterNodeRecord{}).
				Where("ip = ? AND port = ? AND started_at = ?", home.IP, home.Port, home.StartedAt).
				Update("client_count", clientCount).Error
		})
	}
	if errUpdate != nil {
		return errUpdate
	}
	c.requestCPANodeSnapshotRefresh()
	return nil
}

// SetOnMasterChanged sets an on master changed.
func (c *Coordinator) SetOnMasterChanged(callback func(bool)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.onMasterChanged = callback
	c.mu.Unlock()
}

// CurrentMaster returns the node holding a valid lease for its exact process.
func (c *Coordinator) CurrentMaster(ctx context.Context) (*ClusterNodeRecord, error) {
	if c == nil {
		return nil, fmt.Errorf("cluster coordinator is nil")
	}
	master, _, errMaster := c.repo.CurrentMasterLease(ctx, c.heartbeatTimeout)
	return master, errMaster
}

// CurrentMasterLease reads the gate, node and process in one snapshot. A stale
// flag, conflicting flags, or a replacement at the same address cannot lead.
func (r *Repository) CurrentMasterLease(ctx context.Context, timeout time.Duration) (*ClusterNodeRecord, time.Time, error) {
	master, err := r.currentMasterSnapshot(ctx, timeout)
	if err != nil || master == nil {
		return nil, time.Time{}, err
	}
	return &master.ClusterNodeRecord, master.LeaseUntil, nil
}

type masterLeaseSnapshot struct {
	ClusterNodeRecord
	ClusterMasterGateRecord
	ProcessSeenAt *time.Time
	SampledAt     time.Time
}

func (master *masterLeaseSnapshot) currentAt(now time.Time, timeout time.Duration) bool {
	cutoff := now.Add(-timeout)
	return master.ProcessSeenAt != nil && master.validFor(rebalanceHomeKey(master.incarnation()), now) &&
		master.LastSeenAt.After(cutoff) && master.ProcessSeenAt.After(cutoff)
}

func (r *Repository) currentMasterSnapshot(ctx context.Context, timeout time.Duration) (*masterLeaseSnapshot, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	started := time.Now()
	now, errNow := DatabaseNow(ctx, db)
	if errNow != nil {
		return nil, errNow
	}
	var records []masterLeaseSnapshot
	errFind := liveHomeQuery(db.WithContext(contextOrBackground(ctx)), now.Add(-timeout)).
		Select("node.*, gate.term, gate.master_key, gate.lease_until, process.last_seen_at AS process_seen_at").
		Joins("JOIN cluster_master_gate AS gate ON gate.id = ?", 1).
		Where("node.is_master = ?", true).Limit(2).Scan(&records).Error
	if errFind != nil {
		return nil, errFind
	}
	if len(records) != 1 {
		return nil, nil
	}
	master := records[0]
	// Include the clock query and snapshot read without another round trip.
	now = now.Add(time.Since(started) + databaseTimestampStep(db))
	if !master.currentAt(now, timeout) {
		return nil, nil
	}
	return &master, nil
}

func (node ClusterNodeRecord) incarnation() HomeIncarnationID {
	return HomeIncarnationID{IP: node.IP, Port: node.Port, StartedAt: node.StartedAt}
}

func (node ClusterNodeRecord) matches(home HomeIncarnationID) bool {
	return strings.TrimSpace(node.IP) == strings.TrimSpace(home.IP) && node.Port == home.Port && node.StartedAt.Equal(home.StartedAt)
}

// heartbeatAndElect publishes the initial heartbeat before attempting election.
func (c *Coordinator) heartbeatAndElect(ctx context.Context, home HomeIncarnationID) error {
	request := electionRequest{home: home, epoch: c.currentElectionEpoch()}
	if errHeartbeat := c.publishHeartbeat(ctx, home); errHeartbeat != nil {
		c.setMaster(false)
		return errHeartbeat
	}
	return c.elect(ctx, request)
}

func (c *Coordinator) publishHeartbeat(ctx context.Context, home HomeIncarnationID) error {
	// Start the monotonic deadline before the write so database waits cannot
	// extend local readiness beyond the heartbeat timeout.
	deadline := time.Now().Add(c.heartbeatTimeout)
	errHeartbeat := c.repo.heartbeatHomeIncarnation(ctx, home, &ClusterNodeRecord{
		SecretHash: nodeSecretHash(c.node.Secret), ClientCount: node.GlobalRegistry().TotalCount(),
	})
	if errHeartbeat != nil {
		deadline = time.Time{}
	}
	c.mu.Lock()
	c.heartbeatDeadline = deadline
	c.mu.Unlock()
	return errHeartbeat
}

func (c *Coordinator) currentElectionEpoch() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.electionEpoch
}

func (c *Coordinator) elect(ctx context.Context, request electionRequest) error {
	c.mu.RLock()
	epoch, generation := c.electionEpoch, c.masterLease
	previousTerm, previousUntil := c.masterTerm, c.masterLeaseUntil
	c.mu.RUnlock()
	if request.epoch != epoch {
		return nil
	}
	home := request.home
	db, errDB := c.repo.database()
	if errDB != nil {
		return errDB
	}
	var localDeadline, leaseUntil time.Time
	var term int64
	var renewing bool
	var liveNodes []ClusterNodeRecord
	trace := gateTransactionTrace{Interface: db.Logger, operation: "election", startedAt: time.Now()}
	errTransaction := trace.transaction(ctx, db, func(tx *gorm.DB) error {
		// Only pin our own identity. Locking every candidate would let a
		// follower's local lifecycle work block the whole election.
		if errHome := verifyActiveHomeIncarnation(tx, home); errHome != nil {
			return errHome
		}
		// Anchor the local timer before asking for database time. Lock waits,
		// network latency and commit time must never extend the lease.
		leaseStart := time.Now()
		gate, now, errGate := lockMasterGate(tx)
		if errGate != nil {
			return errGate
		}
		cutoff := now.Add(-c.heartbeatTimeout)
		if errFind := liveHomeQuery(tx, cutoff).Select("node.*").Where("process.home_ip IS NOT NULL").
			Find(&liveNodes).Error; errFind != nil {
			return errFind
		}
		// Heartbeats establish eligibility, not leadership. Only the holder
		// can renew its lease; otherwise the first eligible contender claims it.
		var self *ClusterNodeRecord
		leasedElsewhere := false
		for i := range liveNodes {
			candidate := &liveNodes[i]
			if candidate.matches(home) {
				self = candidate
			} else if gate.validFor(rebalanceHomeKey(candidate.incarnation()), now) {
				leasedElsewhere = true
			}
		}
		if self == nil {
			return ErrHomeIncarnationInactive
		}
		if leasedElsewhere || request.epoch != c.currentElectionEpoch() {
			return nil
		}
		masterKey := rebalanceHomeKey(home)
		if gate.MasterKey != masterKey && gate.validFor(gate.MasterKey, now) {
			// An address upsert can hide a still-live lease holder. Check only
			// displaced identities, not stale nodes or retired/fenced processes.
			var displaced []HomeProcessIncarnationRecord
			if errFind := tx.Table("home_process_incarnation AS p").
				Select("p.home_ip, p.home_port, p.started_at").
				Joins("LEFT JOIN cluster AS n ON n.ip = p.home_ip AND n.port = p.home_port AND n.started_at = p.started_at").
				Where("n.ip IS NULL AND p.state = ? AND p.last_seen_at > ?", HomeIncarnationActive, cutoff).
				Scan(&displaced).Error; errFind != nil {
				return errFind
			}
			for _, p := range displaced {
				if gate.MasterKey == rebalanceHomeKey(HomeIncarnationID{IP: p.HomeIP, Port: p.HomePort, StartedAt: p.StartedAt}) {
					return nil
				}
			}
		}
		updates := make(map[string]any)
		term = gate.Term
		if !gate.validFor(masterKey, now) {
			term++
			updates["term"] = term
			updates["master_key"] = masterKey
			updates["last_balance_at"] = time.Time{}
		} else {
			// Only a verified renewal of our last committed lease may survive a timeout.
			renewing = self.IsMaster && term == previousTerm && gate.LeaseUntil.Equal(previousUntil)
		}
		leaseUntil = self.LastSeenAt.Add(c.heartbeatTimeout)
		// The sampled clock can lag by one database timestamp tick.
		localDeadline = leaseStart.Add(leaseUntil.Sub(now) - databaseTimestampStep(tx))
		if !gate.LeaseUntil.Equal(leaseUntil) {
			updates["lease_until"] = leaseUntil
		}
		if len(updates) > 0 {
			if errUpdate := tx.Model(&gate).Updates(updates).Error; errUpdate != nil {
				return errUpdate
			}
		}
		// Preserve the incumbent flag without a clear/set write on every heartbeat.
		return tx.Model(&ClusterNodeRecord{}).
			Where("COALESCE(is_master, FALSE) <> (ip = ? AND port = ? AND started_at = ?)", home.IP, home.Port, home.StartedAt).
			Update("is_master", gorm.Expr("ip = ? AND port = ? AND started_at = ?", home.IP, home.Port, home.StartedAt)).Error
	})
	trace.logResult(errTransaction)
	if errTransaction != nil {
		if ctx.Err() != nil || !retryableCoordinatorError(errTransaction) {
			c.setMaster(false)
			return errTransaction
		}
		// A lost COMMIT response is not evidence of a rollback. Never rely on
		// authority proposed by this transaction or on an old local timer alone.
		check := "not_attempted"
		if renewing && trace.rollbackRequested && renewalTimeoutOnly(errTransaction) {
			check = c.confirmMasterLease(ctx, home, previousTerm, previousUntil, trace.startedAt)
		}
		c.mu.Lock()
		if request.epoch != c.electionEpoch || generation != c.masterLease {
			c.mu.Unlock()
			return nil
		}
		remaining := time.Until(c.masterDeadline)
		retain := check == "confirmed" && c.isMaster && remaining > 0 && ctx.Err() == nil
		var changed bool
		if !retain {
			c.electionEpoch++
			changed, _ = c.updateMasterLocked(time.Time{})
			remaining = 0
		}
		c.electionFailures++
		failures, lastSuccess := c.electionFailures, c.lastElectionSuccess
		c.mu.Unlock()
		if changed {
			c.notifyMasterChanged(false)
		}
		lastSuccessAt := "never"
		if !lastSuccess.IsZero() {
			lastSuccessAt = lastSuccess.Format(time.RFC3339Nano)
		}
		log.Warnf("cluster election unavailable, retrying after the next heartbeat | consecutive_failures=%d last_success_at=%s lease_check=%s lease_retained=%t lease_remaining_ms=%.3f", failures, lastSuccessAt, check, retain, milliseconds(remaining))
		return ctx.Err()
	}
	// A crashed Home cannot send NOTIFY. Reuse the committed election read
	// on every Home, including followers, without adding a discovery poll.
	var observed HomeSet
	if c.onHomesChanged != nil {
		observed = liveHomeSet(liveNodes)
	}
	c.mu.Lock()
	if request.epoch != c.electionEpoch || ctx.Err() != nil {
		c.mu.Unlock()
		return nil
	}
	c.electionFailures = 0
	c.lastElectionSuccess = time.Now().UTC()
	homesChanged := c.initialized && observed != nil && !maps.Equal(c.observedHomes, observed)
	c.observedHomes = observed
	changed, master := c.updateMasterLocked(localDeadline)
	if master {
		c.masterTerm, c.masterLeaseUntil = term, leaseUntil
	}
	c.mu.Unlock()
	if homesChanged {
		c.onHomesChanged()
	}
	if changed {
		c.notifyMasterChanged(master)
	}
	return nil
}

// The work budget can expire alongside an unrelated error. IsLifecycleTimeout
// alone would accept a joined error if just one branch timed out.
func renewalTimeoutOnly(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if !renewalTimeoutOnly(cause) {
				return false
			}
		}
		return IsLifecycleTimeout(err)
	}
	if cause := errors.Unwrap(err); cause != nil {
		return renewalTimeoutOnly(cause)
	}
	return IsLifecycleTimeout(err)
}

// Re-read only on a failed renewal, outside the failed transaction. An
// unavailable database, a different incarnation or any lease change fails closed.
func (c *Coordinator) confirmMasterLease(ctx context.Context, home HomeIncarnationID, term int64, until, started time.Time) string {
	c.mu.RLock()
	deadline := c.masterDeadline
	active := c.isMaster && c.initialized && c.homeIncarnation == home && time.Now().Before(deadline)
	c.mu.RUnlock()
	budget := min(time.Until(deadline), masterGateWorkBudget, lifecycleTransactionBudget-time.Since(started))
	if !active || budget <= 0 {
		return "not_attempted"
	}
	checkCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	master, err := c.repo.currentMasterSnapshot(checkCtx, c.heartbeatTimeout)
	if err != nil || checkCtx.Err() != nil {
		return "unavailable"
	}
	if master == nil || !master.matches(home) || master.Term != term || !master.LeaseUntil.Equal(until) {
		return "mismatch"
	}
	return "confirmed"
}

func (c *Coordinator) heartbeatHomeIncarnation(ctx context.Context) (HomeIncarnationID, error) {
	home, initialized := c.HomeIncarnation()
	if !initialized {
		return HomeIncarnationID{}, fmt.Errorf("cluster coordinator is not initialized")
	}
	return home, c.publishHeartbeat(ctx, home)
}

func (c *Coordinator) validate() error {
	if c == nil {
		return fmt.Errorf("cluster coordinator is nil")
	}
	if c.repo == nil {
		return fmt.Errorf("cluster coordinator repository is nil")
	}
	if strings.TrimSpace(c.node.IP) == "" {
		return fmt.Errorf("cluster node ip is required")
	}
	if c.node.Port <= 0 {
		return fmt.Errorf("cluster node port must be greater than 0")
	}
	return nil
}

func cpaNodeSnapshotRetention(heartbeatTimeout time.Duration) time.Duration {
	if heartbeatTimeout <= 0 {
		heartbeatTimeout = defaultHeartbeatTimeout
	}
	return heartbeatTimeout * 6
}

func (c *Coordinator) setMaster(next bool) {
	c.mu.Lock()
	var deadline time.Time
	if next {
		deadline = time.Now().Add(c.heartbeatTimeout)
	} else {
		// Invalidate both queued requests and transactions already in flight.
		c.electionEpoch++
	}
	changed, master := c.updateMasterLocked(deadline)
	c.mu.Unlock()
	if changed {
		c.notifyMasterChanged(master)
	}
}

func (c *Coordinator) updateMasterLocked(deadline time.Time) (bool, bool) {
	next := time.Now().Before(deadline)
	c.masterDeadline = deadline
	c.masterTerm, c.masterLeaseUntil = 0, time.Time{}
	changed := !c.masterKnown || c.isMaster != next
	c.isMaster = next
	c.masterKnown = true
	c.masterLease++
	lease := c.masterLease
	if c.masterTimer != nil {
		c.masterTimer.Stop()
		c.masterTimer = nil
	}
	if next {
		c.masterTimer = time.AfterFunc(time.Until(deadline), func() {
			c.expireMasterLease(lease)
		})
	}
	return changed, next
}

func (c *Coordinator) expireMasterLease(lease uint64) {
	c.mu.Lock()
	if c.masterLease != lease || !c.isMaster {
		c.mu.Unlock()
		return
	}
	c.isMaster = false
	c.electionEpoch++
	c.masterKnown = true
	c.masterTimer = nil
	c.mu.Unlock()
	c.notifyMasterChanged(false)
}

func (c *Coordinator) notifyMasterChanged(master bool) {
	c.masterCallbackMu.Lock()
	defer c.masterCallbackMu.Unlock()

	c.mu.RLock()
	if c.isMaster != master || (master && !time.Now().Before(c.masterDeadline)) {
		c.mu.RUnlock()
		return
	}
	callback := c.onMasterChanged
	c.mu.RUnlock()
	if callback != nil {
		callback(master)
	}
}

// nodeSortKey handles a node sort key.
func nodeSortKey(node ClusterNodeRecord) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(node.IP), node.Port)
}

// generateNodeSecret generates a node secret.
func generateNodeSecret() string {
	token := make([]byte, 32)
	if _, errRead := cryptorand.Read(token); errRead == nil {
		return hex.EncodeToString(token)
	}
	fallback := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
	return hex.EncodeToString(fallback[:])
}

// nodeSecretHash handles a node secret hash.
func nodeSecretHash(secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
