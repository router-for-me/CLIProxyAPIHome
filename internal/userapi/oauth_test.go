package userapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"gopkg.in/yaml.v3"
)

// Each SDK request must reach this TLS server through the assigned SOCKS5 exit.
// Synthetic grants deliberately use the providers' different identity fields.
type privateOAuthUpstream struct {
	nonce         atomic.Value
	claudeRefresh atomic.Int32
	denyCopilot   atomic.Bool
}

func (up *privateOAuthUpstream) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var body any
	grant := gin.H{"access_token": "private-fixture-access", "refresh_token": "private-fixture-refresh", "expires_in": 3600}
	switch req.Host + req.URL.Path {
	case "platform.claude.com/v1/oauth/token":
		var request struct {
			Grant    string `json:"grant_type"`
			Verifier string `json:"code_verifier"`
		}
		if json.NewDecoder(req.Body).Decode(&request) != nil || (request.Grant == "authorization_code" && request.Verifier == "") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Grant == "refresh_token" {
			up.claudeRefresh.Add(1)
		}
		grant["account"] = gin.H{"uuid": "claude-id", "email_address": "person@example.org"}
		body = grant
	case "api.anthropic.com/api/oauth/profile":
		body = gin.H{"account": gin.H{"uuid": "claude-id", "email": "person@example.org"}}
	case "api.anthropic.com/api/oauth/claude_cli/roles":
		body = gin.H{}
	case "api.devin.ai/auth/cli/token":
		body = gin.H{"token": "private-fixture-devin"}
	case "api.devin.ai/v3/self":
		body = gin.H{"user_name": "person", "user_id": "devin-id", "org_id": "org"}
	case "auth.x.ai/.well-known/openid-configuration":
		body = gin.H{"authorization_endpoint": "https://auth.x.ai/authorize", "token_endpoint": "https://auth.x.ai/token"}
	case "auth.x.ai/token", "oauth2.googleapis.com/token":
		claims := gin.H{"email": "person@example.org", "sub": "xai-id"}
		if req.Host == "oauth2.googleapis.com" {
			if req.Header.Get("DPoP") == "" {
				body = grant
				break
			}
			claims["iss"], claims["aud"], claims["nonce"] = "https://accounts.google.com", "fixture-id", up.nonce.Load()
			claims["sub"], claims["exp"] = "google-ultra-id", time.Now().Add(time.Hour).Unix()
			grant["scope"] = "openid email https://www.googleapis.com/auth/generative-language.peruserquota"
		}
		encoded, _ := json.Marshal(claims)
		grant["id_token"] = "e30." + base64.RawURLEncoding.EncodeToString(encoded) + ".fixture"
		body = grant
	case "www.googleapis.com/oauth2/v2/userinfo":
		body = gin.H{"id": "123456789", "email": "person@example.org", "verified_email": true}
	case "daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist", "cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
		body = gin.H{"cloudaicompanionProject": "example-proj", "paidTier": gin.H{"id": "test-tier"}}
	case "auth.kimi.ai/api/oauth/device_authorization":
		body = gin.H{"device_code": "private-fixture-" + req.Host, "verification_uri": "https://auth.kimi.ai/login/device?user_code=ABCD", "expires_in": 120, "interval": 1}
	case "auth.kimi.com/api/oauth/device_authorization",
		"github.com/login/device/code", "auth.meta.com/oidc/device/authorization/":
		target := "https://" + req.Host + "/login/device"
		body = gin.H{"device_code": "private-fixture-" + req.Host, "user_code": "ABCD", "verification_uri": target, "expires_in": 120, "interval": 1}
	case "auth.kimi.com/api/oauth/token", "auth.kimi.ai/api/oauth/token":
		device := req.Header.Get("X-Msh-Device-Id")
		refresh := "private-fixture-" + req.Host + "-" + device
		if device == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.FormValue("grant_type") == "refresh_token" {
			if req.FormValue("refresh_token") != refresh {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			refresh += "-rotated"
		} else if req.FormValue("device_code") != "private-fixture-"+req.Host {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		grant["access_token"], grant["refresh_token"] = "private-fixture-access-"+device, refresh
		body = grant
	case "github.com/login/oauth/access_token":
		if up.denyCopilot.Load() {
			body = gin.H{"error": "access_denied", "error_description": "private-fixture-denied"}
		} else {
			body = gin.H{"access_token": "private-fixture-github"}
		}
	case "api.github.com/user":
		body = gin.H{"id": 147, "login": "gituser"}
	case "api.github.com/copilot_internal/v2/token":
		body = gin.H{"token": "private-fixture-copilot", "expires_at": time.Now().Add(time.Hour).Unix()}
	case "auth.meta.com/oidc/device/token/":
		body = gin.H{"access_token": "dca:private-fixture-meta", "expires_in": 3600}
	case "api.meta.ai/muse-code/key":
		body = gin.H{"api_key": "private-fixture-meta", "user_email": "meta@example.org"}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

func TestUserOAuthUnavailableProvider(t *testing.T) {
	h, router, _ := newUserEmailTestHandler(t, nil)
	name := "owner"
	owner, errCreate := h.repo.CreateUser(t.Context(), cluster.UserUpdate{Username: &name})
	if errCreate != nil {
		t.Fatal(errCreate)
	}
	bearer := createUserTestBearerToken(t, h, owner.ID, owner.SessionVersion)
	for _, provider := range []string{"custom", "vertex", "anthropic", "kimi.com", "google-ultra"} {
		result := privateEndpoint(t, router, "POST", "oauth/start", gin.H{"provider": provider}, bearer, 400)
		if result["error"] != "unsupported_provider" {
			t.Fatalf("unavailable provider %q reached proxy allocation", provider)
		}
	}
}

func TestUserOAuthProvidersViaSOCKS(t *testing.T) {
	roots := privateTestRoots(t)
	up := &privateOAuthUpstream{}
	server := httptest.NewUnstartedServer(up)
	server.Listener = &mockExit{Listener: server.Listener, t: t}
	server.StartTLS()
	t.Cleanup(server.Close)
	roots.AddCert(server.Certificate())
	h, router, db := newUserEmailTestHandler(t, func(cfg *config.Config) {
		if errConfig := yaml.Unmarshal([]byte("config-version: 8\noauth:\n  providers:\n    google-ultra: {client-id: fixture-id, client-secret: fixture-secret, client-version: fixture/1}\n"), cfg); errConfig != nil {
			t.Fatal(errConfig)
		}
		cfg.ProxyURL = "socks5://127.0.0.1:1"
	})
	ctx := t.Context()
	if _, errInit := h.repo.EnsureLifecycleConfig(ctx, 20*time.Second); errInit != nil {
		t.Fatal(errInit)
	}
	h.runtime.SetClusterAdapter(cluster.NewRuntimeAdapter(h.repo, "provider-test"))
	proxy := "socks5://exit-user:exit-secret@" + server.Listener.Addr().String()
	if _, errProxy := h.repo.CreateProxyPoolItem(ctx, cluster.ProxyPoolUpdate{Name: "login", ProxyURL: proxy, MaxUsers: 12}); errProxy != nil {
		t.Fatal(errProxy)
	}
	name, unlimited := "owner", true
	owner, errUser := h.repo.CreateUser(ctx, cluster.UserUpdate{Username: &name, CreditsUnlimited: &unlimited})
	if errUser != nil {
		t.Fatal(errUser)
	}
	bearer := createUserTestBearerToken(t, h, owner.ID, owner.SessionVersion)
	peer := gin.New()
	Register(peer.Group("/user"), NewHandler(cluster.NewRepository(db), h.runtime))
	providers := getUserCapabilities(t, router).OAuthProviders
	if !slices.Equal(providers, userOAuthProviders) || len(providers) != 10 {
		t.Fatalf("available providers: %v", providers)
	}
	poll := func(t *testing.T, state string) gin.H {
		t.Helper()
		deadline := time.NewTimer(20 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-deadline.C:
				t.Fatal("device flow did not finish")
			case <-ticker.C:
				result := privateEndpoint(t, peer, "GET", "oauth/status?state="+state, nil, bearer, 200)
				// The transaction commits before the worker reloads the runtime.
				if result["status"] == "complete" {
					id := result["credential_id"].(string)
					if _, loaded := h.runtime.CoreManager().GetByID(id); !loaded {
						continue
					}
					if result["provider"] != "copilot" && len(registry.GetGlobalRegistry().GetModelsForClient(id)) == 0 {
						continue
					}
				}
				if result["status"] != "pending" && result["status"] != "exchanging" {
					return result
				}
			}
		}
	}
	// Acquiring every slot also waits for any preceding poller to exit.
	fillSlots := func(t *testing.T) {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for range cap(deviceLoginSlots) {
			select {
			case deviceLoginSlots <- struct{}{}:
				t.Cleanup(func() { <-deviceLoginSlots })
			case <-deadline.C:
				t.Fatal("device login slot not released")
			}
		}
	}
	t.Run("saturated", func(t *testing.T) {
		fillSlots(t)
		result := privateEndpoint(t, peer, "POST", "oauth/start", gin.H{"provider": "kimi"}, bearer, 503)
		if result["error"] != "device_login_capacity_exhausted" {
			t.Fatalf("unexpected error: %v", result["error"])
		}
		if counts, errCount := h.repo.ProxyOccupancy(ctx); errCount != nil || len(counts) != 0 {
			t.Fatalf("rejected login held a reservation: %v", errCount)
		}
		var active int64
		if errCount := db.Model(&cluster.OAuthSessionRecord{}).Where("user_id = ? AND status IN ?", owner.ID, []string{"starting", "pending", "exchanging"}).Count(&active).Error; errCount != nil || active != 0 {
			t.Fatalf("active sessions after rejection: %d, %v", active, errCount)
		}
		var states []string
		for range 4 {
			login := privateEndpoint(t, router, "POST", "oauth/start", gin.H{"provider": "codex"}, bearer, 200)
			states = append(states, login["state"].(string))
		}
		if excess := privateEndpoint(t, peer, "POST", "oauth/start", gin.H{"provider": "codex"}, bearer, 429); excess["error"] != "oauth_session_limit" {
			t.Fatalf("unexpected error: %v", excess["error"])
		}
		for _, state := range states {
			privateEndpoint(t, peer, "DELETE", "oauth/session?state="+state, nil, bearer, 200)
		}
	})
	cancelled := privateEndpoint(t, router, "POST", "oauth/start", gin.H{"provider": "kimi"}, bearer, 200)
	cancelPath := "?state=" + cancelled["state"].(string)
	privateEndpoint(t, peer, "DELETE", "oauth/session"+cancelPath, nil, bearer, 200)
	if privateEndpoint(t, router, "GET", "oauth/status"+cancelPath, nil, bearer, 200)["status"] != "cancelled" {
		t.Fatal("device session did not cancel across nodes")
	}
	up.denyCopilot.Store(true)
	denied := privateEndpoint(t, router, "POST", "oauth/start", gin.H{"provider": "copilot"}, bearer, 200)
	if result := poll(t, denied["state"].(string)); result["status"] != "error" || result["credential_id"] != "" {
		t.Fatal("denied device flow created a credential")
	}
	t.Run("slots_after_cancel_and_denial", fillSlots)
	up.denyCopilot.Store(false)
	if counts, errCount := h.repo.ProxyOccupancy(ctx); errCount != nil || len(counts) != 0 {
		t.Fatalf("cancelled or failed device login held a proxy slot: %v", errCount)
	}
	pool := privateEndpoint(t, router, "POST", "private-pool/key", nil, bearer, 200)["api_key"].(string)
	var members []string
	for _, tc := range []struct{ provider, flow, account string }{
		{"claude", "browser", "claude-id"}, {"xai", "browser", "xai-id"}, {"devin", "browser", "devin-id"},
		{"google-ultra", "browser", "google-ultra-id"}, {"antigravity", "browser", ""},
		{"copilot", "device", "147"}, {"meta", "device", "meta@example.org"}, {"kimi", "device", ""}, {"kimi-ai", "device", ""},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			isKimi := tc.provider == "kimi" || tc.provider == "kimi-ai"
			start := privateEndpoint(t, router, "POST", "oauth/start", gin.H{"provider": " " + strings.ToUpper(tc.provider) + " "}, bearer, 200)
			state := start["state"].(string)
			if start["provider"] != tc.provider || start["flow"] != tc.flow || start["status"] != "pending" {
				t.Fatal("unexpected login provider or flow")
			}
			session, errStatus := h.repo.UserOAuthStatus(ctx, owner.ID, state)
			if errStatus != nil || session.Provider != tc.provider {
				t.Fatalf("invalid user session: %v", errStatus)
			}
			if admin, errAdmin := h.repo.GetOAuthSession(ctx, state); errAdmin != nil || admin != nil {
				t.Fatal("user session visible to management")
			}
			var result gin.H
			if tc.flow == "browser" {
				link, errParse := url.Parse(start["url"].(string))
				if errParse != nil || link.Query().Get("state") != state || link.Query().Get("code_challenge") == "" {
					t.Fatal("invalid browser authorization")
				}
				if tc.provider == "google-ultra" {
					up.nonce.Store(link.Query().Get("nonce"))
					if time.Until(session.ExpiresAt) > 10*time.Minute+time.Second {
						t.Fatal("ignored SDK login lifetime")
					}
				}
				callback := "?state=" + state + "&code=test"
				for _, invalid := range []string{"http://localhost:1455/auth/callback" + callback, link.Query().Get("redirect_uri") + callback + "&code=second"} {
					privateEndpoint(t, peer, "POST", "oauth/callback", gin.H{"state": state, "redirect_url": invalid}, bearer, 400)
				}
				result = privateEndpoint(t, peer, "POST", "oauth/callback", gin.H{"state": state, "redirect_url": link.Query().Get("redirect_uri") + callback}, bearer, 200)
			} else {
				if time.Until(session.ExpiresAt) > 121*time.Second {
					t.Fatal("device expiration missing")
				}
				if tc.provider == "kimi-ai" {
					if start["url"] != "https://auth.kimi.ai/login/device?user_code=ABCD" || start["user_code"] != nil {
						t.Fatal("Kimi AI verification link was not preserved")
					}
				} else if start["user_code"] != "ABCD" {
					t.Fatal("device user code missing")
				}
				privateEndpoint(t, peer, "POST", "oauth/callback", gin.H{"state": state, "code": "wrong-flow"}, bearer, 400)
				result = poll(t, state)
				if !isKimi {
					fillSlots(t)
				}
			}
			if result["status"] != "complete" || result["provider"] != tc.provider {
				t.Fatalf("unexpected login result: %v", result["status"])
			}
			id := result["credential_id"].(string)
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			path := "credentials/" + id
			view := privateEndpoint(t, router, "GET", path, nil, bearer, 200)
			if view["supports_reauthorization"] != true {
				t.Fatal("wrong reauthorization capability for provider")
			}
			if view["account_id"] != tc.account || view["provider"] != tc.provider || view["service_available"] != true {
				t.Fatal("incorrect account view")
			}
			row, _, errGet := h.repo.GetAuth(ctx, id)
			if errGet != nil || row == nil || row.Provider != tc.provider || row.ProxyURL != proxy || row.OwnerUserID == nil || *row.OwnerUserID != owner.ID {
				t.Fatalf("incorrect credential or proxy: %v", errGet)
			}
			key := privateEndpoint(t, router, "GET", path+"/key", nil, bearer, 200)["api_key"].(string)
			if isKimi {
				otherDomain := "kimi.ai"
				if tc.provider == "kimi-ai" {
					otherDomain = "kimi.com"
				}
				privateEndpoint(t, router, "POST", path+"/reauthorize", gin.H{"domain": otherDomain}, bearer, 404)
				renew := privateEndpoint(t, peer, "POST", path+"/reauthorize", gin.H{}, bearer, 200)
				if renew["provider"] != tc.provider || renew["flow"] != "device" || renew["url"] != start["url"] {
					t.Fatal("Kimi reauthorization changed device login domain")
				}
				status := poll(t, renew["state"].(string))
				fillSlots(t)
				if status["status"] != "complete" || status["credential_id"] != id || privateEndpoint(t, router, "GET", path+"/key", nil, bearer, 200)["api_key"] != key {
					t.Fatal("Kimi reauthorization did not preserve the credential and key")
				}
				current, _, errRenewed := h.repo.GetAuth(ctx, id)
				if errRenewed != nil || current == nil || current.Metadata["device_id"] == row.Metadata["device_id"] ||
					current.Metadata["refresh_token"] == row.Metadata["refresh_token"] || current.PoolProxyID != row.PoolProxyID {
					t.Fatalf("Kimi device login did not update the grant in place: %v", errRenewed)
				}
				beforeRefresh, _ := current.Metadata["refresh_token"].(string)
				refreshed, errRefresh := h.runtime.CoreManager().RefreshAuthCredential(ctx, current)
				if errRefresh != nil || refreshed == nil || refreshed.Metadata["refresh_token"] != beforeRefresh+"-rotated" {
					t.Fatalf("Kimi refresh did not use the new device and grant: %v", errRefresh)
				}
			}
			allowed, errAllowed := h.repo.AllowedAuthIDsForAPIKey(ctx, key)
			if errAllowed != nil || !slices.Equal(allowed, []string{id}) || !strings.HasPrefix(key, "sk_private_") {
				t.Fatalf("credential scope: %v", errAllowed)
			}
			members = append(members, id)
			slices.Sort(members)
			if got, errPool := h.repo.AllowedAuthIDsForAPIKey(ctx, pool); errPool != nil || !slices.Equal(got, members) {
				t.Fatalf("pool membership after %s login: %v", tc.provider, errPool)
			}
			// Copilot and Antigravity obtain their catalogs asynchronously.
			if tc.provider != "copilot" && tc.provider != "antigravity" {
				models := registry.GetGlobalRegistry().GetModelsForClient(id)
				if len(models) == 0 {
					t.Fatal("missing private model registration")
				}
				dispatch, errDispatch := h.runtime.DispatchForAPIKey(ctx, models[0].ID, nil, key)
				if errDispatch != nil || dispatch.AuthID != id || dispatch.Auth.ProxyURL != proxy {
					t.Fatalf("private model dispatch: %v", errDispatch)
				}
				selected, errPool := h.runtime.DispatchForAPIKey(ctx, models[0].ID, nil, pool)
				if errPool != nil || !slices.Contains(members, selected.AuthID) || selected.Auth.ProxyURL != proxy {
					t.Fatalf("pool dispatch for %s: %v", tc.provider, errPool)
				}
			}
			if tc.provider == "claude" {
				if _, errRefresh := h.runtime.CoreManager().RefreshAuthCredential(ctx, row); errRefresh != nil || up.claudeRefresh.Load() != 1 {
					t.Fatalf("Claude private refresh failed: %v", errRefresh)
				}
				start = privateEndpoint(t, router, "POST", path+"/reauthorize", gin.H{}, bearer, 200)
				if start["provider"] != "claude" {
					t.Fatal("reauthorization defaulted to another provider")
				}
				login := privateEndpoint(t, peer, "POST", "oauth/callback", gin.H{"state": start["state"], "code": "new-code"}, bearer, 200)
				if login["credential_id"] != id || privateEndpoint(t, router, "GET", path+"/key", nil, bearer, 200)["api_key"] != key {
					t.Fatal("reauthorization replaced credential or key")
				}
			}
		})
	}
	if rows, errRows := h.repo.UserCredentials(ctx, owner.ID, ""); errRows != nil || len(rows) != 9 {
		t.Fatalf("private credentials: count=%d err=%v", len(rows), errRows)
	}
	if privateEndpoint(t, peer, "GET", "oauth/status"+cancelPath, nil, bearer, 200)["status"] != "cancelled" {
		t.Fatal("device poller overwrote cancellation")
	}
}
