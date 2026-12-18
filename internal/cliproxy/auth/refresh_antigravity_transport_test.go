package auth

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

func TestRefreshAntigravityUsesIsolatedHTTP11NoALPNTransport(t *testing.T) {
	var mu sync.Mutex
	helloProtosByAddr := make(map[string][]string)
	type rec struct {
		proto      string
		userAgent  string
		remoteAddr string
		alpn       []string
	}
	var captured []rec
	closedCh := make(chan string, 8)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		captured = append(captured, rec{
			proto:      r.Proto,
			userAgent:  r.Header.Get("User-Agent"),
			remoteAddr: r.RemoteAddr,
			alpn:       append([]string(nil), helloProtosByAddr[r.RemoteAddr]...),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"refreshed-home-token","expires_in":3600}`))
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateClosed && conn != nil && conn.RemoteAddr() != nil {
			select {
			case closedCh <- conn.RemoteAddr().String():
			default:
			}
		}
	}
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if hello != nil && hello.Conn != nil && hello.Conn.RemoteAddr() != nil {
				mu.Lock()
				helloProtosByAddr[hello.Conn.RemoteAddr().String()] = append([]string(nil), hello.SupportedProtos...)
				mu.Unlock()
			}
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	base.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	defer base.CloseIdleConnections()

	authA := &Auth{ID: "home-ag-a", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "rt-a"}}
	authB := &Auth{ID: "home-ag-b", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "rt-b"}}
	if _, errA := refreshCredential(context.Background(), nil, authA, base); errA != nil {
		t.Fatalf("refreshCredential(authA) error = %v", errA)
	}
	if _, errB := refreshCredential(context.Background(), nil, authB, base); errB != nil {
		t.Fatalf("refreshCredential(authB) error = %v", errB)
	}

	mu.Lock()
	if len(captured) != 2 {
		mu.Unlock()
		t.Fatalf("captured = %d, want 2", len(captured))
	}
	recA, recB := captured[0], captured[1]
	mu.Unlock()

	for idx, got := range []rec{recA, recB} {
		if len(got.alpn) != 0 {
			t.Fatalf("request %d ClientHello ALPN = %v, want empty", idx, got.alpn)
		}
		if got.proto != "HTTP/1.1" {
			t.Fatalf("request %d proto = %q, want HTTP/1.1", idx, got.proto)
		}
		if got.userAgent != "Go-http-client/1.1" {
			t.Fatalf("request %d User-Agent = %q, want Go-http-client/1.1", idx, got.userAgent)
		}
	}
	if recA.remoteAddr == recB.remoteAddr {
		t.Fatalf("distinct refreshes shared TCP/TLS connection %q", recA.remoteAddr)
	}

	closedAddrs := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for !closedAddrs[recA.remoteAddr] || !closedAddrs[recB.remoteAddr] {
		select {
		case addr := <-closedCh:
			closedAddrs[addr] = true
		case <-deadline:
			t.Fatalf("timed out waiting for idle connections to close; closed=%v", closedAddrs)
		}
	}
}

func TestRefreshAntigravityOverridesBaseTransportHTTP2Protocols(t *testing.T) {
	var mu sync.Mutex
	var advertisedALPN []string
	var reqProto string
	var negotiatedProto string

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqProto = r.Proto
		if r.TLS != nil {
			negotiatedProto = r.TLS.NegotiatedProtocol
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"refreshed-home-h1-token","expires_in":3600}`))
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			advertisedALPN = append([]string(nil), hello.SupportedProtos...)
			mu.Unlock()
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	var h2Protocols http.Protocols
	h2Protocols.SetHTTP1(true)
	h2Protocols.SetHTTP2(true)
	base.Protocols = &h2Protocols
	base.ForceAttemptHTTP2 = true
	base.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2", "http/1.1"},
	}
	defer base.CloseIdleConnections()

	client, cleanup := sdkauth.AntigravityOAuthClient(&http.Client{Transport: base})
	defer cleanup()
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() || tr.Protocols.UnencryptedHTTP2() {
		t.Fatalf("Protocols = %#v, want HTTP/1.1-only", tr.Protocols)
	}

	auth := &Auth{ID: "home-ag-h2-override", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "rt-h2"}}
	if _, errRefresh := refreshCredential(context.Background(), nil, auth, base); errRefresh != nil {
		t.Fatalf("refreshCredential() error = %v", errRefresh)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(advertisedALPN) != 0 {
		t.Fatalf("ClientHello ALPN = %v, want empty (no ALPN)", advertisedALPN)
	}
	if reqProto != "HTTP/1.1" {
		t.Fatalf("request proto = %q, want HTTP/1.1", reqProto)
	}
	if negotiatedProto != "" {
		t.Fatalf("negotiated ALPN = %q, want empty", negotiatedProto)
	}
}
