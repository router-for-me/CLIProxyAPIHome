package management

import (
	"crypto/sha256"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"gopkg.in/yaml.v3"
)

func TestCredentialSDKGoogleUltra(t *testing.T) {
	const source = `config-version: 8
oauth:
  providers:
    google-ultra:
      client-id: fixture-id
      client-secret: fixture-secret
      client-version: fixture/1
`
	const id = "306b0a68-a752-4432-a0fd-b69ad003eb2d"
	for _, configured := range []bool{false, true} {
		name := "disabled"
		if configured {
			name = "configured"
		}
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{AuthDir: t.TempDir()}
			if configured {
				if err := config.ValidateV8Config([]byte(source)); err != nil {
					t.Fatal(err)
				}
				if err := yaml.Unmarshal([]byte(source), cfg); err != nil {
					t.Fatal(err)
				}
			}
			rt, err := home.NewRuntime(cfg)
			if err != nil {
				t.Fatal(err)
			}
			h, engine, closeDB := newAPIKeyManagementTestServerWithRuntime(t, rt)
			t.Cleanup(closeDB)
			t.Cleanup(rt.Stop)
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			rt.SetClusterAdapter(cluster.NewRuntimeAdapter(h.repo, "sdk-browser"))
			engine.GET("/v8/management/oauth/auth-url", h.StartOAuthV8)
			engine.GET("/v8/management/oauth/callback", h.PostOAuthCallback)
			engine.POST("/v8/management/credentials", h.UploadAuthFile)
			get := func(path string) int {
				return performRawAPIKeyManagementRequest(t, engine, http.MethodGet, "/v8/management/oauth/"+path, "", nil).Code
			}
			body := `{"type":"google-ultra","uuid":"` + id + `","access_token":"fixture","refresh_token":"fixture-renewal","dpop":{"jwk":{"d":"private"}}}`
			if r := performRawAPIKeyManagementRequest(t, engine, http.MethodPost, "/v8/management/credentials", body, nil); r.Code != http.StatusOK {
				t.Fatalf("upload HTTP %d", r.Code)
			}
			if err := rt.ReloadAuths(t.Context()); err != nil {
				t.Fatal(err)
			}
			models := registry.GetGlobalRegistry().GetModelsForClient(id)
			response := performRawAPIKeyManagementRequest(t, engine, http.MethodGet, "/v8/management/oauth/auth-url?provider=google-ultra", "", nil)
			if !configured {
				if response.Code != http.StatusBadRequest || len(models) != 0 {
					t.Fatalf("disabled provider: HTTP %d, %d models", response.Code, len(models))
				}
				return
			}
			expected := grants.DefaultOAuthModels("google-ultra")
			if len(expected) == 0 || len(expected) != len(models) {
				t.Fatalf("published %d models, SDK has %d", len(models), len(expected))
			}
			selected, errDispatch := rt.DispatchForAPIKey(t.Context(), expected[0].ID, nil, "")
			if errDispatch != nil || selected == nil || selected.AuthID != id {
				t.Fatalf("default SDK model was not dispatchable: %v", errDispatch)
			}
			var payload struct {
				URL, State string
				Expires    int `json:"expires_in"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &payload) != nil || payload.State == "" || payload.Expires <= 0 {
				t.Fatalf("start login HTTP %d", response.Code)
			}
			session, errSession := h.repo.GetOAuthSession(t.Context(), payload.State)
			if errSession != nil || session == nil || session.Provider != "google-ultra" || session.ExpiresAt.Sub(session.CreatedAt) != time.Duration(payload.Expires)*time.Second {
				t.Fatalf("invalid stored session: %v", errSession)
			}
			data, errData := cluster.OAuthSessionData(session)
			if errData != nil {
				t.Fatal(errData)
			}
			verifier := stringFromAny(data["code_verifier"])
			link, errLink := url.Parse(payload.URL)
			if errLink != nil || link.Host != "accounts.google.com" {
				t.Fatal("invalid authorization URL")
			}
			q := link.Query()
			digest := sha256.Sum256([]byte(verifier))
			if verifier == "" || q.Get("state") != payload.State || q.Get("nonce") == "" || q.Get("nonce") != data["nonce"] || q.Get("redirect_uri") != data["redirect_uri"] ||
				q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(digest[:]) || q.Get("client_id") != "fixture-id" {
				t.Fatal("authorization URL disagrees with the SDK session")
			}
			if strings.Contains(response.Body.String(), verifier) || strings.Contains(response.Body.String(), "fixture-secret") {
				t.Fatal("private authorization data returned")
			}
			callback := "callback?state=" + url.QueryEscape(payload.State) + "&error=access_denied&provider="
			if get(callback+"codex") != http.StatusBadRequest {
				t.Fatal("accepted mismatched provider")
			}
			if get(callback+"google-ai-ultra") != http.StatusOK {
				t.Fatal("SDK callback alias rejected")
			}
			if get(callback+"google-ultra") == http.StatusOK {
				t.Fatal("accepted a completed session twice")
			}
		})
	}
}
