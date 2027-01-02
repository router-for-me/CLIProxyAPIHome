package cluster

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"gorm.io/gorm"
)

// Capture the existing transaction observer, including raw SQL and GORM writes.
func observeInFlightSQL(t testing.TB, repo *Repository) func() int {
	t.Helper()
	var trace *gateTransactionTrace
	if errRegister := repo.db.Callback().Query().Before("gorm:query").Register("test:observe-ingest-sql", func(tx *gorm.DB) {
		if current, ok := tx.Logger.(*gateTransactionTrace); ok && current.operation == "in_flight_ingest" {
			trace = current
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	return func() int {
		if trace == nil {
			t.Fatal("missing in-flight transaction trace")
		}
		return trace.sqlCount
	}
}

func TestPostgresInFlightSinglePartPublication(t *testing.T) {
	t.Run("first", func(t *testing.T) { testSinglePartPublication(t, false) })
	t.Run("next", func(t *testing.T) { testSinglePartPublication(t, true) })
}

func testSinglePartPublication(t *testing.T, subsequent bool) {
	t.Helper()
	repo, identity := newActiveInFlightTestRepositoryWithDatabase(t, newPostgresQuiescenceRepository(t).db)
	ctx, limits := t.Context(), DefaultInFlightLimits()
	// A new lifetime may start with a revision greater than one.
	if subsequent {
		publishInFlightSnapshot(t, repo, identity, 1, nil)
	}
	countSQL := observeInFlightSQL(t, repo)
	frame := inFlightPart(2, 0, 1, []InFlightAggregate{{CredentialID: "cred", Model: "m", Status: InFlightAccounted, Count: 1}}, nil)
	frame.BarrierRevision = 7
	frame.DetailsTruncated = true
	frame.Details = []InFlightRequestDetail{{RequestID: "r", CredentialID: "cred", Model: "m", RequestKind: "chat", StartedAt: frame.ObservedAt}}
	raw := append(mustInFlightJSON(t, frame), '\n')
	result, errIngest := repo.IngestInFlightFrame(ctx, identity, raw, limits)
	if errIngest != nil || result != (InFlightIngestResult{Accepted: true, Published: true, Revision: 2, State: "complete"}) {
		t.Fatalf("publication: %+v %v", result, errIngest)
	}
	if count := countSQL(); count != 4 {
		t.Fatalf("got %d SQL statements, want 4", count)
	}
	attempt := loadInFlightAttempt(t, repo)
	if attempt.State != "complete" || attempt.HighestSeenRevision != 2 || attempt.ReceivedPartCount != 1 || attempt.PartCount != 1 || attempt.EncodedBytes != int64(len(raw)) || attempt.BarrierRevision != 7 || !attempt.DetailsTruncated || !attempt.ObservedAt.Equal(frame.ObservedAt) {
		t.Fatalf("wrong attempt: %+v", attempt)
	}
	var part CPAInFlightSnapshotPartRecord
	if errFind := repo.db.First(&part).Error; errFind != nil {
		t.Fatal(errFind)
	}
	if stagedInFlightPartCount(t, repo) != 1 || part.Revision != 2 || !bytes.Equal(part.Payload, raw) || !part.CreatedAt.Equal(attempt.UpdatedAt) || !part.UpdatedAt.Equal(attempt.UpdatedAt) {
		t.Fatal("raw part, cleanup or timestamps differ from published attempt")
	}
	visible := loadVisibleInFlightSnapshot(t, repo)
	if visible.Revision != 2 || !visible.Payload.DetailsTruncated || !slices.Equal(visible.Payload.Aggregates, frame.Aggregates) || !slices.Equal(visible.Payload.Details, frame.Details) {
		t.Fatalf("wrong visible snapshot: %+v", visible)
	}
	if replay, errReplay := repo.IngestInFlightFrame(ctx, identity, raw, limits); errReplay != nil || !replay.Accepted || replay.Published {
		t.Fatalf("replay: %+v %v", replay, errReplay)
	}
	if _, errConflict := repo.IngestInFlightFrame(ctx, identity, bytes.TrimSpace(raw), limits); !errors.Is(errConflict, ErrInFlightRevisionConflict) {
		t.Fatalf("expected raw replay conflict: %v", errConflict)
	}
	frame.Revision = 3
	frame.Aggregates = append(frame.Aggregates, frame.Aggregates[0])
	if invalid, errInvalid := repo.IngestInFlightFrame(ctx, identity, mustInFlightJSON(t, frame), limits); !errors.Is(errInvalid, ErrInFlightFrameInvalid) || invalid.State != "rejected" {
		t.Fatalf("duplicate aggregate: %+v %v", invalid, errInvalid)
	}
	if loadInFlightAttempt(t, repo).HighestSeenRevision != 3 || loadVisibleInFlightSnapshot(t, repo).Revision != 2 || stagedInFlightPartCount(t, repo) != 0 {
		t.Fatal("invalid snapshot advanced visibility or failed to record the rejection")
	}
	if _, errStale := repo.IngestInFlightFrame(ctx, identity, raw, limits); !errors.Is(errStale, ErrInFlightRevisionStale) {
		t.Fatalf("stale replay: %v", errStale)
	}
	publishInFlightSnapshot(t, repo, identity, 4, nil)
	empty := loadVisibleInFlightSnapshot(t, repo).Payload
	if empty.Aggregates == nil || empty.Details == nil || len(empty.Aggregates) != 0 || len(empty.Details) != 0 || empty.DetailsTruncated || countSQL() != 4 {
		t.Fatal("empty single-part revision did not clear the snapshot using the fast path")
	}
}

func TestPostgresInFlightSinglePartConcurrentReplay(t *testing.T) {
	repo, ctx, lifetime := newPostgresLifecycleFixture(t)
	identity := InFlightIngestIdentity{CertificateFingerprint: lifetime.Fingerprint, NodeID: "node-a", MembershipConnectedAt: lifetime.ConnectedAt}
	publishInFlightSnapshot(t, repo, identity, 1, nil)
	raw := mustInFlightJSON(t, inFlightPart(2, 0, 1, nil, nil))
	observeLifecycleTransitionPID(t, repo)
	// Pause the fast writer after publication, before commit. A concurrent
	// replay must see the winner's new watermark after acquiring the lock.
	holder := &lifecycleTransitionPIDObserver{results: make(chan postgresBackendPIDResult, 1)}
	contender := &lifecycleTransitionPIDObserver{results: make(chan postgresBackendPIDResult, 1)}
	written, release := make(chan struct{}), make(chan struct{})
	if errRegister := repo.db.Callback().Raw().After("gorm:raw").Register("test:pause-single-publication", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(lifecycleTransitionPIDContextKey{}) == holder && tx.Error == nil {
			close(written)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	type outcome struct {
		result InFlightIngestResult
		err    error
	}
	start := func(observer *lifecycleTransitionPIDObserver) <-chan outcome {
		done := make(chan outcome, 1)
		go func() {
			writerCtx := context.WithValue(ctx, lifecycleTransitionPIDContextKey{}, observer)
			result, err := repo.IngestInFlightFrame(writerCtx, identity, raw, DefaultInFlightLimits())
			done <- outcome{result, err}
		}()
		return done
	}
	first := start(holder)
	select {
	case <-written:
	case early := <-first:
		t.Fatalf("writer exited before fast publication: %+v", early)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second := start(contender)
	waitForPostgresContendersBlockedByHolder(t, ctx, repo, holder.results, contender.results)
	if loadVisibleInFlightSnapshot(t, repo).Revision != 1 {
		t.Fatal("uncommitted revision became visible")
	}
	if errHeartbeat := repo.RefreshCPALiveness(ctx, lifetime); errHeartbeat != nil {
		t.Fatal(errHeartbeat)
	}
	close(release)
	winner, replay := <-first, <-second
	if winner.err != nil || !winner.result.Published || replay.err != nil || !replay.result.Accepted || replay.result.Published {
		t.Fatalf("winner=%+v replay=%+v", winner, replay)
	}
}

func TestPostgresInFlightFirstSinglePartChecksPriorBytes(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run("identical="+strconv.FormatBool(same), func(t *testing.T) {
			repo, identity := newActiveInFlightTestRepositoryWithDatabase(t, newPostgresQuiescenceRepository(t).db)
			frame := inFlightPart(5, 0, 1, nil, nil)
			raw := mustInFlightJSON(t, frame)
			// A missing attempt does not prove that the part is missing.
			part := CPAInFlightSnapshotPartRecord{
				CertificateFingerprint: identity.CertificateFingerprint, MembershipConnectedAt: identity.MembershipConnectedAt,
				Revision: frame.Revision, Payload: raw, EncodedBytes: len(raw), CreatedAt: frame.ObservedAt, UpdatedAt: frame.ObservedAt,
			}
			if errCreate := repo.db.Create(&part).Error; errCreate != nil {
				t.Fatal(errCreate)
			}
			if !same {
				raw = append(raw, '\n')
			}
			result, errIngest := repo.IngestInFlightFrame(t.Context(), identity, raw, DefaultInFlightLimits())
			if same {
				if errIngest != nil || !result.Accepted || result.Published || result.State != "staging" {
					t.Fatalf("prior part replay: %+v %v", result, errIngest)
				}
			} else if !errors.Is(errIngest, ErrInFlightRevisionConflict) || result.State != "rejected" || stagedInFlightPartCount(t, repo) != 0 {
				t.Fatalf("prior part conflict: %+v %v", result, errIngest)
			}
			var count int64
			if errCount := repo.db.Model(&CPAInFlightSnapshotRecord{}).Count(&count).Error; errCount != nil || count != 0 {
				t.Fatalf("unexpected publication: %d, error %v", count, errCount)
			}
		})
	}
}

func TestPostgresInFlightFirstSinglePartRollback(t *testing.T) {
	repo, identity := newActiveInFlightTestRepositoryWithDatabase(t, newPostgresQuiescenceRepository(t).db)
	// Reject the final attempt update after inserting both the part and the snapshot.
	if errCheck := repo.db.Exec("ALTER TABLE cpa_in_flight_snapshot_attempts ADD CONSTRAINT test_fail_first CHECK (state <> 'complete')").Error; errCheck != nil {
		t.Fatal(errCheck)
	}
	raw := mustInFlightJSON(t, inFlightPart(7, 0, 1, nil, nil))
	if result, errPublish := repo.IngestInFlightFrame(t.Context(), identity, raw, DefaultInFlightLimits()); errPublish == nil || result != (InFlightIngestResult{}) {
		t.Fatalf("failed publication: %+v %v", result, errPublish)
	}
	for _, model := range []any{&CPAInFlightSnapshotPartRecord{}, &CPAInFlightSnapshotRecord{}, &CPAInFlightSnapshotAttemptRecord{}} {
		var count int64
		if errCount := repo.db.Model(model).Count(&count).Error; errCount != nil || count != 0 {
			t.Fatalf("%T after rollback: %d rows, error %v", model, count, errCount)
		}
	}
	if errDrop := repo.db.Exec("ALTER TABLE cpa_in_flight_snapshot_attempts DROP CONSTRAINT test_fail_first").Error; errDrop != nil {
		t.Fatal(errDrop)
	}
	publishInFlightSnapshot(t, repo, identity, 7, nil)
}

func TestPostgresInFlightSinglePartRollback(t *testing.T) {
	repo, identity := newActiveInFlightTestRepositoryWithDatabase(t, newPostgresQuiescenceRepository(t).db)
	publishInFlightSnapshot(t, repo, identity, 1, nil)
	ctx, limits := t.Context(), DefaultInFlightLimits()
	staged := mustInFlightJSON(t, inFlightPart(2, 0, 2, nil, nil))
	if _, errStage := repo.IngestInFlightFrame(ctx, identity, staged, limits); errStage != nil {
		t.Fatal(errStage)
	}
	// Fail the last write after the previous parts have been deleted.
	if errCheck := repo.db.Exec("ALTER TABLE cpa_in_flight_snapshot_attempts ADD CONSTRAINT test_fail_publish CHECK (highest_seen_revision <> 3)").Error; errCheck != nil {
		t.Fatal(errCheck)
	}
	if result, errPublish := repo.IngestInFlightFrame(ctx, identity, mustInFlightJSON(t, inFlightPart(3, 0, 1, nil, nil)), limits); errPublish == nil || result != (InFlightIngestResult{}) {
		t.Fatalf("failed publication: %+v %v", result, errPublish)
	}
	if loadInFlightAttempt(t, repo).HighestSeenRevision != 2 || loadVisibleInFlightSnapshot(t, repo).Revision != 1 || stagedInFlightPartCount(t, repo) != 1 {
		t.Fatal("failed publication changed revision state")
	}
	if result, errComplete := repo.IngestInFlightFrame(ctx, identity, mustInFlightJSON(t, inFlightPart(2, 1, 2, nil, nil)), limits); errComplete != nil || !result.Published {
		t.Fatalf("prior multipart revision lost after rollback: %+v %v", result, errComplete)
	}
}

func BenchmarkPostgresInFlightSinglePart(b *testing.B) {
	for _, size := range []int{0, 16} {
		b.Run("details="+strconv.Itoa(size), func(b *testing.B) {
			repo, identity := newActiveInFlightTestRepositoryWithDatabase(b, newPostgresQuiescenceTestRepository(b).db)
			countSQL := observeInFlightSQL(b, repo)
			limits := DefaultInFlightLimits()
			frame := inFlightPart(1, 0, 1, nil, nil)
			for i := range size {
				frame.Details = append(frame.Details, InFlightRequestDetail{
					RequestID: strconv.Itoa(i), CredentialID: "cred", Model: "model", RequestKind: "chat", StartedAt: time.Unix(1, 0).UTC(),
				})
			}
			if result, err := repo.IngestInFlightFrame(b.Context(), identity, mustInFlightJSON(b, frame), limits); err != nil || !result.Published {
				b.Fatalf("seed: %+v %v", result, err)
			}
			b.ReportAllocs()
			var statements int
			for b.Loop() {
				frame.Revision++
				result, err := repo.IngestInFlightFrame(b.Context(), identity, mustInFlightJSON(b, frame), limits)
				if err != nil || !result.Published {
					b.Fatalf("ingest: %+v %v", result, err)
				}
				statements += countSQL()
			}
			b.ReportMetric(float64(statements)/float64(b.N), "sql/op")
		})
	}
}
