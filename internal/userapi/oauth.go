package userapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	log "github.com/sirupsen/logrus"
)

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
	}
	if !decodeJSONBody(c, &body) {
		return
	}
	provider := strings.ToLower(strings.TrimSpace(body.Provider))
	if provider == "" {
		provider = "codex"
	}
	if provider != "codex" {
		respondError(c, http.StatusBadRequest, "unsupported_provider", nil)
		return
	}
	owner := c.GetUint(credentialOwner)
	state, errRand := randomToken(randomTokenBytes)
	if errRand != nil {
		credentialError(c, errRand)
		return
	}
	ctx, cancel := requestContext(c)
	defer cancel()
	session, raw, errSession := h.repo.BeginUserOAuth(ctx, owner, provider, state, c.Param("id"))
	if errSession != nil {
		credentialError(c, errSession)
		return
	}
	login, errStart := grants.BeginBrowserLogin(ctx, h.grantConfig(raw), provider, state, true)
	if errStart != nil || login == nil || login.SessionProvider != provider {
		h.failOAuth(ctx, owner, state)
		respondError(c, http.StatusBadGateway, "oauth_start_failed", nil)
		return
	}
	if errSave := h.repo.PrepareUserOAuth(ctx, owner, state, login.SessionData); errSave != nil {
		h.failOAuth(ctx, owner, state)
		credentialError(c, errSave)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "pending", "provider": provider, "state": state, "url": login.URL, "expires_at": session.ExpiresAt})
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

// The redirect URL is parsed locally, never fetched. Require the state shown
// in the user's current dialog to match the provider's redirect exactly.
func (b *userCallback) valid() bool {
	if b.State == "" || len(b.State) > 128 {
		return false
	}
	if raw := strings.TrimSpace(b.RedirectURL); raw != "" {
		u, errParse := url.Parse(raw)
		if errParse != nil || u.Scheme != "http" || u.User != nil || (u.Host != "localhost:1455" && u.Host != "127.0.0.1:1455") || u.Path != "/auth/callback" || u.Fragment != "" || b.Code != "" || b.Error != "" {
			return false
		}
		q, errQuery := url.ParseQuery(u.RawQuery)
		if errQuery != nil || len(q["state"]) != 1 || q.Get("state") != b.State || len(q["code"]) > 1 || len(q["error"]) > 1 {
			return false
		}
		b.Code, b.Error = q.Get("code"), q.Get("error")
	}
	b.Code = strings.TrimSpace(b.Code)
	return (b.Code != "") != (b.Error != "")
}

func (h *Handler) completeOAuth(c *gin.Context) {
	var body userCallback
	if !decodeJSONBody(c, &body) {
		return
	}
	if !body.valid() {
		respondError(c, http.StatusBadRequest, "invalid_callback", nil)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	owner := c.GetUint(credentialOwner)
	session, raw, errClaim := h.repo.ClaimUserOAuth(ctx, owner, body.State)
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

func (h *Handler) exchangeCredential(ctx context.Context, owner uint, session *cluster.OAuthSessionRecord, raw, code string) (string, error) {
	if !proxyutil.ValidSOCKS5(raw) || session.Provider != "codex" {
		return "", cluster.ErrProxyUnavailable
	}
	tr, mode, errBuild := proxyutil.BuildHTTPTransport(raw)
	if errBuild != nil || tr == nil || mode != proxyutil.ModeProxy {
		return "", cluster.ErrProxyUnavailable
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, CheckRedirect: proxyutil.SameOriginRedirectPolicy(nil)}
	data, errData := cluster.OAuthSessionData(session)
	if errData != nil {
		return "", errData
	}
	record, errGrant := grants.CompleteBrowserLogin(ctx, h.grantConfig(raw), session.Provider, session.State, code, data, client)
	if errGrant != nil {
		return "", errGrant
	}
	if record == nil || record.Provider != session.Provider {
		return "", cluster.ErrAccountConflict
	}
	metadata, errMeta := grants.LoginCredentialMetadata(record)
	if errMeta != nil {
		return "", errMeta
	}
	for _, field := range []string{"access_token", "refresh_token"} {
		if token, _ := metadata[field].(string); strings.TrimSpace(token) == "" {
			return "", errors.New("incomplete Codex OAuth grant")
		}
	}
	delete(metadata, "uuid")
	if session.AuthID != "" {
		metadata["uuid"] = session.AuthID
	}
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
	if len(auths) != 1 || auths[0] == nil || auths[0].ID != id {
		return "", cluster.ErrAccountConflict
	}
	var key string
	if session.AuthID == "" {
		var errKey error
		key, errKey = generateAPIKey()
		if errKey != nil {
			return "", errKey
		}
	}
	if errCommit := h.repo.CompleteUserOAuth(ctx, owner, session.State, auths[0], key); errCommit != nil {
		return "", errCommit
	}
	return id, nil
}
