package management

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
)

type antigravityLoginTransport func(*http.Request) (*http.Response, error)

func (f antigravityLoginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAntigravityLoadCodeAssistUsesSDKFingerprint(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	calls := 0
	http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" {
			t.Errorf("unexpected project discovery URL: %s", req.URL)
		}
		gotUA := req.Header.Get("User-Agent")
		if want := home.AntigravityRequestUserAgent(""); gotUA != want {
			t.Errorf("User-Agent = %q, want Home Hub fingerprint %q", gotUA, want)
		}
		if !strings.Contains(gotUA, "antigravity/hub/2.36.0") || !strings.Contains(gotUA, "cl=1031268331") {
			t.Errorf("User-Agent = %q, want Hub 2.36.0 floor with cl=1031268331", gotUA)
		}
		for _, name := range []string{"Accept", "X-Goog-Api-Client"} {
			if got := req.Header.Get(name); got != "" {
				t.Errorf("%s = %q, want omitted", name, got)
			}
		}
		if req.Header.Get("Authorization") != "Bearer diagnostic-token" || req.Header.Get("Content-Type") != "application/json" {
			t.Error("missing authentication or JSON content type")
		}
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		if string(body) != `{"metadata":{"ideType":"ANTIGRAVITY"},"mode":"FULL_ELIGIBILITY_CHECK"}` {
			t.Errorf("project discovery body = %s", body)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"diagnostic-project","paidTier":{"id":"g1-pro-tier"}}`)),
			Request:    req,
		}, nil
	})
	project, errFetch := (&Handler{}).fetchAntigravityProjectID(t.Context(), "diagnostic-token")
	if errFetch != nil {
		t.Fatal(errFetch)
	}
	if project != "diagnostic-project" || calls != 1 {
		t.Fatalf("project=%q requests=%d", project, calls)
	}
}

func TestAntigravityOnboardUserUsesPureGoHubFingerprintAndCamelCaseProtoJSON(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })

	calls := 0
	http.DefaultTransport = antigravityLoginTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser" {
			t.Errorf("unexpected onboardUser URL: %s", req.URL)
		}
		wantUA := home.AntigravityRequestUserAgent("")
		gotUA := req.Header.Get("User-Agent")
		if gotUA != wantUA {
			t.Errorf("User-Agent = %q, want %q", gotUA, wantUA)
		}
		if !strings.Contains(gotUA, "antigravity/hub/2.36.0") || !strings.Contains(gotUA, "cl=1031268331") {
			t.Errorf("User-Agent = %q, want Hub 2.36.0 floor with cl=1031268331", gotUA)
		}
		if strings.Contains(gotUA, "google-api-nodejs-client/") || strings.Contains(gotUA, "gl-node") {
			t.Errorf("User-Agent still carries legacy nodejs suffix: %q", gotUA)
		}
		for _, name := range []string{"Accept", "X-Goog-Api-Client"} {
			if got := req.Header.Get(name); got != "" {
				t.Errorf("%s = %q, want omitted", name, got)
			}
		}
		bodyBytes, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		body := string(bodyBytes)
		for _, want := range []string{`"tierId":"free-tier"`, `"ideType":"ANTIGRAVITY"`} {
			if !strings.Contains(body, want) {
				t.Errorf("onboardUser body missing %s: %s", want, body)
			}
		}
		for _, forbidden := range []string{`"tier_id"`, `"ide_type"`, `"ide_version"`, `"ide_name"`} {
			if strings.Contains(body, forbidden) {
				t.Errorf("onboardUser body unexpectedly contains snake_case %s: %s", forbidden, body)
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"done":true,"response":{"cloudaicompanionProject":{"id":"onboarded-project"}}}`)),
			Request:    req,
		}, nil
	})

	project, errOnboard := (&Handler{}).onboardAntigravityUser(t.Context(), "diagnostic-token", "free-tier")
	if errOnboard != nil {
		t.Fatalf("onboardAntigravityUser() error = %v", errOnboard)
	}
	if project != "onboarded-project" || calls != 1 {
		t.Fatalf("project=%q calls=%d", project, calls)
	}
}

func TestOAuthAntigravityHTTPClientUsesHTTP11NoALPN(t *testing.T) {
	client, cleanup := (&Handler{}).oauthAntigravityHTTPClient()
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

	client, cleanup := (&Handler{}).oauthAntigravityHTTPClient()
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
