package cluster

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	log "github.com/sirupsen/logrus"
)

// Only takeoverQuery adds this leading driver argument. Ordinary queries,
// including explicit QueryExecModeExec calls, always pass through to pgx.
type takeoverQueryMarker struct{}

const takeoverPlansKey = "cluster:takeover_plans"

// Only the three fixed takeover statements can enter this cache.
// Each instance belongs to a single physical connection.
type takeoverPlans struct {
	gate, locks, write *pgconn.StatementDescription
}

func resetTakeoverPlans(conn *pgconn.PgConn, tag string) {
	data := conn.CustomData()
	if plans, ok := data[takeoverPlansKey].(*takeoverPlans); ok {
		if tag == "DEALLOCATE" {
			// The tag does not say which statement was removed. Keep using
			// Exec on this connection instead of colliding with surviving names.
			delete(data, takeoverPlansKey)
		} else {
			*plans = takeoverPlans{}
		}
	}
}

// database/sql checks this after transaction completion, never between
// statements. A failed takeover must reach rollback without an automatic retry.
func (c *lifecyclePostgresConn) IsValid() bool { return !c.retire }

func (c *lifecyclePostgresConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if len(args) == 0 || args[0].Value != (takeoverQueryMarker{}) {
		return c.Conn.QueryContext(ctx, query, args)
	}
	if plans, ok := c.Conn.Conn().PgConn().CustomData()[takeoverPlansKey].(*takeoverPlans); ok {
		switch query {
		case takeoverGateSQL, serialTakeoverGateSQL:
			if plans.gate == nil || plans.gate.SQL == query {
				return c.runTakeover(ctx, "home_takeover_gate_v1", query, &plans.gate, args[1:])
			}
		case lockTakeoverRowsSQL, serialTakeoverRowsSQL:
			if plans.locks == nil || plans.locks.SQL == query {
				return c.runTakeover(ctx, "home_takeover_locks_v1", query, &plans.locks, args[1:])
			}
		case takeoverMembershipSQL:
			return c.runTakeover(ctx, "home_takeover_write_v1", query, &plans.write, args[1:])
		}
	}
	args[0].Value = pgx.QueryExecModeExec
	return c.Conn.QueryContext(ctx, query, args)
}

func (c *lifecyclePostgresConn) runTakeover(ctx context.Context, name, query string, slot **pgconn.StatementDescription, args []driver.NamedValue) (driver.Rows, error) {
	conn := c.Conn.Conn()
	if conn.IsClosed() {
		return nil, driver.ErrBadConn
	}
	values := make([]any, len(args))
	for i := range args {
		values[i] = args[i].Value
	}
	var params pgx.ExtendedQueryBuilder
	if errBuild := params.Build(conn.TypeMap(), *slot, values); errBuild != nil {
		return nil, errBuild
	}
	var res *pgconn.Result
	var errQuery error
	if *slot == nil {
		res, errQuery = prepareAndExecute(ctx, conn.PgConn(), name, query, slot, &params)
	} else {
		res = conn.PgConn().ExecStatement(ctx, *slot, params.ParamValues, params.ParamFormats, params.ResultFormats).Read()
		errQuery = res.Err
	}
	if errQuery != nil {
		// Do not reissue a failed statement. Retire invalid session state at pool return.
		var pgErr *pgconn.PgError
		if *slot == nil || (errors.As(errQuery, &pgErr) && (pgErr.Code == "26000" || pgErr.Code == "42P05" || pgErr.Code == "0A000")) {
			c.retire = true
		}
		return nil, errQuery
	}
	if len(res.Rows) > 1 {
		return nil, errors.New("takeover query returned multiple rows")
	}
	return &takeoverRows{result: res, fields: (*slot).Fields, types: conn.TypeMap()}, nil
}

// Describe and bind the new statement before the first Sync. No input OIDs
// are needed for the first call because the parameters are text-encoded.
func prepareAndExecute(ctx context.Context, conn *pgconn.PgConn, name, query string, slot **pgconn.StatementDescription, params *pgx.ExtendedQueryBuilder) (res *pgconn.Result, err error) {
	pipe := conn.StartPipeline(ctx)
	defer func() {
		if errClose := pipe.Close(); errClose != nil {
			log.Debug("membership takeover pipeline close failed")
			err = errors.Join(err, errClose)
		}
	}()
	pipe.SendPrepare(name, query, nil)
	pipe.SendQueryPrepared(name, params.ParamValues, params.ParamFormats, nil)
	if errSync := pipe.Sync(); errSync != nil {
		return nil, errSync
	}
	desc, errDesc := pipe.GetResults()
	if errDesc != nil {
		return nil, errDesc
	}
	sd, ok := desc.(*pgconn.StatementDescription)
	if !ok {
		return nil, fmt.Errorf("unexpected prepared statement result %T", desc)
	}
	sd.Name, sd.SQL = name, query
	*slot = sd
	result, errResult := pipe.GetResults()
	if errResult != nil {
		return nil, errResult
	}
	reader, ok := result.(*pgconn.ResultReader)
	if !ok {
		return nil, fmt.Errorf("unexpected prepared query result %T", result)
	}
	res = reader.Read()
	return res, res.Err
}

// All three queries return at most one row. Drain the driver before exposing it
// to database/sql so error handling stays in the explicit GORM transaction.
type takeoverRows struct {
	result *pgconn.Result
	fields []pgconn.FieldDescription
	types  *pgtype.Map
}

func (r *takeoverRows) Columns() []string {
	names := make([]string, len(r.fields))
	for i := range r.fields {
		names[i] = r.fields[i].Name
	}
	return names
}

func (r *takeoverRows) Close() error { return nil }

func (r *takeoverRows) Next(dest []driver.Value) error {
	if len(r.result.Rows) == 0 {
		return io.EOF
	}
	row := r.result.Rows[0]
	r.result.Rows = nil
	if len(row) != len(dest) || len(row) != len(r.result.FieldDescriptions) {
		return errors.New("unexpected takeover row width")
	}
	for i, fd := range r.result.FieldDescriptions {
		typ, ok := r.types.TypeForOID(fd.DataTypeOID)
		if !ok {
			return fmt.Errorf("unknown takeover field OID %d", fd.DataTypeOID)
		}
		v, errDecode := typ.Codec.DecodeDatabaseSQLValue(r.types, fd.DataTypeOID, fd.Format, row[i])
		if errDecode != nil {
			return errDecode
		}
		dest[i] = v
	}
	return nil
}
