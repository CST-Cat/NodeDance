package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const historySQLChunk = 128

type metricIdentity struct {
	node string
	key  string
}

type historySample struct {
	metric    metricIdentity
	bucket    int64
	value     float64
	sampledAt time.Time
	fine      bool
}

func (s historySample) cursorIdentity() metricIdentity {
	if s.fine {
		return metricIdentity{s.metric.node, "5s:" + s.metric.key}
	}
	return s.metric
}

type historyCursor struct {
	timestamp int64
	valid     bool
	changed   bool
}

type bucketIdentity struct {
	metricIdentity
	bucket int64
}

type historyAggregate struct {
	bucketIdentity
	count   int64
	sum     float64
	minimum float64
	maximum float64
}

type historyBuckets struct {
	index map[bucketIdentity]int
	rows  []historyAggregate
}

func (b *historyBuckets) add(sample historySample) {
	key := bucketIdentity{sample.metric, sample.bucket}
	if index, ok := b.index[key]; ok {
		row := &b.rows[index]
		row.count++
		row.sum += sample.value
		row.minimum = min(row.minimum, sample.value)
		row.maximum = max(row.maximum, sample.value)
		return
	}
	b.index[key] = len(b.rows)
	b.rows = append(b.rows, historyAggregate{key, 1, sample.value, sample.value, sample.value})
}

func (w *BatchWriter) appendSnapshots(ctx context.Context, batch []snapshotWrite) error {
	if w.store.DB == nil || w.store.Reader == nil {
		return errors.New("metric history database unavailable")
	}
	samples := make([]historySample, 0, len(batch)*8)
	var recordings []snapshotWrite
	for _, record := range batch {
		if record.node == "" || record.received.IsZero() {
			return errors.New("metric history identity or timestamp is invalid")
		}
		values := snapshotValues(record.snapshot)
		if len(values) == 0 {
			continue
		}
		bucket := record.received.UTC().Truncate(time.Minute).Unix()
		for _, item := range values {
			samples = append(samples, historySample{metric: metricIdentity{record.node, item.key}, bucket: bucket, value: item.value, sampledAt: item.sampledAt})
		}
		samples = fineObservations(samples, record)
		if record.snapshot.Host != nil && record.snapshot.Host.Observability != nil {
			recordings = append(recordings, record)
		}
	}
	if len(samples) == 0 {
		return nil
	}

	cursors, err := readHistoryCursors(ctx, w.store.Reader, samples)
	if err != nil {
		return fmt.Errorf("read metric history cursors: %w", err)
	}
	minute := historyBuckets{index: make(map[bucketIdentity]int)}
	fine := historyBuckets{index: make(map[bucketIdentity]int)}
	var changed []metricIdentity
	for _, item := range samples {
		if !item.sampledAt.IsZero() {
			key := item.cursorIdentity()
			cursor := cursors[key]
			timestamp := item.sampledAt.UnixNano()
			if cursor.valid && cursor.timestamp == timestamp {
				continue
			}
			if !cursor.changed {
				changed = append(changed, key)
			}
			cursors[key] = historyCursor{timestamp: timestamp, valid: true, changed: true}
		}
		if item.fine {
			fine.add(item)
		} else {
			minute.add(item)
		}
	}
	cursorArgs := make([]any, 0, len(changed)*3)
	for _, key := range changed {
		cursorArgs = append(cursorArgs, key.node, key.key, cursors[key].timestamp)
	}
	minuteArgs, fineArgs := historyBucketArgs(minute.rows), historyBucketArgs(fine.rows)
	tx, err := w.store.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin metric history insert: %w", err)
	}
	defer tx.Rollback()
	const insertCursor = "INSERT INTO metric_sample_cursor(node_id,metric_key,sampled_at) VALUES "
	const updateCursor = " ON CONFLICT(node_id,metric_key) DO UPDATE SET sampled_at=excluded.sampled_at WHERE excluded.sampled_at!=metric_sample_cursor.sampled_at"
	if err := execHistoryRows(ctx, tx, insertCursor, "(?,?,?)", updateCursor, 3, cursorArgs); err != nil {
		return fmt.Errorf("write metric history cursors: %w", err)
	}
	if err := writeHistoryBuckets(ctx, tx, "metrics_minute", minuteArgs); err != nil {
		return fmt.Errorf("append minute metric history: %w", err)
	}
	if err := writeHistoryBuckets(ctx, tx, "metrics_fine", fineArgs); err != nil {
		return fmt.Errorf("append fine metric history: %w", err)
	}
	for _, record := range recordings {
		if err := recordSnapshot(ctx, tx, record.node, record.snapshot, record.received); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit metric history batch: %w", err)
	}
	return nil
}

func readHistoryCursors(ctx context.Context, reader *sql.DB, samples []historySample) (map[metricIdentity]historyCursor, error) {
	cursors := make(map[metricIdentity]historyCursor, len(samples))
	nodes := make(map[string]struct{})
	var args []any
	for _, item := range samples {
		if item.sampledAt.IsZero() {
			continue
		}
		if _, ok := nodes[item.metric.node]; !ok {
			nodes[item.metric.node] = struct{}{}
			args = append(args, item.metric.node)
		}
	}
	if len(args) == 0 {
		return cursors, nil
	}
	query := "SELECT node_id,metric_key,sampled_at FROM metric_sample_cursor WHERE node_id IN (" + sqlRows("?", len(args)) + ")"
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key metricIdentity
		var timestamp int64
		if err := rows.Scan(&key.node, &key.key, &timestamp); err != nil {
			return nil, err
		}
		cursors[key] = historyCursor{timestamp: timestamp, valid: true}
	}
	return cursors, rows.Err()
}

func historyBucketArgs(rows []historyAggregate) []any {
	args := make([]any, 0, len(rows)*7)
	for _, row := range rows {
		args = append(args, row.node, row.key, row.bucket, row.count, row.sum, row.minimum, row.maximum)
	}
	return args
}

func writeHistoryBuckets(ctx context.Context, tx *sql.Tx, table string, args []any) error {
	const columns = "(node_id,metric_key,bucket_at,sample_count,sample_sum,minimum,maximum) VALUES "
	const update = " ON CONFLICT(node_id,metric_key,bucket_at) DO UPDATE SET " +
		"sample_count=sample_count+excluded.sample_count,sample_sum=sample_sum+excluded.sample_sum," +
		"minimum=MIN(minimum,excluded.minimum),maximum=MAX(maximum,excluded.maximum)"
	return execHistoryRows(ctx, tx, "INSERT INTO "+table+columns, "(?,?,?,?,?,?,?)", update, 7, args)
}

func execHistoryRows(ctx context.Context, tx *sql.Tx, insert, row, update string, width int, args []any) error {
	fullSize := historySQLChunk * width
	var statement *sql.Stmt
	if len(args) >= 2*fullSize {
		var err error
		statement, err = tx.PrepareContext(ctx, insert+sqlRows(row, historySQLChunk)+update)
		if err != nil {
			return err
		}
		defer statement.Close()
	}
	for group := range slices.Chunk(args, fullSize) {
		var err error
		if statement != nil && len(group) == fullSize {
			_, err = statement.ExecContext(ctx, group...)
		} else {
			_, err = tx.ExecContext(ctx, insert+sqlRows(row, len(group)/width)+update, group...)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func sqlRows(row string, count int) string {
	return strings.Repeat(row+",", count-1) + row
}
