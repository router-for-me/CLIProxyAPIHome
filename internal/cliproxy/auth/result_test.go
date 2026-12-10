package auth

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type markResultBlockingStore struct {
	block       atomic.Bool
	saveCalls   atomic.Int32
	startOnce   sync.Once
	saveStarted chan struct{}
	unblock     chan struct{}
}

func newMarkResultBlockingStore() *markResultBlockingStore {
	return &markResultBlockingStore{
		saveStarted: make(chan struct{}),
		unblock:     make(chan struct{}),
	}
}

func (s *markResultBlockingStore) List(context.Context) ([]*Auth, error) {
	return nil, nil
}

func (s *markResultBlockingStore) Save(ctx context.Context, auth *Auth) (string, error) {
	s.saveCalls.Add(1)
	if s.block.Load() {
		s.startOnce.Do(func() {
			close(s.saveStarted)
		})
		select {
		case <-s.unblock:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if auth == nil {
		return "", nil
	}
	return auth.ID, nil
}

func (s *markResultBlockingStore) Delete(context.Context, string) error {
	return nil
}

func TestMarkResultDoesNotHoldManagerLockWhilePersisting(t *testing.T) {
	store := newMarkResultBlockingStore()
	manager := NewManager(store, nil, nil)

	auth := &Auth{
		ID:       "auth-1",
		Provider: "gemini",
		Status:   StatusActive,
		Metadata: map[string]any{
			"email": "user@example.com",
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	store.block.Store(true)
	done := make(chan struct{})
	go func() {
		manager.MarkResult(context.Background(), Result{
			AuthID:  "auth-1",
			Model:   "gemini-3.1-pro-preview",
			Success: false,
			Error: &Error{
				Message:    "quota exhausted",
				HTTPStatus: http.StatusTooManyRequests,
			},
		})
		close(done)
	}()

	select {
	case <-store.saveStarted:
	case <-time.After(time.Second):
		close(store.unblock)
		<-done
		t.Fatal("MarkResult() did not reach store Save")
	}

	readDone := make(chan struct{})
	go func() {
		if got, ok := manager.GetByID("auth-1"); !ok || got == nil {
			t.Errorf("GetByID() = %#v, %v; want auth", got, ok)
		}
		close(readDone)
	}()

	select {
	case <-readDone:
	case <-time.After(100 * time.Millisecond):
		close(store.unblock)
		<-done
		t.Fatal("GetByID() blocked while MarkResult() was persisting")
	}

	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		close(store.unblock)
		<-done
		t.Fatal("MarkResult() blocked while persisting")
	}

	close(store.unblock)
}

func TestAPIKeyModelCooldownMatchesStandaloneCPA(t *testing.T) {
	const model, sibling = "reported", "other"
	for _, tc := range []struct {
		status  int
		message string
	}{
		{http.StatusUnauthorized, "unauthorized"},
		{http.StatusBadRequest, "model_not_supported"},
	} {
		for _, disabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/disable-cooling=%t", tc.message, disabled), func(t *testing.T) {
				ctx := t.Context()
				key := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "test"}, Metadata: map[string]any{"disable_cooling": disabled}}
				standalone := sdk.NewManager(nil, nil, nil)
				if _, err := standalone.Register(ctx, &sdk.Auth{ID: key.ID, Provider: key.Provider, Status: sdk.StatusActive, Attributes: key.Attributes, Metadata: key.Metadata}); err != nil {
					t.Fatal(err)
				}
				standalone.MarkResult(ctx, sdk.Result{AuthID: key.ID, Provider: key.Provider, Model: model, Error: &sdk.Error{HTTPStatus: tc.status, Message: tc.message}})
				ref, ok := standalone.GetByID(key.ID)
				if !ok || ref.ModelStates[model] == nil {
					t.Fatal("standalone CPA did not record the model result")
				}
				manager := NewManager(nil, nil, nil)
				t.Cleanup(manager.Shutdown)
				registerDispatchTestAuth(t, manager, key, model, sibling)
				at := ref.ModelStates[model].UpdatedAt
				if err := manager.MarkResult(ctx, Result{AuthID: key.ID, Provider: key.Provider, Model: model, ObservedAt: at, Error: &Error{HTTPStatus: tc.status, Message: tc.message}}); err != nil {
					t.Fatal(err)
				}
				got, _ := manager.GetByID(key.ID)
				for _, name := range []string{model, sibling} {
					blocked, _, next := sdk.ModelAvailability(ref, name, at)
					if b, _, n := isAuthBlockedForModel(got, name, at); b != blocked || !n.Equal(next) {
						t.Errorf("%s: Home blocked=%t until %v, CPA blocked=%t until %v", name, b, n, blocked, next)
					}
					if _, err := manager.Dispatch(ctx, []string{key.Provider}, name, Options{}); (err != nil) != blocked {
						t.Errorf("Dispatch(%s) error=%v, CPA blocked=%t", name, err, blocked)
					}
				}
			})
		}
	}
}

func TestMarkResultUnauthorizedUsesRecoverableCooldown(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	auth := &Auth{
		ID:       "auth-401",
		Index:    "auth-401",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{"access_token": "expired"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	before := time.Now()
	manager.MarkResult(context.Background(), Result{
		AuthID:  auth.ID,
		Model:   "gpt-5",
		Success: false,
		Error: &Error{
			Message:    "expired access token",
			HTTPStatus: http.StatusUnauthorized,
		},
	})

	updated, ok := manager.GetByID(auth.ID)
	if !ok || updated == nil {
		t.Fatal("updated auth not found")
	}
	if updated.Disabled || updated.Status == StatusDisabled {
		t.Fatalf("execution 401 permanently disabled auth: %#v", updated)
	}
	state := updated.ModelStates["gpt-5"]
	if state == nil || !state.Unavailable || state.Status != StatusError {
		t.Fatalf("401 model state = %#v, want recoverable unavailable error", state)
	}
	if state.NextRetryAfter.Before(before.Add(time.Minute - time.Second)) {
		t.Fatalf("NextRetryAfter = %v, want at least a minute after failure", state.NextRetryAfter)
	}
	if blocked, reason, _ := isAuthBlockedForModel(updated, "gpt-5", time.Now()); !blocked || reason == blockReasonDisabled {
		t.Fatalf("isAuthBlockedForModel() = blocked %v reason %v, want non-disabled cooldown", blocked, reason)
	}
	if blocked, reason, next := isAuthBlockedForModel(updated, "gpt-5-mini", time.Now()); blocked || reason != blockReasonNone || !next.IsZero() {
		t.Fatalf("unrelated model blocked/reason/next = %v/%v/%v", blocked, reason, next)
	}
}

func TestNewUsageResultScopesGoogleResetTimestampToAntigravity(t *testing.T) {
	resetAt := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
	body := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetTimeStamp":"` + resetAt.Format(time.RFC3339Nano) + `"}},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2s"}]}}`

	antigravityResult := NewUsageResult("antigravity-auth", "antigravity", "gemini-3.7-flash-high", http.StatusTooManyRequests, body)
	if antigravityResult.ResetAt == nil || !antigravityResult.ResetAt.Equal(resetAt) {
		t.Fatalf("ResetAt = %v, want %v", antigravityResult.ResetAt, resetAt)
	}
	if antigravityResult.RetryAfter == nil || *antigravityResult.RetryAfter != 2*time.Second {
		t.Fatalf("RetryAfter = %v, want 2s", antigravityResult.RetryAfter)
	}

	otherResult := NewUsageResult("other-auth", "openai", "gpt-5", http.StatusTooManyRequests, body)
	if otherResult.RetryAfter != nil || otherResult.ResetAt != nil {
		t.Fatalf("non-Antigravity result received retry hints: retryAfter=%v resetAt=%v", otherResult.RetryAfter, otherResult.ResetAt)
	}
}

func TestNewUsageResultParsesCodexUsageLimitHints(t *testing.T) {
	resetAt := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Second)
	body := fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_at":%d,"resets_in_seconds":326101}}`, resetAt.Unix())

	result := NewUsageResult("codex-auth", "codex", "gpt-5", http.StatusTooManyRequests, body)
	if result.ResetAt == nil || !result.ResetAt.Equal(resetAt) {
		t.Fatalf("ResetAt = %v, want %v", result.ResetAt, resetAt)
	}
	if result.RetryAfter == nil || *result.RetryAfter != 326101*time.Second {
		t.Fatalf("RetryAfter = %v, want 326101s", result.RetryAfter)
	}
}

func TestNewUsageResultScopesCodexUsageLimitHints(t *testing.T) {
	validBody := `{"error":{"type":"usage_limit_reached","resets_in_seconds":120}}`
	for _, tc := range []struct {
		name       string
		provider   string
		statusCode int
		body       string
	}{
		{name: "wrong provider", provider: "openai", statusCode: http.StatusTooManyRequests, body: validBody},
		{name: "wrong status code", provider: "codex", statusCode: http.StatusBadRequest, body: validBody},
		{name: "transient rate limit", provider: "codex", statusCode: http.StatusTooManyRequests, body: `{"error":{"type":"rate_limit_error","resets_in_seconds":120}}`},
		{name: "model capacity message", provider: "codex", statusCode: http.StatusTooManyRequests, body: `{"error":{"message":"selected model is at capacity","resets_in_seconds":120}}`},
		{name: "numeric string resets_in_seconds", provider: "codex", statusCode: http.StatusTooManyRequests, body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":"120"}}`},
		{name: "fractional seconds", provider: "codex", statusCode: http.StatusTooManyRequests, body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":1.5}}`},
		{name: "overflow seconds", provider: "codex", statusCode: http.StatusTooManyRequests, body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":9223372037}}`},
		{name: "zero seconds", provider: "codex", statusCode: http.StatusTooManyRequests, body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":0}}`},
		{name: "negative seconds", provider: "codex", statusCode: http.StatusTooManyRequests, body: `{"error":{"type":"usage_limit_reached","resets_in_seconds":-30}}`},
		{name: "malformed JSON", provider: "codex", statusCode: http.StatusTooManyRequests, body: `{"error":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := NewUsageResult("auth", tc.provider, "gpt-5", tc.statusCode, tc.body)
			if result.RetryAfter != nil || result.ResetAt != nil {
				t.Fatalf("unexpected hints parsed: retryAfter=%v resetAt=%v", result.RetryAfter, result.ResetAt)
			}
		})
	}
}

func TestQuotaCooldownAfterFailureCodexPrecedenceAndFallback(t *testing.T) {
	now := time.Date(2026, 8, 4, 9, 2, 7, 0, time.UTC)
	futureReset := now.Add(72 * time.Hour)
	result := NewUsageResult("auth", "codex", "gpt-5", http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","resets_at":`+strconv.FormatInt(futureReset.Unix(), 10)+`,"resets_in_seconds":30}}`)

	deadline, level := quotaCooldownAfterFailure(QuotaState{}, now, result)
	if !deadline.Equal(futureReset) {
		t.Fatalf("future resets_at deadline = %v, want %v", deadline, futureReset)
	}
	if level != 0 {
		t.Fatalf("level = %d, want 0", level)
	}

	staleReset := now.Add(-time.Hour)
	result = NewUsageResult("auth", "codex", "gpt-5", http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","resets_at":`+strconv.FormatInt(staleReset.Unix(), 10)+`,"resets_in_seconds":77}}`)
	deadline, level = quotaCooldownAfterFailure(QuotaState{}, now, result)
	if !deadline.Equal(now.Add(77 * time.Second)) {
		t.Fatalf("stale resets_at fallback deadline = %v, want %v", deadline, now.Add(77*time.Second))
	}
	if level != 0 {
		t.Fatalf("level = %d, want 0", level)
	}

	nearFutureReset := now.Add(100 * time.Millisecond)
	result = Result{Provider: "codex", ResetAt: &nearFutureReset}
	deadline, level = quotaCooldownAfterFailure(QuotaState{}, now, result)
	if !deadline.Equal(now.Add(10 * time.Second)) {
		t.Fatalf("near-future provider deadline = %v, want SDK floor %v", deadline, now.Add(10*time.Second))
	}
	if level != 0 {
		t.Fatalf("level = %d, want 0", level)
	}
}

func TestQuotaCooldownHonorsLongProviderWindow(t *testing.T) {
	now := time.Date(2026, 8, 4, 9, 2, 7, 0, time.UTC)
	delay := 61 * 24 * time.Hour
	until := now.Add(delay)
	for _, result := range []Result{
		{Provider: "codex", ResetAt: &until}, {Provider: "codex", RetryAfter: &delay},
		NewReportedResult("auth", "codex", "model", sdkusage.Failure{StatusCode: 429, RetryAfter: &delay}),
		NewUsageResult("auth", "codex", "model", 429, `{"error":{"type":"usage_limit_reached","resets_in_seconds":5270400}}`),
	} {
		if next, level := quotaCooldownAfterFailure(QuotaState{}, now, result); !next.Equal(until) || level != 0 {
			t.Errorf("deadline=%v, level=%d; want %v, 0", next, level, until)
		}
	}
	if next, level := quotaCooldownAfterFailure(QuotaState{Exceeded: true, NextRecoverAt: until, BackoffLevel: 1}, now, Result{}); !next.Equal(until) || level != 1 {
		t.Errorf("open quota shrank on replay: %v, level=%d", next, level)
	}
}

func TestNewUsageResultIgnoresAntigravityQuotaResetDelayAndMessage(t *testing.T) {
	body := `{"error":{"code":429,"message":"Individual quota reached. Resets in 45m.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"45m"}}]}}`

	result := NewUsageResult("antigravity-auth", "antigravity", "gemini-3.7-flash-high", http.StatusTooManyRequests, body)
	if result.RetryAfter != nil || result.ResetAt != nil {
		t.Fatalf("ignored retry fields produced hints: retryAfter=%v resetAt=%v", result.RetryAfter, result.ResetAt)
	}
}

func TestNewUsageResultRequiresMatchingGoogleRetryDetailTypes(t *testing.T) {
	resetAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	body := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","retryDelay":"2s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","metadata":{"quotaResetTimeStamp":"` + resetAt + `"}}]}}`

	result := NewUsageResult("antigravity-auth", "antigravity", "gemini-3.7-flash-high", http.StatusTooManyRequests, body)
	if result.RetryAfter != nil || result.ResetAt != nil {
		t.Fatalf("mismatched detail types produced hints: retryAfter=%v resetAt=%v", result.RetryAfter, result.ResetAt)
	}
}

func TestMarkResultIgnoresMissingCanonicalModel(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	auth := &Auth{ID: "auth-missing-model", Index: "auth-missing-model", Provider: "codex", Status: StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	manager.MarkResult(context.Background(), Result{
		AuthID:  auth.ID,
		Model:   " ",
		Success: false,
		Error:   &Error{Message: "quota", HTTPStatus: http.StatusTooManyRequests},
	})
	manager.MarkResult(context.Background(), Result{AuthID: auth.ID, Success: true})

	updated, ok := manager.GetByID(auth.ID)
	if !ok || updated == nil {
		t.Fatal("updated auth not found")
	}
	if updated.Success != 0 || updated.Failed != 0 || updated.Status != StatusActive || updated.Unavailable || updated.Quota.Exceeded || len(updated.ModelStates) != 0 {
		t.Fatalf("model-less result changed auth: %#v", updated)
	}
}

func TestAuthRefreshBackoffDoesNotBlockModels(t *testing.T) {
	now := time.Now().UTC()
	auth := &Auth{
		ID:               "auth-refresh-backoff",
		Provider:         "codex",
		Status:           StatusActive,
		NextRefreshAfter: now.Add(refreshFailureBackoff),
	}

	refreshRetryAt := auth.NextRefreshAfter
	NewManager(nil, nil, nil).applyResultTransition(auth, Result{AuthID: auth.ID, Model: "gpt-5", Success: true}, "gpt-5", now, false)
	if !auth.NextRefreshAfter.Equal(refreshRetryAt) || !RefreshRetryBackoffOpen(auth, now) {
		t.Fatalf("successful usage shortened refresh backoff: got %v, want %v", auth.NextRefreshAfter, refreshRetryAt)
	}
	blocked, reason, next := isAuthBlockedForModel(auth, "gpt-5", now)
	if blocked || reason != blockReasonNone || !next.IsZero() {
		t.Fatalf("isAuthBlockedForModel() = %v, %v, %v; want dispatchable", blocked, reason, next)
	}
}
