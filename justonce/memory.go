package justonce

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// MemoryStore keeps step results in the process that wrote them. It is the whole
// of stage 1, and its weakness is the point: restart the process and every
// finished step is gone.
type MemoryStore struct {
	mu    sync.Mutex
	steps map[string]json.RawMessage
	locks map[string]string // runID -> the token holding it
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		steps: make(map[string]json.RawMessage),
		locks: make(map[string]string),
	}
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

// TryLock takes the run for this invocation, or reports that someone else has
// it. Correct inside one process, which is the same promise MemoryStore makes
// about steps: two instances of the agent do not see each other's locks any
// more than they see each other's results.
//
// The ttl is ignored, and that is the one behaviour where this and RedisStore
// genuinely differ rather than merely differing in reach. An in-process lock
// needs no expiry, because the only thing that can strand it is a crash, and a
// crash takes this map with it.
func (m *MemoryStore) TryLock(_ context.Context, runID, token string, _ time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, held := m.locks[runID]; held {
		return false, nil
	}
	m.locks[runID] = token
	return true, nil
}

// Unlock is compare-and-delete, for the same reason the redis one is: a token
// that is not ours belongs to whoever took the lock after we lost it.
func (m *MemoryStore) Unlock(_ context.Context, runID, token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.locks[runID] == token {
		delete(m.locks, runID)
	}
	return nil
}

func key(runID, step string) string { return runID + ":" + step }
