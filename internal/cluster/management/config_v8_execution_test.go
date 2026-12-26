package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	cpaconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

func TestConfigV8CPAExecutionDatabaseMutations(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)
	handler := NewHandler(repo, nil, "127.0.0.1", 0)
	router := gin.New()
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		router.Handle(method, "/v8/management/config/*path", handler.ConfigV8)
	}
	cases := []struct{ path, value string }{
		{"server/max-request-body-bytes", "4096"},
		{"server/response-compression", `{"enabled":false,"min-bytes":512}`},
		{"server/shutdown-timeout", "20"},
		{"server/github-token", `"test-token"`},
		{"routing/session-affinity-rebind-on", `"quota"`},
		{"client/codex", `{"enable-apply-patch":true,"optimize-multi-agent-v2":true,"web-search-result-cache":{"enabled":true,"ttl":"12h","limit":42}}`},
		{"client/claude/show-codex-commentary", "true"},
		{"upstream/codex", `{"upstream-request-compression":true,"upstream-request-compression-min-bytes":2048,"websocket-compression":false}`},
		{"upstream/claude", `{"server-side-fallback":true,"header-defaults":{"native-entrypoints":["t3-code"],"anthropic-beta-strip":["old"],"anthropic-beta-append":["new"],"inject-diagnostics":false,"client-request-id":"off"}}`},
		{"oauth/settings", `{"codex":[{"name":"test-model","max-context-length":524288}]}`},
		{"oauth/excluded-models/acp", `["agy/*-preview"]`},
		{"oauth/providers/codex/signin-with-chatgpt-identifier", `"test-client"`},
		{"oauth/providers/antigravity", `{"tos-pause-window":"3h","aicode-endpoint-mode":"auto","skip-refresh-on-tos-violation":true,"sensitive-patterns-replace":[{"pattern":"^old","replacement":"new"}]}`},
		{"oauth/providers/devin/sensitive-patterns-replace", `[{"pattern":"^old","replacement":""}]`},
		{"api-keys/vertex", `[{"name":"vertex","stream-function-call-arguments":true,"keys":[{"api-key":"vertex-key","interactions":true}]}]`},
		{"api-keys/codex", `[{"name":"codex","base-url":"https://example.test","connection-pool":{"enabled":true,"idle-conn-timeout":"123s"},"keys":[{"api-key":"codex-key","connection-pool":{"enabled":false}}]}]`},
	}
	for _, tc := range cases {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/v8/management/config/"+tc.path, strings.NewReader(tc.value)))
		if response.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", tc.path, response.Code, response.Body.String())
		}
		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v8/management/config/"+tc.path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", tc.path, response.Code, response.Body.String())
		}
	}
	cfg, wire, errLoad := repo.LoadConfigAsRuntimeConfig(t.Context())
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	cpa, errCPA := cpaconfig.ParseConfigBytes(wire)
	if errCPA != nil {
		t.Fatal(errCPA)
	}
	if cfg.Routing.SessionAffinityRebindOn != "quota" || !cpa.Client.Codex.EnableApplyPatch || !cpa.Client.Codex.OptimizeMultiAgentV2 || cfg.Antigravity.TOSPauseWindow != "3h" || cfg.Antigravity.AICodeEndpointMode != "auto" || !cfg.Antigravity.SkipRefreshOnTOSViolation || cfg.OAuthSettings["codex"][0].MaxContextLength != 524288 {
		t.Fatal("database runtime projection lost Home or CPA configuration")
	}
	invalidResp := httptest.NewRecorder()
	router.ServeHTTP(invalidResp, httptest.NewRequest(http.MethodPut, "/v8/management/config/oauth/providers/antigravity/aicode-endpoint-mode", strings.NewReader(`"bogus"`)))
	if invalidResp.Code == http.StatusOK {
		t.Fatalf("PUT invalid aicode-endpoint-mode succeeded: %d %s", invalidResp.Code, invalidResp.Body.String())
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/v8/management/config/client/codex/web-search-result-cache", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("DELETE: %d %s", response.Code, response.Body.String())
	}
	cfg, wire, errLoad = repo.LoadConfigAsRuntimeConfig(t.Context())
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	cpa, errCPA = cpaconfig.ParseConfigBytes(wire)
	if errCPA != nil {
		t.Fatal(errCPA)
	}
	if cpa.Client.Codex.WebSearchResultCache.Enabled || !cpa.Client.Codex.OptimizeMultiAgentV2 {
		t.Fatalf("deleting cache settings changed other client options: %v", errLoad)
	}
}

func TestConfigV8CredentialTreeOnlyEditsArePersisted(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)
	handler := NewHandler(repo, nil, "127.0.0.1", 0)
	router := gin.New()
	router.PUT("/config/*path", handler.ConfigV8)
	router.GET("/config/*path", handler.ConfigV8)
	var version int64
	var credentialID string
	for _, option := range []string{`,"openapi":false`, `,"openapi":true`, ``} {
		body := `[{"name":"vertex","models":[{"name":"model","alias":"alias"` + option + `}],"keys":[{"api-key":"vertex-key"}]}]`
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/config/api-keys/vertex", strings.NewReader(body)))
		if response.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", response.Code, response.Body.String())
		}
		auths, errList := repo.ListAuths(t.Context())
		if errList != nil || len(auths) != 1 {
			t.Fatalf("credentials=%d err=%v", len(auths), errList)
		}
		if credentialID != "" && credentialID != auths[0].ID {
			t.Fatal("execution-only edit replaced the credential identity")
		}
		credentialID = auths[0].ID
		_, record, errGet := repo.GetAuth(t.Context(), credentialID)
		if errGet != nil {
			t.Fatal(errGet)
		}
		if record.Version <= version {
			t.Fatal("tree-only change was ignored by credential reconciliation")
		}
		version = record.Version
		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/config/api-keys/vertex", nil))
		if response.Code != http.StatusOK {
			t.Fatal("could not read saved credential tree")
		}
		if option == "" && strings.Contains(response.Body.String(), `"openapi"`) {
			t.Fatal("removed execution field was recreated from defaults")
		}
		if option != "" && !strings.Contains(response.Body.String(), strings.TrimPrefix(option, ",")) {
			t.Fatal("execution-only change was not exported")
		}
	}
}

func TestConfigV8AntigravitySchemaContract(t *testing.T) {
	// 1. Verify exact V8 schema field names and Go types on config.AntigravityConfig.
	cfgType := reflect.TypeOf(config.AntigravityConfig{})
	fieldContracts := map[string]struct {
		goName string
		kind   reflect.Kind
	}{
		"skip-refresh-on-tos-violation": {goName: "SkipRefreshOnTOSViolation", kind: reflect.Bool},
		"aicode-endpoint-mode":          {goName: "AICodeEndpointMode", kind: reflect.String},
	}
	for tagName, want := range fieldContracts {
		field, ok := cfgType.FieldByName(want.goName)
		if !ok {
			t.Fatalf("config.AntigravityConfig missing field %s", want.goName)
		}
		if field.Type.Kind() != want.kind {
			t.Fatalf("%s kind = %v, want %v", want.goName, field.Type.Kind(), want.kind)
		}
		yamlKey, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		jsonKey, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if yamlKey != tagName || jsonKey != tagName {
			t.Fatalf("%s tags yaml=%q json=%q, want %q", want.goName, yamlKey, jsonKey, tagName)
		}
	}

	// 2. Verify defaults: skip-refresh-on-tos-violation=false and effective aicode-endpoint-mode="v1internal".
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	repo := cluster.NewRepository(db)
	handler := NewHandler(repo, nil, "127.0.0.1", 0)
	router := gin.New()
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		router.Handle(method, "/v8/management/config/*path", handler.ConfigV8)
	}

	seedRec := httptest.NewRecorder()
	router.ServeHTTP(seedRec, httptest.NewRequest(http.MethodPut, "/v8/management/config/oauth/providers/antigravity", strings.NewReader("{}")))
	if seedRec.Code != http.StatusOK {
		t.Fatalf("PUT empty antigravity config failed: %d %s", seedRec.Code, seedRec.Body.String())
	}
	defaultCfg, _, errDefault := repo.LoadConfigAsRuntimeConfig(t.Context())
	if errDefault != nil {
		t.Fatalf("LoadConfigAsRuntimeConfig(default) error = %v", errDefault)
	}
	if defaultCfg.Antigravity.SkipRefreshOnTOSViolation {
		t.Fatal("default skip-refresh-on-tos-violation = true, want false")
	}
	if defaultCfg.Antigravity.AICodeEndpointMode != "" && defaultCfg.Antigravity.AICodeEndpointMode != config.AntigravityAICodeEndpointModeV1Internal {
		t.Fatalf("default aicode-endpoint-mode = %q, want empty or %q", defaultCfg.Antigravity.AICodeEndpointMode, config.AntigravityAICodeEndpointModeV1Internal)
	}
	if gotConst := config.AntigravityAICodeEndpointModeV1Internal; gotConst != "v1internal" {
		t.Fatalf("AntigravityAICodeEndpointModeV1Internal = %q, want v1internal", gotConst)
	}

	// 3. Verify V8 schema validator rejects wrong types and invalid values.
	for _, badYAML := range []string{
		`config-version: 8
oauth:
  providers:
    antigravity:
      skip-refresh-on-tos-violation: "not-a-bool"
`,
		`config-version: 8
oauth:
  providers:
    antigravity:
      skip-refresh-on-tos-violation: 1
`,
		`config-version: 8
oauth:
  providers:
    antigravity:
      aicode-endpoint-mode: invalid
`,
		`config-version: 8
oauth:
  providers:
    antigravity:
      aicode-endpoint-mode: true
`,
	} {
		if errVal := config.ValidateV8Config([]byte(badYAML)); errVal == nil {
			t.Fatalf("ValidateV8Config accepted invalid YAML:\n%s", badYAML)
		}
	}

	// 4. Verify V8 management HTTP contract enforces exact JSON types (boolean / string) and defaults.
	for _, badReq := range []struct {
		path string
		body string
	}{
		{"oauth/providers/antigravity/skip-refresh-on-tos-violation", `"true"`},
		{"oauth/providers/antigravity/skip-refresh-on-tos-violation", "1"},
		{"oauth/providers/antigravity/skip-refresh-on-tos-violation", "{}"},
		{"oauth/providers/antigravity/aicode-endpoint-mode", "true"},
		{"oauth/providers/antigravity/aicode-endpoint-mode", "123"},
		{"oauth/providers/antigravity/aicode-endpoint-mode", `"bogus"`},
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v8/management/config/"+badReq.path, strings.NewReader(badReq.body)))
		if rec.Code == http.StatusOK {
			t.Fatalf("PUT %s with %s unexpectedly succeeded: %s", badReq.path, badReq.body, rec.Body.String())
		}
	}

	putRec := httptest.NewRecorder()
	router.ServeHTTP(putRec, httptest.NewRequest(http.MethodPut, "/v8/management/config/oauth/providers/antigravity", strings.NewReader(`{"skip-refresh-on-tos-violation":true,"aicode-endpoint-mode":"v1internal"}`)))
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT valid antigravity config failed: %d %s", putRec.Code, putRec.Body.String())
	}

	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/v8/management/config/oauth/providers/antigravity", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET antigravity config failed: %d %s", getRec.Code, getRec.Body.String())
	}
	var payload map[string]any
	if errUnmarshal := json.Unmarshal(getRec.Body.Bytes(), &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal GET payload: %v", errUnmarshal)
	}
	if skipVal, okBool := payload["skip-refresh-on-tos-violation"].(bool); !okBool || !skipVal {
		t.Fatalf("GET skip-refresh-on-tos-violation = %#v, want boolean true", payload["skip-refresh-on-tos-violation"])
	}
	if modeVal, okStr := payload["aicode-endpoint-mode"].(string); !okStr || modeVal != config.AntigravityAICodeEndpointModeV1Internal {
		t.Fatalf("GET aicode-endpoint-mode = %#v, want string %q", payload["aicode-endpoint-mode"], config.AntigravityAICodeEndpointModeV1Internal)
	}
}
