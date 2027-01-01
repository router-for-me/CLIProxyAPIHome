package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDispatchAllowsUnpricedModelForUserKeyByDefault(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo, closeRepo := newBillingTestRepository(t, ctx)
	defer closeRepo()
	username := "unpriced@example.com"
	unlimited := true
	user, errCreateUser := repo.CreateUser(ctx, UserUpdate{Username: &username, CreditsUnlimited: &unlimited})
	if errCreateUser != nil {
		t.Fatalf("CreateUser() error = %v", errCreateUser)
	}
	userKey := "user-key"
	if _, errCreateKey := repo.CreateAPIKeyForUser(ctx, user.ID, APIKeyUserUpdate{APIKey: &userKey}); errCreateKey != nil {
		t.Fatalf("CreateAPIKeyForUser() error = %v", errCreateKey)
	}
	if _, errCreateKey := repo.CreateAPIKey(ctx, APIKeyEntryUpdate{APIKey: "admin-key"}); errCreateKey != nil {
		t.Fatalf("CreateAPIKey() error = %v", errCreateKey)
	}

	check := func(key, provider, target, alias string, want bool) {
		t.Helper()
		checkPrice, errPolicy := repo.DispatchPriceCheck(ctx, key, alias)
		if errPolicy != nil {
			t.Fatal(errPolicy)
		}
		got := true
		var errCheck error
		if checkPrice != nil {
			got, errCheck = checkPrice(provider, target)
		}
		if errCheck != nil || got != want {
			t.Fatalf("dispatch %s/%s = %v, %v; want %v", provider, target, got, errCheck, want)
		}
	}
	check(userKey, "openai", "gpt-new", "", true)
	if _, errSet := repo.KVSet(ctx, billingSettingsKVKey, []byte(`{"allow_unpriced_models":false}`), 0, KVSetModeAlways); errSet != nil {
		t.Fatalf("seed legacy settings: %v", errSet)
	}
	if settings, errGet := repo.GetBillingSettings(ctx); errGet != nil || !settings.AllowUnpricedModels {
		t.Fatalf("legacy settings = %+v, error = %v, want unpriced models allowed", settings, errGet)
	}
	allow := false
	if _, errSettings := repo.UpdateBillingSettings(ctx, BillingSettingsPatch{AllowUnpricedModels: &allow}); errSettings != nil {
		t.Fatalf("UpdateBillingSettings() error = %v", errSettings)
	}
	check("admin-key", "openai", "gpt-new", "", true)
	if _, _, errAccess := repo.AllowedDispatchIDsForAPIKeyModel(ctx, userKey, "friendly"); errAccess != nil {
		t.Fatalf("unpriced alias failed access check: %v", errAccess)
	}

	// An explicit zero price is a configured price.
	if _, errCreate := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{Provider: "openai", Model: "GPT-New", Enabled: true}); errCreate != nil {
		t.Fatalf("CreateBillingModelPrice() error = %v", errCreate)
	}
	check(userKey, "openai", "gpt-new", "friendly(high)", true)
	check(userKey, "openai", "aistudio/gpt-new", "", true)
	check(userKey, "openai", "upstream", "gpt-new", true)
	check(userKey, "other", "gpt-new", "gpt-new", false)
	check(userKey, "openai", "gpt-other", "", false)
	if _, errCreate := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{Provider: "*", Model: "shared-*", Enabled: true}); errCreate != nil {
		t.Fatal(errCreate)
	}
	check(userKey, "other", "shared-test", "", true)
	check(userKey, "other", "upstream", "shared-alias", true)
	if _, errCreate := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{Provider: "plugin", Model: "acp/team/native", Enabled: true}); errCreate != nil {
		t.Fatal(errCreate)
	}
	check(userKey, "plugin", "team/native", "acp/team/native", true)
	allow = true
	if _, errSettings := repo.UpdateBillingSettings(ctx, BillingSettingsPatch{AllowUnpricedModels: &allow}); errSettings != nil {
		t.Fatalf("UpdateBillingSettings() error = %v", errSettings)
	}
	check(userKey, "openai", "gpt-other", "", true)

	broken := []byte(`{"allow_unpriced_models":false,"unpriced_policy_set":true,"report_timezone":42}`)
	if _, errSet := repo.KVSet(ctx, billingSettingsKVKey, broken, 0, KVSetModeAlways); errSet != nil {
		t.Fatal(errSet)
	}
	var typeErr *json.UnmarshalTypeError
	if checkPrice, errPolicy := repo.DispatchPriceCheck(ctx, userKey, "gpt-other"); checkPrice != nil || !errors.As(errPolicy, &typeErr) {
		t.Fatalf("corrupt settings: expected a policy decode error, got %v", errPolicy)
	}
}

func TestBillingChargeRecordsCostDiagnostics(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo, closeRepo := newBillingTestRepository(t, ctx)
	defer closeRepo()
	username := "diag@example.com"
	credits := 10.0
	user, errCreateUser := repo.CreateUser(ctx, UserUpdate{Username: &username, Credits: &credits})
	if errCreateUser != nil {
		t.Fatalf("CreateUser() error = %v", errCreateUser)
	}
	clientKey := "diag-key"
	if _, errCreateKey := repo.CreateAPIKeyForUser(ctx, user.ID, APIKeyUserUpdate{APIKey: &clientKey}); errCreateKey != nil {
		t.Fatalf("CreateAPIKeyForUser() error = %v", errCreateKey)
	}
	if _, errCreate := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{Provider: "openai", Model: "free-model", Enabled: true}); errCreate != nil {
		t.Fatalf("CreateBillingModelPrice(free) error = %v", errCreate)
	}
	if _, errCreate := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{Provider: "openai", Model: "paid-model", InputPricePerMillion: 1, Enabled: true}); errCreate != nil {
		t.Fatalf("CreateBillingModelPrice(paid) error = %v", errCreate)
	}
	for index, model := range []string{"free-model", "unpriced-model", "paid-model"} {
		payload := `{"timestamp":"2026-06-10T01:02:0` + string(rune('0'+index)) + `Z","provider":"openai","model":"` + model + `","api_key":"diag-key","request_id":"req-` + model + `","tokens":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}`
		if _, errUsage := repo.AppendUsage(ctx, payload, "192.0.2.10"); errUsage != nil {
			t.Fatalf("AppendUsage(%s) error = %v", model, errUsage)
		}
	}

	want := map[string]string{"free-model": BillingCostDiagnosticZeroPrice, "unpriced-model": BillingCostDiagnosticUnpricedModel, "paid-model": ""}
	all, errList := repo.ListBillingCharges(ctx, BillingChargeQuery{UserID: &user.ID, Limit: 10})
	if errList != nil {
		t.Fatalf("ListBillingCharges() error = %v", errList)
	}
	if len(all.Records) != 3 {
		t.Fatalf("charge count = %d, want 3", len(all.Records))
	}
	for _, record := range all.Records {
		if record.CostDiagnostic != want[record.Model] {
			t.Fatalf("%s cost_diagnostic = %q, want %q", record.Model, record.CostDiagnostic, want[record.Model])
		}
		if want[record.Model] != "" && !strings.Contains(string(record.PriceSnapshot), want[record.Model]) {
			t.Fatalf("%s snapshot = %s, want diagnostic", record.Model, record.PriceSnapshot)
		}
	}
	flagged, errFlagged := repo.ListBillingCharges(ctx, BillingChargeQuery{CostDiagnostic: "any", Limit: 10})
	if errFlagged != nil || flagged.Total != 2 {
		t.Fatalf("diagnostic filter total = %d err = %v, want 2", flagged.Total, errFlagged)
	}
	unpriced, errUnpriced := repo.ListBillingCharges(ctx, BillingChargeQuery{CostDiagnostic: BillingCostDiagnosticUnpricedModel, Limit: 10})
	if errUnpriced != nil || unpriced.Total != 1 || unpriced.Records[0].Model != "unpriced-model" {
		t.Fatalf("unpriced filter = %+v err = %v", unpriced, errUnpriced)
	}
}

func TestBillingChargeQuantizesAndItemizesCost(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo, closeRepo := newBillingTestRepository(t, ctx)
	defer closeRepo()
	username := "itemized@example.com"
	credits := 1.0
	user, errCreateUser := repo.CreateUser(ctx, UserUpdate{Username: &username, Credits: &credits})
	if errCreateUser != nil {
		t.Fatalf("CreateUser() error = %v", errCreateUser)
	}
	clientKey := "itemized-key"
	if _, errCreateKey := repo.CreateAPIKeyForUser(ctx, user.ID, APIKeyUserUpdate{APIKey: &clientKey}); errCreateKey != nil {
		t.Fatalf("CreateAPIKeyForUser() error = %v", errCreateKey)
	}
	if _, errCreate := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{Provider: "codex", Model: "gpt-5.5", InputPricePerMillion: 1.25, OutputPricePerMillion: 10, CacheReadPricePerMillion: 0.125, Enabled: true}); errCreate != nil {
		t.Fatalf("CreateBillingModelPrice() error = %v", errCreate)
	}
	// 1 uncached input token at $1.25/M costs 0.00000125; 1 cache read at $0.125/M costs 0.000000125.
	payload := `{"timestamp":"2026-06-10T01:02:03Z","provider":"codex","executor_type":"CodexExecutor","model":"gpt-5.5","api_key":"itemized-key","request_id":"req-itemized","tokens":{"input_tokens":2,"output_tokens":3,"reasoning_tokens":1,"cache_read_tokens":1,"cache_read_tokens_present":true,"total_tokens":5}}`
	if _, errUsage := repo.AppendUsage(ctx, payload, "192.0.2.10"); errUsage != nil {
		t.Fatalf("AppendUsage() error = %v", errUsage)
	}
	charges, errCharges := repo.ListBillingCharges(ctx, BillingChargeQuery{UserID: &user.ID, Limit: 10})
	if errCharges != nil || len(charges.Records) != 1 {
		t.Fatalf("ListBillingCharges() = %+v err = %v", charges, errCharges)
	}
	charge := charges.Records[0]
	// Raw total 0.000031375 rounds to 8 decimals.
	if charge.Amount != 0.00003138 {
		t.Fatalf("amount = %.12f, want 0.00003138", charge.Amount)
	}
	if charge.BalanceAfter != 0.99996862 {
		t.Fatalf("balance_after = %.12f, want 0.99996862", charge.BalanceAfter)
	}
	if charge.BilledCacheReadTokens == nil || *charge.BilledCacheReadTokens != 1 || charge.BilledReasoningTokens == nil || *charge.BilledReasoningTokens != 1 || charge.BilledCacheWriteTokens == nil || *charge.BilledCacheWriteTokens != 0 {
		t.Fatalf("billed tokens = %v/%v/%v", charge.BilledCacheReadTokens, charge.BilledCacheWriteTokens, charge.BilledReasoningTokens)
	}
	var cost BillingCostBreakdown
	if errUnmarshal := json.Unmarshal(charge.CostBreakdown, &cost); errUnmarshal != nil {
		t.Fatalf("cost_breakdown = %s err = %v", charge.CostBreakdown, errUnmarshal)
	}
	if cost.Total != charge.Amount || cost.Items["input"].Tokens != 1 || cost.Items["cache_read"].Tokens != 1 || cost.Items["output"].Tokens != 3 {
		t.Fatalf("cost_breakdown = %+v", cost)
	}
}

func TestLegacyChargeDiagnosticPagination(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		repo, closeRepo := newBillingTestRepository(t, t.Context())
		defer closeRepo()
		checkLegacyChargeDiagnosticPagination(t, repo)
	})
	t.Run("postgres", func(t *testing.T) {
		checkLegacyChargeDiagnosticPagination(t, newPostgresQuiescenceRepository(t))
	})
}

func checkLegacyChargeDiagnosticPagination(t *testing.T, repo *Repository) {
	t.Helper()
	rows := []BillingChargeRecord{
		{ID: "legacy", MatchedPriceRule: "default:zero"},
		{ID: "current", MatchedPriceRule: "default:zero", CostDiagnostic: BillingCostDiagnosticUnpricedModel},
		{ID: "paid", MatchedPriceRule: "default:zero", Amount: 2},
		{ID: "free", MatchedPriceRule: "openai:free:*:0", CostDiagnostic: BillingCostDiagnosticZeroPrice},
		{ID: "unmarked", MatchedPriceRule: "openai:free:*:0"},
	}
	for i := range rows {
		rows[i].UsageID = uint(i + 1)
		rows[i].PayloadHash = rows[i].ID
		rows[i].PriceSnapshot = JSONB(`{"legacy":true}`)
		rows[i].BalanceAfter = 42
		rows[i].Provider = "legacy-provider"
	}
	if err := repo.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for filter, want := range map[string]int64{"": 5, "any": 3, "unpriced_model": 2, "zero_price": 1} {
		inferred := 0
		for offset := 0; offset < int(want); offset++ {
			got, err := repo.ListBillingCharges(t.Context(), BillingChargeQuery{Provider: "legacy-provider", CostDiagnostic: filter, Limit: 1, Offset: offset})
			if err != nil || got.Total != want || len(got.Records) != 1 {
				t.Fatalf("filter=%q offset=%d: %+v %v", filter, offset, got, err)
			}
			r := got.Records[0]
			if r.CostDiagnosticInferred {
				inferred++
				if r.ID != "legacy" || r.CostDiagnostic != BillingCostDiagnosticUnpricedModel || r.BalanceAfter != 42 {
					t.Fatalf("bad inference: %+v", r)
				}
			}
		}
		if (filter == "zero_price" && inferred != 0) || (filter != "zero_price" && inferred != 1) {
			t.Fatalf("%s: inferred %d records", filter, inferred)
		}
	}
	var stored BillingChargeRecord
	if err := repo.db.Where("id = ?", "legacy").First(&stored).Error; err != nil || stored.CostDiagnostic != "" || stored.BalanceAfter != 42 || !strings.Contains(string(stored.PriceSnapshot), "legacy") {
		t.Fatalf("ledger changed: %+v %v", stored, err)
	}
}
