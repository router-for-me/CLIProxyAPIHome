package synthesizer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

// StableIDGenerator generates stable, deterministic IDs for auth entries.
// It uses SHA256 hashing with collision handling via counters.
// It is not safe for concurrent use.
type StableIDGenerator struct {
	counters map[string]int
}

// NewStableIDGenerator creates a new StableIDGenerator instance.
func NewStableIDGenerator() *StableIDGenerator {
	return &StableIDGenerator{counters: make(map[string]int)}
}

// Next generates a stable ID based on the kind and parts.
// Returns the full ID (kind:hash) and the short hash portion.
func (g *StableIDGenerator) Next(kind string, parts ...string) (string, string) {
	// Keep validation before state changes so failures leave existing data intact.
	if g == nil {
		return kind + ":000000000000", "000000000000"
	}
	hasher := sha256.New()
	hasher.Write([]byte(kind))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		hasher.Write([]byte{0})
		hasher.Write([]byte(trimmed))
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	if len(digest) < 12 {
		digest = fmt.Sprintf("%012s", digest)
	}
	short := digest[:12]
	key := kind + ":" + short
	index := g.counters[key]
	g.counters[key] = index + 1
	if index > 0 {
		short = fmt.Sprintf("%s-%d", short, index)
	}
	return fmt.Sprintf("%s:%s", kind, short), short
}

// ApplyAuthExcludedModelsMeta delegates normalization and hashing to the SDK.
func ApplyAuthExcludedModelsMeta(auth *coreauth.Auth, perKey []string, authKind string) {
	if auth == nil {
		return
	}
	view := sdk.Auth{Attributes: auth.Attributes}
	grants.ApplyAuthExcludedModelsMeta(&view, perKey, authKind)
	auth.Attributes = view.Attributes
}

// SyncOAuthExcludedModelsAttributes rebuilds the excluded_models attributes of an OAuth auth
// from its metadata, dropping stale values first because ApplyAuthExcludedModelsMeta never clears them.
// Invalid rules are skipped and reported in the returned error, so strict callers can reject the
// update while lenient callers keep the attributes rebuilt from the valid rules.
func SyncOAuthExcludedModelsAttributes(auth *coreauth.Auth) error {
	if auth == nil {
		return nil
	}
	excluded, errExcluded := ExtractExcludedModelsFromMetadata(auth.Metadata)
	if auth.Attributes != nil {
		delete(auth.Attributes, "excluded_models")
		delete(auth.Attributes, "excluded_models_hash")
	}
	coreauth.ReconcileLegacyFileAuthKind(auth)
	ApplyAuthExcludedModelsMeta(auth, excluded, resolveSynthesizedFileAuthKind(auth))
	return errExcluded
}

// addConfigHeadersToAttrs adds header configuration to auth attributes.
// Headers are prefixed with "header:" in the attributes map.
func addConfigHeadersToAttrs(headers map[string]string, attrs map[string]string) {
	if len(headers) == 0 || attrs == nil {
		return
	}
	for hk, hv := range headers {
		key := strings.TrimSpace(hk)
		val := strings.TrimSpace(hv)
		if key == "" || val == "" {
			continue
		}
		attrs["header:"+key] = val
	}
}
