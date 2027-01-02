package respserver

import (
	"context"
	"crypto/rand"
	"crypto/subtle"

	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	"github.com/router-for-me/CLIProxyAPIHome/internal/respserver/subscribe"
)

// SetMembershipLeaveWake installs the local event watcher before serving connections.
func (s *Server) SetMembershipLeaveWake(wake func()) {
	s.wakeMembershipLeave = wake
}

// A subscription and its controlled command sockets share an entry, but not
// their roles. Only the original subscription receives the random receipt.
func (c *TrackedConnection) writeLeaveReceipt(writer *safeWriter) error {
	c.registry.mu.Lock()
	entry := c.entry
	lifetime := c.lifetime
	c.registry.mu.Unlock()
	if entry == nil || !lifetime.Subscription || lifetime.Controlled || lifetime.ConnectedAt.IsZero() {
		return ErrInvalidSubscriptionLifetime
	}
	token := rand.Text()
	entry.mu.Lock()
	if entry.fenced || entry.leaveToken != "" {
		entry.mu.Unlock()
		return ErrInvalidSubscriptionLifetime
	}
	entry.leaveToken = token
	entry.mu.Unlock()
	return writer.WriteDispatchReply(subscriptionMessage(subscribe.MembershipLeaveV1, []byte(token)))
}

// A new command connection can be classified against a newer membership.
// Do not let a late leave use that connection's identity without its receipt.
func (c *TrackedConnection) leaveLifetime(token string) (cluster.ConnectionLifetime, bool) {
	c.registry.mu.Lock()
	entry := c.entry
	lifetime := c.lifetime
	c.registry.mu.Unlock()
	if entry == nil || !lifetime.Controlled || lifetime.Subscription || token == "" {
		return cluster.ConnectionLifetime{}, false
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return lifetime, !entry.fenced && subtle.ConstantTimeCompare([]byte(token), []byte(entry.leaveToken)) == 1
}

func (s *Server) handleMembershipLeave(ctx context.Context, tracked *TrackedConnection, writer *safeWriter, args []string) {
	starter, ok := s.cluster.(fingerprintCancellationStarter)
	if !ok || len(args) != 3 {
		_ = writer.WriteRedisError("ERR invalid CLUSTER LEAVE")
		return
	}
	lifetime, authorized := tracked.leaveLifetime(args[2])
	if !authorized {
		_ = writer.WriteRedisError("ERR membership leave rejected")
		return
	}
	// Recheck the locked row, including its Home incarnation, even for a
	// command socket opened before takeover. Never close the row directly.
	if _, errBegin := starter.BeginFingerprintCancellationForLifetime(ctx, lifetime); errBegin != nil {
		_ = writer.WriteRedisError("ERR membership leave unavailable")
		return
	}
	// The fence closes this very socket and waits for its handler. Never
	// wait for the fence here or let a blocked ACK delay a committed event.
	if s.wakeMembershipLeave != nil {
		s.wakeMembershipLeave()
	}
	_ = writer.WriteRedisSimpleString("OK")
}
