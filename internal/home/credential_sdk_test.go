package home

import (
	"bytes"
	"testing"

	"github.com/MoeForge/moego/json"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

func TestCredentialSDKGoogleUltraDispatch(t *testing.T) {
	for _, source := range []string{
		"google-ultra: {client-id: fixture-id, client-secret: fixture-secret, client-version: fixture/1}\n",
		"config-version: 8\noauth:\n  providers:\n    google-ultra: {client-id: fixture-id, client-secret: fixture-secret, client-version: fixture/1}\n",
	} {
		wire, err := sanitizeConfigYAMLForDownstream([]byte(source))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(wire, []byte("fixture-id")) || bytes.Contains(wire, []byte("fixture-secret")) {
			t.Fatal("OAuth client credentials escaped the control plane")
		}
		cfg, errParse := sdkconfig.ParseConfigBytes(wire)
		if errParse != nil || cfg.GoogleUltra.ClientVersion != "fixture/1" {
			t.Fatalf("CPA lost client attribution: %v", errParse)
		}
	}
	source := &coreauth.Auth{Provider: "google-ultra", Metadata: map[string]any{
		"access_token": "usable", "refresh_token": "private", "dpop": map[string]any{"jwk": map[string]any{"d": "private"}},
		"token": map[string]any{"client_secret": "private", "access_token": "usable"},
	}}
	projected, err := SanitizeAuthForDownstream(source, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, errMarshal := json.Marshal(projected)
	if errMarshal != nil || bytes.Contains(data, []byte("private")) || projected.Metadata["access_token"] != "usable" {
		t.Fatal("incorrect execution projection")
	}
	if source.Metadata["refresh_token"] != "private" || source.Metadata["dpop"] == nil {
		t.Fatal("dispatch changed the stored grant")
	}
}
