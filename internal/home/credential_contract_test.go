package home

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	auth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"gopkg.in/yaml.v3"
)

func TestDispatchUsesSDKCredentialFeedback(t *testing.T) {
	const body = `{"error":{"code":"subscription_sharing_usage_limit_exceeded","type":"usage_limit_reached","resets_in_seconds":2700}}`
	for _, tc := range []struct {
		name, body, extra string
		account           bool
	}{
		{"model failure without a retry field", body, "", false},
		{"account scope with a provider reset", body, `,"credential_scope":true`, true},
		{"account scope with a retry interval", "opaque provider response", `,"credential_scope":true,"retry_after_ns":2700000000000`, true},
		{"explicit model scope", body, `,"credential_scope":false,"retry_after_ns":2700000000000`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &auth.Auth{ID: t.Name(), Index: "fixture", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": "test-value"}}
			rt := newUsageResultTestRuntime(t, a)
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: "contract-a"}, {ID: "contract-b"}})
			rt.CoreManager().RefreshSchedulerEntry(a.ID)
			t.Cleanup(func() { reg.UnregisterClient(a.ID) })
			dispatch := func(model string) error { _, err := rt.DispatchForAPIKey(t.Context(), model, nil, ""); return err }
			if err := dispatch("contract-b"); err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC().Add(-time.Second)
			payload := fmt.Sprintf(`{"provider":"codex","model":"contract-a","auth_index":"fixture","execution_id":"one","timestamp":%q,"failed":true,"fail":{"status_code":429,"body":%q%s}}`, at.Format(time.RFC3339Nano), tc.body, tc.extra)
			if err := rt.RecordUsagePayload(t.Context(), payload); err != nil {
				t.Fatal(err)
			}
			if err := rt.ApplyUsagePayloadFeedback(t.Context(), payload); err != nil {
				t.Fatal(err)
			}
			state, _ := rt.CoreManager().GetByID(a.ID)
			m := state.ModelStates["contract-a"]
			if m == nil || !m.NextRetryAfter.Equal(at.Add(45*time.Minute)) {
				t.Fatalf("deadline after replay: %+v", m)
			}
			if err := dispatch("contract-a"); err == nil {
				t.Fatal("reporting model dispatch succeeded")
			}
			if err := dispatch("contract-b"); (err != nil) != tc.account {
				t.Fatalf("sibling dispatch=%v, account=%t", err, tc.account)
			}
		})
	}
}

func TestStoredCredentialsUseCurrentSDKOptions(t *testing.T) {
	for _, tc := range []struct {
		provider string
		options  map[string]any
		want     map[string]string
	}{
		{"codex", map[string]any{"disable-image-generation": true}, map[string]string{"codex_disable_image_generation": "true"}},
		{"claude", map[string]any{"cloak": map[string]any{"entrypoint": "sdk-cli", "system-prompt-prefix": "fixture", "cache-ttl": "5m"}}, map[string]string{"cloak_entrypoint": "sdk-cli", "cloak_system_prompt_prefix": "fixture", "cloak_cache_ttl": "5m"}},
	} {
		original := &auth.Auth{ID: "existing-row", Index: "stored-index", Provider: tc.provider, Metadata: map[string]any{"credential_options": tc.options}}
		dispatch, err := SanitizeAuthForDownstream(original, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, want := range tc.want {
			if got := dispatch.Attributes[k]; got != want {
				t.Errorf("%s.%s=%q, want %q", tc.provider, k, got, want)
			}
		}
		if original.Attributes != nil || dispatch.ID != original.ID || dispatch.Index != original.Index {
			t.Fatal("execution projection changed stored identity or attributes")
		}
	}
}

func TestModelRebindOverrideUsesExistingClusterBinding(t *testing.T) {
	var cfg config.Config
	if err := yaml.Unmarshal([]byte("config-version: 8\nrouting:\n  strategy: fill-first\n  session-affinity: true\n  session-affinity-rebind-on: any\n  session-affinity-rebind-on-models: [bound-model]\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	store := auth.NewSessionCache(time.Hour)
	defer store.Stop()
	selector := selectorFromConfig(&cfg, store)
	a := &auth.Auth{ID: "a", Provider: "codex", Status: auth.StatusActive}
	b := &auth.Auth{ID: "b", Provider: "codex", Status: auth.StatusActive}
	opts := auth.Options{Headers: http.Header{"X-Session-Id": {"test-session"}}}
	if picked, err := selector.Pick(t.Context(), "codex", "bound-model", opts, []*auth.Auth{a}); err != nil || picked != a {
		t.Fatalf("initial selection %v, %v", picked, err)
	}
	a.ModelStates = map[string]*auth.ModelState{"bound-model": {Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour), LastError: &auth.Error{HTTPStatus: 503}}}
	if picked, err := selector.Pick(t.Context(), "codex", "bound-model", opts, []*auth.Auth{a, b}); err == nil || picked != nil {
		t.Fatalf("changed bound credential: %v, %v", picked, err)
	}
	a.ModelStates = nil
	if picked, err := selector.Pick(t.Context(), "codex", "bound-model", opts, []*auth.Auth{a, b}); err != nil || picked != a {
		t.Fatalf("lost original binding: %v, %v", picked, err)
	}
}

func TestOlderInFlightSuccessKeepsNewerModelCooldown(t *testing.T) {
	a := &auth.Auth{ID: "in-flight", Index: "in-flight", Provider: "codex", Status: auth.StatusActive}
	rt := newUsageResultTestRuntime(t, a)
	base := time.Now().UTC().Add(-time.Minute)
	quota := fmt.Sprintf(`{"provider":"codex","model":"model","auth_index":"in-flight","timestamp":%q,"failed":true,"fail":{"status_code":429,"credential_scope":false,"retry_after_ns":2700000000000}}`, base.Format(time.RFC3339Nano))
	if err := rt.RecordUsagePayload(t.Context(), quota); err != nil {
		t.Fatal(err)
	}
	success := func(start time.Time) error {
		return rt.RecordUsagePayload(t.Context(), fmt.Sprintf(`{"provider":"codex","model":"model","auth_index":"in-flight","timestamp":%q,"latency_ms":2000,"failed":false}`, start.Format(time.RFC3339Nano)))
	}
	if err := success(base.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	saved, _ := rt.CoreManager().GetByID(a.ID)
	if !saved.ModelStates["model"].Quota.Exceeded {
		t.Fatal("late in-flight success cleared another execution's quota")
	}
	if err := success(base.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	saved, _ = rt.CoreManager().GetByID(a.ID)
	if saved.ModelStates["model"].Quota.Exceeded {
		t.Fatal("new successful request did not clear model cooldown")
	}
}

func TestAntigravityFeedbackMergesScopeAndRetryHints(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	deadline := at.Add(45 * time.Minute)
	body := fmt.Sprintf(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","domain":"cloudcode-pa.googleapis.com","metadata":{"quotaResetTimeStamp":%q}}]}}`, deadline.Format(time.RFC3339Nano))
	for _, tc := range []struct {
		name, fields string
		want         time.Duration
	}{
		{"provider reset", "", 45 * time.Minute},
		{"scope only", `,"credential_scope":false`, 45 * time.Minute},
		{"explicit duration", `,"retry_after_ns":120000000000`, 2 * time.Minute},
		{"explicit zero uses the SDK floor", `,"retry_after_ns":0`, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "antigravity-hints"
			rt := newUsageResultTestRuntime(t, &auth.Auth{ID: id, Index: id, Provider: "antigravity", Status: auth.StatusActive})
			payload := fmt.Sprintf(`{"provider":"antigravity","model":"gemini","auth_index":%q,"timestamp":%q,"failed":true,"fail":{"status_code":429,"body":%q%s}}`, id, at.Format(time.RFC3339Nano), body, tc.fields)
			if err := rt.RecordUsagePayload(t.Context(), payload); err != nil {
				t.Fatal(err)
			}
			saved, _ := rt.CoreManager().GetByID(id)
			if state := saved.ModelStates["gemini"]; state == nil || !state.NextRetryAfter.Equal(at.Add(tc.want)) {
				t.Fatalf("model state = %+v, want deadline %v", state, at.Add(tc.want))
			}
		})
	}
}

func TestLateCredentialFeedbackDoesNotCountASecondRequest(t *testing.T) {
	const id = "late-credential-report"
	rt := newUsageResultTestRuntime(t, &auth.Auth{ID: id, Index: id, Provider: "antigravity", Status: auth.StatusActive})
	now := time.Now().UTC()
	success := fmt.Sprintf(`{"auth_index":%q,"model":"m","provider":"antigravity","execution_id":"completed","timestamp":%q,"fail":{"status_code":200}}`, id, now.Add(-time.Second).Format(time.RFC3339Nano))
	late := fmt.Sprintf(`{"auth_index":%q,"model":"m","provider":"antigravity","execution_id":"late","timestamp":%q,"failed":true,"fail":{"status_code":403,"code":"tos_violation","credential_scope":true,"state_only":true}}`, id, now.Format(time.RFC3339Nano))
	for _, payload := range []string{success, late} {
		if err := rt.RecordUsagePayload(t.Context(), payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := rt.ApplyUsagePayloadFeedback(t.Context(), late); err != nil {
		t.Fatal(err)
	}
	a, _ := rt.CoreManager().GetByID(id)
	if !a.Disabled || a.Success != 1 || a.Failed != 0 {
		t.Fatalf("after replay: disabled=%t success=%d failed=%d", a.Disabled, a.Success, a.Failed)
	}
}
