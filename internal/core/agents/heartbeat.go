package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

const (
	maxHeartbeatBatch  = 32
	heartbeatBatchWait = 20 * time.Millisecond
	heartbeatUpdateSQL = `UPDATE nodes SET heartbeat_sequence=?, last_seen_at=?, updated_at=?, capabilities_json=COALESCE(?,capabilities_json)
		WHERE id=? AND connection_generation=? AND status='online' AND heartbeat_sequence<? AND last_seen_at>?`
)

type heartbeatWrite struct {
	ctx          context.Context
	nodeID       string
	generation   uint64
	sequence     uint64
	seenAt       int64
	cutoff       int64
	capabilities sql.NullString
	finished     chan error
	err          error
}

type heartbeatWriter struct {
	db      *sql.DB
	pending chan heartbeatWrite
	stopped chan struct{}
}

func newHeartbeatWriter(db *sql.DB) heartbeatWriter {
	return heartbeatWriter{db: db, pending: make(chan heartbeatWrite, 256), stopped: make(chan struct{})}
}

func (r *Repository) AcceptHeartbeat(ctx context.Context, identity Identity, generation, sequence uint64, offlineAfter time.Duration, capabilities []string) (time.Time, error) {
	if generation == 0 || sequence == 0 {
		return time.Time{}, ErrStaleConnection
	}
	if generation > math.MaxInt64 || sequence > math.MaxInt64 {
		return time.Time{}, errors.New("Agent heartbeat exceeds SQLite integer range")
	}
	now := r.now()
	entry := heartbeatWrite{
		ctx: ctx, nodeID: identity.NodeID, generation: generation, sequence: sequence,
		seenAt: now.UnixNano(), cutoff: now.Add(-offlineAfter).UnixNano(), finished: make(chan error, 1),
	}
	if capabilities != nil {
		if len(capabilities) > 32 {
			return time.Time{}, errors.New("Agent capability report exceeds protocol limit")
		}
		encoded, err := json.Marshal(capabilities)
		if err != nil {
			return time.Time{}, fmt.Errorf("encode Agent capabilities: %w", err)
		}
		entry.capabilities = sql.NullString{String: string(encoded), Valid: true}
	}
	select {
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	case <-r.heartbeats.stopped:
		return time.Time{}, context.Canceled
	case r.heartbeats.pending <- entry:
	}
	select {
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	case <-r.heartbeats.stopped:
		return time.Time{}, context.Canceled
	case err := <-entry.finished:
		if err != nil {
			return time.Time{}, err
		}
		return now, nil
	}
}

func (r *Repository) RunHeartbeatWriter(ctx context.Context) {
	w := &r.heartbeats
	defer close(w.stopped)
	timer := time.NewTimer(heartbeatBatchWait)
	timer.Stop()
	defer timer.Stop()
	batch := make([]heartbeatWrite, 0, maxHeartbeatBatch)
	for {
		select {
		case <-ctx.Done():
			return
		case first := <-w.pending:
			batch = append(batch[:0], first)
		}
		timer.Reset(heartbeatBatchWait)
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
		if err := w.commit(ctx, batch); err != nil {
			for index := range batch {
				if batch[index].err == nil {
					batch[index].err = err
				}
			}
		}
		for _, entry := range batch {
			entry.finished <- entry.err
		}
		clear(batch)
	}
}

func (w *heartbeatWriter) commit(ctx context.Context, batch []heartbeatWrite) error {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin Agent heartbeat batch: %w", err)
	}
	defer tx.Rollback()
	statement, err := tx.PrepareContext(ctx, heartbeatUpdateSQL)
	if err != nil {
		return fmt.Errorf("prepare Agent heartbeat update: %w", err)
	}
	defer statement.Close()
	for index := range batch {
		entry := &batch[index]
		if entry.err = entry.ctx.Err(); entry.err != nil {
			continue
		}
		result, err := statement.ExecContext(ctx, entry.sequence, entry.seenAt, entry.seenAt, entry.capabilities, entry.nodeID, entry.generation, entry.sequence, entry.cutoff)
		if err != nil {
			return fmt.Errorf("record Agent heartbeat: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil || changed != 1 {
			entry.err = ErrStaleConnection
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit Agent heartbeat batch: %w", err)
	}
	return nil
}
