package auth

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"time"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Older Home rows may store the access token in a nested token bundle.
func refreshGrantChanged(before, current *Auth) bool {
	if before == nil || current == nil {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(before.Provider), strings.TrimSpace(current.Provider)) ||
		sdk.CredentialsChanged(before.policyCredential(), current.policyCredential()) ||
		AuthIsNewerThanObserved(current, AccessTokenSHA256(before))
}

// commitRefresh rechecks the grant under the same lock used to persist a
// manual or automatic local refresh. Cluster leases recheck it in the database.
func (m *Manager) commitRefresh(ctx context.Context, base, refreshed *Auth, failure error) (*Auth, bool, error) {
	// A provider may have consumed the grant even if the caller disconnected.
	// Bound the save separately so a completed or partial rotation is not lost.
	if failure == nil || IsRefreshOutcomeUnknown(failure) || (refreshed != nil && refreshed.CodexRefreshPatch != nil) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), refreshProviderCallTimeout)
		defer cancel()
	}
	var superseded bool
	saved, accepted, err := m.MutateByID(ctx, base.ID, func(current *Auth) (bool, error) {
		if authRefreshDisabled(current) || base.StateVersion > 0 && current.StateVersion > base.StateVersion {
			return false, nil
		}
		// A runtime index has no grants to compare. The versioned store
		// checks the full row when saving the resolved credential.
		if current.RuntimeProjection {
			if current.AuthKind() != base.AuthKind() {
				return false, nil
			}
			*current = *refreshed
			return true, nil
		}
		merged, replaced := MergeRefreshOutcome(current, base, refreshed, failure, time.Now().UTC(), m.RefreshPolicy())
		if replaced && merged.CodexRefreshPatch == nil {
			return false, nil
		}
		superseded = replaced
		*current = *merged
		return true, nil
	})
	return saved, accepted && !superseded, err
}

// MergeRefreshOutcome returns the state to persist and whether a
// concurrent grant replacement superseded the caller's refresh result.
func MergeRefreshOutcome(current, base, refreshed *Auth, errRefresh error, now time.Time, policies ...sdk.RefreshPolicy) (*Auth, bool) {
	if current == nil {
		return refreshed, false
	}
	merged := current.Clone()
	// A partial Codex rotation can outlive a grant edit, but never a switch
	// to a static key. Check the kind before either partition is applied.
	if kind := current.AuthKind(); kind == AuthKindAPIKey || (base != nil && kind != base.AuthKind()) {
		return merged, true
	}
	if refreshed == nil || refreshed.CodexRefreshPatch == nil {
		if refreshGrantChanged(base, current) {
			return merged, true
		}
		if refreshed == nil {
			return merged, false
		}
	}
	refreshed = refreshed.Clone()
	patch := refreshed.CodexRefreshPatch
	if patch != nil {
		if !strings.EqualFold(strings.TrimSpace(current.Provider), "codex") || !patch.CanApplyTo(current.Metadata) {
			return merged, true
		}
		merged.Metadata = patch.Apply(current.Metadata)
		merged.CodexRefreshPatch = patch
		if outer, _ := patch.AppliedPartitions(merged.Metadata); outer {
			if merged.Attributes == nil {
				merged.Attributes = make(map[string]string)
			}
			grants.ApplyCodexPlan(merged.Metadata, merged.Attributes)
		}
		if errRefresh != nil {
			view := sdk.Auth{Metadata: merged.Metadata, Attributes: merged.Attributes, CodexRefreshPatch: patch}
			if _, failure := view.CodexRefreshOutcome(); failure == nil {
				// Persist only the successful sibling when the failed grant was replaced.
				return merged, true
			}
		}
		if errRefresh == nil && base != nil && reflect.DeepEqual(current.Metadata[grants.CodexRefreshOutcomeMetadataKey], base.Metadata[grants.CodexRefreshOutcomeMetadataKey]) {
			delete(merged.Metadata, grants.CodexRefreshOutcomeMetadataKey)
		}
	}
	if errRefresh == nil {
		if base == nil {
			base = &Auth{}
		}
		merged.Provider = mergeRefreshString(current.Provider, base.Provider, refreshed.Provider)
		merged.Prefix = mergeRefreshString(current.Prefix, base.Prefix, refreshed.Prefix)
		merged.Label = mergeRefreshString(current.Label, base.Label, refreshed.Label)
		merged.ProxyURL = mergeRefreshString(current.ProxyURL, base.ProxyURL, refreshed.ProxyURL)
		if patch == nil {
			merged.Attributes = mergeRefreshFields(current.Attributes, base.Attributes, refreshed.Attributes)
			merged.Metadata = mergeRefreshFields(current.Metadata, base.Metadata, refreshed.Metadata)
		}
		merged.Runtime = refreshed.Runtime
		ApplyRefreshSuccessState(merged, now)
		if refreshed.NextRefreshAfter.After(now) {
			merged.NextRefreshAfter = refreshed.NextRefreshAfter
		}
		return merged, false
	}
	// A Codex outcome can carry a completed sibling rotation. Merge only
	// changed grant fields while the row still has the leased credential.
	if patch == nil && base != nil && strings.EqualFold(refreshed.Provider, "codex") {
		merged.Attributes = mergeRefreshFields(current.Attributes, base.Attributes, refreshed.Attributes)
		merged.Metadata = mergeRefreshFields(current.Metadata, base.Metadata, refreshed.Metadata)
	}
	if refreshed.Disabled || refreshed.Status == StatusDisabled {
		merged.Disabled = refreshed.Disabled
		merged.Unavailable = refreshed.Unavailable
		merged.RuntimeRefreshBlocked = refreshed.RuntimeRefreshBlocked
		merged.Status = refreshed.Status
		merged.StatusMessage = refreshed.StatusMessage
		merged.LastError = refreshed.LastError
		merged.LastRefreshError = refreshed.LastRefreshError
		merged.Renewal = refreshed.Renewal
		merged.LastRefreshedAt = refreshed.LastRefreshedAt
		merged.NextRefreshAfter = refreshed.NextRefreshAfter
		merged.NextRetryAfter = refreshed.NextRetryAfter
		merged.Quota = refreshed.Quota
		merged.UpdatedAt = refreshed.UpdatedAt
		return merged, false
	}

	// Preserve concurrent model and quota details while applying only the
	// credential-level refresh transition to the latest persisted snapshot.
	merged.LastRefreshedAt = refreshed.LastRefreshedAt
	merged.NextRefreshAfter = refreshed.NextRefreshAfter
	refreshError := refreshed.LastRefreshError
	if refreshError == nil {
		refreshError = refreshed.LastError
	}
	unsupportedRefresh := refreshError != nil && strings.EqualFold(strings.TrimSpace(refreshError.Code), "refresh_unsupported")
	switch {
	case !IsRefreshOutcomeUnknown(errRefresh) && (errors.Is(errRefresh, context.Canceled) || errors.Is(errRefresh, context.DeadlineExceeded)):
		// Keep the lease backoff without turning a canceled acquisition into a
		// credential availability failure.
	case unsupportedRefresh:
		ApplyUnsupportedRefreshBackoff(merged, now)
		merged.NextRefreshAfter = refreshed.NextRefreshAfter
		merged.LastRefreshError = refreshError
	default:
		failureAt := refreshed.UpdatedAt
		if failureAt.IsZero() {
			failureAt = now
		}
		ApplyRefreshFailureState(merged, errRefresh, failureAt, policies...)
		if !refreshed.NextRefreshAfter.IsZero() && (merged.NextRefreshAfter.IsZero() || refreshed.NextRefreshAfter.Before(merged.NextRefreshAfter)) {
			merged.NextRefreshAfter = refreshed.NextRefreshAfter
		}
	}
	if merged.UpdatedAt.Before(refreshed.UpdatedAt) {
		merged.UpdatedAt = refreshed.UpdatedAt
	}
	return merged, false
}

func mergeRefreshString(current, base, refreshed string) string {
	if current == base && refreshed != base {
		return refreshed
	}
	return current
}

// mergeRefreshFields applies only changes made by the provider. A concurrent
// edit to the same key wins, and the source maps stay immutable.
func mergeRefreshFields[T any](current, base, refreshed map[string]T) map[string]T {
	merged := make(map[string]T, len(current))
	maps.Copy(merged, current)
	for key, old := range base {
		if value, ok := current[key]; !ok || !reflect.DeepEqual(value, old) {
			continue
		}
		if next, ok := refreshed[key]; !ok {
			delete(merged, key)
		} else if !reflect.DeepEqual(next, old) {
			merged[key] = next
		}
	}
	for key, next := range refreshed {
		if _, existed := base[key]; !existed {
			if _, edited := current[key]; !edited {
				merged[key] = next
			}
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}
