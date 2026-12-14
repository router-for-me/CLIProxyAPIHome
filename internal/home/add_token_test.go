package home

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func TestAddTokenRejectsInvalidAliasesButReloadKeepsValidEntries(t *testing.T) {
	dir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	rt := &Runtime{cfg: &config.Config{}, authDir: dir, coreManager: manager}
	const raw = `{"type":"claude","model_aliases":[{"name":"good","alias":"visible"},{"name":"bad","alias":"hidden","force-mapping":"true"}]}`
	if _, err := rt.AddToken(t.Context(), raw); err == nil || !strings.Contains(err.Error(), "model_aliases[1].force-mapping") {
		t.Fatalf("AddToken returned %v, want the rejected field", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 || len(manager.List()) != 0 {
		t.Fatalf("rejected token changed files or runtime, read error = %v", err)
	}

	// Reading a file from an earlier version must keep its usable entries.
	if err := os.WriteFile(filepath.Join(dir, "legacy.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("legacy.json") })
	if err := rt.ReloadAuths(t.Context()); err != nil {
		t.Fatal(err)
	}
	a, ok := manager.GetByID("legacy.json")
	if !ok || manager.ResolveExecutionModel(a, "visible") != "good" || manager.ResolveExecutionModel(a, "hidden") != "hidden" {
		t.Fatal("reload should keep only the valid alias")
	}
}

func TestAddTokenRejectsInvalidExcludedModelsWithoutWritingFile(t *testing.T) {
	authDir := t.TempDir()
	runtime := &Runtime{cfg: &config.Config{}, authDir: authDir}

	_, errAdd := runtime.AddToken(t.Context(), `{"type":"antigravity","excluded_models":[1]}`)
	if errAdd == nil || !strings.Contains(errAdd.Error(), "excluded_models[0] must be a string") {
		t.Fatalf("AddToken() error = %v, want excluded_models validation error", errAdd)
	}
	entries, errRead := os.ReadDir(authDir)
	if errRead != nil {
		t.Fatalf("ReadDir() error = %v", errRead)
	}
	if len(entries) != 0 {
		t.Fatalf("auth dir has %d entries, want none after a rejected token", len(entries))
	}

	name, errValid := runtime.AddToken(t.Context(), `{"type":"antigravity","excluded_models":"gemini-3-flash,gemini-pro-agent"}`)
	if errValid != nil {
		t.Fatalf("AddToken(valid) error = %v", errValid)
	}
	if _, errStat := os.Stat(filepath.Join(authDir, name)); errStat != nil {
		t.Fatalf("valid token file %s not written: %v", name, errStat)
	}
}
