package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CodexRefreshRecord survives auth deletion and lease expiry. It deliberately has
// no auth foreign key or expiry: neither event proves a grant was not consumed.
type CodexRefreshRecord struct {
	Grant     string    `gorm:"column:grant_sha256;primaryKey;size:64"`
	Owner     string    `gorm:"column:owner;not null;size:36"`
	Receipt   JSONB     `gorm:"column:receipt;not null"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

func (CodexRefreshRecord) TableName() string { return "codex_refresh_journal" }

type codexRefreshJournal struct {
	*Repository
	owner string
}

var _ sdkauth.CodexRefreshJournal = (*codexRefreshJournal)(nil)

// CodexRefreshJournal keeps manual, scheduled, and controller refreshes on the
// same database protocol, including across separate RuntimeAdapter instances.
func (a *RuntimeAdapter) CodexRefreshJournal() sdkauth.CodexRefreshJournal {
	if a == nil || a.repo == nil {
		return nil
	}
	return &codexRefreshJournal{Repository: a.repo, owner: uuid.NewString()}
}

func (r *codexRefreshJournal) RefreshClaim(ctx context.Context, key string) (bool, error) {
	db, errDB := r.database()
	if errDB != nil {
		return false, errDB
	}
	record := CodexRefreshRecord{Grant: key, Owner: r.owner, Receipt: JSONB(`{"stage":"pending"}`)}
	result := db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&record)
	if result.Error != nil {
		return false, fmt.Errorf("claim Codex refresh: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	return true, nil
}

func (r *codexRefreshJournal) RefreshRead(ctx context.Context, key string) ([]byte, error) {
	db, errDB := r.database()
	if errDB != nil {
		return nil, errDB
	}
	var record CodexRefreshRecord
	errRead := db.WithContext(ctx).Where("grant_sha256 = ?", key).Take(&record).Error
	if errors.Is(errRead, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if errRead != nil {
		return nil, fmt.Errorf("read Codex refresh receipt: %w", errRead)
	}
	// Home v17 wrote successful receipts under "tokens". Normalize on read so
	// existing backups and live grants remain usable after an upgrade.
	var receipt map[string]json.RawMessage
	if err := json.Unmarshal(record.Receipt, &receipt); err != nil {
		return nil, err
	}
	if tokens := receipt["tokens"]; len(tokens) > 0 && len(receipt["value"]) == 0 {
		receipt["value"] = tokens
		return json.Marshal(receipt)
	}
	return []byte(record.Receipt), nil
}

func (r *codexRefreshJournal) RefreshComplete(ctx context.Context, key string, receipt []byte) error {
	if r.owner == "" {
		return fmt.Errorf("Codex refresh claim owner is required")
	}
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	result := db.WithContext(ctx).Model(&CodexRefreshRecord{}).
		Where("grant_sha256 = ? AND owner = ?", key, r.owner).
		Updates(map[string]any{"receipt": JSONB(receipt), "owner": "", "updated_at": time.Now().UTC()})
	if result.Error != nil {
		return fmt.Errorf("save Codex refresh receipt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("Codex refresh claim is no longer owned")
	}
	return nil
}

func (r *codexRefreshJournal) RefreshRelease(ctx context.Context, key string) error {
	if r.owner == "" {
		return fmt.Errorf("Codex refresh claim owner is required")
	}
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	result := db.WithContext(ctx).Where("grant_sha256 = ? AND owner = ?", key, r.owner).Delete(&CodexRefreshRecord{})
	if result.Error != nil {
		return fmt.Errorf("release unsubmitted Codex refresh: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("Codex refresh claim is no longer owned")
	}
	return nil
}

// Restore only fences that match the credential's grant. A completed journal
// receipt outranks a stale metadata fence, including during snapshot import.
func seedCodexClaim(db *gorm.DB, metadata map[string]any) error {
	key := sdkauth.LegacyCodexGrantClaim(metadata)
	if key == "" {
		return nil
	}
	return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&CodexRefreshRecord{Grant: key, Owner: "", Receipt: JSONB(`{"stage":"pending"}`)}).Error
}

func migrateCodexRefreshOutcomes(db *gorm.DB) error {
	var records []AuthRecord
	return db.Unscoped().Select("uuid", "auth_json").Where("LOWER(TRIM(provider)) = ? AND CAST(auth_json AS TEXT) LIKE ?", "codex", "%codex_refresh_outcomes%").FindInBatches(&records, 100, func(tx *gorm.DB, _ int) error {
		for _, row := range records {
			var auth struct {
				Metadata map[string]any `json:"metadata"`
			}
			if err := json.Unmarshal(row.AuthJSON, &auth); err != nil {
				return err
			}
			if err := seedCodexClaim(db, auth.Metadata); err != nil {
				return err
			}
		}
		return nil
	}).Error
}
