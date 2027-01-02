package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type lifecycleSQLCounter struct {
	gormlogger.Interface
	statements atomic.Int64
}

func (l *lifecycleSQLCounter) Trace(ctx context.Context, begin time.Time, query func() (string, int64), err error) {
	l.statements.Add(1)
	l.Interface.Trace(ctx, begin, query, err)
}

func TestPostgresTakeoverCleansOnlyOldLifetime(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	cfg, errConfig := repo.LifecycleConfig(ctx)
	if errConfig != nil {
		t.Fatal(errConfig)
	}
	if errRecord := repo.RecordParticipation(ctx, lifetime); errRecord != nil {
		t.Fatal(errRecord)
	}
	identity := InFlightIngestIdentity{
		CertificateFingerprint: lifetime.Fingerprint, NodeID: "node-a", MembershipConnectedAt: lifetime.ConnectedAt,
	}
	for i, frame := range []InFlightSnapshotFrame{inFlightPart(1, 0, 1, nil, nil), inFlightPart(2, 0, 2, nil, nil)} {
		if _, errIngest := repo.IngestInFlightFrame(ctx, identity, mustInFlightJSON(t, frame), DefaultInFlightLimits()); errIngest != nil {
			t.Fatalf("frame %d: %v", i, errIngest)
		}
	}
	if _, errCancel := repo.BeginFingerprintCancellationForLifetime(ctx, lifetime); errCancel != nil {
		t.Fatal(errCancel)
	}
	other := CPANodeParticipationRecord{
		CertificateFingerprint: lifetime.Fingerprint, MembershipConnectedAt: lifetime.ConnectedAt.Add(-time.Second),
		HomeIP: lifetime.Home.IP, HomePort: lifetime.Home.Port, HomeStartedAt: lifetime.Home.StartedAt,
	}
	if errCreate := repo.db.Create(&other).Error; errCreate != nil {
		t.Fatal(errCreate)
	}
	peer := other
	peer.CertificateFingerprint, peer.MembershipConnectedAt = "fp-b", lifetime.ConnectedAt
	if errCreate := repo.db.Create(&peer).Error; errCreate != nil {
		t.Fatal(errCreate)
	}
	active := CredentialConcurrencyCounterRecord{
		CredentialID: "cred-a", Model: "gpt", CertificateFingerprint: lifetime.Fingerprint, ActiveCount: 3,
	}
	if errCreate := repo.db.Create(&active).Error; errCreate != nil {
		t.Fatal(errCreate)
	}
	rows := []any{&CPANodeParticipationRecord{}, &CPANodeQuiescenceRecord{}, &CPAInFlightSnapshotPartRecord{}, &CPAInFlightSnapshotAttemptRecord{}, &CPAInFlightSnapshotRecord{}}
	check := func(want int64) {
		t.Helper()
		for _, row := range rows {
			var count int64
			if errCount := repo.db.Model(row).Where("certificate_fingerprint = ? AND membership_connected_at = ?", lifetime.Fingerprint, lifetime.ConnectedAt).Count(&count).Error; errCount != nil || count != want {
				t.Fatalf("%T: rows=%d, want %d: %v", row, count, want, errCount)
			}
		}
	}
	check(1)
	request := SubscribeMembershipRequest{
		Fingerprint: lifetime.Fingerprint, NodeID: "node-a", Home: lifetime.Home,
		ProtocolVersion: 1, LifecycleConfigRevision: cfg.LifecycleConfigRevision, Takeover: true,
	}
	// A failed final write must restore every row removed by takeover cleanup.
	if errAdd := repo.db.Exec("ALTER TABLE cpa_node_membership ADD CONSTRAINT reject_takeover CHECK (node_id <> 'node-a') NOT VALID").Error; errAdd != nil {
		t.Fatal(errAdd)
	}
	if _, errTakeover := repo.SubscribeMembership(ctx, request); errTakeover == nil {
		t.Fatal("takeover succeeded despite a rejected membership write")
	}
	check(1)
	if errDrop := repo.db.Exec("ALTER TABLE cpa_node_membership DROP CONSTRAINT reject_takeover").Error; errDrop != nil {
		t.Fatal(errDrop)
	}
	// These statements succeed on the server. Both a suppressed UPDATE and a
	// non-advancing RETURNING row must still cause Go to roll back all deletes.
	for _, result := range []string{"NULL", "OLD"} {
		if errDDL := repo.db.Exec(`CREATE OR REPLACE FUNCTION suppress_takeover() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RETURN ` + result + `; END $$;
			CREATE TRIGGER suppress_takeover BEFORE UPDATE ON cpa_node_membership
			FOR EACH ROW EXECUTE FUNCTION suppress_takeover()`).Error; errDDL != nil {
			t.Fatal(errDDL)
		}
		if _, errTakeover := repo.SubscribeMembership(ctx, request); errTakeover == nil {
			t.Fatalf("takeover accepted trigger result %s", result)
		}
		check(1)
		if errDrop := repo.db.Exec("DROP TRIGGER suppress_takeover ON cpa_node_membership").Error; errDrop != nil {
			t.Fatal(errDrop)
		}
	}
	counter := &lifecycleSQLCounter{Interface: repo.db.Logger}
	repo.db = repo.db.Session(&gorm.Session{Logger: counter})
	if _, errTakeover := repo.SubscribeMembership(ctx, request); errTakeover != nil {
		t.Fatal(errTakeover)
	}
	if count := counter.statements.Load(); count != 3 {
		t.Fatalf("takeover SQL statements = %d, want 3", count)
	}
	check(0)
	var current CPANodeMembershipRecord
	if errRead := repo.db.First(&current, "certificate_fingerprint = ?", lifetime.Fingerprint).Error; errRead != nil {
		t.Fatal(errRead)
	}
	if current.State != MembershipStateActive || current.CancelRevision != 0 || current.CancelStartedAt != nil || current.ExpectedQuiescenceCount != 0 {
		t.Fatal("takeover retained cancellation state")
	}
	for _, untouched := range []CPANodeParticipationRecord{other, peer} {
		if errFirst := repo.db.First(&untouched).Error; errFirst != nil {
			t.Fatalf("unrelated lifetime removed: %v", errFirst)
		}
	}
	assertPostgresConcurrencyCountersUnchanged(t, repo, []CredentialConcurrencyCounterRecord{active})
}

func TestLifecycleHotPathSQLBudgets(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	counter := &lifecycleSQLCounter{Interface: repo.db.Logger}
	repo.db = repo.db.Session(&gorm.Session{Logger: counter})
	identity := InFlightIngestIdentity{
		CertificateFingerprint: lifetime.Fingerprint, NodeID: "node-a", MembershipConnectedAt: lifetime.ConnectedAt,
	}
	for _, revision := range []int64{1, 2} {
		counter.statements.Store(0)
		result, errIngest := repo.IngestInFlightFrame(ctx, identity, mustInFlightJSON(t, inFlightPart(revision, 0, 1, nil, nil)), DefaultInFlightLimits())
		if errIngest != nil || !result.Published {
			t.Fatalf("revision %d result = %#v, error = %v", revision, result, errIngest)
		}
		if count := counter.statements.Load(); count > 4 {
			t.Fatalf("revision %d SQL statements = %d, want at most 4", revision, count)
		} else {
			t.Logf("single-part revision %d: %d business SQL statements", revision, count)
		}
	}
	counter.statements.Store(0)
	if errHeartbeat := repo.RefreshCPALiveness(ctx, lifetime); errHeartbeat != nil {
		t.Fatal(errHeartbeat)
	}
	if count := counter.statements.Load(); count != 1 {
		t.Fatalf("CPA heartbeat SQL statements = %d, want 1", count)
	}
	counter.statements.Store(0)
	if errHeartbeat := repo.HeartbeatHomeIncarnation(ctx, lifetime.Home); errHeartbeat != nil {
		t.Fatal(errHeartbeat)
	}
	if count := counter.statements.Load(); count != 2 {
		t.Fatalf("Home heartbeat SQL statements = %d, want 2", count)
	}
}
