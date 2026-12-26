package respserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
)

type fusionCPAProcessConfig struct {
	Port, HomePort int
	Models         cpacfg.ModelCatalogs
	CA, Cert, Key  string
	Upstream       string
}

const fusionCPAProcessEnv = "CLI_PROXY_FUSION_TEST_CPA"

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

// Each CPA needs its own process because the SDK's global usage dispatcher
// cannot restart after shutdown, including when go test repeats a fixture.
func (f fusionHomeFixture) startCPA(t *testing.T, client *http.Client, certFile, keyFile string) (string, func()) {
	t.Helper()
	cfg := fusionCPAProcessConfig{
		Port: fusionCPAPort(t), HomePort: f.cpaConfig.Home.Port, Models: f.cpaConfig.Models,
		CA: f.cpaConfig.Home.TLS.CACert, Cert: certFile, Key: keyFile, Upstream: f.upstream.String(),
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
	cmd.Dir = t.TempDir()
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
				t.Errorf("CPA %d exited: %v\n%s", cfg.Port, errWait, output.String())
			}
		// Service.Run allows 30 seconds for SDK shutdown.
		case <-time.After(35 * time.Second):
			if errKill := cmd.Process.Kill(); errKill != nil && !errors.Is(errKill, os.ErrProcessDone) {
				t.Error(errKill)
			}
			<-done
			t.Errorf("CPA %d failed to stop\n%s", cfg.Port, output.String())
		}
	})
	t.Cleanup(stop)
	address := fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	awaitFusionFixture(t, func() bool {
		response, err := fusionHTTPRequest(t.Context(), client, address, "/v1/models", fusionAnyKey, "", "")
		return err == nil && response.status == http.StatusOK && strings.Contains(response.body, fusionMax)
	}, "CPA process and its Home subscription")
	return address, stop
}

func TestCopilotFusionCPAProcess(t *testing.T) {
	raw := os.Getenv(fusionCPAProcessEnv)
	if raw == "" {
		t.Skip("started by the Fusion fixture")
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

type fusionHTTPResponse struct {
	status int
	body   string
}

func fusionHTTPRequest(ctx context.Context, client *http.Client, address, path, key, session, body string) (fusionHTTPResponse, error) {
	method := http.MethodPost
	if body == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, address+path, strings.NewReader(body))
	if err != nil {
		return fusionHTTPResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	if session != "" {
		req.Header.Set("X-Client-Session-ID", session)
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		return fusionHTTPResponse{}, errDo
	}
	raw, errRead := io.ReadAll(resp.Body)
	errClose := resp.Body.Close()
	return fusionHTTPResponse{status: resp.StatusCode, body: string(raw)}, errors.Join(errRead, errClose)
}
