package justonce

import (
	"context"
	"encoding/json"
	"sync"
)

// MemoryStore keeps step results in the process that wrote them. It is the whole
// of stage 1, and its weakness is the point: restart the process and every
// finished step is gone.
type MemoryStore struct {
	mu    sync.Mutex
	steps map[string]json.RawMessage
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{steps: make(map[string]json.RawMessage)}
}

func (m *MemoryStore) Get(_ context.Context, runID, step string) (json.RawMessage, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, ok := m.steps[key(runID, step)]
	return raw, ok, nil
}

func (m *MemoryStore) Set(_ context.Context, runID, step string, result json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// copied: a RawMessage is a slice and the caller still holds the original.
	m.steps[key(runID, step)] = append(json.RawMessage(nil), result...)
	return nil
}

func key(runID, step string) string { return runID + ":" + step }
