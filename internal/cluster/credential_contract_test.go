package cluster

import (
	"fmt"
	"testing"
	"time"

	auth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func TestSDKAccountQuotaSurvivesPeerReplayAndExplicitReset(t *testing.T) {
	for _, db := range []struct {
		name string
		open func(*testing.T) *Repository
	}{{"SQLite", newQuotaTestRepository}, {"PostgreSQL", newPostgresQuiescenceRepository}} {
		t.Run(db.name, func(t *testing.T) { testSharedAccountQuota(t, db.open(t)) })
	}
}

func testSharedAccountQuota(t *testing.T, repo *Repository) {
	t.Helper()
	ctx := t.Context()
	id := "account-quota"
	seed := &auth.Auth{ID: id, Index: id, Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "unchanged"}}
	if _, err := repo.UpsertAuth(ctx, seed, "register"); err != nil {
		t.Fatal(err)
	}
	a, b := newQuotaTestNode(t, repo, id), newQuotaTestNode(t, repo, id)
	at := time.Now().UTC().Add(-time.Minute)
	delay := 45 * time.Minute
	result := clusterQuotaResult(id, "first")
	result.ObservedAt = at
	result.CredentialScope, result.RetryAfter = true, &delay
	if err := a.MarkResult(ctx, result); err != nil {
		t.Fatal(err)
	}
	_, first, err := repo.GetAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.MarkResult(ctx, result); err != nil {
		t.Fatal(err)
	}
	saved, second, err := repo.GetAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if first.Version != second.Version || saved.Quota.Reason != "credential_quota" || !saved.Quota.NextRecoverAt.Equal(at.Add(delay)) || len(saved.CredentialCooldowns) == 0 {
		t.Fatalf("replay: version %d -> %d, quota %+v", first.Version, second.Version, saved.Quota)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "unreported"}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	if blocked := b.DescribeModelStates(saved, "unreported", time.Now()); len(blocked) != 1 || !blocked[0].Blocked {
		t.Fatalf("peer ignored account quota: %+v", blocked)
	}
	reset, err := b.ClearQuotaCooldown(ctx, id, "")
	if err != nil || !reset.Cleared {
		t.Fatalf("reset %+v: %v", reset, err)
	}
	saved, _, err = repo.GetAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Quota.Exceeded || len(saved.CredentialCooldowns) != 0 || saved.Metadata["access_token"] != "unchanged" {
		t.Fatalf("after reset: quota=%+v, %d active cooldown layers, token preserved=%v", saved.Quota, len(saved.CredentialCooldowns), saved.Metadata["access_token"] == "unchanged")
	}
}

func TestCredentialAndModelFeedbackAcrossPeers(t *testing.T) {
	for _, db := range []struct {
		name string
		open func(*testing.T) *Repository
	}{{"SQLite", newQuotaTestRepository}, {"PostgreSQL", newPostgresQuiescenceRepository}} {
		t.Run(db.name, func(t *testing.T) {
			repo := db.open(t)
			for _, sameModel := range []bool{false, true} {
				for _, accountFirst := range []bool{false, true} {
					for _, accountNewer := range []bool{false, true} {
						t.Run(fmt.Sprintf("same-model=%t/account-first=%t/account-newer=%t", sameModel, accountFirst, accountNewer), func(t *testing.T) {
							testPeerQuotaOrder(t, repo, sameModel, accountFirst, accountNewer)
						})
					}
				}
			}
			for _, modelFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("clear-model-first=%t", modelFirst), func(t *testing.T) { testPeerQuotaRelease(t, repo, modelFirst) })
			}
		})
	}
}

func TestAccountFeedbackOrderingAndModelForceAfterReset(t *testing.T) {
	ctx := t.Context()
	repo := newQuotaTestRepository(t)
	at := time.Now().UTC().Add(-time.Minute)
	for _, name := range []string{"in-flight success", "account reset", "model reset", "OAuth refresh"} {
		t.Run(name, func(t *testing.T) {
			seed := &auth.Auth{ID: t.Name(), Index: t.Name(), Provider: "antigravity", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "original", "refresh_token": "refresh"}}
			if _, err := repo.UpsertAuth(ctx, seed, "register"); err != nil {
				t.Fatal(err)
			}
			a, b := newQuotaTestNode(t, repo, seed.ID), newQuotaTestNode(t, repo, seed.ID)
			const model, sibling = "metered", "other"
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(seed.ID, seed.Provider, []*registry.ModelInfo{{ID: model}, {ID: sibling}})
			t.Cleanup(func() { reg.UnregisterClient(seed.ID) })
			mark := func(node *auth.Manager, r auth.Result) {
				t.Helper()
				r.AuthID, r.Provider, r.AccessTokenSHA256 = seed.ID, seed.Provider, auth.AccessTokenSHA256(seed)
				if r.Model == "" {
					r.Model = model
				}
				if err := node.MarkResult(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			reload := func() *auth.Auth {
				t.Helper()
				v, _, err := repo.GetAuth(ctx, seed.ID)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			quota := clusterQuotaResult(seed.ID, model)
			delay := 45 * time.Minute
			quota.ObservedAt, quota.RetryAfter = at, &delay
			failure := auth.Result{ObservedAt: at.Add(time.Second), Error: &auth.Error{HTTPStatus: 403, Message: "forbidden"}, CredentialScope: true}
			switch name {
			case "in-flight success":
				mark(a, failure)
				mark(a, auth.Result{Success: true, StartedAt: at, ObservedAt: at.Add(2 * time.Second)})
				for _, m := range []string{model, sibling} {
					if s := b.DescribeModelStates(reload(), m, time.Now()); len(s) != 1 || !s[0].Blocked {
						t.Fatalf("%s reopened by in-flight success: %+v", m, s)
					}
				}
				success := auth.Result{Success: true, Model: sibling, StartedAt: at.Add(3 * time.Second), ObservedAt: at.Add(4 * time.Second)}
				mark(a, success)
				recovered := reload()
				if s := b.DescribeModelStates(recovered, sibling, time.Now()); len(s) != 1 || s[0].Blocked {
					t.Fatalf("fresh sibling success did not release account retry: %+v", s)
				}

				failure.ObservedAt = at.Add(2 * time.Second)
				mark(b, failure)
				afterDelayed := reload()
				if s := b.DescribeModelStates(afterDelayed, sibling, time.Now()); len(s) != 1 || s[0].Blocked {
					t.Fatalf("older account failure reopened retry after sibling success: %+v", s)
				}
				if afterDelayed.StateVersion != recovered.StateVersion || !afterDelayed.CredentialObservedAt.Equal(success.ObservedAt) {
					t.Fatalf("late failure changed recovery revision or fence: revision %d -> %d, observed %v", recovered.StateVersion, afterDelayed.StateVersion, afterDelayed.CredentialObservedAt)
				}

				failure.ObservedAt = at.Add(5 * time.Second)
				mark(b, failure)
				if s := b.DescribeModelStates(reload(), sibling, time.Now()); len(s) != 1 || !s[0].Blocked {
					t.Fatalf("newer account failure did not reopen retry: %+v", s)
				}
			case "account reset":
				quota.CredentialScope = true
				mark(a, quota)
				if reset, err := b.ClearQuotaCooldown(ctx, seed.ID, ""); err != nil || !reset.Cleared {
					t.Fatalf("reset=%+v, %v", reset, err)
				}
				mark(a, quota)
				if reload().Quota.Exceeded {
					t.Fatal("replayed quota reopened after reset")
				}
				failure.Error.Code = "tos_violation"
				mark(b, failure)
				if !reload().Disabled {
					t.Fatal("reset swallowed a later suspension")
				}
			case "model reset", "OAuth refresh":
				failure.CredentialScope = false
				failure.ObservedAt = at
				failure.Error.Code = auth.ErrorCodeForceCooldown
				if name == "OAuth refresh" {
					failure.Error.HTTPStatus = 401
				}
				mark(a, failure)
				if name == "model reset" {
					quota.ObservedAt = at.Add(time.Second)
					mark(b, quota)
					if reset, err := a.ClearQuotaCooldown(ctx, seed.ID, model); err != nil || !reset.Cleared {
						t.Fatalf("reset=%+v, %v", reset, err)
					}
				} else {
					_, _, _, err := repo.MutateAuth(ctx, seed.ID, "refresh", func(current *auth.Auth) bool {
						refreshed := current.Clone()
						refreshed.Metadata["access_token"] = "rotated"
						merged, superseded := auth.MergeRefreshOutcome(current, current.Clone(), refreshed, nil, time.Now().UTC())
						*current = *merged
						return !superseded
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				saved := reload()
				state := saved.ModelStates[model]
				if state == nil || state.Quota.Exceeded || !state.NextRetryAfter.Equal(at.Add(30*time.Minute)) {
					t.Fatalf("independent force after %s = %+v", name, state)
				}
				if s := b.DescribeModelStates(saved, model, time.Now()); len(s) != 1 || !s[0].Blocked {
					t.Fatalf("force lost after %s: %+v", name, s)
				}
				if s := b.DescribeModelStates(saved, sibling, time.Now()); len(s) != 1 || s[0].Blocked {
					t.Fatalf("sibling blocked after %s: %+v", name, s)
				}
			}
		})
	}
}

func testPeerQuotaOrder(t *testing.T, repo *Repository, sameModel, accountFirst, accountNewer bool) {
	t.Helper()
	ctx := t.Context()
	id := t.Name()
	if _, err := repo.UpsertAuth(ctx, &auth.Auth{ID: id, Index: id, Provider: "codex", Status: auth.StatusActive}, "register"); err != nil {
		t.Fatal(err)
	}
	a, b := newQuotaTestNode(t, repo, id), newQuotaTestNode(t, repo, id)
	at := time.Now().UTC().Add(-2 * time.Minute)
	hour, tenMinutes := time.Hour, 10*time.Minute
	model := clusterQuotaResult(id, "b")
	model.ObservedAt, model.RetryAfter = at, &hour
	account := clusterQuotaResult(id, "a")
	if sameModel {
		account.Model = model.Model
	}
	account.ObservedAt, account.CredentialScope, account.RetryAfter = at.Add(time.Minute), true, &tenMinutes
	if !accountNewer {
		model.ObservedAt, account.ObservedAt = account.ObservedAt, model.ObservedAt
	}
	mark := func(node *auth.Manager, r auth.Result) {
		t.Helper()
		if err := node.MarkResult(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if accountFirst {
		mark(a, account)
		mark(b, model)
	} else {
		mark(b, model)
		mark(a, account)
	}
	saved, rev, err := repo.GetAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Quota.NextRecoverAt.Equal(account.ObservedAt.Add(tenMinutes)) {
		t.Fatalf("credential window = %+v", saved.Quota)
	}
	if states := b.DescribeModelStates(saved, model.Model, at.Add(12*time.Minute)); len(states) != 1 || !states[0].Blocked {
		t.Fatalf("model window after account recovery = %+v", states)
	}
	mark(a, model)
	mark(b, account)
	_, replay, err := repo.GetAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Version != replay.Version {
		t.Fatalf("replay revision %d -> %d", rev.Version, replay.Version)
	}
	if _, err := a.ClearQuotaCooldown(ctx, id, ""); err != nil {
		t.Fatal(err)
	}
	model.Model = "previously-unreported"
	mark(b, model)
	mark(b, account)
	saved, _, err = repo.GetAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Quota.Exceeded || saved.ModelStates[model.Model] != nil {
		t.Fatal("feedback from before the operator reset reopened a quota")
	}
}

func testPeerQuotaRelease(t *testing.T, repo *Repository, modelFirst bool) {
	t.Helper()
	ctx := t.Context()
	id := t.Name()
	if _, err := repo.UpsertAuth(ctx, &auth.Auth{ID: id, Index: id, Provider: "codex", Status: auth.StatusActive}, "register"); err != nil {
		t.Fatal(err)
	}
	a, b := newQuotaTestNode(t, repo, id), newQuotaTestNode(t, repo, id)
	at := time.Now().UTC().Add(-time.Minute)
	const model = "guarded"
	force := auth.Result{AuthID: id, Provider: "codex", Model: model, Error: &auth.Error{HTTPStatus: 403, Code: auth.ErrorCodeForceCooldown, Message: "forbidden"}, ObservedAt: at}
	if err := a.MarkResult(ctx, force); err != nil {
		t.Fatal(err)
	}
	account := clusterQuotaResult(id, model)
	delay := 45 * time.Minute
	account.ObservedAt, account.CredentialScope, account.RetryAfter = at.Add(time.Second), true, &delay
	if err := b.MarkResult(ctx, account); err != nil {
		t.Fatal(err)
	}
	if modelFirst {
		if reset, err := a.ClearQuotaCooldown(ctx, id, model); err != nil || reset.Cleared {
			t.Fatalf("reset with only an account quota = %+v, err %v", reset, err)
		}
	}
	if _, err := b.ClearQuotaCooldown(ctx, id, ""); err != nil {
		t.Fatal(err)
	}
	saved, _, err := repo.GetAuth(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	state := saved.ModelStates[model]
	if saved.Quota.Exceeded || state == nil || state.Quota.Exceeded || !state.Unavailable || state.LastError == nil || state.LastError.HTTPStatus != 403 || !state.NextRetryAfter.Equal(at.Add(30*time.Minute)) {
		t.Fatalf("clearing quota changed independent cooldown: credential quota %+v, model %+v", saved.Quota, state)
	}
}
