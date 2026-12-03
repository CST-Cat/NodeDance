package audit

import (
	"context"
	"database/sql"
	"time"
)

const (
	maxAuditBatch  = 32
	auditBatchWait = 3 * time.Millisecond
)

type batchEntry struct {
	args     []any
	finished chan error
}

type BatchWriter struct {
	db      *sql.DB
	pending chan batchEntry
	stopped chan struct{}
}

func NewBatchWriter(db *sql.DB) *BatchWriter {
	return &BatchWriter{db: db, pending: make(chan batchEntry, 256), stopped: make(chan struct{})}
}

func (w *BatchWriter) Record(ctx context.Context, event Event) error {
	args, err := eventInsertArgs(event)
	if err != nil {
		return err
	}
	entry := batchEntry{args: args, finished: make(chan error, 1)}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.stopped:
		return context.Canceled
	case w.pending <- entry:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.stopped:
		return context.Canceled
	case err := <-entry.finished:
		return err
	}
}

func (w *BatchWriter) Run(ctx context.Context) {
	defer close(w.stopped)
	timer := time.NewTimer(auditBatchWait)
	defer timer.Stop()
	timer.Stop()
	batch := make([]batchEntry, 0, maxAuditBatch)
	for {
		select {
		case <-ctx.Done():
			return
		case first := <-w.pending:
			batch = append(batch[:0], first)
		}
		timer.Reset(auditBatchWait)
	collect:
		for len(batch) < cap(batch) {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				break collect
			case entry := <-w.pending:
				batch = append(batch, entry)
			}
		}
		timer.Stop()
		err := w.commit(ctx, batch)
		for _, entry := range batch {
			entry.finished <- err
		}
		clear(batch)
	}
}

func (w *BatchWriter) commit(ctx context.Context, batch []batchEntry) error {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	statement, err := tx.PrepareContext(ctx, insertEventSQL)
	if err != nil {
		return err
	}
	defer statement.Close()
	for _, entry := range batch {
		if _, err := statement.ExecContext(ctx, entry.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
