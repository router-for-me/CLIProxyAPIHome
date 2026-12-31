package management

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
)

// ListAuthFiles preserves the v0 credential list contract without plugin quota metadata.
func (h *Handler) ListAuthFiles(c *gin.Context) {
	h.listAuthFiles(c, nil, false)
}

// matchingOAuthFiles filters the repository result in place. Only lists and
// positional lookups need the display order.
func matchingOAuthFiles(auths []*coreauth.Auth, query url.Values, proxies map[string]cluster.CredentialProxyInfo, orderByName bool) []*coreauth.Auth {
	ownership, userID, proxyID := query.Get("ownership"), query.Get("user_id"), query.Get("proxy_id")
	provider, status := query.Get("provider"), query.Get("status")
	files := auths[:0]
	for _, auth := range auths {
		if !isOAuthAuth(auth) {
			continue
		}
		if provider != "" && !strings.EqualFold(provider, auth.Provider) {
			continue
		}
		if status != "" && status != string(auth.Status) {
			continue
		}
		if proxyID != "" && proxyID != proxies[auth.ID].EffectiveProxyID {
			continue
		}
		if auth.OwnerUserID == nil {
			if (ownership != "" && ownership != "public") || userID != "" {
				continue
			}
		} else {
			if ownership != "" && ownership != "private" {
				continue
			}
			if userID != "" && userID != strconv.FormatUint(uint64(*auth.OwnerUserID), 10) {
				continue
			}
		}
		files = append(files, auth)
	}
	if orderByName {
		// Keep the database row order from ListAuths for identical filenames.
		sort.SliceStable(files, func(i, j int) bool {
			return authFileDisplayName(files[i]) < authFileDisplayName(files[j])
		})
	}
	return files
}

func (h *Handler) listAuthFiles(c *gin.Context, quotaPluginIDs map[string]string, includeOwnership bool) {
	ctx, cancel := h.requestContext(c)
	defer cancel()
	auths, errAuths := h.repo.ListAuths(ctx)
	if errAuths != nil {
		respondError(c, http.StatusInternalServerError, "auth_load_failed", errAuths)
		return
	}
	var query url.Values
	if includeOwnership {
		query = c.Request.URL.Query()
	}
	files, observedAt, errEntries := h.authFileEntries(ctx, auths, query, quotaPluginIDs, includeOwnership)
	if errEntries != nil {
		respondError(c, http.StatusInternalServerError, "credential_owner_load_failed", nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"in_flight_observed_at": observedAt, "files": files})
}

// authFileEntries keeps single refresh responses consistent with the management list.
func (h *Handler) authFileEntries(ctx context.Context, auths []*coreauth.Auth, query url.Values, quotaPluginIDs map[string]string, includeOwnership bool) ([]gin.H, any, error) {
	var users map[uint]cluster.UserProxyInfo
	var keys map[string]uint
	var proxies map[string]cluster.CredentialProxyInfo
	if includeOwnership {
		var errProxies error
		proxies, errProxies = h.repo.CredentialProxies(ctx, auths)
		if errProxies != nil {
			return nil, nil, errProxies
		}
	}
	auths = matchingOAuthFiles(auths, query, proxies, true)
	if includeOwnership && slices.ContainsFunc(auths, func(a *coreauth.Auth) bool {
		return a != nil && a.OwnerUserID != nil
	}) {
		var owner uint
		if len(auths) == 1 {
			owner = *auths[0].OwnerUserID
		}
		var errRead error
		users, errRead = h.repo.UserProxyInfo(ctx, owner, "")
		if errRead == nil {
			keys, errRead = h.repo.DedicatedKeyIDs(ctx)
		}
		if errRead != nil {
			return nil, nil, errRead
		}
	}
	observation, errObservation := h.repo.ReadInFlightObservation(ctx, h.inFlightStaleAfter())
	var observationRead *cluster.InFlightObservationReadModel
	if errObservation == nil {
		observationRead = &observation
	}
	states, errStates := h.repo.ReadConcurrencyState(ctx)
	limiterAvailable := errStates == nil
	observedCredentials := map[string]cluster.InFlightObservedCredentialItem{}
	if observationRead != nil {
		observedCredentials = observedCredentialsByID(*observationRead)
	}
	statesByCredential := make(map[string]cluster.CredentialConcurrencyState, len(states))
	for index := range states {
		state := states[index]
		statesByCredential[state.CredentialID] = state
	}
	files := make([]gin.H, 0, len(auths))
	for _, auth := range auths {
		entry := authFileEntry(auth)
		if includeOwnership {
			proxy := proxies[auth.ID]
			entry["ownership"] = proxy.Ownership
			entry["supports_reauthorization"] = auth.OwnerUserID == nil && cluster.SupportsOAuthReauthorization(auth)
			entry["effective_proxy_id"] = proxy.EffectiveProxyID
			if proxy.EffectiveProxyID != "" || auth.OwnerUserID != nil {
				entry["proxy_name"] = proxy.ProxyName
			}
			if auth.RequiresPoolProxy() {
				entry["proxy_id"] = proxy.ProxyID
				delete(entry, "proxy_url")
			}
			if auth.OwnerUserID != nil {
				entry["user_id"] = *auth.OwnerUserID
				entry["username"] = users[*auth.OwnerUserID].Username
				entry["api_key_id"] = keys[auth.ID]
			}
		}
		if pluginID := quotaPluginIDs[strings.ToLower(strings.TrimSpace(auth.Provider))]; pluginID != "" && auth.OwnerUserID == nil {
			entry["supports_quota"] = true
			entry["quota_provider"] = auth.Provider
			entry["quota_plugin_id"] = pluginID
		}
		observed, observedOK := observedCredentials[auth.ID]
		if observationRead != nil && observedOK {
			applyInFlightObservationToAuthFile(entry, *observationRead, observed)
		} else {
			applyNoInFlightObservationToAuthFile(entry)
		}
		if limiterAvailable {
			applyConcurrencyStateToAuthFile(entry, statesByCredential[auth.ID], observationRead, observed, observedOK)
		}
		files = append(files, entry)
	}
	var observedAt any
	if observationRead != nil {
		observedAt = inFlightObservedAt(*observationRead)
	}
	return files, observedAt, nil
}

// DownloadAuthFile downloads an auth file.
func (h *Handler) DownloadAuthFile(c *gin.Context) {
	ctx, cancel := h.requestContext(c)
	defer cancel()
	query := oauthFileQuery(c)
	if query == nil {
		return
	}
	auths, ok := h.selectOAuthFiles(c, ctx, query, false)
	if !ok {
		return
	}
	auth := auths[0]
	data, errMarshal := json.MarshalIndent(cluster.ConfiguredCredential(auth).Metadata, "", "  ")
	if errMarshal != nil {
		respondError(c, http.StatusInternalServerError, "marshal_failed", errMarshal)
		return
	}
	data = append(data, '\n')
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", authFileName(auth)))
	_, _ = c.Writer.Write(data)
}

func respondUploadError(c *gin.Context, err error) {
	if errors.Is(err, cluster.ErrProxyCapacity) {
		respondError(c, http.StatusConflict, "proxy_unavailable", nil)
		return
	}
	respondError(c, http.StatusBadRequest, "upload_failed", err)
}

// UploadAuthFile handles upload auth file.
func (h *Handler) UploadAuthFile(c *gin.Context) {
	// Validate request inputs before mutating persisted state.
	if strings.HasPrefix(strings.ToLower(c.ContentType()), "multipart/form-data") {
		headers, errHeaders := multipartHeaders(c)
		if errHeaders != nil {
			respondError(c, http.StatusBadRequest, "invalid multipart", errHeaders)
			return
		}
		if len(headers) == 0 {
			respondError(c, http.StatusBadRequest, "no files uploaded", nil)
			return
		}
		uploaded := make([]string, 0, len(headers))
		for _, header := range headers {
			name, errStore := h.storeUploadedOAuth(c, header)
			if errStore != nil {
				respondUploadError(c, errStore)
				return
			}
			uploaded = append(uploaded, name)
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "uploaded": len(uploaded), "files": uploaded})
		return
	}
	body, errRead := io.ReadAll(c.Request.Body)
	if errRead != nil {
		respondError(c, http.StatusBadRequest, "invalid body", errRead)
		return
	}
	name, errStore := h.storeOAuthPayload(c, body, "")
	if errStore != nil {
		respondUploadError(c, errStore)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "name": name})
}

// DeleteAuthFile limits legacy bulk requests to public credentials.
func (h *Handler) DeleteAuthFile(c *gin.Context) {
	query := oauthFileQuery(c)
	if query == nil {
		return
	}
	rawAll := strings.TrimSpace(query.Get("all"))
	all := rawAll == "1" || strings.EqualFold(rawAll, "true") || rawAll == "*"
	if all && query.Get("ownership") == "" {
		query.Set("ownership", "public")
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	auths, ok := h.selectOAuthFiles(c, ctx, query, all)
	if !ok {
		return
	}
	for _, auth := range auths {
		if errDelete := h.repo.SoftDeleteAuth(ctx, auth.ID); errDelete != nil {
			respondError(c, http.StatusInternalServerError, "write_failed", errDelete)
			return
		}
	}
	if errRefresh := h.refreshAuths(ctx); errRefresh != nil {
		respondError(c, http.StatusInternalServerError, "reload_failed", errRefresh)
		return
	}
	if all {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "deleted": len(auths)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// PatchAuthFileStatus applies a partial update to an auth file status.
func (h *Handler) PatchAuthFileStatus(c *gin.Context) {
	// Validate request inputs before mutating persisted state.
	var req struct {
		Name     string `json:"name"`
		Disabled *bool  `json:"disabled"`
	}
	if errBindJSON := c.ShouldBindJSON(&req); errBindJSON != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	if req.Disabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "disabled is required"})
		return
	}

	ctx, cancel := h.requestContext(c)
	defer cancel()
	query := oauthFileQuery(c)
	if query == nil {
		return
	}
	// Status changes have always used the body name, which may itself be an ID.
	if id, valid := credentialSelectorValue(query, "id", "uuid", "auth_index"); !valid || (id != "" && id != name) {
		respondError(c, http.StatusBadRequest, "invalid_credential_selector", nil)
		return
	}
	query.Add("name", name)
	auths, ok := h.selectOAuthFiles(c, ctx, query, false)
	if !ok {
		return
	}
	auth := auths[0]
	disabled := *req.Disabled
	applyAuthDisabledStatus(auth, disabled)
	if _, errUpsert := h.repo.UpsertAuth(ctx, auth, "update"); errUpsert != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to update auth: %v", errUpsert)})
		return
	}
	if errRefresh := h.refreshAuths(ctx); errRefresh != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to update auth: %v", errRefresh)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "disabled": disabled})
}

// PatchAuthFileFields applies a partial update to an auth file fields.
func (h *Handler) PatchAuthFileFields(c *gin.Context) {
	// Validate request inputs before mutating persisted state.
	var body map[string]json.RawMessage
	decoder := json.NewDecoder(c.Request.Body)
	decoder.UseNumber()
	if errDecode := decoder.Decode(&body); errDecode != nil {
		respondError(c, http.StatusBadRequest, "invalid body", errDecode)
		return
	}
	concurrencyPatch, errConcurrencyPatch := decodeConcurrencyPolicyPatchRequest(body)
	if errConcurrencyPatch != nil {
		respondError(c, http.StatusBadRequest, "invalid body", errConcurrencyPatch)
		return
	}
	query := oauthFileQuery(c)
	if query == nil {
		return
	}
	// The legacy JSON index is a credential ID. Only the query index is positional.
	for _, key := range []string{"id", "uuid", "auth_index", "index", "name", "file", "filename"} {
		raw, exists := body[key]
		if !exists {
			continue
		}
		var value any
		selectorDecoder := json.NewDecoder(bytes.NewReader(raw))
		selectorDecoder.UseNumber()
		if errValue := selectorDecoder.Decode(&value); errValue != nil {
			respondError(c, http.StatusBadRequest, "invalid_credential_selector", nil)
			return
		}
		if key == "index" {
			key = "id"
		}
		query.Add(key, stringFromAny(value))
	}
	ctx, cancel := h.requestContext(c)
	defer cancel()
	auths, ok := h.selectOAuthFiles(c, ctx, query, false)
	if !ok {
		return
	}
	auth := auths[0]
	removeOAuthFieldPatchIdentifierFields(body)
	removeOAuthFieldPatchConcurrencyFields(body)
	if auth.OwnerUserID != nil && len(body) > 0 {
		respondError(c, http.StatusConflict, "private_credential", nil)
		return
	}
	_, proxyURLSet := body["proxy_url"]
	_, legacyProxyURLSet := body["proxy-url"]
	if auth.PoolProxyID != "" && (proxyURLSet || legacyProxyURLSet) {
		respondError(c, http.StatusConflict, "credential_proxy_assigned", nil)
		return
	}
	changed, errPatch := applyOAuthFieldPatch(auth, body)
	if errPatch != nil {
		respondError(c, http.StatusBadRequest, "invalid body", errPatch)
		return
	}
	policyChanged := concurrencyPatch.MaxInFlight.Set || concurrencyPatch.MaxInFlightByModel.Set
	if !changed && !policyChanged {
		respondError(c, http.StatusBadRequest, "no fields to update", nil)
		return
	}
	if changed {
		auth.UpdatedAt = time.Now().UTC()
	}
	errWrite := h.repo.PatchAuthAndConcurrency(ctx, cluster.AuthConcurrencyPatchRequest{
		CredentialID:          auth.ID,
		Auth:                  auth,
		AuthChanged:           changed,
		PolicyPatch:           cluster.ConcurrencyPolicyPatch{MaxInFlight: concurrencyPatch.MaxInFlight, MaxInFlightByModel: concurrencyPatch.MaxInFlightByModel},
		ExpectedPolicyVersion: concurrencyPatch.Version,
	})
	if errWrite != nil {
		respondConcurrencyPolicyError(c, errWrite)
		return
	}
	if errRefresh := h.refreshAuths(ctx); errRefresh != nil {
		respondError(c, http.StatusInternalServerError, "reload_failed", errRefresh)
		return
	}
	respondOK(c)
}

// PostOAuthCallback handles a post o auth callback.
func (h *Handler) PostOAuthCallback(c *gin.Context) {
	h.handleOAuthCallback(c)
}

// storeUploadedOAuth stores an uploaded o auth.
func (h *Handler) storeUploadedOAuth(c *gin.Context, header *multipart.FileHeader) (string, error) {
	if header == nil {
		return "", fmt.Errorf("file is required")
	}
	if !strings.HasSuffix(strings.ToLower(filepath.Base(header.Filename)), ".json") {
		return "", fmt.Errorf("file must be .json")
	}
	src, errOpen := header.Open()
	if errOpen != nil {
		return "", errOpen
	}
	data, errRead := io.ReadAll(src)
	if errClose := src.Close(); errClose != nil && errRead == nil {
		errRead = errClose
	}
	if errRead != nil {
		return "", errRead
	}
	return h.storeOAuthPayload(c, data, header.Filename)
}

// storeOAuthPayload stores an o auth payload.
func (h *Handler) storeOAuthPayload(c *gin.Context, raw []byte, originalFilename string) (string, error) {
	ctx, cancel := h.requestContext(c)
	defer cancel()
	return h.storeOAuthPayloadWithContext(ctx, raw, originalFilename)
}

// storeOAuthPayloadWithContext stores an o auth payload with context.
func (h *Handler) storeOAuthPayloadWithContext(ctx context.Context, raw []byte, originalFilename string) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", fmt.Errorf("empty credential json")
	}
	updatedRaw, fileUUID, _, errUUID := cluster.EnsureOAuthPayloadUUID(raw)
	if errUUID != nil {
		return "", errUUID
	}

	auths, errSynthesize := h.synthesizeOAuthPayload(updatedRaw, fileUUID, originalFilename)
	if errSynthesize != nil {
		return "", errSynthesize
	}
	if len(auths) == 0 {
		return "", fmt.Errorf("unsupported credential json")
	}
	if state, ok := ctx.Value(oauthSessionStateKey{}).(string); ok && state != "" {
		if errComplete := h.repo.CompleteOAuthSessionWithAuths(ctx, state, auths); errComplete != nil {
			return "", errComplete
		}
	} else if errReplace := h.replaceOAuthPayloadAuths(ctx, fileUUID, auths); errReplace != nil {
		return "", errReplace
	}
	if errRefresh := h.refreshAuths(ctx); errRefresh != nil {
		return "", errRefresh
	}
	return fileUUID + ".json", nil
}

// synthesizeOAuthPayload handles a synthesize o auth payload.
func (h *Handler) synthesizeOAuthPayload(raw []byte, fileUUID string, originalFilename string) ([]*coreauth.Auth, error) {
	parser := h.pluginAuthParser
	if parser == nil && h.runtime != nil {
		parser = h.runtime
	}
	return cluster.SynthesizeOAuthPayload(h.runtime.Config(), parser, raw, fileUUID, originalFilename)
}

// replaceOAuthPayloadAuths handles a replace o auth payload auths.
func (h *Handler) replaceOAuthPayloadAuths(ctx context.Context, fileUUID string, auths []*coreauth.Auth) error {
	// Resolve credential context before calling upstream OAuth services.
	nextIDs := make(map[string]struct{}, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		nextIDs[auth.ID] = struct{}{}
		if _, errUpsert := h.repo.UpsertAuth(ctx, auth, "upsert"); errUpsert != nil {
			return errUpsert
		}
	}

	existingAuths, errExisting := h.repo.ListAuths(ctx)
	if errExisting != nil {
		return errExisting
	}
	for _, existing := range existingAuths {
		if !isOAuthPayloadAuth(existing, fileUUID) {
			continue
		}
		if _, ok := nextIDs[existing.ID]; ok {
			continue
		}
		if errDelete := h.repo.SoftDeleteAuth(ctx, existing.ID); errDelete != nil {
			return errDelete
		}
	}
	return nil
}

// isOAuthPayloadAuth reports whether o auth payload auth.
func isOAuthPayloadAuth(auth *coreauth.Auth, fileUUID string) bool {
	fileUUID = strings.TrimSpace(fileUUID)
	if auth == nil || fileUUID == "" {
		return false
	}
	return strings.TrimSpace(auth.ID) == fileUUID
}

// oauthFileQuery rejects malformed filters instead of silently broadening a request.
func oauthFileQuery(c *gin.Context) url.Values {
	query, errQuery := url.ParseQuery(c.Request.URL.RawQuery)
	if errQuery != nil {
		respondError(c, http.StatusBadRequest, "invalid_credential_filter", nil)
		return nil
	}
	for _, values := range query {
		if len(values) > 1 {
			respondError(c, http.StatusBadRequest, "invalid_credential_filter", nil)
			return nil
		}
	}
	return query
}

// Aliases and selectors supplied in both the query and body must agree.
func credentialSelectorValue(query url.Values, keys ...string) (string, bool) {
	var value string
	for _, key := range keys {
		for _, raw := range query[key] {
			next := strings.TrimSpace(raw)
			if next == "" {
				continue
			}
			if value != "" && value != next {
				return "", false
			}
			value = next
		}
	}
	return value, true
}

// selectOAuthFiles applies the list filters before resolving a single target.
// Only bulk requests may succeed with an empty result.
func (h *Handler) selectOAuthFiles(c *gin.Context, ctx context.Context, query url.Values, all bool) ([]*coreauth.Auth, bool) {
	ownership := query.Get("ownership")
	if ownership != "" && ownership != "public" && ownership != "private" {
		respondError(c, http.StatusBadRequest, "invalid_credential_filter", nil)
		return nil, false
	}
	id, validID := credentialSelectorValue(query, "id", "uuid", "auth_index")
	name, validName := credentialSelectorValue(query, "name", "file", "filename")
	byIndex := query.Has("index")
	conflictingTarget := (byIndex || all) && (id != "" || name != "")
	if !validID || !validName || conflictingTarget || (byIndex && all) {
		respondError(c, http.StatusBadRequest, "invalid_credential_selector", nil)
		return nil, false
	}
	var index int
	if byIndex {
		var errIndex error
		index, errIndex = strconv.Atoi(strings.TrimSpace(query.Get("index")))
		if errIndex != nil || index < 0 {
			respondError(c, http.StatusBadRequest, "invalid_credential_selector", nil)
			return nil, false
		}
	}
	var ids []string
	if id != "" {
		// An explicit ID must never fall back to another credential with the same name.
		ids = []string{id}
	}
	auths, errAuths := h.repo.ListAuths(ctx, ids...)
	if errAuths != nil {
		respondError(c, http.StatusInternalServerError, "auth_load_failed", errAuths)
		return nil, false
	}
	var proxies map[string]cluster.CredentialProxyInfo
	if query.Get("proxy_id") != "" {
		var errProxies error
		proxies, errProxies = h.repo.CredentialProxies(ctx, auths)
		if errProxies != nil {
			respondError(c, http.StatusInternalServerError, "credential_owner_load_failed", nil)
			return nil, false
		}
	}
	auths = matchingOAuthFiles(auths, query, proxies, byIndex)
	if all {
		return auths, true
	}
	switch {
	case byIndex:
		if index < len(auths) {
			if auths[index].OwnerUserID != nil && ownership != "private" {
				respondError(c, http.StatusBadRequest, "private_ownership_required", nil)
				return nil, false
			}
			return auths[index : index+1], true
		}
	case id != "":
		if len(auths) == 1 {
			return auths, true
		}
	case name != "":
		var match *coreauth.Auth
		for _, auth := range auths {
			if auth.ID != name && authFileDisplayName(auth) != name {
				continue
			}
			if match != nil {
				respondError(c, http.StatusConflict, "ambiguous_credential_name", nil)
				return nil, false
			}
			match = auth
		}
		if match != nil {
			return []*coreauth.Auth{match}, true
		}
	}
	respondError(c, http.StatusNotFound, "not_found", nil)
	return nil, false
}

// isOAuthAuth reports whether o auth auth.
func isOAuthAuth(auth *coreauth.Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	if auth.Attributes != nil && strings.HasPrefix(strings.TrimSpace(auth.Attributes["source"]), "config:") {
		return false
	}
	typeValue := stringFromAny(auth.Metadata["type"])
	return typeValue != ""
}

// applyAuthDisabledStatus updates disabled status fields and persisted metadata.
func applyAuthDisabledStatus(auth *coreauth.Auth, disabled bool) {
	if auth != nil {
		auth.SetCredentialDisabled(disabled)
		auth.UpdatedAt = time.Now()
	}
}

// authFileEntry handles an auth file entry.
func authFileEntry(auth *coreauth.Auth) gin.H {
	fields := auth.CredentialFields()
	entry := gin.H{
		"id":             auth.ID,
		"auth_index":     auth.ID,
		"name":           authFileDisplayName(auth),
		"file_name":      authFileName(auth),
		"type":           auth.Provider,
		"provider":       auth.Provider,
		"label":          auth.Label,
		"status":         auth.Status,
		"status_message": auth.StatusMessage,
		"disabled":       auth.Disabled,
		"unavailable":    auth.Unavailable,
		"runtime_only":   auth.Attributes != nil && strings.EqualFold(auth.Attributes["runtime_only"], "true"),
		"source":         "db",
		"prefix":         prefixFromAuth(auth),
		"proxy_url":      proxyURLFromAuth(auth),
		"websockets":     fields.Websockets != nil && *fields.Websockets,
	}
	if email := stringFromAny(auth.Metadata["email"]); email != "" {
		entry["email"] = email
	}
	if fields.Priority != nil {
		entry["priority"] = *fields.Priority
	}
	if fields.Weight != nil {
		entry["weight"] = int(*fields.Weight)
	}
	if fields.Note != "" {
		entry["note"] = fields.Note
	}
	if fields.HTTPToWebsockets != nil {
		entry["http_to_websockets"] = *fields.HTTPToWebsockets
	}
	if !auth.CreatedAt.IsZero() {
		entry["created_at"] = auth.CreatedAt
	}
	if !auth.UpdatedAt.IsZero() {
		entry["updated_at"] = auth.UpdatedAt
		entry["modtime"] = auth.UpdatedAt
	}
	// Surface the cooling override so the management UI can distinguish an
	// explicit false value from an absent override (mirrors apiKeyAuthToMap).
	if disabledCooling := auth.DisableCoolingOverride(); disabledCooling != nil {
		entry["disable-cooling"] = *disabledCooling
	}
	if requestRetry, ok := auth.RequestRetryOverride(); ok {
		entry["request-retry"] = requestRetry
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "xai") || fields.UsingAPI != nil {
		entry["using_api"] = fields.UsingAPI != nil && *fields.UsingAPI
	}
	return entry
}

// authFileName handles an auth file name.
func authFileName(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if name := stringFromAny(auth.Metadata["filename"]); name != "" {
			return name
		}
	}
	return strings.TrimSpace(auth.ID) + ".json"
}

// authFileDisplayName returns a stable management-list name for the auth entry.
func authFileDisplayName(auth *coreauth.Auth) string {
	return authFileName(auth)
}

// applyOAuthFieldPatch applies an o auth field patch.
func applyOAuthFieldPatch(auth *coreauth.Auth, fields map[string]json.RawMessage) (bool, error) {
	if len(fields) == 0 {
		return false, nil
	}
	patch, err := grants.ParseCredentialFieldPatch(fields)
	if err != nil {
		return false, err
	}
	auth.ApplyCredentialFieldPatch(patch)
	return true, nil
}

func removeOAuthFieldPatchIdentifierFields(fields map[string]json.RawMessage) {
	for key := range fields {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "id", "uuid", "auth_index", "authindex", "index", "name", "file", "filename":
			delete(fields, key)
		}
	}
}

func removeOAuthFieldPatchConcurrencyFields(fields map[string]json.RawMessage) {
	for key := range fields {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "version", "max_in_flight", "max_in_flight_by_model":
			delete(fields, key)
		}
	}
}

// multipartHeaders handles a multipart headers.
func multipartHeaders(c *gin.Context) ([]*multipart.FileHeader, error) {
	form, errForm := c.MultipartForm()
	if errForm != nil {
		return nil, errForm
	}
	if form == nil {
		return nil, nil
	}
	keys := make([]string, 0, len(form.File))
	for key := range form.File {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	headers := make([]*multipart.FileHeader, 0)
	for _, key := range keys {
		headers = append(headers, form.File[key]...)
	}
	return headers, nil
}

// stringFromAny derives string from any.
func stringFromAny(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case fmt.Stringer:
		return strings.TrimSpace(typed.String())
	default:
		return ""
	}
}

func prefixFromAuth(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if prefix := strings.TrimSpace(auth.Prefix); prefix != "" {
		return prefix
	}
	if auth.Metadata != nil {
		return stringFromAny(auth.Metadata["prefix"])
	}
	return ""
}

func proxyURLFromAuth(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
		return proxyURL
	}
	if auth.Metadata != nil {
		if proxyURL := stringFromAny(auth.Metadata["proxy_url"]); proxyURL != "" {
			return proxyURL
		}
		return stringFromAny(auth.Metadata["proxy-url"])
	}
	return ""
}
