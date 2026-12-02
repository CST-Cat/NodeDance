package history

import (
	"context"
	"errors"
	"log"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CST-Cat/NodeDance/internal/protocol"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	maxHistoryBatch         = 16
	maxHistoryWindow        = 4096
	maxHistoryTransaction   = 128
	maxHistoryBufferedBytes = 16 << 20
	historyBatchWait        = 5 * time.Millisecond
	historyWindowWait       = 2 * time.Second
	historyWindowIdle       = 250 * time.Millisecond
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
	ready := make(chan []snapshotWrite)
	go w.collect(writeCtx, ready)
	var nextErrorLog, nextDropLog time.Time
	logDrops := func() {
		if dropped := w.dropped.Swap(0); dropped > 0 {
			log.Printf("NodeDance metric history queue full: %d snapshots were not queued", dropped)
		}
	}
	defer logDrops()
	for window := range ready {
		if len(window) > maxHistoryBatch {
			sort.SliceStable(window, func(i, j int) bool { return window[i].node < window[j].node })
		}
		for batch := range slices.Chunk(window, maxHistoryTransaction) {
			err := w.store.appendSnapshots(writeCtx, batch)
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
					_ = w.store.appendSnapshots(writeCtx, batch[index:index+1])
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
			if writeCtx.Err() != nil {
				return
			}
		}
	}
}

func (w *BatchWriter) collect(ctx context.Context, ready chan<- []snapshotWrite) {
	defer close(ready)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	timer.Stop()
	var denseUntil time.Time
	for {
		var first snapshotWrite
		select {
		case <-ctx.Done():
			return
		case selected, ok := <-w.pending:
			if !ok {
				return
			}
			first = selected
		}
		limit, wait := maxHistoryBatch, historyBatchWait
		if time.Now().Before(denseUntil) || len(w.pending) >= maxHistoryBatch {
			limit, wait = maxHistoryWindow, historyWindowWait
		}
		window := make([]snapshotWrite, 1, maxHistoryBatch)
		window[0] = first
		timer.Reset(wait)
	collect:
		for len(window) < limit {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				break collect
			case item, ok := <-w.pending:
				if !ok {
					break collect
				}
				window = append(window, item)
			}
		}
		timer.Stop()
		if len(window) >= maxHistoryTransaction {
			denseUntil = time.Now().Add(historyWindowIdle)
		}
		select {
		case <-ctx.Done():
			return
		case ready <- window:
		}
	}
}
