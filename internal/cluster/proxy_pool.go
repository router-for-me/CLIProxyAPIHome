package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	"gorm.io/gorm"
)

const (
	ProxyPoolScopeGlobal = "global"

	ProxyPoolTestResultPassed   = "passed"
	ProxyPoolTestResultFailed   = "failed"
	ProxyPoolTestResultUntested = "untested"
)

type ProxyPoolRecord struct {
	MaxUsers             int            `gorm:"column:max_users;not null;default:0"`
	HealthStatus         string         `gorm:"column:health_status;not null;default:untested"`
	ConsecutiveFailures  int            `gorm:"column:consecutive_failures;not null;default:0"`
	FailureThreshold     int            `gorm:"column:failure_threshold;not null;default:1"`
	CheckIntervalSeconds int            `gorm:"column:check_interval_seconds;not null;default:0"`
	NextCheckAt          *time.Time     `gorm:"column:next_check_at;index"`
	ID                   string         `gorm:"column:id;primaryKey"`
	Name                 string         `gorm:"column:name;not null"`
	ProxyURL             string         `gorm:"column:proxy_url;not null"`
	Enabled              bool           `gorm:"column:enabled;not null;default:true"`
	Scope                string         `gorm:"column:scope;not null;default:global;index:idx_proxy_pool_scope_priority,priority:1"`
	Priority             int            `gorm:"column:priority;not null;default:0;index:idx_proxy_pool_scope_priority,priority:2"`
	LastTestedAt         *time.Time     `gorm:"column:last_tested_at"`
	LastTestResult       string         `gorm:"column:last_test_result;not null;default:untested"`
	Note                 string         `gorm:"column:note;type:text"`
	CreatedAt            time.Time      `gorm:"column:created_at;index:idx_proxy_pool_scope_priority,priority:3"`
	UpdatedAt            time.Time      `gorm:"column:updated_at"`
	DeletedAt            gorm.DeletedAt `gorm:"column:deleted_at;index"`
}

func (ProxyPoolRecord) TableName() string { return "proxy_pool" }

type ProxyPoolUpdate struct {
	MaxUsers             int
	FailureThreshold     int
	CheckIntervalSeconds int
	Name                 string
	ProxyURL             string
	Enabled              *bool
	Scope                string
	Priority             int
	Note                 string
}

type ProxyPoolPatch struct {
	MaxUsers             *int `json:"max_users"`
	FailureThreshold     *int `json:"failure_threshold"`
	CheckIntervalSeconds *int `json:"check_interval_seconds"`
	Name                 *string
	ProxyURL             *string
	Enabled              *bool
	Scope                *string
	Priority             *int
	Note                 *string
}

func (r *Repository) CreateProxyPoolItem(ctx context.Context, update ProxyPoolUpdate) (*ProxyPoolRecord, error) {
	normalized, errValidate := normalizeProxyPoolUpdate(update)
	if errValidate != nil {
		return nil, errValidate
	}
	record := &ProxyPoolRecord{
		ID:       billingID("proxy"),
		MaxUsers: normalized.MaxUsers, FailureThreshold: normalized.FailureThreshold, CheckIntervalSeconds: normalized.CheckIntervalSeconds,
		HealthStatus:   ProxyPoolTestResultUntested,
		Name:           normalized.Name,
		ProxyURL:       normalized.ProxyURL,
		Enabled:        proxyPoolEnabledOrDefault(normalized.Enabled),
		Scope:          normalized.Scope,
		Priority:       normalized.Priority,
		LastTestResult: ProxyPoolTestResultUntested,
		Note:           normalized.Note,
	}
	errTx := r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		if record.MaxUsers > 0 {
			counts, errList := proxyURLCounts(tx)
			if errList != nil {
				return errList
			}
			if counts[proxyFingerprint(record.ProxyURL)] != 0 {
				return fmt.Errorf("duplicate proxy")
			}
		}
		if errCreate := tx.Create(record).Error; errCreate != nil {
			return errCreate
		}
		if normalized.Enabled != nil && !*normalized.Enabled {
			if errUpdate := tx.Model(record).Update("enabled", false).Error; errUpdate != nil {
				return errUpdate
			}
			return tx.Where("id = ?", record.ID).First(record).Error
		}
		return nil
	})
	if errTx != nil {
		return nil, errTx
	}
	return record, nil
}

func (r *Repository) ListProxyPoolItems(ctx context.Context) ([]ProxyPoolRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var records []ProxyPoolRecord
	if errFind := db.WithContext(contextOrBackground(ctx)).
		Order("priority ASC, created_at ASC").
		Find(&records).Error; errFind != nil {
		return nil, errFind
	}
	return records, nil
}

func (r *Repository) GetProxyPoolItem(ctx context.Context, id string) (*ProxyPoolRecord, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	record := &ProxyPoolRecord{}
	if errFirst := db.WithContext(contextOrBackground(ctx)).Where("id = ?", strings.TrimSpace(id)).First(record).Error; errFirst != nil {
		return nil, errFirst
	}
	return record, nil
}

func (r *Repository) UpdateProxyPoolItem(ctx context.Context, id string, update ProxyPoolUpdate) (*ProxyPoolRecord, error) {
	normalized, errValidate := normalizeProxyPoolUpdate(update)
	if errValidate != nil {
		return nil, errValidate
	}
	enabled := proxyPoolEnabledOrDefault(normalized.Enabled)
	return r.PatchProxyPoolItem(ctx, id, ProxyPoolPatch{Name: &normalized.Name, ProxyURL: &normalized.ProxyURL, Enabled: &enabled, Scope: &normalized.Scope, Priority: &normalized.Priority, Note: &normalized.Note,
		MaxUsers: &normalized.MaxUsers, FailureThreshold: &normalized.FailureThreshold, CheckIntervalSeconds: &normalized.CheckIntervalSeconds})
}

func (r *Repository) PatchProxyPoolItem(ctx context.Context, id string, patch ProxyPoolPatch) (*ProxyPoolRecord, error) {
	records, errPatch := r.PatchProxyPoolItems(ctx, []string{id}, patch)
	if errPatch != nil {
		return nil, errPatch
	}
	return &records[0], nil
}

func (r *Repository) PatchProxyPoolItems(ctx context.Context, ids []string, patch ProxyPoolPatch) ([]ProxyPoolRecord, error) {
	if len(ids) == 0 || len(ids) > 1000 {
		return nil, fmt.Errorf("expected 1 to 1000 proxy IDs")
	}
	if len(ids) > 1 && patch.ProxyURL != nil {
		return nil, fmt.Errorf("update proxy addresses individually")
	}
	if patch.ProxyURL != nil {
		normalized := proxyutil.NormalizeURL(*patch.ProxyURL)
		patch.ProxyURL = &normalized
	}
	updates, errValidate := proxyPoolPatchUpdates(patch)
	if errValidate != nil {
		return nil, errValidate
	}
	var records []ProxyPoolRecord
	errTx := r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		if errFind := tx.Where("id IN ?", ids).Order("id").Find(&records).Error; errFind != nil {
			return errFind
		}
		if len(records) != len(ids) {
			return gorm.ErrRecordNotFound
		}
		var counts map[string]int
		cancel := patch.Enabled != nil && !*patch.Enabled
		for i := range records {
			record := &records[i]
			current := proxyutil.NormalizeURL(record.ProxyURL)
			raw, capacity := current, record.MaxUsers
			if patch.ProxyURL != nil {
				raw = *patch.ProxyURL
			}
			if patch.MaxUsers != nil {
				capacity = *patch.MaxUsers
			}
			if capacity > 0 && !proxyutil.ValidSOCKS5(raw) {
				return ErrInvalidSOCKS5
			}
			addressChanged := raw != current
			var assigned []AuthRecord
			if raw != record.ProxyURL {
				var errRead error
				assigned, errRead = lockedProxyCredentials(tx, "proxy_id = ?", record.ID)
				if errRead != nil {
					return errRead
				}
				if len(assigned) > 0 && addressChanged {
					if !proxyutil.ValidSOCKS5(raw) {
						return ErrInvalidSOCKS5
					}
					// Moving assigned credentials to an address already used by
					// public routes must respect the same shared capacity.
					usage, errUsage := configuredProxyUsage(tx)
					if errUsage != nil {
						return errUsage
					}
					incoming := usage[proxyFingerprint(raw)]
					if incoming > usage[proxyFingerprint(record.ProxyURL)] && len(assigned)+incoming > capacity {
						return ErrProxyCapacity
					}
				}
			}
			enablingCapacity := record.MaxUsers == 0 && capacity > 0
			if enablingCapacity || (addressChanged && (capacity > 0 || len(assigned) > 0)) {
				// Scan the existing pool once, even when opting a whole legacy batch in.
				if counts == nil {
					var errCount error
					counts, errCount = proxyURLCounts(tx)
					if errCount != nil {
						return errCount
					}
				}
				digest := proxyFingerprint(raw)
				if counts[digest] > 1 || (counts[digest] == 1 && digest != proxyFingerprint(record.ProxyURL)) {
					return fmt.Errorf("duplicate proxy")
				}
			}
			for j := range assigned {
				if errSync := storeCredentialProxy(tx, &assigned[j], record.ID, raw, now); errSync != nil {
					return errSync
				}
			}
			if patch.ProxyURL == nil && current != record.ProxyURL {
				// Normalize legacy URLs per row, outside the shared batch updates.
				if errNormalize := tx.Model(record).UpdateColumn("proxy_url", current).Error; errNormalize != nil {
					return errNormalize
				}
			}
			if addressChanged {
				cancel = true
				updates["last_tested_at"], updates["last_test_result"] = nil, ProxyPoolTestResultUntested
				updates["consecutive_failures"], updates["health_status"] = 0, ProxyPoolTestResultUntested
				updates["next_check_at"] = nil
			}
		}
		if cancel {
			if errCancel := cancelProxyLogins(tx, ids, now); errCancel != nil {
				return errCancel
			}
		}
		if len(updates) > 0 {
			if errUpdate := tx.Model(&ProxyPoolRecord{}).Where("id IN ?", ids).Updates(updates).Error; errUpdate != nil {
				return errUpdate
			}
		}
		return tx.Where("id IN ?", ids).Order("id").Find(&records).Error
	})
	return records, errTx
}

func (r *Repository) DeleteProxyPoolItem(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	return r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		var record ProxyPoolRecord
		if errRead := tx.Where("id = ?", id).Take(&record).Error; errRead != nil {
			return errRead
		}
		proxies := []ProxyPoolRecord{record}
		if record.MaxUsers == 0 {
			// An inactive legacy duplicate might have no users of its own.
			if errList := tx.Find(&proxies).Error; errList != nil {
				return errList
			}
		}
		counts, errCount := proxyOccupancy(tx, now, proxies)
		if errCount != nil {
			return errCount
		}
		if counts[id].Used() > 0 {
			return ErrProxyInUse
		}
		if errHint := tx.Where("proxy_id = ?", id).Delete(&UserProxyBinding{}).Error; errHint != nil {
			return errHint
		}
		result := tx.Where("id = ?", id).Delete(&ProxyPoolRecord{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
}

func validateCapacity(maxUsers, threshold, interval int) error {
	switch {
	case maxUsers < 0 || maxUsers > 1000000:
		return fmt.Errorf("max_users must be between 0 and 1000000")
	case threshold < 1 || threshold > 100:
		return fmt.Errorf("failure_threshold must be between 1 and 100")
	case interval != 0 && (interval < 10 || interval > 86400):
		return fmt.Errorf("check_interval_seconds must be 0 or between 10 and 86400")
	}
	return nil
}

func normalizeProxyPoolUpdate(update ProxyPoolUpdate) (ProxyPoolUpdate, error) {
	if update.FailureThreshold == 0 {
		update.FailureThreshold = 1
	}
	normalized := ProxyPoolUpdate{
		MaxUsers: update.MaxUsers, FailureThreshold: update.FailureThreshold, CheckIntervalSeconds: update.CheckIntervalSeconds,
		Name:     strings.TrimSpace(update.Name),
		ProxyURL: proxyutil.NormalizeURL(update.ProxyURL),
		Enabled:  update.Enabled,
		Scope:    strings.ToLower(strings.TrimSpace(update.Scope)),
		Priority: update.Priority,
		Note:     strings.TrimSpace(update.Note),
	}
	if errCapacity := validateCapacity(normalized.MaxUsers, normalized.FailureThreshold, normalized.CheckIntervalSeconds); errCapacity != nil {
		return normalized, errCapacity
	}
	if normalized.MaxUsers > 0 && !proxyutil.ValidSOCKS5(normalized.ProxyURL) {
		return normalized, ErrInvalidSOCKS5
	}
	if normalized.Name == "" {
		return normalized, fmt.Errorf("name is required")
	}
	if normalized.ProxyURL == "" {
		return normalized, fmt.Errorf("proxy_url is required")
	}
	if errValidate := validateProxyPoolURL(normalized.ProxyURL); errValidate != nil {
		return normalized, errValidate
	}
	if normalized.Scope == "" {
		normalized.Scope = ProxyPoolScopeGlobal
	}
	if normalized.Scope != ProxyPoolScopeGlobal {
		return normalized, fmt.Errorf("unsupported proxy pool scope %q", normalized.Scope)
	}
	return normalized, nil
}

func proxyPoolPatchUpdates(patch ProxyPoolPatch) (map[string]any, error) {
	updates := make(map[string]any)
	capacity, threshold, interval := 0, 1, 0
	if patch.MaxUsers != nil {
		capacity = *patch.MaxUsers
		updates["max_users"] = capacity
	}
	if patch.FailureThreshold != nil {
		threshold = *patch.FailureThreshold
		updates["failure_threshold"] = threshold
	}
	if patch.CheckIntervalSeconds != nil {
		interval = *patch.CheckIntervalSeconds
		updates["check_interval_seconds"] = interval
		updates["next_check_at"] = nil
	}
	if errCapacity := validateCapacity(capacity, threshold, interval); errCapacity != nil {
		return nil, errCapacity
	}
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return nil, fmt.Errorf("name is required")
		}
		updates["name"] = name
	}
	if patch.ProxyURL != nil {
		proxyURL := *patch.ProxyURL
		if proxyURL == "" {
			return nil, fmt.Errorf("proxy_url is required")
		}
		if errValidate := validateProxyPoolURL(proxyURL); errValidate != nil {
			return nil, errValidate
		}
		updates["proxy_url"] = proxyURL
	}
	if patch.Enabled != nil {
		updates["enabled"] = *patch.Enabled
	}
	if patch.Scope != nil {
		scope := strings.ToLower(strings.TrimSpace(*patch.Scope))
		if scope != "" && scope != ProxyPoolScopeGlobal {
			return nil, fmt.Errorf("unsupported proxy pool scope %q", scope)
		}
		if scope != "" {
			updates["scope"] = scope
		}
	}
	if patch.Priority != nil {
		updates["priority"] = *patch.Priority
	}
	if patch.Note != nil {
		updates["note"] = strings.TrimSpace(*patch.Note)
	}
	return updates, nil
}

func validateProxyPoolURL(proxyURL string) error {
	setting, errParse := proxyutil.Parse(proxyURL)
	if errParse != nil {
		return fmt.Errorf("invalid proxy_url")
	}
	if setting.Mode != proxyutil.ModeProxy || setting.URL == nil {
		return fmt.Errorf("proxy_url must include a supported proxy scheme and host")
	}
	return nil
}

func proxyPoolEnabledOrDefault(enabled *bool) bool {
	if enabled == nil {
		return true
	}
	return *enabled
}
