package auth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPIHome/internal/config"
)

func newHomeTestAntigravityAuthForTOSSkip(id string, now time.Time) *Auth {
	return &Auth{
		ID:       id,
		Index:    id,
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"email":         id + "@example.com",
			"access_token":  "initial-access-token",
			"refresh_token": "refresh-token-" + id,
			"expired":       now.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
}

func TestHomeAntigravitySkipRefreshOnTOSViolationDefaultPreservesBehavior(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{})

	tosAuth := newHomeTestAntigravityAuthForTOSSkip("home-ag-tos-default", now)
	tosAuth.Status = StatusError
	tosAuth.StatusMessage = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`
	tosAuth.LastError = &Error{
		HTTPStatus: http.StatusForbidden,
		Message:    tosAuth.StatusMessage,
	}

	if _, ok := manager.nextRefreshCheckAt(now, tosAuth, 15*time.Minute); !ok {
		t.Fatal("default config must preserve background refresh scheduling for Antigravity TOS auth")
	}
	if !manager.shouldRefresh(tosAuth, now) {
		t.Fatal("default config shouldRefresh() = false, want true")
	}
}

func TestHomeAntigravitySkipRefreshOnTOSViolationOptInSkipsOnlyTOSCredentials(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	manager := NewManager(nil, nil, nil)
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SkipRefreshOnTOSViolation = true
	manager.SetConfig(cfg)

	rpcTOS := newHomeTestAntigravityAuthForTOSSkip("home-ag-rpc-tos", now)
	rpcTOS.Status = StatusError
	rpcTOS.LastError = &Error{
		HTTPStatus: http.StatusForbidden,
		Message:    `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
	}

	codeTOS := newHomeTestAntigravityAuthForTOSSkip("home-ag-code-tos", now)
	codeTOS.Status = StatusError
	codeTOS.StatusMessage = "tos_violation"

	healthy := newHomeTestAntigravityAuthForTOSSkip("home-ag-healthy", now)

	reenabled := newHomeTestAntigravityAuthForTOSSkip("home-ag-reenabled", now)
	reenabled.Status = StatusActive
	reenabled.Disabled = false
	reenabled.Metadata["tos_appeal_url"] = "https://forms.gle/old-appeal"

	nonTOSError := newHomeTestAntigravityAuthForTOSSkip("home-ag-429", now)
	nonTOSError.Status = StatusError
	nonTOSError.LastError = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "RESOURCE_EXHAUSTED"}

	otherProvider := newHomeTestAntigravityAuthForTOSSkip("home-codex-tos", now)
	otherProvider.Provider = "codex"
	otherProvider.Status = StatusError
	otherProvider.StatusMessage = "tos_violation"

	for _, skipped := range []*Auth{rpcTOS, codeTOS} {
		if _, ok := manager.nextRefreshCheckAt(now, skipped, 15*time.Minute); ok {
			t.Fatalf("nextRefreshCheckAt(%s) ok = true, want false", skipped.ID)
		}
		if manager.shouldRefresh(skipped, now) {
			t.Fatalf("shouldRefresh(%s) = true, want false", skipped.ID)
		}
	}

	for _, refreshed := range []*Auth{healthy, reenabled, nonTOSError, otherProvider} {
		if _, ok := manager.nextRefreshCheckAt(now, refreshed, 15*time.Minute); !ok {
			t.Fatalf("nextRefreshCheckAt(%s) ok = false, want true", refreshed.ID)
		}
		if !manager.shouldRefresh(refreshed, now) {
			t.Fatalf("shouldRefresh(%s) = false, want true", refreshed.ID)
		}
	}
}

func TestHomeAntigravitySkipRefreshOnTOSViolationHotReloadAndMarkResultUnschedule(t *testing.T) {
	now := time.Now().UTC()
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{})

	auth := newHomeTestAntigravityAuthForTOSSkip("home-ag-loop-tos", now)
	auth.Metadata["expired"] = now.Add(2 * time.Hour).UTC().Format(time.RFC3339)
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)
	manager.mu.Lock()
	manager.refreshLoop = loop
	manager.mu.Unlock()
	loop.rebuild(now)

	// Record 403 TOS_VIOLATION under default false -> still scheduled.
	result := NewUsageResult(auth.ID, auth.Provider, "gemini-2.5-pro", http.StatusForbidden,
		`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`)
	if errMark := manager.MarkResult(context.Background(), result); errMark != nil {
		t.Fatalf("MarkResult() error = %v", errMark)
	}
	loop.applyDirty(now)
	loop.mu.Lock()
	_, scheduledWhenFalse := loop.index[auth.ID]
	loop.mu.Unlock()
	if !scheduledWhenFalse {
		t.Fatal("TOS auth should remain scheduled when skip-refresh-on-tos-violation=false")
	}

	// Hot-reload flag to true -> immediately unscheduled.
	cfgOn := &internalconfig.Config{}
	cfgOn.Antigravity.SkipRefreshOnTOSViolation = true
	manager.SetConfig(cfgOn)
	loop.applyDirty(now)
	loop.mu.Lock()
	_, scheduledWhenTrue := loop.index[auth.ID]
	loop.mu.Unlock()
	if scheduledWhenTrue {
		t.Fatal("TOS auth must be unscheduled when skip-refresh-on-tos-violation=true")
	}

	// Hot-reload flag back to false -> re-scheduled.
	manager.SetConfig(&internalconfig.Config{})
	loop.applyDirty(now)
	loop.mu.Lock()
	_, scheduledAgain := loop.index[auth.ID]
	loop.mu.Unlock()
	if !scheduledAgain {
		t.Fatal("TOS auth must be re-scheduled when skip-refresh-on-tos-violation flips back to false")
	}
}

type tosRecoveryStateMutatorStore struct {
	mu    sync.Mutex
	auths map[string]*Auth
}

func (s *tosRecoveryStateMutatorStore) List(context.Context) ([]*Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Auth, 0, len(s.auths))
	for _, a := range s.auths {
		out = append(out, a.Clone())
	}
	return out, nil
}

func (s *tosRecoveryStateMutatorStore) Save(_ context.Context, a *Auth) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auths[a.ID] = a.Clone()
	return a.ID, nil
}

func (s *tosRecoveryStateMutatorStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.auths, id)
	return nil
}

func (s *tosRecoveryStateMutatorStore) MutateAuthState(_ context.Context, id string, mutate func(*Auth) StateMutation) (*Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	persisted, ok := s.auths[id]
	if !ok || persisted == nil {
		return nil, nil
	}
	working := persisted.Clone()
	if outcome := mutate(working); outcome != StateMutationUnchanged {
		working.StateVersion++
		s.auths[id] = working.Clone()
		return working.Clone(), nil
	}
	return persisted.Clone(), nil
}

func TestHomeAntigravitySkipRefreshOnTOSViolationMarkResultRecoveryReenqueuesLoop(t *testing.T) {
	const tosBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`

	for _, withMutator := range []bool{false, true} {
		name := "in-memory"
		if withMutator {
			name = "state-mutator"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			var store Store
			if withMutator {
				store = &tosRecoveryStateMutatorStore{auths: make(map[string]*Auth)}
			}
			manager := NewManager(store, nil, nil)
			cfgOn := &internalconfig.Config{}
			cfgOn.Antigravity.SkipRefreshOnTOSViolation = true
			manager.SetConfig(cfgOn)

			auth := newHomeTestAntigravityAuthForTOSSkip("home-ag-tos-recover-"+name, now)
			auth.Metadata["expired"] = now.Add(2 * time.Hour).UTC().Format(time.RFC3339)
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)
			manager.mu.Lock()
			manager.refreshLoop = loop
			manager.mu.Unlock()
			loop.rebuild(now)

			// 1. Transition active -> TOS error: must unschedule while flag is true.
			failResult := NewUsageResult(auth.ID, auth.Provider, "gemini-2.5-pro", http.StatusForbidden, tosBody)
			if errMark := manager.MarkResult(context.Background(), failResult); errMark != nil {
				t.Fatalf("MarkResult(TOS) error = %v", errMark)
			}
			loop.applyDirty(now)
			loop.mu.Lock()
			_, scheduledDuringTOS := loop.index[auth.ID]
			loop.mu.Unlock()
			if scheduledDuringTOS {
				t.Fatal("TOS auth must be unscheduled after 403 TOS_VIOLATION while flag=true")
			}

			// 2. Transition TOS -> StatusActive via successful result while flag stays true:
			// must immediately re-enqueue in authAutoRefreshLoop.
			successResult := Result{
				AuthID:   auth.ID,
				Provider: auth.Provider,
				Model:    "gemini-2.5-pro",
				Success:  true,
			}
			if errMark := manager.MarkResult(context.Background(), successResult); errMark != nil {
				t.Fatalf("MarkResult(Success) error = %v", errMark)
			}
			loop.applyDirty(now)
			loop.mu.Lock()
			_, scheduledAfterRecovery := loop.index[auth.ID]
			loop.mu.Unlock()
			if !scheduledAfterRecovery {
				t.Fatal("recovered active auth must be re-enqueued in authAutoRefreshLoop while skip-refresh-on-tos-violation=true")
			}
		})
	}
}

func TestHomeAntigravityTOSClassificationRejectsHTTP500SubstringAndAcceptsStructuredRPC(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	structured403 := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`
	structuredGRPC7 := `[{"error":{"code":7,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}]`

	cases := []struct {
		name string
		auth *Auth
		want bool
	}{
		{
			name: "http 500 unstructured text mentioning TOS_VIOLATION is not TOS",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-500-text", now)
				a.Status = StatusError
				a.StatusMessage = "upstream HTTP 500 internal error mentioning TOS_VIOLATION"
				a.LastError = &Error{HTTPStatus: http.StatusInternalServerError, Message: "upstream HTTP 500 internal error mentioning TOS_VIOLATION"}
				return a
			}(),
			want: false,
		},
		{
			name: "http 500 with structured 403 body is not TOS",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-500-rpc", now)
				a.Status = StatusError
				a.LastError = &Error{HTTPStatus: http.StatusInternalServerError, Message: structured403}
				return a
			}(),
			want: false,
		},
		{
			name: "plain text 403 mentioning TOS_VIOLATION without ErrorInfo is not TOS",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-403-plain", now)
				a.Status = StatusError
				a.StatusMessage = "forbidden: TOS_VIOLATION suspected"
				a.LastError = &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden: TOS_VIOLATION suspected"}
				return a
			}(),
			want: false,
		},
		{
			name: "json 403 without ErrorInfo TOS_VIOLATION is not TOS",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-403-no-errorinfo", now)
				a.Status = StatusError
				a.LastError = &Error{HTTPStatus: http.StatusForbidden, Message: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"TOS_VIOLATION"}}`}
				return a
			}(),
			want: false,
		},
		{
			name: "missing code with status PERMISSION_DENIED is rejected",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-missing-code", now)
				a.Status = StatusError
				a.LastError = &Error{
					HTTPStatus: http.StatusForbidden,
					Message:    `{"error":{"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				}
				return a
			}(),
			want: false,
		},
		{
			name: "missing status with code 403 is rejected",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-missing-status-403", now)
				a.Status = StatusError
				a.LastError = &Error{
					HTTPStatus: http.StatusForbidden,
					Message:    `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				}
				return a
			}(),
			want: false,
		},
		{
			name: "missing status with gRPC code 7 is rejected",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-missing-status-7", now)
				a.Status = StatusError
				a.LastError = &Error{
					HTTPStatus: http.StatusForbidden,
					Message:    `{"error":{"code":7,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				}
				return a
			}(),
			want: false,
		},
		{
			name: "structured Google RPC 403 PERMISSION_DENIED + ErrorInfo TOS_VIOLATION",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-403-rpc", now)
				a.Status = StatusError
				a.LastError = &Error{HTTPStatus: http.StatusForbidden, Message: structured403}
				return a
			}(),
			want: true,
		},
		{
			name: "structured Google RPC gRPC code 7 PERMISSION_DENIED array + ErrorInfo TOS_VIOLATION",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-grpc7-rpc", now)
				a.Status = StatusError
				a.StatusMessage = structuredGRPC7
				return a
			}(),
			want: true,
		},
		{
			name: "explicit persisted disabled_reason=TOS_VIOLATION metadata",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-meta-reason", now)
				a.Disabled = true
				a.Status = StatusDisabled
				a.Metadata["disabled_reason"] = "TOS_VIOLATION"
				return a
			}(),
			want: true,
		},
		{
			name: "explicit persisted tos_violation=true metadata",
			auth: func() *Auth {
				a := newHomeTestAntigravityAuthForTOSSkip("home-ag-meta-bool", now)
				a.Disabled = true
				a.Status = StatusDisabled
				a.Metadata["tos_violation"] = true
				return a
			}(),
			want: true,
		},
	}

	manager := NewManager(nil, nil, nil)
	cfg := &internalconfig.Config{}
	cfg.Antigravity.SkipRefreshOnTOSViolation = true
	manager.SetConfig(cfg)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasAntigravityTOSViolation(tc.auth); got != tc.want {
				t.Fatalf("HasAntigravityTOSViolation() = %v, want %v", got, tc.want)
			}
			if gotSkip := manager.shouldSkipAntigravityTOSRefresh(tc.auth); gotSkip != tc.want {
				t.Fatalf("shouldSkipAntigravityTOSRefresh() = %v, want %v", gotSkip, tc.want)
			}
		})
	}

	payloadCases := []struct {
		name   string
		status int
		raw    string
		want   bool
	}{
		{
			name:   "missing_code",
			status: http.StatusForbidden,
			raw:    `{"error":{"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "missing_status_403",
			status: http.StatusForbidden,
			raw:    `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "missing_status_grpc_7",
			status: http.StatusForbidden,
			raw:    `{"error":{"code":7,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "valid_403_permission_denied",
			status: http.StatusForbidden,
			raw:    structured403,
			want:   true,
		},
		{
			name:   "valid_grpc_7_permission_denied",
			status: http.StatusForbidden,
			raw:    structuredGRPC7,
			want:   true,
		},
	}
	for _, tc := range payloadCases {
		t.Run("direct/"+tc.name, func(t *testing.T) {
			if got := sdk.IsAntigravityTOSPayload(tc.status, tc.raw); got != tc.want {
				t.Fatalf("IsAntigravityTOSPayload(%d, %s) = %v, want %v", tc.status, tc.raw, got, tc.want)
			}
		})
	}
}

func TestHomeAntigravityDisabledTOSCredentialLateSuccessRetainsMetadataAndDoesNotReenqueue(t *testing.T) {
	for _, withMutator := range []bool{false, true} {
		name := "in-memory"
		if withMutator {
			name = "state-mutator"
		}
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)
			var mutatorStore *tosRecoveryStateMutatorStore
			var store Store
			if withMutator {
				mutatorStore = &tosRecoveryStateMutatorStore{auths: make(map[string]*Auth)}
				store = mutatorStore
			}
			manager := NewManager(store, nil, nil)
			cfgOn := &internalconfig.Config{}
			cfgOn.Antigravity.SkipRefreshOnTOSViolation = true
			manager.SetConfig(cfgOn)

			auth := newHomeTestAntigravityAuthForTOSSkip("home-ag-disabled-tos-late-"+name, now)
			auth.Disabled = true
			auth.Status = StatusDisabled
			auth.Unavailable = true
			auth.StatusMessage = "tos_violation"
			auth.LastError = &Error{
				HTTPStatus: http.StatusForbidden,
				Code:       "tos_violation",
				Message:    "TOS_VIOLATION",
			}
			auth.Metadata["expired"] = now.Add(2 * time.Hour).UTC().Format(time.RFC3339)
			auth.Metadata["disabled_reason"] = "TOS_VIOLATION"
			auth.Metadata["tos_violation"] = true
			auth.Metadata["tos_appeal_url"] = "https://forms.gle/appeal"
			auth.Metadata["tos_appeal_url_text"] = "Submit Appeal"
			auth.ModelStates = map[string]*ModelState{
				"gemini-2.5-pro": {
					Status:      StatusError,
					Unavailable: true,
				},
			}
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			loop := newAuthAutoRefreshLoop(manager, 15*time.Minute, 1)
			manager.mu.Lock()
			manager.refreshLoop = loop
			manager.mu.Unlock()
			loop.rebuild(now)

			// Late in-flight success arrives for the still-disabled TOS credential.
			if errMark := manager.MarkResult(context.Background(), Result{
				AuthID:   auth.ID,
				Provider: auth.Provider,
				Model:    "gemini-2.5-pro",
				Success:  true,
			}); errMark != nil {
				t.Fatalf("MarkResult(late success) error = %v", errMark)
			}

			// Must NOT queue a reschedule or re-enqueue in authAutoRefreshLoop.
			loop.mu.Lock()
			_, queuedDirty := loop.dirty[auth.ID]
			loop.mu.Unlock()
			if queuedDirty {
				t.Fatal("disabled TOS credential was unexpectedly queued for refresh reschedule after late success")
			}
			loop.applyDirty(now)
			loop.mu.Lock()
			_, scheduled := loop.index[auth.ID]
			loop.mu.Unlock()
			if scheduled {
				t.Fatal("disabled TOS credential was unexpectedly re-enqueued in authAutoRefreshLoop after late success")
			}

			checkAuth := func(label string, got *Auth) {
				t.Helper()
				if got == nil {
					t.Fatalf("%s: auth is nil", label)
				}
				if !got.Disabled || got.Status != StatusDisabled || !got.Unavailable {
					t.Fatalf("%s: disabled=%v status=%q unavailable=%v, want true / %q / true", label, got.Disabled, got.Status, got.Unavailable, StatusDisabled)
				}
				if gotReason := metaStringValue(got.Metadata, "disabled_reason"); gotReason != "TOS_VIOLATION" {
					t.Fatalf("%s: disabled_reason = %q, want TOS_VIOLATION", label, gotReason)
				}
				if !metaBoolValue(got.Metadata, "tos_violation") {
					t.Fatalf("%s: tos_violation metadata lost: %#v", label, got.Metadata)
				}
				if gotURL := metaStringValue(got.Metadata, "tos_appeal_url"); gotURL != "https://forms.gle/appeal" {
					t.Fatalf("%s: tos_appeal_url = %q, want https://forms.gle/appeal", label, gotURL)
				}
				if gotText := metaStringValue(got.Metadata, "tos_appeal_url_text"); gotText != "Submit Appeal" {
					t.Fatalf("%s: tos_appeal_url_text = %q, want Submit Appeal", label, gotText)
				}
				if !HasAntigravityTOSViolation(got) {
					t.Fatalf("%s: HasAntigravityTOSViolation() = false, want true", label)
				}
			}

			updated, okUpdated := manager.GetByID(auth.ID)
			if !okUpdated {
				t.Fatal("updated auth missing from manager")
			}
			checkAuth("manager", updated)
			if mutatorStore != nil {
				mutatorStore.mu.Lock()
				persisted := mutatorStore.auths[auth.ID].Clone()
				mutatorStore.mu.Unlock()
				checkAuth("store", persisted)
			}
		})
	}
}
