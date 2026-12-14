package management

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

type antigravityLoginTransport func(*http.Request) (*http.Response, error)

func (f antigravityLoginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestOAuthAntigravityHTTPClientUsesHTTP11NoALPN(t *testing.T) {
	client, cleanup := grants.AntigravityOAuthClient((&Handler{}).oauthHTTPClient())
	defer cleanup()

	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 || tr.MaxIdleConnsPerHost != -1 {
		t.Fatalf("unexpected transport settings: ForceAttemptHTTP2=%v TLSNextProto=%#v MaxIdleConnsPerHost=%d", tr.ForceAttemptHTTP2, tr.TLSNextProto, tr.MaxIdleConnsPerHost)
	}

	var advertisedALPN []string
	var reqProto string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqProto = r.Proto
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	origGetConfig := srv.TLS.GetConfigForClient
	srv.TLS.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		advertisedALPN = append([]string(nil), hello.SupportedProtos...)
		if origGetConfig != nil {
			return origGetConfig(hello)
		}
		return nil, nil
	}

	tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	resp, errGet := client.Get(srv.URL)
	if errGet != nil {
		t.Fatalf("GET test TLS server: %v", errGet)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Errorf("close body: %v", errClose)
		}
	}()
	if len(advertisedALPN) != 0 || reqProto != "HTTP/1.1" {
		t.Fatalf("ALPN=%v proto=%q, want empty ALPN and HTTP/1.1", advertisedALPN, reqProto)
	}
}

func TestOAuthAntigravityHTTPClientOverridesBaseTransportHTTP2Protocols(t *testing.T) {
	var advertisedALPN []string
	var reqProto string
	var negotiatedProto string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqProto = r.Proto
		if r.TLS != nil {
			negotiatedProto = r.TLS.NegotiatedProtocol
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	origGetConfig := srv.TLS.GetConfigForClient
	srv.TLS.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		advertisedALPN = append([]string(nil), hello.SupportedProtos...)
		if origGetConfig != nil {
			return origGetConfig(hello)
		}
		return nil, nil
	}

	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })

	base := srv.Client().Transport.(*http.Transport).Clone()
	var h2Protocols http.Protocols
	h2Protocols.SetHTTP1(true)
	h2Protocols.SetHTTP2(true)
	base.Protocols = &h2Protocols
	base.ForceAttemptHTTP2 = true
	base.TLSClientConfig = base.TLSClientConfig.Clone()
	base.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}
	defer base.CloseIdleConnections()
	http.DefaultTransport = base

	client, cleanup := grants.AntigravityOAuthClient((&Handler{}).oauthHTTPClient())
	defer cleanup()

	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() || tr.Protocols.UnencryptedHTTP2() {
		t.Fatalf("Protocols = %#v, want HTTP/1.1-only", tr.Protocols)
	}

	resp, errGet := client.Get(srv.URL)
	if errGet != nil {
		t.Fatalf("GET test TLS server: %v", errGet)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Errorf("close body: %v", errClose)
		}
	}()
	if len(advertisedALPN) != 0 || reqProto != "HTTP/1.1" || negotiatedProto != "" {
		t.Fatalf("ALPN=%v proto=%q negotiated=%q, want empty ALPN and HTTP/1.1", advertisedALPN, reqProto, negotiatedProto)
	}
}
