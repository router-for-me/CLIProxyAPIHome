// Package registry provides centralized model management for all AI service providers.
// It implements a dynamic model registry with reference counting to track active clients
// and automatically hide models when no clients are available or when quota is exceeded.
package registry

import (
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	misc "github.com/router-for-me/CLIProxyAPIHome/internal/misc"
	log "github.com/sirupsen/logrus"
)

// NativeCapabilities preserves tri-state capabilities from the model catalog.
type NativeCapabilities = metadata.NativeCapabilities

// ModelInfo represents information about an available model
type ModelInfo struct {
	// ID is the unique identifier for the model
	ID string `json:"id"`
	// SourceModelID identifies the provider model behind this published route.
	SourceModelID string `json:"-" yaml:"-"`
	// MetadataModelID identifies the catalog key used to resolve client metadata.
	MetadataModelID string `json:"-" yaml:"-"`
	// ResponseModelAlias is the forced response name on a published route, before credential prefixing.
	ResponseModelAlias string `json:"-" yaml:"-"`
	// OAuthAliasSource retains a configured target suffix after aliasing and prefixing.
	OAuthAliasSource string `json:"-" yaml:"-"`
	// Object type for the model (typically "model")
	Object string `json:"object"`
	// Created timestamp when the model was created
	Created int64 `json:"created"`
	// OwnedBy indicates the organization that owns the model
	OwnedBy string `json:"owned_by"`
	// Type indicates the model type (e.g., "claude", "gemini", "openai")
	Type string `json:"type"`
	// Providers lists the exact provider identifiers used by usage records and billing rules.
	Providers []string `json:"providers,omitempty"`
	// DisplayName is the human-readable name for the model
	DisplayName string `json:"display_name,omitempty"`
	// Name is used for Gemini-style model names
	Name string `json:"name,omitempty"`
	// Version is the model version
	Version string `json:"version,omitempty"`
	// Description provides detailed information about the model
	Description string `json:"description,omitempty"`
	// InputTokenLimit is the maximum input token limit
	InputTokenLimit int `json:"inputTokenLimit,omitempty"`
	// OutputTokenLimit is the maximum output token limit
	OutputTokenLimit int `json:"outputTokenLimit,omitempty"`
	// SupportedGenerationMethods lists supported generation methods
	SupportedGenerationMethods []string `json:"supportedGenerationMethods,omitempty"`
	// ContextLength is the context window size
	ContextLength int `json:"context_length,omitempty"`
	// MaxCompletionTokens is the maximum completion tokens
	MaxCompletionTokens int `json:"max_completion_tokens,omitempty"`
	// SupportedParameters lists supported parameters
	SupportedParameters []string `json:"supported_parameters,omitempty"`
	// SupportedInputModalities lists supported input modalities (e.g., TEXT, IMAGE, VIDEO, AUDIO)
	SupportedInputModalities []string `json:"supportedInputModalities,omitempty"`
	// SupportedOutputModalities lists supported output modalities (e.g., TEXT, IMAGE)
	SupportedOutputModalities []string `json:"supportedOutputModalities,omitempty"`
	// SupportsDecisions declares that this route accepts the Decisions protocol.
	SupportsDecisions bool `json:"supports_decisions,omitempty"`

	// Thinking holds optional provider-specific reasoning capabilities.
	Thinking *ThinkingSupport `json:"thinking,omitempty"`

	// NativeCapabilities is forwarded to CPA for the selected dispatch route.
	NativeCapabilities *NativeCapabilities `json:"native_capabilities,omitempty"`

	// SupportConfigurationUpdate controls Responses input configuration updates.
	SupportConfigurationUpdate bool `json:"support_configuration_update,omitempty"`

	// UserDefined indicates this model was defined through config file's models[]
	// array (e.g., openai-compatibility.*.models[], *-api-key.models[]).
	// UserDefined models have thinking configuration passed through without validation.
	UserDefined bool `json:"-"`

	// ConfigDisplayName preserves an explicitly configured display-name across DB round trips.
	ConfigDisplayName string `json:"-"`

	// ForceMapping preserves the configured response model rewrite flag across DB round trips.
	ForceMapping bool `json:"-"`
}

// ThinkingSupport describes a model family's supported internal reasoning budget range.
// Values are interpreted in provider-native token units.
type ThinkingSupport = metadata.ThinkingSupport

// ModelRegistration tracks a model's availability
type ModelRegistration struct {
	// Info contains the model metadata
	Info *ModelInfo
	// InfoByProvider maps provider identifiers to specific ModelInfo to support differing capabilities.
	InfoByProvider map[string]*ModelInfo
	// Count is the number of active clients that can provide this model
	Count int
	// LastUpdated tracks when this registration was last modified
	LastUpdated time.Time
	// QuotaExceededClients tracks which clients have exceeded quota for this model
	QuotaExceededClients map[string]*time.Time
	// Providers tracks available clients grouped by provider identifier
	Providers map[string]int
	// SuspendedClients tracks temporarily disabled clients keyed by client ID
	SuspendedClients map[string]string
}

type clientModelCandidateEntry struct {
	provider           string
	models             []*ModelInfo
	channelOAuthPicker bool
}

// ModelRegistry manages the global registry of available models
type ModelRegistry struct {
	// models maps model ID to registration information
	models map[string]*ModelRegistration
	// clientModels maps client ID to the models it provides
	clientModels map[string][]string
	// Only credential routes in the ACP namespace can shadow a local executor.
	localExecutorOwners map[string]map[string]struct{}
	// clientModelInfos maps client ID to a map of model ID -> ModelInfo
	// This preserves the original model info provided by each client
	clientModelInfos map[string]map[string]*ModelInfo
	// clientModelCandidates holds IDs before exclusions, OAuth aliases, and prefixes.
	// These definitions are for management only, never for routing or dispatch.
	clientModelCandidates map[string]clientModelCandidateEntry
	// clientProviders maps client ID to its provider identifier
	clientProviders map[string]string
	// clientEpochs tracks monotonic registration/unregistration epochs per client ID.
	clientEpochs map[string]uint64
	// Catalogs use publication order across clients, independent of their IDs.
	publicationSeq    uint64
	clientPublication map[string]uint64
	// mutex ensures thread-safe access to the registry
	mutex *sync.RWMutex
}

// Global model registry instance
var globalRegistry *ModelRegistry
var registryOnce sync.Once

// GetGlobalRegistry returns the global model registry instance
func GetGlobalRegistry() *ModelRegistry {
	registryOnce.Do(func() {
		globalRegistry = &ModelRegistry{
			models:           make(map[string]*ModelRegistration),
			clientModels:     make(map[string][]string),
			clientModelInfos: make(map[string]map[string]*ModelInfo),
			clientProviders:  make(map[string]string),
			mutex:            &sync.RWMutex{},
		}
	})
	return globalRegistry
}

// LookupModelInfo looks up ModelInfo by checking dynamic registrations first
// (strictly scoped to provider when non-empty, or global when empty) and then
// falling back to channel-specific or shared static definitions.
func LookupModelInfo(modelID string, provider ...string) *ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}

	p := ""
	if len(provider) > 0 {
		p = strings.ToLower(strings.TrimSpace(provider[0]))
	}

	if info := GetGlobalRegistry().GetModelInfo(modelID, p); info != nil {
		return cloneModelInfo(info)
	}
	if p != "" {
		return LookupStaticModelInfoByChannel(modelID, p)
	}
	return lookupStaticModelInfo(modelID, nil)
}

const modelQuotaExceededWindow = 5 * time.Minute

const LocalExecutorPrefix = "acp/"

// RegisterClient registers a client and its supported models
// Parameters:
//   - clientID: Unique identifier for the client
//   - clientProvider: Provider name (e.g., "gemini", "claude", "openai")
//   - models: List of models that this client can provide
func (r *ModelRegistry) RegisterClient(clientID, clientProvider string, models []*ModelInfo) {
	r.registerClient(clientID, clientProvider, models, nil, false)
}

// RegisterClientWithCandidates also records the models that exclusion rules match.
// Candidates remain available even when every routable model is excluded.
func (r *ModelRegistry) RegisterClientWithCandidates(clientID, clientProvider string, models, candidates []*ModelInfo) {
	r.registerClient(clientID, clientProvider, models, candidates, false)
}

// RegisterClientWithChannelCandidates registers a client's routable models and records
// its exclusion candidates, optionally exposing them to channel-level OAuth pickers.
func (r *ModelRegistry) RegisterClientWithChannelCandidates(clientID, clientProvider string, models, candidates []*ModelInfo, channelOAuthPicker bool) {
	r.registerClient(clientID, clientProvider, models, candidates, channelOAuthPicker)
}

// ClientRegistrationEpoch returns the current monotonic registration epoch for clientID.
func (r *ModelRegistry) ClientRegistrationEpoch(clientID string) uint64 {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.clientEpochs[clientID]
}

// RegisterClientWithChannelCandidatesIfEpochCurrent registers a client's routable models and
// candidates only if clientID's registration epoch still equals expectedEpoch and publish accepts.
func (r *ModelRegistry) RegisterClientWithChannelCandidatesIfEpochCurrent(clientID, clientProvider string, expectedEpoch uint64, models, candidates []*ModelInfo, channelOAuthPicker bool, publish func() bool) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.clientEpochs[clientID] != expectedEpoch || (publish != nil && !publish()) {
		return false
	}
	r.registerClientLocked(clientID, clientProvider, models, candidates, channelOAuthPicker)
	return true
}

// UnregisterClientIfEpochCurrent removes a client only if its registration epoch still equals expectedEpoch.
func (r *ModelRegistry) UnregisterClientIfEpochCurrent(clientID string, expectedEpoch uint64) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.clientEpochs[clientID] != expectedEpoch {
		return false
	}
	r.unregisterClientInternal(clientID)
	return true
}

func (r *ModelRegistry) registerClient(clientID, clientProvider string, models, candidates []*ModelInfo, channelOAuthPicker bool) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.registerClientLocked(clientID, clientProvider, models, candidates, channelOAuthPicker)
}

func (r *ModelRegistry) registerClientLocked(clientID, clientProvider string, models, candidates []*ModelInfo, channelOAuthPicker bool) {
	defer func() {
		if candidates == nil {
			delete(r.clientModelCandidates, clientID)
			return
		}
		if r.clientModelCandidates == nil {
			r.clientModelCandidates = make(map[string]clientModelCandidateEntry)
		}
		copied := make([]*ModelInfo, 0, len(candidates))
		seen := make(map[string]struct{}, len(candidates))
		for _, model := range candidates {
			if model == nil {
				continue
			}
			id := strings.TrimSpace(model.ID)
			if id == "" {
				continue
			}
			key := strings.ToLower(id)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			cloned := cloneModelInfo(model)
			cloned.ID = id
			copied = append(copied, cloned)
		}
		r.clientModelCandidates[clientID] = clientModelCandidateEntry{
			provider:           strings.ToLower(strings.TrimSpace(clientProvider)),
			models:             copied,
			channelOAuthPicker: channelOAuthPicker,
		}
	}()

	provider := strings.ToLower(clientProvider)
	uniqueModelIDs := make([]string, 0, len(models))
	rawModelIDs := make([]string, 0, len(models))
	newModels := make(map[string]*ModelInfo, len(models))
	newCounts := make(map[string]int, len(models))
	for _, model := range models {
		if model == nil || model.ID == "" {
			continue
		}
		rawModelIDs = append(rawModelIDs, model.ID)
		newCounts[model.ID]++
		if _, exists := newModels[model.ID]; exists {
			continue
		}
		// All registry views share this immutable snapshot so withdrawal can
		// identify the publishing client by pointer. Readers receive copies.
		newModels[model.ID] = cloneModelInfo(model)
		uniqueModelIDs = append(uniqueModelIDs, model.ID)
	}

	if len(uniqueModelIDs) == 0 {
		// No models supplied; unregister existing client state if present.
		r.unregisterClientInternal(clientID)
		delete(r.clientModels, clientID)
		delete(r.clientModelInfos, clientID)
		delete(r.clientProviders, clientID)
		misc.LogCredentialSeparator()
		return
	}

	if r.clientEpochs == nil {
		r.clientEpochs = make(map[string]uint64)
	}
	r.clientEpochs[clientID]++
	if r.clientPublication == nil {
		r.clientPublication = make(map[string]uint64)
	}
	r.publicationSeq++
	r.clientPublication[clientID] = r.publicationSeq

	now := time.Now()

	oldModels, hadExisting := r.clientModels[clientID]
	r.updateLocalExecutorOwners(clientID, oldModels, rawModelIDs)
	oldProvider := r.clientProviders[clientID]
	providerChanged := oldProvider != provider
	if !hadExisting {
		// Pure addition path.
		for _, modelID := range rawModelIDs {
			model := newModels[modelID]
			r.addModelRegistration(modelID, provider, model, now)
		}
		r.clientModels[clientID] = append([]string(nil), rawModelIDs...)
		r.clientModelInfos[clientID] = newModels
		if provider != "" {
			r.clientProviders[clientID] = provider
		} else {
			delete(r.clientProviders, clientID)
		}
		log.Debugf("Registered client %s from provider %s with %d models", clientID, clientProvider, len(rawModelIDs))
		misc.LogCredentialSeparator()
		return
	}

	oldCounts := make(map[string]int, len(oldModels))
	for _, id := range oldModels {
		oldCounts[id]++
	}

	added := make([]string, 0)
	for _, id := range uniqueModelIDs {
		if oldCounts[id] == 0 {
			added = append(added, id)
		}
	}

	removed := make([]string, 0)
	for id := range oldCounts {
		if newCounts[id] == 0 {
			removed = append(removed, id)
		}
	}

	// Handle provider change for overlapping models before modifications.
	if providerChanged && oldProvider != "" {
		for id, newCount := range newCounts {
			if newCount == 0 {
				continue
			}
			oldCount := oldCounts[id]
			if oldCount == 0 {
				continue
			}
			toRemove := newCount
			if oldCount < toRemove {
				toRemove = oldCount
			}
			if reg, ok := r.models[id]; ok && reg.Providers != nil {
				if count, okProv := reg.Providers[oldProvider]; okProv {
					if count <= toRemove {
						delete(reg.Providers, oldProvider)
						if reg.InfoByProvider != nil {
							delete(reg.InfoByProvider, oldProvider)
						}
					} else {
						reg.Providers[oldProvider] = count - toRemove
						r.restoreModelInfoLocked(id, clientID, oldProvider)
					}
				}
			}
		}
	}

	// Apply removals first to keep counters accurate.
	for _, id := range removed {
		if reg := r.models[id]; reg != nil {
			delete(reg.QuotaExceededClients, clientID)
			delete(reg.SuspendedClients, clientID)
		}
		oldCount := oldCounts[id]
		for i := 0; i < oldCount; i++ {
			r.removeModelRegistration(id, oldProvider, now)
		}
		r.restoreModelInfoLocked(id, clientID, oldProvider)
	}

	for id, oldCount := range oldCounts {
		newCount := newCounts[id]
		if newCount == 0 || oldCount <= newCount {
			continue
		}
		overage := oldCount - newCount
		for i := 0; i < overage; i++ {
			r.removeModelRegistration(id, oldProvider, now)
		}
	}

	// Apply additions.
	for id, newCount := range newCounts {
		oldCount := oldCounts[id]
		if newCount <= oldCount {
			continue
		}
		model := newModels[id]
		diff := newCount - oldCount
		for i := 0; i < diff; i++ {
			r.addModelRegistration(id, provider, model, now)
		}
	}

	// Update metadata for models that remain associated with the client.
	addedSet := make(map[string]struct{}, len(added))
	for _, id := range added {
		addedSet[id] = struct{}{}
	}
	for _, id := range uniqueModelIDs {
		model := newModels[id]
		if reg, ok := r.models[id]; ok {
			reg.Info = model
			if provider != "" {
				if reg.InfoByProvider == nil {
					reg.InfoByProvider = make(map[string]*ModelInfo)
				}
				reg.InfoByProvider[provider] = model
			}
			reg.LastUpdated = now
			// Preserve scheduling state for unchanged bindings. The auth manager
			// reconciles actual cooldown and suspension transitions separately.
			if providerChanged {
				delete(reg.QuotaExceededClients, clientID)
				delete(reg.SuspendedClients, clientID)
			}
			if providerChanged && provider != "" {
				if _, newlyAdded := addedSet[id]; newlyAdded {
					continue
				}
				overlapCount := newCounts[id]
				if oldCount := oldCounts[id]; oldCount < overlapCount {
					overlapCount = oldCount
				}
				if overlapCount <= 0 {
					continue
				}
				if reg.Providers == nil {
					reg.Providers = make(map[string]int)
				}
				reg.Providers[provider] += overlapCount
			}
		}
	}

	// Update client bookkeeping.
	if len(rawModelIDs) > 0 {
		r.clientModels[clientID] = append([]string(nil), rawModelIDs...)
	}
	r.clientModelInfos[clientID] = newModels
	if provider != "" {
		r.clientProviders[clientID] = provider
	} else {
		delete(r.clientProviders, clientID)
	}

	if len(added) == 0 && len(removed) == 0 && !providerChanged {
		// Only metadata (e.g., display name) changed; skip separator when no log output.
		return
	}

	log.Debugf("Reconciled client %s (provider %s) models: +%d, -%d", clientID, provider, len(added), len(removed))
	misc.LogCredentialSeparator()
}

// addModelRegistration adds a model registration.
func (r *ModelRegistry) addModelRegistration(modelID, provider string, model *ModelInfo, now time.Time) {
	// Normalize source data before building the derived payload.
	if model == nil || modelID == "" {
		return
	}
	if existing, exists := r.models[modelID]; exists {
		existing.Count++
		existing.LastUpdated = now
		existing.Info = model
		if existing.SuspendedClients == nil {
			existing.SuspendedClients = make(map[string]string)
		}
		if existing.InfoByProvider == nil {
			existing.InfoByProvider = make(map[string]*ModelInfo)
		}
		if provider != "" {
			if existing.Providers == nil {
				existing.Providers = make(map[string]int)
			}
			existing.Providers[provider]++
			existing.InfoByProvider[provider] = model
		}
		log.Debugf("Incremented count for model %s, now %d clients", modelID, existing.Count)
		return
	}

	registration := &ModelRegistration{
		Info:                 model,
		InfoByProvider:       make(map[string]*ModelInfo),
		Count:                1,
		LastUpdated:          now,
		QuotaExceededClients: make(map[string]*time.Time),
		SuspendedClients:     make(map[string]string),
	}
	if provider != "" {
		registration.Providers = map[string]int{provider: 1}
		registration.InfoByProvider[provider] = model
	}
	r.models[modelID] = registration
	log.Debugf("Registered new model %s from provider %s", modelID, provider)
}

// A withdrawn route can leave different latest publishers for the global
// catalog and the old provider. The client's old bindings may still be indexed.
func (r *ModelRegistry) restoreModelInfoLocked(modelID, clientID, provider string) {
	reg := r.models[modelID]
	if reg == nil {
		return
	}
	withdrawn := r.clientModelInfos[clientID][modelID]
	if reg.Info != withdrawn && reg.InfoByProvider[provider] != withdrawn {
		return
	}
	var latest, latestForProvider uint64
	for other, seq := range r.clientPublication {
		if other == clientID || (seq <= latest && seq <= latestForProvider) {
			continue
		}
		info := r.clientModelInfos[other][modelID]
		if info == nil {
			continue
		}
		if seq > latest {
			latest, reg.Info = seq, info
		}
		if provider != "" && seq > latestForProvider && r.clientProviders[other] == provider {
			latestForProvider, reg.InfoByProvider[provider] = seq, info
		}
	}
}

// removeModelRegistration removes a model registration.
func (r *ModelRegistry) removeModelRegistration(modelID, provider string, now time.Time) {
	// Normalize source data before building the derived payload.
	registration, exists := r.models[modelID]
	if !exists {
		return
	}
	registration.Count--
	registration.LastUpdated = now
	if registration.Count < 0 {
		registration.Count = 0
	}
	if provider != "" && registration.Providers != nil {
		if count, ok := registration.Providers[provider]; ok {
			if count <= 1 {
				delete(registration.Providers, provider)
				if registration.InfoByProvider != nil {
					delete(registration.InfoByProvider, provider)
				}
			} else {
				registration.Providers[provider] = count - 1
			}
		}
	}
	log.Debugf("Decremented count for model %s, now %d clients", modelID, registration.Count)
	if registration.Count <= 0 {
		delete(r.models, modelID)
		log.Debugf("Removed model %s as no clients remain", modelID)
	}
}

// cloneModelInfo clones a model info.
func cloneModelInfo(model *ModelInfo) *ModelInfo {
	// Normalize source data before building the derived payload.
	if model == nil {
		return nil
	}
	copyModel := *model
	if model.NativeCapabilities != nil {
		capabilities := *model.NativeCapabilities
		if capabilities.WebSearch != nil {
			webSearch := *capabilities.WebSearch
			capabilities.WebSearch = &webSearch
		}
		if capabilities.ToolSearch != nil {
			capabilities.ToolSearch = new(*capabilities.ToolSearch)
		}
		copyModel.NativeCapabilities = &capabilities
	}
	if len(model.SupportedGenerationMethods) > 0 {
		copyModel.SupportedGenerationMethods = append([]string(nil), model.SupportedGenerationMethods...)
	}
	if len(model.SupportedParameters) > 0 {
		copyModel.SupportedParameters = append([]string(nil), model.SupportedParameters...)
	}
	if len(model.SupportedInputModalities) > 0 {
		copyModel.SupportedInputModalities = append([]string(nil), model.SupportedInputModalities...)
	}
	if len(model.SupportedOutputModalities) > 0 {
		copyModel.SupportedOutputModalities = append([]string(nil), model.SupportedOutputModalities...)
	}
	if len(model.Providers) > 0 {
		copyModel.Providers = append([]string(nil), model.Providers...)
	}
	if model.Thinking != nil {
		copyThinking := *model.Thinking
		copyThinking.Levels = slices.Clone(model.Thinking.Levels)
		copyThinking.Modes = slices.Clone(model.Thinking.Modes)
		copyModel.Thinking = &copyThinking
	}
	return &copyModel
}

// UnregisterClient removes a client and decrements counts for its models
// Parameters:
//   - clientID: Unique identifier for the client to remove
func (r *ModelRegistry) UnregisterClient(clientID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.unregisterClientInternal(clientID)
}

// unregisterClientInternal handles an unregister client internal.
func (r *ModelRegistry) unregisterClientInternal(clientID string) {
	if r.clientEpochs == nil {
		r.clientEpochs = make(map[string]uint64)
	}
	r.clientEpochs[clientID]++
	delete(r.clientPublication, clientID)
	delete(r.clientModelCandidates, clientID)
	models, exists := r.clientModels[clientID]
	provider, hasProvider := r.clientProviders[clientID]
	if !exists {
		if hasProvider {
			delete(r.clientProviders, clientID)
		}
		return
	}

	r.updateLocalExecutorOwners(clientID, models, nil)
	now := time.Now()
	for _, modelID := range models {
		if registration, isExists := r.models[modelID]; isExists {
			registration.Count--
			registration.LastUpdated = now

			// Remove quota tracking for this client
			delete(registration.QuotaExceededClients, clientID)
			if registration.SuspendedClients != nil {
				delete(registration.SuspendedClients, clientID)
			}

			if hasProvider && registration.Providers != nil {
				if count, ok := registration.Providers[provider]; ok {
					if count <= 1 {
						delete(registration.Providers, provider)
						if registration.InfoByProvider != nil {
							delete(registration.InfoByProvider, provider)
						}
					} else {
						registration.Providers[provider] = count - 1
					}
				}
			}

			log.Debugf("Decremented count for model %s, now %d clients", modelID, registration.Count)

			// Remove model if no clients remain
			if registration.Count <= 0 {
				delete(r.models, modelID)
				log.Debugf("Removed model %s as no clients remain", modelID)
			}
		}
	}

	for modelID := range r.clientModelInfos[clientID] {
		r.restoreModelInfoLocked(modelID, clientID, provider)
	}
	delete(r.clientModels, clientID)
	delete(r.clientModelInfos, clientID)
	if hasProvider {
		delete(r.clientProviders, clientID)
	}
	log.Debugf("Unregistered client %s", clientID)
	// Separator line after completing client unregistration (after the summary line)
	misc.LogCredentialSeparator()
}

// updateLocalExecutorOwners updates the reverse index under the registry write lock.
func (r *ModelRegistry) updateLocalExecutorOwners(clientID string, oldModels, newModels []string) {
	for _, id := range oldModels {
		if len(id) < len(LocalExecutorPrefix) || !strings.EqualFold(id[:len(LocalExecutorPrefix)], LocalExecutorPrefix) {
			continue
		}
		key := strings.ToLower(id)
		owners := r.localExecutorOwners[key]
		delete(owners, clientID)
		if len(owners) == 0 {
			delete(r.localExecutorOwners, key)
		}
	}
	for _, id := range newModels {
		if len(id) < len(LocalExecutorPrefix) || !strings.EqualFold(id[:len(LocalExecutorPrefix)], LocalExecutorPrefix) {
			continue
		}
		key := strings.ToLower(id)
		if r.localExecutorOwners == nil {
			r.localExecutorOwners = make(map[string]map[string]struct{})
		}
		if r.localExecutorOwners[key] == nil {
			r.localExecutorOwners[key] = make(map[string]struct{})
		}
		r.localExecutorOwners[key][clientID] = struct{}{}
	}
}

// LocalExecutorRouteOwners returns credential IDs for one ACP route or for all collisions.
func (r *ModelRegistry) LocalExecutorRouteOwners(requested string) map[string][]string {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	owners := make(map[string][]string)
	if requested != "" {
		key := strings.ToLower(requested)
		if ids := r.localExecutorOwners[key]; len(ids) != 0 {
			owners[key] = slices.Sorted(maps.Keys(ids))
		}
		return owners
	}
	for key, ids := range r.localExecutorOwners {
		owners[key] = slices.Sorted(maps.Keys(ids))
	}
	return owners
}

// GetModelCandidatesForClient returns a copy of the exclusion candidates.
// Nil means no candidate snapshot is available for this client.
func (r *ModelRegistry) GetModelCandidatesForClient(clientID string) []*ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	entry, exists := r.clientModelCandidates[clientID]
	if !exists {
		return nil
	}
	copied := make([]*ModelInfo, 0, len(entry.models))
	for _, model := range entry.models {
		copied = append(copied, cloneModelInfo(model))
	}
	return copied
}

// GetModelCandidatesByProvider returns deduplicated pre-exclusion native model
// candidates recorded across active clients for the given provider, sorted by ID.
func (r *ModelRegistry) GetModelCandidatesByProvider(provider string) []*ModelInfo {
	return r.getModelCandidatesByProvider(provider, false)
}

// GetChannelModelCandidatesByProvider returns deduplicated pre-exclusion native model
// candidates eligible for channel-level OAuth model pickers for the given provider.
func (r *ModelRegistry) GetChannelModelCandidatesByProvider(provider string) []*ModelInfo {
	return r.getModelCandidatesByProvider(provider, true)
}

func (r *ModelRegistry) getModelCandidatesByProvider(provider string, channelOnly bool) []*ModelInfo {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return nil
	}
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if len(r.clientModelCandidates) == 0 {
		return nil
	}
	merged := make(map[string]*ModelInfo)
	for _, clientID := range slices.Sorted(maps.Keys(r.clientModelCandidates)) {
		entry := r.clientModelCandidates[clientID]
		if entry.provider != provider {
			continue
		}
		if channelOnly && !entry.channelOAuthPicker {
			continue
		}
		for _, model := range entry.models {
			if model == nil {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(model.ID))
			if key == "" {
				continue
			}
			if _, exists := merged[key]; !exists {
				merged[key] = cloneModelInfo(model)
			}
		}
	}
	if len(merged) == 0 {
		return nil
	}
	result := make([]*ModelInfo, 0, len(merged))
	for _, model := range merged {
		result = append(result, model)
	}
	sort.Slice(result, func(i, j int) bool {
		li := strings.ToLower(result[i].ID)
		lj := strings.ToLower(result[j].ID)
		if li != lj {
			return li < lj
		}
		return result[i].ID < result[j].ID
	})
	return result
}

// SetModelQuotaExceeded marks a model as quota exceeded for a specific client
// Parameters:
//   - clientID: The client that exceeded quota
//   - modelID: The model that exceeded quota
func (r *ModelRegistry) SetModelQuotaExceeded(clientID, modelID string) {
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return
	}

	r.mutex.Lock()
	defer r.mutex.Unlock()

	if !r.clientSupportsModelLocked(clientID, modelID) {
		return
	}
	if registration, exists := r.models[modelID]; exists {
		_, already := registration.QuotaExceededClients[clientID]
		now := time.Now()
		// Keep refreshing the quota window even when the marker already exists.
		registration.QuotaExceededClients[clientID] = &now
		if !already {
			log.Debugf("Marked model %s as quota exceeded for client %s", modelID, clientID)
		}
	}
}

// ClearModelQuotaExceeded removes quota exceeded status for a model and client
// Parameters:
//   - clientID: The client to clear quota status for
//   - modelID: The model to clear quota status for
func (r *ModelRegistry) ClearModelQuotaExceeded(clientID, modelID string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if registration, exists := r.models[modelID]; exists {
		delete(registration.QuotaExceededClients, clientID)
		// log.Debugf("Cleared quota exceeded status for model %s and client %s", modelID, clientID)
	}
}

// SuspendClientModel marks a client's model as temporarily unavailable until explicitly resumed.
// Parameters:
//   - clientID: The client to suspend
//   - modelID: The model affected by the suspension
//   - reason: Optional description for observability
func (r *ModelRegistry) SuspendClientModel(clientID, modelID, reason string) {
	// Normalize source data before building the derived payload.
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if !r.clientSupportsModelLocked(clientID, modelID) {
		return
	}
	registration, exists := r.models[modelID]
	if !exists || registration == nil {
		return
	}
	if registration.SuspendedClients == nil {
		registration.SuspendedClients = make(map[string]string)
	}
	previousReason, already := registration.SuspendedClients[clientID]
	if already && previousReason == reason {
		return
	}
	registration.SuspendedClients[clientID] = reason
	registration.LastUpdated = time.Now()
	if already {
		log.Debugf("Updated suspension reason for client %s for model %s: %s -> %s", clientID, modelID, previousReason, reason)
	} else if reason != "" {
		log.Debugf("Suspended client %s for model %s: %s", clientID, modelID, reason)
	} else {
		log.Debugf("Suspended client %s for model %s", clientID, modelID)
	}
}

// ResumeClientModel clears a previous suspension so the client counts toward availability again.
// Parameters:
//   - clientID: The client to resume
//   - modelID: The model being resumed
func (r *ModelRegistry) ResumeClientModel(clientID, modelID string) {
	if clientID == "" || modelID == "" {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()

	registration, exists := r.models[modelID]
	if !exists || registration == nil || registration.SuspendedClients == nil {
		return
	}
	if _, ok := registration.SuspendedClients[clientID]; !ok {
		return
	}
	delete(registration.SuspendedClients, clientID)
	registration.LastUpdated = time.Now()
	log.Debugf("Resumed client %s for model %s", clientID, modelID)
}

// ClientSupportsModel reports whether the client registered support for modelID.
func (r *ModelRegistry) ClientSupportsModel(clientID, modelID string) bool {
	// Normalize source data before building the derived payload.
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return false
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.clientSupportsModelLocked(clientID, modelID)
}

func (r *ModelRegistry) clientSupportsModelLocked(clientID, modelID string) bool {
	models, exists := r.clientModels[clientID]
	if !exists || len(models) == 0 {
		return false
	}

	for _, id := range models {
		if strings.EqualFold(strings.TrimSpace(id), modelID) {
			return true
		}
	}

	return false
}

// GetAvailableModelDefinitions returns registered model definitions with at least one available client.
func (r *ModelRegistry) GetAvailableModelDefinitions() []*ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return availableModelDefinitions(r.models)
}

func availableModelDefinitions(registrations map[string]*ModelRegistration) []*ModelInfo {
	now := time.Now()
	models := make([]*ModelInfo, 0, len(registrations))
	for _, registration := range registrations {
		available, _ := modelRegistrationAvailability(registration, now)
		if !available || registration == nil || registration.Info == nil {
			continue
		}
		model := cloneModelInfo(registration.Info)
		model.Providers = modelRegistrationProviders(registration)
		models = append(models, model)
	}
	sortModelInfosByID(models)
	return models
}

// CatalogAccess distinguishes model-only grants from grants that restrict clients.
type CatalogAccess interface {
	ModelScope(modelID string) (allowed, filterClients bool)
	Allows(clientID, modelID string) bool
}

// AvailableModelsFor keeps unrestricted registrations intact. Only models with
// client restrictions need a separate view of metadata and availability.
func (r *ModelRegistry) AvailableModelsFor(access CatalogAccess) []*ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	type scopedRegistration struct {
		ModelRegistration
		publication uint64
	}
	selected := make(map[string]*ModelRegistration)
	scoped := make(map[string]*scopedRegistration)
	for id, reg := range r.models {
		if reg == nil || strings.TrimSpace(id) == "" {
			continue
		}
		allowed, filterClients := access.ModelScope(id)
		if !allowed {
			continue
		}
		if !filterClients {
			selected[id] = reg
			continue
		}
		// Materialize the view only when a matching client is found.
		scoped[id] = nil
	}
	if len(scoped) == 0 {
		return availableModelDefinitions(selected)
	}

	for clientID, infos := range r.clientModelInfos {
		for _, id := range r.clientModels[clientID] {
			info := infos[id]
			view, filtered := scoped[id]
			if !filtered || info == nil || !access.Allows(clientID, id) {
				continue
			}
			if view == nil {
				view = &scopedRegistration{}
				view.Providers = make(map[string]int)
				scoped[id] = view
				selected[id] = &view.ModelRegistration
			}
			reg := r.models[id]
			// Match global binding counts and metadata. Suspension only affects visibility.
			view.Count++
			if quota := reg.QuotaExceededClients[clientID]; quota != nil {
				if view.QuotaExceededClients == nil {
					view.QuotaExceededClients = make(map[string]*time.Time)
				}
				view.QuotaExceededClients[clientID] = quota
			}
			if reason, suspended := reg.SuspendedClients[clientID]; suspended {
				if view.SuspendedClients == nil {
					view.SuspendedClients = make(map[string]string)
				}
				view.SuspendedClients[clientID] = reason
			}
			if seq := r.clientPublication[clientID]; view.Info == nil || seq > view.publication {
				view.Info, view.publication = info, seq
			}
			if provider := r.clientProviders[clientID]; provider != "" {
				view.Providers[provider]++
			}
		}
	}
	return availableModelDefinitions(selected)
}

// modelRegistrationProviders returns stable billing provider identifiers for a model registration.
func modelRegistrationProviders(registration *ModelRegistration) []string {
	if registration == nil || len(registration.Providers) == 0 {
		return nil
	}

	providerSet := make(map[string]struct{}, len(registration.Providers))
	for provider, count := range registration.Providers {
		provider = strings.ToLower(strings.TrimSpace(provider))
		if provider == "" || count <= 0 {
			continue
		}
		providerSet[provider] = struct{}{}
	}
	if len(providerSet) == 0 {
		return nil
	}

	providers := make([]string, 0, len(providerSet))
	for provider := range providerSet {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	return providers
}

// modelRegistrationAvailability applies the registry visibility rules to one model registration.
func modelRegistrationAvailability(registration *ModelRegistration, now time.Time) (bool, time.Time) {
	if registration == nil {
		return false, time.Time{}
	}

	availableClients := registration.Count

	expiredClients := 0
	var expiresAt time.Time
	for _, quotaTime := range registration.QuotaExceededClients {
		if quotaTime == nil {
			continue
		}
		recoveryAt := quotaTime.Add(modelQuotaExceededWindow)
		if now.Before(recoveryAt) {
			expiredClients++
			if expiresAt.IsZero() || recoveryAt.Before(expiresAt) {
				expiresAt = recoveryAt
			}
		}
	}

	cooldownSuspended := 0
	otherSuspended := 0
	if registration.SuspendedClients != nil {
		for _, reason := range registration.SuspendedClients {
			if strings.EqualFold(reason, "quota") {
				cooldownSuspended++
				continue
			}
			otherSuspended++
		}
	}

	effectiveClients := availableClients - expiredClients - otherSuspended
	if effectiveClients < 0 {
		effectiveClients = 0
	}

	return effectiveClients > 0 || (availableClients > 0 && (expiredClients > 0 || cooldownSuspended > 0) && otherSuspended == 0), expiresAt
}

// sortModelInfosByID keeps management responses stable.
func sortModelInfosByID(models []*ModelInfo) {
	sort.Slice(models, func(i, j int) bool {
		return modelInfoSortKey(models[i]) < modelInfoSortKey(models[j])
	})
}

// modelInfoSortKey returns a normalized model sort key.
func modelInfoSortKey(model *ModelInfo) string {
	if model == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(model.ID))
}

// GetModelInfo returns ModelInfo, strictly scoped to provider when non-empty.
func (r *ModelRegistry) GetModelInfo(modelID, provider string) *ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	if reg, ok := r.models[modelID]; ok && reg != nil {
		if provider != "" {
			if reg.InfoByProvider != nil && reg.Providers != nil {
				if count, ok := reg.Providers[provider]; ok && count > 0 {
					if info, ok := reg.InfoByProvider[provider]; ok && info != nil {
						return cloneModelInfo(info)
					}
				}
			}
			return nil
		}
		// Fallback to global info (last registered)
		return cloneModelInfo(reg.Info)
	}
	return nil
}

// GetModelsForClient returns the models registered for a specific client.
// Parameters:
//   - clientID: The client identifier (typically auth file name or auth ID)
//
// Returns:
//   - []*ModelInfo: List of models registered for this client, nil if client not found
func (r *ModelRegistry) GetModelsForClient(clientID string) []*ModelInfo {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	modelIDs, exists := r.clientModels[clientID]
	if !exists || len(modelIDs) == 0 {
		return nil
	}

	// Try to use client-specific model infos first
	clientInfos := r.clientModelInfos[clientID]

	seen := make(map[string]struct{})
	result := make([]*ModelInfo, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		if _, dup := seen[modelID]; dup {
			continue
		}
		seen[modelID] = struct{}{}

		// Prefer client's own model info to preserve original type/owned_by
		if clientInfos != nil {
			if info, ok := clientInfos[modelID]; ok && info != nil {
				result = append(result, cloneModelInfo(info))
				continue
			}
		}
		// Fallback to global registry (for backwards compatibility)
		if reg, ok := r.models[modelID]; ok && reg.Info != nil {
			result = append(result, cloneModelInfo(reg.Info))
		}
	}
	return result
}

// GetClientModelRoutes snapshots the registered provider and public model IDs together.
func (r *ModelRegistry) GetClientModelRoutes(clientID string) (string, []string) {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.clientProviders[clientID], append([]string(nil), r.clientModels[clientID]...)
}

// GetClientModelAliases returns distinct published names for a source in registration order.
func (r *ModelRegistry) GetClientModelAliases(clientID, sourceID string) []string {
	r.mutex.RLock()
	defer r.mutex.RUnlock()

	infos := r.clientModelInfos[clientID]
	seen := make(map[string]struct{})
	var aliases []string
	for _, id := range r.clientModels[clientID] {
		if info := infos[id]; info == nil || info.SourceModelID != sourceID || id == sourceID {
			continue
		}
		if _, exists := seen[id]; !exists {
			aliases = append(aliases, id)
			seen[id] = struct{}{}
		}
	}
	return aliases
}

// GetModelInfoForClient returns one client-specific model definition.
func (r *ModelRegistry) GetModelInfoForClient(clientID, modelID string) *ModelInfo {
	clientID = strings.TrimSpace(clientID)
	modelID = strings.TrimSpace(modelID)
	if clientID == "" || modelID == "" {
		return nil
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return r.clientModelInfoLocked(clientID, modelID)
}

// PublishedModelsForRoute returns both matches from a single catalog snapshot.
// Dispatch metadata can use the fallback when only it matches the upstream.
func (r *ModelRegistry) PublishedModelsForRoute(clientID, route string) (preferred, fallback *ModelInfo) {
	clientID = strings.TrimSpace(clientID)
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	exact, base := sdk.PublishedModelCandidates(r.clientProviders[clientID], route)
	preferred = r.clientModelInfoLocked(clientID, exact)
	if base != "" {
		fallback = r.clientModelInfoLocked(clientID, base)
		if preferred == nil {
			return fallback, nil
		}
	}
	return preferred, fallback
}

func (r *ModelRegistry) clientModelInfoLocked(clientID, modelID string) *ModelInfo {
	clientInfos := r.clientModelInfos[clientID]
	if info := clientInfos[modelID]; info != nil {
		return cloneModelInfo(info)
	}
	for _, id := range r.clientModels[clientID] {
		if info := clientInfos[id]; info != nil && strings.EqualFold(id, modelID) {
			return cloneModelInfo(info)
		}
	}
	return nil
}
