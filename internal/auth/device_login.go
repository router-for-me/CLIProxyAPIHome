package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// DeviceLogin keeps the SDK client and its per-login device identity together
// until the host has registered the session and can start polling.
type DeviceLogin struct {
	URL, UserCode string
	DeviceCode    string `json:"-"`
	ExpiresIn     int
	Complete      func(context.Context) (*coreauth.Auth, error) `json:"-"`
}

// BeginDeviceLogin normalizes the SDK device grants for both Home APIs.
// Kimi constructs its own client from cfg, including the per-login proxy.
func BeginDeviceLogin(ctx context.Context, cfg *config.Config, provider string, client *http.Client) (*DeviceLogin, error) {
	var login DeviceLogin
	var completeURI, verificationURI string
	switch provider {
	case "kimi", "kimi-ai":
		domain := grants.KimiDefaultDomain
		if provider == "kimi-ai" {
			domain = grants.KimiAIDomain
		}
		service := grants.NewKimiLogin(cfg, domain)
		device, errStart := service.StartDeviceFlow(ctx)
		if errStart != nil {
			return nil, errStart
		}
		login.DeviceCode, login.UserCode = device.DeviceCode, device.UserCode
		completeURI, verificationURI, login.ExpiresIn = device.VerificationURIComplete, device.VerificationURI, device.ExpiresIn
		login.Complete = func(poll context.Context) (*coreauth.Auth, error) {
			return grants.CompleteKimiDeviceLogin(poll, service, device, provider, domain)
		}
	case "meta":
		service := grants.NewMetaLogin(cfg)
		if client != nil {
			service.SetHTTPClient(client)
		}
		device, errStart := service.StartDeviceFlow(ctx)
		if errStart != nil {
			return nil, errStart
		}
		login.DeviceCode, login.UserCode = device.DeviceCode, device.UserCode
		completeURI, verificationURI, login.ExpiresIn = device.VerificationURIComplete, device.VerificationURI, device.ExpiresIn
		login.Complete = func(poll context.Context) (*coreauth.Auth, error) {
			return grants.CompleteMetaDeviceLogin(poll, service, device)
		}
	case "copilot":
		device, errStart := copilot.StartDeviceFlow(ctx, client)
		if errStart != nil {
			return nil, errStart
		}
		login.DeviceCode, login.UserCode = device.DeviceCode, device.UserCode
		verificationURI, login.ExpiresIn = device.VerificationURI, device.ExpiresIn
		login.Complete = func(poll context.Context) (*coreauth.Auth, error) {
			return grants.CompleteCopilotDeviceLogin(poll, client, device)
		}
	default:
		return nil, errors.New("unsupported device login provider")
	}
	if strings.TrimSpace(login.DeviceCode) == "" {
		return nil, errors.New("device flow missing device code")
	}
	var errView error
	login.URL, login.UserCode, errView = deviceFlowAuthView(provider, completeURI, verificationURI, login.UserCode)
	if errView != nil {
		return nil, errView
	}
	return &login, nil
}

func deviceFlowAuthView(provider, completeURI, verificationURI, userCode string) (string, string, error) {
	code := strings.TrimSpace(userCode)
	if target := strings.TrimSpace(completeURI); target != "" {
		return target, code, nil
	}
	// Kimi can embed the code in verification_uri without sending a separate user_code.
	if target := strings.TrimSpace(verificationURI); target != "" && (code != "" || provider == "kimi" || provider == "kimi-ai") {
		return target, code, nil
	}
	return "", "", errors.New("device flow missing verification target")
}
