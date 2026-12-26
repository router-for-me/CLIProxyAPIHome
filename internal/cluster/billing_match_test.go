package cluster

import (
	"context"
	"testing"
)

func TestBillingPriceMatchingPrefersSpecificRules(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo, closeRepo := newBillingTestRepository(t, ctx)
	defer closeRepo()
	for _, update := range []BillingModelPriceUpdate{
		{Provider: "*", Model: "*", InputPricePerMillion: 1, Enabled: true},
		{Provider: "*", Model: "gemini-3.5-flash", InputPricePerMillion: 2, Enabled: true},
		{Provider: "antigravity", Model: "gemini-*", InputPricePerMillion: 3, Enabled: true},
		{Provider: "antigravity", Model: "gemini-3.5-*", InputPricePerMillion: 4, Enabled: true},
		{Provider: "antigravity", Model: "Gemini-3.5-Flash-Low", InputPricePerMillion: 5, Enabled: true},
		{Provider: "antigravity", Model: "gemini-3.5-pro", InputPricePerMillion: 6, Enabled: true},
	} {
		if _, errCreate := repo.CreateBillingModelPrice(ctx, update); errCreate != nil {
			t.Fatalf("CreateBillingModelPrice(%+v) error = %v", update, errCreate)
		}
	}
	db, _ := repo.database()
	for _, tt := range []struct {
		name, provider, model, alias string
		wantPrice                    float64
		wantMatch, wantSource        string
	}{
		{"exact case-insensitive", "antigravity", "gemini-3.5-flash-low", "", 5, BillingPriceMatchExact, billingPriceModelSourceModel},
		{"longest pattern", "antigravity", "gemini-3.5-flash-unc", "", 4, BillingPriceMatchModelPattern, billingPriceModelSourceModel},
		{"shorter pattern", "antigravity", "gemini-4-argon", "", 3, BillingPriceMatchModelPattern, billingPriceModelSourceModel},
		{"exact alias beats model pattern", "antigravity", "gemini-3-flash-agent", "gemini-3.5-pro", 6, BillingPriceMatchExact, billingPriceModelSourceAlias},
		{"any provider exact", "vertex", "gemini-3.5-flash", "", 2, BillingPriceMatchAnyProvider, billingPriceModelSourceModel},
		{"any provider catch-all", "vertex", "glm-5.3", "", 1, BillingPriceMatchAnyProviderModelPattern, billingPriceModelSourceModel},
	} {
		t.Run(tt.name, func(t *testing.T) {
			usage := &UsageRecord{Provider: tt.provider, Model: tt.model, Alias: tt.alias, InputTokens: 10}
			_, snapshot, errSnapshot := billingPriceSnapshotForUsage(ctx, db, usage)
			if errSnapshot != nil {
				t.Fatalf("billingPriceSnapshotForUsage() error = %v", errSnapshot)
			}
			if snapshot.InputPricePerMillion != tt.wantPrice || snapshot.PriceMatch != tt.wantMatch || snapshot.PriceModelSource != tt.wantSource {
				t.Fatalf("snapshot = price %v match %q source %q, want %v %q %q", snapshot.InputPricePerMillion, snapshot.PriceMatch, snapshot.PriceModelSource, tt.wantPrice, tt.wantMatch, tt.wantSource)
			}
		})
	}
}

func TestBillingPricePatternValidationAndDispatchGate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo, closeRepo := newBillingTestRepository(t, ctx)
	defer closeRepo()
	for _, update := range []BillingModelPriceUpdate{
		{Provider: "openai", Model: "gpt-*-mini", Enabled: true},
		{Provider: "open*", Model: "gpt", Enabled: true},
	} {
		if _, errCreate := repo.CreateBillingModelPrice(ctx, update); errCreate == nil {
			t.Fatalf("CreateBillingModelPrice(%+v) accepted an invalid wildcard", update)
		}
	}
	if _, errCreate := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{Provider: "codex", Model: "codex-*", Enabled: true}); errCreate != nil {
		t.Fatalf("CreateBillingModelPrice(pattern) error = %v", errCreate)
	}
	db, _ := repo.database()
	if priced, errPriced := billingModelHasEnabledPrice(ctx, db, "codex", "codex-auto-review", ""); errPriced != nil || !priced {
		t.Fatalf("billingModelHasEnabledPrice(pattern) = %v, %v", priced, errPriced)
	}
	if priced, errPriced := billingModelHasEnabledPrice(ctx, db, "codex", "gpt-5.5", ""); errPriced != nil || priced {
		t.Fatalf("billingModelHasEnabledPrice(unpriced) = %v, %v", priced, errPriced)
	}
}

func TestBillingPriceMatchingStripsThinkingSuffix(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, closeRepo := newBillingTestRepository(t, ctx)
	defer closeRepo()
	db, errDB := repo.database()
	if errDB != nil {
		t.Fatal(errDB)
	}
	for _, model := range []string{"gpt-5", "gpt-5(high)", "acp/team/native", "acp/team/native(high)", "only(high)"} {
		if _, errPrice := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{
			Provider: "plugin", Model: model, RequestPrice: 1, Enabled: true,
		}); errPrice != nil {
			t.Fatal(errPrice)
		}
	}
	for _, tc := range []struct {
		name, model, alias, payload, want string
	}{
		{"model", "gpt-5(high)", "", "", "gpt-5"},
		{"xhigh", "gpt-5(xhigh)", "", "", "gpt-5"},
		{"channel", "team/gpt-5(xhigh)", "", "", "gpt-5"},
		{"alias", "upstream", "gpt-5(xhigh)", "", "gpt-5"},
		{"ACP", "team/native", "acp/team/native(high)", "", "acp/team/native"},
		{"suffix only", "only(high)", "only(high)", "", ""},
		{"suffix only alias", "other", "only(high)", "", ""},
		{"requested model", "other", "", `{"requested_model":"gpt-5(xhigh)"}`, "gpt-5"},
		{"response model", "other", "", `{"response_model":"gpt-5(high)"}`, "gpt-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := &UsageRecord{Provider: "plugin", ExecutorType: "plugin:plugin", Model: tc.model, Alias: tc.alias, PayloadJSON: JSONB(tc.payload)}
			if tc.payload == "" {
				allowed, errCheck := billingModelHasEnabledPrice(ctx, db, usage.Provider, tc.model, tc.alias)
				if errCheck != nil || allowed != (tc.want != "") {
					t.Fatalf("admission = %v, err=%v, want price %q", allowed, errCheck, tc.want)
				}
			}
			price, _, errPrice := billingPriceSnapshotForUsage(ctx, db, usage)
			if errPrice != nil {
				t.Fatal(errPrice)
			}
			var got string
			if price != nil {
				got = price.Model
			}
			if got != tc.want {
				t.Fatalf("matched price %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCopilotPhasePriceModelSources(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	repo, closeRepo := newBillingTestRepository(t, ctx)
	defer closeRepo()
	for _, model := range []string{"copilot/selected", "copilot/served", "served-legacy", "copilot/served-legacy"} {
		if _, errPrice := repo.CreateBillingModelPrice(ctx, BillingModelPriceUpdate{
			Provider: "copilot", Model: model, InputPricePerMillion: 1, Enabled: true,
		}); errPrice != nil {
			t.Fatal(errPrice)
		}
	}
	db, errDB := repo.database()
	if errDB != nil {
		t.Fatal(errDB)
	}
	for _, tc := range []struct{ modelSource, response, priceModel, priceSource string }{
		{BillingModelSourceRequest, "served", "copilot/selected", billingPriceModelSourceModel},
		{BillingModelSourceResponse, "served", "copilot/served", billingPriceModelSourceResponseModel},
		{BillingModelSourceResponse, "served-legacy", "served-legacy", billingPriceModelSourceResponseModel},
		{BillingModelSourceResponse, "unpriced", "copilot/selected", billingPriceModelSourceModel},
	} {
		t.Run(tc.modelSource+"/"+tc.response, func(t *testing.T) {
			if _, errSettings := repo.UpdateBillingSettings(ctx, BillingSettingsPatch{ModelSource: &tc.modelSource}); errSettings != nil {
				t.Fatal(errSettings)
			}
			record := &UsageRecord{Provider: "copilot", Model: "copilot/selected", Alias: "friendly-fusion", InputTokens: 10,
				PayloadJSON: JSONB(`{"response_model":"` + tc.response + `"}`)}
			price, snapshot, errPrice := billingPriceSnapshotForUsage(ctx, db, record)
			if errPrice != nil || price == nil || price.Model != tc.priceModel || snapshot.PriceModelSource != tc.priceSource {
				t.Fatalf("price=%+v source=%q error=%v, want %q from %s", price, snapshot.PriceModelSource, errPrice, tc.priceModel, tc.priceSource)
			}
		})
	}
}
