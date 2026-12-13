package synthesizer

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// FileSynthesizer generates Auth entries from OAuth JSON files.
// It handles file-based authentication.
type FileSynthesizer struct{}

// NewFileSynthesizer creates a new FileSynthesizer instance.
func NewFileSynthesizer() *FileSynthesizer {
	return &FileSynthesizer{}
}

// Synthesize generates Auth entries from auth files in the auth directory.
func (s *FileSynthesizer) Synthesize(ctx *SynthesisContext) ([]*coreauth.Auth, error) {
	out := make([]*coreauth.Auth, 0, 16)
	if ctx == nil || ctx.AuthDir == "" {
		return out, nil
	}

	entries, err := os.ReadDir(ctx.AuthDir)
	if err != nil {
		// Not an error if directory doesn't exist
		return out, nil
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".json") {
			continue
		}
		full := filepath.Join(ctx.AuthDir, name)
		data, errRead := os.ReadFile(full)
		if errRead != nil || len(data) == 0 {
			continue
		}
		auths, errSynthesize := synthesizeFileAuths(ctx, full, data)
		if errSynthesize != nil {
			if len(auths) == 0 {
				log.WithError(errSynthesize).Warnf("skipping auth file %s", name)
				continue
			}
			log.WithError(errSynthesize).Warnf("ignoring invalid excluded models in auth file %s", name)
		}
		if len(auths) == 0 {
			continue
		}
		out = append(out, auths...)
	}
	return out, nil
}

// SynthesizeAuthFile generates Auth entries for one auth JSON file payload.
// Unsupported payloads yield no auths and a nil error; a recognized credential
// with an invalid excluded_models field returns the auths built with the valid
// rules together with an error naming the file.
func SynthesizeAuthFile(ctx *SynthesisContext, fullPath string, data []byte) ([]*coreauth.Auth, error) {
	return synthesizeFileAuths(ctx, fullPath, data)
}

// synthesizeFileAuths handles a synthesize file auths.
func synthesizeFileAuths(ctx *SynthesisContext, fullPath string, data []byte) ([]*coreauth.Auth, error) {
	if ctx == nil || len(data) == 0 {
		return nil, nil
	}
	now := ctx.Now
	var metadata map[string]any
	if errUnmarshal := json.Unmarshal(data, &metadata); errUnmarshal != nil {
		return nil, nil
	}
	sdk.NormalizeCredentialMetadata(metadata)
	if errWeight := sdk.ValidateAuthWeight(&sdk.Auth{Metadata: metadata}); errWeight != nil {
		return nil, fmt.Errorf("invalid weight in %s: %w", filepath.Base(fullPath), errWeight)
	}
	provider, pluginRequired := sdkauth.OAuthFileProvider(metadata)
	if ctx.PluginAuthParser != nil {
		auths, handled, errParse := parsePluginFileAuths(ctx.PluginAuthParser, pluginapi.AuthParseRequest{
			Provider: provider,
			Path:     fullPath,
			FileName: filepath.Base(fullPath),
			RawJSON:  data,
		})
		if errParse != nil {
			return nil, fmt.Errorf("parse plugin auth file %s: %w", fullPath, errParse)
		}
		if handled {
			auths = compactPluginAuths(auths)
			if len(auths) == 0 {
				return nil, nil
			}
			if ctx.ClusterMode && len(auths) > 1 {
				return nil, fmt.Errorf("multi-credential plugin auth file %s is not supported in cluster mode (%d credentials)", filepath.Base(fullPath), len(auths))
			}
			perAccountExcluded, errExcluded := ExtractExcludedModelsFromMetadata(metadata)
			if errExcluded != nil {
				errExcluded = fmt.Errorf("auth file %s: %w", fullPath, errExcluded)
			}
			for _, auth := range auths {
				auth.CreatedAt = now
				auth.UpdatedAt = now
				auth.Metadata = maps.Clone(auth.Metadata)
				auth.Attributes = maps.Clone(auth.Attributes)
				if auth.Attributes == nil {
					auth.Attributes = make(map[string]string)
				}
				auth.Attributes["path"] = fullPath
				auth.Attributes["source"] = fullPath
				auth.Attributes[coreauth.AttributePluginAuth] = "true"
				if errMetadata := auth.ApplyOAuthFileMetadata(metadata, true); errMetadata != nil {
					return nil, fmt.Errorf("invalid plugin auth metadata in %s: %w", filepath.Base(fullPath), errMetadata)
				}
				if len(auths) == 1 {
					// A cluster row must round-trip fields the plugin did not consume.
					if auth.Metadata == nil {
						auth.Metadata = make(map[string]any, len(metadata))
					}
					for key, value := range metadata {
						if _, exists := auth.Metadata[key]; !exists {
							auth.Metadata[key] = value
						}
					}
				}
				ApplyAuthExcludedModelsMeta(auth, perAccountExcluded, resolveSynthesizedFileAuthKind(auth))
				applyClusterUUID(ctx, auth)
			}
			return auths, errExcluded
		}
	}
	if provider == "" || pluginRequired {
		return nil, nil
	}
	if provider == "kimi" || provider == "kimi-ai" || provider == "kimi.ai" || provider == "kimi.com" {
		if sdkauth.KimiCredentialDomain(provider, nil, metadata) == sdkauth.KimiAIDomain {
			provider = "kimi-ai"
		} else {
			provider = "kimi"
		}
	}
	label := provider
	if provider == "copilot" {
		delete(metadata, "copilot_catalog")
		delete(metadata, "supported_endpoints")
		if username, _ := metadata["username"].(string); username != "" {
			label = username
		}
	}
	if email, _ := metadata["email"].(string); email != "" {
		label = email
	}
	// Use relative path under authDir as ID to stay consistent with the file-based token store.
	id := fullPath
	if strings.TrimSpace(ctx.AuthDir) != "" {
		if rel, errRel := filepath.Rel(ctx.AuthDir, fullPath); errRel == nil && rel != "" {
			id = rel
		}
	}
	if runtime.GOOS == "windows" {
		id = strings.ToLower(id)
	}

	// Read per-account excluded models from the OAuth JSON file.
	perAccountExcluded, errExcluded := ExtractExcludedModelsFromMetadata(metadata)
	if errExcluded != nil {
		errExcluded = fmt.Errorf("auth file %s: %w", fullPath, errExcluded)
	}

	a := &coreauth.Auth{
		ID:       id,
		Provider: provider,
		Label:    label,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"source": fullPath,
			"path":   fullPath,
		},
		Metadata:  metadata,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if errMetadata := a.ApplyOAuthFileMetadata(metadata, false); errMetadata != nil {
		return nil, fmt.Errorf("invalid auth metadata in %s: %w", filepath.Base(fullPath), errMetadata)
	}
	// Read using_api from auth file.
	if rawUsingAPI, ok := metadata["using_api"]; ok {
		switch v := rawUsingAPI.(type) {
		case bool:
			a.Attributes["using_api"] = strconv.FormatBool(v)
		case string:
			if parsed, errParse := strconv.ParseBool(strings.TrimSpace(v)); errParse == nil {
				a.Attributes["using_api"] = strconv.FormatBool(parsed)
			}
		}
	}
	ApplyAuthExcludedModelsMeta(a, perAccountExcluded, resolveSynthesizedFileAuthKind(a))
	applyClusterUUID(ctx, a)
	return []*coreauth.Auth{a}, errExcluded
}

func resolveSynthesizedFileAuthKind(auth *coreauth.Auth) string {
	return sdk.ResolveFileAuthKind(&sdk.Auth{Provider: auth.Provider, Attributes: auth.Attributes, Metadata: auth.Metadata})
}

func parsePluginFileAuths(parser PluginAuthParser, req pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
	if parser == nil {
		return nil, false, nil
	}
	if multiParser, ok := parser.(PluginMultiAuthParser); ok {
		return multiParser.ParseAuths(context.Background(), req)
	}
	auth, handled, errParse := parser.ParseAuth(context.Background(), req)
	if errParse != nil || !handled || auth == nil {
		return nil, handled, errParse
	}
	return []*coreauth.Auth{auth}, true, nil
}

func compactPluginAuths(auths []*coreauth.Auth) []*coreauth.Auth {
	if len(auths) == 0 {
		return nil
	}
	out := auths[:0]
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		out = append(out, auth)
	}
	return out
}

// ExtractExcludedModelsFromMetadata reads per-account excluded models from the OAuth JSON metadata.
// Supports both "excluded_models" and "excluded-models" keys. The value must be a string array;
// a single string is also accepted for older hand-written files and is split on commas, because
// model IDs never contain commas. Any other type, or a non-string array element, is an error.
// For non-string elements the valid string entries are still returned with the error, so
// lenient readers can keep the usable rules while strict writers reject the value.
func ExtractExcludedModelsFromMetadata(metadata map[string]any) ([]string, error) {
	return sdkauth.ExtractExcludedModelsFromMetadata(metadata)
}
