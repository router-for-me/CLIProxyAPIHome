package cluster

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func TestRESPClusterNodesRequiresLiveHomeProcess(t *testing.T) {
	for _, backend := range []struct {
		name string
		repo func(*testing.T) *Repository
	}{{"sqlite", newCredentialFoundationTestRepository}, {"postgres", newPostgresQuiescenceRepository}} {
		t.Run(backend.name, func(t *testing.T) {
			ctx := t.Context()
			f := seedRebalanceFixture(t, backend.repo(t), 0)
			check := func(want ...string) {
				t.Helper()
				data, errHandle := f.handlers[0].Handle(ctx, []string{"CLUSTER", "NODES"}, "")
				if errHandle != nil {
					t.Fatal(errHandle)
				}
				var result struct {
					OK    bool                `json:"ok"`
					Nodes []clientNodePayload `json:"nodes"`
				}
				if errJSON := json.Unmarshal(data, &result); errJSON != nil {
					t.Fatal(errJSON)
				}
				var got []string
				for _, node := range result.Nodes {
					got = append(got, node.IP)
				}
				slices.Sort(got)
				if !result.OK || !slices.Equal(got, want) {
					t.Fatalf("advertised homes = %v, want %v", got, want)
				}
			}
			a, b, c := f.homes[0], f.homes[1], f.homes[2]
			check(a.IP, b.IP, c.IP)
			if errRetire := f.coordinators[1].RetireHomeIncarnation(ctx); errRetire != nil {
				t.Fatal(errRetire)
			}
			if errFence := f.repo.FenceHomeIncarnation(ctx, c, "test"); errFence != nil {
				t.Fatal(errFence)
			}
			check(a.IP)

			// Registration alone must not make a previous process at this address discoverable.
			replacement, errRegister := f.repo.RegisterHomeIncarnation(ctx, b.IP, b.Port, nil)
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			check(a.IP)
			if errHeartbeat := f.repo.heartbeatHomeIncarnation(ctx, replacement, &ClusterNodeRecord{}); errHeartbeat != nil {
				t.Fatal(errHeartbeat)
			}
			check(a.IP, b.IP)
			if errExpire := f.repo.db.Model(&HomeProcessIncarnationRecord{}).Where("home_ip = ?", b.IP).Update("last_seen_at", replacement.StartedAt.Add(-time.Hour)).Error; errExpire != nil {
				t.Fatal(errExpire)
			}
			check(a.IP)
		})
	}
}
