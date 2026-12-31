package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	homeerrors "github.com/router-for-me/CLIProxyAPIHome/internal/errors"
	"gorm.io/gorm"
)

func TestPrivateCredentialBilling(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		ctx := t.Context()
		limit := OptionalFloatUpdate{Set: true, Value: 1}
		user, errCreate := r.CreateUser(ctx, UserUpdate{
			Username: new("private-billing"), BillingMultiplier: OptionalFloatUpdate{Set: true, Value: 0},
			Limit5hCredits: limit, Limit1dCredits: limit, Limit7dCredits: limit, Limit30dCredits: limit,
		})
		if errCreate != nil {
			t.Fatal(errCreate)
		}
		privateTestProxy(t, r, 1, 2, 0)
		finishPrivateLogin(t, r, user.ID, "alpha")
		pool := privateTestPoolKey(t, r, user.ID)
		public, errKey := r.CreateAPIKeyForUser(ctx, user.ID, APIKeyUserUpdate{APIKey: new("public-billing")})
		if errKey != nil {
			t.Fatal(errKey)
		}
		if _, errPrice := r.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{
			Provider: "codex", Model: "gpt-5", Enabled: true, RequestPrice: 2,
		}); errPrice != nil {
			t.Fatal(errPrice)
		}
		addUsage := func(request, key, model string, started time.Time) {
			t.Helper()
			payload := fmt.Sprintf(`{"timestamp":%q,"api_key":%q,"request_id":%q,"provider":"codex","model":%q,"tokens":{"input_tokens":10,"total_tokens":10}}`,
				started.UTC().Format(time.RFC3339Nano), key, request, model)
			if _, errUsage := r.AppendUsage(ctx, payload, "192.0.2.1"); errUsage != nil {
				t.Fatal(errUsage)
			}
		}
		checkAccess := func(key, want string) {
			t.Helper()
			_, _, errDispatch := r.AllowedDispatchIDsForAPIKey(ctx, key)
			if (want == "" && errDispatch != nil) || (want != "" && (errDispatch == nil || !strings.Contains(errDispatch.Error(), want))) {
				t.Fatalf("dispatch error = %v, want %q", errDispatch, want)
			}
		}
		settings, errDefaults := r.UpdateBillingSettings(ctx, BillingSettingsPatch{AllowUnpricedModels: new(false)})
		if errDefaults != nil || settings.ChargePrivateCredentials {
			t.Fatalf("default private billing: %v, %v", settings, errDefaults)
		}
		checkAccess(public.APIKey, homeerrors.TypeUserCreditsInsufficient)
		for _, key := range []string{"key-alpha", pool.APIKey} {
			assertPrivateScope(t, ctx, r, key, "alpha")
			checkAccess(key, "")
			if check, errCheck := r.DispatchPriceCheck(ctx, key, "unknown"); errCheck != nil || check != nil {
				t.Fatalf("independent price check: %v", errCheck)
			}
		}
		start := time.Now().UTC().Add(-time.Minute)
		addUsage("dedicated", "key-alpha", "gpt-5", start)
		addUsage("pool", pool.APIKey, "gpt-5", start)
		after, errGet := r.GetUser(ctx, user.ID)
		if errGet != nil || after.Credits != 0 || after.PeriodWindowStart5h != nil || after.PeriodWindowStart1d != nil || after.PeriodWindowStart7d != nil || after.PeriodWindowStart30d != nil {
			t.Fatalf("free usage moved credits or opened a period: %v", errGet)
		}
		enabled, errEnable := r.UpdateBillingSettings(ctx, BillingSettingsPatch{ChargePrivateCredentials: new(true)})
		if errEnable != nil || !enabled.ChargePrivateCredentials || enabled.AllowUnpricedModels || len(enabled.privateBillingChanges) != 1 {
			t.Fatalf("enable: %v, %v", enabled, errEnable)
		}
		for _, key := range []string{"key-alpha", pool.APIKey} {
			checkAccess(key, homeerrors.TypeUserCreditsInsufficient)
			if _, _, errAccess := r.AllowedDispatchIDsForAPIKeyModel(ctx, key, "gpt-5"); errAccess == nil || !strings.Contains(errAccess.Error(), homeerrors.TypeUserCreditsInsufficient) {
				t.Fatalf("model access: %v", errAccess)
			}
			if check, errCheck := r.DispatchPriceCheck(ctx, key, "unknown"); errCheck != nil || check == nil {
				t.Fatalf("paid price check: %v", errCheck)
			}
		}
		if _, errFund := r.UpdateUser(ctx, user.ID, UserUpdate{
			Credits: new(10.0), BillingMultiplier: OptionalFloatUpdate{Set: true, Value: 0.5},
		}); errFund != nil {
			t.Fatal(errFund)
		}
		// Arrival order does not determine whether a request is charged.
		addUsage("delayed", pool.APIKey, "gpt-5", start.Add(time.Second))
		checkAccess(public.APIKey, "")
		checkAccess("key-alpha", "")
		addUsage("paid", "key-alpha", "gpt-5", enabled.privateBillingChanges[0])
		for _, key := range []string{public.APIKey, "key-alpha", pool.APIKey} {
			checkAccess(key, homeerrors.TypeUserPeriodLimitExceeded)
		}
		if _, errDisable := r.UpdateBillingSettings(ctx, BillingSettingsPatch{ChargePrivateCredentials: new(false)}); errDisable != nil {
			t.Fatal(errDisable)
		}
		checkAccess(public.APIKey, homeerrors.TypeUserPeriodLimitExceeded)
		for _, key := range []string{"key-alpha", pool.APIKey} {
			assertPrivateScope(t, ctx, r, key, "alpha")
			checkAccess(key, "")
		}
		addUsage("independent-again", pool.APIKey, "gpt-5", time.Now().UTC())
		checkAccess(public.APIKey, homeerrors.TypeUserPeriodLimitExceeded)
		used, errSum := r.SumUserChargeAmountSince(ctx, user.ID, start)
		if errSum != nil || used != 1 {
			t.Fatalf("charged amount = %v, %v", used, errSum)
		}
		charges, errList := r.ListBillingCharges(ctx, BillingChargeQuery{UserID: &user.ID})
		if errList != nil || len(charges.Records) != 5 {
			t.Fatalf("charges = %d, %v", len(charges.Records), errList)
		}
		for _, charge := range charges.Records {
			keyType := APIKeyPrivatePool
			if charge.RequestID == "dedicated" || charge.RequestID == "paid" {
				keyType = APIKeyDedicated
			}
			if charge.KeyType != keyType {
				t.Fatalf("key type for %s = %q, want %q", charge.RequestID, charge.KeyType, keyType)
			}
			if charge.RequestID == "paid" {
				if charge.BillingScope != BillingScopeStandard || charge.Amount != 1 || charge.DebitedAmount() != 1 ||
					charge.BillingMultiplier != 0.5 || charge.BalanceAfter != 9 {
					t.Fatal("paid private charge mismatch")
				}
			} else if charge.BillingScope != BillingScopePrivate || charge.Amount != 2 || charge.BaseAmount != 2 ||
				charge.BillingMultiplier != 1 || charge.DebitedAmount() != 0 || charge.CostDiagnostic != "" {
				t.Fatalf("independent charge mismatch for %s", charge.RequestID)
			}
		}
		overview, errOverview := r.BillingOverview(ctx, BillingOverviewQuery{UserID: &user.ID})
		if errOverview != nil || overview.TotalChargeAmount != 1 || overview.DebitedAmount != 1 || overview.TotalBalance != 9 ||
			overview.TotalUsageAmount != 9 || overview.PrivateUsageAmount != 9 || overview.PublicUsageAmount != 0 ||
			len(overview.TopModels) != 1 || overview.TopModels[0].Amount != 1 || overview.RequestCount != 5 {
			t.Fatalf("overview = %+v, %v", overview, errOverview)
		}
		addUsage("unpriced", "key-alpha", "unknown", time.Now().UTC())
		unpriced, errList := r.ListBillingCharges(ctx, BillingChargeQuery{UserID: &user.ID, Model: "unknown"})
		if errList != nil || len(unpriced.Records) != 1 || unpriced.Records[0].BillingScope != BillingScopePrivate ||
			unpriced.Records[0].CostDiagnostic != "unpriced_model" || unpriced.Records[0].Amount != 0 || unpriced.Records[0].BalanceAfter != 9 {
			t.Fatalf("independent unpriced usage: %d records, %v", len(unpriced.Records), errList)
		}
		if _, errDisableUser := r.UpdateUser(ctx, user.ID, UserUpdate{Disabled: new(true)}); errDisableUser != nil {
			t.Fatal(errDisableUser)
		}
		if _, _, errDispatch := r.AllowedDispatchIDsForAPIKey(ctx, pool.APIKey); errDispatch == nil {
			t.Fatal("disabled owner was allowed")
		}
	})
}

func TestPrivateBillingCommitBoundary(t *testing.T) {
	for _, enable := range []bool{true, false} {
		t.Run(fmt.Sprintf("enable=%t", enable), func(t *testing.T) {
			testCredentialStores(t, func(t *testing.T, r *Repository) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				user, errCreate := r.CreateUser(ctx, UserUpdate{Username: new("billing-boundary"), Credits: new(100.0)})
				if errCreate != nil {
					t.Fatal(errCreate)
				}
				privateTestProxy(t, r, 1, 2, 0)
				finishPrivateLogin(t, r, user.ID, "alpha")
				if _, errPrice := r.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{
					Provider: "codex", Model: "gpt-5", Enabled: true, RequestPrice: 2,
				}); errPrice != nil {
					t.Fatal(errPrice)
				}
				if _, errInit := r.UpdateBillingSettings(ctx, BillingSettingsPatch{ChargePrivateCredentials: new(!enable)}); errInit != nil {
					t.Fatal(errInit)
				}
				sqlDB, errDB := r.db.DB()
				if errDB != nil {
					t.Fatal(errDB)
				}
				sqlDB.SetMaxOpenConns(2)
				// Pause the first transactional statement, before the writer acquires any locks.
				updateCtx, cancelUpdate := context.WithCancel(ctx)
				defer cancelUpdate()
				paused, resume := make(chan struct{}), make(chan struct{})
				pause := func(tx *gorm.DB) {
					if tx.Statement.Context != updateCtx {
						return
					}
					if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
						return
					}
					select {
					case <-paused:
						return
					default:
						close(paused)
					}
					select {
					case <-resume:
					case <-updateCtx.Done():
					}
				}
				if errHook := r.db.Callback().Query().Before("gorm:query").Register("test:pause_policy", pause); errHook != nil {
					t.Fatal(errHook)
				}
				if errHook := r.db.Callback().Raw().Before("gorm:raw").Register("test:pause_policy", pause); errHook != nil {
					t.Fatal(errHook)
				}
				done := make(chan error, 1)
				go func() {
					_, errUpdate := r.UpdateBillingSettings(updateCtx, BillingSettingsPatch{ChargePrivateCredentials: &enable})
					done <- errUpdate
				}()
				select {
				case <-paused:
				case errUpdate := <-done:
					t.Fatalf("update finished before pause: %v", errUpdate)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				started := time.Now().UTC().Format(time.RFC3339Nano)
				settle := func(id string) {
					t.Helper()
					payload := fmt.Sprintf(`{"timestamp":%q,"api_key":"key-alpha","request_id":%q,"provider":"codex","model":"gpt-5","tokens":{"input_tokens":10,"total_tokens":10}}`, started, id)
					if _, errUsage := r.AppendUsage(ctx, payload, "192.0.2.1"); errUsage != nil {
						t.Fatal(errUsage)
					}
				}
				settle("before")
				close(resume)
				if errUpdate := <-done; errUpdate != nil {
					t.Fatal(errUpdate)
				}
				settle("after")
				charges, errList := r.ListBillingCharges(ctx, BillingChargeQuery{UserID: &user.ID})
				if errList != nil || len(charges.Records) != 2 {
					t.Fatalf("charges = %d, %v", len(charges.Records), errList)
				}
				wantScope, wantDebit := BillingScopeStandard, 2.0
				if enable {
					wantScope, wantDebit = BillingScopePrivate, 0
				}
				for _, charge := range charges.Records {
					if charge.BillingScope != wantScope || charge.DebitedAmount() != wantDebit {
						t.Errorf("%s: got (%s, %v), want (%s, %v)", charge.RequestID, charge.BillingScope, charge.DebitedAmount(), wantScope, wantDebit)
					}
				}
			})
		})
	}
}

func TestPrivateBillingAdmissionBoundary(t *testing.T) {
	for _, enable := range []bool{true, false} {
		t.Run(fmt.Sprintf("enable=%t", enable), func(t *testing.T) {
			testCredentialStores(t, func(t *testing.T, r *Repository) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				user, errCreate := r.CreateUser(ctx, UserUpdate{Username: new("admission-boundary")})
				if errCreate != nil {
					t.Fatal(errCreate)
				}
				privateTestProxy(t, r, 1, 2, 0)
				finishPrivateLogin(t, r, user.ID, "alpha")
				key, errKey := r.findAPIKeyForAccess(ctx, r.db, "key-alpha")
				if errKey != nil {
					t.Fatal(errKey)
				}
				if _, errPrice := r.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{
					Provider: "codex", Model: "gpt-5", Enabled: true, RequestPrice: 2,
				}); errPrice != nil {
					t.Fatal(errPrice)
				}
				if _, errInit := r.UpdateBillingSettings(ctx, BillingSettingsPatch{ChargePrivateCredentials: new(!enable)}); errInit != nil {
					t.Fatal(errInit)
				}
				sqlDB, errDB := r.db.DB()
				if errDB != nil {
					t.Fatal(errDB)
				}
				sqlDB.SetMaxOpenConns(2)
				paused, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				if errHook := r.db.Callback().Update().After("gorm:update").Register("test:pause_before_commit", func(tx *gorm.DB) {
					if tx.Statement.Table == (KVRecord{}).TableName() {
						close(paused)
						select {
						case <-resume:
						case <-ctx.Done():
						}
					}
				}); errHook != nil {
					t.Fatal(errHook)
				}
				// Release the writer when admission reaches its lock, or after an unlocked read.
				admitCtx, cancelAdmission := context.WithCancel(ctx)
				defer cancelAdmission()
				if errHook := r.db.Callback().Raw().Before("gorm:raw").Register("test:admission_lock", func(tx *gorm.DB) {
					if tx.Statement.Context == admitCtx {
						release()
					}
				}); errHook != nil {
					t.Fatal(errHook)
				}
				done := make(chan error, 1)
				go func() {
					_, errUpdate := r.UpdateBillingSettings(ctx, BillingSettingsPatch{ChargePrivateCredentials: &enable})
					done <- errUpdate
				}()
				select {
				case <-paused:
				case errUpdate := <-done:
					t.Fatalf("update finished before pause: %v", errUpdate)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if r.DialectName() == "sqlite" {
					// Match OpenSQLite's connection-local timeout on the extra test connection.
					if errTimeout := r.db.WithContext(ctx).Exec("PRAGMA busy_timeout=30000").Error; errTimeout != nil {
						t.Fatal(errTimeout)
					}
				}
				errAdmission := ensureAPIKeyUserBillingAllowed(admitCtx, r.db, &key)
				started := time.Now().UTC().Format(time.RFC3339Nano)
				release()
				if errUpdate := <-done; errUpdate != nil {
					t.Fatal(errUpdate)
				}
				if enable && errors.Is(errAdmission, errUserCreditsInsufficient) {
					return
				}
				if errAdmission != nil {
					t.Fatal(errAdmission)
				}
				payload := fmt.Sprintf(`{"timestamp":%q,"api_key":"key-alpha","request_id":"admitted","provider":"codex","model":"gpt-5","tokens":{"input_tokens":10,"total_tokens":10}}`, started)
				if _, errUsage := r.AppendUsage(ctx, payload, "192.0.2.1"); errUsage != nil {
					t.Fatal(errUsage)
				}
				charges, errList := r.ListBillingCharges(ctx, BillingChargeQuery{UserID: &user.ID})
				if errList != nil || len(charges.Records) != 1 {
					t.Fatalf("charges = %d, %v", len(charges.Records), errList)
				}
				charge := charges.Records[0]
				if enable || charge.BillingScope != BillingScopePrivate || charge.DebitedAmount() != 0 || charge.BalanceAfter != 0 {
					t.Fatalf("admitted with zero credits: scope=%s debit=%v balance=%v", charge.BillingScope, charge.DebitedAmount(), charge.BalanceAfter)
				}
			})
		})
	}
}

func TestPrivateBillingTransitionBoundaries(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	settings := BillingSettings{privateBillingChanges: []time.Time{start, end}}
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{start.Add(-time.Nanosecond), false}, {start, true}, {end.Add(-time.Nanosecond), true}, {end, false},
	} {
		if got := settings.chargePrivateAt(tc.at); got != tc.want {
			t.Errorf("charge at %s = %v, want %v", tc.at, got, tc.want)
		}
	}
}

func TestPrivateBillingUpgradeFromV23(t *testing.T) {
	testCredentialStores(t, func(t *testing.T, r *Repository) {
		db := r.db
		if errDrop := db.Migrator().DropTable(&BillingChargeRecord{}); errDrop != nil {
			t.Fatal(errDrop)
		}
		if errCreate := db.Migrator().CreateTable(&databaseSnapshotV23BillingChargeRecord{}); errCreate != nil {
			t.Fatal(errCreate)
		}
		if usageObservabilityIsPostgres(db) {
			if errCreate := db.Exec(`CREATE INDEX idx_billing_charge_overview_time_v1 ON billing_charge (created_at)
				INCLUDE (usage_id, user_id, amount, input_tokens, output_tokens, cache_tokens)`).Error; errCreate != nil {
				t.Fatal(errCreate)
			}
			if errVersion := db.Model(&schemaMigrationRecord{}).Where("id = ?", schemaMigrationRecordID).Update("version", 23).Error; errVersion != nil {
				t.Fatal(errVersion)
			}
		}
		legacy := databaseSnapshotV23BillingChargeRecord{
			ID: "legacy", UsageID: 1, PayloadHash: "legacy", UserID: new(uint(1)),
			Amount: 3.25, BaseAmount: 6.5, BillingMultiplier: 0.5, BalanceBefore: 10, BalanceAfter: 6.75,
			PriceSnapshot: JSONB(`{}`), CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		if errSeed := db.Create(&legacy).Error; errSeed != nil {
			t.Fatal(errSeed)
		}
		if errMigrate := AutoMigrateContext(t.Context(), db); errMigrate != nil {
			t.Fatal(errMigrate)
		}
		if usageObservabilityIsPostgres(db) {
			assertPostgresSchemaMigrationVersion(t, db, currentDatabaseVersion)
			if !db.Migrator().HasIndex(&BillingChargeRecord{}, billingOverviewTimeCoverIndex) ||
				db.Migrator().HasIndex(&BillingChargeRecord{}, "idx_billing_charge_overview_time_v1") {
				t.Fatal("billing overview index was not upgraded")
			}
		}
		var charge BillingChargeRecord
		if errRead := db.First(&charge, "id = ?", legacy.ID).Error; errRead != nil {
			t.Fatal(errRead)
		}
		if charge.BillingScope != BillingScopeStandard || charge.KeyType != "" || charge.Amount != legacy.Amount ||
			charge.BalanceBefore != legacy.BalanceBefore || charge.BalanceAfter != legacy.BalanceAfter ||
			charge.DebitedAmount() != legacy.Amount || charge.BillingMultiplier != legacy.BillingMultiplier {
			t.Fatal("migration changed the historical charge")
		}
		if used, errSum := r.SumUserChargeAmountSince(t.Context(), *legacy.UserID, legacy.CreatedAt); errSum != nil || used != legacy.Amount {
			t.Fatalf("historical spend = %v, want %v, error = %v", used, legacy.Amount, errSum)
		}
	})
}
