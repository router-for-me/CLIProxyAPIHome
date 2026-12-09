package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestCodexOverload503HonorsNestedRetryAfterHeaders(t *testing.T) {
	body := `{"type":"error","sequence_number":3,"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","param":null,"code":"server_is_overloaded","headers":{"retry-after":"355","retry-after-ms":"355000"}}}`

	res := NewUsageResultWithCode("idx-1", "codex", "gpt-6.2-astra", http.StatusServiceUnavailable, body, "")
	if res.RetryAfter == nil {
		t.Fatalf("RetryAfter = nil, want 355s")
	}
	if *res.RetryAfter != 355*time.Second {
		t.Fatalf("RetryAfter = %v, want 355s", *res.RetryAfter)
	}

	mgr := NewManager(nil, nil, nil)
	auth := &Auth{
		ID:       "codex-1",
		Index:    "idx-1",
		Provider: "codex",
		Status:   StatusActive,
	}
	mgr.mu.Lock()
	mgr.auths[auth.ID] = auth
	mgr.indexAuth[auth.Index] = auth
	mgr.mu.Unlock()

	before := time.Now()
	if err := mgr.MarkResult(context.Background(), res); err != nil {
		t.Fatalf("MarkResult() error = %v", err)
	}

	updated, ok := mgr.GetByID("codex-1")
	if !ok || updated == nil {
		t.Fatalf("GetByID(codex-1) returned nil")
	}
	state := updated.ModelStates["gpt-6.2-astra"]
	if state == nil {
		t.Fatalf("ModelStates[gpt-6.2-astra] = nil")
	}
	remaining := state.NextRetryAfter.Sub(before)
	if remaining < 350*time.Second || remaining > 360*time.Second {
		t.Fatalf("NextRetryAfter remaining = %v, want ~355s (must not fall back to 60s)", remaining)
	}
}

func TestCodexOverload503WithoutHeadersFallsBackToOneMinute(t *testing.T) {
	body := `{"type":"error","error":{"message":"overloaded","type":"service_unavailable_error","code":"server_is_overloaded"}}`

	res := NewUsageResultWithCode("idx-2", "codex", "gpt-6.2-astra", http.StatusServiceUnavailable, body, "")
	if res.RetryAfter != nil {
		t.Fatalf("RetryAfter = %v, want nil", *res.RetryAfter)
	}

	mgr := NewManager(nil, nil, nil)
	auth := &Auth{
		ID:       "codex-2",
		Index:    "idx-2",
		Provider: "codex",
		Status:   StatusActive,
	}
	mgr.mu.Lock()
	mgr.auths[auth.ID] = auth
	mgr.indexAuth[auth.Index] = auth
	mgr.mu.Unlock()

	before := time.Now()
	if err := mgr.MarkResult(context.Background(), res); err != nil {
		t.Fatalf("MarkResult() error = %v", err)
	}

	updated, _ := mgr.GetByID("codex-2")
	state := updated.ModelStates["gpt-6.2-astra"]
	if state == nil {
		t.Fatalf("ModelStates[gpt-6.2-astra] = nil")
	}
	remaining := state.NextRetryAfter.Sub(before)
	if remaining < 55*time.Second || remaining > 65*time.Second {
		t.Fatalf("NextRetryAfter remaining = %v, want ~60s", remaining)
	}
}

func TestCodexUsageLimit429KeepsResetsInSecondsPrecedence(t *testing.T) {
	body := `{"error":{"type":"usage_limit_reached","resets_in_seconds":1200,"headers":{"retry-after":"60"}}}`

	res := NewUsageResultWithCode("idx-3", "codex", "gpt-6.2-astra", http.StatusTooManyRequests, body, "")
	if res.RetryAfter == nil || *res.RetryAfter != 1200*time.Second {
		t.Fatalf("RetryAfter = %v, want 1200s", res.RetryAfter)
	}
}
