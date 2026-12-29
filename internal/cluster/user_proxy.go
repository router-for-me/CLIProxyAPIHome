package cluster

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	"gorm.io/gorm"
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
	ErrProxyInUse       = errors.New("move or release the assigned users before deleting this proxy")
	ErrInvalidSOCKS5    = errors.New("expected a SOCKS5 URL with a host and port")
)

type UserProxyBinding struct {
	UserID        uint       `gorm:"column:user_id;primaryKey;autoIncrement:false"`
	ProxyID       string     `gorm:"column:proxy_id;not null;index:idx_proxy_occupancy,priority:1"`
	Status        string     `gorm:"column:status;not null;index:idx_proxy_occupancy,priority:2"`
	ReservedUntil *time.Time `gorm:"column:reserved_until;index:idx_proxy_occupancy,priority:3;index"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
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
		if tx.Dialector.Name() == "postgres" {
			if errLock := tx.Exec("SELECT pg_advisory_xact_lock(?)", int64(749327842680272319)).Error; errLock != nil {
				return errLock
			}
		} else if errWrite := tx.Exec("UPDATE user_proxy_binding SET status = status WHERE 1=0").Error; errWrite != nil {
			return errWrite
		}
		now, errTime := DatabaseNow(ctx, tx)
		if errTime != nil {
			return errTime
		}
		return fn(tx, now)
	})
}

func (p *ProxyPoolRecord) Available() bool {
	return p != nil && !p.DeletedAt.Valid && p.Enabled &&
		(p.HealthStatus == ProxyPoolTestResultUntested || p.HealthStatus == ProxyPoolTestResultPassed) &&
		proxyutil.ValidSOCKS5(p.ProxyURL)
}

type ProxyOccupancy struct {
	ProxyID         string
	BoundUsers      int
	ReservedUsers   int
	CredentialCount int
}

func (o ProxyOccupancy) Used() int { return o.BoundUsers + o.ReservedUsers }

func (o ProxyOccupancy) Remaining(p *ProxyPoolRecord) int {
	if !p.Available() || p.LastTestResult == ProxyPoolTestResultFailed {
		return 0
	}
	return max(0, p.MaxUsers-o.Used())
}

func proxyOccupancy(tx *gorm.DB, now time.Time, withCredentials bool) (map[string]ProxyOccupancy, error) {
	var rows []ProxyOccupancy
	query := tx.Table("user_proxy_binding AS b").
		Where("b.status = ? OR (b.status = ? AND b.reserved_until > ?)", ProxyBound, ProxyReserved, now).
		Group("b.proxy_id")
	selection := `b.proxy_id,
  SUM(CASE WHEN b.status = 'bound' THEN 1 ELSE 0 END) AS bound_users,
  SUM(CASE WHEN b.status = 'reserved' THEN 1 ELSE 0 END) AS reserved_users`
	if withCredentials {
		query = query.Joins("LEFT JOIN (SELECT user_id, COUNT(*) AS total FROM auth WHERE user_id IS NOT NULL AND deleted_at IS NULL GROUP BY user_id) AS a ON a.user_id = b.user_id")
		selection += ", COALESCE(SUM(a.total),0) AS credential_count"
	}
	if errQuery := query.Select(selection).Scan(&rows).Error; errQuery != nil {
		return nil, errQuery
	}
	counts := make(map[string]ProxyOccupancy, len(rows))
	for _, row := range rows {
		counts[row.ProxyID] = row
	}
	return counts, nil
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
	return proxyOccupancy(db.WithContext(contextOrBackground(ctx)), now, true)
}

// Compare exact fractions. Reservoir sampling gives each tied candidate equal odds.
func selectUserProxy(tx *gorm.DB, now time.Time, requested string) (*ProxyPoolRecord, error) {
	var proxies []ProxyPoolRecord
	query := tx.Where("enabled = ? AND max_users > 0", true)
	if requested != "" {
		query = query.Where("id = ?", requested)
	}
	if errFind := query.Find(&proxies).Error; errFind != nil {
		return nil, errFind
	}
	counts, errCounts := proxyOccupancy(tx, now, false)
	if errCounts != nil {
		return nil, errCounts
	}
	var best *ProxyPoolRecord
	var ties int
	for i := range proxies {
		p := &proxies[i]
		usage := counts[p.ID]
		if usage.Remaining(p) == 0 {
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
		best = p
		ties = 1
	}
	if best == nil {
		return nil, ErrProxyCapacity
	}
	return best, nil
}

// userProxy checks the authoritative binding, owner and proxy in one read.
// The runtime cache cannot authorize a stale or missing binding.
func userProxy(tx *gorm.DB, userID uint, status string, now time.Time) (*ProxyPoolRecord, error) {
	var p ProxyPoolRecord
	query := tx.Joins("JOIN user_proxy_binding b ON b.proxy_id = proxy_pool.id").
		Joins(`JOIN "user" u ON u.id = b.user_id AND u.deleted_at IS NULL AND u.disabled = ?`, false).
		Where("b.user_id = ?", userID)
	if status == ProxyBound {
		query = query.Where("b.status = ?", ProxyBound)
	} else {
		query = query.Where("(b.status = ? OR (b.status = ? AND b.reserved_until > ?))", ProxyBound, ProxyReserved, now)
	}
	if errGet := query.Take(&p).Error; errGet != nil {
		if errors.Is(errGet, gorm.ErrRecordNotFound) {
			return nil, ErrProxyUnavailable
		}
		return nil, errGet
	}
	if !p.Available() {
		return nil, ErrProxyUnavailable
	}
	return &p, nil
}

func (r *Repository) CheckPrivateProxy(ctx context.Context, auth *coreauth.Auth) error {
	if auth == nil {
		return ErrProxyUnavailable
	}
	if auth.OwnerUserID == nil {
		return nil
	}
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	scoped := db.WithContext(contextOrBackground(ctx)).Where(
		"EXISTS (SELECT 1 FROM auth a WHERE a.uuid = ? AND a.user_id = b.user_id AND a.deleted_at IS NULL AND a.disabled = ?)", auth.ID, false)
	p, errProxy := userProxy(scoped, *auth.OwnerUserID, ProxyBound, time.Time{})
	if errProxy != nil || p.ProxyURL != auth.ProxyURL || auth.Disabled {
		return ErrProxyUnavailable
	}
	return nil
}

func setCredentialProxy(auth *coreauth.Auth, raw string) {
	auth.ProxyURL = raw
	if auth.Metadata == nil {
		auth.Metadata = map[string]any{}
	}
	if raw == "" {
		delete(auth.Metadata, "proxy_url")
	} else {
		auth.Metadata["proxy_url"] = raw
	}
}

// Owners are immutable. Updating the projection and publishing its new version
// happen in the same transaction as the binding change.
func syncUserProxy(tx *gorm.DB, userID uint, raw string) error {
	var ids []string
	if errIDs := tx.Model(&AuthRecord{}).Where("user_id = ?", userID).Order("uuid").Pluck("uuid", &ids).Error; errIDs != nil {
		return errIDs
	}
	repo := NewRepository(tx)
	for _, id := range ids {
		_, _, _, errMutate := repo.MutateAuth(tx.Statement.Context, id, "update", func(a *coreauth.Auth) bool {
			setCredentialProxy(a, raw)
			return true
		})
		if errMutate != nil {
			return errMutate
		}
	}
	return nil
}

func (r *Repository) SetUserProxy(ctx context.Context, userID uint, proxyID string) error {
	proxyID = strings.TrimSpace(proxyID)
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		if userID == 0 {
			return ErrUserNotFound
		}
		if errUser := ensureUserExists(ctx, tx, userID); errUser != nil {
			return errUser
		}
		var binding UserProxyBinding
		if errFind := tx.Where("user_id = ?", userID).Limit(1).Find(&binding).Error; errFind != nil {
			return errFind
		}
		if binding.ProxyID == proxyID && binding.Status == ProxyBound {
			return nil
		}
		raw := ""
		status := ProxyUnbound
		if proxyID != "" {
			var p *ProxyPoolRecord
			var errProxy error
			if binding.ProxyID == proxyID && binding.ReservedUntil != nil && binding.ReservedUntil.After(now) {
				p, errProxy = userProxy(tx, userID, ProxyReserved, now)
			} else {
				p, errProxy = selectUserProxy(tx, now, proxyID)
			}
			if errProxy != nil {
				return errProxy
			}
			raw, status = p.ProxyURL, ProxyBound
		}
		if errCancel := cancelUserLogins(tx, userID, now); errCancel != nil {
			return errCancel
		}
		binding.UserID, binding.ProxyID, binding.Status, binding.ReservedUntil = userID, proxyID, status, nil
		if errSave := tx.Save(&binding).Error; errSave != nil {
			return errSave
		}
		return syncUserProxy(tx, userID, raw)
	})
}
