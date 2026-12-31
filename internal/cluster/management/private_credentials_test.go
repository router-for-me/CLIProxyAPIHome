package management

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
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
	group.GET("/credentials/:credential_id/proxy", handler.GetCredentialProxy)
	group.PUT("/credentials/:credential_id/proxy", handler.SetCredentialProxy)
	group.DELETE("/credentials/:credential_id/proxy", handler.SetCredentialProxy)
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
	if f["ownership"] != "private" || f["username"] != name || f["api_key_id"] == nil || f["proxy_url"] != nil || f["supports_reauthorization"] != false {
		t.Fatal("invalid metadata")
	}
	if len(call("GET", "credentials?ownership=public", nil, 200)["files"].([]any)) != 0 {
		t.Fatal("private credential in public view")
	}
	public := &coreauth.Auth{ID: "shared", Index: "shared", Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"type": "codex", "account_id": "public"}}
	if _, errSave := handler.repo.UpsertAuth(ctx, public, "upsert"); errSave != nil {
		t.Fatal(errSave)
	}
	listed := call("GET", "credentials?ownership=public", nil, 200)["files"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["supports_reauthorization"] != true {
		t.Fatal("public account missing reauthorization capability")
	}
	const sharedRoute = "credentials/shared/proxy"
	call("GET", "credentials/unknown/proxy", nil, 404)
	call("PUT", "credentials/unknown/proxy", gin.H{"proxy_id": ids[0]}, 404)
	call("PUT", sharedRoute, gin.H{}, 400)
	if initial := call("GET", sharedRoute, nil, 200); initial["proxy_id"] != "" || initial["effective_proxy_id"] != "" {
		t.Fatal("automatic assignment of a public credential")
	}
	call("PUT", sharedRoute, gin.H{"proxy_id": ids[0]}, 200)
	call("PUT", sharedRoute, gin.H{"proxy_id": ids[0]}, 200)
	if sharedInfo := call("GET", sharedRoute, nil, 200); sharedInfo["ownership"] != "public" || sharedInfo["effective_proxy_id"] != ids[0] || sharedInfo["proxy_id"] != ids[0] {
		t.Fatal("unexpected public assignment")
	}
	mixedStats := call("GET", pool, nil, 200)["stats"].(map[string]any)
	if mixedStats["credential_count"] != float64(2) || mixedStats["public_credential_count"] != float64(1) || mixedStats["private_credential_count"] != float64(1) {
		t.Fatal("mixed credential statistics")
	}
	if shared := call("GET", "credentials?ownership=public&proxy_id="+ids[0], nil, 200)["files"].([]any); len(shared) != 1 || shared[0].(map[string]any)["proxy_url"] != nil {
		t.Fatal("public credential filter or proxy redaction")
	}
	call("PATCH", "credentials/fields", gin.H{"id": "shared", "proxy_url": nil}, 409)
	call("DELETE", sharedRoute, nil, 200)
	call("DELETE", "credentials/owned/proxy", nil, 200)
	if detached := call("GET", "credentials/owned/proxy", nil, 200); detached["ownership"] != "private" || detached["proxy_id"] != "" {
		t.Fatal("private credential did not detach")
	}
	call("PUT", "credentials/owned/proxy", gin.H{"proxy_id": ids[0]}, 200)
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

func addScopedPrivateCredential(t *testing.T, h *Handler, owner uint, id, key string) {
	t.Helper()
	ctx := t.Context()
	state := "state-" + id
	if _, _, errBegin := h.repo.BeginUserOAuth(ctx, owner, "codex", state, ""); errBegin != nil {
		t.Fatal(errBegin)
	}
	if errPrepare := h.repo.PrepareUserOAuth(ctx, owner, state, map[string]any{}); errPrepare != nil {
		t.Fatal(errPrepare)
	}
	if _, _, errClaim := h.repo.ClaimUserOAuth(ctx, owner, state); errClaim != nil {
		t.Fatal(errClaim)
	}
	private := &coreauth.Auth{ID: id, Index: id, Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"type": "codex", "account_id": "owner-" + id}}
	if errComplete := h.repo.CompleteUserOAuth(ctx, owner, state, private, key); errComplete != nil {
		t.Fatal(errComplete)
	}
}

func newCredentialScopeTestHandler(t *testing.T) (*Handler, uint, string) {
	t.Helper()
	h, closeRepo := newBillingManagementTestHandler(t)
	t.Cleanup(closeRepo)
	ctx := t.Context()
	proxy, errProxy := h.repo.CreateProxyPoolItem(ctx, cluster.ProxyPoolUpdate{Name: "exit", ProxyURL: "socks5://192.0.2.1:1080", MaxUsers: 1})
	if errProxy != nil {
		t.Fatal(errProxy)
	}
	name := "owner"
	user, errUser := h.repo.CreateUser(ctx, cluster.UserUpdate{Username: &name})
	if errUser != nil {
		t.Fatal(errUser)
	}
	addScopedPrivateCredential(t, h, user.ID, "a", "dedicated")
	// The public listing sorts by filename, independently of database ID order.
	for _, row := range []struct{ id, provider, file string }{
		{"b", "codex", "z.json"}, {"c", "codex", "y.json"}, {"d", "claude", "a.json"},
		{"e", "codex", "a.json"}, {"f", "codex", "f.json"},
	} {
		auth := &coreauth.Auth{ID: row.id, Index: row.id, Provider: row.provider, Status: coreauth.StatusActive, Metadata: map[string]any{"type": row.provider, "filename": row.file}}
		if row.id == "e" {
			auth.SetCredentialDisabled(true)
		}
		if row.id == "f" {
			auth.Attributes = map[string]string{"source": "config:codex"}
		}
		if _, errSave := h.repo.UpsertAuth(ctx, auth, "upsert"); errSave != nil {
			t.Fatal(errSave)
		}
	}
	return h, user.ID, proxy.ID
}

func TestUnifiedCredentialActionScope(t *testing.T) {
	h, owner, first := newCredentialScopeTestHandler(t)
	ctx := t.Context()
	second, errProxy := h.repo.CreateProxyPoolItem(ctx, cluster.ProxyPoolUpdate{Name: "second", ProxyURL: "socks5://192.0.2.2:1080", MaxUsers: 3})
	if errProxy != nil {
		t.Fatal(errProxy)
	}
	// The first proxy is full. The same user's second credential must use the other one.
	addScopedPrivateCredential(t, h, owner, "g", "second-key")
	if errBind := h.repo.SetCredentialProxy(ctx, "b", second.ID); errBind != nil {
		t.Fatal(errBind)
	}
	const path = "/v8/management/credentials"
	router := gin.New()
	router.GET(path, h.ListCredentialsV8)
	router.GET(path+"/download", h.DownloadAuthFile)
	router.PATCH(path+"/fields", h.PatchAuthFileFields)
	router.PATCH(path+"/status", h.PatchAuthFileStatus)
	router.DELETE(path, h.DeleteAuthFile)
	call := func(method, target, body string, status int) gin.H {
		t.Helper()
		req := httptest.NewRequest(method, path+target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var response gin.H
		if errDecode := json.Unmarshal(w.Body.Bytes(), &response); errDecode != nil || w.Code != status {
			t.Fatalf("%s %s: status %d, want %d, decode error %v", method, target, w.Code, status, errDecode)
		}
		return response
	}
	call("PATCH", "/fields?id=c", fmt.Sprintf(`{"proxy_url":%q}`, second.ProxyURL), 200)
	scope := "?proxy_id=" + second.ID
	public := scope + "&ownership=public"
	private := scope + fmt.Sprintf("&ownership=private&user_id=%d", owner)
	files := call("GET", private, "", 200)["files"].([]any)
	if len(files) != 1 || files[0].(map[string]any)["id"] != "g" || files[0].(map[string]any)["proxy_id"] != second.ID {
		t.Fatal("private filter must match the credential's proxy even when the owner has multiple proxies")
	}
	call("GET", "/download"+private+"&id=a", "", 404)
	call("PATCH", "/status"+private, `{"name":"a","disabled":true}`, 404)
	call("PATCH", "/fields?proxy_id="+first, `{"id":"g","max_in_flight":2}`, 404)
	if got := call("GET", "/download"+public+"&index=0", "", 200); got["filename"] != "y.json" {
		t.Fatal("configured proxy missing from filtered display order")
	}
	if got := call("GET", "/download"+public+"&index=1", "", 200); got["filename"] != "z.json" || got["proxy_url"] != nil {
		t.Fatal("download must preserve the pinned public credential's original configuration")
	}
	if got := call("DELETE", scope+"&all=true", "", 200); got["deleted"] != float64(2) {
		t.Fatal("default bulk delete must only remove the matching public credentials")
	}
	if got := call("DELETE", private+"&all=true", "", 200); got["deleted"] != float64(1) {
		t.Fatal("private bulk delete must only remove the matching private credential")
	}
	call("GET", "/download?ownership=private&proxy_id="+first+"&id=a", "", 200)
	if valid, errKey := h.repo.ValidateAPIKey(ctx, "dedicated"); errKey != nil || !valid {
		t.Fatal("deleting the second credential revoked the first credential's key")
	}
	if valid, errKey := h.repo.ValidateAPIKey(ctx, "second-key"); errKey != nil || valid {
		t.Fatal("deleted credential still has a valid key")
	}
}

func TestDeleteCredentialsScope(t *testing.T) {
	const public = "ownership=public&provider=CODEX&status=active"
	for _, tc := range []struct {
		name, query string
		status      int
		deleted     []string
	}{
		{"legacy all", "all=true", 200, []string{"b", "c", "d", "e"}},
		{"public all", "all=true&ownership=public", 200, []string{"b", "c", "d", "e"}},
		{"default scope with owner filter", "all=true&user_id=USER", 200, nil},
		{"filtered all", "all=1&" + public, 200, []string{"b", "c"}},
		{"public index", "index=0&ownership=public", 200, []string{"d"}},
		{"same filename", "index=1&ownership=public", 200, []string{"e"}},
		{"filtered index", "index=0&" + public, 200, []string{"c"}},
		{"out of range", "index=2&" + public, 404, nil},
		{"unscoped private index", "index=0", 400, nil},
		{"private index", "index=0&ownership=private", 200, []string{"a"}},
		{"private id", "id=a", 200, []string{"a"}},
		{"filtered filename", "ownership=public&status=active&name=a.json", 200, []string{"d"}},
		{"id outside scope", "ownership=public&id=a", 404, nil},
		{"no filename fallback", "ownership=private&id=b&name=a.json", 404, nil},
		{"ambiguous name", "name=a.json", 409, nil},
		{"ambiguous public name", "ownership=public&filename=a.json", 409, nil},
		{"private name", "ownership=private&file=a.json", 200, []string{"a"}},
		{"id with ambiguous name", "id=d&name=a.json", 200, []string{"d"}},
		{"conflicting ids", "id=a&uuid=d", 400, nil},
		{"conflicting names", "name=y.json&file=z.json", 400, nil},
		{"private all", "all=*&ownership=private&user_id=USER&proxy_id=PROXY", 200, []string{"a"}},
		{"wrong proxy", "all=true&ownership=private&proxy_id=unrelated", 200, nil},
		{"wrong owner", "all=true&ownership=private&user_id=99999", 200, nil},
		{"invalid ownership", "all=true&ownership=typo", 400, nil},
		{"repeated ownership", "all=true&ownership=private&ownership=public", 400, nil},
		{"malformed filter", "all=true&ownership=%ZZ", 400, nil},
		{"negative index", "index=-1", 400, nil},
		{"malformed index", "index=abc", 400, nil},
		{"ambiguous delete", "all=true&index=0", 400, nil},
		{"conflicting index", "index=0&id=b", 400, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, userID, proxyID := newCredentialScopeTestHandler(t)
			ctx := t.Context()
			router := gin.New()
			const path = "/v8/management/credentials"
			router.GET(path, h.ListCredentialsV8)
			router.DELETE(path, h.DeleteAuthFile)
			if tc.query == "index=0&"+public {
				list := httptest.NewRecorder()
				router.ServeHTTP(list, httptest.NewRequest(http.MethodGet, path+"?"+public, nil))
				var result struct{ Files []struct{ ID string } }
				if errList := json.Unmarshal(list.Body.Bytes(), &result); errList != nil || list.Code != 200 || len(result.Files) != 2 || result.Files[0].ID != "c" {
					t.Fatalf("unexpected filtered list: %+v, %v", result.Files, errList)
				}
			}
			query := strings.NewReplacer("USER", fmt.Sprint(userID), "PROXY", proxyID).Replace(tc.query)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, path+"?"+query, nil))
			if response.Code != tc.status {
				t.Errorf("status = %d, want %d", response.Code, tc.status)
			}
			if tc.status == 200 && strings.HasPrefix(query, "all=") {
				var result struct{ Deleted *int }
				if errJSON := json.Unmarshal(response.Body.Bytes(), &result); errJSON != nil || result.Deleted == nil || *result.Deleted != len(tc.deleted) {
					t.Errorf("unexpected bulk result: %s", response.Body.String())
				}
			}
			auths, errAuths := h.repo.ListAuths(ctx)
			if errAuths != nil {
				t.Fatal(errAuths)
			}
			for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
				present := slices.ContainsFunc(auths, func(a *coreauth.Auth) bool { return a.ID == id })
				if present == slices.Contains(tc.deleted, id) {
					t.Errorf("unexpected presence of %s: %t", id, present)
				}
			}
			if valid, errKey := h.repo.ValidateAPIKey(ctx, "dedicated"); errKey != nil || valid == slices.Contains(tc.deleted, "a") {
				t.Errorf("dedicated key valid = %t, error = %v", valid, errKey)
			}
		})
	}
}

func TestCredentialActionScope(t *testing.T) {
	const path = "/v8/management/credentials"
	const filtered = "?ownership=public&provider=CODEX&status=active&index=0"
	for _, tc := range []struct {
		name, method, target, body string
		status                     int
	}{
		{"public download", "GET", "/download" + filtered, "", 200},
		{"download by id", "GET", "/download?id=c&name=a.json", "", 200},
		{"public concurrency", "PATCH", "/fields" + filtered, `{"max_in_flight":7}`, 200},
		{"legacy body index", "PATCH", "/fields", `{"index":"c","max_in_flight":7}`, 200},
		{"matching aliases", "PATCH", "/fields?id=c", `{"uuid":"c","auth_index":"c","name":"y.json","max_in_flight":7}`, 200},
		{"public status", "PATCH", "/status?ownership=public&status=active", `{"name":"a.json","disabled":true}`, 200},
		{"status by id", "PATCH", "/status", `{"name":"d","disabled":true}`, 200},
		{"ambiguous download", "GET", "/download?file=a.json", "", 409},
		{"ambiguous status", "PATCH", "/status", `{"name":"a.json","disabled":true}`, 409},
		{"ambiguous fields", "PATCH", "/fields", `{"name":"a.json","max_in_flight":7}`, 409},
		{"outside scope", "GET", "/download?ownership=public&id=a", "", 404},
		{"outside status scope", "PATCH", "/status?ownership=public", `{"name":"a","disabled":true}`, 404},
		{"conflicting status target", "PATCH", "/status?id=a", `{"name":"d","disabled":true}`, 400},
		{"unscoped private index", "PATCH", "/fields?index=0", `{"max_in_flight":7}`, 400},
		{"stale id", "PATCH", "/fields", `{"id":"missing","name":"y.json","max_in_flight":7}`, 404},
		{"conflicting index", "PATCH", "/fields" + filtered, `{"id":"a","max_in_flight":7}`, 400},
		{"conflicting aliases", "PATCH", "/fields?id=a", `{"auth_index":"c","max_in_flight":7}`, 400},
		{"negative index", "GET", "/download?index=-1", "", 400},
		{"outside index", "GET", "/download?ownership=private&index=1", "", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := newCredentialScopeTestHandler(t)
			router := gin.New()
			router.GET(path+"/download", h.DownloadAuthFile)
			router.PATCH(path+"/fields", h.PatchAuthFileFields)
			router.PATCH(path+"/status", h.PatchAuthFileStatus)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, path+tc.target, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Errorf("status = %d, want %d", w.Code, tc.status)
			}
			if tc.method == "GET" && tc.status == 200 {
				var download struct{ Filename string }
				if errDecode := json.Unmarshal(w.Body.Bytes(), &download); errDecode != nil || download.Filename != "y.json" {
					t.Fatalf("wrong download: filename=%q, error=%v", download.Filename, errDecode)
				}
			}
			for _, id := range []string{"a", "b", "c", "d"} {
				a, _, errAuth := h.repo.GetAuth(t.Context(), id)
				if errAuth != nil {
					t.Fatal(errAuth)
				}
				wantDisabled := tc.status == 200 && strings.HasPrefix(tc.target, "/status") && id == "d"
				if a.Disabled != wantDisabled {
					t.Errorf("credential %s disabled=%t, want %t", id, a.Disabled, wantDisabled)
				}
				p, errPolicy := h.repo.GetCredentialConcurrencyPolicy(t.Context(), id)
				if errPolicy != nil {
					t.Fatal(errPolicy)
				}
				wantPolicy := tc.status == 200 && strings.HasPrefix(tc.target, "/fields") && id == "c"
				if (p.MaxInFlight != nil) != wantPolicy || (p.MaxInFlight != nil && *p.MaxInFlight != 7) {
					t.Errorf("unexpected concurrency policy for %s", id)
				}
			}
		})
	}
}

func TestRefreshCredentialScope(t *testing.T) {
	h, owner, proxy := newCredentialScopeTestHandler(t)
	rt, errRuntime := home.NewRuntime(&config.Config{AuthDir: t.TempDir()})
	if errRuntime != nil {
		t.Fatal(errRuntime)
	}
	h.runtime = rt
	var refreshed []string
	rt.SetClusterRefreshHandler(func(_ context.Context, id, _ string) ([]byte, error) {
		refreshed = append(refreshed, id)
		return nil, nil
	})
	const path = "/v8/management/credentials"
	router := gin.New()
	router.GET(path, h.ListCredentialsV8)
	router.POST(path+"/refresh", h.RefreshAuthFiles)
	list := httptest.NewRecorder()
	router.ServeHTTP(list, httptest.NewRequest("GET", path+"?ownership=private", nil))
	var expected struct{ Files []gin.H }
	if errList := json.Unmarshal(list.Body.Bytes(), &expected); errList != nil || len(expected.Files) != 1 {
		t.Fatalf("private list: %v", errList)
	}
	for _, tc := range []struct {
		name, query, body string
		status            int
		want              []string
	}{
		{"legacy all", "all=true", "", 200, []string{"a", "b", "c", "d"}},
		{"legacy all before name", "name=y.json&auth_index=b", `{"all":true}`, 200, []string{"a", "b", "c", "d"}},
		{"all with explicit id", "all=true", `{"id":"a"}`, 400, nil},
		{"missing target", "", "", 400, nil},
		{"public", "all=true&ownership=public&provider=CODEX", "", 200, []string{"b", "c"}},
		{"private", fmt.Sprintf("ownership=private&user_id=%d&proxy_id=%s", owner, proxy), `{"all":true}`, 200, []string{"a"}},
		{"wrong proxy", "all=true&proxy_id=other", "", 200, []string{}},
		{"body filters", "", fmt.Sprintf(`{"all":true,"ownership":"private","user_id":%d,"proxy_id":%q}`, owner, proxy), 200, []string{"a"}},
		{"wrong user", "", `{"all":true,"user_id":"99999"}`, 200, []string{}},
		{"provider and status", "", `{"all":true,"provider":"CLAUDE","status":"active"}`, 200, []string{"d"}},
		{"disabled filter", "all=true&status=disabled", "", 200, []string{}},
		{"invalid ownership", "all=true&ownership=unknown", "", 400, nil},
		{"conflicting filters", "ownership=public", `{"all":true,"ownership":"private"}`, 400, nil},
		{"ambiguous", "name=a.json", "", 409, nil},
		{"outside scope", "auth_index=a&ownership=public", "", 404, nil},
		{"missing id", "auth_index=missing&name=y.json", "", 404, nil},
		{"private by name", "name=a.json&ownership=private", "", 200, []string{"a"}},
		{"private by id", "auth_index=a", "", 200, []string{"a"}},
		{"private by body id", "", `{"id":"a","name":"a.json"}`, 200, []string{"a"}},
		{"public by position", "ownership=public&provider=codex&status=active&index=0", "", 200, []string{"c"}},
		{"public by id", "auth_index=a", `{"auth_index":"c"}`, 200, []string{"c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refreshed = nil
			req := httptest.NewRequest("POST", path+"/refresh?"+tc.query, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.status || !slices.Equal(refreshed, tc.want) {
				t.Fatalf("status=%d refreshed=%v, want %d %v", w.Code, refreshed, tc.status, tc.want)
			}
			if tc.status != 200 {
				return
			}
			var response struct {
				Auth    gin.H
				Results []struct {
					ID      string
					Success bool
				}
			}
			if errDecode := json.Unmarshal(w.Body.Bytes(), &response); errDecode != nil {
				t.Fatal(errDecode)
			}
			if strings.Contains(tc.query, "all=true") || strings.Contains(tc.body, `"all":true`) {
				if response.Results == nil || len(response.Results) != len(tc.want) {
					t.Fatalf("results=%d", len(response.Results))
				}
				for i, item := range response.Results {
					if !item.Success || item.ID != tc.want[i] {
						t.Errorf("unexpected refresh result %d", i)
					}
				}
				return
			}
			if response.Auth == nil || len(tc.want) != 1 {
				t.Fatal("expected one refreshed credential")
			}
			if tc.want[0] == "a" {
				for _, field := range []string{"id", "ownership", "user_id", "username", "proxy_id", "proxy_name", "api_key_id"} {
					if response.Auth[field] == nil || response.Auth[field] != expected.Files[0][field] {
						t.Errorf("incorrect private field %s", field)
					}
				}
				if _, ok := response.Auth["proxy_url"]; ok {
					t.Error("unexpected private proxy_url")
				}
			} else if response.Auth["ownership"] != "public" || response.Auth["id"] != tc.want[0] {
				t.Error("incorrect public entry")
			}
		})
	}
	t.Run("status changed during refresh", func(t *testing.T) {
		rt.SetClusterRefreshHandler(func(ctx context.Context, id, _ string) ([]byte, error) {
			disabled := true
			return nil, h.repo.ChangeUserCredential(ctx, owner, id, &disabled)
		})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path+"/refresh?auth_index=a&status=active", nil))
		var result struct{ Auth gin.H }
		if errDecode := json.Unmarshal(w.Body.Bytes(), &result); errDecode != nil || w.Code != http.StatusOK || result.Auth["id"] != "a" || result.Auth["disabled"] != true {
			t.Errorf("expected the refreshed credential with its new status, code=%d, error=%v", w.Code, errDecode)
		}
	})
	t.Run("withdrawn during refresh", func(t *testing.T) {
		rt.SetClusterRefreshHandler(func(ctx context.Context, id, _ string) ([]byte, error) {
			return nil, h.repo.SoftDeleteAuth(ctx, id)
		})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path+"/refresh?auth_index=b", nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", w.Code)
		}
	})
}
