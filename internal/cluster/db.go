package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
	log "github.com/sirupsen/logrus"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	migrationAdvisoryLockKey                  int64 = 749327842680272315
	usageCacheReadBackfillAdvisoryLockKey     int64 = 749327842680272316
	usageDerivedColumnBackfillAdvisoryLockKey int64 = 749327842680272317
	usageCacheReadBackfillBatchSize                 = 500
	usageDerivedColumnBackfillBatchSize             = 100
	usageCacheReadBackfillStateKey                  = "internal:migration:usage-cache-read:v1"
	usageDerivedColumnBackfillStateKey              = "internal:migration:usage-derived-columns:v1"
	sqliteReadPoolKey                               = "home_sqlite_read_pool"
	sqliteReadPoolMaxOpenConns                      = 4
	sqliteReadPoolMaxIdleConns                      = 4
)

// ReadDB returns the dedicated read-only SQLite handle attached to db when
// available, or falls back to db for PostgreSQL, in-memory SQLite, and active
// transactions.
func ReadDB(db *gorm.DB) *gorm.DB {
	if db == nil {
		return nil
	}
	if db.Statement != nil {
		if _, inTx := db.Statement.ConnPool.(gorm.TxCommitter); inTx {
			return db
		}
	}
	configured, ok := db.Get(sqliteReadPoolKey)
	if !ok {
		return db
	}
	readDB, ok := configured.(*gorm.DB)
	if !ok || readDB == nil {
		return db
	}
	return readDB
}

// CloseDB closes the dedicated read pool (when distinct from db) and then the
// primary database pool, joining any errors encountered.
func CloseDB(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	var errClose error
	var readSQLDB *sql.DB
	if readDB := ReadDB(db); readDB != nil && readDB != db {
		var errReadDB error
		readSQLDB, errReadDB = readDB.DB()
		if errReadDB != nil {
			errClose = errors.Join(errClose, fmt.Errorf("get sqlite read sql db: %w", errReadDB))
		}
	}
	writeSQLDB, errWriteDB := db.DB()
	if errWriteDB != nil {
		errClose = errors.Join(errClose, fmt.Errorf("get sql db: %w", errWriteDB))
	}
	if readSQLDB != nil && readSQLDB != writeSQLDB {
		if errReadClose := readSQLDB.Close(); errReadClose != nil {
			errClose = errors.Join(errClose, fmt.Errorf("close sqlite read sql db: %w", errReadClose))
		}
	}
	if writeSQLDB != nil {
		if errWriteClose := writeSQLDB.Close(); errWriteClose != nil {
			errClose = errors.Join(errClose, fmt.Errorf("close sql db: %w", errWriteClose))
		}
	}
	return errClose
}

func isSQLiteMemoryPath(path string) bool {
	trimmed := strings.TrimSpace(path)
	if strings.EqualFold(trimmed, ":memory:") {
		return true
	}
	if idx := strings.IndexByte(trimmed, '?'); idx >= 0 {
		query := trimmed[idx+1:]
		if values, errParse := url.ParseQuery(query); errParse == nil {
			return strings.EqualFold(values.Get("mode"), "memory")
		}
		return strings.Contains(strings.ToLower(query), "mode=memory")
	}
	return false
}

// sqliteReadOnlyDSN configures query_only and busy_timeout via DSN parameters so
// every connection opened by the read pool enforces them, not just the first.
func sqliteReadOnlyDSN(path string) string {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + "_pragma=busy_timeout(30000)&_pragma=query_only(1)"
}

func openSQLiteReadPool(ctx context.Context, writeDB *gorm.DB, path string) (*gorm.DB, error) {
	readSQLDB, errOpen := sql.Open(sqlite.DriverName, sqliteReadOnlyDSN(path))
	if errOpen != nil {
		return nil, errOpen
	}
	readSQLDB.SetMaxOpenConns(sqliteReadPoolMaxOpenConns)
	readSQLDB.SetMaxIdleConns(sqliteReadPoolMaxIdleConns)
	if errPing := readSQLDB.PingContext(ctx); errPing != nil {
		if errClose := readSQLDB.Close(); errClose != nil {
			return nil, fmt.Errorf("ping sqlite read pool: %w; close sqlite read sql db: %v", errPing, errClose)
		}
		return nil, errPing
	}
	// Share the write handle's Config (including GORM callbacks and logger)
	// while pinning this handle's ConnPool to the dedicated query_only pool.
	readDB := writeDB.Session(&gorm.Session{NewDB: true, Context: context.Background()})
	readDB.Config.ConnPool = readSQLDB
	readDB.Statement.ConnPool = readSQLDB
	return readDB, nil
}

// Open opens the resource.
func Open(ctx context.Context, cfg PGSQLConfig) (*gorm.DB, error) {
	// Keep validation before state changes so failures leave existing data intact.
	if ctx == nil {
		ctx = context.Background()
	}

	dsn, errDSN := cfg.DSN()
	if errDSN != nil {
		return nil, errDSN
	}

	pgConfig, errParseConfig := pgx.ParseConfig(dsn)
	if errParseConfig != nil {
		return nil, errParseConfig
	}
	pgConfig.Tracer = postgresTransactionTracer{}
	// Preserve gorm.io/driver/postgres's timezone and timestamp scan settings
	// when supplying a pgx pool with a tracer instead of its default pool.
	var options []stdlib.OptionOpenDB
	if timezone := regexp.MustCompile(`(time_zone|TimeZone|timezone)=(.*?)($|&| )`).FindStringSubmatch(dsn); len(timezone) > 2 {
		pgConfig.RuntimeParams["timezone"] = timezone[2]
		options = append(options, stdlib.OptionAfterConnect(func(_ context.Context, conn *pgx.Conn) error {
			location, errLoadLocation := time.LoadLocation(timezone[2])
			if errLoadLocation != nil {
				return errLoadLocation
			}
			conn.TypeMap().RegisterType(&pgtype.Type{
				Name: "timestamp", OID: pgtype.TimestampOID,
				Codec: &pgtype.TimestampCodec{ScanLocation: location},
			})
			return nil
		}))
	}
	connector := &lifecyclePostgresConnector{Connector: stdlib.GetConnector(*pgConfig, options...)}
	sqlDB := sql.OpenDB(connector)
	sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	if cfg.MaxIdleConns != nil {
		sqlDB.SetMaxIdleConns(*cfg.MaxIdleConns)
	}
	db, errOpen := gorm.Open(postgres.New(postgres.Config{DSN: dsn, Conn: sqlDB}), databaseGORMConfig(cfg.SlowQueryThreshold))
	if errOpen != nil {
		if errClose := sqlDB.Close(); errClose != nil {
			return nil, fmt.Errorf("open postgres: %w; close sql db: %v", errOpen, errClose)
		}
		return nil, errOpen
	}
	if errPing := sqlDB.PingContext(ctx); errPing != nil {
		if errClose := sqlDB.Close(); errClose != nil {
			return nil, fmt.Errorf("ping postgres: %w; close sql db: %v", errPing, errClose)
		}
		return nil, errPing
	}

	// Delivery transactions must not reserve connections from the pool used by
	// plugin callbacks. Keep their separate capacity bounded and lazy, even when
	// the ordinary pool is unlimited. Both pools share connection configuration.
	deliveryPool := sql.OpenDB(lifecyclePostgresConnector{Connector: connector.Connector})
	deliveryLimit := maxUsageDeliveryConnections
	if cfg.MaxOpenConns > 0 && cfg.MaxOpenConns < deliveryLimit {
		deliveryLimit = cfg.MaxOpenConns
	}
	deliveryPool.SetMaxOpenConns(deliveryLimit)
	deliveryPool.SetMaxIdleConns(1)
	connector.usageDeliveryPool = deliveryPool
	deliveryConfig := databaseGORMConfig(cfg.SlowQueryThreshold)
	deliveryConfig.DisableAutomaticPing = true
	deliveryDB, errDelivery := gorm.Open(postgres.New(postgres.Config{DSN: dsn, Conn: deliveryPool}), deliveryConfig)
	if errDelivery != nil {
		if errClose := sqlDB.Close(); errClose != nil {
			return nil, fmt.Errorf("open usage delivery database: %w; close sql db: %v", errDelivery, errClose)
		}
		return nil, errDelivery
	}
	return db.Set(homeWritePoolKey, sqlDB).Set(usageDeliveryStoreKey, &postgresUsageDeliveryStore{
		db: deliveryDB, admission: make(chan struct{}, deliveryLimit),
	}).Session(&gorm.Session{}), nil
}

// OpenSQLite opens a SQLite database.
func OpenSQLite(ctx context.Context, path string, configuredSlowQueryThreshold ...time.Duration) (*gorm.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	slowQueryThreshold := defaultDatabaseSlowQueryThreshold
	if len(configuredSlowQueryThreshold) > 0 {
		slowQueryThreshold = configuredSlowQueryThreshold[0]
	}
	path = strings.TrimSpace(path)
	if path == "" {
		path = "home.db"
	}
	db, errOpen := gorm.Open(sqlite.Open(path), databaseGORMConfig(slowQueryThreshold))
	if errOpen != nil {
		return nil, errOpen
	}
	sqlDB, errDB := db.DB()
	if errDB != nil {
		return nil, errDB
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	if errPragma := db.Exec("PRAGMA journal_mode=WAL").Error; errPragma != nil {
		if errClose := sqlDB.Close(); errClose != nil {
			return nil, fmt.Errorf("configure sqlite journal mode: %w; close sql db: %v", errPragma, errClose)
		}
		return nil, errPragma
	}
	if errPragma := db.Exec("PRAGMA busy_timeout=30000").Error; errPragma != nil {
		if errClose := sqlDB.Close(); errClose != nil {
			return nil, fmt.Errorf("configure sqlite busy timeout: %w; close sql db: %v", errPragma, errClose)
		}
		return nil, errPragma
	}
	if errPragma := db.Exec("PRAGMA synchronous=NORMAL").Error; errPragma != nil {
		if errClose := sqlDB.Close(); errClose != nil {
			return nil, fmt.Errorf("configure sqlite synchronous mode: %w; close sql db: %v", errPragma, errClose)
		}
		return nil, errPragma
	}
	if errPing := sqlDB.PingContext(ctx); errPing != nil {
		if errClose := sqlDB.Close(); errClose != nil {
			return nil, fmt.Errorf("ping sqlite: %w; close sql db: %v", errPing, errClose)
		}
		return nil, errPing
	}
	if !isSQLiteMemoryPath(path) {
		var journalMode string
		if errMode := db.Raw("PRAGMA journal_mode").Scan(&journalMode).Error; errMode != nil {
			if errClose := sqlDB.Close(); errClose != nil {
				return nil, fmt.Errorf("read sqlite journal mode: %w; close sql db: %v", errMode, errClose)
			}
			return nil, errMode
		}
		if strings.EqualFold(strings.TrimSpace(journalMode), "wal") {
			readDB, errRead := openSQLiteReadPool(ctx, db, path)
			if errRead != nil {
				if errClose := sqlDB.Close(); errClose != nil {
					return nil, fmt.Errorf("open sqlite read pool: %w; close sql db: %v", errRead, errClose)
				}
				return nil, errRead
			}
			return db.Set(sqliteReadPoolKey, readDB).Session(&gorm.Session{}), nil
		}
	}
	return db, nil
}

// ClientAddr handles a client addr.
func ClientAddr(ctx context.Context, db *gorm.DB) (string, error) {
	return clientAddr(ctx, db)
}

// AutoMigrate handles an auto migrate.
func AutoMigrate(db *gorm.DB) error {
	return AutoMigrateContext(context.Background(), db)
}

// AutoMigrateContext migrates the database while honoring startup cancellation.
func AutoMigrateContext(ctx context.Context, db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	if db.Dialector == nil {
		return fmt.Errorf("database dialect is nil")
	}
	ctx = contextOrBackground(ctx)
	if db.Dialector.Name() == "postgres" {
		return autoMigratePostgresContext(ctx, db, false, nil)
	}

	startedAt := time.Now()
	errMigrate := autoMigrate(db.WithContext(ctx))
	fields := log.Fields{
		"database_backend":   db.Dialector.Name(),
		"migration_skipped":  false,
		"migration_executor": true,
		"migration_total_ms": time.Since(startedAt).Milliseconds(),
	}
	if errMigrate != nil {
		log.WithFields(fields).WithError(errMigrate).Error("database schema migration failed")
		return errMigrate
	}
	log.WithFields(fields).Info("database schema migration completed")
	return nil
}

func autoMigratePostgresContext(ctx context.Context, db *gorm.DB, runWhenCurrent bool, afterSchema func(context.Context, *gorm.DB) error) error {
	ctx = contextOrBackground(ctx)
	startedAt := time.Now()
	result, errMigrate := coordinateSchemaMigration(
		ctx,
		currentDatabaseVersion,
		schemaMigrationPollInterval,
		schemaMigrationWaitTimeout,
		runWhenCurrent,
		postgresSchemaMigrationOperations(db, startedAt, ctx, func(lockedCtx context.Context, tx *gorm.DB, _ int64, requiredVersion int64) error {
			lockedDB := tx.WithContext(lockedCtx)
			// Acquire the binding lock before schema/row locks to match live API key writes.
			if errLock := lockAPIKeyMutationTransaction(lockedDB); errLock != nil {
				return errLock
			}
			if errSchema := autoMigrateSchema(lockedDB); errSchema != nil {
				return errSchema
			}
			if afterSchema != nil {
				if errAfterSchema := afterSchema(lockedCtx, lockedDB); errAfterSchema != nil {
					return errAfterSchema
				}
			}
			if errCustom := runCustomMigrations(lockedDB); errCustom != nil {
				return errCustom
			}
			if errVersion := writePostgresSchemaMigrationVersion(lockedCtx, lockedDB, requiredVersion); errVersion != nil {
				return fmt.Errorf("write database schema version: %w", errVersion)
			}
			return nil
		}),
	)
	fields := log.Fields{
		"database_backend":                "postgres",
		"schema_initial_version":          result.InitialState.Version,
		"schema_initial_version_recorded": result.InitialState.Initialized,
		"schema_current_version":          result.CurrentState.Version,
		"schema_required_version":         currentDatabaseVersion,
		"migration_skipped":               !result.MigrationExecutor,
		"migration_executor":              result.MigrationExecutor,
		"migration_committed":             result.MigrationCommitted,
		"migration_lock_acquired":         result.LockAcquired,
		"migration_lock_attempts":         result.LockAttempts,
		"migration_coordination_wait_ms":  result.WaitDuration.Milliseconds(),
		"migration_total_ms":              time.Since(startedAt).Milliseconds(),
	}
	if errMigrate != nil {
		log.WithFields(fields).WithError(errMigrate).Error("database schema migration failed")
		return errMigrate
	}
	log.WithFields(fields).Info("database schema migration completed")
	return nil
}

func autoMigrate(db *gorm.DB) error {
	if errSchema := autoMigrateSchema(db); errSchema != nil {
		return errSchema
	}
	return runCustomMigrations(db)
}

func autoMigrateSchema(db *gorm.DB) error {
	startedAt := time.Now()
	isPostgres := db.Dialector.Name() == "postgres"
	if db.Migrator().HasTable(&BillingChargeRecord{}) && !db.Migrator().HasColumn(&BillingChargeRecord{}, "billing_multiplier") {
		if errAdd := db.Exec(`ALTER TABLE "billing_charge" ADD COLUMN "billing_multiplier" numeric NOT NULL DEFAULT 1`).Error; errAdd != nil {
			return fmt.Errorf("add billing_charge.billing_multiplier column: %w", errAdd)
		}
	}
	if errMigrate := db.AutoMigrate(databaseMigrationModels()...); errMigrate != nil {
		log.WithFields(log.Fields{
			"database_backend":            db.Dialector.Name(),
			"migration_stage":             "gorm_auto_migrate",
			"migration_stage_duration_ms": time.Since(startedAt).Milliseconds(),
		}).WithError(errMigrate).Error("database migration stage failed")
		return fmt.Errorf("gorm auto migrate: %w", errMigrate)
	}
	gormLog := log.WithFields(log.Fields{
		"database_backend":            db.Dialector.Name(),
		"migration_stage":             "gorm_auto_migrate",
		"migration_stage_duration_ms": time.Since(startedAt).Milliseconds(),
	})
	if isPostgres {
		gormLog.Info("database migration stage completed")
	} else {
		gormLog.Debug("database migration stage completed")
	}
	return nil
}

func runCustomMigrations(db *gorm.DB) error {
	isPostgres := db.Dialector.Name() == "postgres"
	migrations := []struct {
		name string
		run  func(*gorm.DB) error
	}{
		{name: "migrate_cpa_node_primary_key", run: migrateCPANodePrimaryKey},
		{name: "migrate_billing_indexes", run: migrateBillingIndexes},
		{name: "migrate_billing_usage_cover_index", run: migrateBillingUsageCoverIndex},
		{name: "migrate_billing_overview_indexes", run: migrateBillingOverviewIndexes},
		{name: "migrate_billing_import_indexes", run: migrateBillingImportIndexes},
		{name: "migrate_certificate_fingerprints", run: migrateCertificateFingerprints},
		{name: "migrate_proxy_health", run: func(tx *gorm.DB) error {
			return tx.Exec("UPDATE proxy_pool SET health_status = last_test_result WHERE health_status = 'untested' AND last_test_result IN ('passed','failed') AND consecutive_failures = 0").Error
		}},
		{name: "migrate_api_key_channels", run: migrateAPIKeyChannels},
		{name: "migrate_api_key_model_groups", run: migrateAPIKeyModelGroups},
		{name: "migrate_model_group_detail_channels", run: migrateModelGroupDetailChannels},
		{name: "migrate_user_unique_username", run: migrateUserUniqueUsername},
		{name: "migrate_user_unique_email", run: migrateUserUniqueEmail},
		{name: "migrate_codex_grant_claims", run: migrateCodexRefreshOutcomes},
		{name: "migrate_auth_next_retry_after", run: migrateAuthNextRetryAfter},
		{name: "migrate_usage_observability_indexes", run: migrateUsageObservabilityIndexes},
		{name: "migrate_usage_dedupe_keys", run: migrateUsageDedupeKeys},
		{name: "migrate_usage_provider_api_key_sources", run: migrateUsageProviderAPIKeySources},
		{name: "migrate_usage_service_tiers", run: migrateUsageServiceTiers},
		{name: "migrate_legacy_api_keys", run: migrateLegacyAPIKeys},
		{name: "migrate_deleted_access_group_bindings", run: migrateDeletedAccessGroupBindings},
		{name: "migrate_openai_compatible_providers", run: migrateOpenAICompatibleProviders},
		{name: "migrate_oauth_excluded_models_attributes", run: migrateOAuthExcludedModelsAttributes},
	}
	for _, migration := range migrations {
		stageStartedAt := time.Now()
		if errMigrate := migration.run(db); errMigrate != nil {
			log.WithFields(log.Fields{
				"database_backend":            db.Dialector.Name(),
				"migration_stage":             migration.name,
				"migration_stage_duration_ms": time.Since(stageStartedAt).Milliseconds(),
			}).WithError(errMigrate).Error("database migration stage failed")
			return fmt.Errorf("%s: %w", migration.name, errMigrate)
		}
		stageLog := log.WithFields(log.Fields{
			"database_backend":            db.Dialector.Name(),
			"migration_stage":             migration.name,
			"migration_stage_duration_ms": time.Since(stageStartedAt).Milliseconds(),
		})
		if isPostgres {
			stageLog.Info("database migration stage completed")
		} else {
			stageLog.Debug("database migration stage completed")
		}
	}
	return nil
}

func migrateCPANodePrimaryKey(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	switch db.Dialector.Name() {
	case "sqlite":
		return migrateSQLiteCPANodePrimaryKey(db)
	case "postgres":
		return migratePostgresCPANodePrimaryKey(db)
	default:
		return fmt.Errorf("unsupported database dialect %q for cpa_node primary key migration", db.Dialector.Name())
	}
}

func migrateSQLiteCPANodePrimaryKey(db *gorm.DB) error {
	primaryKeyColumns, errColumns := sqliteTablePrimaryKeyColumns(db, "cpa_node")
	if errColumns != nil {
		return errColumns
	}
	if equalStringSlices(primaryKeyColumns, cpaNodePrimaryKeyColumns()) {
		return nil
	}
	if !equalStringSlices(primaryKeyColumns, legacyCPANodePrimaryKeyColumns()) {
		return fmt.Errorf("unsupported cpa_node primary key %q", primaryKeyColumns)
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if errCreate := tx.Exec(`CREATE TABLE "cpa_node_migration" (
			"home_ip" TEXT NOT NULL,
			"home_port" INTEGER NOT NULL,
			"home_started_at" DATETIME NOT NULL,
			"node_key" TEXT NOT NULL,
			"node_id" TEXT,
			"client_ip" TEXT,
			"client_count" INTEGER,
			"certificate_fingerprint" TEXT,
			"open_connections" INTEGER,
			"active_handlers" INTEGER,
			"latest_cancel_revision" INTEGER,
			"connected_at" DATETIME,
			"last_seen_at" DATETIME,
			"created_at" DATETIME,
			"updated_at" DATETIME,
			PRIMARY KEY ("home_ip", "home_port", "home_started_at", "node_key")
		)`).Error; errCreate != nil {
			return errCreate
		}
		if errCopy := tx.Exec(`INSERT INTO "cpa_node_migration" (
			"home_ip", "home_port", "home_started_at", "node_key", "node_id", "client_ip", "client_count",
			"certificate_fingerprint", "open_connections", "active_handlers", "latest_cancel_revision",
			"connected_at", "last_seen_at", "created_at", "updated_at"
		)
		SELECT
			"home_ip", "home_port", COALESCE("home_started_at", "connected_at", "last_seen_at", "created_at", CURRENT_TIMESTAMP),
			"node_key", "node_id", "client_ip", "client_count", "certificate_fingerprint", "open_connections",
			"active_handlers", "latest_cancel_revision", "connected_at", "last_seen_at", "created_at", "updated_at"
		FROM "cpa_node"`).Error; errCopy != nil {
			return errCopy
		}
		if errDrop := tx.Migrator().DropTable("cpa_node"); errDrop != nil {
			return errDrop
		}
		if errRename := tx.Migrator().RenameTable("cpa_node_migration", "cpa_node"); errRename != nil {
			return errRename
		}
		return tx.AutoMigrate(&CPANodeRecord{})
	})
}

func migratePostgresCPANodePrimaryKey(db *gorm.DB) error {
	if errUpdate := db.Exec(`UPDATE "cpa_node"
		SET "home_started_at" = COALESCE("home_started_at", "connected_at", "last_seen_at", "created_at", CURRENT_TIMESTAMP)
		WHERE "home_started_at" IS NULL`).Error; errUpdate != nil {
		return errUpdate
	}
	return db.Exec(`DO $$
DECLARE
	legacy_constraint_name TEXT;
BEGIN
	SELECT constraint_record.conname INTO legacy_constraint_name
	FROM pg_constraint AS constraint_record
	WHERE constraint_record.conrelid = 'cpa_node'::regclass
		AND constraint_record.contype = 'p'
		AND (
			SELECT array_agg(attribute_record.attname::TEXT ORDER BY key_column.ordinality)
			FROM unnest(constraint_record.conkey) WITH ORDINALITY AS key_column(attnum, ordinality)
			JOIN pg_attribute AS attribute_record
				ON attribute_record.attrelid = constraint_record.conrelid
				AND attribute_record.attnum = key_column.attnum
		) = ARRAY['home_ip', 'home_port', 'node_key'];

	IF legacy_constraint_name IS NOT NULL THEN
		EXECUTE format('ALTER TABLE %I DROP CONSTRAINT %I', 'cpa_node', legacy_constraint_name);
		ALTER TABLE "cpa_node" ADD PRIMARY KEY ("home_ip", "home_port", "home_started_at", "node_key");
	END IF;
END $$`).Error
}

type sqliteTableInfo struct {
	Name string
	PK   int
}

func sqliteTablePrimaryKeyColumns(db *gorm.DB, table string) ([]string, error) {
	var columns []sqliteTableInfo
	if errQuery := db.Raw(`PRAGMA table_info("` + table + `")`).Scan(&columns).Error; errQuery != nil {
		return nil, errQuery
	}
	primaryKeyColumns := make([]string, 0, len(columns))
	for position := 1; position <= len(columns); position++ {
		for _, column := range columns {
			if column.PK == position {
				primaryKeyColumns = append(primaryKeyColumns, column.Name)
				break
			}
		}
	}
	return primaryKeyColumns, nil
}

func cpaNodePrimaryKeyColumns() []string {
	return []string{"home_ip", "home_port", "home_started_at", "node_key"}
}

func legacyCPANodePrimaryKeyColumns() []string {
	return []string{"home_ip", "home_port", "node_key"}
}

func equalStringSlices(left []string, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func migrateUsageObservabilityIndexes(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	statements := []string{
		// Match the literal schema-version predicate used by pending-row queries.
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_usage_token_accounting_pending_v2 ON "usage" ("id") WHERE "token_accounting_version" <> %d`, UsageTokenAccountingSchemaVersion),
		`CREATE INDEX IF NOT EXISTS idx_usage_provider_lower_time ON "usage" (LOWER("provider"), "timestamp" DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_auth_type_normalized_time ON "usage" (LOWER(REPLACE("auth_type", '-', '_')), "timestamp" DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_event_type_time ON "usage" ("event_type", "timestamp" DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_cpa_node_time ON "usage" ("cpa_node_id", "timestamp" DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_home_port_time ON "usage" ("home_ip", "home_port", "timestamp" DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_quota_activity ON "usage" ("quota_credential_id", "quota_identity_version", "quota_identity_key", "created_at" DESC) WHERE "quota_credential_id" <> '' AND "quota_identity_version" > 0 AND "quota_identity_key" <> ''`,
	}
	for _, statement := range statements {
		if errExec := db.Exec(statement).Error; errExec != nil {
			return errExec
		}
	}
	return nil
}

type usageDerivedColumnBackfillState struct {
	HighWaterID   uint `json:"high_water_id"`
	LastScannedID uint `json:"last_scanned_id"`
	Done          bool `json:"done"`
}

// UsageDerivedColumnBackfillResult describes one bounded historical usage metadata backfill batch.
type UsageDerivedColumnBackfillResult struct {
	Scanned int
	Updated int64
	Done    bool
	Skipped bool
}

// RunUsageDerivedColumnBackfillBatch advances the historical usage metadata
// migration without blocking startup on a full payload scan.
func (r *Repository) RunUsageDerivedColumnBackfillBatch(ctx context.Context) (UsageDerivedColumnBackfillResult, error) {
	db, errDB := r.database()
	if errDB != nil {
		return UsageDerivedColumnBackfillResult{}, errDB
	}
	return runUsageDerivedColumnBackfillBatch(contextOrBackground(ctx), db, usageDerivedColumnBackfillBatchSize)
}

func runUsageDerivedColumnBackfillBatch(ctx context.Context, db *gorm.DB, batchSize int) (UsageDerivedColumnBackfillResult, error) {
	if db == nil {
		return UsageDerivedColumnBackfillResult{}, fmt.Errorf("database connection is nil")
	}
	if batchSize <= 0 {
		return UsageDerivedColumnBackfillResult{}, fmt.Errorf("usage derived-column backfill batch size must be positive")
	}
	result := UsageDerivedColumnBackfillResult{}
	errTransaction := db.WithContext(contextOrBackground(ctx)).Transaction(func(tx *gorm.DB) error {
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			var acquired bool
			if errLock := tx.Raw("SELECT pg_try_advisory_xact_lock(?)", usageDerivedColumnBackfillAdvisoryLockKey).Scan(&acquired).Error; errLock != nil {
				return errLock
			}
			if !acquired {
				result.Skipped = true
				return nil
			}
		}
		return runUsageDerivedColumnBackfillBatchTx(ctx, tx, batchSize, &result)
	})
	if errTransaction != nil {
		return UsageDerivedColumnBackfillResult{}, errTransaction
	}
	return result, nil
}

func runUsageDerivedColumnBackfillBatchTx(ctx context.Context, tx *gorm.DB, batchSize int, result *UsageDerivedColumnBackfillResult) error {
	if tx == nil {
		return fmt.Errorf("database transaction is nil")
	}
	if result == nil {
		return fmt.Errorf("usage derived-column backfill result is nil")
	}

	state, stateRecord, exists, errState := loadUsageDerivedColumnBackfillState(ctx, tx)
	if errState != nil {
		return errState
	}
	if state.Done {
		return runUsageDerivedColumnCatchUpBatchTx(ctx, tx, batchSize, result)
	}
	if !exists {
		var latest UsageRecord
		latestResult := tx.WithContext(contextOrBackground(ctx)).Select("id").Order("id DESC").Limit(1).Find(&latest)
		if latestResult.Error != nil {
			return latestResult.Error
		}
		state.HighWaterID = latest.ID
		if state.HighWaterID == 0 {
			state.Done = true
		}
	}
	if state.LastScannedID >= state.HighWaterID {
		state.Done = true
	}
	if state.Done {
		result.Done = true
		return saveUsageDerivedColumnBackfillState(ctx, tx, stateRecord, exists, state)
	}

	var records []UsageRecord
	if errFind := tx.WithContext(contextOrBackground(ctx)).
		Select("id", "payload", "endpoint", "home_ip", "home_port", "event_type", "upstream_request_id", "upstream_status_code", "cpa_node_id", "cpa_ip", "cpa_port", "cpa_label").
		Where("id > ? AND id <= ?", state.LastScannedID, state.HighWaterID).
		Order("id ASC").
		Limit(batchSize).
		Find(&records).Error; errFind != nil {
		return errFind
	}
	if len(records) == 0 {
		state.Done = true
		result.Done = true
		return saveUsageDerivedColumnBackfillState(ctx, tx, stateRecord, exists, state)
	}

	result.Scanned = len(records)
	if errUpdate := updateUsageDerivedColumnRecords(ctx, tx, records, result); errUpdate != nil {
		return errUpdate
	}
	state.LastScannedID = records[len(records)-1].ID
	state.Done = state.LastScannedID >= state.HighWaterID
	result.Done = state.Done
	return saveUsageDerivedColumnBackfillState(ctx, tx, stateRecord, exists, state)
}

func runUsageDerivedColumnCatchUpBatchTx(ctx context.Context, tx *gorm.DB, batchSize int, result *UsageDerivedColumnBackfillResult) error {
	var records []UsageRecord
	if errFind := tx.WithContext(contextOrBackground(ctx)).
		Select("id", "payload", "endpoint", "home_ip", "home_port", "event_type", "upstream_request_id", "upstream_status_code", "cpa_node_id", "cpa_ip", "cpa_port", "cpa_label").
		Where("event_type = '' OR event_type IS NULL").
		Limit(batchSize).
		Find(&records).Error; errFind != nil {
		return errFind
	}
	result.Scanned = len(records)
	if len(records) == 0 {
		result.Done = true
		return nil
	}
	if errUpdate := updateUsageDerivedColumnRecords(ctx, tx, records, result); errUpdate != nil {
		return errUpdate
	}
	result.Done = len(records) < batchSize
	return nil
}

func updateUsageDerivedColumnRecords(ctx context.Context, tx *gorm.DB, records []UsageRecord, result *UsageDerivedColumnBackfillResult) error {
	for _, record := range records {
		derived, errRecord := UsageRecordFromPayloadWithRuntime(string(record.PayloadJSON), UsageRuntimeMetadata{
			HomeIP:   record.HomeIP,
			HomePort: record.HomePort,
		})
		updates := map[string]any{}
		if errRecord != nil {
			if strings.TrimSpace(record.EventType) == "" {
				updates["event_type"] = usageEventTypeFromPayload(string(record.PayloadJSON), record.Endpoint)
			}
		} else {
			if strings.TrimSpace(record.EventType) == "" && strings.TrimSpace(derived.EventType) != "" {
				updates["event_type"] = derived.EventType
			}
			if strings.TrimSpace(record.UpstreamRequestID) == "" && strings.TrimSpace(derived.UpstreamRequestID) != "" {
				updates["upstream_request_id"] = derived.UpstreamRequestID
			}
			if record.UpstreamStatusCode == 0 && derived.UpstreamStatusCode > 0 {
				updates["upstream_status_code"] = derived.UpstreamStatusCode
			}
			if record.HomePort == 0 && derived.HomePort > 0 {
				updates["home_port"] = derived.HomePort
			}
			if strings.TrimSpace(record.CPANodeID) == "" && strings.TrimSpace(derived.CPANodeID) != "" {
				updates["cpa_node_id"] = derived.CPANodeID
			}
			if strings.TrimSpace(record.CPAIP) == "" && strings.TrimSpace(derived.CPAIP) != "" {
				updates["cpa_ip"] = derived.CPAIP
			}
			if record.CPAPort == 0 && derived.CPAPort > 0 {
				updates["cpa_port"] = derived.CPAPort
			}
			if strings.TrimSpace(record.CPALabel) == "" && strings.TrimSpace(derived.CPALabel) != "" {
				updates["cpa_label"] = derived.CPALabel
			}
		}
		if len(updates) == 0 {
			continue
		}
		update := tx.WithContext(contextOrBackground(ctx)).Model(&UsageRecord{}).Where("id = ?", record.ID).Updates(updates)
		if update.Error != nil {
			return update.Error
		}
		result.Updated += update.RowsAffected
	}
	return nil
}

func loadUsageDerivedColumnBackfillState(ctx context.Context, tx *gorm.DB) (usageDerivedColumnBackfillState, KVRecord, bool, error) {
	record := KVRecord{}
	errFind := tx.WithContext(contextOrBackground(ctx)).Clauses(clause.Locking{Strength: "UPDATE"}).Where("key = ?", usageDerivedColumnBackfillStateKey).First(&record).Error
	if errors.Is(errFind, gorm.ErrRecordNotFound) {
		return usageDerivedColumnBackfillState{}, KVRecord{}, false, nil
	}
	if errFind != nil {
		return usageDerivedColumnBackfillState{}, KVRecord{}, false, errFind
	}
	state := usageDerivedColumnBackfillState{}
	if errDecode := json.Unmarshal(record.Value, &state); errDecode != nil {
		return usageDerivedColumnBackfillState{}, KVRecord{}, false, fmt.Errorf("decode usage derived-column backfill state: %w", errDecode)
	}
	return state, record, true, nil
}

func saveUsageDerivedColumnBackfillState(ctx context.Context, tx *gorm.DB, record KVRecord, exists bool, state usageDerivedColumnBackfillState) error {
	value, errEncode := json.Marshal(state)
	if errEncode != nil {
		return fmt.Errorf("encode usage derived-column backfill state: %w", errEncode)
	}
	if !exists {
		return tx.WithContext(contextOrBackground(ctx)).Create(&KVRecord{Key: usageDerivedColumnBackfillStateKey, Value: value, Version: 1}).Error
	}
	record.Value = value
	record.Version++
	if record.Version <= 1 {
		record.Version = 1
	}
	return tx.WithContext(contextOrBackground(ctx)).Save(&record).Error
}

func migrateUsageProviderAPIKeySources(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	var records []UsageRecord
	return db.
		Select("id", "payload", "source", "auth_index", "auth_type").
		Where(`LOWER(REPLACE("auth_type", '-', '_')) IN (?, ?, ?)`, "provider_api_key", "api_key", "apikey").
		Where(`COALESCE("source", '') <> CASE WHEN COALESCE("auth_index", '') <> '' THEN "auth_index" ELSE ? END`, "provider-api-key").
		FindInBatches(&records, 500, func(tx *gorm.DB, _ int) error {
			for _, record := range records {
				sanitized, errSanitize := sanitizeProviderAPIKeyUsageSource(string(record.PayloadJSON), record.AuthIndex)
				if errSanitize != nil {
					return errSanitize
				}
				source := usagePayloadString(sanitized, "source")
				if errUpdate := tx.Model(&UsageRecord{}).Where("id = ?", record.ID).Updates(map[string]any{
					"source":  source,
					"payload": JSONB(sanitized),
				}).Error; errUpdate != nil {
					return errUpdate
				}
			}
			return nil
		}).Error
}

// migrateUsageServiceTiers collapses the redundant legacy request tier into
// service_tier. The old column is intentionally retained in existing databases
// so upgrades remain non-destructive, but new records only use service_tier and
// response_service_tier.
func migrateUsageServiceTiers(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	if db.Migrator().HasColumn(&UsageRecord{}, "request_service_tier") {
		return db.Exec(`UPDATE "usage"
			SET "service_tier" = CASE
				WHEN TRIM(COALESCE("request_service_tier", '')) <> '' THEN "request_service_tier"
				ELSE ?
			END
			WHERE "service_tier" IS NULL OR TRIM("service_tier") = ''`, defaultUsageServiceTier).Error
	}
	return db.Model(&UsageRecord{}).
		Where("service_tier IS NULL OR TRIM(service_tier) = ''").
		Update("service_tier", defaultUsageServiceTier).Error
}

type usageCacheReadBackfillState struct {
	HighWaterID   uint `json:"high_water_id"`
	LastScannedID uint `json:"last_scanned_id"`
	Done          bool `json:"done"`
}

// UsageCacheReadBackfillResult describes one bounded historical usage backfill batch.
type UsageCacheReadBackfillResult struct {
	Scanned int
	Updated int64
	Done    bool
	Skipped bool
}

// RunUsageCacheReadBackfillBatch advances the historical cache-read migration
// without holding the schema migration transaction open. CPA versions before
// v7.2.67 wrote cache reads to cached_tokens; new ingress and read paths remain
// compatible while this resumable maintenance task catches up. It updates usage
// dimensions only and never rewrites immutable billing charges or balances.
func (r *Repository) RunUsageCacheReadBackfillBatch(ctx context.Context) (UsageCacheReadBackfillResult, error) {
	db, errDB := r.database()
	if errDB != nil {
		return UsageCacheReadBackfillResult{}, errDB
	}
	return runUsageCacheReadBackfillBatch(contextOrBackground(ctx), db, usageCacheReadBackfillBatchSize)
}

func runUsageCacheReadBackfillBatch(ctx context.Context, db *gorm.DB, batchSize int) (UsageCacheReadBackfillResult, error) {
	if db == nil {
		return UsageCacheReadBackfillResult{}, fmt.Errorf("database connection is nil")
	}
	if batchSize <= 0 {
		return UsageCacheReadBackfillResult{}, fmt.Errorf("usage cache-read backfill batch size must be positive")
	}
	result := UsageCacheReadBackfillResult{}
	errTransaction := db.WithContext(contextOrBackground(ctx)).Transaction(func(tx *gorm.DB) error {
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			var acquired bool
			if errLock := tx.Raw("SELECT pg_try_advisory_xact_lock(?)", usageCacheReadBackfillAdvisoryLockKey).Scan(&acquired).Error; errLock != nil {
				return errLock
			}
			if !acquired {
				result.Skipped = true
				return nil
			}
		}
		return runUsageCacheReadBackfillBatchTx(ctx, tx, batchSize, &result)
	})
	if errTransaction != nil {
		return UsageCacheReadBackfillResult{}, errTransaction
	}
	return result, nil
}

func runUsageCacheReadBackfillBatchTx(ctx context.Context, tx *gorm.DB, batchSize int, result *UsageCacheReadBackfillResult) error {
	if tx == nil {
		return fmt.Errorf("database transaction is nil")
	}
	if result == nil {
		return fmt.Errorf("usage cache-read backfill result is nil")
	}

	state, stateRecord, exists, errState := loadUsageCacheReadBackfillState(ctx, tx)
	if errState != nil {
		return errState
	}
	if state.Done {
		result.Done = true
		return nil
	}
	if !exists {
		var latest UsageRecord
		latestResult := tx.WithContext(contextOrBackground(ctx)).Order("id DESC").Limit(1).Find(&latest)
		if latestResult.Error != nil {
			return latestResult.Error
		}
		state.HighWaterID = latest.ID
		if state.HighWaterID == 0 {
			state.Done = true
		}
	}
	if state.LastScannedID >= state.HighWaterID {
		state.Done = true
	}
	if state.Done {
		result.Done = true
		return saveUsageCacheReadBackfillState(ctx, tx, stateRecord, exists, state)
	}

	ids := make([]uint, 0, batchSize)
	if errFind := tx.WithContext(contextOrBackground(ctx)).Model(&UsageRecord{}).
		Where("id > ? AND id <= ?", state.LastScannedID, state.HighWaterID).
		Order("id ASC").
		Limit(batchSize).
		Pluck("id", &ids).Error; errFind != nil {
		return errFind
	}
	if len(ids) == 0 {
		state.Done = true
		result.Done = true
		return saveUsageCacheReadBackfillState(ctx, tx, stateRecord, exists, state)
	}
	result.Scanned = len(ids)
	update := tx.WithContext(contextOrBackground(ctx)).Model(&UsageRecord{}).
		Where("id IN ? AND cache_read_tokens_present = ? AND cache_read_tokens = 0 AND cached_tokens > 0 AND "+usageCacheReadFallbackSQLCondition("provider", "executor_type"), ids, false).
		UpdateColumn("cache_read_tokens", gorm.Expr("cached_tokens"))
	if update.Error != nil {
		return update.Error
	}
	result.Updated = update.RowsAffected
	state.LastScannedID = ids[len(ids)-1]
	state.Done = state.LastScannedID >= state.HighWaterID
	result.Done = state.Done
	return saveUsageCacheReadBackfillState(ctx, tx, stateRecord, exists, state)
}

func loadUsageCacheReadBackfillState(ctx context.Context, tx *gorm.DB) (usageCacheReadBackfillState, KVRecord, bool, error) {
	record := KVRecord{}
	errFind := tx.WithContext(contextOrBackground(ctx)).Clauses(clause.Locking{Strength: "UPDATE"}).Where("key = ?", usageCacheReadBackfillStateKey).First(&record).Error
	if errors.Is(errFind, gorm.ErrRecordNotFound) {
		return usageCacheReadBackfillState{}, KVRecord{}, false, nil
	}
	if errFind != nil {
		return usageCacheReadBackfillState{}, KVRecord{}, false, errFind
	}
	state := usageCacheReadBackfillState{}
	if errDecode := json.Unmarshal(record.Value, &state); errDecode != nil {
		return usageCacheReadBackfillState{}, KVRecord{}, false, fmt.Errorf("decode usage cache-read backfill state: %w", errDecode)
	}
	return state, record, true, nil
}

func saveUsageCacheReadBackfillState(ctx context.Context, tx *gorm.DB, record KVRecord, exists bool, state usageCacheReadBackfillState) error {
	value, errEncode := json.Marshal(state)
	if errEncode != nil {
		return fmt.Errorf("encode usage cache-read backfill state: %w", errEncode)
	}
	if !exists {
		return tx.WithContext(contextOrBackground(ctx)).Create(&KVRecord{Key: usageCacheReadBackfillStateKey, Value: value, Version: 1}).Error
	}
	record.Value = value
	record.Version++
	if record.Version <= 1 {
		record.Version = 1
	}
	return tx.WithContext(contextOrBackground(ctx)).Save(&record).Error
}

func migrateAuthNextRetryAfter(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	var records []AuthRecord
	if errFind := db.
		Where("next_retry_after IS NULL").
		Find(&records).Error; errFind != nil {
		return errFind
	}
	for _, record := range records {
		nextRetryAt := usageObservabilityAuthJSONNextRetryAt(string(record.AuthJSON))
		if nextRetryAt == nil || nextRetryAt.IsZero() {
			continue
		}
		nextRetryValue := nextRetryAt.UTC()
		if errUpdate := db.Model(&AuthRecord{}).
			Where("uuid = ?", record.UUID).
			Update("next_retry_after", nextRetryValue).Error; errUpdate != nil {
			return errUpdate
		}
	}
	return nil
}

func migrateUserUniqueUsername(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	return db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_username_active_unique ON "user" ("username") WHERE "deleted_at" IS NULL`).Error
}

func migrateUserUniqueEmail(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	if errCreate := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_email_verified_active_unique ON "user" ("email") WHERE "deleted_at" IS NULL AND "email" IS NOT NULL AND "email_verified_at" IS NOT NULL`).Error; errCreate != nil {
		return errCreate
	}
	return db.Exec(`DROP INDEX IF EXISTS idx_user_email_active_unique`).Error
}

func migrateCertificateFingerprints(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}
	var records []CertificateRecord
	if errFind := db.
		Where("certificate_pem <> ? AND COALESCE(certificate_fingerprint, '') = ?", "", "").
		Find(&records).Error; errFind != nil {
		return errFind
	}
	for _, record := range records {
		fingerprint, errFingerprint := certificateFingerprintPEM([]byte(record.CertificatePEM))
		if errFingerprint != nil {
			return errFingerprint
		}
		if errUpdate := db.Model(&CertificateRecord{}).
			Where("id = ?", record.ID).
			Update("certificate_fingerprint", fingerprint).Error; errUpdate != nil {
			return errUpdate
		}
	}
	return nil
}

func migrateLegacyAPIKeys(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("database connection is nil")
	}

	record := ConfigRecord{}
	errFirst := db.Where("key = ?", configAPIKeysRootKey).First(&record).Error
	switch {
	case errors.Is(errFirst, gorm.ErrRecordNotFound):
		return nil
	case errFirst != nil:
		return errFirst
	}

	var apiKeys []string
	if len(record.Value) > 0 {
		if errUnmarshal := json.Unmarshal([]byte(record.Value), &apiKeys); errUnmarshal != nil {
			var rawList []any
			if errUnmarshalList := json.Unmarshal([]byte(record.Value), &rawList); errUnmarshalList != nil {
				return errUnmarshal
			}
			apiKeys = make([]string, 0, len(rawList))
			for _, item := range rawList {
				str, ok := item.(string)
				if !ok {
					continue
				}
				apiKeys = append(apiKeys, str)
			}
		}
	}
	apiKeys = normalizeAPIKeys(apiKeys)

	ctx := context.Background()
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if errReplace := replaceAPIKeysTx(ctx, tx, apiKeys); errReplace != nil {
			return errReplace
		}
		if errDelete := tx.Delete(&ConfigRecord{}, "key = ?", configAPIKeysRootKey).Error; errDelete != nil {
			return errDelete
		}
		return appendEvent(tx, "config", "migrate", configAPIKeysRootKey, 1)
	})
}

// DSN returns the PostgreSQL connection string.
func (c PGSQLConfig) DSN() (string, error) {
	if postgresURI := strings.TrimSpace(c.PostgresURI); postgresURI != "" {
		if errValidate := c.Validate(); errValidate != nil {
			return "", errValidate
		}
		return postgresURI, nil
	}
	if c.Password == "" && c.Passowrd != "" {
		c.Password = c.Passowrd
	}
	if c.SSLMode == "" {
		c.SSLMode = "disable"
	}
	if errValidate := c.Validate(); errValidate != nil {
		return "", errValidate
	}

	parts := []string{
		"host=" + quoteDSNValue(c.Host),
		"port=" + strconv.Itoa(c.Port),
		"user=" + quoteDSNValue(c.User),
		"password=" + quoteDSNValue(c.Password),
		"dbname=" + quoteDSNValue(c.Database),
		"sslmode=" + quoteDSNValue(c.SSLMode),
	}
	return strings.Join(parts, " "), nil
}

// clientAddr handles a client addr.
func clientAddr(ctx context.Context, db *gorm.DB) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return "", fmt.Errorf("database connection is nil")
	}

	var addr string
	if errScan := db.WithContext(ctx).Raw("SELECT inet_client_addr()").Scan(&addr).Error; errScan != nil {
		return "", errScan
	}
	if strings.TrimSpace(addr) == "" {
		return "", fmt.Errorf("postgres inet_client_addr() returned empty client address")
	}
	return addr, nil
}

// quoteDSNValue handles a quote dsn value.
func quoteDSNValue(value string) string {
	if value == "" {
		return "''"
	}
	if !strings.ContainsAny(value, " \t\r\n\\'") {
		return value
	}

	replacer := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	return "'" + replacer.Replace(value) + "'"
}
