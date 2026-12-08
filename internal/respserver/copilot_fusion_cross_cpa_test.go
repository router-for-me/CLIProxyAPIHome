//go:build cpadev

package respserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	cpaauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cpacfg "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

type fusionCPAProcessConfig struct {
	Port, HomePort int
	Models         cpacfg.ModelCatalogs
	CA, Cert, Key  string
	Upstream       string
}

const fusionCPAProcessEnv = "CLI_PROXY_FUSION_TEST_CPA"

func (f fusionHomeFixture) startCPA(t *testing.T, client *http.Client, serial int64) (string, func()) {
	t.Helper()
	dir := t.TempDir()
	pub, key, errKey := ed25519.GenerateKey(rand.Reader)
	if errKey != nil {
		t.Fatal(errKey)
	}
	issuer := f.pair.Leaf
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: fmt.Sprintf("fusion-cpa-%d", serial)},
		NotBefore: issuer.NotBefore, NotAfter: issuer.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, errCert := x509.CreateCertificate(rand.Reader, template, issuer, pub, f.pair.PrivateKey)
	if errCert != nil {
		t.Fatal(errCert)
	}
	keyDER, errEncode := x509.MarshalPKCS8PrivateKey(key)
	if errEncode != nil {
		t.Fatal(errEncode)
	}
	cfg := fusionCPAProcessConfig{
		Port: fusionCPAPort(t), HomePort: f.cpaConfig.Home.Port, Models: f.cpaConfig.Models,
		CA: f.cpaConfig.Home.TLS.CACert, Cert: filepath.Join(dir, "client.pem"), Key: filepath.Join(dir, "client-key.pem"),
		Upstream: f.upstream.String(),
	}
	for file, block := range map[string]*pem.Block{cfg.Cert: {Type: "CERTIFICATE", Bytes: der}, cfg.Key: {Type: "PRIVATE KEY", Bytes: keyDER}} {
		if errWrite := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	settings, errMarshal := json.Marshal(cfg)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	exe, errExe := os.Executable()
	if errExe != nil {
		t.Fatal(errExe)
	}
	cmd := exec.Command(exe, "-test.run=^TestCopilotFusionCPAProcess$", "-test.timeout=90s")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), fusionCPAProcessEnv+"="+string(settings))
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	input, errPipe := cmd.StdinPipe()
	if errPipe != nil {
		t.Fatal(errPipe)
	}
	if errStart := cmd.Start(); errStart != nil {
		t.Fatal(errStart)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stop := sync.OnceFunc(func() {
		if errClose := input.Close(); errClose != nil && !errors.Is(errClose, os.ErrClosed) {
			t.Error(errClose)
		}
		select {
		case errWait := <-done:
			if errWait != nil {
				t.Errorf("CPA %d exited: %v\n%s", serial, errWait, output.String())
			}
		case <-time.After(10 * time.Second):
			if errKill := cmd.Process.Kill(); errKill != nil && !errors.Is(errKill, os.ErrProcessDone) {
				t.Error(errKill)
			}
			<-done
			t.Errorf("CPA %d failed to stop\n%s", serial, output.String())
		}
	})
	t.Cleanup(stop)
	address := fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	awaitFusionFixture(t, func() bool {
		response, err := fusionCrossRequest(t.Context(), client, address, "/v1/models", fusionAnyKey, "", "")
		return err == nil && response.status == http.StatusOK && strings.Contains(response.body, fusionMax)
	}, "CPA process and its Home subscription")
	return address, stop
}

func TestCopilotFusionCPAProcess(t *testing.T) {
	raw := os.Getenv(fusionCPAProcessEnv)
	if raw == "" {
		t.Skip("started by the cross-CPA fixture")
	}
	var settings fusionCPAProcessConfig
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := &cpacfg.Config{Host: "127.0.0.1", Port: settings.Port, AuthDir: dir, Models: settings.Models}
	cfg.Home.Host, cfg.Home.Port, cfg.Home.Enabled = "127.0.0.1", settings.HomePort, true
	cfg.Home.DisableClusterDiscovery = true
	cfg.Home.TLS.Enable, cfg.Home.TLS.CACert = true, settings.CA
	cfg.Home.TLS.ClientCert, cfg.Home.TLS.ClientKey = settings.Cert, settings.Key
	upstream, errURL := url.Parse(settings.Upstream)
	if errURL != nil {
		t.Fatal(errURL)
	}
	manager := cpaauth.NewManager(nil, nil, nil)
	service, errBuild := cliproxy.NewBuilder().WithConfig(cfg).WithConfigPath(filepath.Join(dir, "cpa.yaml")).WithCoreAuthManager(manager).Build()
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	manager.SetRoundTripperProvider(fusionCPATransport{fusionTestTransport{upstream}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	if errRun := service.Run(ctx); errRun != nil && !errors.Is(errRun, context.Canceled) {
		t.Fatal(errRun)
	}
}

type fusionCrossResponse struct {
	status int
	body   string
}

func fusionCrossRequest(ctx context.Context, client *http.Client, address, path, key, session, body string) (fusionCrossResponse, error) {
	method := http.MethodPost
	if body == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, address+path, strings.NewReader(body))
	if err != nil {
		return fusionCrossResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-Client-Session-ID", session)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return fusionCrossResponse{}, errDo
	}
	raw, errRead := io.ReadAll(resp.Body)
	errClose := resp.Body.Close()
	return fusionCrossResponse{status: resp.StatusCode, body: string(raw)}, errors.Join(errRead, errClose)
}

func TestCopilotFusionAcrossCPAs(t *testing.T) {
	pauseRetry := make(chan struct{})
	release := sync.OnceFunc(func() { close(pauseRetry) })
	fixture := newFusionHomeFixture(t, pauseRetry)
	t.Cleanup(release)
	client := &http.Client{Timeout: 8 * time.Second}
	defer client.CloseIdleConnections()
	cpaA, stopA := fixture.startCPA(t, client, 2)
	fixtureT := t
	var cpaB string
	request := func(t *testing.T, address, path, key, session, body string, status int) string {
		t.Helper()
		response, err := fusionCrossRequest(t.Context(), client, address, path, key, session, body)
		if err != nil || response.status != status {
			t.Fatalf("HTTP %d, want %d, error=%v, body=%.1000s", response.status, status, err, response.body)
		}
		return response.body
	}
	assertPin := func(t *testing.T, owner string) {
		t.Helper()
		wire := fusionFixtureEvent(t, fixture.dispatches, "continuation dispatch")
		if pin, selected := gjson.Get(wire.request, "pinned_auth_id").String(), gjson.Get(wire.reply, "auth.id").String(); owner == "" || pin != owner || selected != owner {
			t.Fatalf("owner=%q, pin=%q, selected=%q", owner, pin, selected)
		}
	}
	assertTurn := func(t *testing.T, issued, received fusionUpstreamCall) {
		t.Helper()
		if received.path != issued.path || received.token != issued.token || issued.grant == "" || received.grant != issued.grant ||
			gjson.Get(received.body, "model").String() != gjson.Get(issued.body, "model").String() ||
			issued.session == "" || received.session != issued.session || issued.interaction == "" || received.interaction != issued.interaction ||
			issued.task == "" || received.task != issued.task {
			t.Fatal("continuation changed the upstream account, model, grant or turn identity")
		}
	}

	type responseCase struct {
		name, model, reference   string
		stream, full, stop, race bool
	}
	runResponse := func(t *testing.T, tc responseCase) {
		const path = "/v1/responses"
		const tools = `[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`
		prompt := fmt.Sprintf(`{"role":"user","content":%q}`, "cross "+tc.name)
		var history []string
		if tc.reference == "previous" {
			history = append(history, `{"role":"user","content":"filter this once"}`, `{"role":"user","content":"keep this item"}`)
		}
		if tc.full {
			for i := range 93 {
				role := "user"
				if i%2 != 0 {
					role = "assistant"
				}
				history = append(history, fmt.Sprintf(`{"role":%q,"content":%q}`, role, strings.Repeat("synthetic history ", 100)))
			}
		}
		history = append(history, prompt)
		format := func(items, previous string) string {
			return fmt.Sprintf(`{"model":%q,"stream":%t,"input":[%s],"tools":%s%s}`, tc.model, tc.stream, items, tools, previous)
		}
		body := request(t, cpaA, path, fusionAnyKey, tc.name, format(strings.Join(history, ","), ""), http.StatusOK)
		if tc.stream {
			for _, line := range strings.Split(body, "\n") {
				if value, found := strings.CutPrefix(line, "data: "); found && gjson.Get(value, "type").String() == "response.completed" {
					body = gjson.Get(value, "response").Raw
					break
				}
			}
		}
		callA, callB := gjson.Get(body, "output.0"), gjson.Get(body, "output.1")
		if callA.Get("call_id").String() != "call-cross-a" || callB.Get("call_id").String() != "call-cross-b" {
			t.Fatalf("opening tool calls were not delivered: %.1000s", body)
		}
		wire := fusionFixtureEvent(t, fixture.dispatches, "opening dispatch")
		owner := gjson.Get(wire.reply, "auth.id").String()
		plan := fusionFixtureEvent(t, fixture.upstreamCalls, "Fusion selection")
		issued := fusionFixtureEvent(t, fixture.upstreamCalls, "tool inference")
		fusionFixtureEvent(t, fixture.usageByCPA, "opening usage")
		if owner == "" || fixture.accountIDs[issued.token] != owner || issued.path != "/responses" || plan.path != "/model/fusion" ||
			gjson.Get(issued.body, "model").String() != "gpt-6-luna" {
			t.Fatal("opening dispatch did not use the selected account and model")
		}
		if tc.full {
			var sawOther, wouldPickOther bool
			for range 3 {
				request(t, cpaA, "/v1/chat/completions", fusionAnyKey, "", `{"model":"copilot/fusion-max","messages":[{"role":"user","content":"round-robin control"}]}`, http.StatusOK)
				control := fusionFixtureEvent(t, fixture.dispatches, "round-robin control")
				fusionFixtureEvent(t, fixture.upstreamCalls, "control selection")
				fusionFixtureEvent(t, fixture.upstreamCalls, "control inference")
				fusionFixtureEvent(t, fixture.usageByCPA, "control usage")
				controlOwner := gjson.Get(control.reply, "auth.id").String()
				if controlOwner == owner && sawOther {
					wouldPickOther = true
					break
				}
				sawOther = sawOther || controlOwner != owner
			}
			if !wouldPickOther {
				t.Fatal("fixture did not rotate from the other account back to the issuing account")
			}
			cpaB, _ = fixture.startCPA(fixtureT, client, 3)
		}
		var previous string
		switch tc.reference {
		case "previous":
			previous = fmt.Sprintf(`,"previous_response_id":%q`, gjson.Get(body, "id").String())
			history = nil
		case "item":
			for _, call := range []gjson.Result{callA, callB} {
				history = append(history, fmt.Sprintf(`{"type":"item_reference","id":%q}`, call.Get("id").String()))
			}
		default:
			history = append(history, callA.Raw, callB.Raw)
		}
		value := "fixture-result"
		if tc.race {
			value = "duplicate-result"
		}
		history = append(history,
			fmt.Sprintf(`{"type":"function_call_output","call_id":"call-cross-a","output":%q}`, value),
			`{"type":"function_call_output","call_id":"call-cross-b","output":"second-result"}`)
		follow := format(strings.Join(history, ","), previous)
		if tc.stop {
			stopA()
		}
		var upstream fusionUpstreamCall
		if tc.race {
			type outcome struct {
				fusionCrossResponse
				err error
			}
			replies := make(chan outcome, 2)
			submit := func(address string) {
				reply, err := fusionCrossRequest(t.Context(), client, address, path, fusionAnyKey, tc.name, follow)
				replies <- outcome{reply, err}
			}
			defer release()
			go submit(cpaB)
			assertPin(t, owner)
			upstream = fusionFixtureEvent(t, fixture.upstreamCalls, "in-flight tool result")
			go submit(cpaA)
			assertPin(t, owner)
			release()
			first := fusionFixtureEvent(t, replies, "first retry response")
			second := fusionFixtureEvent(t, replies, "second retry response")
			if first.err != nil || second.err != nil || first.status != http.StatusOK || second.status != http.StatusOK ||
				first.body != second.body || !strings.Contains(first.body, "responses answer") {
				t.Fatalf("concurrent retries HTTP %d and %d, identical=%t, errors=%v and %v", first.status, second.status, first.body == second.body, first.err, second.err)
			}
		} else {
			answer := request(t, cpaB, path, fusionAnyKey, tc.name, follow, http.StatusOK)
			if !strings.Contains(answer, "responses answer") {
				t.Fatalf("missing tool continuation answer: %.1000s", answer)
			}
			assertPin(t, owner)
			upstream = fusionFixtureEvent(t, fixture.upstreamCalls, "continued inference")
		}
		assertTurn(t, issued, upstream)
		input := gjson.Get(upstream.body, "input").Array()
		if len(input) < 5 || input[len(input)-4].Get("call_id").String() != "call-cross-a" ||
			input[len(input)-3].Get("call_id").String() != "call-cross-b" ||
			input[len(input)-2].Get("output").String() != value || input[len(input)-1].Get("output").String() != "second-result" ||
			gjson.Get(upstream.body, "previous_response_id").Exists() {
			t.Fatal("tool results did not arrive together with the issuing tool batch")
		}
		if tc.full && (len(input) != 98 || input[93].Get("content").String() != "cross cold startup") {
			t.Fatalf("full continuation input has %d items", len(input))
		}
		if tc.reference == "previous" && (len(input) != 6 ||
			input[0].Get("content").String() != "keep this item" || input[1].Get("content").String() != "cross previous") {
			t.Fatal("payload filtering did not run exactly once after replaying the stored prefix")
		}
		fusionFixtureEvent(t, fixture.usageByCPA, "continued usage")
		if len(fixture.upstreamCalls) != 0 {
			t.Fatal("continuation made an extra upstream request")
		}
		if tc.full {
			t.Run("Home KV unavailable for an alias", func(t *testing.T) {
				fixture.failFusionKV.Store(true)
				defer fixture.failFusionKV.Store(false)
				aliasBody := strings.Replace(follow, fusionMax, fusionMaxAlias, 1)
				outage := request(t, cpaB, path, fusionAnyKey, tc.name, aliasBody, http.StatusServiceUnavailable)
				fusionFixtureEvent(t, fixture.dispatches, "alias dispatch during KV outage")
				if !strings.Contains(outage, "continuation state is temporarily unavailable") || len(fixture.upstreamCalls) != 0 {
					t.Fatalf("KV outage was reported as %s", outage)
				}
			})
			request(t, cpaB, path, fusionOtherKey, tc.name, follow, http.StatusBadRequest)
			isolated := fusionFixtureEvent(t, fixture.dispatches, "other caller")
			if gjson.Get(isolated.request, "pinned_auth_id").Exists() || len(fixture.upstreamCalls) != 0 {
				t.Fatal("another caller resolved the tool turn")
			}
		}
	}
	for _, tc := range []responseCase{
		{name: "cold startup", model: fusionMax, full: true},
		{name: "previous", model: fusionMaxAlias, reference: "previous"},
		{name: "item reference", model: fusionMax, reference: "item", stream: true},
		{name: "parallel retry", model: fusionMaxAlias, stream: true, race: true},
	} {
		t.Run(tc.name, func(t *testing.T) { runResponse(t, tc) })
		if tc.full && cpaB == "" {
			t.Fatal("the second CPA did not start")
		}
	}
	t.Run("draft and repair", func(t *testing.T) {
		const path = "/v1/chat/completions"
		const session = "phase-continuation"
		format := func(history string) string {
			return `{"model":"friendly-fusion","messages":[` + history + `],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
		}
		prompt := `{"role":"user","content":"cross cascade"}`
		body := request(t, cpaA, path, fusionAnyKey, session, format(prompt), http.StatusOK)
		draft := gjson.Get(body, "choices.0.message")
		wire := fusionFixtureEvent(t, fixture.dispatches, "draft dispatch")
		owner := gjson.Get(wire.reply, "auth.id").String()
		fusionFixtureEvent(t, fixture.upstreamCalls, "cascade selection")
		issued := fusionFixtureEvent(t, fixture.upstreamCalls, "draft tool")
		fusionFixtureEvent(t, fixture.usageByCPA, "draft usage")
		if draft.Get("tool_calls.0.id").String() != "draft-cross-call" || strings.Contains(draft.Raw, "private draft text") {
			t.Fatalf("wrong public projection for the draft: %s", draft.Raw)
		}
		history := prompt + "," + draft.Raw + `,{"role":"tool","tool_call_id":"draft-cross-call","content":"draft-result"}`
		body = request(t, cpaB, path, fusionAnyKey, session, format(history), http.StatusOK)
		assertPin(t, owner)
		assertTurn(t, issued, fusionFixtureEvent(t, fixture.upstreamCalls, "resumed draft"))
		review := fusionFixtureEvent(t, fixture.upstreamCalls, "review")
		repair := fusionFixtureEvent(t, fixture.upstreamCalls, "repair tool")
		repairCall := gjson.Get(body, "choices.0.message")
		if gjson.Get(review.body, "model").String() != "phase-review" || gjson.Get(repair.body, "model").String() != "phase-final" ||
			repairCall.Get("tool_calls.0.id").String() != "repair-cross-call" {
			t.Fatal("continuation did not reach and expose the repair phase")
		}
		for range 3 {
			fusionFixtureEvent(t, fixture.usageByCPA, "cascade usage")
		}
		history += "," + repairCall.Raw + `,{"role":"tool","tool_call_id":"repair-cross-call","content":"repair-result"}`
		body = request(t, cpaA, path, fusionAnyKey, session, format(history), http.StatusOK)
		assertPin(t, owner)
		resumed := fusionFixtureEvent(t, fixture.upstreamCalls, "resumed repair")
		assertTurn(t, repair, resumed)
		handoff := func(call fusionUpstreamCall) string {
			for _, msg := range gjson.Get(call.body, "messages").Array() {
				if content := msg.Get("content").String(); strings.Contains(content, "<current_datetime>") {
					return content
				}
			}
			return ""
		}
		if handoff(repair) == "" || handoff(resumed) != handoff(repair) ||
			gjson.Get(resumed.body, `messages.#(tool_call_id=="draft-cross-call").content`).String() != "draft-result" {
			t.Error("resumed repair did not preserve its handoff and draft tool result")
		}
		fusionFixtureEvent(t, fixture.usageByCPA, "repair usage")
		if !strings.Contains(body, "phase-final answer") || len(fixture.upstreamCalls) != 0 {
			t.Fatal("repair was not resumed directly")
		}
	})
	t.Run("after stop", func(t *testing.T) {
		runResponse(t, responseCase{name: "after stop", model: fusionMax, stop: true})
	})
}
