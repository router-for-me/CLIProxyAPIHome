package cluster

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	auth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

func TestReviewIndependentFailureSurvivesAccountQuota(t *testing.T) {
	for _, status := range []int{http.StatusPaymentRequired, http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			repo, manager, a := newCredentialFeedbackTestNode(t, "codex")
			ctx := t.Context()
			at := time.Now().UTC()
			// Leave a shared successful model row which is older than the local failure.
			oldQuota := clusterQuotaResult(a.ID, "metered")
			short := time.Minute
			oldQuota.ObservedAt, oldQuota.RetryAfter = at.Add(-2*time.Second), &short
			for _, result := range []auth.Result{
				oldQuota,
				{AuthID: a.ID, Model: "metered", ObservedAt: at.Add(-time.Second), Success: true},
				{AuthID: a.ID, Model: "metered", ObservedAt: at, Error: &auth.Error{HTTPStatus: status, Message: "independent failure"}},
			} {
				if errMark := manager.MarkResult(ctx, result); errMark != nil {
					t.Fatal(errMark)
				}
			}
			local, ok := manager.GetByID(a.ID)
			if !ok || local.ModelStates["metered"] == nil {
				t.Fatal("local model failure is missing")
			}
			deadline := local.ModelStates["metered"].NextRetryAfter
			if !deadline.After(at) {
				t.Fatal("fixture has no active independent cooldown")
			}
			if _, errDispatch := manager.Dispatch(ctx, []string{a.Provider}, "metered", auth.Options{}); errDispatch == nil {
				t.Fatal("independent model must be blocked before account quota")
			}
			quota := clusterQuotaResult(a.ID, "free")
			delay := time.Hour
			quota.ObservedAt, quota.CredentialScope, quota.RetryAfter = at.Add(time.Millisecond), true, &delay
			if errMark := manager.MarkResult(ctx, quota); errMark != nil {
				t.Fatal(errMark)
			}
			if reset, errClear := manager.ClearQuotaCooldown(ctx, a.ID, ""); errClear != nil || !reset.Cleared {
				t.Fatalf("account quota reset = %+v, error = %v", reset, errClear)
			}
			saved, _, errGet := repo.GetAuth(ctx, a.ID)
			if errGet != nil {
				t.Fatal(errGet)
			}
			state := saved.ModelStates["metered"]
			if state == nil || !state.Unavailable || !state.NextRetryAfter.Equal(deadline) ||
				state.LastError == nil || state.LastError.HTTPStatus != status || state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() {
				t.Fatalf("account quota reset lost the independent %d cooldown or retained quota: %+v; original deadline %v", status, state, deadline)
			}
			peer := newCredentialFeedbackTestManager(t, repo)
			for name, node := range map[string]*auth.Manager{"current": manager, "reloaded peer": peer} {
				current, okGet := node.GetByID(a.ID)
				if !okGet || current.ModelStates["metered"] == nil || !current.ModelStates["metered"].NextRetryAfter.Equal(deadline) {
					t.Fatalf("%s lost the original independent cooldown deadline", name)
				}
				if _, errDispatch := node.Dispatch(ctx, []string{a.Provider}, "metered", auth.Options{}); errDispatch == nil {
					t.Errorf("%s lost independent %d cooldown", name, status)
				}
				if _, errDispatch := node.Dispatch(ctx, []string{a.Provider}, "free", auth.Options{}); errDispatch != nil {
					t.Errorf("%s retained quota-only sibling cooldown: %v", name, errDispatch)
				}
			}
		})
	}
}
