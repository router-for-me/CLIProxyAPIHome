package antigravity

import (
	sdkgrant "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"strings"
	"testing"
)

func TestGoogleRPCStatusCode(t *testing.T) {
	for _, tc := range []struct {
		code   int
		status string
		want   int
	}{
		{1, "CANCELLED", 499},
		{2, "UNKNOWN", 500},
		{3, "INVALID_ARGUMENT", 400},
		{4, "DEADLINE_EXCEEDED", 504},
		{5, "NOT_FOUND", 404},
		{6, "ALREADY_EXISTS", 409},
		{7, "PERMISSION_DENIED", 403},
		{8, "RESOURCE_EXHAUSTED", 429},
		{9, "FAILED_PRECONDITION", 400},
		{10, "ABORTED", 409},
		{11, "OUT_OF_RANGE", 400},
		{12, "UNIMPLEMENTED", 501},
		{13, "INTERNAL", 500},
		{14, "UNAVAILABLE", 503},
		{15, "DATA_LOSS", 500},
		{16, "UNAUTHENTICATED", 401},
	} {
		t.Run(tc.status, func(t *testing.T) {
			if got := sdkgrant.AntigravityRPCStatusCode(tc.code, "ABORTED", false); got != tc.want {
				t.Errorf("code %d mapped to %d, want %d", tc.code, got, tc.want)
			}
			if got := sdkgrant.AntigravityRPCStatusCode(0, " "+strings.ToLower(tc.status)+" ", false); got != tc.want {
				t.Errorf("name %s mapped to %d, want %d", tc.status, got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		code              int
		status            string
		scopeInsufficient bool
		want              int
	}{
		{429, "PERMISSION_DENIED", true, 429},
		{599, "UNAVAILABLE", false, 599},
		{17, "UNAUTHENTICATED", true, 401},
		{0, "", true, 403},
		{0, "UNRECOGNIZED", false, 502},
	} {
		if got := sdkgrant.AntigravityRPCStatusCode(tc.code, tc.status, tc.scopeInsufficient); got != tc.want {
			t.Errorf("sdkgrant.AntigravityRPCStatusCode(%d, %q, %v) = %d, want %d", tc.code, tc.status, tc.scopeInsufficient, got, tc.want)
		}
	}
}
