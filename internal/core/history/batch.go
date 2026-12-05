package history

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CST-Cat/NodeDance/internal/protocol"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	maxHistoryBatch         = 32
	maxHistoryBufferedBytes = 16 << 20
	historyBatchWait        = 40 * time.Millisecond
	historyShutdownGrace    = 2 * time.Second
)

type snapshotWrite struct {
	node     string
	snapshot protocol.MetricsSnapshot
	received time.Time
	size     int
}

type BatchWriter struct {
	store         Store
	pending       chan snapshotWrite
	mu            sync.Mutex
	closed        bool
	bufferedBytes int
	dropped       atomic.Uint64
}

func NewBatchWriter(store Store) *BatchWriter {
	return &BatchWriter{store: store, pending: make(chan snapshotWrite, 256)}
}

func (w *BatchWriter) Enqueue(node string, snapshot protocol.MetricsSnapshot, received time.Time, size int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if size > maxHistoryBufferedBytes-w.bufferedBytes {
		w.dropped.Add(1)
		return
	}
	select {
	case w.pending <- snapshotWrite{node: node, snapshot: snapshot, received: received, size: size}:
		w.bufferedBytes += size
	default:
		w.dropped.Add(1)
	}
}

func (w *BatchWriter) Run(ctx context.Context) {
	writeCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		w.mu.Lock()
		w.closed = true
		close(w.pending)
		w.mu.Unlock()
		grace := time.NewTimer(historyShutdownGrace)
		defer grace.Stop()
		select {
		case <-writeCtx.Done():
		case <-grace.C:
			cancel()
		}
	})
	defer stop()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	batch := make([]snapshotWrite, 0, maxHistoryBatch)
	var nextErrorLog, nextDropLog time.Time
	logDrops := func() {
		if dropped := w.dropped.Swap(0); dropped > 0 {
			log.Printf("NodeDance metric history queue full: %d snapshots were not queued", dropped)
		}
	}
	defer logDrops()
	for {
		select {
		case <-writeCtx.Done():
			return
		case item, ok := <-w.pending:
			if !ok {
				return
			}
			batch = append(batch[:0], item)
		}
		timer.Reset(historyBatchWait)
	collect:
		for len(batch) < cap(batch) {
			select {
			case <-writeCtx.Done():
				return
			case <-timer.C:
				break collect
			case item, ok := <-w.pending:
				if !ok {
					break collect
				}
				batch = append(batch, item)
			}
		}
		timer.Stop()
		err := w.appendSnapshots(writeCtx, batch)
		now := time.Now()
		if err != nil && writeCtx.Err() == nil && now.After(nextErrorLog) {
			log.Printf("NodeDance metric history write failed: %v", err)
			nextErrorLog = now.Add(time.Minute)
		}
		if w.dropped.Load() > 0 && now.After(nextDropLog) {
			logDrops()
			nextDropLog = now.Add(time.Minute)
		}
		var sqliteErr *sqlite.Error
		if len(batch) > 1 && errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_CONSTRAINT {
			for index := range batch {
				_ = w.appendSnapshots(writeCtx, batch[index:index+1])
			}
		}
		size := 0
		for _, item := range batch {
			size += item.size
		}
		w.mu.Lock()
		w.bufferedBytes -= size
		w.mu.Unlock()
		clear(batch)
	}
}
