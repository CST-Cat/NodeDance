package history

import (
	"context"
	"time"

	"github.com/CST-Cat/NodeDance/internal/protocol"
)

const (
	maxHistoryBatch  = 16
	historyBatchWait = 5 * time.Millisecond
)

type snapshotWrite struct {
	node     string
	snapshot protocol.MetricsSnapshot
	received time.Time
	finished chan error
}

type BatchWriter struct {
	store   Store
	pending chan snapshotWrite
	stopped chan struct{}
}

func NewBatchWriter(store Store) *BatchWriter {
	return &BatchWriter{store: store, pending: make(chan snapshotWrite, 256), stopped: make(chan struct{})}
}

func (w *BatchWriter) Append(ctx context.Context, node string, snapshot protocol.MetricsSnapshot, received time.Time) error {
	item := snapshotWrite{node: node, snapshot: snapshot, received: received, finished: make(chan error, 1)}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.stopped:
		return context.Canceled
	case w.pending <- item:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.stopped:
		return context.Canceled
	case err := <-item.finished:
		return err
	}
}

func (w *BatchWriter) Run(ctx context.Context) {
	defer close(w.stopped)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	timer.Stop()
	batch := make([]snapshotWrite, 0, maxHistoryBatch)
	for {
		select {
		case <-ctx.Done():
			return
		case first := <-w.pending:
			batch = append(batch[:0], first)
		}
		timer.Reset(historyBatchWait)
	collect:
		for len(batch) < cap(batch) {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				break collect
			case item := <-w.pending:
				batch = append(batch, item)
			}
		}
		timer.Stop()
		err := w.store.appendSnapshots(ctx, batch)
		for _, item := range batch {
			item.finished <- err
		}
		clear(batch)
	}
}
