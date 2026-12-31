package auth

import "testing"

func TestDeviceFlowAuthView(t *testing.T) {
	const complete = "https://auth.example/complete"
	const verify = "https://auth.example/verify"
	const link = verify + "?user_code=ABCD"
	for _, tc := range []struct {
		name, provider, completeURI, uri, code, wantURL, wantCode string
	}{
		{"prefer complete", "meta", complete, verify, " ABCD ", complete, "ABCD"},
		{"separate code", "copilot", "", verify, "ABCD", verify, "ABCD"},
		{"kimi complete", "kimi", complete, link, "", complete, ""},
		{"kimi link", "kimi", "  ", " " + link + " ", "", link, ""},
		{"kimi ai link", "kimi-ai", "", link, "", link, ""},
		{"kimi separate code", "kimi-ai", "", verify, "ABCD", verify, "ABCD"},
		{"meta requires code", "meta", "", verify, "", "", ""},
		{"copilot requires code", "copilot", "", link, "", "", ""},
		{"missing URL", "kimi", "", " ", "ABCD", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, code, errView := deviceFlowAuthView(tc.provider, tc.completeURI, tc.uri, tc.code)
			if (errView != nil) != (tc.wantURL == "") || url != tc.wantURL || code != tc.wantCode {
				t.Fatalf("device authorization view = %q %q %v", url, code, errView)
			}
		})
	}
}
