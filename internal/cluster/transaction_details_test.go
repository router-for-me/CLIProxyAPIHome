package cluster

import (
	"context"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func TestTransactionDetailsClusterSync(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*testing.T) *Repository
	}{{"sqlite", newCredentialFoundationTestRepository}, {"postgres", newPostgresQuiescenceRepository}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			owner := tc.open(t)
			// Separate loggers model two Home processes sharing one database.
			peer := NewRepository(owner.db.Session(&gorm.Session{Logger: databaseGORMConfig(time.Second).Logger}))
			stats, _ := transactionDiagnostics(peer.db.Logger)
			before := log.GetLevel()
			log.SetLevel(log.DebugLevel)
			t.Cleanup(func() { log.SetLevel(before) })
			watcher := NewEventWatcherFrom(peer, time.Second, 0, func(_ context.Context, event ClusterEventRecord) error {
				t.Fatalf("diagnostic event reached the runtime reload callback: %s", event.Scope)
				return nil
			})
			if status, errRead := peer.TransactionDetails(ctx); errRead != nil || status.Enabled || status.ExpiresAt != nil {
				t.Fatalf("unexpected initial state: %+v %v", status, errRead)
			}
			status, errSet := owner.SetTransactionDetails(ctx, time.Minute)
			if errSet != nil || !status.Effective || status.ExpiresAt == nil || stats.detailsEnabled(time.Now()) {
				t.Fatalf("unexpected state before poll: %+v %v", status, errSet)
			}
			if errPoll := watcher.poll(ctx); errPoll != nil {
				t.Fatal(errPoll)
			}
			active := stats.details.Load()
			if !stats.detailsEnabled(time.Now()) || !active.expiresAt.Equal(*status.ExpiresAt) || stats.detailsEnabled(active.deadline) {
				t.Fatal("peer missed the enable or failed to expire locally")
			}
			joining := NewRepository(owner.db.Session(&gorm.Session{Logger: databaseGORMConfig(time.Second).Logger}))
			joined, errRead := joining.TransactionDetails(ctx)
			if errRead != nil || !joined.Effective || !joined.ExpiresAt.Equal(*status.ExpiresAt) {
				t.Fatalf("joining node did not restore the shared deadline: %+v %v", joined, errRead)
			}
			if _, errDisable := owner.SetTransactionDetails(ctx, 0); errDisable != nil {
				t.Fatal(errDisable)
			}
			if errPoll := watcher.poll(ctx); errPoll != nil {
				t.Fatal(errPoll)
			}
			stats.applyDetails(active)
			if stats.detailsEnabled(time.Now()) {
				t.Fatal("stale event undid the disable")
			}
			if errExpire := owner.AppendEvent(ctx, TransactionDetailsEventScope, "set", "", 1); errExpire != nil {
				t.Fatal(errExpire)
			}
			expired, errRead := joining.TransactionDetails(ctx)
			if errRead != nil || expired.Enabled || expired.Effective || expired.ExpiresAt != nil {
				t.Fatalf("expired setting restored: %+v %v", expired, errRead)
			}
		})
	}
}
