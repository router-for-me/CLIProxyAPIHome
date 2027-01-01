package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

type EventWatcher struct {
	repo           *Repository
	lastSeenID     int64
	hasLastSeen    bool
	detailsPending bool
	pollInterval   time.Duration
	wake           chan struct{}
	onEvent        func(context.Context, ClusterEventRecord) error
}

// NewEventWatcher creates a new event watcher.
func NewEventWatcher(repo *Repository, pollInterval time.Duration, onEvent func(context.Context, ClusterEventRecord) error) *EventWatcher {
	return &EventWatcher{
		repo:         repo,
		pollInterval: pollInterval,
		wake:         make(chan struct{}, 1),
		onEvent:      onEvent,
	}
}

// NewEventWatcherFrom creates a new event watcher from.
func NewEventWatcherFrom(repo *Repository, pollInterval time.Duration, lastSeenID int64, onEvent func(context.Context, ClusterEventRecord) error) *EventWatcher {
	watcher := NewEventWatcher(repo, pollInterval, onEvent)
	watcher.lastSeenID = lastSeenID
	watcher.hasLastSeen = true
	return watcher
}

// Wake coalesces committed events. Only Start advances the ordered event cursor.
func (w *EventWatcher) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Start starts the process.
func (w *EventWatcher) Start(ctx context.Context) error {
	// Keep validation before state changes so failures leave existing data intact.
	if w == nil {
		return fmt.Errorf("cluster event watcher is nil")
	}
	if w.repo == nil {
		return fmt.Errorf("cluster event watcher repository is nil")
	}
	if w.onEvent == nil {
		return fmt.Errorf("cluster event watcher callback is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	interval := w.pollInterval
	if interval <= 0 {
		interval = time.Second
	}

	if !w.hasLastSeen {
		var maxID int64
		errMaxID := retryClusterOperation(ctx, "event watermark", func() error {
			var errRead error
			maxID, errRead = w.repo.MaxEventID(ctx)
			return errRead
		})
		if errMaxID != nil {
			return errMaxID
		}
		w.lastSeenID = maxID
		w.hasLastSeen = true
	}

	// Load after taking the high-water mark so concurrent changes cannot be missed.
	w.detailsPending = true
	w.refreshTransactionDetails(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-w.wake:
		}
		if errPoll := w.poll(ctx); errPoll != nil {
			if ctx.Err() != nil {
				return nil
			}
			return errPoll
		}
	}
}

// poll handles a poll.
func (w *EventWatcher) poll(ctx context.Context) error {
	var events []ClusterEventRecord
	errEvents := retryClusterOperation(ctx, "event poll", func() error {
		var errRead error
		events, errRead = w.eventsAfter(ctx, w.lastSeenID)
		return errRead
	})
	if errEvents != nil {
		return errEvents
	}
	for _, event := range events {
		if event.Scope == TransactionDetailsEventScope {
			w.detailsPending = true
		} else if strings.EqualFold(strings.TrimSpace(event.Scope), "cpa-fence") {
			// The local fence stays closed and both database writes check
			// the exact lifetime and revision. Other callbacks may have
			// non-repeatable side effects, so never replay the whole poll.
			if errFence := retryClusterOperation(ctx, "CPA fence", func() error {
				return w.onEvent(ctx, event)
			}); errFence != nil {
				return errFence
			}
		} else if errEvent := w.onEvent(ctx, event); errEvent != nil {
			return errEvent
		}
		w.lastSeenID = int64(event.ID)
	}
	w.refreshTransactionDetails(ctx)
	return nil
}

// Coalesce changes and retry diagnostic reads without blocking unrelated events.
func (w *EventWatcher) refreshTransactionDetails(ctx context.Context) {
	if !w.detailsPending {
		return
	}
	if _, errRead := w.repo.TransactionDetails(ctx); errRead != nil {
		if ctx.Err() == nil {
			log.Warn("cluster transaction details refresh failed; retrying on next poll")
		}
		return
	}
	w.detailsPending = false
}

// eventsAfter handles an events after.
func (w *EventWatcher) eventsAfter(ctx context.Context, id int64) ([]ClusterEventRecord, error) {
	db, errDB := w.repo.database()
	if errDB != nil {
		return nil, errDB
	}
	var events []ClusterEventRecord
	if errFind := db.WithContext(contextOrBackground(ctx)).Where("id > ?", id).Order("id").Find(&events).Error; errFind != nil {
		return nil, errFind
	}
	return events, nil
}
