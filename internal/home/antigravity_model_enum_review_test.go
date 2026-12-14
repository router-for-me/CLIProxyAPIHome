package home

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/config"
	"gopkg.in/yaml.v3"
)

func TestAntigravityModelEnumProbeCompatibility(t *testing.T) {
	if _, ok := parseAntigravityModelCapabilityHints([]byte(`{"models":{},"webSearchModelIds":[null]}`)); ok {
		t.Error("null web search model ID was accepted")
	}
	hints, ok := parseAntigravityModelCapabilityHints([]byte(`{"models":{"id":{"MODEL":"WRONG"},"gemini-2.5-pro":{"model":"MODEL_GOOGLE_GEMINI_2_5_PRO"}}}`))
	if !ok || hints.ModelEnums["id"] != "" || hints.ModelEnums["gemini-2.5-pro"] != "MODEL_GOOGLE_GEMINI_2_5_PRO" {
		t.Error("model enum parsing did not respect the exact field name")
	}
	request := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request <- string(body)
		_, _ = fmt.Fprint(w, `{"models":{}}`)
	}))
	t.Cleanup(srv.Close)
	rt := &Runtime{}
	for _, tc := range []struct {
		project string
		want    string
	}{
		{"", "{}"},
		{"outside-of-project", "{}"},
		{"default-cli-project", "{}"},
		{"agy-sobi-project", "{}"},
		{"real-project", `{"project":"real-project"}`},
	} {
		auth := &coreauth.Auth{Metadata: map[string]any{"project_id": tc.project}}
		_, status := rt.probeAntigravityModelCapabilityHints(t.Context(), auth, []string{srv.URL}, "", "access", "test-client")
		if status != antigravityProbeStatusSuccess {
			t.Fatalf("project %q: unexpected status %v", tc.project, status)
		}
		if body := <-request; body != tc.want {
			t.Errorf("project %q: sent %s, want %s", tc.project, body, tc.want)
		}
	}
}

func TestAntigravityModelEnumScopeDoesNotMutateEmptyAttributes(t *testing.T) {
	auth := &coreauth.Auth{ID: "scope", Provider: "antigravity", Attributes: make(map[string]string), Metadata: map[string]any{"refresh_token": "grant"}}
	dispatch, errSanitize := SanitizeAuthForDownstream(auth, nil)
	if errSanitize != nil || dispatch.Attributes[antigravityModelEnumScopeAttribute] == "" || len(auth.Attributes) != 0 {
		t.Fatalf("scope projection changed the source attributes: %v", errSanitize)
	}
}

func TestAntigravityModelEnumsRejectOlderCrossNodeProbe(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	oldStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		value := "MODEL_NEW"
		if r.Header.Get("Authorization") == "Bearer old" {
			close(oldStarted)
			<-releaseOld
			value = "MODEL_OLD"
		}
		_, _ = fmt.Fprintf(w, `{"models":{"gemini-2.5-pro":{"model":%q}}}`, value)
	}))
	t.Cleanup(srv.Close)
	old := &coreauth.Auth{ID: "cluster-probe", Provider: "antigravity", Attributes: map[string]string{"base_url": srv.URL}, Metadata: map[string]any{"access_token": "old", "refresh_token": "same-grant"}}
	newer := old.Clone()
	newer.Metadata["access_token"] = "new"
	adapter := &antigravityEnumTestAdapter{fakeAntigravityClusterAdapter: &fakeAntigravityClusterAdapter{}, kvStore: &runtimeKVTestAdapter{}}
	// The two route cache keys simulate distinct in-process probe caches on Home nodes;
	// the credential scope and shared storage are the same.
	nodeA := &Runtime{cfg: &config.Config{}, clusterAdapter: adapter}
	nodeB := &Runtime{cfg: &config.Config{}, clusterAdapter: adapter}
	newer.ProxyURL = "direct"
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		nodeA.fetchAntigravityModelCapabilityHints(t.Context(), old)
	}()
	<-oldStarted
	nodeB.fetchAntigravityModelCapabilityHints(t.Context(), newer)
	close(releaseOld)
	<-oldDone
	if !strings.Contains(string(adapter.raw), "MODEL_NEW") || adapter.writes != 1 {
		t.Fatalf("older probe overwrote the newer catalog: %s (%d writes)", adapter.raw, adapter.writes)
	}
}

func TestAntigravityModelEnumCPADepProbeKeepsHTTP11(t *testing.T) {
	if !antigravityProbeHTTP11 {
		t.Skip("the default build does not force HTTP/1.1")
	}
	protocol := make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocol <- r.Proto + "/" + r.TLS.NegotiatedProtocol
		_, _ = fmt.Fprint(w, `{"models":{}}`)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	oldTransport := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	rt := &Runtime{}
	_, status := rt.probeAntigravityModelCapabilityHints(t.Context(), &coreauth.Auth{}, []string{srv.URL}, "", "access", "test-client")
	if status != antigravityProbeStatusSuccess {
		t.Fatalf("HTTP/1.1 probe with an HTTP/2-capable base transport failed: %v", status)
	}
	if got := <-protocol; got != "HTTP/1.1/" {
		t.Fatalf("probe transport = %q, want HTTP/1.1 without ALPN", got)
	}
}

func TestAntigravityPlatformControlsProbeAndCacheKey(t *testing.T) {
	t.Setenv("USE_AICODE", "false")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	requests := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.UserAgent()
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_FLASH","displayName":"Flash"}}}`)
	}))
	t.Cleanup(upstream.Close)
	var cfg config.Config
	if err := yaml.Unmarshal([]byte("config-version: 8\noauth:\n  providers:\n    antigravity:\n      user-agent-platform: linux/amd64\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	a := antigravityCatalogRouteTestAuth(upstream.URL)
	a.ID = t.Name()
	rt := &Runtime{cfg: &cfg}
	other := cfg
	other.Antigravity.UserAgentPlatform = "darwin/arm64"
	if rt.antigravityCapabilityKeyWithConfig(a, &cfg) == rt.antigravityCapabilityKeyWithConfig(a, &other) {
		t.Fatal("platform change reused the old catalog key")
	}
	_, hints, _ := rt.fetchAntigravityModelCapabilityHintsWithStatus(t.Context(), a)
	if len(hints.ModelIDs) != 1 || len(requests) != 1 {
		t.Fatal("missing local catalog probe")
	}
	if ua := <-requests; ua != sdk.ResolveAntigravityUserAgent(nil, "linux/amd64") {
		t.Errorf("unexpected platform user agent: %s", ua)
	}
	a.Attributes["user_agent"] = "explicit-client/1"
	if a.AntigravityUserAgent(&cfg) != "explicit-client/1" || rt.antigravityCapabilityKeyWithConfig(a, &cfg) != rt.antigravityCapabilityKeyWithConfig(a, &other) {
		t.Fatal("credential override did not take precedence over the platform")
	}
}
