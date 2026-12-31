package auth

// ModelAccess is a read-only credential/model policy for catalog enumeration.
// Nil sets are unrestricted; non-nil empty sets deny all access.
// It deliberately excludes transient scheduling and concurrency state.
type ModelAccess struct {
	// AllowLocalExecutors preserves credential-free routes when an otherwise
	// unrestricted public key is narrowed to the public credential set.
	AllowLocalExecutors bool
	authIDs             map[string]struct{}
	modelIDs            map[string]struct{}
	modelAuthIDs        map[string]map[string]struct{}
}

// NewModelAccess normalizes catalog restrictions using the dispatch filters.
// Model-specific credential sets are intersected with the base credential set.
func NewModelAccess(authIDs, modelIDs []string, modelAuthIDs map[string][]string) *ModelAccess {
	opts := Options{Metadata: make(map[string]any)}
	if authIDs != nil {
		opts.Metadata[AllowedAuthIDsMetadataKey] = authIDs
	}
	if modelIDs != nil {
		opts.Metadata[AllowedModelIDsMetadataKey] = modelIDs
	}
	access := &ModelAccess{
		authIDs:      allowedAuthIDsFromOptions(opts),
		modelIDs:     allowedModelIDsFromOptions(opts),
		modelAuthIDs: make(map[string]map[string]struct{}, len(modelAuthIDs)),
	}
	for modelID, ids := range modelAuthIDs {
		if ids == nil {
			continue
		}
		modelKey := normalizedAllowedModelID(modelID)
		allowed := allowedAuthIDsFromOptions(Options{
			Metadata: map[string]any{AllowedAuthIDsMetadataKey: ids},
		})
		if previous, exists := access.modelAuthIDs[modelKey]; exists {
			for authID := range allowed {
				previous[authID] = struct{}{}
			}
		} else {
			access.modelAuthIDs[modelKey] = allowed
		}
	}
	return access
}

// ModelScope reports model membership and whether its clients need filtering.
// Local executor access never lifts a credential restriction.
func (a *ModelAccess) ModelScope(modelID string) (allowed, filterClients bool) {
	if a == nil {
		return true, false
	}
	if !modelAllowedByID(modelID, a.modelIDs) {
		return false, false
	}
	return true, a.authIDs != nil || (len(a.modelAuthIDs) > 0 && a.modelAuthIDs[normalizedAllowedModelID(modelID)] != nil)
}

// Allows reports whether a credential may expose this public model ID.
// A nil policy preserves the unscoped catalog used outside database-backed Home.
func (a *ModelAccess) Allows(authID, modelID string) bool {
	if a == nil {
		return true
	}
	return ((authID == "" && a.AllowLocalExecutors) || authAllowedByID(authID, a.authIDs)) &&
		modelAllowedByID(modelID, a.modelIDs) &&
		authAllowedByID(authID, a.modelAuthIDs[normalizedAllowedModelID(modelID)])
}
