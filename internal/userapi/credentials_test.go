package userapi

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/quota"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

// Terminate the SOCKS handshake before handing the socket to a TLS test
// server. No DNS resolution or forwarding outside the loopback interface.
type mockExit struct {
	net.Listener
	t *testing.T
}

func (l *mockExit) Accept() (net.Conn, error) {
	conn, errAccept := l.Listener.Accept()
	if errAccept != nil {
		return nil, errAccept
	}
	if errHandshake := socksConnect(conn); errHandshake != nil {
		l.t.Errorf("SOCKS handshake: %v", errHandshake)
		if errClose := conn.Close(); errClose != nil {
			l.t.Error(errClose)
		}
		return nil, errHandshake
	}
	return conn, nil
}

func socksConnect(conn net.Conn) error {
	if errDeadline := conn.SetDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		return errDeadline
	}
	var data [260]byte
	read := func(n int) error { _, errRead := io.ReadFull(conn, data[:n]); return errRead }
	if errRead := read(2); errRead != nil {
		return errRead
	}
	if data[0] != 5 {
		return errors.New("expected SOCKS5")
	}
	if errMethods := read(int(data[1])); errMethods != nil {
		return errMethods
	}
	if _, errWrite := conn.Write([]byte{5, 2}); errWrite != nil {
		return errWrite
	}
	if errAuth := read(2); errAuth != nil {
		return errAuth
	}
	n := int(data[1])
	if errUser := read(n + 1); errUser != nil {
		return errUser
	}
	if string(data[:n]) != "exit-user" {
		return errors.New("wrong proxy username")
	}
	size := int(data[n])
	if errPass := read(size); errPass != nil {
		return errPass
	}
	if string(data[:size]) != "exit-secret" {
		return errors.New("wrong proxy password")
	}
	if _, errWrite := conn.Write([]byte{1, 0}); errWrite != nil {
		return errWrite
	}
	if errConnect := read(5); errConnect != nil {
		return errConnect
	}
	if data[0] != 5 || data[1] != 1 || data[3] != 3 {
		return errors.New("expected a hostname CONNECT")
	}
	length := int(data[4])
	if errHost := read(length + 2); errHost != nil {
		return errHost
	}
	host := string(data[:length])
	if data[length] != 1 || data[length+1] != 187 {
		return errors.New("expected an HTTPS upstream")
	}
	switch host {
	case "auth.openai.com", "chatgpt.com", "platform.claude.com", "api.anthropic.com", "auth.x.ai",
		"api.devin.ai", "server.codeium.com", "oauth2.googleapis.com", "www.googleapis.com",
		"daily-cloudcode-pa.googleapis.com", "cloudcode-pa.googleapis.com", "aicode.googleapis.com",
		"auth.kimi.com", "auth.kimi.ai", "github.com", "api.github.com", "api.individual.githubcopilot.com",
		"auth.meta.com", "api.meta.ai":
	default:
		return fmt.Errorf("unexpected test upstream %q", host)
	}
	if _, errWrite := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); errWrite != nil {
		return errWrite
	}
	return conn.SetDeadline(time.Time{})
}

type codexUpstream struct {
	name                     string
	codes, refreshes, probes atomic.Int32
	challenge                atomic.Value
}

func (up *codexUpstream) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch req.URL.Path {
	case "/oauth/token":
		name := up.name
		if req.FormValue("code") == "code-"+up.name+"-second" {
			name += "-second"
		}
		omit := strings.TrimPrefix(req.FormValue("code"), "code-"+name+"-missing-")
		incomplete := omit == "access_token" || omit == "refresh_token"
		if req.FormValue("grant_type") == "authorization_code" {
			digest := sha256.Sum256([]byte(req.FormValue("code_verifier")))
			if (!incomplete && req.FormValue("code") != "code-"+name) || base64.RawURLEncoding.EncodeToString(digest[:]) != up.challenge.Load() {
				http.Error(w, "wrong proxy or PKCE", http.StatusBadRequest)
				return
			}
			if !incomplete {
				up.codes.Add(1)
			}
		} else {
			if req.FormValue("refresh_token") != "refresh-"+up.name {
				http.Error(w, "wrong proxy", http.StatusBadRequest)
				return
			}
			up.refreshes.Add(1)
		}
		payload := fmt.Sprintf(`{"email":"%s@example.org","https://api.openai.com/auth":{"chatgpt_account_id":"%s","chatgpt_plan_type":"plus"}}`, name, name)
		token := "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
		grant := gin.H{"id_token": token, "access_token": "access-" + name, "refresh_token": "refresh-" + name, "expires_in": 3600, "token_type": "Bearer"}
		if incomplete {
			delete(grant, omit)
		}
		_ = json.NewEncoder(w).Encode(grant)
	case "/backend-api/wham/usage":
		if req.Header.Get("Authorization") != "Bearer access-"+up.name || req.Header.Get("Chatgpt-Account-Id") != up.name {
			http.Error(w, "wrong account", http.StatusForbidden)
			return
		}
		up.probes.Add(1)
		_, _ = io.WriteString(w, `{"rate_limit":{"primary_window":{"used_percent":25,"limit_window_seconds":18000,"reset_after_seconds":3600}}}`)
	case "/backend-api/wham/rate-limit-reset-credits":
		_, _ = io.WriteString(w, `{"available_count":0,"credits":[]}`)
	default:
		http.Error(w, "unexpected upstream", http.StatusNotFound)
	}
}

func privateEndpoint(t *testing.T, router http.Handler, method, path string, body any, token string, want int) gin.H {
	t.Helper()
	response := performUserJSONRequest(t, router, method, "/user/"+path, body, token)
	if response.Code != want {
		t.Fatalf("%s %s = %d, want %d", method, strings.Split(path, "?")[0], response.Code, want)
	}
	for _, secret := range []string{"socks5://", "exit-user", "exit-secret", "refresh-alice", "access-alice", "code_verifier", "id_token\"", "proxy_url", "127.0.0.1:", "private-fixture-", "device_code", "dca_token", "session_token", "antigravity_account_binding"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("private material in %s response", method)
		}
	}
	var result gin.H
	if errDecode := json.Unmarshal(response.Body.Bytes(), &result); errDecode != nil {
		t.Fatal(errDecode)
	}
	return result
}

// Tests using this transport run serially. They trust only the test exit's
// TLS certificate and fail any attempt to dial a direct upstream.
func privateTestRoots(t *testing.T) *x509.CertPool {
	t.Helper()
	roots := x509.NewCertPool()
	old := http.DefaultTransport
	testTransport := old.(*http.Transport).Clone()
	testTransport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com", MinVersion: tls.VersionTLS12}
	testTransport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("direct connections prohibited in test")
	}
	http.DefaultTransport = testTransport
	t.Cleanup(func() { http.DefaultTransport = old; testTransport.CloseIdleConnections() })
	return roots
}

func TestCollectCredentialQuotaLookupErrors(t *testing.T) {
	h, router, db := newUserEmailTestHandler(t, nil)
	name := "owner"
	owner, errCreate := h.repo.CreateUser(t.Context(), cluster.UserUpdate{Username: &name})
	if errCreate != nil {
		t.Fatal(errCreate)
	}
	bearer := createUserTestBearerToken(t, h, owner.ID, owner.SessionVersion)
	records := []cluster.AuthRecord{
		{UUID: "public", ID: "public", Index: "public", AuthJSON: cluster.JSONB(`{"id":"public"}`)},
		{UUID: "broken", ID: "broken", Index: "broken", UserID: &owner.ID, AuthJSON: cluster.JSONB(`{"id":"broken","disabled":[]}`)},
	}
	if errInsert := db.Create(&records).Error; errInsert != nil {
		t.Fatal(errInsert)
	}
	for _, id := range []string{"missing", "public"} {
		result := privateEndpoint(t, router, "POST", "credentials/"+id+"/quota", nil, bearer, http.StatusNotFound)
		if result["error"] != "not_found" {
			t.Fatalf("%s: unexpected error code %v", id, result["error"])
		}
	}
	result := privateEndpoint(t, router, "POST", "credentials/broken/quota", nil, bearer, http.StatusInternalServerError)
	if result["error"] != "credential_operation_failed" || result["message"] != "internal server error" {
		t.Fatal("credential decoding failure did not return a sanitized internal error")
	}
}

func TestPrivatePoolKeyLifecycle(t *testing.T) {
	ctx := t.Context()
	h, router, db := newUserEmailTestHandler(t, nil)
	if _, errInit := h.repo.EnsureLifecycleConfig(ctx, 20*time.Second); errInit != nil {
		t.Fatal(errInit)
	}
	h.runtime.SetClusterAdapter(cluster.NewRuntimeAdapter(h.repo, "worker"))
	peer := gin.New()
	Register(peer.Group("/user"), NewHandler(cluster.NewRepository(db), h.runtime))
	login := func(name string) string {
		t.Helper()
		user, errUser := h.repo.CreateUser(ctx, cluster.UserUpdate{Username: &name})
		if errUser != nil {
			t.Fatal(errUser)
		}
		return createUserTestBearerToken(t, h, user.ID, user.SessionVersion)
	}
	alice, bob := login("pool-alice"), login("pool-bob")
	const path = "private-pool/key"
	for _, method := range []string{"GET", "POST", "DELETE"} {
		privateEndpoint(t, router, method, path, nil, "", 401)
	}
	privateEndpoint(t, router, "POST", path+"/rotate", nil, "", 401)
	privateEndpoint(t, router, "GET", path, nil, alice, 404)
	privateEndpoint(t, router, "POST", path+"/rotate", nil, alice, 404)
	public := privateEndpoint(t, router, "POST", "api-keys", nil, alice, 200)["api_key"].(map[string]any)
	if public["key_type"] != "public" || !strings.HasPrefix(public["api_key"].(string), "sk_public_") {
		t.Fatal("unexpected generated public key")
	}
	for _, reserved := range []string{"sk_pool_custom", "sk_private_custom"} {
		if res := privateEndpoint(t, router, "POST", "api-keys", gin.H{"api_key": reserved}, alice, 400); res["error"] != "invalid_api_key_prefix" {
			t.Fatal("expected a key prefix error")
		}
		privateEndpoint(t, router, "PATCH", "api-keys", gin.H{"id": public["id"], "new_api_key": reserved}, alice, 400)
	}
	pool := privateEndpoint(t, router, "POST", path, nil, alice, 200)
	key := pool["api_key"].(string)
	if pool["key_type"] != "private_pool" || !strings.HasPrefix(key, "sk_pool_") {
		t.Fatal("unexpected generated pool key")
	}
	privateEndpoint(t, peer, "POST", path, nil, alice, 409)
	privateEndpoint(t, peer, "GET", path, nil, bob, 404)
	privateEndpoint(t, peer, "POST", path+"/rotate", nil, bob, 404)
	privateEndpoint(t, peer, "DELETE", path, nil, bob, 404)
	if got := privateEndpoint(t, peer, "GET", path, nil, alice, 200); got["api_key"] != key || got["id"] != pool["id"] {
		t.Fatal("pool creation was not stable across Home nodes")
	}
	ordinary := privateEndpoint(t, router, "GET", "api-keys", nil, alice, 200)["items"].([]any)
	if len(ordinary) != 1 || ordinary[0].(map[string]any)["id"] != public["id"] {
		t.Fatal("pool key entered the public key list")
	}
	privateEndpoint(t, router, "PATCH", "api-keys", gin.H{"id": pool["id"], "channels": []uint{}}, alice, 404)
	privateEndpoint(t, router, "DELETE", "api-keys", gin.H{"id": pool["id"]}, alice, 409)
	other := privateEndpoint(t, peer, "POST", path, nil, bob, 200)
	rotated := privateEndpoint(t, peer, "POST", path+"/rotate", nil, alice, 200)
	next := rotated["api_key"].(string)
	if next == key || rotated["id"] != pool["id"] || !strings.HasPrefix(next, "sk_pool_") {
		t.Fatal("rotation must only replace the secret")
	}
	if ok, errKey := h.repo.ValidateAPIKey(ctx, key); ok || errKey != nil {
		t.Fatal("retired key remained active")
	}
	privateEndpoint(t, router, "DELETE", path, nil, alice, 200)
	privateEndpoint(t, peer, "GET", path, nil, alice, 404)
	recreated := privateEndpoint(t, peer, "POST", path, nil, alice, 200)
	if recreated["api_key"] == next || recreated["api_key"] == key || recreated["id"] == pool["id"] {
		t.Fatal("recreated pool reused a retired key")
	}
	if ok, errKey := h.repo.ValidateAPIKey(ctx, next); ok || errKey != nil {
		t.Fatal("revoked key remained active")
	}
	if got := privateEndpoint(t, router, "GET", path, nil, bob, 200); got["api_key"] != other["api_key"] {
		t.Fatal("changed another user's pool")
	}
}

// This test is serial because it installs trust for httptest's certificate.
// Each login uses its own actual SOCKS5 dialer and the production SDK endpoint.
func TestUserCredentialCodexViaSOCKS(t *testing.T) {
	ctx := t.Context()
	h, router, db := newUserEmailTestHandler(t, func(cfg *config.Config) {
		cfg.RequestRetry = 1
	})
	if _, errInit := h.repo.EnsureLifecycleConfig(ctx, 20*time.Second); errInit != nil {
		t.Fatal(errInit)
	}
	h.runtime.SetClusterAdapter(cluster.NewRuntimeAdapter(h.repo, "worker"))
	collector := quota.NewCollector(h.repo, quota.Options{Owner: "test", GlobalProxyURL: "socks5://127.0.0.1:1"})
	h.QuotaRecollect = collector
	t.Cleanup(collector.Wait)
	roots := privateTestRoots(t)
	type owner struct {
		upstream                              *codexUpstream
		id                                    uint
		bearer, state, credential, key, proxy string
	}
	owners := make([]owner, 2)
	for i, name := range []string{"alice", "bob"} {
		a := &owners[i]
		a.upstream = &codexUpstream{name: name}
		server := httptest.NewUnstartedServer(a.upstream)
		server.Listener = &mockExit{Listener: server.Listener, t: t}
		server.StartTLS()
		t.Cleanup(server.Close)
		roots.AddCert(server.Certificate())
		a.proxy = "socks5://exit-user:exit-secret@" + server.Listener.Addr().String()
		capacity := 1
		if i == 0 {
			capacity = 2
		} // Alice adds a second credential later.
		if _, errProxy := h.repo.CreateProxyPoolItem(ctx, cluster.ProxyPoolUpdate{Name: name, ProxyURL: a.proxy, MaxUsers: capacity}); errProxy != nil {
			t.Fatal(errProxy)
		}
		unlimited := true
		user, errUser := h.repo.CreateUser(ctx, cluster.UserUpdate{Username: &name, CreditsUnlimited: &unlimited})
		if errUser != nil {
			t.Fatal(errUser)
		}
		a.id = user.ID
		a.bearer = createUserTestBearerToken(t, h, user.ID, user.SessionVersion)
		if i == 0 {
			for _, field := range []string{"access_token", "refresh_token"} {
				login := privateEndpoint(t, router, "POST", "oauth/start", gin.H{"provider": "codex"}, a.bearer, 200)
				u, _ := url.Parse(login["url"].(string))
				a.upstream.challenge.Store(u.Query().Get("code_challenge"))
				privateEndpoint(t, router, "POST", "oauth/callback", gin.H{"state": login["state"], "code": "code-" + name + "-missing-" + field}, a.bearer, 502)
				counts, errCounts := h.repo.ProxyOccupancy(ctx)
				keys, errKeys := h.repo.ListAPIKeyRecordsForUser(ctx, a.id)
				rows, errRows := h.repo.UserCredentials(ctx, a.id, "")
				if errCounts != nil || errKeys != nil || errRows != nil || len(counts)+len(keys)+len(rows) != 0 {
					t.Fatalf("incomplete %s grant left a reservation, credential or key", field)
				}
			}
		}
		start := privateEndpoint(t, router, "POST", "oauth/start", gin.H{"provider": "codex", "user_id": 9999, "proxy_url": "direct"}, a.bearer, 200)
		a.state = start["state"].(string)
		login, errLogin := url.Parse(start["url"].(string))
		if errLogin != nil || login.Query().Get("state") != a.state || login.Query().Get("code_challenge") == "" {
			t.Fatal("invalid login URL")
		}
		a.upstream.challenge.Store(login.Query().Get("code_challenge"))
		if admin, errAdmin := h.repo.GetOAuthSession(ctx, a.state); errAdmin != nil || admin != nil {
			t.Fatal("admin session accepted user state")
		}
	}
	first, other := &owners[0], &owners[1]
	privateEndpoint(t, router, "GET", "credentials", nil, "", 401)
	privateEndpoint(t, router, "GET", "oauth/status?state="+first.state, nil, other.bearer, 404)
	privateEndpoint(t, router, "DELETE", "oauth/session?state="+first.state, nil, other.bearer, 404)
	privateEndpoint(t, router, "POST", "oauth/callback", gin.H{"state": first.state, "code": "stolen"}, other.bearer, 404)
	privateEndpoint(t, router, "POST", "oauth/callback", gin.H{"state": first.state, "redirect_url": "http://localhost:1455/auth/callback?code=x&state=wrong"}, first.bearer, 400)
	// A second Home handler can claim the same database-backed sessions.
	node := NewHandler(cluster.NewRepository(db), h.runtime)
	peer := gin.New()
	Register(peer.Group("/user"), node)
	results := make(chan int, 2)
	for i := range owners {
		a := &owners[i]
		go func() {
			callback := "http://localhost:1455/auth/callback?state=" + a.state + "&code=code-" + a.upstream.name
			response := performUserJSONRequest(t, peer, "POST", "/user/oauth/callback", gin.H{"state": a.state, "redirect_url": callback}, a.bearer)
			var result struct {
				ID string `json:"credential_id"`
			}
			if errDecode := json.Unmarshal(response.Body.Bytes(), &result); errDecode != nil {
				t.Error(errDecode)
			}
			a.credential = result.ID
			results <- response.Code
		}()
	}
	for range owners {
		if code := <-results; code != 200 {
			t.Errorf("callback status=%d", code)
		}
	}
	if t.Failed() {
		return
	}
	for i := range owners {
		a := &owners[i]
		if a.credential == "" {
			t.Fatal("no credential")
		}
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.credential) })
		path := "credentials/" + a.credential
		replay := privateEndpoint(t, router, "POST", "oauth/callback", gin.H{"state": a.state, "code": "duplicate"}, a.bearer, 200)
		if replay["status"] != "complete" || replay["credential_id"] != a.credential || a.upstream.codes.Load() != 1 {
			t.Fatal("callback replay was not idempotent")
		}
		list := privateEndpoint(t, router, "GET", "credentials", nil, a.bearer, 200)
		if len(list["items"].([]any)) != 1 {
			t.Fatal("list isolation")
		}
		row := privateEndpoint(t, router, "GET", path, nil, a.bearer, 200)
		if row["account_id"] != a.upstream.name || row["service_available"] != true || row["api_key"] != nil || row["masked_key"] == "" {
			t.Fatal("credential view missing or unsafe")
		}
		key := privateEndpoint(t, router, "GET", path+"/key", nil, a.bearer, 200)
		a.key = key["api_key"].(string)
		if !strings.HasPrefix(a.key, "sk_private_") || key["key_type"] != "dedicated" {
			t.Fatal("invalid generated key")
		}
		auth, _, errGet := h.repo.GetAuth(ctx, a.credential)
		if errGet != nil || auth.ProxyURL != a.proxy || auth.OwnerUserID == nil || *auth.OwnerUserID != a.id {
			t.Fatal("incorrect private projection")
		}
		authResult, authErr := h.runtime.Authenticate(ctx, http.Header{"Authorization": {"Bearer " + a.key}})
		if authErr != nil || authResult.Principal != a.key {
			t.Fatal("dedicated key did not authenticate via the cluster store")
		}
		models := registry.GetGlobalRegistry().GetModelsForClient(a.credential)
		if len(models) == 0 {
			t.Fatal("missing model registration")
		}
		access := getUserModels(t, h.ListAccessibleModels, "/models/accessible", a.bearer)
		if len(access.Models) == 0 || !access.Access.Restricted || access.Access.Reason != modelAccessReasonCredentials {
			t.Fatal("dedicated keys must report credential-restricted model access")
		}
		model := models[0].ID
		headers := http.Header{"X-Session-Id": {"shared-session"}}
		dispatch, errDispatch := h.runtime.DispatchForAPIKey(ctx, model, headers, a.key)
		if errDispatch != nil || dispatch.AuthID != a.credential || dispatch.Auth.ProxyURL != a.proxy {
			t.Fatalf("private dispatch: %v", errDispatch)
		}
		if _, errPin := h.runtime.DispatchForAPIKeyWithConcurrency(ctx, model, headers, a.key, "", nil, owners[1-i].credential, home.DispatchConcurrencyContext{}); errPin == nil {
			t.Fatal("pinned credential bypassed scope")
		}
		if _, errRetry := h.runtime.DispatchForAPIKeyWithConcurrency(ctx, model, headers, a.key, "", []string{a.credential}, "", home.DispatchConcurrencyContext{RetryRound: 1}); errRetry == nil {
			t.Fatal("retry switched accounts")
		}
		privateEndpoint(t, router, "POST", path+"/quota", nil, a.bearer, 202)
		collector.Wait()
		view := privateEndpoint(t, router, "GET", path, nil, a.bearer, 200)["quota"].(map[string]any)
		if len(view["windows"].([]any)) == 0 || a.upstream.probes.Load() != 1 {
			t.Fatalf("quota query did not use the selected proxy, probes=%d", a.upstream.probes.Load())
		}
		if _, errRefresh := h.runtime.CoreManager().RefreshAuthCredential(ctx, auth); errRefresh != nil || a.upstream.refreshes.Load() != 1 {
			t.Fatalf("refresh did not use the selected proxy: %v", errRefresh)
		}
	}
	path := "credentials/" + first.credential
	for _, tc := range []struct{ method, suffix string }{
		{"GET", ""}, {"GET", "/key"}, {"POST", "/key/rotate"}, {"POST", "/quota"}, {"PATCH", ""}, {"DELETE", ""}, {"POST", "/reauthorize"},
	} {
		privateEndpoint(t, router, tc.method, path+tc.suffix, gin.H{"disabled": true}, other.bearer, 404)
	}
	reg := registry.GetGlobalRegistry()
	otherEpoch := reg.ClientRegistrationEpoch(other.credential)
	privateEndpoint(t, router, "PATCH", path, gin.H{"disabled": true}, first.bearer, 200)
	if len(reg.GetModelsForClient(first.credential)) != 0 || reg.ClientRegistrationEpoch(other.credential) <= otherEpoch {
		t.Fatal("disabling a private credential did not reload the full catalog")
	}
	privateEndpoint(t, router, "PATCH", path, gin.H{"disabled": false}, first.bearer, 200)
	if len(reg.GetModelsForClient(first.credential)) == 0 {
		t.Fatal("re-enabled credential is missing from the catalog")
	}
	rotated := privateEndpoint(t, router, "POST", path+"/key/rotate", nil, first.bearer, 200)
	if rotated["api_key"] == first.key || !strings.HasPrefix(rotated["api_key"].(string), "sk_private_") {
		t.Fatal("rotation did not replace the key")
	}
	start := privateEndpoint(t, router, "POST", path+"/reauthorize", nil, first.bearer, 200)
	authURL, _ := url.Parse(start["url"].(string))
	first.upstream.challenge.Store(authURL.Query().Get("code_challenge"))
	renew := privateEndpoint(t, peer, "POST", "oauth/callback", gin.H{"state": start["state"], "code": "code-alice"}, first.bearer, 200)
	if renew["credential_id"] != first.credential || privateEndpoint(t, router, "GET", path+"/key", nil, first.bearer, 200)["api_key"] != rotated["api_key"] {
		t.Fatal("reauthorization changed binding")
	}
	// Both accounts are eligible for the same model, user and affinity header.
	// A cooldown on the first key must never send it to the second account.
	pool := privateEndpoint(t, router, "POST", "private-pool/key", nil, first.bearer, 200)["api_key"].(string)
	second := privateEndpoint(t, router, "POST", "oauth/start", gin.H{"provider": "codex"}, first.bearer, 200)
	secondURL, _ := url.Parse(second["url"].(string))
	first.upstream.challenge.Store(secondURL.Query().Get("code_challenge"))
	added := privateEndpoint(t, peer, "POST", "oauth/callback", gin.H{"state": second["state"], "code": "code-alice-second"}, first.bearer, 200)
	sibling := added["credential_id"].(string)
	siblingKey := privateEndpoint(t, router, "GET", "credentials/"+sibling+"/key", nil, first.bearer, 200)["api_key"].(string)
	model := registry.GetGlobalRegistry().GetModelsForClient(first.credential)[0].ID
	headers := http.Header{"X-Session-Id": {"shared-session"}}
	for _, target := range []string{first.credential, sibling} {
		dispatch, errDispatch := h.runtime.DispatchForAPIKeyWithConcurrency(ctx, model, headers, pool, "", nil, target, home.DispatchConcurrencyContext{})
		if errDispatch != nil || dispatch.AuthID != target || dispatch.Auth.ProxyURL != first.proxy {
			t.Fatalf("pool member dispatch failed: %v", errDispatch)
		}
		retry, errRetry := h.runtime.DispatchForAPIKeyWithConcurrency(ctx, model, headers, pool, "", []string{target}, "", home.DispatchConcurrencyContext{RetryRound: 1})
		if errRetry != nil || retry.AuthID == target || (retry.AuthID != first.credential && retry.AuthID != sibling) {
			t.Fatalf("pool retry failed: %v", errRetry)
		}
	}
	if _, errPin := h.runtime.DispatchForAPIKeyWithConcurrency(ctx, model, headers, pool, "", nil, other.credential, home.DispatchConcurrencyContext{}); errPin == nil {
		t.Fatal("pool dispatched outside the owner's account")
	}
	if _, errRetry := h.runtime.DispatchForAPIKeyWithConcurrency(ctx, model, headers, pool, "", []string{first.credential, sibling}, "", home.DispatchConcurrencyContext{RetryRound: 1}); errRetry == nil {
		t.Fatal("exhausted pool switched owners")
	}
	for _, exceeded := range []bool{false, true} {
		retry := time.Now().UTC().Add(time.Hour)
		_, _, _, errMutate := h.repo.MutateAuth(ctx, first.credential, "update", func(a *coreauth.Auth) bool {
			blocked := &coreauth.ModelState{Status: coreauth.StatusError, Unavailable: true, NextRetryAfter: retry, UpdatedAt: time.Now().UTC()}
			if exceeded {
				blocked.Quota = coreauth.QuotaState{Exceeded: true, Reason: "quota", Scope: "model", NextRecoverAt: retry}
			}
			a.ModelStates = map[string]*coreauth.ModelState{model: blocked}
			return true
		})
		if errMutate != nil {
			t.Fatal(errMutate)
		}
		if errReload := h.runtime.ReloadAuths(ctx); errReload != nil {
			t.Fatal(errReload)
		}
		dispatch, errDispatch := h.runtime.DispatchForAPIKey(ctx, model, headers, siblingKey)
		if errDispatch != nil || dispatch.AuthID != sibling || dispatch.Auth.ProxyURL != first.proxy {
			t.Fatalf("sibling dispatch: %v", errDispatch)
		}
		if _, errBlocked := h.runtime.DispatchForAPIKey(ctx, model, headers, rotated["api_key"].(string)); errBlocked == nil {
			t.Fatalf("blocked account dispatched with quota exceeded=%t", exceeded)
		}
		if selected, errPool := h.runtime.DispatchForAPIKey(ctx, model, headers, pool); errPool != nil || selected.AuthID != sibling {
			t.Fatalf("pool did not skip blocked account with quota exceeded=%t: %v", exceeded, errPool)
		}
	}
	privateEndpoint(t, router, "DELETE", path, nil, first.bearer, 200)
	if _, found := h.runtime.CoreManager().GetByID(first.credential); found || len(reg.GetModelsForClient(first.credential)) != 0 {
		t.Fatal("deleted credential survived the full reload")
	}
	privateEndpoint(t, router, "GET", path, nil, first.bearer, 404)
	if valid, errKey := h.repo.ValidateAPIKey(ctx, rotated["api_key"].(string)); errKey != nil || valid {
		t.Fatal("key survived deletion")
	}
}
