package dynamic

import (
	"fmt"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/tidwall/gjson"
)

func TestRESPParentSessionWithNativeHeaders(t *testing.T) {
	for _, header := range []string{"Session-Id", "Session_id", "Thread-Id", "Thread_id", "X-Conversation-Id", "X-Thread-Id"} {
		t.Run(header, func(t *testing.T) {
			rt, _ := newConcurrencyDispatchRuntime(t, []string{"cred-a", "cred-b"})
			rt.CoreManager().SetSelector(coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{Fallback: &coreauth.FillFirstSelector{}}))
			env := protocolOneDispatchEnv(rt, "review-session")
			parent := fmt.Sprintf(`{"type":"auth","model":"gpt","pinned_auth_id":"cred-b","concurrency_protocol":1,"headers":{"x-api-key":"dispatch-client-key",%q:"parent"}}`, header)
			child := fmt.Sprintf(`{"type":"auth","model":"gpt","parent_session_id":"parent","concurrency_protocol":1,"headers":{"x-api-key":"dispatch-client-key",%q:"child"}}`, header)
			for _, arg := range []string{parent, child} {
				r := handleAuth(t.Context(), env, []string{"RPOP", "auth", arg})
				if got := gjson.GetBytes(r.BulkString, "auth.id").String(); got != "cred-b" {
					t.Fatalf("request picked %q instead of parent cred-b", got)
				}
			}
		})
	}
}
