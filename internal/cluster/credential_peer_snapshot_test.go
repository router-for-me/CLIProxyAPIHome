package cluster

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	auth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

func TestReviewPeerAccountWrapPreservesLocalSibling(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			repo, peer, a := newCredentialFeedbackTestNode(t, "codex")
			ctx := t.Context()
			at := time.Now().UTC().Add(-time.Second)
			oldQuota := clusterQuotaResult(a.ID, "free")
			short := time.Minute
			oldQuota.ObservedAt, oldQuota.RetryAfter = at.Add(-5*time.Minute-time.Second), &short
			for _, result := range []auth.Result{
				oldQuota,
				{AuthID: a.ID, Model: "free", ObservedAt: at.Add(-5 * time.Minute), Success: true},
			} {
				if errMark := peer.MarkResult(ctx, result); errMark != nil {
					t.Fatal(errMark)
				}
			}
			// Leave an expired account wrapper on the peer. Its next account failure
			// normalizes the sibling and must not become a new model observation.
			expiredQuota := clusterQuotaResult(a.ID, "metered")
			priorDelay := 2 * time.Minute
			expiredQuota.ObservedAt, expiredQuota.RetryAfter, expiredQuota.CredentialScope = at.Add(-3*time.Minute), &priorDelay, true
			if errMark := peer.MarkResult(ctx, expiredQuota); errMark != nil {
				t.Fatal(errMark)
			}
			local := newCredentialFeedbackTestManager(t, repo)
			if errMark := local.MarkResult(ctx, auth.Result{AuthID: a.ID, Model: "free", ObservedAt: at,
				Error: &auth.Error{HTTPStatus: status}}); errMark != nil {
				t.Fatal(errMark)
			}
			before, ok := local.GetByID(a.ID)
			if !ok || before.ModelStates["free"] == nil {
				t.Fatal("local independent failure is missing")
			}
			deadline := before.ModelStates["free"].NextRetryAfter
			quota := clusterQuotaResult(a.ID, "metered")
			delay := 2 * time.Minute
			quota.ObservedAt, quota.RetryAfter, quota.CredentialScope = at.Add(time.Second), &delay, true
			if errMark := peer.MarkResult(ctx, quota); errMark != nil {
				t.Fatal(errMark)
			}
			afterExpiry := quota.ObservedAt.Add(delay).Add(time.Nanosecond)
			for _, phase := range []string{"account snapshot", "peer reset snapshot"} {
				if phase == "peer reset snapshot" {
					if reset, errClear := peer.ClearQuotaCooldown(ctx, a.ID, ""); errClear != nil || !reset.Cleared {
						t.Fatalf("peer quota reset = %+v, error = %v", reset, errClear)
					}
				}
				incoming, _, errGet := repo.GetAuth(ctx, a.ID)
				if errGet != nil {
					t.Fatal(errGet)
				}
				current, okGet := local.GetByID(a.ID)
				if !okGet {
					t.Fatal("local credential disappeared")
				}
				// Apply the same model-state reconciliation used by Home snapshot reloads.
				for model, state := range current.ModelStates {
					incoming.ModelStates[model] = auth.MergePersistedModelState(incoming.ModelStates[model], state)
				}
				synced, errUpdate := local.Update(auth.WithSkipPersist(ctx), incoming)
				if errUpdate != nil {
					t.Fatal(errUpdate)
				}
				state := synced.ModelStates["free"]
				if state == nil || state.LastError == nil || state.LastError.HTTPStatus != status ||
					!state.UpdatedAt.Equal(at) || !state.NextRetryAfter.Equal(deadline) {
					t.Errorf("%s replaced the local independent failure: %+v; original deadline %v", phase, state, deadline)
				}
				if phase == "account snapshot" {
					beforeExpiry := quota.ObservedAt.Add(time.Minute)
					views := local.DescribeModelStates(synced, "metered", beforeExpiry)
					if len(views) != 1 || !views[0].Blocked || !views[0].NextRetryAfter.Equal(quota.ObservedAt.Add(delay)) {
						t.Errorf("account snapshot lost the credential-wide quota: %+v", views)
					}
					views = local.DescribeModelStates(synced, "free", beforeExpiry)
					wantNext := quota.ObservedAt.Add(delay)
					if deadline.After(wantNext) {
						wantNext = deadline
					}
					if len(views) != 1 || !views[0].Blocked || !views[0].NextRetryAfter.Equal(wantNext) {
						t.Errorf("account snapshot did not compose account and model deadlines: %+v; want %v", views, wantNext)
					}
				}
				views := local.DescribeModelStates(synced, "free", afterExpiry)
				wantBlocked := deadline.After(afterExpiry)
				if len(views) != 1 || views[0].Blocked != wantBlocked || (wantBlocked && !views[0].NextRetryAfter.Equal(deadline)) {
					t.Errorf("%s changed free's independent availability after account expiry: %+v; want blocked=%t, deadline=%v", phase, views, wantBlocked, deadline)
				}
				views = local.DescribeModelStates(synced, "metered", afterExpiry)
				if len(views) != 1 || views[0].Blocked {
					t.Errorf("%s kept the quota-only reporter blocked: %+v", phase, views)
				}
				if phase == "peer reset snapshot" {
					if state != nil && (state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero()) {
						t.Errorf("peer reset snapshot retained quota on the independent model: %+v", state.Quota)
					}
					if _, errDispatch := local.Dispatch(ctx, []string{a.Provider}, "free", auth.Options{}); errDispatch == nil {
						t.Error("peer reset released the local independent cooldown")
					}
				}
			}
		})
	}
}
