package auth

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestWeightedSessionAffinityChangingPoolsDoNotStarveEqualWeights(t *testing.T) {
	for _, newSession := range []bool{false, true} {
		t.Run(fmt.Sprintf("new-session=%t", newSession), func(t *testing.T) {
			weighted := &WeightedRoundRobinSelector{}
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: weighted})
			t.Cleanup(selector.Stop)
			auths := []*Auth{
				{ID: "a", Attributes: map[string]string{"priority": "0"}},
				{ID: "b", Attributes: map[string]string{"priority": "1"}},
				{ID: "c", Attributes: map[string]string{"priority": "1"}},
			}
			sticky := Options{Headers: http.Header{"X-Session-ID": {"lower-priority"}}}
			id, _ := extractSessionIDs(sticky.Headers, nil, nil)
			key := sessionBindingKey("codex", id, "model")
			selector.cache.Set(key, "a")
			counts := map[string]int{}
			const warmup, requests = 100, 1000
			for i := range requests {
				picked, errPick := selector.Pick(t.Context(), "codex", "model", sticky, auths)
				if errPick != nil || picked == nil || picked.ID != "a" {
					t.Fatalf("sticky request %d: pick=%v err=%v", i, picked, errPick)
				}
				opts := Options{}
				if newSession {
					opts.Headers = http.Header{"X-Session-ID": {fmt.Sprintf("fresh-%d", i)}}
				}
				picked, errPick = selector.Pick(t.Context(), "codex", "model", opts, auths)
				if errPick != nil || picked == nil || (picked.ID != "b" && picked.ID != "c") {
					t.Fatalf("fresh request %d: pick=%v err=%v", i, picked, errPick)
				}
				if i >= warmup {
					counts[picked.ID]++
				}
			}
			if counts["b"] != (requests-warmup)/2 || counts["c"] != (requests-warmup)/2 {
				t.Fatalf("changing pools starved equal-weight candidates after warmup: %v, want b=450 c=450", counts)
			}
			if binding, ok := selector.cache.Get(key); !ok || binding != "a" {
				t.Fatalf("balancing moved the sticky binding: %q, found=%t", binding, ok)
			}
		})
	}
}

func TestWeightedSessionAffinityPoolIsolation(t *testing.T) {
	for _, reason := range []string{"priority", "retry-exclusion", "cooldown"} {
		for _, weights := range [][2]int{{1, 1}, {3, 1}, {1, 3}, {5, 2}} {
			t.Run(fmt.Sprintf("%s/%d:%d", reason, weights[0], weights[1]), func(t *testing.T) {
				weighted := &WeightedRoundRobinSelector{}
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: weighted})
				t.Cleanup(selector.Stop)
				auths := []*Auth{
					{ID: "a", Attributes: map[string]string{"priority": "0"}},
					{ID: "b", Attributes: map[string]string{"weight": strconv.Itoa(weights[0])}},
					{ID: "c", Attributes: map[string]string{"weight": strconv.Itoa(weights[1])}},
				}
				ctx := t.Context()
				if reason == "priority" {
					auths[1].Attributes["priority"] = "1"
					auths[2].Attributes["priority"] = "1"
				}
				sticky := Options{Headers: http.Header{"X-Session-ID": {"bound-a"}}}
				id, _ := extractSessionIDs(sticky.Headers, nil, nil)
				key := sessionBindingKey("codex", id, "model")
				selector.cache.Set(key, "a")
				const warmup, measured = 1000, 1400
				counts := map[string]int{}
				for i := range warmup + measured {
					picked, errPick := selector.Pick(ctx, "codex", "model", sticky, auths)
					if errPick != nil || picked == nil || picked.ID != "a" {
						t.Fatalf("sticky request %d: pick=%v err=%v", i, picked, errPick)
					}
					freshAuths := auths
					if reason == "retry-exclusion" {
						freshAuths = auths[1:]
					} else if reason == "cooldown" {
						auths[0].ModelStates = map[string]*ModelState{"model": {Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour)}}
					}
					opts := Options{Headers: http.Header{"X-Session-ID": {fmt.Sprintf("fresh-%d", i)}}}
					picked, errPick = selector.Pick(ctx, "codex", "model", opts, freshAuths)
					if errPick != nil || picked == nil || (picked.ID != "b" && picked.ID != "c") {
						t.Fatalf("fresh request %d: pick=%v err=%v", i, picked, errPick)
					}
					if i >= warmup {
						counts[picked.ID]++
					}
					auths[0].ModelStates = nil
				}
				wantB := measured * weights[0] / (weights[0] + weights[1])
				if counts["b"] != wantB || counts["c"] != measured-wantB {
					t.Fatalf("cross-pool traffic distorted cold selections: %v, want b=%d c=%d", counts, wantB, measured-wantB)
				}
				if bound, ok := selector.cache.Get(key); !ok || bound != "a" {
					t.Fatalf("binding moved: %q, found=%t", bound, ok)
				}
			})
		}
	}
}
