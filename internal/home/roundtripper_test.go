package home

import (
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

func TestUnifiedProxyClaudeGrantTransport(t *testing.T) {
	transports := newDefaultRoundTripperProvider()
	a := &coreauth.Auth{Provider: "claude", ProxyURL: "socks5://192.0.2.1:1080"}
	if transports.GrantRoundTripperFor(a) != nil {
		t.Fatal("unassigned public Claude grant lost its SDK transport")
	}
	a.PoolProxyID = "proxy_a"
	override := transports.GrantRoundTripperFor(a)
	if override == nil || override != transports.RoundTripperFor(a) {
		t.Fatal("assigned public grant did not use the pool transport")
	}
	owner := uint(7)
	a.OwnerUserID = &owner
	if transports.GrantRoundTripperFor(a) != override {
		t.Fatal("private grant did not use the same pool transport")
	}
	a.ProxyURL, a.PoolProxyID = "", ""
	if !a.RequiresPoolProxy() || transports.GrantRoundTripperFor(a) != nil {
		t.Fatal("detached private credential should remain suspended")
	}
}
