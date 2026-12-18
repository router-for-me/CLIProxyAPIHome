package cluster

import (
	"errors"
	"testing"
	"time"

	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/watcher/synthesizer"
	"gopkg.in/yaml.v3"
)

func TestCredentialDefaultSurvivesStorageAndExport(t *testing.T) {
	const oldBase = "https://old.example.invalid/v1"
	const id = "600da171-729a-441f-94a7-0b32e8362d10"
	current := sdkconfig.DefaultCredentialBaseURL("meta")
	for _, tc := range []struct {
		name, explicit, want string
		legacyGroup          bool
	}{
		{name: "implicit", want: current},
		{name: "previous grouped record", want: current, legacyGroup: true},
		{name: "explicit old default", explicit: oldBase, want: oldBase},
		{name: "explicit current default", explicit: current, want: current},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := ""
			if tc.explicit != "" {
				base = "      base-url: " + tc.explicit + "\n"
			}
			raw := []byte("config-version: 8\napi-keys:\n  meta:\n    - name: fixture\n" + base + "      keys:\n        - id: " + id + "\n          api-key: fixture\n")
			var cfg config.Config
			if err := yaml.Unmarshal(raw, &cfg); err != nil {
				t.Fatal(err)
			}
			if err := cfg.NormalizeCredentials(); err != nil {
				t.Fatal(err)
			}
			if len(cfg.MetaKey) != 1 || cfg.MetaKey[0].BaseURL != tc.want {
				t.Fatal("Home did not resolve the SDK endpoint")
			}
			auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{
				Config: &cfg, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator(),
			})
			if err != nil || len(auths) != 1 || auths[0].ID != id || auths[0].Attributes["base_url"] != tc.want {
				t.Fatalf("generated credential lost its identity or endpoint: %v", err)
			}
			a := auths[0]
			if tc.explicit == "" {
				// Emulate a database written before the SDK changed its default.
				a.Attributes["base_url"] = oldBase
			}
			if tc.legacyGroup {
				delete(a.Metadata[config.HomeCredentialConfigMetadataKey].(map[string]any), "base-url")
			}
			repo := newRefreshTestRepository(t)
			if _, errSave := repo.UpsertAuth(t.Context(), a, "register"); errSave != nil {
				t.Fatal(errSave)
			}
			full, _, errGet := repo.GetAuth(t.Context(), id)
			if errGet != nil {
				t.Fatal(errGet)
			}
			adapter := NewRuntimeAdapter(repo, "")
			if errLoad := adapter.LoadIndex(t.Context()); errLoad != nil {
				t.Fatal(errLoad)
			}
			minimal := adapter.ListMinimalAuths()
			if len(minimal) != 1 {
				t.Fatalf("index contains %d credentials", len(minimal))
			}
			wire, errDispatch := home.SanitizeAuthForDownstream(full, &cfg)
			if errDispatch != nil {
				t.Fatal(errDispatch)
			}
			for _, got := range []*coreauth.Auth{full, minimal[0], wire} {
				if got.ID != id || got.Attributes["base_url"] != tc.want {
					t.Fatalf("unexpected credential %q endpoint %q, want %q", got.ID, got.Attributes["base_url"], tc.want)
				}
			}
			if wire.Metadata[config.HomeCredentialConfigMetadataKey] != nil || wire.Metadata[config.HomeCredentialGroupMetadataKey] != nil {
				t.Fatal("private source information leaked to the node")
			}
			root := map[string]any{"config-version": 8}
			if errExport := ApplyV8CredentialConfigToRoot(root, []*coreauth.Auth{full}); errExport != nil {
				t.Fatal(errExport)
			}
			exported, errEncode := yaml.Marshal(root)
			if errEncode != nil {
				t.Fatal(errEncode)
			}
			var restored config.Config
			if errDecode := yaml.Unmarshal(exported, &restored); errDecode != nil {
				t.Fatal(errDecode)
			}
			if len(restored.MetaKey) != 1 || restored.MetaKey[0].ID != id || restored.MetaKey[0].GroupScope == nil || restored.MetaKey[0].BaseURL != tc.explicit {
				t.Fatal("export lost group, identity or distinction between omitted and explicit endpoints")
			}
			if errNormalize := restored.NormalizeCredentials(); errNormalize != nil || restored.MetaKey[0].BaseURL != tc.want {
				t.Fatalf("unexpected endpoint after re-import: %v", errNormalize)
			}
		})
	}
}

func TestCredentialDefaultUpgradeReusesGeneratedIDs(t *testing.T) {
	const oldBase = "https://previous.example.invalid/v1"
	const implicitID = "78325dd6-0e76-4cbc-8d71-e4e3ad36763e"
	const explicitID = "76676eb4-22b4-474b-8c9d-81b728874ad4"
	for _, tc := range []struct {
		name          string
		explicitFirst bool
	}{
		{"implicit first", false},
		{"explicit first", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{MetaKey: []config.MetaKey{
				{APIKey: "fixture"},
				{APIKey: "fixture", BaseURL: oldBase},
			}}
			if tc.explicitFirst {
				cfg.MetaKey[0], cfg.MetaKey[1] = cfg.MetaKey[1], cfg.MetaKey[0]
			}
			incoming, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: cfg, Now: time.Unix(100, 0)})
			if err != nil || len(incoming) != 2 {
				t.Fatalf("generated %d credentials, error = %v", len(incoming), err)
			}
			// Both sources once hashed the same endpoint, distinguished by a collision suffix.
			ids := synthesizer.NewStableIDGenerator()
			previous := make([]*coreauth.Auth, 0, len(incoming))
			for _, current := range incoming {
				stored := current.Clone()
				stored.ID = explicitID
				if config.CredentialUsesDefaultBaseURL(stored.Metadata) {
					stored.ID = implicitID
				}
				stored.Index = stored.ID
				stored.Attributes["cluster_uuid"] = stored.ID
				stored.Attributes["base_url"] = oldBase
				_, token := ids.Next("meta:apikey", "fixture", oldBase)
				stored.Attributes["source"] = "config:meta[" + token + "]"
				record, errRecord := AuthToRecord(stored)
				if errRecord != nil {
					t.Fatal(errRecord)
				}
				reloaded, errReload := RecordToAuth(record)
				if errReload != nil {
					t.Fatal(errReload)
				}
				previous = append(previous, reloaded)
			}
			ReuseGeneratedProviderCredentialIDs(previous, incoming)
			for _, a := range incoming {
				want := explicitID
				if config.CredentialUsesDefaultBaseURL(a.Metadata) {
					want = implicitID
				}
				if a.ID != want || a.Index != want || a.Attributes["cluster_uuid"] != want || a.Attributes["provider_credential_id_generated"] != "" {
					t.Fatalf("UUID changed after SDK default update: got %q, want %q", a.ID, want)
				}
			}
		})
	}
}

func TestLegacyFlatCredentialKeepsUnknownEndpointOrigin(t *testing.T) {
	const endpoint = "https://existing.example.invalid/v1"
	a := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "meta",
		Attributes: map[string]string{"source": "config:meta[fixture]", "base_url": endpoint},
		Metadata:   map[string]any{config.HomeCredentialConfigMetadataKey: map[string]any{}},
	}
	record, err := AuthToRecord(a)
	if err != nil {
		t.Fatal(err)
	}
	full, err := RecordToAuth(record)
	if err != nil {
		t.Fatal(err)
	}
	if full.Attributes["base_url"] != endpoint {
		t.Fatal("legacy endpoint was overwritten without evidence of an implicit default")
	}
}

func TestCredentialRecordValidatesWeightsBeforeWriting(t *testing.T) {
	const value = sdkconfig.MaxCredentialWeight + 1
	for _, tc := range []struct {
		name  string
		attrs map[string]string
		meta  map[string]any
	}{
		{"attributes", map[string]string{"weight": "1.5"}, nil},
		{"metadata", nil, map[string]any{"weight": value}},
		{"options", nil, map[string]any{"credential_options": map[string]any{"weight": value}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &coreauth.Auth{ID: "example", Index: "example", Provider: "codex", Attributes: tc.attrs, Metadata: tc.meta}
			if _, err := AuthToRecord(a); !errors.Is(err, ErrCredentialValidation) {
				t.Fatalf("expected credential validation failure, got %v", err)
			}
		})
	}
}
