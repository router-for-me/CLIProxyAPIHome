package cluster

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type postgresTransactionStartupKey struct{}
type postgresTransactionBeginKey struct{}

type postgresTransactionStartup struct {
	nowFunc         func() time.Time
	beginDuration   time.Duration
	connectStarted  time.Time
	connectDuration time.Duration
	backendPID      uint32
	observed        bool
}

// postgresTransactionTracer observes connections and driver BEGIN statements
// carrying our startup context, without recording SQL or changing driver behavior.
type postgresTransactionTracer struct{}

func (postgresTransactionTracer) TraceConnectStart(ctx context.Context, _ pgx.TraceConnectStartData) context.Context {
	if startup, ok := ctx.Value(postgresTransactionStartupKey{}).(*postgresTransactionStartup); ok {
		startup.observed = true
		startup.connectStarted = startup.nowFunc()
	}
	return ctx
}

func (postgresTransactionTracer) TraceConnectEnd(ctx context.Context, _ pgx.TraceConnectEndData) {
	if startup, ok := ctx.Value(postgresTransactionStartupKey{}).(*postgresTransactionStartup); ok && !startup.connectStarted.IsZero() {
		startup.connectDuration += startup.nowFunc().Sub(startup.connectStarted)
		startup.connectStarted = time.Time{}
	}
}

func (postgresTransactionTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	startup, ok := ctx.Value(postgresTransactionStartupKey{}).(*postgresTransactionStartup)
	if !ok || (data.SQL != "begin" && !strings.HasPrefix(data.SQL, "begin ") && !strings.HasPrefix(data.SQL, "begin;")) {
		return ctx
	}
	if conn != nil {
		startup.backendPID = conn.PgConn().PID()
	}
	return context.WithValue(ctx, postgresTransactionBeginKey{}, startup.nowFunc())
}

func (postgresTransactionTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	started, ok := ctx.Value(postgresTransactionBeginKey{}).(time.Time)
	if !ok {
		return
	}
	startup := ctx.Value(postgresTransactionStartupKey{}).(*postgresTransactionStartup)
	startup.beginDuration += startup.nowFunc().Sub(started)
	startup.observed = true
}
