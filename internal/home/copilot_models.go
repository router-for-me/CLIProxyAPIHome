package home

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	copilotauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/logging"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	decisionsProtocol           = "openai-decisions"
	copilotDecisionsEndpoint    = "/v1/decisions"
	copilotDecisionsModel       = "gpt-6-luna-decisions"
	copilotModelRefreshInterval = 15 * time.Minute
	copilotModelRetryInterval   = time.Minute
	copilotDiscoveryWorkers     = 4
)

type copilotAccountIdentity struct {
	base      string
	accountID string
	grant     string
	version   int64
}

type copilotAccountModels struct {
	identity    copilotAccountIdentity
	catalog     *copilotauth.Catalog
	nextProbeAt time.Time
}

func (s copilotAccountModels) due(identity copilotAccountIdentity, now time.Time) bool {
	return s.identity != identity || !now.Before(s.nextProbeAt)
}

func activeCopilotAccount(auth *coreauth.Auth) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), copilotauth.Provider) && !auth.Disabled && auth.Status != coreauth.StatusDisabled
}

func copilotTokenUsable(auth *coreauth.Auth, now time.Time) bool {
	if !activeCopilotAccount(auth) {
		return false
	}
	if !auth.RuntimeProjection && extractAccessToken(auth) == "" {
		return false
	}
	if expiry, hasExpiry := auth.ExpirationTime(); hasExpiry && !now.Before(expiry) {
		return false
	}
	return true
}

func copilotIdentity(auth *coreauth.Auth) copilotAccountIdentity {
	base, _ := auth.Metadata["base_url"].(string)
	if !copilotauth.TrustedAPI(base) {
		base = ""
	}
	accountID, _ := auth.Metadata["account_id"].(string)
	return copilotAccountIdentity{
		base: strings.TrimRight(base, "/"), accountID: accountID,
		grant: auth.CopilotGrantFingerprint(), version: auth.CredentialIdentityVersion,
	}
}

func (r *Runtime) registerCopilotModelsForAuth(auth *coreauth.Auth) {
	r.copilotMu.Lock()
	defer r.copilotMu.Unlock()
	r.registerCopilotModelsLocked(auth)
}

// registerCopilotModelsLocked publishes a Copilot account's eligible catalog models under copilotMu.
func (r *Runtime) registerCopilotModelsLocked(auth *coreauth.Auth) {
	if r.coreManager != nil {
		auth, _ = r.coreManager.GetByID(auth.ID)
	}
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), copilotauth.Provider) {
		return
	}
	if _, _, compat := openAICompatInfoFromAuth(auth); compat {
		return
	}
	unregisterLegacyModelClient(auth)
	snapshot := r.copilotAccounts[auth.ID]
	identity := copilotIdentity(auth)
	now := time.Now()
	usable := identity.base != "" && copilotTokenUsable(auth, now)
	if usable && snapshot.due(identity, now) {
		r.wakeCopilotDiscovery()
	}
	if probe := r.copilotProbes[auth.ID]; probe != nil && (!usable || *probe != identity) {
		delete(r.copilotProbes, auth.ID)
	}
	if !usable || snapshot.identity != identity {
		delete(r.copilotAccounts, auth.ID)
		r.registerResolvedModelsForAuth(auth, copilotauth.Provider, nil, nil)
		return
	}
	catalog := snapshot.catalog.Active(now)
	if catalog == nil {
		r.registerResolvedModelsForAuth(auth, copilotauth.Provider, nil, nil)
		return
	}
	// Discovery grants access by ID. Model definitions come from the active Copilot catalog.
	var models []*ModelInfo
	for _, model := range registry.GetCopilotModels() {
		if model == nil {
			continue
		}
		model.SupportsDecisions = catalog.AdvertisesDecisions(model.ID)
		if model.SupportsDecisions || (model.ID != copilotDecisionsModel && catalog.AllowsPublicModel(model.ID)) {
			setCopilotModelDisplayName(model, model.ID)
			applyModelNamespace(model, copilotauth.Provider, model.ID, model.ID)
			models = append(models, model)
		}
	}
	for _, model := range copilotauth.FusionModels {
		if catalog.HasTier(model.Tier) {
			id := strings.TrimPrefix(model.Model, copilotauth.ModelPrefix)
			info := &ModelInfo{ID: id, Object: "model", Type: copilotauth.Provider, OwnedBy: copilotauth.Provider,
				DisplayName: model.Name + " (Copilot)", SupportedInputModalities: []string{"TEXT", "IMAGE"}}
			applyModelNamespace(info, copilotauth.Provider, id, id)
			models = append(models, info)
		}
	}
	cfg := r.Config()
	authKind, excluded := r.modelRegistrationAuthSettings(cfg, copilotauth.Provider, auth)
	models, candidates := applyOAuthModelConfig(cfg, copilotauth.Provider, authKind, models, excluded, auth)
	r.registerResolvedModelsForAuth(auth, copilotauth.Provider, applyModelPrefixes(models, auth.Prefix, cfg != nil && cfg.ForceModelPrefix), candidates)
}

func (r *Runtime) copilotDispatchModel(decision *coreauth.DispatchDecision, route string, decisions bool, now time.Time) (*DispatchModelInfo, *copilotauth.CatalogSnapshot) {
	auth := decision.Auth
	if !copilotTokenUsable(auth, now) || auth.RuntimeProjection {
		return nil, nil
	}
	upstream := coreauth.CanonicalModelID(decision.UpstreamModel)
	nativeID, qualified := strings.CutPrefix(upstream, copilotauth.ModelPrefix)
	if !qualified || nativeID == "" {
		return nil, nil
	}
	r.copilotMu.RLock()
	defer r.copilotMu.RUnlock()
	identity := copilotIdentity(auth)
	if r.coreManager != nil {
		latest, _ := r.coreManager.GetByID(auth.ID)
		if !copilotTokenUsable(latest, now) || copilotIdentity(latest) != identity ||
			(!latest.RuntimeProjection && extractAccessToken(latest) != extractAccessToken(auth)) {
			return nil, nil
		}
	}
	snapshot := r.copilotAccounts[auth.ID]
	catalog := snapshot.catalog.Active(now)
	if snapshot.identity != identity || identity.base == "" || catalog == nil || catalog.AdvertisesDecisions(nativeID) != decisions {
		return nil, nil
	}
	tier := copilotauth.ModelTier(upstream)
	if tier == "" && registry.LookupStaticModelInfoByChannel(nativeID, copilotauth.Provider) == nil {
		return nil, nil
	}
	// Check the current publication under the same lock as the account permissions.
	modelRegistry := registry.GetGlobalRegistry()
	published, _ := modelRegistry.PublishedModelsForRoute(auth.ID, route)
	if published == nil || published.SourceModelID != upstream || published.MetadataModelID != nativeID || published.ResponseModelAlias != decision.OriginalAlias {
		return nil, nil
	}
	info := newDispatchModelInfo(upstream, published)
	if decisions && nativeID == copilotDecisionsModel {
		// CPA resolves the dedicated model's endpoint from its compatibility profile.
		return info, nil
	}
	execution := catalog.SnapshotForDispatch(auth.ID, identity.base, upstream, now)
	if execution == nil && decisions {
		// The SDK omits hidden models from concrete snapshots. Preserve the discovered override.
		execution = &copilotauth.CatalogSnapshot{
			AuthID: auth.ID, BaseURL: identity.base, ExpiresAt: catalog.ExpiresAt(),
			Models: []copilotauth.Model{{ID: nativeID, Endpoints: []string{copilotDecisionsEndpoint}}},
		}
	}
	if execution == nil {
		// Only an eligible concrete model may use CPA's legacy endpoint defaults.
		if tier != "" || nativeID == copilotDecisionsModel || !catalog.AllowsPublicModel(nativeID) {
			return nil, nil
		}
		return info, nil
	}
	if expiry, ok := auth.ExpirationTime(); ok && expiry.Before(execution.ExpiresAt) {
		execution.ExpiresAt = expiry
	}
	if execution.Fusion == nil {
		return info, execution
	}
	if execution.ExpiresAt.Before(execution.Fusion.ExpiresAt) {
		execution.Fusion.ExpiresAt = execution.ExpiresAt
	}
	// Use the account's published routes after exclusions, aliases and prefixes.
	aliases := modelRegistry.GetClientModelAliases(auth.ID, upstream)
	if len(aliases) != 0 {
		execution.Fusion.Aliases = map[string][]string{tier: aliases}
	}
	return info, execution
}

// copilotDecisionsOnlyAccounts excludes dedicated endpoints from ordinary requests.
func (r *Runtime) copilotDecisionsOnlyAccounts(route string) []string {
	if r == nil || r.coreManager == nil {
		return nil
	}
	r.copilotMu.RLock()
	defer r.copilotMu.RUnlock()
	var ids []string
	for id, snapshot := range r.copilotAccounts {
		if snapshot.catalog == nil {
			continue
		}
		info, _ := registry.GetGlobalRegistry().PublishedModelsForRoute(id, route)
		if info == nil || info.SourceModelID != copilotauth.ModelPrefix+info.MetadataModelID || !snapshot.catalog.AdvertisesDecisions(info.MetadataModelID) {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

func (r *Runtime) copilotDecisionsGranted(auth *coreauth.Auth, info *ModelInfo, now time.Time) bool {
	r.copilotMu.RLock()
	defer r.copilotMu.RUnlock()
	snapshot := r.copilotAccounts[auth.ID]
	return copilotTokenUsable(auth, now) && snapshot.identity.base != "" && snapshot.identity == copilotIdentity(auth) &&
		info.SourceModelID == copilotauth.ModelPrefix+info.MetadataModelID && snapshot.catalog.Active(now).AdvertisesDecisions(info.MetadataModelID)
}

// PruneCopilotModels removes expired or otherwise ineligible account models from the published registry.
func (r *Runtime) PruneCopilotModels() {
	if r == nil {
		return
	}
	now := time.Now()
	republish := make(map[string]struct{})
	r.copilotMu.Lock()
	for id, snapshot := range r.copilotAccounts {
		if catalog := snapshot.catalog.Active(now); snapshot.catalog != catalog {
			snapshot.catalog = catalog
			r.copilotAccounts[id] = snapshot
			republish[id] = struct{}{}
		}
	}
	r.copilotMu.Unlock()
	if r.coreManager != nil {
		reg := registry.GetGlobalRegistry()
		for _, auth := range r.coreManager.ListByProvider(copilotauth.Provider) {
			if auth == nil {
				continue
			}
			r.copilotMu.RLock()
			snapshot := r.copilotAccounts[auth.ID]
			r.copilotMu.RUnlock()
			if (!copilotTokenUsable(auth, now) || snapshot.identity != copilotIdentity(auth) || snapshot.catalog == nil) &&
				reg.GetModelCandidatesForClient(auth.ID) != nil {
				republish[auth.ID] = struct{}{}
			}
		}
	}
	for id := range republish {
		r.publishCopilotModels(id)
	}
}

func (r *Runtime) wakeCopilotDiscovery() {
	select {
	case r.copilotWake <- struct{}{}:
	default:
	}
}

func (r *Runtime) runCopilotDiscovery(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	var workers sync.WaitGroup
	defer workers.Wait()
	scheduled := make(map[string]bool)
	finished := make(chan string, copilotDiscoveryWorkers)
	var pending []string
	enqueueDue := func() {
		r.PruneCopilotModels()
		auths := r.coreManager.ListByProvider(copilotauth.Provider)
		now := time.Now()
		r.copilotMu.RLock()
		defer r.copilotMu.RUnlock()
		for _, auth := range auths {
			if !copilotTokenUsable(auth, now) || scheduled[auth.ID] {
				continue
			}
			if identity := copilotIdentity(auth); identity.base != "" && r.copilotAccounts[auth.ID].due(identity, now) {
				pending = append(pending, auth.ID)
				scheduled[auth.ID] = true
			}
		}
	}
	enqueueDue()
	active := 0
	for ctx.Err() == nil {
		for len(pending) > 0 && active < copilotDiscoveryWorkers {
			id := pending[0]
			pending = pending[1:]
			active++
			workers.Go(func() {
				r.discoverCopilotModels(ctx, id)
				finished <- id
			})
		}
		select {
		case <-ctx.Done():
			return
		case id := <-finished:
			delete(scheduled, id)
			active--
		case <-r.copilotWake:
			enqueueDue()
		case <-ticker.C:
			enqueueDue()
		}
	}
}

func (r *Runtime) discoverCopilotModels(ctx context.Context, id string) {
	r.copilotMu.Lock()
	auth, _ := r.coreManager.GetByID(id)
	now := time.Now()
	if !copilotTokenUsable(auth, now) {
		r.copilotMu.Unlock()
		return
	}
	identity := copilotIdentity(auth)
	if identity.base == "" || r.copilotProbes[id] != nil || !r.copilotAccounts[id].due(identity, now) {
		r.copilotMu.Unlock()
		return
	}
	if r.copilotProbes == nil {
		r.copilotProbes = make(map[string]*copilotAccountIdentity)
	}
	probe := &identity
	r.copilotProbes[id] = probe
	r.copilotMu.Unlock()
	defer func() {
		r.copilotMu.Lock()
		if r.copilotProbes[id] == probe {
			delete(r.copilotProbes, id)
		}
		r.copilotMu.Unlock()
	}()

	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	full, errLookup := r.copilotDiscoveryAuth(probeCtx, auth)
	if errLookup != nil {
		r.recordCopilotLookupFailure(ctx, id, probe, "lookup_before_fetch", errLookup)
		return
	}
	if full == nil {
		return
	}
	if !copilotTokenUsable(full, time.Now()) || full.RuntimeProjection {
		return
	}
	if errProxy := r.coreManager.CheckPrivateProxy(probeCtx, full); errProxy != nil {
		r.recordCopilotLookupFailure(ctx, id, probe, "proxy", errProxy)
		return
	}
	token := extractAccessToken(full)
	client := &http.Client{Transport: r.coreManager.AuthRoundTripper(full)}
	if full.RequiresPoolProxy() {
		if client.Transport == nil {
			r.recordCopilotLookupFailure(ctx, id, probe, "proxy", errors.New("credential proxy transport unavailable"))
			return
		}
		client.CheckRedirect = proxyutil.SameOriginRedirectPolicy(nil)
	} else if client.Transport == nil {
		cfg := r.Config()
		if cfg != nil {
			sdkCfg := cfg.SDKConfig
			sdkCfg.ProxyURL = cfg.ProxyURL
			client = util.SetProxy(&sdkCfg, client)
		}
	}
	raw, errFetch := copilotauth.FetchModels(probeCtx, client, identity.base, token)
	var catalog *copilotauth.Catalog
	stage := "fetch"
	if errFetch == nil {
		stage = "decode"
		catalog, errFetch = copilotauth.ParseCatalog(raw, time.Now())
	}
	if ctx.Err() != nil {
		return
	}

	var status copilotauth.HTTPError
	if errFetch != nil {
		entry := log.WithFields(log.Fields{"auth_id": id, "stage": stage, "reason": logging.SafeErrorDiagnostic(errFetch)})
		if errors.As(errFetch, &status) {
			entry = entry.WithField("status", status.Code)
		}
		entry.Warn("Copilot model discovery failed")
	}
	revoked := status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden
	var retryMeta bool
	if catalog != nil {
		grant, _ := full.Metadata["refresh_token"].(string)
		meta, errMeta := copilotauth.FetchAutoMetadata(probeCtx, client, identity.base, token, grant)
		switch {
		case errMeta == nil:
			catalog = catalog.WithAuto(meta)
		case errors.As(errMeta, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden || status.Code == http.StatusNotFound):
			// The concrete model directory is still current.
		default:
			retryMeta = true
			entry := log.WithFields(log.Fields{"auth_id": id, "stage": "meta", "reason": logging.SafeErrorDiagnostic(errMeta)})
			if status.Code != 0 {
				entry = entry.WithField("status", status.Code)
			}
			entry.Warn("Copilot Fusion discovery failed")
		}
	}
	if ctx.Err() != nil {
		return
	}

	var verifiedVersion int64
	if catalog != nil || revoked {
		lookupCtx := probeCtx
		if catalog != nil && probeCtx.Err() != nil {
			// A metadata timeout must not discard a successfully fetched directory.
			var cancelLookup context.CancelFunc
			lookupCtx, cancelLookup = context.WithTimeout(ctx, 30*time.Second)
			defer cancelLookup()
		}
		projected, _ := r.coreManager.GetByID(id)
		current, errLookup := r.copilotDiscoveryAuth(lookupCtx, projected)
		if errLookup != nil {
			r.recordCopilotLookupFailure(ctx, id, probe, "lookup_after_fetch", errLookup)
			return
		}
		if !copilotTokenUsable(current, time.Now()) || copilotIdentity(current) != identity || extractAccessToken(current) != token {
			return
		}
		verifiedVersion = current.StateVersion
	}
	now = time.Now()
	r.copilotMu.Lock()
	latest, _ := r.coreManager.GetByID(id)
	if r.copilotProbes[id] != probe || !copilotTokenUsable(latest, now) || copilotIdentity(latest) != identity ||
		(verifiedVersion > 0 && latest.StateVersion > verifiedVersion) ||
		(!latest.RuntimeProjection && extractAccessToken(latest) != token) {
		r.copilotMu.Unlock()
		return
	}
	next := r.copilotAccounts[id]
	if next.identity != identity {
		next = copilotAccountModels{identity: identity}
	}
	next.nextProbeAt = now.Add(copilotModelRetryInterval)
	switch {
	case catalog != nil:
		if retryMeta {
			catalog = catalog.WithPreviousAuto(next.catalog.Active(now))
		} else {
			next.nextProbeAt = now.Add(copilotModelRefreshInterval)
		}
		next.catalog = catalog
	case revoked:
		next.catalog = nil
	}
	r.copilotAccounts[id] = next
	// Publish the routes while their account permissions are still protected by the lock.
	r.registerCopilotModelsLocked(latest)
	r.copilotMu.Unlock()
	r.coreManager.ReconcileRegistryModelStates(ctx, id)
	r.coreManager.RefreshSchedulerEntry(id)
}

func (r *Runtime) copilotDiscoveryAuth(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if !activeCopilotAccount(auth) {
		return nil, nil
	}
	if auth.RuntimeProjection && r.clusterAdapter != nil && r.clusterAdapter.Enabled() {
		full, errFull := r.clusterAdapter.GetFullAuth(ctx, auth.ID)
		if errors.Is(errFull, coreauth.ErrFullAuthNotFound) {
			return nil, nil
		}
		if errFull != nil {
			return nil, errFull
		}
		if !activeCopilotAccount(full) || copilotIdentity(full) != copilotIdentity(auth) {
			return nil, nil
		}
		return full, nil
	}
	return auth, nil
}

// recordCopilotLookupFailure is the probe boundary for transient credential reads.
// Only retry scheduling changes; unverified responses cannot alter cached permissions.
func (r *Runtime) recordCopilotLookupFailure(ctx context.Context, id string, probe *copilotAccountIdentity, stage string, err error) {
	if ctx.Err() != nil {
		return
	}
	entry := log.WithFields(log.Fields{"auth_id": id, "stage": stage, "reason": logging.SafeErrorDiagnostic(err)})
	entry.Warn("Copilot model discovery failed")

	r.copilotMu.Lock()
	defer r.copilotMu.Unlock()
	latest, _ := r.coreManager.GetByID(id)
	if r.copilotProbes[id] != probe || !copilotTokenUsable(latest, time.Now()) || copilotIdentity(latest) != *probe {
		return
	}
	next := r.copilotAccounts[id]
	if next.identity != *probe {
		next = copilotAccountModels{identity: *probe}
	}
	next.nextProbeAt = time.Now().Add(copilotModelRetryInterval)
	r.copilotAccounts[id] = next
}

func (r *Runtime) publishCopilotModels(id string) {
	auth, _ := r.coreManager.GetByID(id)
	if auth == nil || auth.Provider != "copilot" {
		return
	}
	r.registerModelsForAuth(auth)
	r.coreManager.ReconcileRegistryModelStates(context.Background(), id)
	r.coreManager.RefreshSchedulerEntry(id)
}
