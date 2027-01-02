package cluster

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const homeWritePoolKey = "cluster:home_write_pool"

// Keep the capability with the pool. GORM copies each statement setting
// when cloning a session, including for unrelated queries.
type postgresHomePool struct {
	pool     *sql.DB
	canQueue bool
}

func homePoolSettings(db *gorm.DB) postgresHomePool {
	value, _ := db.Get(homeWritePoolKey)
	settings, _ := value.(postgresHomePool)
	return settings
}

// Never borrow another connection for a pinned session, outer transaction or
// custom pool. Only Open's lifecycle connector supports the raw batch below.
func postgresHomeWritePool(db *gorm.DB) *sql.DB {
	pool, ok := db.Statement.ConnPool.(*sql.DB)
	if !ok || db.DryRun || db.Error != nil || db.Dialector.Name() != "postgres" {
		return nil
	}
	if homePoolSettings(db).pool != pool {
		return nil
	}
	return pool
}

const updateHomeClientCountSQL = `UPDATE cluster SET client_count = $4
WHERE ip = $1 AND port = $2 AND started_at = $3`

// Lock the exact process before sampling time or touching cluster. A newer
// address owner rejects the upsert; with no RETURNING row, the old process
// cannot advance its heartbeat either. Neither write changes is_master.
const publishHomeHeartbeatSQL = `WITH locked AS (
	SELECT home_ip, home_port, started_at, state FROM home_process_incarnation
	WHERE home_ip = $1 AND home_port = $2 AND started_at = $3 FOR NO KEY UPDATE
), checked AS (
	SELECT l.*, clock_timestamp() AS locked_at
	FROM (VALUES (1)) AS anchor(n) LEFT JOIN locked l ON true
), published AS (
	INSERT INTO cluster (ip, port, started_at, client_count, secret_hash, last_seen_at, is_master)
	SELECT home_ip, home_port, started_at, $4, $5, locked_at, false FROM checked WHERE state = $6
	ON CONFLICT (ip, port) DO UPDATE SET started_at = excluded.started_at,
		client_count = excluded.client_count, secret_hash = excluded.secret_hash, last_seen_at = excluded.last_seen_at
	WHERE cluster.started_at IS NULL OR cluster.started_at <= excluded.started_at
	RETURNING last_seen_at
), refreshed AS (
	UPDATE home_process_incarnation h SET last_seen_at = p.last_seen_at FROM published p
	WHERE h.home_ip = $1 AND h.home_port = $2 AND h.started_at = $3 RETURNING true AS updated
)
SELECT c.state, coalesce(r.updated, false),
	(extract(epoch FROM c.locked_at - statement_timestamp()) * 1000000)::bigint,
	(extract(epoch FROM clock_timestamp() - c.locked_at) * 1000000)::bigint
FROM checked c LEFT JOIN refreshed r ON true`

// A nil secretHash updates only the count. One extended-protocol Sync commits
// the settings and business statement together, without waiting for Home to
// receive a response and send COMMIT. Never replay an ambiguous batch.
func writeHomeNodePostgres(ctx context.Context, db *gorm.DB, pool *sql.DB, home HomeIncarnationID, clientCount int, secretHash *string) error {
	trace := gateTransactionTrace{operation: "home_client_count"}
	var verdict func([][][]byte) error
	query := updateHomeClientCountSQL
	args := [][]byte{[]byte(strings.TrimSpace(home.IP)), []byte(strconv.Itoa(home.Port)),
		[]byte(home.StartedAt.UTC().Format(time.RFC3339Nano)), []byte(strconv.Itoa(clientCount))}
	if secretHash != nil {
		trace.operation = "home_heartbeat"
		trace.homeLock.wait, trace.heartbeatDB = stageUnavailable, stageUnavailable
		query = publishHomeHeartbeatSQL
		args = append(args, []byte(*secretHash), []byte(HomeIncarnationActive))
		verdict = trace.homeHeartbeatVerdict
	}
	return trace.runLifecycleBatch(ctx, db, pool, lifecycleTimeoutSQL, query, args, verdict)
}

// Send both statements and Sync before reading any response. The verdict
// interprets a committed result; a lost reply must never cause a batch replay.
func (trace *gateTransactionTrace) runLifecycleBatch(ctx context.Context, db *gorm.DB, pool *sql.DB, limits, query string, args [][]byte, verdict func([][][]byte) error) (err error) {
	ctx, cancel := lifecycleContextWithTimeout(ctx, db.DefaultTransactionTimeout)
	defer cancel()
	trace.Interface, trace.startedAt, trace.connectionSource = db.Logger, time.Now(), "pool"
	trace.batchDuration, trace.beginDuration = stageUnavailable, stageUnavailable
	trace.commitDuration, trace.rollbackDuration = stageUnavailable, stageUnavailable
	trace.pool = pool
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}
		trace.logResult(err)
	}()
	var batch pgconn.Batch
	batch.ExecParams(limits, nil, nil, nil, nil)
	batch.ExecParams(query, args, nil, nil, nil)
	startup := postgresTransactionStartup{nowFunc: time.Now}
	start := time.Now()
	conn, errConn := pool.Conn(context.WithValue(ctx, postgresTransactionStartupKey{}, &startup))
	trace.connectionAcquire = time.Since(start)
	trace.connectDuration = startup.connectDuration
	if errConn != nil {
		return errConn
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			log.Errorf("release lifecycle batch connection: %v", errClose)
		}
	}()
	var results []*pgconn.Result
	start = time.Now()
	err = conn.Raw(func(raw any) error {
		client, ok := raw.(*lifecyclePostgresConn)
		if !ok {
			return errors.New("unexpected lifecycle batch connector")
		}
		pg := client.Conn.Conn().PgConn()
		trace.backendPID = pg.PID()
		if pg.TxStatus() != 'I' {
			return errors.New("lifecycle batch requires an idle connection")
		}
		var errBatch error
		results, errBatch = pg.ExecBatch(ctx, &batch).ReadAll()
		return errBatch
	})
	trace.batchDuration = time.Since(start)
	trace.Trace(ctx, start, func() (string, int64) {
		if len(results) != 2 {
			return query, -1
		}
		return query, results[1].CommandTag.RowsAffected()
	}, err)
	if err != nil {
		return err
	}
	if len(results) != 2 {
		return errors.New("incomplete lifecycle batch")
	}
	if verdict != nil {
		return verdict(results[1].Rows)
	}
	return nil
}

func (t *gateTransactionTrace) homeHeartbeatVerdict(rows [][][]byte) error {
	if len(rows) != 1 || len(rows[0]) != 4 {
		return errors.New("Home heartbeat returned no unique verdict")
	}
	row := rows[0]
	wait, errWait := strconv.ParseInt(string(row[2]), 10, 64)
	held, errHeld := strconv.ParseInt(string(row[3]), 10, 64)
	if errWait == nil && errHeld == nil && wait >= 0 && held >= 0 {
		t.homeLock.wait = time.Duration(wait) * time.Microsecond
		t.heartbeatDB = time.Duration(wait+held) * time.Microsecond
		if row[0] != nil {
			t.homeLock.serverHeld = time.Duration(held) * time.Microsecond
		}
	}
	switch {
	case row[0] == nil:
		return ErrHomeIncarnationNotFound
	case string(row[0]) == HomeIncarnationFenced:
		return ErrHomeIncarnationFenced
	case string(row[0]) != HomeIncarnationActive || string(row[1]) != "t":
		return ErrHomeIncarnationInactive
	}
	return nil
}
