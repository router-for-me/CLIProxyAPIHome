package cluster

import (
	"net/http"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
	"gopkg.in/yaml.v3"
)

func TestStoredCredentialOptionsApplyBeforeSelection(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		name := "opt-in"
		if !enabled {
			name = "opt-out"
		}
		t.Run(name, func(t *testing.T) {
			attrs := map[string]string{"source": "config:codex[fixture]", "api_key": "fixture"}
			if !enabled {
				attrs[coreauth.AttributeCodexAlphaSearch], attrs["websockets"] = "true", "true"
				attrs[sdk.AttributeHTTPToWebsockets] = "true"
			}
			a := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "codex", Attributes: attrs, Metadata: map[string]any{
				config.HomeCredentialConfigMetadataKey: map[string]any{"alpha-search": enabled, "websockets": enabled, "http-to-websockets": enabled},
				"credential_options":                   map[string]any{"alpha-search": !enabled, "websockets": !enabled, "http-to-websockets": !enabled},
			}}
			record, err := AuthToRecord(a)
			if err != nil {
				t.Fatal(err)
			}
			full, err := RecordToAuth(record)
			if err != nil {
				t.Fatal(err)
			}
			projected := authFromIndex(authIndexFromRecord(record, full))
			for _, got := range []*coreauth.Auth{full, projected} {
				view := &sdk.Auth{Provider: got.Provider, Attributes: got.Attributes, Metadata: got.Metadata}
				if sdk.CredentialPolicyAllows(sdk.CredentialPolicyCodexAlphaSearchV1, view) != enabled || sdk.AuthWebsocketsEnabled(view) != enabled || (view.Attributes[sdk.AttributeHTTPToWebsockets] == "true") != enabled {
					t.Errorf("projection=%t ignored the current SDK options before selection", got.RuntimeProjection)
				}
			}
		})
	}
}

func TestVertexOptionsAfterImportAndDatabaseUpgrade(t *testing.T) {
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(`api-keys:
  vertex:
    - name: fixture
      stream-function-call-arguments: true
      keys:
        - api-key: first
        - api-key: second
          stream-function-call-arguments: false
`), &cfg); err != nil {
		t.Fatal(err)
	}
	auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: &cfg, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator()})
	if err != nil || len(auths) != 2 {
		t.Fatalf("synthesis returned %d auths, err=%v", len(auths), err)
	}
	for i, a := range auths {
		out, errDispatch := home.SanitizeAuthForDownstream(a, nil)
		if errDispatch != nil || (out.Attributes["stream_function_call_arguments"] == "true") != (i == 0) {
			t.Fatalf("incorrect group/key override on key %d, err=%v", i, errDispatch)
		}
	}
	repo := newRefreshTestRepository(t)
	seed := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Status: coreauth.StatusActive, Provider: "vertex", Attributes: map[string]string{"auth_kind": "apikey"}, Metadata: map[string]any{
		config.HomeCredentialConfigMetadataKey: map[string]any{"openapi-location": "global", "stream-function-call-arguments": true, "refresh_token": "private", "future-option": "private"},
		"credential_options":                   map[string]any{"openapi": true},
	}}
	if _, errSave := repo.UpsertAuth(t.Context(), seed, "register"); errSave != nil {
		t.Fatal(errSave)
	}
	stored, _, errLoad := repo.GetAuth(t.Context(), seed.ID)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	out, errDispatch := home.SanitizeAuthForDownstream(stored, nil)
	if errDispatch != nil {
		t.Fatal(errDispatch)
	}
	if out.Attributes["openapi"] != "true" || out.Attributes["openapi_location"] != "global" || out.Attributes["stream_function_call_arguments"] != "true" {
		t.Fatal("old record did not adopt current SDK execution options")
	}
	options, _ := out.Metadata["credential_options"].(map[string]any)
	if out.Metadata[config.HomeCredentialConfigMetadataKey] != nil || options["refresh_token"] != nil || options["future-option"] != nil || stored.Metadata[config.HomeCredentialConfigMetadataKey] == nil {
		t.Fatal("dispatch exposed or overwrote the stored configuration")
	}
}

func TestRuntimeIndexSessionExpiry(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	full := &coreauth.Auth{ID: "auth", Index: "auth", Provider: "codex", Status: coreauth.StatusActive, NextRefreshAfter: now.Add(time.Minute), Metadata: map[string]any{
		"websockets": true, "use_siwc": true, "access_token": "outer", "expires_at": now.Add(-time.Hour).Format(time.RFC3339),
		"siwc": map[string]any{"access_token": "inner", "refresh_token": "private", "expires_at": now.Add(time.Hour).Format(time.RFC3339)},
	}}
	repo := newRefreshTestRepository(t)
	if _, err := repo.UpsertAuth(t.Context(), full, "register"); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"startup", "event"} {
		t.Run(mode, func(t *testing.T) {
			adapter := NewRuntimeAdapter(repo, "")
			var err error
			if mode == "startup" {
				err = adapter.LoadIndex(t.Context())
			} else {
				err = adapter.RefreshAuthIndex(t.Context(), full.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			auths := adapter.ListMinimalAuths()
			if len(auths) != 1 {
				t.Fatalf("loaded %d credentials, want 1", len(auths))
			}
			got := auths[0]
			if got.AuthKind() != full.AuthKind() || got.Attributes[sdk.AttributeAuthKind] != full.Attributes[sdk.AttributeAuthKind] {
				t.Fatal("projection must preserve the inferred kind without changing provider attributes")
			}
			if got.Metadata["access_token"] != nil || got.Metadata["siwc"] != nil || got.Metadata["websockets"] != true {
				t.Fatal("runtime projection lost websocket support or included token material")
			}
			if !got.NextRefreshAfter.Equal(full.NextRefreshAfter) {
				t.Errorf("next refresh = %v, want %v", got.NextRefreshAfter, full.NextRefreshAfter)
			}
			if expiry := got.RuntimeSessionExpiry.ForRequest(t.Context()); !expiry.Equal(now.Add(time.Hour)) {
				t.Errorf("SIWC expiry = %v", expiry)
			}
			if expiry := got.RuntimeSessionExpiry.ForRequest(t.Context(), http.Header{"User-Agent": {"codex_cli_rs/0.99.0"}}); !expiry.Equal(now.Add(-time.Hour)) {
				t.Errorf("outer expiry = %v", expiry)
			}
		})
	}
}

func TestStoredOAuthRoutingUsesCurrentSDK(t *testing.T) {
	repo := newRefreshTestRepository(t)
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetOAuthModelAlias(map[string][]config.OAuthModelAlias{"codex": {{Name: "global", Alias: "visible"}}})
	for _, key := range []string{"model-aliases", "model_aliases", "models"} {
		t.Run(key, func(t *testing.T) {
			id := "stored-" + key
			a := &coreauth.Auth{ID: id, Index: id, Provider: "codex", Status: coreauth.StatusDisabled, Disabled: true,
				Metadata: map[string]any{"type": "codex", "access_token": "outer", "refresh_token": "private", "proxy-url": "https://example.test",
					key: []any{map[string]any{"name": "actual", "alias": "visible", "force-mapping": true}}}}
			if _, err := repo.UpsertAuth(t.Context(), a, "register"); err != nil {
				t.Fatal(err)
			}
			stored, record, err := repo.GetAuth(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			minimal := authFromIndex(authIndexFromRecord(record, stored))
			for _, candidate := range []*coreauth.Auth{stored, minimal} {
				if candidate.ProxyURL != "https://example.test" || !candidate.Disabled || candidate.Status != coreauth.StatusDisabled {
					t.Fatal("projection lost proxy or replaced the operator disable state")
				}
				if got := manager.ResolveExecutionModel(candidate, "visible(high)"); got != "actual(high)" {
					t.Fatalf("projection=%v resolved %q", candidate.RuntimeProjection, got)
				}
			}
			downstream, err := home.SanitizeAuthForDownstream(stored, nil)
			if err != nil {
				t.Fatal(err)
			}
			if minimal.Metadata["access_token"] != nil || downstream.Attributes["model_aliases"] != "" || downstream.Metadata["model_aliases"] != nil || downstream.Metadata[key] != nil || downstream.Metadata["refresh_token"] != nil {
				t.Fatal("internal model aliases or grant material escaped projection")
			}
		})
	}
}
