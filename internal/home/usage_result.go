package home

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	copilotauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	sdkusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/tidwall/gjson"
)

// usageFeedbackMaxClockSkew bounds how far a CPA completion may lead Home.
const usageFeedbackMaxClockSkew = 5 * time.Minute

// RecordUsagePayload counts a usage event and applies its scheduler feedback.
func (r *Runtime) RecordUsagePayload(ctx context.Context, payload string) error {
	return r.recordUsagePayload(ctx, payload, false)
}

// ApplyUsagePayloadFeedback retries scheduler feedback for persisted usage.
// Execution identity lets MarkResult apply any missing request statistics once;
// legacy replays without an execution ID continue to suppress request statistics.
func (r *Runtime) ApplyUsagePayloadFeedback(ctx context.Context, payload string) error {
	return r.recordUsagePayload(ctx, payload, true)
}

func (r *Runtime) recordUsagePayload(ctx context.Context, payload string, skipRequestStats bool) error {
	// Validate input data before converting it into runtime state.
	if r == nil || r.coreManager == nil {
		return nil
	}
	payload = strings.TrimSpace(payload)
	if payload == "" || !gjson.Valid(payload) {
		return fmt.Errorf("invalid usage json")
	}
	if IsLocalExecutorUsage(gjson.Get(payload, "provider").String(), gjson.Get(payload, "executor_type").String(), gjson.Get(payload, "auth_id").String(), gjson.Get(payload, "alias").String()) {
		return nil
	}

	authIndex := strings.TrimSpace(gjson.Get(payload, "auth_index").String())
	if authIndex == "" {
		return nil
	}

	provider := strings.TrimSpace(gjson.Get(payload, "provider").String())
	model := strings.TrimSpace(gjson.Get(payload, "model").String())
	if coreauth.CanonicalModelID(model) == "" {
		return nil
	}

	var failure sdkusage.Failure
	if raw := gjson.Get(payload, "fail"); raw.Exists() {
		if err := json.Unmarshal([]byte(raw.Raw), &failure); err != nil {
			return fmt.Errorf("invalid usage failure: %w", err)
		}
	}
	statusCode := failure.StatusCode
	if statusCode <= 0 {
		if gjson.Get(payload, "failed").Bool() {
			statusCode = 500
		} else {
			statusCode = 200
		}
	}
	failure.StatusCode = statusCode
	additionalFusion := false
	if provider == copilotauth.Provider {
		feedbackModel := gjson.Get(payload, "home_selection.result_model").String()
		if copilotauth.ModelTier(feedbackModel) != "" {
			model = feedbackModel
			additionalFusion = gjson.Get(payload, "home_selection.additional").Bool()
			// A speculative phase contributes cost. Only credential failures also
			// affect availability; the delivered phase reports logical request stats.
			if additionalFusion && !copilotauth.IsCredentialStatus(statusCode) && failure.Code != coreauth.ErrorCodeForceCooldown {
				return nil
			}
		}
	}

	observedAt, valid := usagePayloadObservedAt(payload, time.Now())
	if !valid {
		// Acknowledge malformed timing without applying scheduler feedback, rather
		// than poisoning the fence or turning timing errors into ingestion retries.
		return nil
	}
	// Charge before this result changes availability. Replayed persistence rows
	// must also reach accounting: an earlier delivery may have failed after the
	// row committed but before feedback ran. The weighted selector deduplicates
	// by execution identity rather than the database's inserted flag.
	if errAccount := r.accountReusedUsage(ctx, payload); errAccount != nil {
		return errAccount
	}
	result := coreauth.NewReportedResult(authIndex, provider, model, failure)
	if !observedAt.IsZero() {
		// usagePayloadObservedAt has already validated this duration and timestamp.
		result.StartedAt = observedAt.Add(-time.Duration(gjson.Get(payload, "latency_ms").Int()) * time.Millisecond)
	}
	result.AccessTokenSHA256 = strings.TrimSpace(gjson.Get(payload, "access_token_sha256").String())
	result.ObservedAt = observedAt
	result.RequestStatsEventID = strings.TrimSpace(gjson.Get(payload, "execution_id").String())
	result.SkipRequestStats = skipRequestStats
	if additionalFusion || failure.StateOnly {
		result.RequestStatsEventID = ""
		result.SkipRequestStats = true
	}
	errMark := r.coreManager.MarkResult(ctx, result)
	if errors.Is(errMark, coreauth.ErrAuthNotFound) || errors.Is(errMark, coreauth.ErrFullAuthNotFound) {
		return nil
	}
	if !errors.Is(errMark, coreauth.ErrAuthNotLoaded) {
		if errMark != nil {
			return errMark
		}
		return r.recordAntigravityTOSPause(ctx, result, skipRequestStats)
	}
	// The credential can exist in the database before this Home has applied
	// the cluster event that introduces it. Load the authoritative record once;
	// a credential that no longer exists keeps the delivery acknowledged.
	if r.clusterAdapter == nil || !r.clusterAdapter.Enabled() {
		return nil
	}
	auth, errLoad := r.clusterAdapter.GetFullAuth(ctx, authIndex)
	if errors.Is(errLoad, coreauth.ErrFullAuthNotFound) || (errLoad == nil && auth == nil) {
		return nil
	}
	if errLoad != nil {
		return errLoad
	}
	r.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(ctx), auth)
	if errAccount := r.accountReusedUsage(ctx, payload); errAccount != nil {
		return errAccount
	}
	errRetry := r.coreManager.MarkResult(ctx, result)
	if errors.Is(errRetry, coreauth.ErrAuthNotFound) || errors.Is(errRetry, coreauth.ErrFullAuthNotFound) {
		return nil
	}
	if errRetry != nil {
		return errRetry
	}
	return r.recordAntigravityTOSPause(ctx, result, skipRequestStats)
}

// usagePayloadObservedAt validates the execution completion time. Accepted times
// are never clamped to delivery time, so their identity stays stable on redelivery.
// Legacy payloads without a timestamp remain untimed.
func usagePayloadObservedAt(payload string, now time.Time) (time.Time, bool) {
	raw := strings.TrimSpace(gjson.Get(payload, "timestamp").String())
	if raw == "" {
		return time.Time{}, true
	}
	started, errParse := time.Parse(time.RFC3339Nano, raw)
	if errParse != nil {
		return time.Time{}, false
	}
	var latencyMS int64
	if latency := gjson.Get(payload, "latency_ms"); latency.Exists() {
		var errLatency error
		latencyMS, errLatency = strconv.ParseInt(latency.String(), 10, 64)
		if errLatency != nil || latencyMS < 0 || latencyMS > int64(1<<63-1)/int64(time.Millisecond) {
			return time.Time{}, false
		}
	}
	completed := started.Add(time.Duration(latencyMS) * time.Millisecond).UTC()
	if completed.After(now.Add(usageFeedbackMaxClockSkew)) {
		return time.Time{}, false
	}
	return completed, true
}
