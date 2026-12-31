package userapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	log "github.com/sirupsen/logrus"
)

var userOAuthProviders = []string{"codex", "claude", "antigravity", "xai", "devin", "google-ultra", "kimi", "kimi-ai", "meta", "copilot"}

// Shared by all handlers in this process, including device grants still starting.
var deviceLoginSlots = make(chan struct{}, 64)

var errInvalidCallback = errors.New("invalid OAuth callback")

// Each login uses its own configuration, including its assigned proxy.
func (h *Handler) grantConfig(raw string) *sdkconfig.Config {
	cfg := h.runtime.Config().ProviderGrantConfig()
	if cfg == nil {
		cfg = &sdkconfig.Config{}
	}
	cfg.ProxyURL = raw
	return cfg
}

func (h *Handler) failOAuth(ctx context.Context, owner uint, state string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if errFinish := h.repo.FinishUserOAuth(cleanup, owner, state, false); errFinish != nil {
		log.Warn("failed login cleanup deferred to session expiry")
	}
}

func (h *Handler) startOAuth(c *gin.Context) {
	var body struct {
		Provider string `json:"provider"`
		Domain   string `json:"domain"`
		Channel  string `json:"channel"`
	}
	if !decodeJSONBody(c, &body) {
		return
	}
	provider := strings.ToLower(strings.TrimSpace(body.Provider))
	target := c.Param("id")
	if provider == "" && target == "" {
		provider = "codex"
	}
	available := h.availableOAuthProviders()
	if provider != "" && !slices.Contains(available, provider) {
		respondError(c, http.StatusBadRequest, "unsupported_provider", nil)
		return
	}
	owner := c.GetUint(credentialOwner)
	state, errRand := randomToken(randomTokenBytes)
	if errRand != nil {
		credentialError(c, errRand)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	session, raw, errSession := h.repo.BeginUserOAuth(ctx, owner, provider, state, target, body.Domain, body.Channel)
	if errSession != nil {
		credentialError(c, errSession)
		return
	}
	// A failed start must release its reservation even when the request ends.
	var client *http.Client
	prepared := false
	defer func() {
		if !prepared {
			if client != nil {
				client.CloseIdleConnections()
			}
			h.failOAuth(ctx, owner, state)
		}
	}()
	provider = session.Provider
	capability, ok := grants.LookupOAuthProvider(provider)
	if !ok || !slices.Contains(available, provider) {
		respondError(c, http.StatusBadRequest, "unsupported_provider", nil)
		return
	}
	if !proxyutil.ValidSOCKS5(raw) {
		credentialError(c, cluster.ErrProxyUnavailable)
		return
	}
	cfg := h.grantConfig(raw)
	response := gin.H{"status": "pending", "provider": provider, "state": state}
	var data map[string]any
	var lifetime time.Duration
	var device *auth.DeviceLogin
	if capability.BrowserSession != "" {
		login, errStart := grants.BeginBrowserLogin(ctx, cfg, provider, state, true)
		if errStart != nil || login == nil || login.SessionData == nil || login.SessionProvider != capability.BrowserSession {
			if errors.Is(errStart, grants.ErrLoginNotConfigured) {
				respondError(c, http.StatusBadRequest, "unsupported_provider", nil)
				return
			}
			respondError(c, http.StatusBadGateway, "oauth_start_failed", nil)
			return
		}
		// Bind pasted redirects to the SDK-generated URL, including providers
		// whose SDK session only contains the PKCE verifier and challenge.
		link, errURL := url.Parse(login.URL)
		if errURL != nil || link.Query().Get("redirect_uri") == "" {
			respondError(c, http.StatusBadGateway, "oauth_start_failed", nil)
			return
		}
		data, lifetime = login.SessionData, login.Lifetime
		data["redirect_uri"] = link.Query().Get("redirect_uri")
		response["url"], response["flow"] = login.URL, "browser"
	} else {
		select {
		case deviceLoginSlots <- struct{}{}:
			// A prepared device session transfers its slot to the poller.
			defer func() {
				if !prepared {
					<-deviceLoginSlots
				}
			}()
		default:
			respondError(c, http.StatusServiceUnavailable, "device_login_capacity_exhausted", nil)
			return
		}
		var errClient error
		client, errClient = userOAuthClient(raw)
		if errClient != nil {
			credentialError(c, errClient)
			return
		}
		var errStart error
		device, errStart = auth.BeginDeviceLogin(ctx, cfg, provider, client)
		if errStart != nil {
			respondError(c, http.StatusBadGateway, "oauth_start_failed", nil)
			return
		}
		if device.ExpiresIn > 0 && device.ExpiresIn < int(cluster.OAuthSessionTTL/time.Second) {
			lifetime = time.Duration(device.ExpiresIn) * time.Second
		}
		response["url"], response["flow"] = device.URL, "device"
		if device.UserCode != "" {
			response["user_code"] = device.UserCode
		}
	}
	if lifetime > 0 && lifetime < session.ExpiresAt.Sub(session.CreatedAt) {
		session.ExpiresAt = session.CreatedAt.Add(lifetime)
	}
	if errSave := h.repo.PrepareUserOAuth(ctx, owner, state, data, session.ExpiresAt); errSave != nil {
		credentialError(c, errSave)
		return
	}
	prepared = true
	if device != nil {
		go h.pollDeviceLogin(owner, session, raw, device, client)
	}
	response["expires_at"] = session.ExpiresAt
	c.JSON(http.StatusOK, response)
}

// The start request ends before the user grants access. A cancellation
// on any Home node must also stop this node's SDK poller.
func (h *Handler) pollDeviceLogin(owner uint, s *cluster.OAuthSessionRecord, raw string, device *auth.DeviceLogin, client *http.Client) {
	defer func() { <-deviceLoginSlots }()
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), s.ExpiresAt.Sub(s.CreatedAt))
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				current, errStatus := h.repo.UserOAuthStatus(ctx, owner, s.State)
				if errStatus != nil || current.Status != "pending" {
					cancel()
					return
				}
			}
		}
	}()
	record, errLogin := device.Complete(ctx)
	cancel()
	<-done
	storeCtx, cancelStore := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStore()
	if errLogin != nil {
		h.failOAuth(storeCtx, owner, s.State)
		return
	}
	session, proxy, errClaim := h.repo.ClaimUserOAuth(storeCtx, owner, s.State)
	if errClaim != nil || proxy != raw || session.Provider != s.Provider {
		h.failOAuth(storeCtx, owner, s.State)
		return
	}
	id, errSave := h.saveCredential(storeCtx, owner, session, record)
	if errSave != nil {
		h.failOAuth(storeCtx, owner, s.State)
		return
	}
	h.refreshCredential(storeCtx, id)
}

func (h *Handler) oauthStatus(c *gin.Context) {
	ctx, cancel := requestContext(c)
	defer cancel()
	h.respondSession(c, ctx, c.Query("state"))
}

func (h *Handler) respondSession(c *gin.Context, ctx context.Context, state string) {
	session, errGet := h.repo.UserOAuthStatus(ctx, c.GetUint(credentialOwner), state)
	if errGet != nil {
		credentialError(c, errGet)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": session.Status, "provider": session.Provider, "credential_id": session.AuthID, "expires_at": session.ExpiresAt})
}

func (h *Handler) cancelOAuth(c *gin.Context) {
	ctx, cancel := requestContext(c)
	defer cancel()
	if errFinish := h.repo.FinishUserOAuth(ctx, c.GetUint(credentialOwner), c.Query("state"), true); errFinish != nil {
		credentialError(c, errFinish)
		return
	}
	respondOK(c)
}

type userCallback struct {
	State       string `json:"state"`
	RedirectURL string `json:"redirect_url"`
	Code        string `json:"code"`
	Error       string `json:"error"`
}

// Only the authenticated owner's pending browser session can accept a code.
// The redirect URL is parsed locally and never fetched.
func (b *userCallback) validate(s *cluster.OAuthSessionRecord) error {
	provider, ok := grants.LookupOAuthProvider(s.Provider)
	if !ok || provider.BrowserSession == "" {
		return errInvalidCallback
	}
	if raw := strings.TrimSpace(b.RedirectURL); raw != "" {
		data, errData := cluster.OAuthSessionData(s)
		if errData != nil {
			return errData
		}
		expected, _ := data["redirect_uri"].(string)
		if expected == "" && s.Provider == "codex" {
			// Sessions started before provider-aware callback validation.
			expected = "http://localhost:1455/auth/callback"
		}
		u, errParse := url.Parse(raw)
		if errParse != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.RawPath != "" || b.Code != "" || b.Error != "" {
			return errInvalidCallback
		}
		if s.Provider == "codex" && u.Host == "127.0.0.1:1455" {
			u.Host = "localhost:1455"
		}
		if u.Scheme+"://"+u.Host+u.Path != expected {
			return errInvalidCallback
		}
		q, errQuery := url.ParseQuery(u.RawQuery)
		if errQuery != nil || len(q["state"]) != 1 || q.Get("state") != b.State || len(q["code"])+len(q["error"]) != 1 {
			return errInvalidCallback
		}
		b.Code, b.Error = q.Get("code"), q.Get("error")
	}
	b.Code = strings.TrimSpace(b.Code)
	if (b.Code != "") == (b.Error != "") {
		return errInvalidCallback
	}
	return nil
}

func (h *Handler) completeOAuth(c *gin.Context) {
	var body userCallback
	if !decodeJSONBody(c, &body) {
		return
	}
	if body.State == "" || len(body.State) > 128 {
		respondError(c, http.StatusBadRequest, "invalid_callback", nil)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	owner := c.GetUint(credentialOwner)
	session, raw, errClaim := h.repo.ClaimUserOAuth(ctx, owner, body.State, body.validate)
	if errors.Is(errClaim, errInvalidCallback) {
		respondError(c, http.StatusBadRequest, "invalid_callback", nil)
		return
	}
	if errors.Is(errClaim, cluster.ErrOAuthSessionNotPending) {
		h.respondSession(c, ctx, body.State)
		return
	}
	if errClaim != nil {
		if errors.Is(errClaim, cluster.ErrProxyUnavailable) {
			h.failOAuth(ctx, owner, body.State)
		}
		credentialError(c, errClaim)
		return
	}
	if body.Error != "" {
		h.failOAuth(ctx, owner, body.State)
		respondError(c, http.StatusBadRequest, "oauth_denied", nil)
		return
	}
	id, errComplete := h.exchangeCredential(ctx, owner, session, raw, body.Code)
	if errComplete != nil {
		h.failOAuth(ctx, owner, body.State)
		switch {
		case errors.Is(errComplete, cluster.ErrAccountConflict), errors.Is(errComplete, cluster.ErrProxyUnavailable), errors.Is(errComplete, cluster.ErrOAuthSessionNotPending):
			credentialError(c, errComplete)
		default:
			respondError(c, http.StatusBadGateway, "oauth_exchange_failed", errComplete)
		}
		return
	}
	h.refreshCredential(ctx, id)
	c.JSON(http.StatusOK, gin.H{"status": "complete", "provider": session.Provider, "credential_id": id})
}

func userOAuthClient(raw string) (*http.Client, error) {
	if !proxyutil.ValidSOCKS5(raw) {
		return nil, cluster.ErrProxyUnavailable
	}
	tr, mode, errBuild := proxyutil.BuildHTTPTransport(raw)
	if errBuild != nil || tr == nil || mode != proxyutil.ModeProxy {
		return nil, cluster.ErrProxyUnavailable
	}
	return &http.Client{Transport: tr, CheckRedirect: proxyutil.SameOriginRedirectPolicy(nil), Timeout: 60 * time.Second}, nil
}

func (h *Handler) exchangeCredential(ctx context.Context, owner uint, session *cluster.OAuthSessionRecord, raw, code string) (string, error) {
	client, errClient := userOAuthClient(raw)
	if errClient != nil {
		return "", errClient
	}
	defer client.CloseIdleConnections()
	data, errData := cluster.OAuthSessionData(session)
	if errData != nil {
		return "", errData
	}
	provider, _ := grants.LookupOAuthProvider(session.Provider)
	record, errGrant := grants.CompleteBrowserLogin(ctx, h.grantConfig(raw), provider.BrowserSession, session.State, code, data, client)
	if errGrant != nil {
		return "", errGrant
	}
	return h.saveCredential(ctx, owner, session, record)
}

func (h *Handler) saveCredential(ctx context.Context, owner uint, session *cluster.OAuthSessionRecord, record *sdkauth.Auth) (string, error) {
	if record == nil || record.Provider != session.Provider {
		return "", cluster.ErrAccountConflict
	}
	metadata, errMeta := grants.LoginCredentialMetadata(record)
	if errMeta != nil {
		return "", errMeta
	}
	if session.AuthID != "" {
		// The repository validates the complete grant against the locked row
		// before projecting it with the original UUID and operator settings.
		candidate := &coreauth.Auth{ID: session.AuthID, Provider: record.Provider, Metadata: metadata, Attributes: record.Attributes}
		if errRenew := h.repo.CompleteUserOAuth(ctx, owner, session.State, candidate, ""); errRenew != nil {
			return "", errRenew
		}
		return session.AuthID, nil
	}
	provider, ok := grants.LookupOAuthProvider(record.Provider)
	access, _ := metadata["access_token"].(string)
	if record.Provider == "devin" {
		access, _ = metadata["session_token"].(string)
	}
	view := &sdkauth.Auth{Provider: record.Provider, Metadata: metadata, Attributes: record.Attributes}
	if !ok || strings.TrimSpace(access) == "" || (provider.RefreshFamily != "" && grants.BuiltInRefreshReason(view) != "") {
		return "", errors.New("incomplete OAuth grant")
	}
	delete(metadata, "uuid")
	payload, errJSON := json.Marshal(metadata)
	if errJSON != nil {
		return "", errJSON
	}
	updated, id, _, errUUID := cluster.EnsureOAuthPayloadUUID(payload)
	if errUUID != nil {
		return "", errUUID
	}
	auths, errParse := cluster.SynthesizeOAuthPayload(h.runtime.Config(), nil, updated, id, "")
	if errParse != nil {
		return "", errParse
	}
	if len(auths) != 1 || auths[0] == nil || auths[0].ID != id || auths[0].Provider != session.Provider {
		return "", cluster.ErrAccountConflict
	}
	key, errKey := generateAPIKey(cluster.APIKeyDedicated)
	if errKey != nil {
		return "", errKey
	}
	if errCommit := h.repo.CompleteUserOAuth(ctx, owner, session.State, auths[0], key); errCommit != nil {
		return "", errCommit
	}
	return id, nil
}
