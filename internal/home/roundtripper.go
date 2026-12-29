package home

import (
	"net/http"
	"strings"
	"sync"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	log "github.com/sirupsen/logrus"
)

type defaultRoundTripperProvider struct {
	mu    sync.RWMutex
	cache map[string]http.RoundTripper
}

// newDefaultRoundTripperProvider creates a default round tripper provider.
func newDefaultRoundTripperProvider() *defaultRoundTripperProvider {
	return &defaultRoundTripperProvider{cache: make(map[string]http.RoundTripper)}
}

// RoundTripperFor returns a round tripper for.
func (p *defaultRoundTripperProvider) RoundTripperFor(auth *coreauth.Auth) http.RoundTripper {
	// Keep validation before state changes so failures leave existing data intact.
	if p == nil || auth == nil {
		return nil
	}
	proxyStr := strings.TrimSpace(auth.ProxyURL)
	if proxyStr == "" {
		return nil
	}

	p.mu.RLock()
	rt := p.cache[proxyStr]
	p.mu.RUnlock()
	if rt != nil {
		return rt
	}

	transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyStr)
	if errBuild != nil {
		log.Warn("cannot build credential proxy transport")
		return nil
	}
	if transport == nil {
		return nil
	}

	p.mu.Lock()
	p.cache[proxyStr] = transport
	p.mu.Unlock()
	return transport
}

// Public Claude grants use the SDK's own TLS transport. Private grants
// require the same explicit SOCKS5 transport as every other provider.
func (p *defaultRoundTripperProvider) GrantRoundTripperFor(a *coreauth.Auth) http.RoundTripper {
	if a != nil && a.OwnerUserID == nil && strings.EqualFold(a.Provider, "claude") {
		return nil
	}
	return p.RoundTripperFor(a)
}
