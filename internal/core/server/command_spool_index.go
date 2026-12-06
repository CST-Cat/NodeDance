package server

import (
	"context"
	"database/sql"
	"hash/maphash"
	"sync/atomic"
)

type commandSpoolIndex struct {
	seed  maphash.Seed
	words [1 << 15]atomic.Uint64
}

func loadCommandSpoolIndex(ctx context.Context, db *sql.DB) (*commandSpoolIndex, error) {
	index := &commandSpoolIndex{seed: maphash.MakeSeed()}
	rows, err := db.QueryContext(ctx, `SELECT key_hash FROM queued_host_commands`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		index.add(key)
	}
	return index, rows.Err()
}

func (index *commandSpoolIndex) bucket(key string) (*atomic.Uint64, uint64) {
	hash := maphash.String(index.seed, key)
	mask := uint64(1)<<(hash&63) | uint64(1)<<((hash>>6)&63) | uint64(1)<<((hash>>12)&63)
	return &index.words[(hash>>18)&uint64(len(index.words)-1)], mask
}

func (index *commandSpoolIndex) add(key string) {
	word, mask := index.bucket(key)
	word.Or(mask)
}

func (index *commandSpoolIndex) mayContain(key string) bool {
	word, mask := index.bucket(key)
	return word.Load()&mask == mask
}
