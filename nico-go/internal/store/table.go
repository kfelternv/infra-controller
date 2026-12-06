// Package store is the in-memory database behind nico-go. It replaces the
// Postgres schemas of NICo Core and NICo REST with typed tables guarded by
// reader/writer locks. Nothing is persisted: a restart is an empty site.
package store

import (
	"sort"
	"sync"
)

// Table is a keyed collection with a stable insertion order, so list and
// paging reads return rows in the order they were created.
type Table[V any] struct {
	mu    sync.RWMutex
	rows  map[string]entry[V]
	order []string // keys in insertion order; a deleted key leaves ""
	holes int
}

type entry[V any] struct {
	row V
	pos int
}

// NewTable returns an empty table.
func NewTable[V any]() *Table[V] {
	return &Table[V]{rows: make(map[string]entry[V])}
}

// Insert adds a row and reports false, leaving the table unchanged, when the
// key is already present.
func (t *Table[V]) Insert(key string, row V) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.rows[key]; exists {
		return false
	}
	t.rows[key] = entry[V]{row: row, pos: len(t.order)}
	t.order = append(t.order, key)
	return true
}

// Put adds or replaces a row.
func (t *Table[V]) Put(key string, row V) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, exists := t.rows[key]; exists {
		t.rows[key] = entry[V]{row: row, pos: e.pos}
		return
	}
	t.rows[key] = entry[V]{row: row, pos: len(t.order)}
	t.order = append(t.order, key)
}

// Get returns the row stored under key.
func (t *Table[V]) Get(key string) (V, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	e, ok := t.rows[key]
	return e.row, ok
}

// Update runs change on the row under key while holding the write lock and
// stores what it returns. It reports false when the key is absent.
func (t *Table[V]) Update(key string, change func(V) V) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.rows[key]
	if !ok {
		return false
	}
	e.row = change(e.row)
	t.rows[key] = e
	return true
}

// Delete removes the row under key and reports whether it was present.
func (t *Table[V]) Delete(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.rows[key]
	if !ok {
		return false
	}
	delete(t.rows, key)
	t.order[e.pos] = ""
	t.holes++
	if t.holes > 64 && t.holes > len(t.order)/2 {
		t.compact()
	}
	return true
}

// compact drops the holes deletes left in the order. The caller holds mu.
func (t *Table[V]) compact() {
	kept := t.order[:0]
	for _, k := range t.order {
		if k == "" {
			continue
		}
		e := t.rows[k]
		e.pos = len(kept)
		t.rows[k] = e
		kept = append(kept, k)
	}
	t.order, t.holes = kept, 0
}

// Len returns the number of rows.
func (t *Table[V]) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.rows)
}

// Keys returns every key in insertion order.
func (t *Table[V]) Keys() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	keys := make([]string, 0, len(t.rows))
	for _, k := range t.order {
		if k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// SortedKeys returns every key in ascending order.
func (t *Table[V]) SortedKeys() []string {
	keys := t.Keys()
	sort.Strings(keys)
	return keys
}

// All returns every row in insertion order.
func (t *Table[V]) All() []V {
	t.mu.RLock()
	defer t.mu.RUnlock()
	rows := make([]V, 0, len(t.rows))
	for _, k := range t.order {
		if k != "" {
			rows = append(rows, t.rows[k].row)
		}
	}
	return rows
}

// Select returns the rows for the given keys, skipping keys that are absent.
func (t *Table[V]) Select(keys []string) []V {
	t.mu.RLock()
	defer t.mu.RUnlock()
	rows := make([]V, 0, len(keys))
	for _, k := range keys {
		if e, ok := t.rows[k]; ok {
			rows = append(rows, e.row)
		}
	}
	return rows
}

// Scan calls visit for each row in insertion order until it returns false.
// visit runs under the read lock and must not call back into the table.
func (t *Table[V]) Scan(visit func(V) bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, k := range t.order {
		if k == "" {
			continue
		}
		if e := t.rows[k]; !visit(e.row) {
			return
		}
	}
}

// Filter returns the rows keep accepts, in insertion order.
func (t *Table[V]) Filter(keep func(V) bool) []V {
	var rows []V
	t.Scan(func(row V) bool {
		if keep(row) {
			rows = append(rows, row)
		}
		return true
	})
	return rows
}
