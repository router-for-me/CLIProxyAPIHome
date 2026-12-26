package cluster

import (
	"fmt"
	"testing"
	"time"

	auth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

func TestRepeatedCodexQuotaDiagnosticsDoNotPublish(t *testing.T) {
	ctx := t.Context()
	repo := newQuotaTestRepository(t)
	const id, model = "stable-codex-quota", "metered"
	if _, err := repo.UpsertAuth(ctx, &auth.Auth{ID: id, Index: id, Provider: "codex", Status: auth.StatusActive}, "register"); err != nil {
		t.Fatal(err)
	}
	m := newQuotaTestNode(t, repo, id)
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	reset := at.Add(time.Hour)
	eventCount := func() int64 {
		var n int64
		db, err := repo.database()
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&ClusterEventRecord{}).Where("scope = ? AND entity_uuid = ?", "auth", id).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	var firstCount int64
	for i := range 4 {
		at := at.Add(time.Duration(i) * time.Second)
		body := fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_at":%d,"resets_in_seconds":%d}}`, reset.Unix(), int64(reset.Sub(at)/time.Second))
		q := auth.NewUsageResult(id, "codex", model, 429, body)
		q.ObservedAt = at
		if err := m.MarkResult(ctx, q); err != nil {
			t.Fatal(err)
		}
		saved, _, err := repo.GetAuth(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		state := saved.ModelStates[model]
		if state == nil || !state.NextRetryAfter.Equal(reset) || !state.LastObservedAt.Equal(at) {
			t.Fatalf("wrong state on %d: %+v", i, state)
		}
		if i == 0 {
			firstCount = eventCount()
		} else {
			t.Logf("observation=%d, events=%d", i, eventCount())
		}
	}
	if n := eventCount(); n != firstCount {
		t.Fatalf("unchanged window sent %d extra auth events", n-firstCount)
	}
	// A real deadline extension must still notify peers.
	extended := reset.Add(time.Hour)
	body := fmt.Sprintf(`{"error":{"type":"usage_limit_reached","resets_at":%d}}`, extended.Unix())
	q := auth.NewUsageResult(id, "codex", model, 429, body)
	q.ObservedAt = at.Add(4 * time.Second)
	if errMark := m.MarkResult(ctx, q); errMark != nil {
		t.Fatal(errMark)
	}
	if n := eventCount(); n != firstCount+1 {
		t.Fatalf("deadline extension published %d events, want one", n-firstCount)
	}
}
