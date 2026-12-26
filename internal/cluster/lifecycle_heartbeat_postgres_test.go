package cluster

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestPostgresCPAHeartbeatLifetimeChecks(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	var trace *gateTransactionTrace
	if errRegister := repo.db.Callback().Query().Before("gorm:query").Register("test:heartbeat-trace", func(tx *gorm.DB) {
		trace, _ = tx.Logger.(*gateTransactionTrace)
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	member := repo.db.Model(&CPANodeMembershipRecord{}).Where("certificate_fingerprint = ?", lifetime.Fingerprint)
	home := repo.db.Model(&HomeProcessIncarnationRecord{}).Where("home_ip = ?", lifetime.Home.IP)
	read := func() CPANodeMembershipRecord {
		t.Helper()
		var m CPANodeMembershipRecord
		if errRead := repo.db.First(&m, "certificate_fingerprint = ?", lifetime.Fingerprint).Error; errRead != nil {
			t.Fatal(errRead)
		}
		return m
	}
	check := func(candidate ConnectionLifetime, want error, lockedMember, lockedHome bool) {
		t.Helper()
		before := read()
		trace = nil
		if errRefresh := repo.RefreshCPALiveness(ctx, candidate); !errors.Is(errRefresh, want) {
			t.Fatalf("heartbeat error = %v, want %v", errRefresh, want)
		}
		if trace == nil || trace.sqlCount != 1 || trace.heartbeatSQL <= 0 || trace.heartbeatDB <= 0 ||
			trace.membershipLock.acquiredAt.IsZero() == lockedMember || trace.homeLock.acquiredAt.IsZero() == lockedHome {
			t.Fatalf("unexpected heartbeat trace: %+v", trace)
		}
		after := read()
		if want != nil && (!before.LastSeenAt.Equal(after.LastSeenAt) || !before.UpdatedAt.Equal(after.UpdatedAt)) {
			t.Fatal("rejected heartbeat changed timestamps")
		}
		if want == nil && (!after.LastSeenAt.After(before.LastSeenAt) || !after.LastSeenAt.Equal(after.UpdatedAt)) {
			t.Fatal("heartbeat did not apply a single fresh timestamp")
		}
	}
	if errSeed := member.UpdateColumns(map[string]any{"last_seen_at": databaseTestTime, "home_ip": "\u3000" + lifetime.Home.IP + "\t"}).Error; errSeed != nil {
		t.Fatal(errSeed)
	}
	candidate := lifetime
	candidate.Home.IP = " " + candidate.Home.IP + " "
	candidate.Fingerprint += " "
	check(candidate, nil, true, true)
	candidate = lifetime
	candidate.Fingerprint += "-missing"
	check(candidate, ErrMembershipNotActive, false, false)
	candidate = lifetime
	candidate.ConnectedAt = candidate.ConnectedAt.Add(time.Nanosecond)
	check(candidate, ErrMembershipNotActive, true, false)
	candidate = lifetime
	candidate.Home.StartedAt = candidate.Home.StartedAt.Add(time.Nanosecond)
	check(candidate, ErrMembershipNotActive, true, false)
	candidate = lifetime
	candidate.Home.IP += "-other"
	check(candidate, ErrMembershipNotActive, true, false)
	candidate = lifetime
	candidate.Home.Port++
	check(candidate, ErrMembershipNotActive, true, false)
	if errRetire := home.Update("state", HomeIncarnationRetired).Error; errRetire != nil {
		t.Fatal(errRetire)
	}
	check(lifetime, ErrHomeIncarnationInactive, true, true)
	if errDelete := home.Delete(&HomeProcessIncarnationRecord{}).Error; errDelete != nil {
		t.Fatal(errDelete)
	}
	check(lifetime, ErrHomeIncarnationNotFound, true, false)
}

func TestPostgresCPAHeartbeatRechecksLockedRows(t *testing.T) {
	for _, scenario := range []string{"home-wait", "fenced", "canceling", "replaced"} {
		t.Run(scenario, func(t *testing.T) {
			repo, ctx, lifetime := newPostgresLifecycleFixture(t)
			holder := beginTimestampLockHolder(t, ctx, repo)
			var before CPANodeMembershipRecord
			if errRead := repo.db.First(&before, "certificate_fingerprint = ?", lifetime.Fingerprint).Error; errRead != nil {
				t.Fatal(errRead)
			}
			var want error
			switch scenario {
			case "home-wait", "fenced":
				var home HomeProcessIncarnationRecord
				if errLock := holder.Clauses(clause.Locking{Strength: "UPDATE"}).First(&home, "home_ip = ?", lifetime.Home.IP).Error; errLock != nil {
					t.Fatal(errLock)
				}
				if scenario == "fenced" {
					if errFence := holder.Model(&home).UpdateColumn("state", HomeIncarnationFenced).Error; errFence != nil {
						t.Fatal(errFence)
					}
					want = ErrHomeIncarnationFenced
				}
			case "canceling", "replaced":
				changes := map[string]any{"state": MembershipStateCanceling}
				if scenario == "replaced" {
					changes = map[string]any{"connected_at": lifetime.ConnectedAt.Add(time.Microsecond)}
				}
				if errChange := holder.Model(&before).UpdateColumns(changes).Error; errChange != nil {
					t.Fatal(errChange)
				}
				want = ErrMembershipNotActive
			}
			observeLifecycleTransitionPID(t, repo)
			observer := &lifecycleTransitionPIDObserver{results: make(chan postgresBackendPIDResult, 1)}
			heartbeatCtx := context.WithValue(ctx, lifecycleTransitionPIDContextKey{}, observer)
			done := make(chan error, 1)
			go func() { done <- repo.RefreshCPALiveness(heartbeatCtx, lifetime) }()
			marker := commitTimestampLockAfterWait(t, ctx, repo, holder, observer.results)
			if errRefresh := <-done; !errors.Is(errRefresh, want) {
				t.Fatalf("heartbeat after lock wait: %v, want %v", errRefresh, want)
			}
			var after CPANodeMembershipRecord
			if errRead := repo.db.First(&after, "certificate_fingerprint = ?", lifetime.Fingerprint).Error; errRead != nil {
				t.Fatal(errRead)
			}
			if want == nil && (after.LastSeenAt.Before(marker) || !after.LastSeenAt.Equal(after.UpdatedAt)) {
				t.Fatal("heartbeat sampled database time before the Home lock")
			}
			if want != nil && (!before.LastSeenAt.Equal(after.LastSeenAt) || !before.UpdatedAt.Equal(after.UpdatedAt)) {
				t.Fatal("stale heartbeat refreshed timestamps")
			}
		})
	}
}
