package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	lifecycleTransactionBudget = 5 * time.Second
	lifecycleLockTimeout       = time.Second

	// PostgreSQL SQLSTATE codes raised when a bounded lifecycle wait expires.
	postgresLockNotAvailable       = "55P03"
	postgresQueryCanceled          = "57014"
	postgresIdleTransactionTimeout = "25P03"
	postgresTransactionTimeout     = "25P04"
)

// current_setting includes units (for example, 100ms or 1min). Convert to
// milliseconds directly instead of enumerating PostgreSQL's configuration catalog.
// Zero disables a timeout, so treat it as unbounded before applying our limit.
const lifecycleLimitsSQL = `SELECT set_config(name,
	LEAST(NULLIF(EXTRACT(EPOCH FROM current_setting(name)::interval) * 1000, 0), budget)::bigint::text, true)
	FROM (VALUES ('lock_timeout', %[1]d), ('statement_timeout', %[2]d),
		('idle_in_transaction_session_timeout', %[2]d)) AS limits(name, budget)`

var lifecycleTimeoutSQL = fmt.Sprintf(lifecycleLimitsSQL, lifecycleLockTimeout.Milliseconds(), lifecycleTransactionBudget.Milliseconds())

// Keep stalls on the membership and activation rows shorter than a normal
// lifecycle lock wait. These are per-statement and idle limits, not a new
// end-to-end deadline for large recovery sets.
const (
	membershipLockBudget   = 300 * time.Millisecond
	membershipStallBudget  = 500 * time.Millisecond
	subscriptionWorkBudget = 750 * time.Millisecond
)

var membershipTimeoutSQL = fmt.Sprintf(lifecycleLimitsSQL, membershipLockBudget.Milliseconds(), membershipStallBudget.Milliseconds())

type lifecycleTransactionKey struct{}
type lifecycleTransactionState struct {
	configured bool
	membership bool
}

// Apply tighter limits only to a new lifecycle BEGIN. A nested savepoint
// must not change the enclosing transaction's timeout policy.
func membershipTransactionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(contextOrBackground(ctx), lifecycleTransactionBudget)
	return context.WithValue(ctx, lifecycleTransactionKey{}, &lifecycleTransactionState{membership: true}), cancel
}

// lifecycleTransactionContext gives each operation its own budget and BEGIN marker.
// A fresh marker also lets nested transactions configure their own savepoint scope.
func lifecycleTransactionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return lifecycleContextWithTimeout(ctx, lifecycleTransactionBudget)
}

// GORM only applies its default transaction timeout if the context has no
// deadline. Preserve a shorter default when installing our own budget.
func lifecycleContextWithTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 || timeout > lifecycleTransactionBudget {
		timeout = lifecycleTransactionBudget
	}
	ctx, cancel := context.WithTimeout(contextOrBackground(ctx), timeout)
	return context.WithValue(ctx, lifecycleTransactionKey{}, &lifecycleTransactionState{}), cancel
}

// runLifecycleTransaction bounds writers of the Home identity and gate rows,
// including startup and retirement. Use tx.Statement.Context for nested calls.
func runLifecycleTransaction(ctx context.Context, db *gorm.DB, operation string, fn func(*gorm.DB) error) error {
	ctx = contextOrBackground(ctx)
	if db.Dialector.Name() == "postgres" {
		var cancel context.CancelFunc
		ctx, cancel = lifecycleContextWithTimeout(ctx, db.DefaultTransactionTimeout)
		defer cancel()
	}
	errTransaction := observeClusterTransaction(ctx, db, operation, func(tx *gorm.DB) error {
		if errConfigure := configureLifecycleTransaction(tx); errConfigure != nil {
			return errConfigure
		}
		return fn(tx)
	})
	if errTransaction != nil && ctx.Err() != nil {
		// GORM can lose the cancellation cause when reporting a rollback failure.
		return errors.Join(errTransaction, ctx.Err())
	}
	return errTransaction
}

// configureLifecycleTransaction bounds server-side waits without changing pooled session defaults.
// Home's PostgreSQL connector sends these settings with BEGIN. Nested transactions and
// externally supplied pools retain the separate statement when no batched BEGIN ran.
// The idle limit releases locks even if the client disappears between statements.
func configureLifecycleTransaction(tx *gorm.DB) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	if state, ok := tx.Statement.Context.Value(lifecycleTransactionKey{}).(*lifecycleTransactionState); ok && state.configured {
		return nil
	}
	return tx.Exec(lifecycleTimeoutSQL).Error
}

// IsLifecycleTimeout reports whether a lifecycle operation exhausted its bounded database
// wait instead of reaching a verdict about the membership or Home. It is meant for the
// error of a single operation: a joined error matches as soon as any branch timed out.
func IsLifecycleTimeout(err error) bool {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		switch pgError.Code {
		case postgresLockNotAvailable, postgresQueryCanceled, postgresIdleTransactionTimeout, postgresTransactionTimeout:
			return true
		}
	}
	return errors.Is(err, context.DeadlineExceeded)
}
