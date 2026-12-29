package management

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
)

func TestPrivateProxyAndOwnerManagement(t *testing.T) {
	handler, closeRepo := newBillingManagementTestHandler(t)
	defer closeRepo()
	router := gin.New()
	group := router.Group("/v8/management")
	group.POST("/proxy/proxy-pools/import", handler.ImportProxyPoolItems)
	group.GET("/proxy/proxy-pools", handler.ListProxyPoolItems)
	group.PATCH("/proxy/proxy-pools/batch", handler.PatchProxyPoolItems)
	group.POST("/proxy/proxy-pools/batch/test", handler.TestProxyPoolItems)
	group.DELETE("/proxy/proxy-pools/:id", handler.DeleteProxyPoolItem)
	group.GET("/users", handler.ListUsers)
	group.GET("/users/:id", handler.GetUser)
	group.PUT("/users/:id/proxy", handler.SetUserProxy)
	group.DELETE("/users/:id/proxy", handler.SetUserProxy)
	group.GET("/credentials", handler.ListCredentialsV8)
	group.GET("/credentials/:credential_id/concurrency-policy", handler.GetCredentialConcurrencyPolicy)
	group.PATCH("/credentials/:credential_id/concurrency-policy", handler.PatchCredentialConcurrencyPolicy)
	group.PATCH("/credentials/fields", handler.PatchAuthFileFields)
	call := func(method, path string, body any, status int) gin.H {
		t.Helper()
		payload, errMarshal := json.Marshal(body)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		req := httptest.NewRequest(method, "/v8/management/"+path, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s %s = %d, want %d", method, path, response.Code, status)
		}
		if (method != http.MethodGet || path != "proxy/proxy-pools") && strings.Contains(response.Body.String(), "private-pass") {
			t.Fatal("proxy password in an unrelated response")
		}
		var result gin.H
		if errJSON := json.Unmarshal(response.Body.Bytes(), &result); errJSON != nil {
			t.Fatal(errJSON)
		}
		return result
	}
	const pool = "proxy/proxy-pools"
	result := call("POST", pool+"/import", gin.H{
		"lines":     []string{"socks5://user:private-pass@127.0.0.1:1", "socks5h://user:private-pass@127.0.0.1:1", "socks5://user:private-pass@127.0.0.1:bad", "http://127.0.0.1:1", "socks5://127.0.0.1:2"},
		"max_users": 20, "enabled": true, "failure_threshold": 2, "check_interval_seconds": 30,
	}, 200)
	if result["imported"] != float64(2) || result["failed"] != float64(2) || result["duplicates"] != float64(1) {
		t.Fatal("wrong import counts")
	}
	list := call("GET", pool, nil, 200)
	if stats := list["stats"].(map[string]any); stats["remaining_users"] != float64(40) {
		t.Fatal("pool availability")
	}
	ids := []string{}
	for _, entry := range list["items"].([]any) {
		ids = append(ids, entry.(map[string]any)["id"].(string))
	}
	call("PATCH", pool+"/batch", gin.H{"ids": ids, "max_users": 2, "enabled": false}, 200)
	if stats := call("GET", pool, nil, 200)["stats"].(map[string]any); stats["remaining_users"] != float64(0) || stats["max_users"] != float64(4) {
		t.Fatal("disable or capacity ignored")
	}
	call("PATCH", pool+"/batch", gin.H{"ids": ids, "enabled": true}, 200)
	name := "owner"
	ctx := t.Context()
	user, errUser := handler.repo.CreateUser(ctx, cluster.UserUpdate{Username: &name})
	if errUser != nil {
		t.Fatal(errUser)
	}
	path := fmt.Sprintf("users/%d/proxy", user.ID)
	call("PUT", path, gin.H{"proxy_id": ids[0]}, 200)
	if _, _, errStart := handler.repo.BeginUserOAuth(ctx, user.ID, "codex", "state", ""); errStart != nil {
		t.Fatal(errStart)
	}
	if errPrepare := handler.repo.PrepareUserOAuth(ctx, user.ID, "state", map[string]any{}); errPrepare != nil {
		t.Fatal(errPrepare)
	}
	if _, _, errClaim := handler.repo.ClaimUserOAuth(ctx, user.ID, "state"); errClaim != nil {
		t.Fatal(errClaim)
	}
	a := &coreauth.Auth{ID: "owned", Index: "owned", Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"type": "codex", "account_id": "external"}}
	if errFinish := handler.repo.CompleteUserOAuth(ctx, user.ID, "state", a, "dedicated"); errFinish != nil {
		t.Fatal(errFinish)
	}
	const policyPath = "credentials/owned/concurrency-policy"
	call("PATCH", policyPath, gin.H{"max_in_flight": 3, "max_in_flight_by_model": gin.H{"gpt-5": 2}}, 200)
	policy := call("GET", policyPath, nil, 200)
	if policy["max_in_flight"] != float64(3) || policy["max_in_flight_by_model"].(map[string]any)["gpt-5"] != float64(2) {
		t.Fatal("private concurrency policy was not updated")
	}
	detail := call("GET", fmt.Sprintf("users/%d", user.ID), nil, 200)["user"].(map[string]any)
	if detail["proxy_binding"].(map[string]any)["credential_count"] != float64(1) {
		t.Fatal("missing credential count on user detail")
	}
	userList := call("GET", "users?proxy_id="+ids[0], nil, 200)["users"].([]any)
	info := userList[0].(map[string]any)["proxy_binding"].(map[string]any)
	if info["credential_count"] != float64(1) || info["proxy_id"] != ids[0] || info["status"] != "bound" {
		t.Fatal("missing owner info")
	}
	files := call("GET", fmt.Sprintf("credentials?ownership=private&user_id=%d&provider=codex&proxy_id=%s", user.ID, ids[0]), nil, 200)["files"].([]any)
	if len(files) != 1 {
		t.Fatal("private credential filter")
	}
	f := files[0].(map[string]any)
	if f["ownership"] != "private" || f["username"] != name || f["api_key_id"] == nil || f["proxy_url"] != nil {
		t.Fatal("invalid metadata")
	}
	if len(call("GET", "credentials?ownership=public", nil, 200)["files"].([]any)) != 0 {
		t.Fatal("private credential in public view")
	}
	call("PATCH", "credentials/fields", gin.H{"id": "owned", "proxy_url": "direct"}, 409)
	call("DELETE", pool+"/"+ids[0], nil, 409)
	call("PUT", path, gin.H{"proxy_id": ids[1]}, 200)
	call("DELETE", path, nil, 200)
	call("POST", pool+"/batch/test", gin.H{"ids": ids}, 200)
	if stats := call("GET", pool, nil, 200)["stats"].(map[string]any); stats["remaining_users"] != float64(0) {
		t.Fatal("failed test accepted a new user")
	}
	call("DELETE", pool+"/"+ids[0], nil, 200)
}
