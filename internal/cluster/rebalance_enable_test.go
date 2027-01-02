package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestRebalanceEnablePreservesLifetimeAndCooldown(t *testing.T) {
	for _, backend := range []struct {
		name string
		repo func(*testing.T) *Repository
	}{
		{"sqlite", newCredentialFoundationTestRepository}, {"postgres", newPostgresQuiescenceRepository},
	} {
		t.Run(backend.name, func(t *testing.T) {
			f := seedRebalanceFixture(t, backend.repo(t), 1)
			ctx := t.Context()
			l := f.lifetimes[0]
			member := f.members[0]
			before := CPARebalanceClientRecord{
				Fingerprint: l.Fingerprint, ConnectedAt: l.ConnectedAt, LatencyConnectedAt: l.ConnectedAt,
				OptimizationEligibleAt: l.ConnectedAt.Add(time.Hour), NextEligibleAt: l.ConnectedAt.Add(time.Minute),
				FailureBackoff: 2 * time.Minute, FailedTarget: "unreachable", TargetRetryAt: l.ConnectedAt.Add(2 * time.Minute),
				UpdatedAt: l.ConnectedAt.Add(-time.Hour),
			}
			if errSave := f.repo.db.Save(&before).Error; errSave != nil {
				t.Fatal(errSave)
			}
			check := func(want time.Time, changed bool) {
				t.Helper()
				var got CPARebalanceClientRecord
				if errFind := f.repo.db.First(&got, "fingerprint = ?", l.Fingerprint).Error; errFind != nil {
					t.Fatal(errFind)
				}
				if !got.ConnectedAt.Equal(want) || !got.LatencyConnectedAt.Equal(before.LatencyConnectedAt) ||
					!got.OptimizationEligibleAt.Equal(before.OptimizationEligibleAt) || !got.NextEligibleAt.Equal(before.NextEligibleAt) ||
					got.FailureBackoff != before.FailureBackoff || got.FailedTarget != before.FailedTarget || !got.TargetRetryAt.Equal(before.TargetRetryAt) ||
					got.UpdatedAt.Equal(before.UpdatedAt) == changed {
					t.Fatalf("unexpected registration state: %+v", got)
				}
			}
			reject := func(lifetime ConnectionLifetime, want error) {
				t.Helper()
				_, errHandle := f.handlers[1].HandleRebalance(ctx, lifetime, []string{"CLUSTER", "BALANCE", "ENABLE"})
				if !errors.Is(errHandle, want) {
					t.Fatalf("ENABLE error = %v, want %v", errHandle, want)
				}
			}
			for _, change := range []func(*ConnectionLifetime){
				func(v *ConnectionLifetime) { v.Controlled = false },
				func(v *ConnectionLifetime) { v.Home = f.homes[0] },
				func(v *ConnectionLifetime) { v.Home.StartedAt = v.Home.StartedAt.Add(time.Second) },
				func(v *ConnectionLifetime) { v.ConnectedAt = v.ConnectedAt.Add(time.Second) },
				func(v *ConnectionLifetime) { v.Fingerprint = "missing" },
				func(v *ConnectionLifetime) { v.Fingerprint += " " },
			} {
				bad := l
				change(&bad)
				reject(bad, ErrConcurrencyNodeUnavailable)
			}
			if backend.name == "postgres" {
				bad := l
				bad.ConnectedAt = bad.ConnectedAt.Add(time.Nanosecond)
				reject(bad, ErrConcurrencyNodeUnavailable)
			}
			for _, tc := range []struct {
				column         string
				invalid, valid any
				want           error
			}{
				{"state", MembershipStateCanceling, MembershipStateActive, ErrConcurrencyNodeUnavailable},
				{"protocol_version", 0, 1, ErrConcurrencyProtocolRequired},
			} {
				if errSet := f.repo.db.Model(&member).Update(tc.column, tc.invalid).Error; errSet != nil {
					t.Fatal(errSet)
				}
				reject(l, tc.want)
				if errRestore := f.repo.db.Model(&member).Update(tc.column, tc.valid).Error; errRestore != nil {
					t.Fatal(errRestore)
				}
			}
			owner := f.repo.db.Model(&HomeProcessIncarnationRecord{}).Where("home_ip = ? AND home_port = ? AND started_at = ?", l.Home.IP, l.Home.Port, l.Home.StartedAt)
			if errSet := owner.Update("state", HomeIncarnationFenced).Error; errSet != nil {
				t.Fatal(errSet)
			}
			reject(l, ErrConcurrencyNodeUnavailable)
			if errSet := owner.Update("state", HomeIncarnationActive).Error; errSet != nil {
				t.Fatal(errSet)
			}
			check(l.ConnectedAt, false)
			memberNew, errSubscribe := f.repo.SubscribeMembership(ctx, SubscribeMembershipRequest{
				Fingerprint: l.Fingerprint, NodeID: member.NodeID, Home: f.homes[0], ProtocolVersion: 1, LifecycleConfigRevision: member.LifecycleConfigRevision, Takeover: true,
			})
			if errSubscribe != nil {
				t.Fatal(errSubscribe)
			}
			next := ConnectionLifetime{Fingerprint: l.Fingerprint, ConnectedAt: memberNew.ConnectedAt, Home: f.homes[0], Controlled: true}
			for range 2 {
				if !rebalanceTestCommand(t, f.handlers[0], next, "ENABLE") {
					t.Fatal("current owner rejected")
				}
			}
			reject(l, ErrConcurrencyNodeUnavailable)
			check(next.ConnectedAt, true)

			// A missing legacy singleton must still be recovered without resetting cooldowns.
			if errDelete := f.repo.db.Delete(&ClusterMasterGateRecord{}, "id = ?", 1).Error; errDelete != nil {
				t.Fatal(errDelete)
			}
			if !rebalanceTestCommand(t, f.handlers[0], next, "ENABLE") {
				t.Fatal("registration did not recover the legacy guard")
			}
			if errGuard := f.repo.db.First(&ClusterMasterGateRecord{}, "id = ?", 1).Error; errGuard != nil {
				t.Fatal(errGuard)
			}
			check(next.ConnectedAt, true)
		})
	}
}

func TestPostgresRebalanceEnableBypassesPlanner(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 1)
	ctx := t.Context()
	l := f.lifetimes[0]
	if errDelete := f.repo.db.Delete(&CPARebalanceClientRecord{}, "fingerprint = ?", l.Fingerprint).Error; errDelete != nil {
		t.Fatal(errDelete)
	}
	if errHold := f.repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, _, errLock := lockRebalanceGate(tx); errLock != nil {
			return errLock
		}
		if _, _, errFence := lockMasterGate(tx); errFence != nil {
			return errFence
		}
		// Pooled first registration and a pinned retry must both finish
		// while the planner still owns the mutex and election fence.
		if !rebalanceTestCommand(t, f.handlers[1], l, "ENABLE") {
			t.Fatal("first registration failed")
		}
		if errConn := f.repo.db.WithContext(ctx).Connection(func(conn *gorm.DB) error {
			handler := *f.handlers[1]
			handler.repo = NewRepository(conn)
			_, errEnable := handler.HandleRebalance(ctx, l, []string{"CLUSTER", "BALANCE", "ENABLE"})
			return errEnable
		}); errConn != nil {
			return errConn
		}
		return tx.Exec("SELECT 1 FROM cpa_node_membership WHERE certificate_fingerprint = ? FOR UPDATE NOWAIT", l.Fingerprint).Error
	}); errHold != nil {
		t.Fatal(errHold)
	}
	var client CPARebalanceClientRecord
	if errRead := f.repo.db.First(&client, "fingerprint = ?", l.Fingerprint).Error; errRead != nil || !client.ConnectedAt.Equal(l.ConnectedAt) {
		t.Fatalf("registration did not commit: %v", errRead)
	}
}

func TestPostgresRebalanceEnableOneExchange(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 1)
	pool, errDB := f.repo.db.DB()
	if errDB != nil {
		t.Fatal(errDB)
	}
	pool.SetMaxOpenConns(1)
	var wire bytes.Buffer
	trace := func(enable bool) error {
		return f.repo.db.Connection(func(tx *gorm.DB) error {
			return tx.Statement.ConnPool.(*sql.Conn).Raw(func(raw any) error {
				frontend := raw.(*lifecyclePostgresConn).Conn.Conn().PgConn().Frontend()
				if enable {
					frontend.Trace(&wire, pgproto3.TracerOptions{SuppressTimestamps: true})
				} else {
					frontend.Untrace()
				}
				return nil
			})
		})
	}
	if errTrace := trace(true); errTrace != nil {
		t.Fatal(errTrace)
	}
	if !rebalanceTestCommand(t, f.handlers[1], f.lifetimes[0], "ENABLE") {
		t.Fatal("registration failed")
	}
	if errTrace := trace(false); errTrace != nil {
		t.Fatal(errTrace)
	}
	if strings.Count(wire.String(), "B\tReadyForQuery\t") != 1 || strings.Count(wire.String(), "B\tParseComplete\t") != 2 || strings.Contains(wire.String(), "cluster_rebalance_gate") {
		t.Fatal("expected limits and registration in one exchange without the plan mutex")
	}
}

func TestPostgresRebalanceEnableLockRefusalRequiresCurrentOwner(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 1)
	l := f.lifetimes[0]
	for _, held := range []string{"membership", "home", "legacy gate", "client"} {
		t.Run(held, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if errHold := f.repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				q := tx.Clauses(clause.Locking{Strength: "UPDATE"})
				var errLock error
				switch held {
				case "membership":
					errLock = q.First(&CPANodeMembershipRecord{}, "certificate_fingerprint = ?", l.Fingerprint).Error
				case "home":
					errLock = q.First(&HomeProcessIncarnationRecord{}, "home_ip = ?", l.Home.IP).Error
				case "legacy gate":
					errLock = q.First(&ClusterMasterGateRecord{}, "id = ?", 1).Error
				case "client":
					errLock = q.First(&CPARebalanceClientRecord{}, "fingerprint = ?", l.Fingerprint).Error
				}
				if errLock != nil {
					return errLock
				}
				_, errEnable := f.handlers[1].HandleRebalance(ctx, l, []string{"CLUSTER", "BALANCE", "ENABLE"})
				if held == "membership" || held == "home" {
					if !errors.Is(errEnable, ErrConcurrencyNodeUnavailable) {
						t.Fatalf("unverified ownership returned %v", errEnable)
					}
				} else if FormatRESPError(errEnable) != "ERR rebalance_enable_busy" {
					t.Fatalf("unexpected lock refusal: %v", errEnable)
				}
				return nil
			}); errHold != nil {
				t.Fatal(errHold)
			}
			if !rebalanceTestCommand(t, f.handlers[1], l, "ENABLE") {
				t.Fatal("registration did not recover")
			}
		})
	}
}

func TestPostgresRebalanceEnableKeepsConcurrentClientChanges(t *testing.T) {
	f := seedRebalanceFixture(t, newPostgresQuiescenceRepository(t), 2)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	l := f.lifetimes[0]
	next := l.ConnectedAt.Add(time.Minute)
	result := make(chan error, 1)
	if errWrite := f.repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Simulate a still-uncommitted plan completion and latency update.
		if errUpdate := tx.Model(&CPARebalanceClientRecord{}).Where("fingerprint = ?", l.Fingerprint).
			Updates(map[string]any{"failure_backoff": time.Minute, "next_eligible_at": next, "latency_connected_at": l.ConnectedAt}).Error; errUpdate != nil {
			return errUpdate
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, errEnable := f.handlers[1].HandleRebalance(ctx, l, []string{"CLUSTER", "BALANCE", "ENABLE"})
			result <- errEnable
		}()
		t.Cleanup(func() { cancel(); <-done })
		// The fast path borrows its own pooled backend. Observe it from the
		// holder instead of pinning it to a different transaction implementation.
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case errEnable := <-result:
				t.Fatalf("registration did not wait for the client row: %v", errEnable)
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				var blocked bool
				if errCheck := tx.Raw("SELECT EXISTS (SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))").Scan(&blocked).Error; errCheck != nil {
					return errCheck
				}
				if blocked {
					errTakeover := f.repo.db.WithContext(ctx).Exec("SELECT 1 FROM cpa_node_membership WHERE certificate_fingerprint = ? FOR UPDATE NOWAIT", l.Fingerprint).Error
					if !rebalanceLockUnavailable(errTakeover) {
						t.Fatalf("waiting registration did not pin its membership: %v", errTakeover)
					}
					// Other clients must remain independent while the first waits.
					_, errOther := f.handlers[1].HandleRebalance(ctx, f.lifetimes[1], []string{"CLUSTER", "BALANCE", "ENABLE"})
					return errOther
				}
			}
		}
	}); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errEnable := <-result; errEnable != nil {
		t.Fatal(errEnable)
	}
	var got CPARebalanceClientRecord
	if errRead := f.repo.db.First(&got, "fingerprint = ?", l.Fingerprint).Error; errRead != nil {
		t.Fatal(errRead)
	}
	if got.FailureBackoff != time.Minute || !got.NextEligibleAt.Equal(next) || !got.LatencyConnectedAt.Equal(l.ConnectedAt) {
		t.Fatalf("registration overwrote a concurrent change: %+v", got)
	}
}
