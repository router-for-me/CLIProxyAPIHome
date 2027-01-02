package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestForceHomeRuntimeConfigPreservesDisableCooling(t *testing.T) {
	cfg := &Config{}
	cfg.UsageStatisticsEnabled = false
	cfg.DisableCooling = true
	cfg.RemoteManagement.AllowRemote = true
	cfg.RemoteManagement.DisableControlPanel = false

	ForceHomeRuntimeConfig(cfg)

	if !cfg.UsageStatisticsEnabled {
		t.Fatal("UsageStatisticsEnabled = false, want true")
	}
	if !cfg.DisableCooling {
		t.Fatal("DisableCooling = false, want Home global cooling disabled")
	}
	if !cfg.RemoteManagement.AllowRemote {
		t.Fatal("RemoteManagement.AllowRemote = false, want preserved true")
	}
	if cfg.RemoteManagement.DisableControlPanel {
		t.Fatal("RemoteManagement.DisableControlPanel = true, want preserved false")
	}
}

func TestLoadConfigOptionalPreservesDisableCooling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(path, []byte(`api-keys:
  - local-key
usage-statistics-enabled: false
disable-cooling: true
ws-auth: true
`), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}

	cfg, errLoad := LoadConfigOptional(path, false)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional() error = %v", errLoad)
	}
	if !cfg.UsageStatisticsEnabled {
		t.Fatal("UsageStatisticsEnabled = false, want true")
	}
	if !cfg.DisableCooling {
		t.Fatal("DisableCooling = false, want Home global cooling disabled")
	}
}

func TestApplyHomeRuntimeScalarsPreservesDisableCooling(t *testing.T) {
	root := map[string]any{
		"usage-statistics-enabled": false,
		"disable-cooling":          true,
		"ws-auth":                  true,
	}

	ApplyHomeRuntimeScalars(root)

	if root["usage-statistics-enabled"] != true {
		t.Fatalf("usage-statistics-enabled = %v, want true", root["usage-statistics-enabled"])
	}
	if root["disable-cooling"] != true {
		t.Fatalf("disable-cooling = %v, want Home global setting preserved", root["disable-cooling"])
	}
	if root["ws-auth"] != false {
		t.Fatalf("ws-auth = %v, want false", root["ws-auth"])
	}

	rootWithoutSetting := map[string]any{"usage-statistics-enabled": false}
	ApplyHomeRuntimeScalars(rootWithoutSetting)
	if rootWithoutSetting["disable-cooling"] != false {
		t.Fatalf("default disable-cooling = %v, want false", rootWithoutSetting["disable-cooling"])
	}

	emptyRoot := map[string]any{}
	ApplyHomeRuntimeScalars(emptyRoot)
	if emptyRoot["usage-statistics-enabled"] != true || emptyRoot["disable-cooling"] != false {
		t.Fatalf("empty Home root invariants = %#v, want usage=true disable-cooling=false", emptyRoot)
	}
	if _, exists := emptyRoot["ws-auth"]; exists {
		t.Fatal("Home added an omitted ws-auth setting")
	}
}

func TestApplyHomeRuntimeScalarsScopedWebsocketAuth(t *testing.T) {
	for _, value := range []bool{false, true} {
		root := map[string]any{"oauth": map[string]any{"providers": map[string]any{
			"aistudio": map[string]any{"ws-auth": value},
		}}}
		ApplyHomeRuntimeScalars(root)
		if _, exists := root["ws-auth"]; exists {
			t.Fatal("a scoped setting added a legacy ws-auth key")
		}
		providers := root["oauth"].(map[string]any)["providers"].(map[string]any)
		if providers["aistudio"].(map[string]any)["ws-auth"] != false {
			t.Fatalf("scoped ws-auth=%t was not normalized to false", value)
		}
	}
}

func TestApplyDownstreamHomeModeScalarsPreservesRemoteManagement(t *testing.T) {
	root := map[string]any{
		"api-keys":                 []any{"local-key"},
		"usage-statistics-enabled": false,
		"disable-cooling":          false,
		"remote-management": map[string]any{
			"allow-remote":          true,
			"disable-control-panel": false,
		},
	}

	ApplyDownstreamHomeModeScalars(root)

	keys, ok := root["api-keys"].([]any)
	if !ok || len(keys) != 1 || keys[0] != "local-key" {
		t.Fatalf("api-keys = %v, want preserved local-key", root["api-keys"])
	}
	if root["usage-statistics-enabled"] != true {
		t.Fatalf("usage-statistics-enabled = %v, want true", root["usage-statistics-enabled"])
	}
	if root["disable-cooling"] != true {
		t.Fatalf("disable-cooling = %v, want true", root["disable-cooling"])
	}
	if _, exists := root["ws-auth"]; exists {
		t.Fatalf("ws-auth must not be distributed: %#v", root)
	}
	remoteManagement, ok := root["remote-management"].(map[string]any)
	if !ok {
		t.Fatalf("remote-management = %#v, want map", root["remote-management"])
	}
	if remoteManagement["allow-remote"] != true {
		t.Fatalf("allow-remote = %v, want preserved true", remoteManagement["allow-remote"])
	}
	if remoteManagement["disable-control-panel"] != false {
		t.Fatalf("disable-control-panel = %v, want preserved false", remoteManagement["disable-control-panel"])
	}
}

func TestApplyDownstreamHomeModeScalarsDoesNotInjectRemoteManagement(t *testing.T) {
	root := map[string]any{
		"usage-statistics-enabled": false,
	}
	ApplyDownstreamHomeModeScalars(root)
	if root["usage-statistics-enabled"] != true {
		t.Fatalf("usage-statistics-enabled = %v, want true", root["usage-statistics-enabled"])
	}
	if _, ok := root["remote-management"]; ok {
		t.Fatal("remote-management should not be injected into downstream yaml root")
	}
}

func TestApplyDownstreamHomeModeScalarsRemovesWebsocketAuth(t *testing.T) {
	for _, value := range []bool{false, true} {
		root := map[string]any{
			"ws-auth": value,
			"oauth": map[string]any{"providers": map[string]any{
				"aistudio": map[string]any{"ws-auth": value},
				"codex":    map[string]any{"signin-with-chatgpt-identifier": "preserved"},
			}},
		}
		ApplyDownstreamHomeModeScalars(root)
		if _, exists := root["ws-auth"]; exists {
			t.Fatalf("legacy ws-auth was distributed: %#v", root)
		}
		providers := root["oauth"].(map[string]any)["providers"].(map[string]any)
		if studio, ok := providers["aistudio"].(map[string]any); ok {
			if _, exists := studio["ws-auth"]; exists {
				t.Fatalf("scoped ws-auth was distributed: %#v", studio)
			}
		}
		if providers["codex"].(map[string]any)["signin-with-chatgpt-identifier"] != "preserved" {
			t.Fatal("removing ws-auth changed another provider setting")
		}
	}
}

func TestApplyDownstreamHomeModeScalarsAlwaysDisablesCPACooling(t *testing.T) {
	for _, homeDisableCooling := range []bool{false, true} {
		root := map[string]any{"disable-cooling": homeDisableCooling}

		ApplyDownstreamHomeModeScalars(root)

		if root["disable-cooling"] != true {
			t.Fatalf("Home disable-cooling=%t produced downstream value %v, want true", homeDisableCooling, root["disable-cooling"])
		}
	}

	emptyRoot := map[string]any{}
	ApplyDownstreamHomeModeScalars(emptyRoot)
	if emptyRoot["usage-statistics-enabled"] != true || emptyRoot["disable-cooling"] != true {
		t.Fatalf("empty downstream root invariants = %#v, want usage=true disable-cooling=true", emptyRoot)
	}
	if _, exists := emptyRoot["ws-auth"]; exists {
		t.Fatalf("ws-auth must not be injected: %#v", emptyRoot)
	}
}
