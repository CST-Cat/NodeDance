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

func (s Store) appendSnapshots(ctx context.Context, batch []snapshotWrite) error {
	if s.DB == nil {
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

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin metric history insert: %w", err)
	}
	defer tx.Rollback()
	cursors, keys, err := readHistoryCursors(ctx, tx, samples)
	if err != nil {
		return fmt.Errorf("read metric history cursors: %w", err)
	}
	minute := historyBuckets{index: make(map[bucketIdentity]int)}
	fine := historyBuckets{index: make(map[bucketIdentity]int)}
	for _, item := range samples {
		if !item.sampledAt.IsZero() {
			key := item.cursorIdentity()
			cursor := cursors[key]
			timestamp := item.sampledAt.UnixNano()
			if cursor.valid && cursor.timestamp == timestamp {
				continue
			}
			cursors[key] = historyCursor{timestamp: timestamp, valid: true, changed: true}
		}
		if item.fine {
			fine.add(item)
		} else {
			minute.add(item)
		}
	}
	if err := writeHistoryCursors(ctx, tx, cursors, keys); err != nil {
		return fmt.Errorf("write metric history cursors: %w", err)
	}
	if err := writeHistoryBuckets(ctx, tx, "metrics_minute", minute.rows); err != nil {
		return fmt.Errorf("append minute metric history: %w", err)
	}
	if err := writeHistoryBuckets(ctx, tx, "metrics_fine", fine.rows); err != nil {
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

func readHistoryCursors(ctx context.Context, tx *sql.Tx, samples []historySample) (map[metricIdentity]historyCursor, []metricIdentity, error) {
	cursors := make(map[metricIdentity]historyCursor, len(samples))
	keys := make([]metricIdentity, 0, len(samples))
	for _, item := range samples {
		if item.sampledAt.IsZero() {
			continue
		}
		key := item.cursorIdentity()
		if _, ok := cursors[key]; !ok {
			keys = append(keys, key)
			cursors[key] = historyCursor{}
		}
	}
	args := make([]any, 0, historySQLChunk*2)
	for group := range slices.Chunk(keys, historySQLChunk) {
		args = args[:0]
		for _, key := range group {
			args = append(args, key.node, key.key)
		}
		query := "WITH targets(node_id,metric_key) AS (VALUES " + sqlRows("(?,?)", len(group)) +
			") SELECT c.node_id,c.metric_key,c.sampled_at FROM targets CROSS JOIN metric_sample_cursor c ON c.node_id=targets.node_id AND c.metric_key=targets.metric_key"
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var key metricIdentity
			var timestamp int64
			if err := rows.Scan(&key.node, &key.key, &timestamp); err != nil {
				rows.Close()
				return nil, nil, err
			}
			cursors[key] = historyCursor{timestamp: timestamp, valid: true}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, err
		}
		rows.Close()
	}
	return cursors, keys, nil
}

func writeHistoryCursors(ctx context.Context, tx *sql.Tx, cursors map[metricIdentity]historyCursor, keys []metricIdentity) error {
	const insert = "INSERT INTO metric_sample_cursor(node_id,metric_key,sampled_at) VALUES "
	const update = " ON CONFLICT(node_id,metric_key) DO UPDATE SET sampled_at=excluded.sampled_at WHERE excluded.sampled_at!=metric_sample_cursor.sampled_at"
	args := make([]any, 0, historySQLChunk*3)
	for group := range slices.Chunk(keys, historySQLChunk) {
		args = args[:0]
		for _, key := range group {
			if cursor := cursors[key]; cursor.changed {
				args = append(args, key.node, key.key, cursor.timestamp)
			}
		}
		if len(args) != 0 {
			if _, err := tx.ExecContext(ctx, insert+sqlRows("(?,?,?)", len(args)/3)+update, args...); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeHistoryBuckets(ctx context.Context, tx *sql.Tx, table string, rows []historyAggregate) error {
	const columns = "(node_id,metric_key,bucket_at,sample_count,sample_sum,minimum,maximum) VALUES "
	const update = " ON CONFLICT(node_id,metric_key,bucket_at) DO UPDATE SET " +
		"sample_count=sample_count+excluded.sample_count,sample_sum=sample_sum+excluded.sample_sum," +
		"minimum=MIN(minimum,excluded.minimum),maximum=MAX(maximum,excluded.maximum)"
	args := make([]any, 0, historySQLChunk*7)
	for group := range slices.Chunk(rows, historySQLChunk) {
		args = args[:0]
		for _, row := range group {
			args = append(args, row.node, row.key, row.bucket, row.count, row.sum, row.minimum, row.maximum)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+columns+sqlRows("(?,?,?,?,?,?,?)", len(group))+update, args...); err != nil {
			return err
		}
	}
	return nil
}

func sqlRows(row string, count int) string {
	return strings.Repeat(row+",", count-1) + row
}
