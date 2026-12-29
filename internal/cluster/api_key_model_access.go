package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"gorm.io/gorm"
)

// ModelAccessForAPIKey loads catalog permissions without performing dispatch or
// checking transient availability. Policy detail queries are batched across models.
func (r *Repository) ModelAccessForAPIKey(ctx context.Context, apiKey string) (*coreauth.ModelAccess, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("api key is required")
	}
	record, errFirst := r.findAPIKeyForAccess(ctx, db, apiKey)
	if errFirst != nil {
		return nil, errFirst
	}
	policy, _, errPolicy := r.modelAccessForRecord(ctx, db, &record, nil)
	return policy, errPolicy
}

// UserModelAccess evaluates the union of key policies without combining the
// credential of one key with the model permissions of another.
type UserModelAccess struct {
	APIKeyCount          int
	Restricted           bool
	CredentialRestricted bool
	policies             []*coreauth.ModelAccess
}

// ModelScope uses the global definition if any one key grants this model
// without client restrictions. Other models and keys cannot narrow that grant.
func (a UserModelAccess) ModelScope(modelID string) (allowed, filterClients bool) {
	for _, policy := range a.policies {
		included, filtered := policy.ModelScope(modelID)
		if !included {
			continue
		}
		if !filtered {
			return true, false
		}
		allowed, filterClients = true, true
	}
	return allowed, filterClients
}

func (a UserModelAccess) Allows(id, model string) bool {
	for _, policy := range a.policies {
		if policy.Allows(id, model) {
			return true
		}
	}
	return false
}

func (r *Repository) UserModelAccess(ctx context.Context, userID uint) (UserModelAccess, error) {
	records, errKeys := r.ListAPIKeyRecordsForUser(ctx, userID)
	if errKeys != nil {
		return UserModelAccess{}, errKeys
	}
	access := UserModelAccess{APIKeyCount: len(records), Restricted: true}
	var publicIDs []string
	var loaded bool
	for i := range records {
		if records[i].AuthID == nil && !loaded {
			var errIDs error
			publicIDs, errIDs = r.PublicCatalogIDs(ctx)
			if errIDs != nil {
				return UserModelAccess{}, errIDs
			}
			loaded = true
		}
		policy, modelRestricted, errPolicy := r.modelAccessForRecord(ctx, r.db, &records[i], publicIDs)
		if errPolicy != nil {
			return UserModelAccess{}, errPolicy
		}
		access.policies = append(access.policies, policy)
		if !policy.AllowLocalExecutors {
			access.CredentialRestricted = true
		} else if !modelRestricted {
			access.Restricted = false
		}
	}
	return access, nil
}

func (r *Repository) modelAccessForRecord(ctx context.Context, db *gorm.DB, record *APIKeyRecord, publicIDs []string) (*coreauth.ModelAccess, bool, error) {
	baseChannelIDs, errBaseChannels := apiKeyChannelsFromJSON(record.Channels)
	if errBaseChannels != nil {
		return nil, false, errBaseChannels
	}
	modelDetails, restricted, errModelDetails := allowedModelGroupDetailsForAPIKeyRecord(ctx, db, record)
	if errModelDetails != nil {
		return nil, false, errModelDetails
	}
	modelIDs := allowedModelIDsFromDetails(modelDetails, restricted)

	// Group details first so the dispatch resolver visits each detail only once.
	detailsByModel := make(map[string][]ModelGroupDetailRecord)
	for _, detail := range modelDetails {
		modelKey := strings.ToLower(canonicalModelGroupModelID(detail.ModelID))
		detailsByModel[modelKey] = append(detailsByModel[modelKey], detail)
	}
	modelChannels := make(map[string][]uint)
	allChannelIDs := append([]uint(nil), baseChannelIDs...)
	for modelKey, details := range detailsByModel {
		channelIDs, channelsRestricted, errChannels := modelChannelGroupIDsFromDetails(details, modelKey, record.AuthID != nil)
		if errChannels != nil {
			return nil, false, errChannels
		}
		if channelsRestricted {
			modelChannels[modelKey] = channelIDs
			allChannelIDs = append(allChannelIDs, channelIDs...)
		}
	}
	channelDetails, errChannelDetails := channelGroupDetailsForGroups(ctx, db, allChannelIDs)
	if errChannelDetails != nil {
		return nil, false, errChannelDetails
	}
	// Index once so each model only scans and allocates for its own channels.
	authIDsByChannel := make(map[uint][]string)
	for _, detail := range channelDetails {
		if authID := strings.TrimSpace(detail.AuthID); authID != "" {
			authIDsByChannel[detail.ChannelGroupID] = append(authIDsByChannel[detail.ChannelGroupID], authID)
		}
	}
	authIDsForChannels := func(channelIDs []uint) []string {
		capacity := 0
		for _, channelID := range channelIDs {
			capacity += len(authIDsByChannel[channelID])
		}
		allowed := make([]string, 0, capacity)
		seen := make(map[string]struct{}, capacity)
		for _, channelID := range channelIDs {
			for _, authID := range authIDsByChannel[channelID] {
				if _, exists := seen[authID]; exists {
					continue
				}
				seen[authID] = struct{}{}
				allowed = append(allowed, authID)
			}
		}
		return allowed
	}
	var authIDs []string
	if len(baseChannelIDs) > 0 {
		authIDs = authIDsForChannels(baseChannelIDs)
	}
	modelAuthIDs := make(map[string][]string, len(modelChannels))
	for modelKey, channelIDs := range modelChannels {
		modelAuthIDs[modelKey] = authIDsForChannels(channelIDs)
	}
	scoped, errScope := r.credentialAccess(ctx, db, record, authIDs, false)
	if record.AuthID == nil && publicIDs != nil {
		scoped = intersectAllowedAuthIDs(scoped, publicIDs)
	}
	if errors.Is(errScope, ErrProxyUnavailable) {
		scoped = []string{}
	} else if errScope != nil {
		return nil, false, errScope
	}
	policy := coreauth.NewModelAccess(scoped, modelIDs, modelAuthIDs)
	policy.AllowLocalExecutors = record.AuthID == nil && authIDs == nil
	return policy, restricted, nil
}
