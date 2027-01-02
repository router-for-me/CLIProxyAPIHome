package cluster

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"gorm.io/driver/postgres"
)

func TestHomeDiscoverySuppressesDuplicateChanges(t *testing.T) {
	ctx := t.Context()
	f := newRebalanceFixture(t, 0)
	handler := f.handlers[0]
	full, initial, errRead := handler.ClusterNodes(ctx, nil)
	if errRead != nil || len(full) == 0 || len(initial) != 3 {
		t.Fatalf("initial snapshot contains %d Homes: %v", len(initial), errRead)
	}
	if errCount := f.coordinators[0].UpdateClientCount(ctx, 9); errCount != nil {
		t.Fatal(errCount)
	}
	if errBeat := f.coordinators[1].publishHeartbeat(ctx, f.homes[1]); errBeat != nil {
		t.Fatal(errBeat)
	}
	payload, current, errRead := handler.ClusterNodes(ctx, initial)
	if errRead != nil || payload != nil || !maps.Equal(initial, current) {
		t.Fatalf("load and heartbeat changes caused an early update: %s, %v", payload, errRead)
	}
	if periodic, _, errPeriodic := handler.ClusterNodes(ctx, nil); errPeriodic != nil || len(periodic) == 0 {
		t.Fatalf("periodic snapshot was suppressed: %v", errPeriodic)
	}
	// A rolling restart can complete entirely within the debounce window.
	b := f.homes[1]
	if errRetire := f.coordinators[1].RetireHomeIncarnation(ctx); errRetire != nil {
		t.Fatal(errRetire)
	}
	replacement, errRegister := f.repo.RegisterHomeIncarnation(ctx, b.IP, b.Port, nil)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	if errBeat := f.repo.heartbeatHomeIncarnation(ctx, replacement, &ClusterNodeRecord{}); errBeat != nil {
		t.Fatal(errBeat)
	}
	payload, current, errRead = handler.ClusterNodes(ctx, initial)
	if errRead != nil || len(payload) == 0 || len(current) != 3 || maps.Equal(initial, current) {
		t.Fatalf("replacement at the same address was suppressed: %s, %v", payload, errRead)
	}
	if duplicate, _, errDuplicate := handler.ClusterNodes(ctx, current); errDuplicate != nil || duplicate != nil {
		t.Fatalf("duplicate restart notification produced %s, %v", duplicate, errDuplicate)
	}
}

func TestHomeDiscoveryDetectsHeartbeatExpiryOnFollower(t *testing.T) {
	ctx := t.Context()
	f := newRebalanceFixture(t, 0)
	changes := 0
	follower := NewCoordinator(f.repo, NodeIdentity{IP: "10.0.0.4", Port: 8327}, CoordinatorOptions{
		OnHomesChanged: func() { changes++ },
	})
	if errInit := follower.Initialize(ctx); errInit != nil {
		t.Fatal(errInit)
	}
	defer follower.setMaster(false)
	home, _ := follower.HomeIncarnation()
	check := func(want int) {
		t.Helper()
		if errBeat := follower.heartbeatAndElect(ctx, home); errBeat != nil {
			t.Fatal(errBeat)
		}
		if follower.IsMaster() || changes != want {
			t.Fatalf("master=%t changes=%d, want follower with %d changes", follower.IsMaster(), changes, want)
		}
	}
	check(0)
	if errCount := f.coordinators[1].UpdateClientCount(ctx, 12); errCount != nil {
		t.Fatal(errCount)
	}
	check(0)
	// Simulate a crash without sending a retirement or a notification.
	b := f.homes[1]
	if errExpire := f.repo.db.Model(&HomeProcessIncarnationRecord{}).Where("home_ip = ?", b.IP).
		Update("last_seen_at", b.StartedAt.Add(-time.Minute)).Error; errExpire != nil {
		t.Fatal(errExpire)
	}
	check(1)
	check(1)
	if errBeat := f.coordinators[1].publishHeartbeat(ctx, b); errBeat != nil {
		t.Fatal(errBeat)
	}
	check(2)
}

func TestHomeDiscoveryPostgresNotifications(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	pool, errPool := repo.db.DB()
	if errPool != nil {
		t.Fatal(errPool)
	}
	pool.SetMaxOpenConns(1)
	f := seedRebalanceFixture(t, repo, 0)
	cfg := PGSQLConfig{PostgresURI: repo.db.Dialector.(*postgres.Dialector).DSN}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	changes := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		cfg.WatchHomeChanges(ctx, func() {
			select {
			case changes <- struct{}{}:
			default:
			}
		})
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("database listener did not exit after cancellation")
		}
	}()
	var previous HomeSet
	await := func(want int) {
		t.Helper()
		for {
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for a change to %d Homes: %v", want, ctx.Err())
			case <-changes:
			}
			payload, homes, errRead := f.handlers[0].ClusterNodes(ctx, previous)
			if errRead != nil {
				t.Fatal(errRead)
			}
			if len(payload) > 0 && len(homes) == want {
				previous = homes
				return
			}
		}
	}
	await(3) // LISTEN committed, initial synchronization.
	if errRetire := f.coordinators[1].RetireHomeIncarnation(ctx); errRetire != nil {
		t.Fatal(errRetire)
	}
	await(2)
	if errFence := repo.FenceHomeIncarnation(ctx, f.homes[2], "test"); errFence != nil {
		t.Fatal(errFence)
	}
	await(1)
	restarted := NewCoordinator(repo, NodeIdentity{IP: f.homes[1].IP, Port: f.homes[1].Port}, CoordinatorOptions{})
	if errInit := restarted.Initialize(ctx); errInit != nil {
		t.Fatal(errInit)
	}
	defer restarted.setMaster(false)
	restarted.AnnounceReady(ctx)
	await(2)
}

func TestHomeDiscoveryPostgresOnlySignalsPublishedTransitions(t *testing.T) {
	repo := newPostgresQuiescenceRepository(t)
	pool, errPool := repo.db.DB()
	if errPool != nil {
		t.Fatal(errPool)
	}
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	listener, errConnect := pgx.Connect(ctx, repo.db.Dialector.(*postgres.Dialector).DSN)
	if errConnect != nil {
		t.Fatal(errConnect)
	}
	defer func() {
		if errClose := listener.Close(ctx); errClose != nil {
			t.Error(errClose)
		}
	}()
	if _, errListen := listener.Exec(ctx, "LISTEN "+homeDiscoveryChannel); errListen != nil {
		t.Fatal(errListen)
	}
	var sender uint32
	if errPID := pool.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&sender); errPID != nil {
		t.Fatal(errPID)
	}
	// A marker from the same session delimits notifications without sleeps.
	// Ignore unrelated writers sharing the same test database.
	check := func(want int) {
		t.Helper()
		if _, errMark := pool.ExecContext(ctx, "SELECT pg_notify($1, 'marker')", homeDiscoveryChannel); errMark != nil {
			t.Fatal(errMark)
		}
		got := 0
		for {
			event, errWait := listener.WaitForNotification(ctx)
			if errWait != nil {
				t.Fatal(errWait)
			}
			if event.PID != sender {
				continue
			}
			if event.Payload == "marker" {
				break
			}
			got++
		}
		if got != want {
			t.Fatalf("notifications = %d, want %d", got, want)
		}
	}
	f := seedRebalanceFixture(t, repo, 0)
	check(0)
	f.coordinators[0].AnnounceReady(ctx)
	check(1)
	if errBeat := f.coordinators[0].publishHeartbeat(ctx, f.homes[0]); errBeat != nil {
		t.Fatal(errBeat)
	}
	if errCount := f.coordinators[0].UpdateClientCount(ctx, 7); errCount != nil {
		t.Fatal(errCount)
	}
	unpublished, errRegister := repo.RegisterHomeIncarnation(ctx, f.homes[0].IP, f.homes[0].Port, nil)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	if errRetire := repo.RetireHomeIncarnation(ctx, unpublished); errRetire != nil {
		t.Fatal(errRetire)
	}
	check(0)
	for range 2 {
		if errFence := repo.FenceHomeIncarnation(ctx, f.homes[1], "test"); errFence != nil {
			t.Fatal(errFence)
		}
	}
	check(1)
}
