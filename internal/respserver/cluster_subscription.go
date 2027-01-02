package respserver

import (
	"context"
	"time"

	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	log "github.com/sirupsen/logrus"
)

const clusterChangeDebounce = 100 * time.Millisecond

type clusterSubscriptionUpdate struct {
	payload        []byte
	checkRebalance bool
}

// clusterSubscriptionBroadcast shares database work, not per-connection liveness.
// Its subscribers are protected by Server.clusterBroadcastMu.
type clusterSubscriptionBroadcast struct {
	cancel      context.CancelFunc
	subscribers map[chan clusterSubscriptionUpdate]struct{}
	changes     chan struct{}
	lastHomes   cluster.HomeSet
}

// RequestClusterUpdate wakes the shared publisher without making a database
// listener or election wait for queries or slow subscribers.
func (s *Server) RequestClusterUpdate() {
	s.clusterBroadcastMu.Lock()
	defer s.clusterBroadcastMu.Unlock()
	if broadcast := s.clusterBroadcast; broadcast != nil {
		select {
		case broadcast.changes <- struct{}{}:
		default:
		}
	}
}

func (s *Server) subscribeClusterUpdates() (<-chan clusterSubscriptionUpdate, func()) {
	s.clusterBroadcastMu.Lock()
	defer s.clusterBroadcastMu.Unlock()

	broadcast := s.clusterBroadcast
	if broadcast == nil {
		// No individual subscriber owns the shared refresh context.
		ctx, cancel := context.WithCancel(context.Background())
		broadcast = &clusterSubscriptionBroadcast{
			cancel:      cancel,
			subscribers: make(map[chan clusterSubscriptionUpdate]struct{}),
			changes:     make(chan struct{}, 1),
		}
		s.clusterBroadcast = broadcast
		go func() {
			ticker := time.NewTicker(clusterSubscriptionUpdateInterval)
			defer ticker.Stop()
			s.runClusterSubscriptionUpdates(ctx, broadcast, ticker.C)
		}()
	}
	updates := make(chan clusterSubscriptionUpdate, 1)
	broadcast.subscribers[updates] = struct{}{}
	return updates, func() {
		s.clusterBroadcastMu.Lock()
		defer s.clusterBroadcastMu.Unlock()
		delete(broadcast.subscribers, updates)
		if len(broadcast.subscribers) == 0 && s.clusterBroadcast == broadcast {
			s.clusterBroadcast = nil
			broadcast.cancel()
		}
	}
}

func (s *Server) runClusterSubscriptionUpdates(ctx context.Context, broadcast *clusterSubscriptionBroadcast, ticks <-chan time.Time) {
	var pending <-chan time.Time
	for {
		periodic := false
		select {
		case <-ctx.Done():
			return
		case <-broadcast.changes:
			// Bound the window from the first change even during a restart storm.
			if pending == nil {
				pending = time.After(clusterChangeDebounce)
			}
			continue
		case <-pending:
			// A simultaneous periodic tick can satisfy both requests.
			select {
			case <-ticks:
				periodic = true
			default:
			}
		case <-ticks:
			periodic = true
		}
		pending = nil
		// The next snapshot covers everything queued before the read. Keep
		// any changes arriving during the query for a subsequent refresh.
		select {
		case <-broadcast.changes:
		default:
		}
		if ctx.Err() != nil {
			return
		}
		s.broadcastClusterSubscriptionUpdate(ctx, broadcast, periodic)
	}
}

func (s *Server) broadcastClusterSubscriptionUpdate(ctx context.Context, broadcast *clusterSubscriptionBroadcast, periodic bool) {
	previous := broadcast.lastHomes
	if periodic {
		s.syncClusterClientCount(ctx)
		previous = nil
	}
	payload, homes, errPayload := s.cluster.ClusterNodes(ctx, previous)
	if ctx.Err() != nil {
		return
	}
	if errPayload != nil {
		log.Warnf("failed to build cluster update for subscribers: %v", errPayload)
		payload = nil
	} else {
		broadcast.lastHomes = homes
	}
	if !periodic && len(payload) == 0 {
		return
	}

	s.clusterBroadcastMu.Lock()
	defer s.clusterBroadcastMu.Unlock()
	for updates := range broadcast.subscribers {
		// Keep the newest successful snapshot and any pending periodic work.
		next := clusterSubscriptionUpdate{payload: payload, checkRebalance: periodic}
		select {
		case queued := <-updates:
			next.checkRebalance = next.checkRebalance || queued.checkRebalance
			if len(next.payload) == 0 {
				next.payload = queued.payload
			}
		default:
		}
		updates <- next
	}
}
