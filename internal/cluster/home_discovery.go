package cluster

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	log "github.com/sirupsen/logrus"
)

const homeDiscoveryChannel = "cliproxy_home_nodes"

// HomeSet identifies live processes independently of heartbeat time, load and
// ordering. A new process at an existing address is a membership change.
type HomeSet map[HomeIncarnationID]struct{}

func liveHomeSet(nodes []ClusterNodeRecord) HomeSet {
	homes := make(HomeSet, len(nodes))
	for _, node := range nodes {
		if node.Port > 0 {
			id := node.incarnation()
			id.StartedAt = id.StartedAt.UTC()
			homes[id] = struct{}{}
		}
	}
	return homes
}

// AnnounceReady wakes peers once this Home can accept CPA connections.
func (c *Coordinator) AnnounceReady(ctx context.Context) {
	if home, ok := c.HomeIncarnation(); ok {
		c.coordination.notifyHomeChange(ctx, home)
	}
}

// Notify only for an incarnation that published this address. Failed binds
// and displaced processes cannot announce changes on behalf of a successor.
// Keep the hint outside the critical retirement/fencing transaction.
func (r *Repository) notifyHomeChange(ctx context.Context, home HomeIncarnationID) {
	if r.DialectName() != "postgres" {
		return
	}
	ctx, cancel := lifecycleContextWithTimeout(ctx, r.db.DefaultTransactionTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	const notify = "SELECT pg_notify(?, '') FROM cluster WHERE ip = ? AND port = ? AND started_at = ?"
	if errNotify := r.db.WithContext(ctx).Exec(notify, homeDiscoveryChannel, home.IP, home.Port, home.StartedAt).Error; errNotify != nil {
		log.Warn("Home discovery notification failed, periodic discovery remains active")
	}
}

// WatchHomeChanges owns one dedicated PostgreSQL session. LISTEN is session
// state and must never occupy a slot in the lifecycle or delivery pool.
func (cfg PGSQLConfig) WatchHomeChanges(ctx context.Context, refresh func()) {
	if refresh == nil {
		return
	}
	ctx = contextOrBackground(ctx)
	dsn, errDSN := cfg.DSN()
	if errDSN != nil {
		log.Warn("Home discovery listener unavailable, periodic discovery remains active")
		return
	}
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		listenHomeChanges(ctx, dsn, refresh)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= 30*time.Second {
			delay = time.Second
		}
		// Connection errors can contain connection parameters.
		log.WithField("retry_in", delay).Warn("Home discovery listener disconnected")
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, 30*time.Second)
		}
	}
}

func listenHomeChanges(ctx context.Context, dsn string, refresh func()) {
	conn, errConnect := pgx.Connect(ctx, dsn)
	if errConnect != nil {
		return
	}
	defer func() {
		if errClose := conn.Close(ctx); errClose != nil && ctx.Err() == nil {
			log.Warn("Failed to close Home discovery listener")
		}
	}()
	if _, errListen := conn.Exec(ctx, "LISTEN "+homeDiscoveryChannel); errListen != nil {
		return
	}
	// Refresh after LISTEN commits to cover changes missed during reconnect.
	refresh()
	for ctx.Err() == nil {
		if _, errWait := conn.WaitForNotification(ctx); errWait != nil {
			return
		}
		// Only the database snapshot determines which addresses are eligible.
		refresh()
	}
}
