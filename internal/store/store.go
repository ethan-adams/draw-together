// Package store persists a board's durable ops (added objects, erases, and
// clears) so a client joining late, on any node, can replay the current
// drawing. Cursor and hello messages are transient and are never stored.
//
// It offers two implementations of hub.Recorder:
//
//   - MemoryRecorder: single-process, no dependencies (used by `make dev`).
//   - PostgresRecorder: shared across nodes, so catch-up works cluster-wide.
package store

import (
	"encoding/json"
	"sync"
)

// opType reads just the "type" field of a message to classify it.
func opType(payload []byte) string {
	var m struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &m) != nil {
		return ""
	}
	return m.Type
}

func cloneBytes(b []byte) []byte {
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

// MemoryRecorder keeps each board's stroke ops in memory. A "clear" drops the
// board's history. State is not shared between processes, so it only gives
// catch-up on a single node, good enough for local dev.
type MemoryRecorder struct {
	mu     sync.Mutex
	ops    map[string][][]byte
	boards map[string]BoardInfo // control-plane registry (see boards.go)
	limits Limits
	size   map[string]int64 // bytes charged per board
	total  int64            // bytes charged across all boards
}

// NewMemory returns an empty in-memory recorder with DefaultLimits.
func NewMemory() *MemoryRecorder {
	return &MemoryRecorder{
		ops:    make(map[string][][]byte),
		boards: make(map[string]BoardInfo),
		limits: DefaultLimits(),
		size:   make(map[string]int64),
	}
}

// SetLimits replaces the size limits. Call once at startup, before serving.
func (m *MemoryRecorder) SetLimits(l Limits) { m.limits = l }

// dropLocked forgets a board's ops and gives its space back. Caller holds m.mu.
func (m *MemoryRecorder) dropLocked(boardID string) {
	m.total -= m.size[boardID]
	delete(m.size, boardID)
	delete(m.ops, boardID)
}

func (m *MemoryRecorder) Record(boardID string, payload []byte) {
	switch opType(payload) {
	case "add", "erase", "draw":
		// Durable board ops, replayed in order on catch-up: "add" places an
		// object, "erase" removes objects by id, "draw" is a legacy stroke
		// segment. ("clear" wipes; "cursor"/"hello" are transient.)
		cost := opCost(payload)
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.ops[boardID]) >= m.limits.MaxBoardOps ||
			m.size[boardID]+cost > m.limits.MaxBoardBytes ||
			m.total+cost > m.limits.MaxTotalBytes {
			return // over a limit: not stored (see Limits)
		}
		m.ops[boardID] = append(m.ops[boardID], cloneBytes(payload))
		m.size[boardID] += cost
		m.total += cost
	case "clear":
		m.mu.Lock()
		m.dropLocked(boardID)
		m.mu.Unlock()
	}
}

func (m *MemoryRecorder) Catchup(boardID string) [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	src := m.ops[boardID]
	out := make([][]byte, len(src))
	copy(out, src)
	return out
}
