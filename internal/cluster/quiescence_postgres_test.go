package cluster

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"gorm.io/gorm"
)

func TestPostgresMembershipSubscriptionLockRetry(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	cfg, errConfig := repo.LifecycleConfig(ctx)
	if errConfig != nil {
		t.Fatal(errConfig)
	}
	reads := 0
	if errRegister := repo.db.Callback().Query().Before("gorm:query").Register("test:membership_attempts", func(tx *gorm.DB) {
		if tx.Statement.Table == "cpa_node_membership" {
			reads++
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	if errHold := repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if errLock := tx.Exec("SELECT 1 FROM cpa_node_membership WHERE certificate_fingerprint = ? FOR UPDATE", lifetime.Fingerprint).Error; errLock != nil {
			return errLock
		}
		for _, takeover := range []bool{false, true} {
			reads = 0
			_, errSubscribe := repo.SubscribeMembership(ctx, SubscribeMembershipRequest{
				Fingerprint: lifetime.Fingerprint, NodeID: "node-a", Home: lifetime.Home,
				ProtocolVersion: 1, LifecycleConfigRevision: cfg.LifecycleConfigRevision, Takeover: takeover,
			})
			want := 2
			if takeover {
				want = 1
			}
			if !IsLifecycleTimeout(errSubscribe) || reads != want {
				t.Fatalf("takeover=%t: reads=%d, want %d and a lock timeout: %v", takeover, reads, want, errSubscribe)
			}
		}
		return nil
	}); errHold != nil {
		t.Fatal(errHold)
	}
	if errHeartbeat := repo.RefreshCPALiveness(ctx, lifetime); errHeartbeat != nil {
		t.Fatalf("original lifetime changed after lock timeout: %v", errHeartbeat)
	}
}

func TestPostgresQuiescenceAckStalledReader(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	revision, errCancel := repo.BeginFingerprintCancellationForLifetime(ctx, lifetime)
	if errCancel != nil {
		t.Fatal(errCancel)
	}
	wire := &homeWriteWire{paused: make(chan struct{}), resume: make(chan struct{})}
	if errTrace := repo.db.Connection(func(tx *gorm.DB) error {
		return tx.Statement.ConnPool.(*sql.Conn).Raw(func(raw any) error {
			raw.(*lifecyclePostgresConn).Conn.Conn().PgConn().Frontend().Trace(wire, pgproto3.TracerOptions{SuppressTimestamps: true})
			return nil
		})
	}); errTrace != nil {
		t.Fatal(errTrace)
	}
	done := make(chan error, 1)
	go func() {
		done <- repo.AcknowledgeQuiescence(ctx, lifetime.Fingerprint, lifetime.ConnectedAt, revision, lifetime.Home)
	}()
	defer func() {
		close(wire.resume)
		if errAck := <-done; errAck != nil {
			t.Error(errAck)
		}
		if wire.parses != 2 || wire.ready != 1 {
			t.Errorf("expected settings and ACK in one exchange, parses=%d ready=%d", wire.parses, wire.ready)
		}
	}()
	select {
	case <-wire.paused:
	case <-ctx.Done():
		t.Fatal("ACK did not receive a batch response")
	}
	// A different connection must see the ACK and close the lifetime while
	// the writer is still paused, before it can send any further SQL.
	if errComplete := repo.CompleteFingerprintCancellation(ctx, lifetime.Fingerprint, lifetime.ConnectedAt, revision); errComplete != nil {
		t.Fatalf("stalled ACK blocked completion: %v", errComplete)
	}
}

func TestPostgresQuiescenceAckGuards(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	revision, errCancel := repo.BeginFingerprintCancellationForLifetime(ctx, lifetime)
	if errCancel != nil {
		t.Fatal(errCancel)
	}
	ack := func(connectedAt time.Time, rev int64, home HomeIncarnationID, want error) {
		t.Helper()
		if errAck := repo.AcknowledgeQuiescence(ctx, lifetime.Fingerprint, connectedAt, rev, home); !errors.Is(errAck, want) {
			t.Fatalf("ack error = %v, want %v", errAck, want)
		}
	}
	ack(lifetime.ConnectedAt.Add(time.Nanosecond), revision, lifetime.Home, ErrQuiescenceRevisionMismatch)
	ack(lifetime.ConnectedAt.Add(-time.Second), revision, lifetime.Home, ErrQuiescenceRevisionMismatch)
	ack(lifetime.ConnectedAt, revision+1, lifetime.Home, ErrQuiescenceRevisionMismatch)
	wrongHome := lifetime.Home
	wrongHome.StartedAt = wrongHome.StartedAt.Add(time.Second)
	ack(lifetime.ConnectedAt, revision, wrongHome, ErrQuiescenceRevisionMismatch)
	for _, state := range []struct {
		name string
		want error
	}{{HomeIncarnationExpired, ErrHomeIncarnationInactive}, {HomeIncarnationFenced, ErrHomeIncarnationFenced}, {HomeIncarnationActive, nil}} {
		if errUpdate := repo.db.Model(&HomeProcessIncarnationRecord{}).Where("home_ip = ?", lifetime.Home.IP).Update("state", state.name).Error; errUpdate != nil {
			t.Fatal(errUpdate)
		}
		ack(lifetime.ConnectedAt, revision, lifetime.Home, state.want)
		if state.want != nil {
			if errComplete := repo.CompleteFingerprintCancellation(ctx, lifetime.Fingerprint, lifetime.ConnectedAt, revision); !errors.Is(errComplete, ErrFingerprintNotQuiescent) {
				t.Fatalf("invalid ACK allowed completion: %v", errComplete)
			}
		}
	}
	ack(lifetime.ConnectedAt, revision, lifetime.Home, nil)
	if errComplete := repo.CompleteFingerprintCancellation(ctx, lifetime.Fingerprint, lifetime.ConnectedAt, revision); errComplete != nil {
		t.Fatal(errComplete)
	}
	ack(lifetime.ConnectedAt, revision, lifetime.Home, ErrQuiescenceRevisionMismatch)
}

func TestPostgresQuiescenceRecoverySkipsBusyMembership(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	revision, errCancel := repo.BeginFingerprintCancellationForLifetime(ctx, lifetime)
	if errCancel != nil {
		t.Fatal(errCancel)
	}
	if errAck := repo.AcknowledgeQuiescence(ctx, lifetime.Fingerprint, lifetime.ConnectedAt, revision, lifetime.Home); errAck != nil {
		t.Fatal(errAck)
	}
	check := func(want string) {
		t.Helper()
		if errRecover := repo.RecoverStaleQuiescence(ctx); errRecover != nil {
			t.Fatal(errRecover)
		}
		var member CPANodeMembershipRecord
		if errRead := repo.db.First(&member, "certificate_fingerprint = ?", lifetime.Fingerprint).Error; errRead != nil || member.State != want {
			t.Fatalf("state = %s, want %s: %v", member.State, want, errRead)
		}
	}
	if errHold := repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if errLock := tx.Exec("SELECT 1 FROM cpa_node_membership WHERE certificate_fingerprint = ? FOR UPDATE", lifetime.Fingerprint).Error; errLock != nil {
			return errLock
		}
		check(MembershipStateCanceling)
		return nil
	}); errHold != nil {
		t.Fatal(errHold)
	}
	check(MembershipStateClosed)
}
