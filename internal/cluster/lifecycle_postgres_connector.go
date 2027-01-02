package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Home's connector batches lifecycle limits with BEGIN. Only explicitly
// marked takeover queries are eligible for per-session prepared statements.
type lifecyclePostgresConnector struct {
	driver.Connector
	usageDeliveryPool *sql.DB
	probeTakeover     *bool
}

// Probe optional capabilities in the existing startup exchange. A restricted
// role can still use the original exclusive locks and the Exec path.
func (c lifecyclePostgresConnector) ping(ctx context.Context, pool *sql.DB) (bool, error) {
	const check = `SELECT pg_catalog.has_function_privilege('pg_catalog.pg_backend_pid()', 'EXECUTE'),
		pg_catalog.has_function_privilege('pg_catalog.pg_advisory_xact_lock(integer,integer)', 'EXECUTE')
		AND pg_catalog.has_function_privilege('pg_catalog.pg_advisory_xact_lock_shared(integer,integer)', 'EXECUTE')`
	var canInspectPID, canQueue bool
	if errCheck := pool.QueryRowContext(ctx, check, pgx.QueryExecModeExec).Scan(&canInspectPID, &canQueue); errCheck == nil {
		if c.probeTakeover != nil {
			*c.probeTakeover = canInspectPID
		}
		return canQueue, nil
	}
	return false, pool.PingContext(ctx)
}

// Close ties the isolated delivery pool to the main database/sql pool lifetime.
func (c lifecyclePostgresConnector) Close() error {
	if c.usageDeliveryPool != nil {
		return c.usageDeliveryPool.Close()
	}
	return nil
}

func (c lifecyclePostgresConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, errConnect := c.Connector.Connect(ctx)
	if errConnect != nil {
		return nil, errConnect
	}
	pgxConn, ok := conn.(*stdlib.Conn)
	if !ok {
		errClose := conn.Close()
		return nil, fmt.Errorf("lifecycle connector requires pgx stdlib connection, got %T (close error: %v)", conn, errClose)
	}
	return &lifecyclePostgresConn{Conn: pgxConn, probeTakeover: c.probeTakeover}, nil
}

type lifecyclePostgresConn struct {
	*stdlib.Conn
	probeTakeover *bool
	retire        bool
}

func (c *lifecyclePostgresConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	state, ok := ctx.Value(lifecycleTransactionKey{}).(*lifecycleTransactionState)
	if !ok {
		return c.Conn.BeginTx(ctx, opts)
	}
	if c.Conn.Conn().IsClosed() {
		return nil, driver.ErrBadConn
	}
	// Keep pgx stdlib's isolation/read-only mapping. BeginQuery overrides all
	// pgx TxOptions, so transaction modes must be part of the SQL itself.
	begin := "begin"
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelDefault:
	case sql.LevelReadUncommitted:
		begin += " isolation level read uncommitted"
	case sql.LevelReadCommitted:
		begin += " isolation level read committed"
	case sql.LevelRepeatableRead, sql.LevelSnapshot:
		begin += " isolation level repeatable read"
	case sql.LevelSerializable:
		begin += " isolation level serializable"
	default:
		return nil, fmt.Errorf("unsupported isolation: %v", opts.Isolation)
	}
	if opts.ReadOnly {
		begin += " read only"
	}
	// pgx sends these statements in one simple-protocol Query and closes
	// the connection if any part of BEGIN fails.
	limits := lifecycleTimeoutSQL
	if state.membership {
		limits = membershipTimeoutSQL
	}
	// A transaction pooler may advertise a different backend key and switch
	// servers between calls. Only cache on a matching session. The last
	// command tag returns the probe result without a separate exchange.
	startup, _ := ctx.Value(postgresTransactionStartupKey{}).(*postgresTransactionStartup)
	probe := c.probeTakeover != nil && *c.probeTakeover && startup != nil && startup.takeover
	if probe {
		limits += fmt.Sprintf("; SELECT 1 WHERE pg_catalog.pg_backend_pid() = %d", c.Conn.Conn().PgConn().PID())
	}
	tx, errBegin := c.Conn.Conn().BeginTx(ctx, pgx.TxOptions{BeginQuery: begin + "; " + limits})
	if errBegin != nil {
		return nil, errBegin
	}
	if probe {
		c.probeTakeover = nil
		if startup.backendMatched {
			c.Conn.Conn().PgConn().CustomData()[takeoverPlansKey] = &takeoverPlans{}
		}
	}
	state.configured = true
	return lifecyclePostgresTx{ctx: ctx, tx: tx}, nil
}

// lifecyclePostgresTx adapts pgx completion to database/sql, which still owns
// cancellation rollback, connection release, and the transaction's lifetime.
type lifecyclePostgresTx struct {
	ctx context.Context
	tx  pgx.Tx
}

func (tx lifecyclePostgresTx) Commit() error   { return tx.tx.Commit(tx.ctx) }
func (tx lifecyclePostgresTx) Rollback() error { return tx.tx.Rollback(tx.ctx) }
