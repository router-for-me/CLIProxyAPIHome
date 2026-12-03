package dynamic

import (
	"context"
	"fmt"
	"strings"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/tidwall/gjson"
)

func TestHandleAuthDecisionsUsesPublishedCapability(t *testing.T) {
	runtime, _ := newConcurrencyDispatchRuntime(t, nil)
	t.Cleanup(runtime.Stop)
	auth := &coreauth.Auth{ID: t.Name(), Provider: "test-native", Status: coreauth.StatusActive}
	if _, errRegister := runtime.CoreManager().Register(t.Context(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	const request = `{"type":"auth","model":"decision-router","concurrency_protocol":1,"scheduler_context":{"entry_protocol":"openai-decisions"},"headers":{"x-api-key":"dispatch-client-key"}}`
	for _, supported := range []bool{false, true} {
		reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "decision-router", SupportsDecisions: supported}})
		runtime.CoreManager().RefreshSchedulerEntry(auth.ID)
		reply := handleAuth(t.Context(), protocolOneDispatchEnv(runtime, "decisions-wire"), []string{"RPOP", "auth", request})
		if reply.AccountedAdmission != supported {
			t.Errorf("supports_decisions=%t: admission=%t, reply=%s", supported, reply.AccountedAdmission, reply.BulkString)
		}
	}
}

func TestHandleAuthCodexDecisionsPublishesCapability(t *testing.T) {
	repo, runtime := newAliasHintRESPRuntime(t)
	if _, err := repo.CreateAPIKey(t.Context(), cluster.APIKeyEntryUpdate{APIKey: "dispatch-client-key"}); err != nil {
		t.Fatal(err)
	}
	auth := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "codex", Status: coreauth.StatusActive,
		Metadata: map[string]any{
			"type": "codex", "access_token": "fixture", "refresh_token": "refresh-fixture", "decisions_enabled": true,
			"use_siwc": true, "siwc": map[string]any{"access_token": "nested-fixture", "refresh_token": "nested-refresh-fixture"},
		}}
	record, err := repo.UpsertAuth(t.Context(), auth, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(record.UUID) })
	if err := runtime.ReloadAuths(t.Context()); err != nil {
		t.Fatal(err)
	}
	runtime.SetConcurrencyAdmitter(&concurrencyDispatchAdmitter{defaultAccounted: true})
	const request = `{"type":"auth","model":"gpt-6-luna","concurrency_protocol":1,"scheduler_context":{"entry_protocol":"openai-decisions"},"headers":{"x-api-key":"dispatch-client-key"}}`
	reply := handleAuth(t.Context(), protocolOneDispatchEnv(runtime, "codex-decisions-wire"), []string{"RPOP", "auth", request})
	wire := gjson.ParseBytes(reply.BulkString)
	if !reply.AccountedAdmission || wire.Get("model").String() != "gpt-6-luna" || !wire.Get("model_info.supports_decisions").Bool() || !wire.Get("auth.metadata.decisions_enabled").Bool() {
		t.Fatalf("Decisions dispatch missing opted-in Luna capability (admitted: %t)", reply.AccountedAdmission)
	}
	if wire.Get("auth.metadata.refresh_token").Exists() {
		t.Fatal("dispatch exposed refresh token")
	}
	if wire.Get("auth.metadata.siwc").Exists() || wire.Get("auth.metadata.use_siwc").Exists() || wire.Get("auth.metadata.access_token").String() != "fixture" {
		t.Fatal("Decisions dispatch must use the outer token tracked by Home")
	}

	auth.ID, auth.Index = record.UUID, record.UUID
	delete(auth.Metadata, "decisions_enabled")
	runtime.CoreManager().SetFullAuthResolver(decisionsFullAuthFixture{auth: auth})
	reply = handleAuth(t.Context(), protocolOneDispatchEnv(runtime, "codex-decisions-wire-stale"), []string{"RPOP", "auth", request})
	if reply.AccountedAdmission || gjson.GetBytes(reply.BulkString, "model_info.supports_decisions").Exists() {
		t.Fatal("stale model publication overrode the hydrated credential's opt-in")
	}
	runtime.SetClusterAdapter(cluster.NewRuntimeAdapter(repo, ""))
	if _, err := repo.UpsertAuth(t.Context(), auth, "test"); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ReloadAuths(t.Context()); err != nil {
		t.Fatal(err)
	}
	reply = handleAuth(t.Context(), protocolOneDispatchEnv(runtime, "codex-decisions-wire-disabled"), []string{"RPOP", "auth", request})
	if reply.AccountedAdmission || gjson.GetBytes(reply.BulkString, "model_info.supports_decisions").Exists() {
		t.Fatal("dispatch admitted a credential after Decisions was disabled")
	}
}

type decisionsFullAuthFixture struct{ auth *coreauth.Auth }

func (f decisionsFullAuthFixture) GetFullAuth(context.Context, string) (*coreauth.Auth, error) {
	return f.auth.Clone(), nil
}

func TestHandleAuthDevinAndCopilotWireFormat(t *testing.T) {
	const (
		devinSource   = "devin/swe-2"
		copilotSource = "copilot/gpt-5.3-codex"
		copilotBase   = "https://api.enterprise.githubcopilot.com"
	)

	t.Run("devin RPOP ordinary and stream", func(t *testing.T) {
		runtime, _ := newConcurrencyDispatchRuntime(t, nil)
		t.Cleanup(runtime.Stop)
		cfg := runtime.Config()
		cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{
			"devin": {{Name: devinSource, Alias: "team/chat", Fork: true, ForceMapping: true}},
		}
		runtime.CoreManager().SetOAuthModelAlias(cfg.OAuthModelAlias)

		auth := &coreauth.Auth{
			ID:         "devin-wire-auth",
			Index:      "devin-wire-auth",
			Provider:   "devin",
			Prefix:     "team",
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"auth_kind": "oauth", "api_key": "devin-token"},
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "devin", []*registry.ModelInfo{
			{
				ID:                 "team/chat",
				SourceModelID:      devinSource,
				MetadataModelID:    "swe-2",
				ResponseModelAlias: "team/chat",
				Type:               "devin",
				ContextLength:      400000,
			},
			{
				ID:                 "team/team/chat",
				SourceModelID:      devinSource,
				MetadataModelID:    "swe-2",
				ResponseModelAlias: "team/chat",
				Type:               "devin",
				ContextLength:      400000,
			},
		})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, errRegister := runtime.CoreManager().Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}

		for _, stream := range []bool{false, true} {
			for _, route := range []string{"team/chat(high)", "team/team/chat(high)"} {
				t.Run(fmt.Sprintf("stream=%t/%s", stream, route), func(t *testing.T) {
					req := fmt.Sprintf(
						`{"type":"auth","model":%q,"concurrency_protocol":1,"scheduler_context":{"stream":%t},"headers":{"x-api-key":"dispatch-client-key"}}`,
						route, stream,
					)
					reply := handleAuth(t.Context(), protocolOneDispatchEnv(runtime, "devin-wire"), []string{"RPOP", "auth", req})
					raw := string(reply.BulkString)
					if gjson.Get(raw, "error").Exists() || !reply.AccountedAdmission {
						t.Fatalf("unexpected error reply: %s", raw)
					}
					if got := gjson.Get(raw, "model").String(); got != devinSource+"(high)" {
						t.Errorf("model = %q, want %q", got, devinSource+"(high)")
					}
					if got := gjson.Get(raw, "model_info.id").String(); got != devinSource {
						t.Errorf("model_info.id = %q, want %q", got, devinSource)
					}
					if got := gjson.Get(raw, "model_info.context_length").Int(); got != 400000 {
						t.Errorf("model_info.context_length = %d, want 400000", got)
					}
					if !gjson.Get(raw, "force_mapping").Bool() || gjson.Get(raw, "original_alias").String() != "team/chat" {
						t.Errorf("force_mapping=%v original_alias=%q, want true / team/chat", gjson.Get(raw, "force_mapping").Bool(), gjson.Get(raw, "original_alias").String())
					}
					for _, forbidden := range []string{"source_model_id", "metadata_model_id", "response_model_alias", "SourceModelID", "MetadataModelID", "ResponseModelAlias"} {
						if strings.Contains(raw, forbidden) {
							t.Errorf("forbidden internal field %q leaked in reply: %s", forbidden, raw)
						}
					}
				})
			}
		}
	})

	t.Run("copilot dispatch payload omits supported_endpoints and internal fields", func(t *testing.T) {
		result := &home.DispatchResult{
			Model:         copilotSource + "(high)",
			Provider:      "copilot",
			ForceMapping:  true,
			OriginalAlias: "friendly",
			ModelInfo: &home.DispatchModelInfo{
				ID:            copilotSource,
				Type:          "copilot",
				ContextLength: 524288,
				Thinking:      &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}},
			},
			Auth: &coreauth.Auth{
				ID:       "copilot-wire-auth",
				Index:    "copilot-wire-auth",
				Provider: "copilot",
				Metadata: map[string]any{
					"access_token":        "short-token",
					"refresh_token":       "secret-github-token",
					"base_url":            copilotBase,
					"copilot_catalog":     map[string]any{"models": []string{"gpt-5.3-codex"}},
					"supported_endpoints": []string{"/responses"},
				},
			},
			Concurrency: home.ConcurrencyAdmissionResult{CredentialID: "copilot-wire-auth", Model: copilotSource},
		}
		unaccounted, accounted, errPrepare := prepareDispatchResponse(result, "dispatch-client-key", &config.Config{})
		if errPrepare != nil {
			t.Fatal(errPrepare)
		}
		for _, payload := range [][]byte{unaccounted, accounted} {
			raw := string(payload)
			if got := gjson.Get(raw, "model").String(); got != copilotSource+"(high)" {
				t.Errorf("model = %q, want %q", got, copilotSource+"(high)")
			}
			if got := gjson.Get(raw, "model_info.id").String(); got != copilotSource {
				t.Errorf("model_info.id = %q, want %q", got, copilotSource)
			}
			if got := gjson.Get(raw, "model_info.context_length").Int(); got != 524288 {
				t.Errorf("model_info.context_length = %d, want 524288", got)
			}
			if !gjson.Get(raw, "force_mapping").Bool() || gjson.Get(raw, "original_alias").String() != "friendly" {
				t.Errorf("force_mapping=%v original_alias=%q, want true / friendly", gjson.Get(raw, "force_mapping").Bool(), gjson.Get(raw, "original_alias").String())
			}
			if got := gjson.Get(raw, "auth.metadata.base_url").String(); got != copilotBase {
				t.Errorf("auth.metadata.base_url = %q, want %q", got, copilotBase)
			}
			for _, forbidden := range []string{"supported_endpoints", "copilot_catalog", "refresh_token", "source_model_id", "metadata_model_id", "response_model_alias"} {
				if strings.Contains(raw, forbidden) {
					t.Errorf("forbidden field %q leaked in dispatch payload: %s", forbidden, raw)
				}
			}
		}
	})
}
