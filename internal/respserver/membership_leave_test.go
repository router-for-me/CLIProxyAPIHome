package respserver

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/subscribe"
)

// Simulate a client closing the socket after the command. The subscription
// receipt must survive this close until final releases have been flushed.
type leaveTestConn struct{ *subscriptionTestConn }

func (c leaveTestConn) Read(p []byte) (int, error) { return c.input.Read(p) }

type lostLeaveACKConn struct {
	leaveTestConn
	beforeWrite func()
}

func (c lostLeaveACKConn) Write([]byte) (int, error) {
	c.beforeWrite()
	return 0, net.ErrClosed
}

func TestMembershipLeaveRequiresExactSubscriptionAndCommittedFence(t *testing.T) {
	ctx := t.Context()
	repo := newSubscriptionTestRepository(t)
	coordinator := cluster.NewCoordinator(repo, cluster.NodeIdentity{IP: "127.0.0.1", Port: 8327}, cluster.CoordinatorOptions{})
	if errInit := coordinator.Initialize(ctx); errInit != nil {
		t.Fatal(errInit)
	}
	t.Cleanup(func() {
		if errRetire := coordinator.RetireHomeIncarnation(context.Background()); errRetire != nil {
			t.Error(errRetire)
		}
	})
	owner, _ := coordinator.HomeIncarnation()
	lifecycle, errLifecycle := repo.LifecycleConfig(ctx)
	if errLifecycle != nil {
		t.Fatal(errLifecycle)
	}
	server := New("", newSubscriptionTestRuntime(t, &blockingConfigAdapter{payload: []byte("host: localhost\n"), loadStarted: make(chan struct{})}))
	server.SetClusterHandler(cluster.NewRESPHandler(coordinator, nil, repo))
	t.Cleanup(func() {
		// Stop the watchdogs for subscriptions deliberately abandoned in this test.
		registry := server.fingerprints
		registry.mu.Lock()
		var lifetimes []cluster.ConnectionLifetime
		for _, entry := range registry.entries {
			lifetimes = append(lifetimes, entry.lifetime)
		}
		registry.mu.Unlock()
		for _, lifetime := range lifetimes {
			if errFence := registry.Fence(context.Background(), lifetime, 0); errFence != nil {
				t.Error(errFence)
			}
		}
	})
	wire := func(args ...string) string {
		conn := leaveTestConn{newSubscriptionTestConn(args...)}
		server.HandleConn(ctx, conn)
		return conn.Output()
	}
	fingerprint := peerCertificateFingerprint(newSubscriptionTestConn())
	rev := strconv.FormatInt(lifecycle.LifecycleConfigRevision, 10)
	const instance = "550e8400-e29b-41d4-a716-446655440000"
	request := func(takeover bool) string {
		t.Helper()
		args := []string{"SUBSCRIBE", "config", rev}
		if takeover {
			args = append(args, "takeover")
		}
		out := wire(append(args, instance, subscribe.ClientHeartbeatV1, subscribe.MembershipLeaveV1)...)
		frames, ack := strings.CutPrefix(out, "*3\r\n$9\r\nsubscribe\r\n$6\r\nconfig\r\n:1\r\n")
		if !ack {
			t.Fatal("missing original subscription ACK")
		}
		reader := bufio.NewReader(strings.NewReader(frames))
		msg, errRead := readRESPArray(reader)
		if errRead != nil || len(msg) != 3 || msg[0] != "message" || msg[1] != subscribe.MembershipLeaveV1 || msg[2] == "" {
			t.Fatal("missing leave receipt on subscription socket")
		}
		cfg, errRead := readRESPArray(reader)
		if errRead != nil || len(cfg) != 3 || cfg[1] != "config" {
			t.Fatal("missing initial config after receipt")
		}
		return msg[2]
	}
	var wakes atomic.Int32
	id, errID := repo.MaxEventID(ctx)
	if errID != nil {
		t.Fatal(errID)
	}
	events := make(chan cluster.ClusterEventRecord, 2)
	watcher := cluster.NewEventWatcherFrom(repo, time.Hour, id, func(_ context.Context, event cluster.ClusterEventRecord) error {
		if event.Scope == "cpa-fence" {
			events <- event
		}
		return nil
	})
	server.SetMembershipLeaveWake(func() { wakes.Add(1); watcher.Wake() })
	reject := func(args ...string) {
		t.Helper()
		if !strings.HasPrefix(wire(args...), "-ERR") {
			t.Fatal("invalid leave accepted")
		}
	}
	reject("CLUSTER", "LEAVE", "bootstrap")
	reject("SUBSCRIBE", "config", rev, subscribe.ClientHeartbeatV1, subscribe.MembershipLeaveV1)
	oldToken := request(false)
	old, errClassify := repo.ClassifyConnection(ctx, fingerprint, owner)
	if errClassify != nil || !old.Controlled {
		t.Fatalf("closing subscription released active membership: %v", errClassify)
	}
	stale, errAccept := server.fingerprints.Accept(ctx, newSubscriptionTestConn(), old)
	if errAccept != nil {
		t.Fatal(errAccept)
	}
	defer func() { _ = stale.Close() }()
	token := request(true)
	if token == oldToken {
		t.Fatal("takeover reused the previous receipt")
	}
	// The token matches the old socket, but the locked database row changed.
	var response bytes.Buffer
	server.handleMembershipLeave(ctx, stale, newSafeWriter(&response), []string{"CLUSTER", "LEAVE", oldToken})
	if !strings.HasPrefix(response.String(), "-ERR") {
		t.Fatal("stale controlled socket canceled a newer membership")
	}
	reject("CLUSTER", "LEAVE", oldToken)
	reject("CLUSTER", "LEAVE", "")
	reject("CLUSTER", "LEAVE", token, "extra")
	other := leaveTestConn{newSubscriptionTestConn("CLUSTER", "LEAVE", token)}
	other.state.PeerCertificates[0].Raw = []byte("different-test-certificate")
	server.HandleConn(ctx, other)
	if !strings.HasPrefix(other.Output(), "-ERR") {
		t.Fatal("another certificate used the current receipt")
	}
	current, errCurrent := repo.ClassifyConnection(ctx, fingerprint, owner)
	if errCurrent != nil || !current.Controlled || current.ConnectedAt.Equal(old.ConnectedAt) || wakes.Load() != 0 {
		t.Fatal("rejected leaves affected the new membership or woke the event watcher")
	}
	if got := wire("CLUSTER", "LEAVE", token); got != "+OK\r\n" {
		t.Fatalf("leave response = %q", got)
	}
	reject("CLUSTER", "LEAVE", token)
	if wakes.Load() != 1 {
		t.Fatal("expected exactly one wake after commit")
	}
	// A wake before Start must not be lost. With a one-hour ticker, only
	// the wake can deliver this event within the test deadline.
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- watcher.Start(watchCtx) }()
	var event cluster.ClusterEventRecord
	select {
	case event = <-events:
	case errWatch := <-done:
		t.Fatalf("watcher stopped: %v", errWatch)
	case <-time.After(respPipeDeadline):
		t.Fatal("leave did not wake the fence consumer")
	}
	cancel()
	if errWatch := <-done; errWatch != nil {
		t.Fatal(errWatch)
	}
	if event.EntityUUID != fingerprint || event.Op != current.ConnectedAt.UTC().Format(time.RFC3339Nano) {
		t.Fatal("wrong membership fenced")
	}
	if errComplete := repo.CompleteFingerprintCancellation(ctx, fingerprint, current.ConnectedAt, event.Version); !errors.Is(errComplete, cluster.ErrFingerprintNotQuiescent) {
		t.Fatalf("leave skipped quiescence: %v", errComplete)
	}
	if errFence := server.FenceFingerprint(ctx, current, event.Version, func() error {
		return repo.AcknowledgeQuiescence(ctx, fingerprint, current.ConnectedAt, event.Version, owner)
	}); errFence != nil {
		t.Fatal(errFence)
	}
	if errComplete := repo.CompleteFingerprintCancellation(ctx, fingerprint, current.ConnectedAt, event.Version); errComplete != nil {
		t.Fatal(errComplete)
	}
	legacy := wire("SUBSCRIBE", "config", rev, instance, subscribe.ClientHeartbeatV1)
	if !strings.HasPrefix(legacy, "*3\r\n$9\r\nsubscribe") || strings.Contains(legacy, subscribe.MembershipLeaveV1) {
		t.Fatal("legacy subscription changed or could not reclaim the closed membership")
	}
	reject("CLUSTER", "LEAVE", token)

	// Losing the reply must not withhold or repeat a committed fence.
	lastToken := request(true)
	attempted := false
	server.HandleConn(ctx, lostLeaveACKConn{
		leaveTestConn: leaveTestConn{newSubscriptionTestConn("CLUSTER", "LEAVE", lastToken)},
		beforeWrite: func() {
			attempted = true
			if wakes.Load() != 2 {
				t.Error("handler waited for the leave reply before waking the watcher")
			}
		},
	})
	reject("CLUSTER", "LEAVE", lastToken)
	if !attempted || wakes.Load() != 2 {
		t.Fatal("lost reply affected the committed fence")
	}
}
