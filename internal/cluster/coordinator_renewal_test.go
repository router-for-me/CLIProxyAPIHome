package cluster

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

func TestElectionRenewalTimeoutRetainsOnlyOriginalLease(t *testing.T) {
	for _, backend := range []struct {
		name string
		repo func(*testing.T) *Repository
	}{{"sqlite", newCredentialFoundationTestRepository}, {"postgres", newPostgresQuiescenceRepository}} {
		t.Run(backend.name, func(t *testing.T) {
			f := seedRebalanceFixture(t, backend.repo(t), 0)
			owner, home := f.coordinators[0], f.homes[0]
			deadline, generation, epoch := owner.masterDeadline, owner.masterLease, owner.currentElectionEpoch()
			term, until, lastSuccess := owner.masterTerm, owner.masterLeaseUntil, owner.lastElectionSuccess
			var changes []bool
			owner.SetOnMasterChanged(func(master bool) { changes = append(changes, master) })
			defer owner.SetOnMasterChanged(nil)
			// Fail after the lease write but before the flag repair can commit.
			fail := true
			if errRegister := f.repo.db.Callback().Update().After("gorm:update").Register("test:rollback-renewal", func(tx *gorm.DB) {
				if fail && tx.Statement.Table == "cluster" {
					tx.AddError(errMasterGateWorkTimeout)
				}
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			for attempt := 1; attempt <= 2; attempt++ {
				if errBeat := owner.heartbeatAndElect(t.Context(), home); errBeat != nil {
					t.Fatal(errBeat)
				}
				if !owner.IsMaster() || owner.electionFailures != attempt || len(changes) != 0 {
					t.Fatalf("renewal interrupted leadership: failures=%d changes=%v", owner.electionFailures, changes)
				}
				if owner.masterDeadline != deadline || owner.masterLease != generation || owner.currentElectionEpoch() != epoch || owner.lastElectionSuccess != lastSuccess {
					t.Fatal("failed renewal replaced the timer, epoch or last success")
				}
				var gate ClusterMasterGateRecord
				if errRead := f.repo.db.First(&gate, 1).Error; errRead != nil || gate.Term != term || !gate.LeaseUntil.Equal(until) {
					t.Fatalf("failed renewal changed persisted lease: %+v %v", gate, errRead)
				}
			}
			// The original timer must still be authoritative, even after repeated failures.
			owner.expireMasterLease(generation)
			if owner.IsMaster() || len(changes) != 1 || changes[0] {
				t.Fatal("original expiry did not demote the retained owner")
			}
			if errBeat := owner.heartbeatAndElect(t.Context(), home); errBeat != nil || owner.IsMaster() {
				t.Fatalf("failed election reactivated an expired local lease: %v", errBeat)
			}
			fail = false
			if errBeat := owner.heartbeatAndElect(t.Context(), home); errBeat != nil || !owner.IsMaster() || owner.electionFailures != 0 || len(changes) != 2 || !changes[1] {
				t.Fatalf("successful election did not restore authority: changes=%v err=%v", changes, errBeat)
			}
		})
	}
}

func TestPostgresElectionRenewalStatementTimeout(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 0)
	owner, home := f.coordinators[0], f.homes[0]
	deadline, generation := owner.masterDeadline, owner.masterLease
	var statementErr error
	if errRegister := f.repo.db.Callback().Update().After("gorm:update").Register("test:stall-flag-repair", func(tx *gorm.DB) {
		if tx.Statement.Table != "cluster" || statementErr != nil {
			return
		}
		statementErr = tx.Session(&gorm.Session{NewDB: true}).Exec("SELECT pg_sleep(2)").Error
		tx.AddError(statementErr)
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	if errBeat := owner.heartbeatAndElect(t.Context(), home); errBeat != nil {
		t.Fatal(errBeat)
	}
	var pgErr *pgconn.PgError
	if !errors.As(statementErr, &pgErr) || pgErr.Code != postgresQueryCanceled {
		t.Fatalf("expected PostgreSQL statement timeout, got %v", statementErr)
	}
	if !owner.IsMaster() || owner.electionFailures != 1 || owner.masterDeadline != deadline || owner.masterLease != generation {
		t.Fatal("statement timeout lost or renewed the original lease")
	}
	if errBeat := owner.heartbeatAndElect(t.Context(), home); errBeat != nil || !owner.IsMaster() || owner.electionFailures != 0 || owner.masterLease == generation {
		t.Fatalf("next heartbeat did not renew the lease: %v", errBeat)
	}
}

func TestElectionRenewalProofFailsClosed(t *testing.T) {
	for _, scenario := range []string{"fenced", "replaced", "term", "shortened", "expired", "duplicate", "unavailable", "demotion", "not timeout", "mixed timeout"} {
		t.Run(scenario, func(t *testing.T) {
			f := newRebalanceFixture(t, 0)
			owner, home := f.coordinators[0], f.homes[0]
			db := f.repo.db
			var wantErr error
			if scenario == "mixed timeout" {
				// A concurrent deadline must not mask a permanent election failure.
				wantErr = errors.New("non-timeout error")
			}
			if errRegister := db.Callback().Update().After("gorm:update").Register("test:fail-renewal", func(tx *gorm.DB) {
				if trace, ok := tx.Logger.(*gateTransactionTrace); ok && trace.operation == "election" && tx.Statement.Table == "cluster" {
					switch scenario {
					case "not timeout":
						tx.AddError(&pgconn.PgError{Code: "40001"})
					case "mixed timeout":
						tx.AddError(errors.Join(wantErr, errMasterGateWorkTimeout))
					default:
						tx.AddError(context.DeadlineExceeded)
					}
				}
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			// Change durable state after rollback, before the independent read.
			checked := false
			if errRegister := db.Callback().Row().Before("gorm:row").Register("test:invalidate-proof", func(tx *gorm.DB) {
				if !strings.Contains(strings.Join(tx.Statement.Selects, " "), "process_seen_at") {
					return
				}
				checked = true
				if deadline, ok := tx.Statement.Context.Deadline(); !ok || time.Until(deadline) > masterGateWorkBudget {
					t.Error("lease confirmation has no short deadline")
				}
				var errChange error
				switch scenario {
				case "fenced":
					errChange = db.Model(&HomeProcessIncarnationRecord{}).Where("home_ip = ?", home.IP).UpdateColumn("state", HomeIncarnationFenced).Error
				case "replaced":
					errChange = db.Model(&ClusterNodeRecord{}).Where("ip = ?", home.IP).UpdateColumn("started_at", home.StartedAt.Add(time.Second)).Error
				case "term":
					errChange = db.Model(&ClusterMasterGateRecord{ID: 1}).UpdateColumn("term", owner.masterTerm+1).Error
				case "shortened":
					errChange = db.Model(&ClusterMasterGateRecord{ID: 1}).UpdateColumn("lease_until", owner.masterLeaseUntil.Add(-time.Second)).Error
				case "expired":
					errChange = db.Model(&ClusterMasterGateRecord{ID: 1}).UpdateColumn("lease_until", time.Unix(1, 0)).Error
				case "duplicate":
					errChange = db.Model(&ClusterNodeRecord{}).Where("ip = ?", f.homes[1].IP).UpdateColumn("is_master", true).Error
				case "unavailable":
					tx.AddError(errors.New("failed verification read"))
				case "demotion":
					owner.setMaster(false)
				}
				if errChange != nil {
					t.Fatal(errChange)
				}
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			if errBeat := owner.heartbeatAndElect(t.Context(), home); !errors.Is(errBeat, wantErr) || owner.IsMaster() || checked != (scenario != "not timeout" && scenario != "mixed timeout") {
				t.Fatalf("unsafe renewal: checked=%t master=%t err=%v", checked, owner.IsMaster(), errBeat)
			}
		})
	}
}
