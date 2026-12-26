package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestDispatchBlockingSummaryMatchesSDK(t *testing.T) {
	now := time.Now().UTC()
	const model = "mixed-blocked-model"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	var candidates []*Auth
	for _, id := range []string{"overload-a", "overload-b", "quota"} {
		failure := &Error{Code: "server_is_overloaded", Message: "Our servers are currently overloaded. Please try again later.", HTTPStatus: 503, Retryable: true}
		state := &ModelState{Status: StatusActive, Unavailable: true, NextRetryAfter: now.Add(2 * time.Minute), UpdatedAt: now, LastError: failure}
		a := &Auth{ID: id, Provider: "codex", Status: StatusActive, UpdatedAt: now, LastError: failure, ModelStates: map[string]*ModelState{model: state}}
		if id == "quota" {
			a.LastError = &Error{Code: "usage_limit_reached", Message: "The usage limit has been reached", HTTPStatus: 429, Retryable: true}
			a.Unavailable = true
			a.NextRetryAfter = now.Add(time.Hour)
			a.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: a.NextRetryAfter}
			state.Quota, state.LastError, state.NextRetryAfter = a.Quota, a.LastError, a.NextRetryAfter
		}
		candidates = append(candidates, a)
		registerDispatchTestAuth(t, manager, a.Clone(), model)
	}

	for _, tc := range []struct {
		name    string
		indexes []int
		want    string
	}{
		{"all", []int{0, 1, 2}, "temporary overload (2), quota cooldown (1)"},
		{"filtered", []int{0, 2}, "temporary overload (1), quota cooldown (1)"},
		{"single reason", []int{0, 1}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selected []*Auth
			var shared []*sdk.Auth
			var ids []string
			for _, i := range tc.indexes {
				selected = append(selected, candidates[i])
				shared = append(shared, sdkPublicAuth(candidates[i]))
				ids = append(ids, candidates[i].ID)
			}
			opts := Options{}
			if len(ids) != len(candidates) {
				opts.Metadata = map[string]any{AllowedAuthIDsMetadataKey: ids}
			}
			_, errSDK := (&sdk.RoundRobinSelector{}).Pick(t.Context(), "codex", model, executor.Options{}, shared)
			_, errSelect := (&RoundRobinSelector{}).Pick(t.Context(), "codex", model, opts, selected)
			_, errDispatch := manager.Dispatch(t.Context(), []string{"codex"}, model, opts)
			for path, err := range map[string]error{"sdk": errSDK, "selector": errSelect, "dispatch": errDispatch} {
				if err == nil || sdk.AuthUnavailableBlockingSummary(err) != tc.want || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s error = %v, want summary %q", path, err, tc.want)
				}
			}
			var cooldown *modelCooldownError
			if !errors.As(errDispatch, &cooldown) || cooldown.RetryAfter() == nil {
				t.Errorf("dispatch lost retry hint: %v", errDispatch)
			}
			scanned := manager.scanDispatchAvailability([]string{"codex"}, model, opts, nil, 0)
			indexed := manager.scheduler.summarizeDispatchAvailability([]string{"codex"}, model, opts, nil, 0)
			if scanned.reasons != indexed.reasons || indexed.reasons.BlockingSummary() != tc.want {
				t.Errorf("scan=%+v index=%+v", scanned.reasons, indexed.reasons)
			}
		})
	}
}
