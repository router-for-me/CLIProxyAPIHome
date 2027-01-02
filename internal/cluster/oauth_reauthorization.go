package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const oauthBindingKey = "_home_reauthorization"

var ErrReauthorizationUnsupported = errors.New("credential does not support OAuth reauthorization")

// OAuthReauthorization is derived from the database, never from callback data.
// Only the ID, pool assignment and digest are persisted in the login session.
type OAuthReauthorization struct {
	Provider        string `json:"-"`
	AuthID          string `json:"-"`
	ProxyURL        string `json:"-"`
	proxyID         string
	digest          string
	alternateDigest string
	sdkTarget       grants.OAuthReauthorizationTarget
}

// MatchesReauthorizationProvider checks optional provider, domain and channel
// hints against the stored provider. Only Kimi uses domain aliases.
func MatchesReauthorizationProvider(stored, requested string, domainHints ...string) bool {
	if requested == "" {
		requested = stored
	}
	if stored == "kimi" || stored == "kimi-ai" {
		for _, domain := range domainHints {
			if strings.TrimSpace(domain) == "" {
				continue
			}
			normalized, valid := grants.NormalizeOAuthProviderWithDomain(requested, domain)
			if !valid || normalized != stored {
				return false
			}
			requested = normalized
		}
	}
	return requested == stored
}

// SupportsOAuthReauthorization describes login eligibility, independently of
// temporary proxy availability, disabled state and provider configuration.
func SupportsOAuthReauthorization(a *coreauth.Auth) bool {
	_, errTarget := reauthorizationTarget(a)
	return errTarget == nil
}

func reauthorizationTarget(a *coreauth.Auth) (grants.OAuthReauthorizationTarget, error) {
	if a == nil || a.IsPluginCredential() || strings.HasPrefix(a.Attributes["source"], "config:") {
		return grants.OAuthReauthorizationTarget{}, ErrReauthorizationUnsupported
	}
	view := a.OAuthCredential()
	policy := grants.OAuthRequireSameAccount
	if a.Provider == "kimi" || a.Provider == "kimi-ai" {
		// Standalone CPA permits same-domain device login without an account
		// ID. File compatibility does not itself exclude static credentials.
		if view.AuthKind() == sdk.AuthKindAPIKey || view.AuthSourceKind() == sdk.AuthSourceConfig {
			return grants.OAuthReauthorizationTarget{}, ErrReauthorizationUnsupported
		}
		policy = grants.OAuthFileCompatibility
	}
	target, errPrepare := grants.PrepareOAuthReauthorization(view, policy)
	if errPrepare != nil || (policy == grants.OAuthFileCompatibility && target.Provider != a.Provider) {
		return grants.OAuthReauthorizationTarget{}, ErrReauthorizationUnsupported
	}
	return target, nil
}

func prepareReauthorization(tx *gorm.DB, a *coreauth.Auth) (*OAuthReauthorization, error) {
	target, errPrepare := reauthorizationTarget(a)
	if errPrepare != nil {
		return nil, errPrepare
	}
	proxyURL := a.ProxyURL
	if a.OwnerUserID == nil && proxyURL == "" && a.PoolProxyID == "" {
		var errGlobal error
		proxyURL, errGlobal = globalProxyURL(tx)
		if errGlobal != nil {
			return nil, errGlobal
		}
	}
	proxy, errProxy := proxyutil.Parse(proxyURL)
	if errProxy != nil {
		return nil, ErrProxyUnavailable
	}
	// Bind only the grant and routing identity. Usage, quota, operator settings
	// and refresh leases may legitimately change during an interactive login.
	view := a.OAuthCredential()
	if a.Provider == "antigravity" {
		view = a.AntigravityCredential()
	}
	fingerprint, tokenHash := sdk.AuthGrantFingerprint(view), coreauth.AccessTokenSHA256(a)
	bindingDigest := func(effective string) (string, error) {
		// Inherited routes keep an empty explicit URL in both spellings.
		var explicit string
		if a.ProxyURL != "" {
			explicit = effective
		}
		raw, errMarshal := json.Marshal([]any{a.ID, a.Provider, a.OwnerUserID, a.CredentialIdentityVersion,
			target, fingerprint, tokenHash, a.PoolProxyID, explicit, effective, a.LastRefreshedAt.UTC()})
		if errMarshal != nil {
			return "", errMarshal
		}
		return hashValue(string(raw)), nil
	}
	// Older nodes verify only the digest of the URL as stored.
	digest, errDigest := bindingDigest(proxyURL)
	if errDigest != nil {
		return nil, errDigest
	}
	result := &OAuthReauthorization{Provider: a.Provider, AuthID: a.ID, ProxyURL: proxyURL,
		proxyID: a.PoolProxyID, digest: digest, sdkTarget: target}
	// Accept the other spelling if a SOCKS root was added or removed mid-login.
	if root := proxy.Raw + "/"; proxyutil.NormalizeURL(root) == proxy.Raw {
		alternate := root
		if proxyURL == root {
			alternate = proxy.Raw
		}
		result.alternateDigest, errDigest = bindingDigest(alternate)
		if errDigest != nil {
			return nil, errDigest
		}
	}
	return result, nil
}

// PublicOAuthTarget deliberately makes another user's credential indistinguishable
// from an unknown ID. A disabled credential may still be repaired by its operator.
func (r *Repository) PublicOAuthTarget(ctx context.Context, id string) (*OAuthReauthorization, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	db = db.WithContext(contextOrBackground(ctx))
	var record AuthRecord
	if errGet := db.Where("uuid = ? AND user_id IS NULL", id).Take(&record).Error; errGet != nil {
		return nil, errGet
	}
	a, errDecode := RecordToAuth(&record)
	if errDecode != nil {
		return nil, errDecode
	}
	if a.PoolProxyID != "" {
		p, errProxy := availableProxy(db, a.PoolProxyID)
		if errProxy != nil {
			return nil, errProxy
		}
		if proxyutil.NormalizeURL(p.ProxyURL) != proxyutil.NormalizeURL(a.ProxyURL) {
			return nil, ErrProxyUnavailable
		}
	}
	return prepareReauthorization(db, a)
}

func (t *OAuthReauthorization) Bind(s *OAuthSessionRecord) error {
	s.AuthID, s.ProxyID = t.AuthID, t.proxyID
	if s.UserID == nil {
		s.Status = oauthReauthorizationPending
	}
	data, errData := OAuthSessionData(s)
	if errData != nil {
		return errData
	}
	if data == nil {
		data = make(map[string]any)
	}
	data[oauthBindingKey] = t.digest
	raw, errMarshal := json.Marshal(data)
	if errMarshal != nil {
		return errMarshal
	}
	s.Data = raw
	return nil
}

func (t *OAuthReauthorization) Matches(s *OAuthSessionRecord) bool {
	if s == nil || s.AuthID != t.AuthID || s.ProxyID != t.proxyID {
		return false
	}
	provider := t.Provider
	if name := grants.OAuthSessionProvider(provider); s.UserID == nil && name != "" {
		provider = name
	}
	data, errData := OAuthSessionData(s)
	if errData != nil || s.Provider != provider {
		return false
	}
	digest, ok := data[oauthBindingKey].(string)
	return ok && digest != "" && (digest == t.digest || digest == t.alternateDigest)
}

// CompletePublicOAuthReauthorization commits the grant, change event and
// session tombstone together. The normal login path cannot create a replacement.
func (r *Repository) CompletePublicOAuthReauthorization(ctx context.Context, state string, login *sdk.Auth) error {
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		var s OAuthSessionRecord
		if errGet := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("state = ? AND user_id IS NULL AND auth_id <> '' AND status = ?", state, oauthReauthorizationPending).
			Take(&s).Error; errGet != nil {
			if errors.Is(errGet, gorm.ErrRecordNotFound) {
				return ErrOAuthSessionNotPending
			}
			return errGet
		}
		if !s.ExpiresAt.After(now) {
			return ErrOAuthSessionNotPending
		}
		if errSave := persistReauthorization(ctx, tx, &s, login, now); errSave != nil {
			return errSave
		}
		return completePendingOAuthSession(ctx, tx, state, s.AuthID)
	})
}

func persistReauthorization(ctx context.Context, tx *gorm.DB, s *OAuthSessionRecord, login *sdk.Auth, now time.Time) error {
	if login == nil || s.AuthID == "" {
		return ErrAccountConflict
	}
	var proxy *ProxyPoolRecord
	if s.ProxyID != "" {
		var errProxy error
		proxy, errProxy = availableProxy(tx, s.ProxyID)
		if errProxy != nil {
			return errProxy
		}
	}
	var errApply error
	var grantIdentity string
	_, record, changed, errMutate := NewRepository(tx).MutateAuth(ctx, s.AuthID, "update", func(a *coreauth.Auth) bool {
		if !sameOptionalUint(a.OwnerUserID, s.UserID) || a.PoolProxyID != s.ProxyID || (proxy != nil && a.ProxyURL != proxy.ProxyURL) {
			return false
		}
		target, errPrepare := prepareReauthorization(tx, a)
		if errPrepare != nil || !target.Matches(s) {
			return false
		}
		errApply = target.apply(a, login, now)
		if errApply == nil && target.sdkTarget.Policy == grants.OAuthFileCompatibility {
			// A new device login starts a new grant. Imports and private logins
			// share the same transaction lock and ownership check.
			grantIdentity = kimiGrantFingerprint(a)
			errApply = checkCredentialConflict(tx, a, grantIdentity)
		}
		return errApply == nil
	})
	if errMutate != nil {
		return errMutate
	}
	if errApply != nil {
		return errApply
	}
	if !changed {
		return ErrAccountConflict
	}
	// Only a completed private device login can rebind the grant fingerprint.
	// Keep the generic mutation guard intact and commit with the same revision.
	if s.UserID != nil && grantIdentity != "" && !sameOptionalString(record.PrivateIdentity, &grantIdentity) {
		result := tx.Model(&AuthRecord{}).
			Where("uuid = ? AND user_id = ? AND version = ?", s.AuthID, *s.UserID, record.Version).
			UpdateColumn("private_identity", grantIdentity)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrAccountConflict
		}
	}
	return nil
}

func (t *OAuthReauthorization) apply(current *coreauth.Auth, login *sdk.Auth, now time.Time) error {
	// Flatten typed storage before validation. Only the new grant may prove
	// the account or supply its tokens. Home owns the SIWC selection.
	fields, errFields := grants.LoginCredentialMetadata(login)
	if errFields != nil {
		return errFields
	}
	fresh := &sdk.Auth{Provider: login.Provider, Metadata: fields, Attributes: maps.Clone(login.Attributes)}
	if current.Provider == "codex" {
		delete(fields, "siwc")
		delete(fields, "use_siwc")
		delete(fresh.Attributes, "use_siwc")
	}
	if errApply := t.sdkTarget.Apply(fresh, nil); errApply != nil {
		return ErrAccountConflict
	}
	existing := maps.Clone(current.Metadata)
	if t.sdkTarget.Policy == grants.OAuthFileCompatibility {
		// File compatibility checks the domain and any available identity.
		// Require a complete SDK grant before inheriting operator settings.
		if fresh.Provider != current.Provider || !fresh.HasAccessToken() || grants.BuiltInRefreshReason(fresh) != "" {
			return ErrAccountConflict
		}
		if base, _ := existing["base_url"].(string); strings.TrimSpace(base) != "" {
			fields["base_url"] = base
		}
	}
	for key := range existing {
		if t.replacedGrantField(key) {
			delete(existing, key)
		}
	}
	if current.Provider == "codex" {
		delete(existing, grants.CodexRefreshOutcomeMetadataKey)
	}
	sdk.MergeExistingAuthMetadata(fresh, existing)
	fields["uuid"] = current.ID
	if _, ok := fields["disabled"]; ok || current.Disabled {
		fields["disabled"] = current.Disabled
	}
	raw, errMarshal := json.Marshal(fields)
	if errMarshal != nil {
		return errMarshal
	}
	rows, errParse := SynthesizeOAuthPayload(nil, nil, raw, current.ID, "")
	if errParse != nil {
		return errParse
	}
	if len(rows) != 1 || rows[0] == nil || rows[0].ID != current.ID || rows[0].Provider != current.Provider || rows[0].AuthKind() == coreauth.AuthKindAPIKey {
		return ErrAccountConflict
	}
	// Keep the current Home row, including its ownership, routing, disabled
	// flag and independent cooldowns. An older refresh must lose its lease.
	current.Metadata = rows[0].Metadata
	for key := range current.Attributes {
		if sdk.IsAuthTokenPayloadKey(key) || t.replacedGrantField(key) {
			delete(current.Attributes, key)
		}
	}
	if current.Provider == "codex" {
		delete(current.Attributes, "plan_type")
		if plan := rows[0].Attributes["plan_type"]; plan != "" {
			if current.Attributes == nil {
				current.Attributes = make(map[string]string)
			}
			current.Attributes["plan_type"] = plan
		}
	}
	setCredentialProxy(current, current.ProxyURL)
	clearRefreshLease(current)
	if coreauth.IsCodexUseSIWC(current) {
		// The active grant did not change. Drop obsolete outer rejections
		// without marking the independent SIWC grant healthy.
		view := current.OAuthCredential()
		current.Renewal.Restore(view)
		current.Renewal = view.RenewalSnapshot()
		current.LastRefreshedAt, current.UpdatedAt = now, now
	} else {
		coreauth.ApplyRefreshSuccessState(current, now)
	}
	return nil
}

// Older database rows can also carry an entire nested token, alternate expiry
// fields, or duplicate grant material in execution attributes.
func (t *OAuthReauthorization) replacedGrantField(key string) bool {
	switch sdk.CanonicalCredentialMetadataKey(strings.ToLower(strings.TrimSpace(key))) {
	case "device_id", "device_code", "scope":
		return t.sdkTarget.Policy == grants.OAuthFileCompatibility
	case "token", "accesstoken", "refreshtoken", "idtoken", "api_key", "session_token", "dca_token",
		"expire", "expires_at", "expiresat", "expiresin", "expiry", "expires":
		return true
	}
	return false
}
