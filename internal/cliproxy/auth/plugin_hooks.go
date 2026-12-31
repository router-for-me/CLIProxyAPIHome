package auth

import (
	"context"
	"strings"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// PluginAuthRefresher lets provider plugins refresh Home-owned auth records.
type PluginAuthRefresher interface {
	RefreshAuth(context.Context, *Auth) (*Auth, bool, error)
}

// PluginScheduler lets scheduler plugins select from Home-filtered auth candidates.
type PluginScheduler interface {
	PickAuth(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error)
}

type pluginSchedulerState interface {
	HasScheduler() bool
}

// SetPluginAuthRefresher sets the optional plugin auth refresher.
func (m *Manager) SetPluginAuthRefresher(refresher PluginAuthRefresher) {
	if m == nil {
		return
	}
	m.pluginRefresherMu.Lock()
	m.pluginRefresher = refresher
	m.pluginRefresherMu.Unlock()
}

// SetPluginScheduler sets the optional plugin scheduler.
func (m *Manager) SetPluginScheduler(scheduler PluginScheduler) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.pluginScheduler = scheduler
	m.mu.Unlock()
}

func (m *Manager) refreshViaPlugin(ctx context.Context, target *Auth) (*Auth, bool, error) {
	if m == nil || target == nil || target.OwnerUserID != nil {
		return nil, false, nil
	}
	m.pluginRefresherMu.RLock()
	refresher := m.pluginRefresher
	m.pluginRefresherMu.RUnlock()
	if refresher == nil {
		return nil, false, nil
	}
	return refresher.RefreshAuth(ctx, target.Clone())
}

func (m *Manager) hasPluginScheduler() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	scheduler := m.pluginScheduler
	m.mu.RUnlock()
	if scheduler == nil {
		return false
	}
	if state, ok := scheduler.(pluginSchedulerState); ok {
		return state.HasScheduler()
	}
	return true
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func pickSchedulerAuthByID(candidates []*Auth, authID string) *Auth {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return nil
	}
	for _, candidate := range candidates {
		if candidate != nil && candidate.ID == authID {
			return candidate
		}
	}
	return nil
}

func builtinSchedulerStrategy(delegate string) (schedulerStrategy, bool) {
	switch strings.TrimSpace(delegate) {
	case pluginapi.SchedulerBuiltinRoundRobin:
		return schedulerStrategyRoundRobin, true
	case pluginapi.SchedulerBuiltinFillFirst:
		return schedulerStrategyFillFirst, true
	default:
		return schedulerStrategyCustom, false
	}
}

// filterPluginExcludedAuths keeps the scheduler plugin's exclusions local to one pick.
func filterPluginExcludedAuths(auths []*Auth, excluded map[string]struct{}) []*Auth {
	if len(excluded) == 0 {
		return auths
	}
	eligible := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if _, skip := excluded[auth.ID]; !skip {
			eligible = append(eligible, auth)
		}
	}
	return eligible
}

func (m *Manager) pickViaBuiltinScheduler(ctx context.Context, strategy schedulerStrategy, provider string, providers []string, model string, opts Options, tried map[string]struct{}, candidates []*Auth) (*Auth, bool, error) {
	if m == nil || m.scheduler == nil {
		return nil, false, nil
	}
	var candidateIDs map[string]struct{}
	if candidates != nil {
		// Keep the same eligible pool as Dispatch, including concurrency exclusions.
		// Build the lookup before entering the scheduler's critical section.
		candidateIDs = make(map[string]struct{}, len(candidates))
		for _, candidate := range candidates {
			candidateIDs[candidate.ID] = struct{}{}
		}
	}
	providerKey := strings.ToLower(strings.TrimSpace(provider))
	var selected *Auth
	var errPick error
	if providerKey == "mixed" {
		selected, _, errPick = m.scheduler.pickMixedWithStrategy(ctx, providers, model, opts, tried, strategy, candidateIDs)
	} else {
		selected, errPick = m.scheduler.pickSingleWithStrategy(providerKey, model, opts, tried, strategy, candidateIDs)
	}
	if errPick != nil {
		return nil, true, errPick
	}
	if selected == nil {
		return nil, true, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	return selected, true, nil
}

func (m *Manager) pickViaPluginScheduler(ctx context.Context, scheduler PluginScheduler, provider string, providers []string, model string, opts Options, tried map[string]struct{}, candidates []*Auth, affinity *SessionAffinitySelector) (selectedAuth *Auth, excludedAuthIDs map[string]struct{}, delegated bool, err error) {
	delete(opts.Metadata, pluginapi.SelectionIDMetadataKey)
	if scheduler == nil || len(candidates) == 0 {
		return nil, nil, false, nil
	}
	plan := sdk.NewPluginSchedulerPlan(scheduler)
	views := make([]*sdk.Auth, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate != nil {
			views = append(views, &sdk.Auth{ID: candidate.ID, Provider: candidate.Provider, Status: sdk.Status(candidate.Status), Attributes: candidate.Attributes})
		}
	}
	decision, errPick := plan.Pick(ctx, sdk.PluginSchedulerRequest{
		Provider: provider, Providers: providers, Model: model, Candidates: views,
		Options: executor.Options{Stream: opts.Stream, Headers: opts.Headers, Metadata: opts.Metadata},
	})
	if errPick != nil {
		if rejection, ok := sdk.SchedulerRejectionDetails(errPick); ok {
			return nil, nil, false, &SchedulerRejectError{cause: Error{Code: rejection.RejectCode, Message: rejection.RejectReason}, sdkError: errPick}
		}
		return nil, nil, false, errPick
	}
	defer func() {
		if selectedAuth != nil && err == nil && decision.SelectionID != "" && opts.Metadata != nil {
			opts.Metadata[pluginapi.SelectionIDMetadataKey] = decision.SelectionID
		}
	}()
	if decision.Auth != nil {
		return pickSchedulerAuthByID(candidates, decision.Auth.ID), nil, false, nil
	}
	excluded := decision.Excluded
	strategy, okStrategy := builtinSchedulerStrategy(decision.DelegateBuiltin)
	if !okStrategy {
		return nil, excluded, false, nil
	}
	providerKey := strings.ToLower(strings.TrimSpace(provider))
	if affinity != nil && affinity.rebindMode(model) != "never" && len(excludedConcurrencyCandidatesFromOptions(opts)) > 0 {
		return nil, excluded, false, nil
	}
	eligible := filterPluginExcludedAuths(candidates, excluded)
	if len(eligible) == 0 {
		// Preserve the selected strategy when Dispatch checks for cooling candidates.
		return nil, excluded, true, nil
	}
	if affinity != nil && affinity.rebindMode(model) == "never" {
		selected, errAffinity := affinity.pick(ctx, providerKey, selectionArgForSelector(affinity, model), opts, eligible, func(auths []*Auth) (*Auth, error) {
			picked, _, errBuiltin := m.pickViaBuiltinScheduler(ctx, strategy, providerKey, providers, model, opts, tried, auths)
			return picked, errBuiltin
		})
		return selected, excluded, true, errAffinity
	}
	selected, _, errBuiltin := m.pickViaBuiltinScheduler(ctx, strategy, providerKey, providers, model, opts, tried, eligible)
	return selected, excluded, true, errBuiltin
}
