package respserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	cpaauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cpacfg "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/home"
	"github.com/router-for-me/CLIProxyAPIHome/internal/registry"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/dispatch"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	fusionAnyKey      = "fusion-fixture-client"
	fusionOtherKey    = "fusion-fixture-other"
	fusionAKey        = "fusion-fixture-a-only"
	fusionBKey        = "fusion-fixture-b-only"
	fusionAPITokenA   = "fixture-copilot-a"
	fusionAPITokenB   = "fixture-copilot-b"
	fusionAlias       = "friendly-fusion"
	fusionPlainAlias  = "plain-fusion"
	fusionMaxAlias    = "friendly-max"
	fusionLiteralHigh = "tuned-fusion(high)"
	fusionLiteralMax  = "tuned-fusion(low)"
	fusionHigh        = "copilot/fusion-high"
	fusionMax         = "copilot/fusion-max"
	fusionStandard    = "copilot/fusion-standard"
)

type fusionUpstreamCall struct {
	path, token, grant, body   string
	session, interaction, task string
}

type fusionWireDispatch struct {
	request, reply string
}

type fusionTestTransport struct {
	upstream *url.URL
}

func (p fusionTestTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper { return p }

type fusionCPATransport struct{ fusionTestTransport }

func (p fusionCPATransport) RoundTripperFor(*cpaauth.Auth) http.RoundTripper {
	return p.fusionTestTransport
}

func (p fusionTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Host {
	case "api.individual.githubcopilot.com", "api.business.githubcopilot.com", "api.github.com":
	default:
		return nil, fmt.Errorf("unexpected upstream host %q", req.URL.Host)
	}
	local := req.Clone(req.Context())
	local.URL.Scheme, local.URL.Host = p.upstream.Scheme, p.upstream.Host
	return http.DefaultTransport.RoundTrip(local)
}

func fusionTestUpstream(t *testing.T, calls chan<- fusionUpstreamCall, pauseRetry <-chan struct{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/models":
			entries := `{"id":"fallback-z","supported_endpoints":["/chat/completions"]},
				{"id":"fallback-a","supported_endpoints":["/chat/completions"]},
				{"id":"phase-draft","supported_endpoints":["/chat/completions"]},
				{"id":"phase-review","supported_endpoints":["/chat/completions"],"billing":{"restricted_to":["pro"]}},
				{"id":"phase-final","supported_endpoints":["/chat/completions"]},
				{"id":"tools-native","supported_endpoints":["/responses"]},
				{"id":"standard-hidden","model_picker_enabled":false,"supported_endpoints":["/chat/completions"]}`
			if token == fusionAPITokenA {
				entries += `,{"id":"claude-opus-5","supported_endpoints":["/v1/messages"]},{"id":"gpt-5.3-codex"},
					{"id":"gpt-6-luna","default_reasoning_effort":"high"}`
			} else if pauseRetry != nil {
				entries += `,{"id":"gpt-6-luna","supported_endpoints":["/responses"]}`
			}
			fmt.Fprintf(w, `{"data":[%s]}`, entries)
			return
		case "/meta":
			other := "balance"
			if token == fusionAPITokenB {
				other = "hydrafusion-max"
			}
			extra := ""
			if pauseRetry != nil && token == fusionAPITokenA {
				extra = `,{"id":"hydrafusion-max","enabled":true}`
			}
			fmt.Fprintf(w, `{"auto":{"default_tier":"unknown","tiers":[{"id":"hydrafusion","enabled":true},{"id":%q,"status":{"state":"enabled"}}%s]}}`, other, extra)
			return
		case "/copilot_internal/user":
			if token != "fixture-github-a" && token != "fixture-github-b" {
				t.Errorf("account-plan lookup did not use GitHub credentials")
			}
			fmt.Fprint(w, `{"copilot_plan":"individual"}`)
			return
		}
		raw, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Error(errRead)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body := string(raw)
		call := fusionUpstreamCall{
			path: r.URL.Path, token: token, grant: r.Header.Get("Copilot-Session-Token"), body: body,
			session: r.Header.Get("X-Client-Session-Id"), interaction: r.Header.Get("X-Interaction-Id"), task: r.Header.Get("X-Agent-Task-Id"),
		}
		calls <- call
		if pauseRetry != nil && strings.Contains(body, "duplicate-result") {
			select {
			case <-pauseRetry:
			case <-r.Context().Done():
				return
			}
		}
		if r.Method != http.MethodPost || (token != fusionAPITokenA && token != fusionAPITokenB) {
			t.Errorf("unexpected inference method or credential")
		}
		model := gjson.Get(body, "model").String()
		switch r.URL.Path {
		case "/auto":
			fmt.Fprintf(w, `{"selected_model":{"id":"standard-hidden","supported_endpoints":["/chat/completions"]},"session_token":"auto-grant","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
		case "/model/fusion":
			prompt := gjson.Get(body, "prompt").String()
			mode := gjson.Get(body, "fusion_mode").String()
			switch prompt {
			case "choose a fallback":
				fmt.Fprint(w, `{"plan_version":"1"}`)
				return
			case "route exhausted":
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			pattern := "solo"
			steps := `[{"role":"generation","model_id":"phase-draft"}]`
			switch prompt {
			case "three phases", "reuse inventory result", "cross cascade":
				pattern = "cascade"
				steps = `[{"role":"draft","model_id":"phase-draft"},{"role":"escalation","model_id":"phase-review"},{"role":"repair","model_id":"phase-final"}]`
			case "keep draft", "judge exhausted":
				pattern = "critique"
				steps = `[{"role":"draft","model_id":"phase-draft"},{"role":"critic","model_id":"phase-review"},{"role":"revision","model_id":"phase-final"}]`
			case "start a tool", "start a reference", "follow previous":
				steps = `[{"role":"generation","model_id":"tools-native"}]`
			case "cross cold startup", "cross previous", "cross item reference", "cross parallel retry", "cross after stop":
				steps = `[{"role":"generation","model_id":"gpt-6-luna"}]`
			}
			grant := "fixture-plan"
			if strings.HasPrefix(prompt, "cross ") {
				grant += "-" + strings.ReplaceAll(prompt, " ", "-")
			}
			w.Header().Set("Copilot-Session-Token", grant)
			fmt.Fprintf(w, `{"plan_version":"2","fusion_mode":%q,"fusion_pattern":%q,"session":{"token":%q,"expires_at":%d},"steps":%s}`, mode, pattern, grant, time.Now().Add(time.Hour).Unix(), steps)
		case "/chat/completions":
			text := model + " answer"
			if strings.Contains(body, "cross cascade") {
				const tool = `{"id":"chat_cascade","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q,"tool_calls":[{"type":"function","id":%q,"function":{"name":"lookup","arguments":%q}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`
				switch model {
				case "phase-draft":
					if !gjson.Get(body, `messages.#(role=="tool")`).Exists() {
						fmt.Fprintf(w, tool, model, "private draft text", "draft-cross-call", `{"query":"draft"}`)
						return
					}
					if !strings.Contains(body, "private draft text") {
						t.Error("resumed draft did not receive its private replay")
					}
				case "phase-final":
					if !gjson.Get(body, `messages.#(tool_call_id=="repair-cross-call")`).Exists() {
						fmt.Fprintf(w, tool, model, "", "repair-cross-call", `{"query":"repair"}`)
						return
					}
				}
			}
			if strings.Contains(body, "reuse inventory result") {
				id := ""
				switch model {
				case "phase-draft":
					if !gjson.Get(body, `messages.#(role=="tool")`).Exists() {
						id = "draft-lookup"
					}
				case "phase-final":
					if gjson.Get(body, `messages.#(tool_call_id=="draft-lookup").content`).String() != "42" {
						t.Error("repair did not receive the completed draft tool result")
					}
					id = "repair-lookup"
				}
				if id != "" {
					fmt.Fprintf(w, `{"id":"chat_fixture","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"type":"function","id":%q,"function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`, model, id)
					return
				}
			}
			if model == "phase-review" {
				switch {
				case strings.Contains(body, "keep draft"):
					w.WriteHeader(http.StatusBadGateway)
					return
				case strings.Contains(body, "judge exhausted"):
					w.WriteHeader(http.StatusTooManyRequests)
					return
				default:
					text = `{"score":2,"rationale":"The example is missing."}`
				}
			}
			fmt.Fprintf(w, `{"id":"chat_fixture","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`, model, text)
		case "/v1/messages":
			fmt.Fprintf(w, `{"id":"msg_fixture","type":"message","model":%q,"role":"assistant","content":[{"type":"text","text":"opus answer"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`, model)
		case "/responses":
			id, output := "resp_finished", `[{"id":"msg_finished","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"responses answer","annotations":[]}]}]`
			switch {
			case pauseRetry != nil && model == "gpt-6-luna" && !strings.Contains(body, "function_call_output"):
				id, output = "resp_cross_tools", `[{"type":"function_call","id":"fc_cross_a","call_id":"call-cross-a","name":"lookup","arguments":"{}","status":"completed"},{"type":"function_call","id":"fc_cross_b","call_id":"call-cross-b","name":"lookup","arguments":"{\"second\":true}","status":"completed"}]`
			case model == "tools-native" && strings.Contains(body, "follow previous"):
				if !strings.Contains(body, "start a reference") {
					t.Error("previous_response_id did not replay the original input")
				}
			case model == "tools-native" && strings.Contains(body, "start a reference"):
				id = "resp_reference"
			case model == "tools-native" && !strings.Contains(body, "function_call_output"):
				id, output = "resp_tool", `[{"type":"function_call","id":"fc_fixture","call_id":"call_fixture","name":"lookup","arguments":"{}","status":"completed"}]`
			}
			reply := fmt.Sprintf(`{"id":%q,"model":%q,"object":"response","status":"completed","output":%s,"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}`, id, model, output)
			if gjson.Get(body, "stream").Bool() {
				w.Header().Set("Content-Type", "text/event-stream")
				if id == "resp_cross_tools" {
					for i, item := range gjson.Parse(output).Array() {
						fmt.Fprintf(w, "data: {\"type\":\"response.output_item.added\",\"output_index\":%d,\"item\":%s}\n\n", i, item.Raw)
						fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", i, item.Raw)
					}
				}
				fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", reply)
			} else {
				fmt.Fprint(w, reply)
			}
		default:
			t.Errorf("unexpected upstream path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func fusionTestTLS(t *testing.T) (tls.Certificate, *x509.CertPool, string, string) {
	t.Helper()
	pub, key, errKey := ed25519.GenerateKey(rand.Reader)
	if errKey != nil {
		t.Fatal(errKey)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fusion-fixture-cpa"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, errCert := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if errCert != nil {
		t.Fatal(errCert)
	}
	keyDER, errMarshal := x509.MarshalPKCS8PrivateKey(key)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	pair, errPair := tls.X509KeyPair(certPEM, keyPEM)
	if errPair != nil {
		t.Fatal(errPair)
	}
	roots := x509.NewCertPool()
	roots.AddCert(pair.Leaf)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "fixture-cert.pem"), filepath.Join(dir, "fixture-key.pem")
	for file, content := range map[string][]byte{certFile: certPEM, keyFile: keyPEM} {
		if errWrite := os.WriteFile(file, content, 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	return pair, roots, certFile, keyFile
}

type fusionHomeFixture struct {
	pair          tls.Certificate
	cpaConfig     cpacfg.Config
	upstream      *url.URL
	upstreamCalls chan fusionUpstreamCall
	dispatches    chan fusionWireDispatch
	usageByCPA    chan string
	repo          *cluster.Repository
	runtime       *home.Runtime
	userID        uint
	accountIDs    map[string]string
	handlers      *dispatch.Registry
	failFusionKV  *atomic.Bool
}

func newFusionHomeFixture(t *testing.T, pauseRetry <-chan struct{}) fusionHomeFixture {
	t.Helper()
	ctx := t.Context()
	upstreamCalls := make(chan fusionUpstreamCall, 64)
	upstream := fusionTestUpstream(t, upstreamCalls, pauseRetry)
	t.Cleanup(upstream.Close)
	upstreamURL, errURL := url.Parse(upstream.URL)
	if errURL != nil {
		t.Fatal(errURL)
	}
	transport := fusionTestTransport{upstreamURL}

	repo := newSubscriptionTestRepository(t)
	catalogs := make(map[string]string)
	for key, file := range map[string]string{"catalog": "models.json", "codex-catalog": "codex_client_models.json", "devin-catalog": "devin_models.json"} {
		path, errPath := filepath.Abs(filepath.Join("..", "registry", "models", file))
		if errPath != nil {
			t.Fatal(errPath)
		}
		catalogs[key] = path
	}
	snapshot := map[string]any{
		"models": catalogs, "request-retry": 0,
		"remote-management": map[string]any{"disable-control-panel": true},
		"oauth-model-alias": map[string]any{"copilot": []map[string]any{
			{"name": fusionHigh, "alias": fusionAlias, "fork": true, "force-mapping": true},
			{"name": fusionHigh, "alias": fusionPlainAlias, "fork": true},
			{"name": fusionMax, "alias": fusionMaxAlias, "fork": true},
			{"name": fusionHigh, "alias": fusionLiteralHigh, "fork": true},
			{"name": fusionMax, "alias": fusionLiteralMax, "fork": true},
			{"name": fusionHigh, "alias": "legacy-fusion", "fork": true},
		}},
	}
	if pauseRetry != nil {
		snapshot["payload"] = map[string]any{"filter": []map[string]any{{
			"models": []map[string]any{{"name": "gpt-6-luna", "headers": map[string]string{"X-Client-Session-ID": "previous"}}},
			"params": []string{"input.0"},
		}}}
	}
	if errConfig := repo.ReplaceConfigSnapshot(ctx, snapshot); errConfig != nil {
		t.Fatal(errConfig)
	}
	cfg, _, errConfig := repo.LoadConfigAsRuntimeConfig(ctx)
	if errConfig != nil {
		t.Fatal(errConfig)
	}
	allowUnpriced := true
	if _, errBilling := repo.UpdateBillingSettings(ctx, cluster.BillingSettingsPatch{AllowUnpricedModels: &allowUnpriced}); errBilling != nil {
		t.Fatal(errBilling)
	}
	credits, username := 10.0, "fusion-test-user"
	user, errUser := repo.CreateUser(ctx, cluster.UserUpdate{Username: &username, Credits: &credits})
	if errUser != nil {
		t.Fatal(errUser)
	}
	for _, key := range []string{fusionAnyKey, fusionOtherKey} {
		if _, errKey := repo.CreateAPIKeyForUser(ctx, user.ID, cluster.APIKeyUserUpdate{APIKey: &key}); errKey != nil {
			t.Fatal(errKey)
		}
	}
	accountIDs := make(map[string]string)
	for _, account := range []struct{ name, token, base, key string }{
		{"a", fusionAPITokenA, "https://api.individual.githubcopilot.com", fusionAKey},
		{"b", fusionAPITokenB, "https://api.business.githubcopilot.com", fusionBKey},
	} {
		auth := &coreauth.Auth{ID: "fusion-fixture-" + account.name, Provider: "copilot", Status: coreauth.StatusActive, Metadata: map[string]any{
			"account_id": account.name, "type": "copilot", "access_token": account.token, "base_url": account.base, "refresh_token": "fixture-github-" + account.name,
			"expired": time.Now().Add(time.Hour).Format(time.RFC3339),
		}}
		auth.Index = auth.ID
		if _, errAuth := repo.UpsertAuth(ctx, auth, "test"); errAuth != nil {
			t.Fatal(errAuth)
		}
		accountIDs[account.token] = auth.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		group, errGroup := repo.CreateChannelGroup(ctx, "fixture-"+account.name, false)
		if errGroup != nil {
			t.Fatal(errGroup)
		}
		if _, errDetail := repo.CreateChannelGroupDetail(ctx, group.ID, auth.ID); errDetail != nil {
			t.Fatal(errDetail)
		}
		channels := []uint{group.ID}
		if _, errKey := repo.CreateAPIKeyForUser(ctx, user.ID, cluster.APIKeyUserUpdate{APIKey: &account.key, Channels: &channels}); errKey != nil {
			t.Fatal(errKey)
		}
	}

	rt, errRuntime := home.NewRuntime(cfg)
	if errRuntime != nil {
		t.Fatal(errRuntime)
	}
	rt.SetClusterAdapter(cluster.NewRuntimeAdapter(repo, "127.0.0.1"))
	rt.CoreManager().SetRoundTripperProvider(transport)
	if errStart := rt.Start(ctx, filepath.Join(t.TempDir(), "home.yaml")); errStart != nil {
		t.Fatal(errStart)
	}
	t.Cleanup(rt.Stop)
	for token, authID := range accountIDs {
		tier := fusionStandard
		if token == fusionAPITokenB {
			tier = fusionMax
		}
		awaitFusionFixture(t, func() bool { return registry.GetGlobalRegistry().ClientSupportsModel(authID, tier) }, "Home model discovery")
		if pauseRetry != nil {
			awaitFusionFixture(t, func() bool { return registry.GetGlobalRegistry().ClientSupportsModel(authID, fusionMax) }, "Home Fusion Max discovery")
		}
	}

	pair, roots, certFile, keyFile := fusionTestTLS(t)
	listener, errListen := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert,
	})
	if errListen != nil {
		t.Fatal(errListen)
	}
	t.Cleanup(func() {
		if errClose := listener.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			t.Error(errClose)
		}
	})
	homePort := listener.Addr().(*net.TCPAddr).Port
	coordinator := cluster.NewCoordinator(repo, cluster.NodeIdentity{IP: "127.0.0.1", Port: homePort}, cluster.CoordinatorOptions{})
	if errInitialize := coordinator.Initialize(ctx); errInitialize != nil {
		t.Fatal(errInitialize)
	}
	t.Cleanup(func() {
		if errRetire := coordinator.RetireHomeIncarnation(context.Background()); errRetire != nil {
			t.Error(errRetire)
		}
	})
	server := New(listener.Addr().String(), rt)
	server.SetClusterHandler(cluster.NewRESPHandler(coordinator, nil, repo))
	server.SetInFlightSnapshotStore(repo)
	server.SetConcurrencyReleaseStore(repo)
	dispatches := make(chan fusionWireDispatch, 64)
	usageByCPA := make(chan string, 64)
	realHandlers := server.registry
	server.registry = buildRegistry()
	failFusionKV := new(atomic.Bool)
	if pauseRetry != nil {
		if errHandler := server.registry.SetDirectDefault("GET", func(ctx context.Context, env dispatch.Env, args []string) dispatch.Reply {
			if len(args) == 2 && strings.HasPrefix(args[1], "copilot:fusion:") && failFusionKV.Load() {
				return dispatch.Err("fixture KV temporarily unavailable")
			}
			return realHandlers.Execute(ctx, env, args)
		}); errHandler != nil {
			t.Fatal(errHandler)
		}
	}
	if errHandler := server.registry.RegisterDynamic("RPOP", "auth", func(ctx context.Context, env dispatch.Env, args []string) dispatch.Reply {
		reply := realHandlers.Execute(ctx, env, args)
		dispatches <- fusionWireDispatch{args[1], string(reply.BulkString)}
		switch gjson.Get(args[1], "model").String() {
		case "legacy-fusion":
			updated, errDelete := sjson.DeleteBytes(reply.BulkString, "copilot_catalog")
			if errDelete != nil {
				t.Error(errDelete)
			}
			reply.BulkString = updated
		case "copilot/gpt-5.3-codex":
			reply.BulkString = []byte(gjson.GetBytes(reply.BulkString, "auth").Raw)
		}
		return reply
	}); errHandler != nil {
		t.Fatal(errHandler)
	}
	if errHandler := server.registry.RegisterDirect("LPUSH", "usage", func(ctx context.Context, env dispatch.Env, args []string) dispatch.Reply {
		reply := realHandlers.Execute(ctx, env, args)
		if reply.Kind == dispatch.ReplyKindInteger {
			usageByCPA <- args[2]
		}
		return reply
	}); errHandler != nil {
		t.Fatal(errHandler)
	}
	go func() {
		for {
			conn, errAccept := listener.Accept()
			if errAccept != nil {
				return
			}
			go func() {
				if errHandshake := conn.(*tls.Conn).HandshakeContext(ctx); errHandshake != nil {
					if errClose := conn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
						t.Error(errClose)
					}
					return
				}
				server.HandleConn(ctx, conn)
			}()
		}
	}()

	cpaConfig := cpacfg.Config{Host: "127.0.0.1", Models: cpacfg.ModelCatalogs{Catalog: catalogs["catalog"], CodexCatalog: catalogs["codex-catalog"], DevinCatalog: catalogs["devin-catalog"]}}
	cpaConfig.Home.Host, cpaConfig.Home.Port, cpaConfig.Home.Enabled = "127.0.0.1", homePort, true
	cpaConfig.Home.DisableClusterDiscovery = true
	cpaConfig.Home.TLS.Enable, cpaConfig.Home.TLS.CACert = true, certFile
	cpaConfig.Home.TLS.ClientCert, cpaConfig.Home.TLS.ClientKey = certFile, keyFile
	return fusionHomeFixture{
		pair: pair, cpaConfig: cpaConfig, upstream: upstreamURL, upstreamCalls: upstreamCalls, dispatches: dispatches,
		usageByCPA: usageByCPA, repo: repo, runtime: rt, userID: user.ID, accountIDs: accountIDs, handlers: realHandlers,
		failFusionKV: failFusionKV,
	}
}

func fusionCPAPort(t *testing.T) int {
	t.Helper()
	reserved, errReserve := net.Listen("tcp", "127.0.0.1:0")
	if errReserve != nil {
		t.Fatal(errReserve)
	}
	cpaPort := reserved.Addr().(*net.TCPAddr).Port
	if errClose := reserved.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	return cpaPort
}

func TestCopilotFusionHomeHTTP(t *testing.T) {
	ctx := t.Context()
	fixture := newFusionHomeFixture(t, nil)
	repo, rt, userID := fixture.repo, fixture.runtime, fixture.userID
	dispatches, upstreamCalls, usageByCPA := fixture.dispatches, fixture.upstreamCalls, fixture.usageByCPA
	accountIDs, realHandlers := fixture.accountIDs, fixture.handlers
	cpaConfig := fixture.cpaConfig
	cpaPort := fusionCPAPort(t)
	cpaConfig.Port = cpaPort
	cpaManager := cpaauth.NewManager(nil, nil, nil)
	cpa, errBuild := cliproxy.NewBuilder().WithConfig(&cpaConfig).WithConfigPath(filepath.Join(t.TempDir(), "cpa.yaml")).WithCoreAuthManager(cpaManager).Build()
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	cpaManager.SetRoundTripperProvider(fusionCPATransport{fusionTestTransport{fixture.upstream}})
	cpaCtx, cancelCPA := context.WithCancel(ctx)
	cpaDone := make(chan error, 1)
	go func() { cpaDone <- cpa.Run(cpaCtx) }()
	t.Cleanup(func() {
		cancelCPA()
		select {
		case errRun := <-cpaDone:
			if errRun != nil && !errors.Is(errRun, context.Canceled) {
				t.Error(errRun)
			}
		case <-time.After(10 * time.Second):
			t.Error("CPA did not stop")
		}
	})

	client := &http.Client{Timeout: 5 * time.Second}
	apiURL := fmt.Sprintf("http://127.0.0.1:%d", cpaPort)
	awaitFusionFixture(t, func() bool {
		if cpaManager.HomeDispatchBundle() == nil {
			return false
		}
		resp, errGet := client.Get(apiURL + "/")
		if errGet != nil {
			return false
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Error(errClose)
		}
		return true
	}, "CPA HTTP and Home subscription readiness")
	request := func(path, key, session, payload string) (int, string) {
		t.Helper()
		method := http.MethodPost
		if payload == "" {
			method = http.MethodGet
		}
		req, errReq := http.NewRequestWithContext(ctx, method, apiURL+path, strings.NewReader(payload))
		if errReq != nil {
			t.Fatal(errReq)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		if session != "" {
			req.Header.Set("X-Client-Session-ID", session)
		}
		resp, errDo := client.Do(req)
		if errDo != nil {
			t.Fatal(errDo)
		}
		body, errRead := io.ReadAll(resp.Body)
		if errClose := resp.Body.Close(); errClose != nil {
			t.Error(errClose)
		}
		if errRead != nil {
			t.Fatal(errRead)
		}
		return resp.StatusCode, string(body)
	}
	chat := func(model, prompt, key string) (int, string) {
		t.Helper()
		return request("/v1/chat/completions", key, "", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, model, prompt))
	}

	t.Run("visibility", func(t *testing.T) {
		for _, tc := range []struct {
			key     string
			present []string
			absent  []string
		}{
			{fusionAKey, []string{fusionStandard, fusionHigh, fusionAlias, "copilot/claude-opus-5"}, []string{fusionMax}},
			{fusionBKey, []string{fusionHigh, fusionMax, fusionAlias}, []string{fusionStandard, "copilot/claude-opus-5"}},
		} {
			status, body := request("/v1/models", tc.key, "", "")
			if status != http.StatusOK {
				t.Fatalf("GET /v1/models HTTP %d: %s", status, body)
			}
			var models []string
			for _, item := range gjson.Get(body, "data").Array() {
				models = append(models, item.Get("id").String())
			}
			for _, model := range tc.present {
				if !slices.Contains(models, model) {
					t.Errorf("missing public model %s: %v", model, models)
				}
			}
			for _, model := range append(tc.absent, "copilot/auto", "copilot/fallback-z", "copilot/standard-hidden") {
				if slices.Contains(models, model) {
					t.Errorf("unexpected public model %s", model)
				}
			}
			if strings.Contains(body, "copilot_catalog") || strings.Contains(body, "supported_endpoints") {
				t.Error("public list exposed execution descriptors")
			}
		}
	})
	t.Run("cold count", func(t *testing.T) {
		status, payload := request("/v1/messages/count_tokens", fusionBKey, "", `{"model":"copilot/fusion-max","messages":[{"role":"user","content":"Estimate locally."}]}`)
		if status != http.StatusOK || gjson.Get(payload, "input_tokens").Int() <= 0 || len(upstreamCalls) != 0 {
			t.Fatalf("cold token count: HTTP %d %s, upstream calls=%d", status, payload, len(upstreamCalls))
		}
		fusionFixtureEvent(t, dispatches, "token count dispatch")
	})
	t.Run("selected routes", func(t *testing.T) {
		for _, tc := range []struct {
			model, prompt, key, token, firstPath, inference, answer string
		}{
			{fusionStandard, "select balance", fusionAnyKey, fusionAPITokenA, "/auto", "/chat/completions", "standard-hidden answer"},
			{fusionMax, "choose a fallback", fusionAnyKey, fusionAPITokenB, "/model/fusion", "/chat/completions", "fallback-z answer"},
			{"copilot/claude-opus-5", "use messages", fusionAnyKey, fusionAPITokenA, "", "/v1/messages", "opus answer"},
			{"copilot/gpt-5.3-codex", "use legacy", fusionAnyKey, fusionAPITokenA, "", "/responses", "responses answer"},
			{"copilot/gpt-6-luna", "use account effort", fusionAnyKey, fusionAPITokenA, "", "/responses", "responses answer"},
		} {
			t.Run(tc.model, func(t *testing.T) {
				status, response := chat(tc.model, tc.prompt, tc.key)
				if status != http.StatusOK || !strings.Contains(response, tc.answer) {
					t.Fatalf("HTTP %d: %s", status, response)
				}
				wire := fusionFixtureEvent(t, dispatches, "selected route dispatch").reply
				if gjson.Get(wire, "auth.metadata.refresh_token").Exists() {
					t.Fatal("RPOP forwarded the GitHub grant")
				}
				if tc.firstPath != "" {
					call := fusionFixtureEvent(t, upstreamCalls, "route selection")
					if call.path != tc.firstPath || call.token != tc.token {
						t.Fatalf("route selection = %s via %s", call.path, call.token)
					}
					if call.path == "/auto" && (gjson.Get(call.body, "tier").String() != "balance" || !gjson.Get(call.body, "fusion").Bool()) {
						t.Fatalf("invalid Standard payload: %s", call.body)
					}
					if call.path == "/model/fusion" && (gjson.Get(call.body, "plan_version").String() != "2" || gjson.Get(call.body, "fusion_mode").String() != "hydrafusion-max") {
						t.Fatalf("invalid Max payload: %s", call.body)
					}
				}
				inference := fusionFixtureEvent(t, upstreamCalls, "inference")
				if inference.path != tc.inference || inference.token != tc.token {
					t.Fatalf("inference = %s via %s", inference.path, inference.token)
				}
				if tc.model == fusionMax && (inference.grant != "" || gjson.Get(wire, "copilot_catalog.models.0.id").String() != "fallback-z") {
					t.Fatal("fallback did not preserve the account's catalog order")
				}
				if tc.model == "copilot/claude-opus-5" && gjson.Get(wire, "copilot_catalog.models.0.supported_endpoints.0").String() != "/v1/messages" {
					t.Fatal("ordinary dispatch did not carry the discovered endpoint")
				}
				if tc.model == "copilot/gpt-6-luna" {
					entry := gjson.Get(wire, "copilot_catalog.models.0")
					if entry.Get("supported_endpoints").Exists() || entry.Get("default_reasoning_effort").String() != "high" ||
						gjson.Get(inference.body, "reasoning.effort").String() != "high" {
						t.Errorf("account effort without endpoints: dispatch = %s, upstream effort = %q", entry.Raw, gjson.Get(inference.body, "reasoning.effort").String())
					}
				}
				fusionFixtureEvent(t, usageByCPA, "ordinary phase usage")
			})
		}
		status, body := chat("legacy-fusion", "use a missing snapshot", fusionAnyKey)
		if status != http.StatusNotFound || !strings.Contains(body, "Fusion tier is unavailable") || len(upstreamCalls) != 0 {
			t.Fatalf("Fusion without entitlement: HTTP %d %s", status, body)
		}
		fusionFixtureEvent(t, dispatches, "legacy Fusion dispatch")
	})
	t.Run("three phase charging", func(t *testing.T) {
		prices := map[string]float64{"phase-draft": 1, "phase-review": 2, "phase-final": 3}
		for model, price := range prices {
			if _, errPrice := repo.CreateBillingModelPrice(ctx, cluster.BillingModelPriceUpdate{
				Provider: "copilot", Model: "copilot/" + model, Enabled: true, InputPricePerMillion: price, OutputPricePerMillion: price,
			}); errPrice != nil {
				t.Fatal(errPrice)
			}
		}
		status, response := chat(fusionAlias, "three phases", fusionAnyKey)
		if status != http.StatusOK || !strings.Contains(response, "phase-final answer") {
			t.Fatalf("HTTP %d %s", status, response)
		}
		wire := fusionFixtureEvent(t, dispatches, "three phase dispatch").reply
		if gjson.Get(wire, "model_info.id").String() != fusionHigh ||
			gjson.Get(wire, "copilot_catalog.fusion.account_plan").String() != "pro" ||
			gjson.Get(wire, "copilot_catalog.auth_id").String() != gjson.Get(wire, "auth.id").String() {
			t.Fatalf("incorrect selected model or catalog binding: %s", wire)
		}
		selection := fusionFixtureEvent(t, upstreamCalls, "High plan")
		if selection.path != "/model/fusion" || gjson.Get(selection.body, "fusion_mode").String() != "hydrafusion" ||
			gjson.Get(selection.body, "plan_version").Raw != `"2"` {
			t.Fatalf("unexpected selection request %s %s", selection.path, selection.body)
		}
		for _, model := range []string{"phase-draft", "phase-review", "phase-final"} {
			call := fusionFixtureEvent(t, upstreamCalls, model)
			if gjson.Get(call.body, "model").String() != model || call.token != selection.token || call.grant != "fixture-plan" {
				t.Fatalf("phase %s did not use its plan and account: %+v", model, call)
			}
		}
		readCharges := func() cluster.BillingChargeResult {
			t.Helper()
			charges, errCharges := repo.ListBillingCharges(ctx, cluster.BillingChargeQuery{UserID: &userID, Limit: 64})
			if errCharges != nil {
				t.Fatal(errCharges)
			}
			return charges
		}
		ids := make(map[string]bool)
		phases := make(map[string]string)
		primary := 0
		for range 3 {
			payload := fusionFixtureEvent(t, usageByCPA, "phase usage")
			executionID, model := gjson.Get(payload, "execution_id").String(), gjson.Get(payload, "model").String()
			if executionID == "" || ids[executionID] || gjson.Get(payload, "alias").String() != fusionAlias ||
				gjson.Get(payload, "home_selection.model").String() != fusionAlias || gjson.Get(payload, "home_selection.result_model").String() != fusionHigh {
				t.Fatalf("phase attribution = %s", payload)
			}
			ids[executionID] = true
			phases[model] = payload
			if !gjson.Get(payload, "home_selection.additional").Bool() {
				primary++
				if model != "copilot/phase-final" {
					t.Errorf("primary model = %s", model)
				}
			}
		}
		if len(phases) != 3 || primary != 1 {
			t.Fatalf("records=%d primary=%d", len(phases), primary)
		}
		charges := readCharges()
		found := 0
		for _, charge := range charges.Records {
			if charge.OriginalModel != fusionAlias {
				continue
			}
			model := strings.TrimPrefix(charge.Model, "copilot/")
			want := prices[model] * 12 / 1_000_000
			if want == 0 || math.Abs(charge.Amount-want) > 1e-10 || charge.InputTokens != 10 || charge.OutputTokens != 2 {
				t.Errorf("cost for %s = %+v, want %g", model, charge, want)
			}
			found++
		}
		if found != 3 {
			t.Fatalf("matched %d phase charges", found)
		}
		usageEnv := dispatch.Env{Runtime: rt, NodeID: fixture.pair.Leaf.Subject.CommonName, ClientIP: "127.0.0.1",
			ConnectionLifetime: cluster.ConnectionLifetime{Controlled: true}}
		for _, payload := range phases {
			reply := realHandlers.Execute(ctx, usageEnv, []string{"LPUSH", "usage", payload})
			if reply.Kind != dispatch.ReplyKindInteger {
				t.Fatalf("usage redelivery failed: %+v", reply)
			}
		}
		if after := readCharges(); after.Total != charges.Total {
			t.Fatalf("redelivery made %d new charges", after.Total-charges.Total)
		}
		creditsAfter, errAfter := repo.GetUser(ctx, userID)
		if errAfter != nil {
			t.Fatal(errAfter)
		}
		// Deliver the same phase records as a retained dispatch to exercise weighted compensation.
		manager := rt.CoreManager()
		manager.SetSelector(&coreauth.WeightedRoundRobinSelector{})
		defer manager.SetSelector(&coreauth.RoundRobinSelector{})
		for _, payload := range phases {
			reused, errSet := sjson.Set(payload, "home_selection.reused", true)
			if errSet != nil {
				t.Fatal(errSet)
			}
			authIndex := gjson.Get(payload, "auth_index").String()
			eventID := usageEnv.NodeID + "\x00" + gjson.Get(payload, "execution_id").String()
			if !manager.CanAccountReusedSelection(ctx, fusionAlias, authIndex, "", eventID) {
				t.Fatalf("phase was not eligible for a reuse charge: %s", payload)
			}
			for range 2 {
				reply := realHandlers.Execute(ctx, usageEnv, []string{"LPUSH", "usage", reused})
				if reply.Kind != dispatch.ReplyKindInteger {
					t.Fatalf("reused usage delivery failed: %+v", reply)
				}
			}
			additional := gjson.Get(payload, "home_selection.additional").Bool()
			if pending := manager.CanAccountReusedSelection(ctx, fusionAlias, authIndex, "", eventID); pending != additional {
				t.Errorf("weighted compensation for additional=%t, pending=%t", additional, pending)
			}
		}
		creditsReplayed, errReplay := repo.GetUser(ctx, userID)
		if errReplay != nil {
			t.Fatal(errReplay)
		}
		if creditsReplayed.Credits != creditsAfter.Credits || readCharges().Total != charges.Total {
			t.Fatal("usage replay changed the user's balance or billed phase count")
		}
	})
	t.Run("repair repeats an answered draft action", func(t *testing.T) {
		const path = "/v1/chat/completions"
		const prompt = `{"role":"user","content":"reuse inventory result"}`
		const payload = `{"model":%q,"messages":[%s],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
		status, first := request(path, fusionAnyKey, t.Name(), fmt.Sprintf(payload, fusionAlias, prompt))
		msg := gjson.Get(first, "choices.0.message")
		if status != http.StatusOK || msg.Get("tool_calls.0.id").String() != "draft-lookup" {
			t.Fatalf("draft tool call: HTTP %d %s", status, first)
		}
		dispatch := fusionFixtureEvent(t, dispatches, "initial dispatch")
		owner := gjson.Get(dispatch.reply, "auth.id").String()
		fusionFixtureEvent(t, upstreamCalls, "plan")
		fusionFixtureEvent(t, upstreamCalls, "draft tool call")
		fusionFixtureEvent(t, usageByCPA, "draft tool usage")
		history := prompt + "," + msg.Raw + `,{"role":"tool","tool_call_id":"draft-lookup","content":"42"}`
		status, answer := request(path, fusionAnyKey, t.Name(), fmt.Sprintf(payload, fusionHigh, history))
		if status != http.StatusOK || gjson.Get(answer, "choices.0.message.content").String() != "phase-draft answer" || gjson.Get(answer, "choices.0.message.tool_calls").Exists() {
			t.Fatalf("fallback: HTTP %d %s", status, answer)
		}
		pinned := fusionFixtureEvent(t, dispatches, "tool result dispatch")
		if owner == "" || gjson.Get(pinned.request, "pinned_auth_id").String() != owner || gjson.Get(pinned.reply, "auth.id").String() != owner {
			t.Fatal("tool result changed accounts")
		}
		additional := map[string]bool{"copilot/phase-draft": false, "copilot/phase-review": true, "copilot/phase-final": true}
		seen := make(map[string]bool)
		for range 3 {
			fusionFixtureEvent(t, upstreamCalls, "phase inference")
			record := gjson.Parse(fusionFixtureEvent(t, usageByCPA, "phase usage"))
			model, id := record.Get("model").String(), record.Get("execution_id").String()
			want, ok := additional[model]
			if !ok || id == "" || seen[id] || record.Get("home_selection.additional").Bool() != want || record.Get("failed").Bool() ||
				record.Get("alias").String() != fusionHigh || record.Get("tokens.total_tokens").Int() != 12 {
				t.Errorf("wrong usage for %s: id=%q additional=%t tokens=%d", model, id, record.Get("home_selection.additional").Bool(), record.Get("tokens.total_tokens").Int())
			}
			delete(additional, model)
			seen[id] = true
		}
	})
	t.Run("pinned tool results and previous response", func(t *testing.T) {
		const path = "/v1/responses"
		for _, tc := range []struct {
			name, initialModel, followModel string
			stream, previous                bool
		}{
			{"public tool result", fusionHigh, fusionHigh, false, false},
			{"alias streamed tool result", fusionAlias, fusionAlias, true, false},
			{"alias previous response", fusionAlias, fusionAlias, false, true},
			{"public to alias tool result", fusionHigh, fusionAlias, false, false},
			{"alias to public tool result", fusionAlias, fusionHigh, true, false},
			{"public to alias previous response", fusionHigh, fusionAlias, false, true},
			{"alias to public previous response", fusionAlias, fusionHigh, true, true},
			{"public to plain alias tool result", fusionHigh, fusionPlainAlias, true, false},
			{"plain alias to public tool result", fusionPlainAlias, fusionHigh, false, false},
			{"public to plain alias previous response", fusionHigh, fusionPlainAlias, true, true},
			{"plain alias to public previous response", fusionPlainAlias, fusionHigh, false, true},
			{"public to literal alias tool result", fusionHigh, fusionLiteralHigh, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prompt := "start a tool"
				if tc.previous {
					prompt = "start a reference"
				}
				input := fmt.Sprintf(`{"role":"user","content":%q}`, prompt)
				const tools = `[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`
				status, body := request(path, fusionAnyKey, tc.name, fmt.Sprintf(`{"model":%q,"input":[%s],"tools":%s}`, tc.initialModel, input, tools))
				if status != http.StatusOK {
					t.Fatalf("initial response HTTP %d %s", status, body)
				}
				dispatch := fusionFixtureEvent(t, dispatches, "initial tool dispatch")
				owner := gjson.Get(dispatch.reply, "auth.id").String()
				first := fusionFixtureEvent(t, upstreamCalls, "tool routing selection")
				inference := fusionFixtureEvent(t, upstreamCalls, "tool inference")
				if owner == "" || owner != accountIDs[first.token] || inference.token != first.token || inference.path != "/responses" || first.path != "/model/fusion" {
					t.Fatalf("wrong opening phase: %+v, %+v", first, inference)
				}
				fusionFixtureEvent(t, usageByCPA, "initial tool usage")
				var follow string
				if tc.previous {
					if gjson.Get(body, "id").String() != "resp_reference" {
						t.Fatalf("initial reference: %s", body)
					}
					follow = fmt.Sprintf(`{"model":%q,"stream":%t,"previous_response_id":"resp_reference","input":"follow previous"}`, tc.followModel, tc.stream)
				} else {
					call := gjson.Get(body, "output.0")
					if call.Get("call_id").String() != "call_fixture" {
						t.Fatalf("initial tool: %s", body)
					}
					follow = fmt.Sprintf(`{"model":%q,"stream":%t,"input":[%s,%s,{"type":"function_call_output","call_id":"call_fixture","output":"fixture-result"}],"tools":%s}`, tc.followModel, tc.stream, input, call.Raw, tools)
				}
				// Observe the other account followed by the owner on this route.
				// Its next unpinned round-robin dispatch would pick the other account.
				var last, nextUnpinned string
				for range 3 {
					status, control := chat(tc.followModel, "unpinned turn", fusionAnyKey)
					if status != http.StatusOK {
						t.Fatalf("round-robin control HTTP %d %s", status, control)
					}
					wire := fusionFixtureEvent(t, dispatches, "round-robin control")
					selected := gjson.Get(wire.reply, "auth.id").String()
					plan := fusionFixtureEvent(t, upstreamCalls, "unpinned plan")
					call := fusionFixtureEvent(t, upstreamCalls, "unpinned inference")
					fusionFixtureEvent(t, usageByCPA, "unpinned usage")
					if gjson.Get(wire.request, "pinned_auth_id").Exists() ||
						selected == "" || selected == last || accountIDs[plan.token] != selected || call.token != plan.token {
						t.Fatalf("round-robin control HTTP %d, previous=%q, selected=%q", status, last, selected)
					}
					if last != "" && selected == owner {
						nextUnpinned = last
						break
					}
					last = selected
				}
				if nextUnpinned == "" {
					t.Fatal("round-robin did not rotate from the other account to the owner")
				}
				status, answer := request(path, fusionAnyKey, tc.name, follow)
				pinned := fusionFixtureEvent(t, dispatches, "pinned dispatch")
				pin, selected := gjson.Get(pinned.request, "pinned_auth_id").String(), gjson.Get(pinned.reply, "auth.id").String()
				if pin != owner || selected != owner || status != http.StatusOK || !strings.Contains(answer, "responses answer") {
					t.Fatalf("continuation HTTP %d, owner=%q, pin=%q, selected=%q: %s", status, owner, pin, selected, answer)
				}
				t.Logf("next unpinned=%s, original=%s, RPOP pin=%s, selected=%s", nextUnpinned, owner, pin, selected)
				if tc.previous {
					replanned := fusionFixtureEvent(t, upstreamCalls, "referenced user's next plan")
					if replanned.token != first.token || replanned.path != "/model/fusion" {
						t.Fatalf("previous response selected another account: %+v", replanned)
					}
				}
				continued := fusionFixtureEvent(t, upstreamCalls, "continued inference")
				if continued.token != first.token || continued.path != "/responses" || continued.grant != "fixture-plan" {
					t.Fatalf("continuation selected another route: %+v", continued)
				}
				fusionFixtureEvent(t, usageByCPA, "continued usage")
				if !tc.previous {
					status, replayed := request(path, fusionAnyKey, tc.name, follow)
					retry := fusionFixtureEvent(t, dispatches, "retry dispatch")
					if status != http.StatusOK || replayed != answer || len(upstreamCalls) != 0 ||
						gjson.Get(retry.request, "pinned_auth_id").String() != owner || gjson.Get(retry.reply, "auth.id").String() != owner {
						t.Fatalf("tool retry HTTP %d, identical=%t, upstream=%d", status, replayed == answer, len(upstreamCalls))
					}
				}
				for _, isolated := range []struct{ key, session, model string }{
					{fusionOtherKey, tc.name, tc.followModel},
					{fusionAnyKey, tc.name + "-other", tc.followModel},
					{fusionAnyKey, tc.name, fusionMaxAlias},
					{fusionAnyKey, tc.name, fusionLiteralMax},
				} {
					payload, errModel := sjson.Set(follow, "model", isolated.model)
					if errModel != nil {
						t.Fatal(errModel)
					}
					status, other := request(path, isolated.key, isolated.session, payload)
					wire := fusionFixtureEvent(t, dispatches, "isolated continuation")
					if status != http.StatusBadRequest || gjson.Get(wire.request, "pinned_auth_id").Exists() || len(upstreamCalls) != 0 {
						t.Fatalf("isolated continuation to %q HTTP %d %s", isolated.model, status, other)
					}
				}
			})
		}
	})
	t.Run("phase failures and quota attribution", func(t *testing.T) {
		for _, tc := range []struct {
			prompt, model, key, token string
			status, phases, feedback  int
		}{
			{"keep draft", fusionMax, fusionBKey, fusionAPITokenB, 200, 2, 502},
			{"judge exhausted", fusionMax, fusionBKey, fusionAPITokenB, 200, 2, 429},
			{"route exhausted", fusionHigh, fusionAKey, fusionAPITokenA, 429, 0, 429},
		} {
			t.Run(tc.prompt, func(t *testing.T) {
				authID := accountIDs[tc.token]
				before, _ := rt.CoreManager().GetByID(authID)
				status, response := chat(tc.model, tc.prompt, tc.key)
				if status != tc.status || (status == 200 && !strings.Contains(response, "phase-draft answer")) {
					t.Fatalf("HTTP %d %s, want %d", status, response, tc.status)
				}
				fusionFixtureEvent(t, dispatches, "failure dispatch")
				for range tc.phases + 1 {
					fusionFixtureEvent(t, upstreamCalls, "failure upstream action")
				}
				successCount, failureCount := 0, 0
				for range max(1, tc.phases) {
					payload := fusionFixtureEvent(t, usageByCPA, "phase outcome")
					if gjson.Get(payload, "auth_id").String() != authID || gjson.Get(payload, "home_selection.result_model").String() != tc.model {
						t.Fatalf("outcome attribution = %s", payload)
					}
					additional := gjson.Get(payload, "home_selection.additional").Bool()
					if gjson.Get(payload, "failed").Bool() {
						failureCount++
						if gjson.Get(payload, "fail.status_code").Int() != int64(tc.feedback) || additional != (tc.phases != 0) {
							t.Errorf("phase failure = %s", payload)
						}
					} else {
						successCount++
						if additional || gjson.Get(payload, "model").String() != "copilot/phase-draft" {
							t.Errorf("draft outcome = %s", payload)
						}
					}
				}
				after, _ := rt.CoreManager().GetByID(authID)
				logicalFailed := int64(1)
				if tc.status == http.StatusOK {
					logicalFailed = 0
				}
				if successCount+failureCount != max(1, tc.phases) || failureCount != 1 ||
					after.Success-before.Success != 1-logicalFailed || after.Failed-before.Failed != logicalFailed {
					t.Fatalf("unexpected logical outcome counters for %q", tc.prompt)
				}
				state := after.ModelStates[tc.model]
				if exceeded := state != nil && state.Quota.Exceeded; exceeded != (tc.feedback == http.StatusTooManyRequests) ||
					after.ModelStates["copilot/phase-review"] != nil {
					t.Errorf("health feedback did not target %s: state=%+v", tc.model, state)
				}
			})
		}
	})
}

func awaitFusionFixture(t *testing.T, ready func() bool, description string) {
	t.Helper()
	deadline := time.After(12 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatalf("timed out waiting for %s", description)
		}
	}
}

func fusionFixtureEvent[T any](t *testing.T, events <-chan T, description string) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(6 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
		var zero T
		return zero
	}
}
