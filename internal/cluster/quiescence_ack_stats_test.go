package cluster

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func TestQuiescenceAckOutcomesPreserveErrors(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var repo *Repository
			var owner ConnectionLifetime
			ctx := t.Context()
			if backend == "postgres" {
				repo, ctx, owner = newPostgresLifecycleFixture(t)
			} else {
				r, home, member := newQuiescenceMembership(t, ctx, "ack-stats")
				repo = r
				owner = ConnectionLifetime{Fingerprint: member.CertificateFingerprint, Home: home, ConnectedAt: member.ConnectedAt, Controlled: true}
			}
			revision, errBegin := repo.BeginFingerprintCancellationForLifetime(ctx, owner)
			if errBegin != nil {
				t.Fatal(errBegin)
			}
			repo = NewRepository(repo.db.Session(&gorm.Session{Logger: databaseGORMConfig(time.Minute).Logger}))
			if backend == "postgres" && postgresHomeWritePool(repo.db) == nil {
				t.Fatal("missing PostgreSQL batch path")
			}
			stats, _ := transactionDiagnostics(repo.db.Logger)
			stats.applyDetails(&transactionDetailsState{eventID: 1, deadline: time.Now().Add(time.Minute)})
			var output bytes.Buffer
			logger := log.StandardLogger()
			oldLevel, oldOutput := logger.GetLevel(), logger.Out
			logger.SetOutput(&output)
			logger.SetLevel(log.DebugLevel)
			defer func() { logger.SetLevel(oldLevel); logger.SetOutput(oldOutput) }()
			ack := func(home HomeIncarnationID, rev int64, want error) {
				t.Helper()
				if errAck := repo.AcknowledgeQuiescence(ctx, owner.Fingerprint, owner.ConnectedAt, rev, home); !errors.Is(errAck, want) {
					t.Fatalf("ack error = %v, want %v", errAck, want)
				}
			}
			if backend == "postgres" {
				// The row exists and the Home is active. Suppress just the
				// UPDATE to exercise the post-lock verdict independently.
				if errDDL := repo.db.Exec(`CREATE FUNCTION skip_ack() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN RETURN NULL; END $$;
					CREATE TRIGGER skip_ack BEFORE UPDATE ON cpa_node_quiescence
					FOR EACH ROW EXECUTE FUNCTION skip_ack()`).Error; errDDL != nil {
					t.Fatal(errDDL)
				}
				ack(owner.Home, revision, ErrQuiescenceRevisionMismatch)
				stats.flush()
				if !strings.Contains(output.String(), "ack_outcome=update_missed") || !strings.Contains(output.String(), "ack_update_missed=1") {
					t.Fatal("a suppressed UPDATE was not distinguished from a missing ACK")
				}
				if errDDL := repo.db.Exec("DROP TRIGGER skip_ack ON cpa_node_quiescence").Error; errDDL != nil {
					t.Fatal(errDDL)
				}
			}
			other := owner.Home
			other.Port++
			ack(other, revision, ErrQuiescenceRevisionMismatch)
			ack(owner.Home, revision+1, ErrQuiescenceRevisionMismatch)
			if errComplete := repo.CompleteFingerprintCancellation(ctx, owner.Fingerprint, owner.ConnectedAt, revision); !errors.Is(errComplete, ErrFingerprintNotQuiescent) {
				t.Fatalf("missing acknowledgement allowed completion: %v", errComplete)
			}
			ack(owner.Home, revision, nil)
			if errComplete := repo.CompleteFingerprintCancellation(ctx, owner.Fingerprint, owner.ConnectedAt, revision); errComplete != nil {
				t.Fatal(errComplete)
			}
			ack(owner.Home, revision, ErrQuiescenceRevisionMismatch)
			stats.flush()
			for _, field := range []string{"operation=quiescence_ack count=4 ", "success=1 failed=3 timeouts=0", "ack_success=1 ack_stale=2 ack_no_row=1 ack_update_missed=0 ack_expected_rejection=0 ack_unexpected_error=0", "ack_outcome=no_row", "ack_outcome=stale", "ack_outcome=success"} {
				if !strings.Contains(output.String(), field) {
					t.Errorf("missing ACK field %q", field)
				}
			}
		})
	}
}

func TestAckOutcomeErrorsAndTimeouts(t *testing.T) {
	var summary transactionSummary
	for _, tc := range []struct {
		err        error
		hint, want ackOutcome
	}{
		{ErrHomeIncarnationFenced, "", ackExpectedRejection},
		{ErrHomeIncarnationInactive, "", ackExpectedRejection},
		{ErrHomeIncarnationNotFound, "", ackUnexpectedError},
		{ErrQuiescenceRevisionMismatch, ackUpdateMissed, ackUpdateMissed},
		{context.DeadlineExceeded, ackNoRow, ackUnexpectedError},
		{errors.New("database error"), ackNoRow, ackUnexpectedError},
	} {
		if got := classifyAckOutcome(tc.err, IsLifecycleTimeout(tc.err), tc.hint); got != tc.want {
			t.Errorf("%v: got %s, want %s", tc.err, got, tc.want)
		} else {
			summary.add(transactionSample{failed: true, timedOut: IsLifecycleTimeout(tc.err), ack: got})
		}
	}
	if summary.failed != 6 || summary.timeouts != 1 || summary.ackOutcomes[ackUnexpectedError] != 3 ||
		summary.ackOutcomes[ackExpectedRejection] != 2 || summary.ackOutcomes[ackUpdateMissed] != 1 {
		t.Fatalf("timeouts must not replace or duplicate ACK outcomes: %s", summary.fields())
	}
}
