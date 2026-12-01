package history

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/CST-Cat/NodeDance/internal/protocol"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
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
	var nextErrorLog time.Time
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
		if err != nil && ctx.Err() == nil && time.Now().After(nextErrorLog) {
			log.Printf("NodeDance metric history write failed: %v", err)
			nextErrorLog = time.Now().Add(time.Minute)
		}
		var sqliteErr *sqlite.Error
		isolate := len(batch) > 1 && errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_CONSTRAINT
		for index, item := range batch {
			result := err
			if isolate {
				result = w.store.appendSnapshots(ctx, batch[index:index+1])
			}
			item.finished <- result
		}
		clear(batch)
	}
}
