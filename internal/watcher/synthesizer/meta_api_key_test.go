package synthesizer

import (
	"testing"
	"time"

	appconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"gopkg.in/yaml.v3"
)

func TestFilteredMetaCredentialsRetainSourceAndIdentity(t *testing.T) {
	const first = "0c62aa72-c700-48db-82ff-46068ce1d700"
	const second = "af865d2c-a5ee-47d9-a4bc-42015acde23d"
	var cfg appconfig.Config
	if err := yaml.Unmarshal([]byte(`config-version: 8
api-keys:
  meta:
    - name: skipped
      keys: [{api-key: "dca:oauth-only"}]
    - name: first
      keys: [{api-key: key-one, id: `+first+`}]
    - name: second
      keys: [{api-key: key-two, id: `+second+`}]
`), &cfg); err != nil {
		t.Fatal(err)
	}
	for _, normalize := range []bool{false, true} {
		if normalize {
			if err := cfg.NormalizeCredentials(); err != nil {
				t.Fatal(err)
			}
		}
		auths, err := NewConfigSynthesizer().Synthesize(&SynthesisContext{Config: &cfg, Now: time.Unix(100, 0)})
		if err != nil || len(auths) != 2 {
			t.Fatalf("synthesis returned %d credentials, error = %v", len(auths), err)
		}
		for i, want := range []struct{ id, group, key string }{{first, "first", "key-one"}, {second, "second", "key-two"}} {
			a := auths[i]
			scope, _ := a.Metadata[appconfig.HomeCredentialGroupMetadataKey].(map[string]any)
			group, _ := scope["group"].(map[string]any)
			if a.ID != want.id || a.Index != want.id || group["name"] != want.group || a.Attributes["api_key"] != want.key {
				t.Fatalf("filtered row changed the identity or group of credential %d", i)
			}
		}
		if auths[0].Attributes["source"] == auths[1].Attributes["source"] {
			t.Fatal("distinct inputs received the same source without an explicit ID generator")
		}
		if !normalize && len(cfg.MetaKey) != 3 {
			t.Fatal("synthesis modified the caller's config")
		}
	}
}

func TestConfigSynthesizerBuildsMetaAPIKeyAuth(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	disableCooling := true
	cfg := &appconfig.Config{
		MetaKey: []appconfig.MetaKey{{
			APIKey:         "meta-key",
			Priority:       7,
			Prefix:         "meta",
			BaseURL:        "https://api.meta.ai/v1",
			ProxyURL:       "socks5://proxy.example:1080",
			Headers:        map[string]string{"X-Test": "value"},
			ExcludedModels: []string{"muse-spark-1.1"},
			DisableCooling: &disableCooling,
			Models: []appconfig.MetaModel{{
				Name:         "muse-spark-1.3",
				Alias:        "muse-latest",
				DisplayName:  "Muse Latest",
				ForceMapping: true,
			}},
		}},
	}

	auths, errSynthesize := NewConfigSynthesizer().Synthesize(&SynthesisContext{
		Config:      cfg,
		Now:         now,
		IDGenerator: NewStableIDGenerator(),
	})
	if errSynthesize != nil {
		t.Fatalf("Synthesize() error = %v", errSynthesize)
	}
	if len(auths) != 1 {
		t.Fatalf("auth count = %d, want 1", len(auths))
	}
	auth := auths[0]
	if auth.Provider != "meta" || auth.Label != "meta-apikey" || auth.Prefix != "meta" {
		t.Fatalf("auth identity = %+v", auth)
	}
	if auth.Attributes["source"] == "" || auth.Attributes["api_key"] != "meta-key" || auth.Attributes["base_url"] != "https://api.meta.ai/v1" {
		t.Fatalf("auth attributes = %v", auth.Attributes)
	}
	if auth.Attributes["priority"] != "7" || auth.Attributes["header:X-Test"] != "value" {
		t.Fatalf("auth routing attributes = %v", auth.Attributes)
	}
	if auth.Attributes["excluded_models"] != "muse-spark-1.1" || auth.ProxyURL != "socks5://proxy.example:1080" {
		t.Fatalf("auth exclusion/proxy = %q/%q", auth.Attributes["excluded_models"], auth.ProxyURL)
	}
}
