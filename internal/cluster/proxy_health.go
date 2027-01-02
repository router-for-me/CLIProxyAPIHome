package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPIHome/internal/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

const proxyPoolTestURL = "https://www.google.com/generate_204"

type ProxyImportResult struct {
	Imported   int                `json:"imported"`
	Failed     int                `json:"failed"`
	Duplicates int                `json:"duplicates"`
	Errors     []ProxyImportError `json:"errors"`
}

type ProxyImportError struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

func proxyFingerprint(raw string) string {
	setting, errParse := proxyutil.Parse(raw)
	if errParse != nil || setting.URL == nil {
		return ""
	}
	u := setting.URL
	u.Host = strings.ToLower(u.Host)
	if u.Scheme == "socks5h" {
		u.Scheme = "socks5"
	}
	return hashValue(u.String())
}

func proxyURLCounts(tx *gorm.DB) (map[string]int, error) {
	var urls []string
	if errFind := tx.Model(&ProxyPoolRecord{}).Pluck("proxy_url", &urls).Error; errFind != nil {
		return nil, errFind
	}
	seen := make(map[string]int, len(urls))
	for _, raw := range urls {
		seen[proxyFingerprint(raw)]++
	}
	return seen, nil
}

func (r *Repository) ImportProxies(ctx context.Context, lines []string, settings ProxyPoolUpdate) (ProxyImportResult, error) {
	out := ProxyImportResult{Errors: []ProxyImportError{}}
	if len(lines) == 0 || len(lines) > 1000 {
		return out, errors.New("expected 1 to 1000 lines")
	}
	if settings.FailureThreshold == 0 {
		settings.FailureThreshold = 1
	}
	if errValidate := validateCapacity(settings.MaxUsers, settings.FailureThreshold, settings.CheckIntervalSeconds); errValidate != nil {
		return out, errValidate
	}
	errTx := r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		seen, errList := proxyURLCounts(tx)
		if errList != nil {
			return errList
		}
		var records []ProxyPoolRecord
		for i, line := range lines {
			raw := proxyutil.NormalizeURL(line)
			if raw == "" {
				continue
			}
			if !proxyutil.ValidSOCKS5(raw) {
				out.Failed++
				out.Errors = append(out.Errors, ProxyImportError{Line: i + 1, Reason: "invalid_socks5_url"})
				continue
			}
			digest := proxyFingerprint(raw)
			if seen[digest] != 0 {
				out.Duplicates++
				out.Errors = append(out.Errors, ProxyImportError{Line: i + 1, Reason: "duplicate"})
				continue
			}
			seen[digest]++
			id := billingID("proxy")
			records = append(records, ProxyPoolRecord{ID: id, Name: fmt.Sprintf("SOCKS5-%s", id[len(id)-8:]), ProxyURL: raw,
				Scope: ProxyPoolScopeGlobal, Enabled: true, Priority: settings.Priority, MaxUsers: settings.MaxUsers, CheckIntervalSeconds: settings.CheckIntervalSeconds, FailureThreshold: settings.FailureThreshold})
		}
		out.Imported = len(records)
		if len(records) == 0 {
			return nil
		}
		if errCreate := tx.CreateInBatches(&records, 50).Error; errCreate != nil {
			return errCreate
		}
		if settings.Enabled != nil && !*settings.Enabled {
			ids := make([]string, 0, len(records))
			for _, p := range records {
				ids = append(ids, p.ID)
			}
			return tx.Model(&ProxyPoolRecord{}).Where("id IN ?", ids).Update("enabled", false).Error
		}
		return nil
	})
	if errTx != nil {
		return ProxyImportResult{}, errTx
	}
	return out, nil
}

func (r *Repository) MarkProxyPoolTestResult(ctx context.Context, id, result string, testedAt time.Time) (*ProxyPoolRecord, error) {
	return r.markProxyResult(ctx, id, "", result, testedAt)
}

func (r *Repository) markProxyResult(ctx context.Context, id, expectedURL, result string, testedAt time.Time) (*ProxyPoolRecord, error) {
	if result != ProxyPoolTestResultFailed && result != ProxyPoolTestResultPassed {
		return nil, errors.New("invalid proxy test result")
	}
	var record ProxyPoolRecord
	errTx := r.proxyTransaction(ctx, func(tx *gorm.DB, now time.Time) error {
		if errGet := tx.Where("id = ?", strings.TrimSpace(id)).First(&record).Error; errGet != nil {
			return errGet
		}
		if testedAt.IsZero() {
			testedAt = now
		}
		if expectedURL != "" && proxyutil.NormalizeURL(record.ProxyURL) != proxyutil.NormalizeURL(expectedURL) {
			return ErrProxyUnavailable
		}
		if record.LastTestedAt != nil && record.LastTestedAt.After(testedAt) {
			return nil
		}
		record.LastTestResult = result
		testedAt = testedAt.UTC()
		record.LastTestedAt = &testedAt
		if record.CheckIntervalSeconds > 0 {
			next := now.Add(time.Duration(record.CheckIntervalSeconds) * time.Second)
			record.NextCheckAt = &next
		}
		if result == ProxyPoolTestResultPassed {
			record.HealthStatus = result
			record.ConsecutiveFailures = 0
		} else {
			record.ConsecutiveFailures++
			if record.ConsecutiveFailures >= record.FailureThreshold {
				record.HealthStatus = result
				if errCancel := cancelProxyLogins(tx, []string{record.ID}, now); errCancel != nil {
					return errCancel
				}
			}
		}
		return tx.Save(&record).Error
	})
	return &record, errTx
}

// Do not include transport errors or upstream response bodies in the response.
func (r *Repository) TestProxy(ctx context.Context, p ProxyPoolRecord) (string, string, error) {
	started, errTime := r.CurrentDatabaseTime(ctx)
	if errTime != nil {
		return "", "", errTime
	}
	result, message := ProxyPoolTestResultFailed, "Proxy test failed"
	tr, mode, errBuild := proxyutil.BuildHTTPTransport(p.ProxyURL)
	if errBuild == nil && mode == proxyutil.ModeProxy && tr != nil {
		defer tr.CloseIdleConnections()
		client := http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: proxyutil.SameOriginRedirectPolicy(nil)}
		req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, proxyPoolTestURL, nil)
		if errRequest == nil {
			resp, errDo := client.Do(req)
			if errDo == nil {
				if errClose := resp.Body.Close(); errClose != nil {
					log.Warn("close proxy pool test response body failed")
				}
				if resp.StatusCode >= 200 && resp.StatusCode < 400 {
					result = ProxyPoolTestResultPassed
				}
				message = fmt.Sprintf("Proxy test returned HTTP %d", resp.StatusCode)
			}
		}
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	_, errMark := r.markProxyResult(ctx, p.ID, p.ProxyURL, result, started)
	return result, message, errMark
}

func (c *Coordinator) runProxyChecks(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if c.IsMaster() {
			if errChecks := c.repo.checkDueProxies(ctx); errChecks != nil && ctx.Err() == nil {
				log.Warn("scheduled proxy checks failed")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Repository) checkDueProxies(ctx context.Context) error {
	db, errDB := r.database()
	if errDB != nil {
		return errDB
	}
	now, errNow := DatabaseNow(ctx, db)
	if errNow != nil {
		return errNow
	}
	var due []ProxyPoolRecord
	const predicate = "enabled = ? AND check_interval_seconds > 0 AND (next_check_at IS NULL OR next_check_at <= ?)"
	if errList := db.WithContext(ctx).Where(predicate, true, now).Order("next_check_at ASC NULLS FIRST, id ASC").Limit(64).Find(&due).Error; errList != nil {
		return errList
	}
	var jobs errgroup.Group
	jobs.SetLimit(8)
	for _, p := range due {
		jobs.Go(func() error {
			// The lease also fences a second coordinator during master handover.
			claim := db.WithContext(ctx).Model(&ProxyPoolRecord{}).Where("id = ?", p.ID).Where(predicate, true, now).UpdateColumn("next_check_at", now.Add(time.Minute))
			if claim.Error != nil || claim.RowsAffected == 0 {
				return claim.Error
			}
			_, _, errTest := r.TestProxy(ctx, p)
			return errTest
		})
	}
	return jobs.Wait()
}
