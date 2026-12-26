package cluster

import (
	"errors"
	"net/http"
	"testing"
	"time"

	auth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
)

func newCredentialFeedbackTestNode(t *testing.T, provider string) (*Repository, *auth.Manager, *auth.Auth) {
	t.Helper()
	r := newQuotaTestRepository(t)
	a := &auth.Auth{ID: "review", Index: "review", Provider: provider, Status: auth.StatusActive}
	if _, err := r.UpsertAuth(t.Context(), a, "register"); err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, provider, []*registry.ModelInfo{{ID: "metered"}, {ID: "free"}})
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	return r, newCredentialFeedbackTestManager(t, r), a
}

func newCredentialFeedbackTestManager(t *testing.T, repo *Repository) *auth.Manager {
	t.Helper()
	adapter := NewRuntimeAdapter(repo, "")
	if errLoad := adapter.LoadIndex(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	m := auth.NewManager(adapter, nil, nil)
	t.Cleanup(m.Shutdown)
	for _, row := range adapter.ListMinimalAuths() {
		if _, errRegister := m.Register(auth.WithSkipPersist(t.Context()), row); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	return m
}

func TestModel403SurvivesAccountQuotaReset(t *testing.T) {
	repo, m, a := newCredentialFeedbackTestNode(t, "codex")
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Minute)
	if err := m.MarkResult(ctx, auth.Result{AuthID: a.ID, Model: "metered", ObservedAt: at, Error: &auth.Error{HTTPStatus: 403, Message: "ordinary forbidden"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dispatch(ctx, []string{a.Provider}, "metered", auth.Options{}); err == nil {
		t.Fatal("must be blocked before account scope")
	}
	quota := clusterQuotaResult(a.ID, "metered")
	delay := time.Hour
	quota.ObservedAt = at.Add(time.Second)
	quota.CredentialScope = true
	quota.RetryAfter = &delay
	if err := m.MarkResult(ctx, quota); err != nil {
		t.Fatal(err)
	}
	if r, err := m.ClearQuotaCooldown(ctx, a.ID, ""); err != nil || !r.Cleared {
		t.Fatalf("reset %v %v", r, err)
	}
	saved, _, err := repo.GetAuth(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("reset state %+v", saved.ModelStates["metered"])
	if _, err := m.Dispatch(ctx, []string{a.Provider}, "metered", auth.Options{}); err == nil {
		t.Fatal("independent 403 lost")
	}
	peer := newCredentialFeedbackTestManager(t, repo)
	if _, errDispatch := peer.Dispatch(ctx, []string{a.Provider}, "metered", auth.Options{}); errDispatch == nil {
		t.Fatal("peer lost independent 403 after account quota reset")
	}
}

func TestSibling403SurvivesAccountQuotaReset(t *testing.T) {
	repo, m, a := newCredentialFeedbackTestNode(t, "codex")
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Minute)
	success := auth.Result{AuthID: a.ID, Model: "free", ObservedAt: at.Add(-time.Second), Success: true}
	q403 := auth.Result{AuthID: a.ID, Model: "free", ObservedAt: at, Error: &auth.Error{HTTPStatus: 403, Message: "ordinary forbidden"}}
	// A short prior shared quota is cleared by the success; its model row remains active.
	old := clusterQuotaResult(a.ID, "free")
	period := time.Minute
	old.ObservedAt, old.RetryAfter = at.Add(-2*time.Second), &period
	for _, r := range []auth.Result{old, success, q403} {
		if err := m.MarkResult(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Dispatch(ctx, []string{a.Provider}, "free", auth.Options{}); err == nil {
		t.Fatal("must be blocked before account scope")
	}
	quota := clusterQuotaResult(a.ID, "metered")
	delay := time.Hour
	quota.ObservedAt, quota.CredentialScope, quota.RetryAfter = at.Add(time.Second), true, &delay
	if err := m.MarkResult(ctx, quota); err != nil {
		t.Fatal(err)
	}
	if r, err := m.ClearQuotaCooldown(ctx, a.ID, ""); err != nil || !r.Cleared {
		t.Fatalf("reset %v %v", r, err)
	}
	saved, _, err := repo.GetAuth(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("sibling reset state %+v", saved.ModelStates["free"])
	if _, err := m.Dispatch(ctx, []string{a.Provider}, "free", auth.Options{}); err == nil {
		t.Fatal("independent sibling 403 lost")
	}
}

func TestAccountTransitionAfterRemoteQuotaReset(t *testing.T) {
	repo, local, a := newCredentialFeedbackTestNode(t, "antigravity")
	ctx := t.Context()
	quota := clusterQuotaResult(a.ID, "metered")
	delay := 2 * time.Hour
	quota.ObservedAt, quota.RetryAfter = time.Now().UTC().Add(-time.Minute), &delay
	if errMark := local.MarkResult(ctx, quota); errMark != nil {
		t.Fatal(errMark)
	}
	peer := newCredentialFeedbackTestManager(t, repo)
	if reset, errClear := peer.ClearQuotaCooldown(ctx, a.ID, ""); errClear != nil || !reset.Cleared {
		t.Fatalf("remote reset = %+v, error = %v", reset, errClear)
	}
	saved, _, errGet := repo.GetAuth(ctx, a.ID)
	if errGet != nil {
		t.Fatal(errGet)
	}
	resetAt := saved.QuotaResetAt
	forbiddenAt := resetAt.Add(time.Second)
	if errMark := local.MarkResult(ctx, auth.Result{AuthID: a.ID, Model: "metered", ObservedAt: forbiddenAt,
		Error: &auth.Error{HTTPStatus: http.StatusForbidden}}); errMark != nil {
		t.Fatal(errMark)
	}
	forbidden, ok := local.GetByID(a.ID)
	if !ok {
		t.Fatal("local credential disappeared")
	}
	var forbiddenDeadline time.Time
	for _, record := range forbidden.CredentialCooldowns {
		if record.Model == "metered" {
			forbiddenDeadline = record.NonQuotaCooldownUntil
		}
	}
	if !forbiddenDeadline.After(forbiddenAt) {
		t.Fatal("fixture has no independent 403 cooldown")
	}
	if errMark := local.MarkResult(ctx, auth.Result{AuthID: a.ID, Model: "free", CredentialScope: true,
		ObservedAt: forbiddenAt.Add(time.Second), Error: &auth.Error{HTTPStatus: http.StatusServiceUnavailable}}); errMark != nil {
		t.Fatal(errMark)
	}
	saved, _, errGet = repo.GetAuth(ctx, a.ID)
	if errGet != nil {
		t.Fatal(errGet)
	}
	current, ok := local.GetByID(a.ID)
	if !ok {
		t.Fatal("local credential disappeared")
	}
	for name, row := range map[string]*auth.Auth{"persisted": saved, "local": current} {
		state := row.ModelStates["metered"]
		if state == nil || state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() ||
			state.LastError == nil || state.LastError.HTTPStatus != http.StatusForbidden ||
			!state.NextRetryAfter.Equal(forbiddenDeadline) || !state.QuotaResetAt.Equal(resetAt) {
			t.Fatalf("%s state lost the independent 403 or restored the old quota: %+v", name, state)
		}
		if states := local.DescribeModelStates(row, "metered", forbiddenAt); len(states) != 1 || !states[0].Blocked {
			t.Fatalf("%s independent cooldown is not dispatch-blocking: %+v", name, states)
		}
	}
}

func TestSuccessMergesDifferentCaseAcrossNodes(t *testing.T) {
	repo, local, a := newCredentialFeedbackTestNode(t, "codex")
	peer := newCredentialFeedbackTestManager(t, repo)
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Minute)
	if errMark := local.MarkResult(ctx, auth.Result{AuthID: a.ID, Model: "metered", ObservedAt: at,
		Error: &auth.Error{HTTPStatus: http.StatusForbidden}}); errMark != nil {
		t.Fatal(errMark)
	}
	quota := clusterQuotaResult(a.ID, "Metered")
	delay := time.Hour
	quota.ObservedAt, quota.RetryAfter = at.Add(time.Second), &delay
	if errMark := peer.MarkResult(ctx, quota); errMark != nil {
		t.Fatal(errMark)
	}
	succeededAt := at.Add(2 * time.Second)
	if errMark := local.MarkResult(ctx, auth.Result{AuthID: a.ID, Model: "metered", ObservedAt: succeededAt,
		StartedAt: succeededAt, Success: true}); errMark != nil {
		t.Fatal(errMark)
	}
	saved, _, errGet := repo.GetAuth(ctx, a.ID)
	if errGet != nil {
		t.Fatal(errGet)
	}
	current, ok := local.GetByID(a.ID)
	if !ok {
		t.Fatal("local credential disappeared")
	}
	for name, row := range map[string]*auth.Auth{"persisted": saved, "local": current} {
		if _, exists := row.ModelStates["metered"]; exists {
			t.Fatalf("%s state retained the stale lowercase variant", name)
		}
		state := row.ModelStates["Metered"]
		if state == nil || state.Unavailable || state.Quota.Exceeded || !state.LastObservedAt.Equal(succeededAt) {
			t.Fatalf("%s state did not adopt the accepted success: %+v", name, state)
		}
	}
	if _, errDispatch := local.Dispatch(ctx, []string{a.Provider}, "metered", auth.Options{}); errDispatch != nil {
		t.Fatalf("successful model remains blocked: %v", errDispatch)
	}
}

func TestCasedQuotaReportsAdvanceObservationFence(t *testing.T) {
	repo, m, a := newCredentialFeedbackTestNode(t, "codex")
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Minute)
	delay := time.Hour
	q := clusterQuotaResult(a.ID, "metered")
	q.ObservedAt, q.RetryAfter = at, &delay
	if err := m.MarkResult(ctx, q); err != nil {
		t.Fatal(err)
	}
	q.Model = "Metered"
	q.ObservedAt = at.Add(2 * time.Second)
	if err := m.MarkResult(ctx, q); err != nil {
		t.Fatal(err)
	}
	saved, _, err := repo.GetAuth(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	observed := saved.ModelStates["metered"].LastObservedAt
	if !observed.Equal(q.ObservedAt) {
		t.Logf("newer observation not recorded: %+v", saved.ModelStates["metered"])
	}
	success := auth.Result{AuthID: a.ID, Model: "metered", Success: true, ObservedAt: at.Add(time.Second), StartedAt: at.Add(time.Second)}
	if err := m.MarkResult(ctx, success); err != nil {
		t.Fatal(err)
	}
	saved, _, err = repo.GetAuth(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.ModelStates["metered"].Quota.Exceeded {
		t.Fatal("interleaved success cleared the newer stored 429")
	}
	if !observed.Equal(q.ObservedAt) {
		t.Fatal("missing case-insensitive fence")
	}
}

func TestAccount503CooldownReturnedToSibling(t *testing.T) {
	_, m, a := newCredentialFeedbackTestNode(t, "antigravity")
	at := time.Now().UTC().Add(-time.Second)
	retry := 10 * time.Second
	if err := m.MarkResult(t.Context(), auth.Result{AuthID: a.ID, Model: "metered", ObservedAt: at, CredentialScope: true, RetryAfter: &retry, Error: &auth.Error{HTTPStatus: http.StatusServiceUnavailable, Message: "antigravity auth missing project_id"}}); err != nil {
		t.Fatal(err)
	}
	_, errMetered := m.Dispatch(t.Context(), []string{a.Provider}, "metered", auth.Options{})
	var modelErr interface{ RetryAfter() *time.Duration }
	if !errors.As(errMetered, &modelErr) || modelErr.RetryAfter() == nil {
		t.Fatalf("fixture report model must support cooldown retry: %v", errMetered)
	}
	_, err := m.Dispatch(t.Context(), []string{a.Provider}, "free", auth.Options{})
	var got interface{ RetryAfter() *time.Duration }
	if !errors.As(err, &got) || got.RetryAfter() == nil {
		t.Fatalf("no retry delay for sibling: %v", err)
	}
}

func TestAccount503SurvivesClearingModelQuota(t *testing.T) {
	repo, m, a := newCredentialFeedbackTestNode(t, "antigravity")
	at := time.Now().UTC().Add(-time.Minute)
	at = at.Add(59 * time.Second)
	if err := m.MarkResult(t.Context(), auth.Result{AuthID: a.ID, Model: "metered", ObservedAt: at, CredentialScope: true, Error: &auth.Error{HTTPStatus: 503, Message: "account retry"}}); err != nil {
		t.Fatal(err)
	}
	delay := 45 * time.Minute
	if err := m.MarkResult(t.Context(), auth.Result{AuthID: a.ID, Model: "metered", ObservedAt: at.Add(time.Millisecond), CredentialScope: true, RetryAfter: &delay, Error: &auth.Error{HTTPStatus: 429, Message: "account quota"}}); err != nil {
		t.Fatal(err)
	}
	if r, err := m.ClearQuotaCooldown(t.Context(), a.ID, ""); err != nil || !r.Cleared {
		t.Fatalf("%v %v", r, err)
	}
	saved, _, err := repo.GetAuth(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s := m.DescribeModelStates(saved, "free", time.Now()); len(s) != 1 || !s[0].Blocked {
		t.Fatalf("sibling account 503 lost after quota clear: %+v", s)
	}
}
