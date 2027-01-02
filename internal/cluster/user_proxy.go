package cluster

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ProxyReserved = "reserved"
	ProxyBound    = "bound"
	// An explicit release must not become an implicit reassignment on the next login.
	ProxyUnbound = "unbound"
)

var (
	ErrProxyUnavailable = &coreauth.Error{Code: "auth_unavailable", Message: "Credential service temporarily unavailable", HTTPStatus: http.StatusServiceUnavailable}
	ErrProxyCapacity    = errors.New("no capacity available for a new account")
	ErrProxyInUse       = errors.New("move or release the assigned credentials before deleting this proxy")
	ErrInvalidSOCKS5    = errors.New("expected a SOCKS5 URL with a host and port")
)

// UserProxyBinding stores an explicit administrative preference before the first login, or a user-wide hold. It never occupies a slot.
type UserProxyBinding struct {
	UserID    uint   `gorm:"column:user_id;primaryKey;autoIncrement:false"`
	ProxyID   string `gorm:"column:proxy_id;not null;index"`
	Status    string `gorm:"column:status;not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (UserProxyBinding) TableName() string { return "user_proxy_binding" }

// No upstream I/O is allowed while holding the allocation lock. PostgreSQL
// READ COMMITTED sees the preceding allocator's commit after taking the lock.
// Take SQLite's writer lock before any read to avoid a deferred lock upgrade.
func (r *Repository) proxyTransaction(ctx context.Context, fn func(*gorm.DB, time.Time) error) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	ctx = contextOrBackground(ctx)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if errLock := lockProxyMutation(tx); errLock != nil {
			return errLock
		}
		now, errTime := DatabaseNow(ctx, tx)
		if errTime != nil {
			return errTime
		}
		return fn(tx, now)
	})
}

func lockProxyMutation(tx *gorm.DB) error {
	if tx.Dialector.Name() == "postgres" {
		return lockAPIKeyMutationTransaction(tx)
	}
	return tx.Exec("UPDATE proxy_pool SET enabled = enabled WHERE 1=0").Error
}

type publicProxyEditKey struct{}

// A public credential can reach a pool entry through its own URL or the
// global setting. Validate the net increase once per transaction so that
// a batch can swap two full exits and existing over-capacity routes survive.
func beginPublicProxyEdit(ctx context.Context, tx *gorm.DB, changed bool) (context.Context, func() error, error) {
	ctx = contextOrBackground(ctx)
	noop := func() error { return nil }
	if !changed || ctx.Value(publicProxyEditKey{}) != nil {
		return ctx, noop, nil
	}
	if errLock := lockProxyMutation(tx); errLock != nil {
		return nil, nil, errLock
	}
	batchCtx := context.WithValue(ctx, publicProxyEditKey{}, true)
	var proxies []ProxyPoolRecord
	if errList := tx.Find(&proxies).Error; errList != nil {
		return nil, nil, errList
	}
	if len(proxies) == 0 {
		return batchCtx, noop, nil
	}
	now, errTime := DatabaseNow(ctx, tx)
	if errTime != nil {
		return nil, nil, errTime
	}
	before, errBefore := proxyOccupancy(tx, now, proxies)
	if errBefore != nil {
		return nil, nil, errBefore
	}
	return batchCtx, func() error {
		after, errAfter := proxyOccupancy(tx, now, proxies)
		if errAfter != nil {
			return errAfter
		}
		for i := range proxies {
			p := &proxies[i]
			old := before[p.ID]
			if after[p.ID].Used()-old.Used() > old.Remaining(p) {
				return ErrProxyCapacity
			}
		}
		return nil
	}, nil
}

func (p *ProxyPoolRecord) Available() bool {
	return p != nil && !p.DeletedAt.Valid && p.Enabled &&
		(p.HealthStatus == ProxyPoolTestResultUntested || p.HealthStatus == ProxyPoolTestResultPassed) &&
		proxyutil.ValidSOCKS5(p.ProxyURL)
}

type ProxyOccupancy struct {
	ProxyID string
	// The legacy users fields now measure slots, one per credential or pending grant.
	BoundUsers        int
	ReservedUsers     int
	CredentialCount   int
	PublicCredentials int
}

func (o ProxyOccupancy) Used() int { return o.BoundUsers + o.ReservedUsers }

func (o ProxyOccupancy) Remaining(p *ProxyPoolRecord) int {
	if !p.Available() || p.LastTestResult == ProxyPoolTestResultFailed {
		return 0
	}
	return max(0, p.MaxUsers-o.Used())
}

// Unmanaged public credentials keep their original routing. Count an existing
// explicit or inherited URL when it points at a pool exit, without pinning it.
func globalProxyURL(tx *gorm.DB) (string, error) {
	var records []ConfigRecord
	if errRead := tx.Select("key", "value").Where("key IN ?", []string{"requests", "proxy-url"}).Find(&records).Error; errRead != nil {
		return "", errRead
	}
	var raw string
	for _, record := range records {
		if record.Key == "requests" {
			var settings struct {
				ProxyURL *string `json:"proxy-url"`
			}
			if errDecode := json.Unmarshal(record.Value, &settings); errDecode != nil {
				return "", errDecode
			}
			if settings.ProxyURL != nil {
				return strings.TrimSpace(*settings.ProxyURL), nil
			}
		} else if errDecode := json.Unmarshal(record.Value, &raw); errDecode != nil {
			return "", errDecode
		}
	}
	return strings.TrimSpace(raw), nil
}

func proxyOccupancy(tx *gorm.DB, now time.Time, proxies []ProxyPoolRecord) (map[string]ProxyOccupancy, error) {
	counts := make(map[string]ProxyOccupancy)
	if len(proxies) == 0 {
		return counts, nil
	}
	var rows []ProxyOccupancy
	if errBound := tx.Model(&AuthRecord{}).Where("proxy_id <> ''").Group("proxy_id").
		Select("proxy_id, COUNT(*) AS bound_users, SUM(CASE WHEN user_id IS NULL THEN 1 ELSE 0 END) AS public_credentials").Scan(&rows).Error; errBound != nil {
		return nil, errBound
	}
	for _, row := range rows {
		row.CredentialCount = row.BoundUsers
		counts[row.ProxyID] = row
	}
	// Only a new credential needs a reservation. Reauthorization reuses its own slot.
	if errPending := tx.Model(&OAuthSessionRecord{}).Where("user_id IS NOT NULL AND auth_id = '' AND proxy_id <> '' AND status IN ? AND expires_at > ?", activeUserLogins, now).
		Group("proxy_id").Select("proxy_id, COUNT(*) AS reserved_users").Scan(&rows).Error; errPending != nil {
		return nil, errPending
	}
	for _, row := range rows {
		o := counts[row.ProxyID]
		o.ProxyID, o.ReservedUsers = row.ProxyID, row.ReservedUsers
		counts[row.ProxyID] = o
	}
	usage, errUsage := configuredProxyUsage(tx)
	if errUsage != nil {
		return nil, errUsage
	}
	if len(usage) == 0 {
		return counts, nil
	}
	for digest, p := range proxiesByAddress(proxies) {
		if n := usage[digest]; n > 0 {
			o := counts[p.ID]
			o.ProxyID = p.ID
			o.BoundUsers += n
			o.CredentialCount += n
			o.PublicCredentials += n
			counts[p.ID] = o
		}
	}
	return counts, nil
}

// Legacy zero-capacity entries can share an address. Resolve it consistently
// in statistics, admin reads, and assignment checks without counting it twice.
func proxiesByAddress(proxies []ProxyPoolRecord) map[string]*ProxyPoolRecord {
	byURL := make(map[string]*ProxyPoolRecord, len(proxies))
	for i := range proxies {
		p := &proxies[i]
		if !proxyutil.ValidSOCKS5(p.ProxyURL) {
			continue
		}
		digest := proxyFingerprint(p.ProxyURL)
		prior := byURL[digest]
		if prior == nil || p.MaxUsers > prior.MaxUsers || (p.MaxUsers == prior.MaxUsers && p.ID < prior.ID) {
			byURL[digest] = p
		}
	}
	return byURL
}

func configuredProxyUsage(tx *gorm.DB) (map[string]int, error) {
	// Group before normalizing so a common global proxy is resolved just once.
	var implicit []struct {
		Raw   string
		Total int
	}
	// Older OAuth rows can carry only the original hyphenated metadata key.
	const route = "COALESCE(NULLIF(auth_json ->> 'proxy_url', ''), auth_json -> 'metadata' ->> 'proxy-url', '')"
	if errRead := tx.Model(&AuthRecord{}).Where("user_id IS NULL AND proxy_id = ''").
		Select(route + " AS raw, COUNT(*) AS total").Group(route).Scan(&implicit).Error; errRead != nil {
		return nil, errRead
	}
	if len(implicit) == 0 {
		return nil, nil
	}
	usage := make(map[string]int)
	for _, row := range implicit {
		raw := strings.TrimSpace(row.Raw)
		if raw == "" {
			var errGlobal error
			raw, errGlobal = globalProxyURL(tx)
			if errGlobal != nil {
				return nil, errGlobal
			}
		}
		if proxyutil.ValidSOCKS5(raw) {
			usage[proxyFingerprint(raw)] += row.Total
		}
	}
	return usage, nil
}

func (r *Repository) ProxyOccupancy(ctx context.Context) (map[string]ProxyOccupancy, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	now, errNow := DatabaseNow(ctx, db)
	if errNow != nil {
		return nil, errNow
	}
	proxies, errList := r.ListProxyPoolItems(ctx)
	if errList != nil {
		return nil, errList
	}
	return proxyOccupancy(db.WithContext(contextOrBackground(ctx)), now, proxies)
}

// Compare exact fractions. Reservoir sampling gives each tied candidate equal odds.
func selectCredentialProxy(tx *gorm.DB, now time.Time, requested string, slots int) (*ProxyPoolRecord, error) {
	var proxies []ProxyPoolRecord
	query := tx.Where("enabled = ? AND max_users > 0", true)
	if requested != "" {
		query = query.Where("id = ?", requested)
	}
	if errFind := query.Find(&proxies).Error; errFind != nil {
		return nil, errFind
	}
	counts, errCounts := proxyOccupancy(tx, now, proxies)
	if errCounts != nil {
		return nil, errCounts
	}
	var best *ProxyPoolRecord
	var ties int
	for i := range proxies {
		p := &proxies[i]
		usage := counts[p.ID]
		if usage.Remaining(p) < slots {
			continue
		}
		if best != nil {
			delta := int64(usage.Used())*int64(best.MaxUsers) - int64(counts[best.ID].Used())*int64(p.MaxUsers)
			if delta > 0 || (delta == 0 && p.Priority < best.Priority) {
				continue
			}
			if delta == 0 && p.Priority == best.Priority {
				ties++
				if rand.IntN(ties) == 0 {
					best = p
				}
				continue
			}
		}
		best, ties = p, 1
	}
	if best == nil {
		return nil, ErrProxyCapacity
	}
	return best, nil
}

func availableProxy(tx *gorm.DB, id string) (*ProxyPoolRecord, error) {
	if id == "" {
		return nil, ErrProxyUnavailable
	}
	var p ProxyPoolRecord
	if errRead := tx.Where("id = ?", id).Take(&p).Error; errRead != nil {
		if errors.Is(errRead, gorm.ErrRecordNotFound) {
			return nil, ErrProxyUnavailable
		}
		return nil, errRead
	}
	if !p.Available() {
		return nil, ErrProxyUnavailable
	}
	return &p, nil
}

// CheckPrivateProxy also guards public credentials explicitly assigned by an administrator.
func (r *Repository) CheckPrivateProxy(ctx context.Context, auth *coreauth.Auth) error {
	if auth == nil {
		return ErrProxyUnavailable
	}
	if !auth.RequiresPoolProxy() {
		return nil
	}
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	query := db.WithContext(contextOrBackground(ctx)).Joins("JOIN auth a ON a.proxy_id = proxy_pool.id AND a.deleted_at IS NULL AND a.disabled = ?", false).
		Where("a.uuid = ? AND proxy_pool.id = ?", auth.ID, auth.PoolProxyID)
	if auth.OwnerUserID != nil {
		query = query.Joins(`JOIN "user" u ON u.id=a.user_id AND u.deleted_at IS NULL AND u.disabled = ?`, false).Where("a.user_id = ?", *auth.OwnerUserID)
	} else {
		query = query.Where("a.user_id IS NULL")
	}
	var p ProxyPoolRecord
	if errGet := query.Take(&p).Error; errGet != nil || !p.Available() || auth.Disabled ||
		proxyutil.NormalizeURL(p.ProxyURL) != proxyutil.NormalizeURL(auth.ProxyURL) {
		return ErrProxyUnavailable
	}
	return nil
}

func setCredentialProxy(auth *coreauth.Auth, raw string) {
	auth.ProxyURL = raw
	if auth.Metadata == nil {
		auth.Metadata = map[string]any{}
	}
	delete(auth.Metadata, "proxy-url")
	if raw == "" {
		delete(auth.Metadata, "proxy_url")
	} else {
		auth.Metadata["proxy_url"] = raw
	}
}

// The assignment, effective URL and event revision are committed together.
func storeCredentialProxy(tx *gorm.DB, record *AuthRecord, proxyID, raw string, now time.Time) error {
	a, errDecode := RecordToAuth(record)
	if errDecode != nil {
		return errDecode
	}
	if record.ProxyID == proxyID && a.ProxyURL == raw {
		return nil
	}
	if record.UserID == nil {
		if record.ProxyID == "" {
			record.OriginalProxyURL = a.ProxyURL
		}
		if proxyID == "" {
			raw, record.OriginalProxyURL = record.OriginalProxyURL, ""
		}
	}
	setCredentialProxy(a, raw)
	a.UpdatedAt = now
	encoded, errEncode := json.Marshal(a)
	if errEncode != nil {
		return errEncode
	}
	nextVersion := record.Version + 1
	if errWrite := tx.Model(record).Updates(map[string]any{"proxy_id": proxyID, "original_proxy_url": record.OriginalProxyURL, "auth_json": JSONB(encoded), "version": nextVersion, "updated_at": now}).Error; errWrite != nil {
		return errWrite
	}
	return appendEvent(tx, "auth", "update", record.UUID, nextVersion)
}

func lockedProxyCredentials(tx *gorm.DB, condition string, value any) ([]AuthRecord, error) {
	var rows []AuthRecord
	errRead := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(condition, value).Order("uuid").Find(&rows).Error
	return rows, errRead
}

// A configured public proxy already consumes one slot even before an
// administrator pins the credential to the corresponding pool record.
func configuredProxy(tx *gorm.DB, raw string) (*ProxyPoolRecord, error) {
	if strings.TrimSpace(raw) == "" {
		var errGlobal error
		raw, errGlobal = globalProxyURL(tx)
		if errGlobal != nil {
			return nil, errGlobal
		}
	}
	if !proxyutil.ValidSOCKS5(raw) {
		return nil, nil
	}
	var proxies []ProxyPoolRecord
	if errRead := tx.Order("id").Find(&proxies).Error; errRead != nil {
		return nil, errRead
	}
	return proxiesByAddress(proxies)[proxyFingerprint(raw)], nil
}

func (r *Repository) SetCredentialProxy(ctx context.Context, authID, proxyID string) error {
	proxyID = strings.TrimSpace(proxyID)
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		rows, errRows := lockedProxyCredentials(tx, "uuid = ?", strings.TrimSpace(authID))
		if errRows != nil {
			return errRows
		}
		if len(rows) != 1 {
			return gorm.ErrRecordNotFound
		}
		row := &rows[0]
		if row.ProxyID == proxyID {
			return nil
		}
		var raw string
		if proxyID != "" {
			alreadyCounted := false
			if row.UserID == nil && row.ProxyID == "" {
				a, errDecode := RecordToAuth(row)
				if errDecode != nil {
					return errDecode
				}
				prior, errPrior := configuredProxy(tx, a.ProxyURL)
				if errPrior != nil {
					return errPrior
				}
				alreadyCounted = prior != nil && prior.ID == proxyID
			}
			var target *ProxyPoolRecord
			var errTarget error
			if alreadyCounted {
				target, errTarget = availableProxy(tx, proxyID)
			} else {
				target, errTarget = selectCredentialProxy(tx, now, proxyID, 1)
			}
			if errTarget != nil {
				return errTarget
			}
			raw = target.ProxyURL
		} else if row.UserID == nil {
			prior, errPrior := configuredProxy(tx, row.OriginalProxyURL)
			if errPrior != nil {
				return errPrior
			}
			if prior != nil && prior.ID != row.ProxyID {
				if _, errSpace := selectCredentialProxy(tx, now, prior.ID, 1); errSpace != nil {
					return errSpace
				}
			}
		}
		if row.UserID != nil {
			if errCancel := tx.Model(&OAuthSessionRecord{}).Where("user_id = ? AND auth_id = ? AND status IN ?", *row.UserID, row.UUID, activeUserLogins).
				Updates(map[string]any{"status": "cancelled", "data": nil, "updated_at": now}).Error; errCancel != nil {
				return errCancel
			}
			if proxyID != "" {
				if errClear := tx.Where("user_id = ?", *row.UserID).Delete(&UserProxyBinding{}).Error; errClear != nil {
					return errClear
				}
			}
		}
		return storeCredentialProxy(tx, row, proxyID, raw, now)
	})
}

// SetUserProxy moves the user's current credentials as one atomic operation.
// An empty account can carry a preference for its first grant, never a slot.
func (r *Repository) SetUserProxy(ctx context.Context, userID uint, proxyID string) error {
	proxyID = strings.TrimSpace(proxyID)
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		if userID == 0 {
			return ErrUserNotFound
		}
		if errUser := ensureUserExists(ctx, tx, userID); errUser != nil {
			return errUser
		}
		rows, errRows := lockedProxyCredentials(tx, "user_id = ?", userID)
		if errRows != nil {
			return errRows
		}
		needed := 0
		for i := range rows {
			if rows[i].ProxyID != proxyID {
				needed++
			}
		}
		if len(rows) > 0 && needed == 0 && proxyID != "" {
			return nil
		}
		// A failed move rolls cancellation back along with all other changes.
		if errCancel := cancelUserLogins(tx, userID, now); errCancel != nil {
			return errCancel
		}
		raw := ""
		if proxyID != "" {
			target, errSelect := selectCredentialProxy(tx, now, proxyID, max(1, needed))
			if errSelect != nil {
				return errSelect
			}
			raw = target.ProxyURL
		}
		if len(rows) == 0 || proxyID == "" {
			status := ProxyBound
			if proxyID == "" {
				status = ProxyUnbound
			}
			hint := UserProxyBinding{UserID: userID, ProxyID: proxyID, Status: status}
			if errHint := tx.Save(&hint).Error; errHint != nil {
				return errHint
			}
		} else if errClear := tx.Where("user_id = ?", userID).Delete(&UserProxyBinding{}).Error; errClear != nil {
			return errClear
		}
		for i := range rows {
			if errBind := storeCredentialProxy(tx, &rows[i], proxyID, raw, now); errBind != nil {
				return errBind
			}
		}
		return nil
	})
}

// CredentialProxyInfo distinguishes a pool assignment from a matching public
// configuration. Management clients do not need to compare proxy passwords.
type CredentialProxyInfo struct {
	CredentialID     string `json:"credential_id"`
	Ownership        string `json:"ownership"`
	ProxyID          string `json:"proxy_id"`
	EffectiveProxyID string `json:"effective_proxy_id"`
	ProxyName        string `json:"proxy_name"`
}

func (r *Repository) CredentialProxies(ctx context.Context, auths []*coreauth.Auth) (map[string]CredentialProxyInfo, error) {
	proxies, errList := r.ListProxyPoolItems(ctx)
	if errList != nil {
		return nil, errList
	}
	byURL := proxiesByAddress(proxies)
	names := make(map[string]string, len(proxies))
	for _, p := range proxies {
		names[p.ID] = p.Name
	}
	var fallback string
	if len(byURL) > 0 {
		var errGlobal error
		fallback, errGlobal = globalProxyURL(r.db.WithContext(contextOrBackground(ctx)))
		if errGlobal != nil {
			return nil, errGlobal
		}
	}
	result := make(map[string]CredentialProxyInfo, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		info := CredentialProxyInfo{CredentialID: auth.ID, Ownership: "public", ProxyID: auth.PoolProxyID, EffectiveProxyID: auth.PoolProxyID}
		if auth.OwnerUserID != nil {
			info.Ownership = "private"
		} else if info.ProxyID == "" && len(byURL) > 0 {
			raw := strings.TrimSpace(auth.ProxyURL)
			if raw == "" {
				raw = fallback
			}
			if p := byURL[proxyFingerprint(raw)]; p != nil {
				info.EffectiveProxyID = p.ID
			}
		}
		info.ProxyName = names[info.EffectiveProxyID]
		result[auth.ID] = info
	}
	return result, nil
}
