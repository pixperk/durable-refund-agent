package justonce

import (
	"context"
	"fmt"
	"strings"
)

// Resetter is a store that can throw away every run it holds.
//
// Optional, like Inspector, and for the same reason: Store stays four methods,
// and a store that cannot do this is still a perfectly good store. Nothing in
// the engine calls it. It exists for the inspector's dev mode, where starting a
// demo from nothing beats restarting the process.
//
// Destructive and not scoped to one run, so a caller holding a store that
// shares a Redis with anything else must not call it.
type Resetter interface {
	Reset(ctx context.Context) (int, error)
}

// Reset drops every step, lock and event. It returns how many runs went.
func (m *MemoryStore) Reset(_ context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	runs := make(map[string]struct{}, len(m.steps))
	for key := range m.steps {
		// key(runID, step) joins on a colon and a run id cannot contain one,
		// so the first colon is the boundary.
		if runID, _, ok := strings.Cut(key, ":"); ok && runID != "" {
			runs[runID] = struct{}{}
		}
	}

	clear(m.steps)
	clear(m.locks)
	return len(runs), nil
}

// Reset deletes every key this store owns, which is everything under run:*.
//
// It scans rather than calling FLUSHDB, because the database may not be ours
// alone. That is slower, and it is the only version safe to ship.
func (s *RedisStore) Reset(ctx context.Context) (int, error) {
	runs := make(map[string]struct{})

	// collected first, then deleted: deleting inside the iteration mutates the
	// keyspace the cursor is walking.
	var keys []string
	iter := s.rdb.Scan(ctx, 0, "run:*", scanCount).Iterator()
	for iter.Next(ctx) {
		key := iter.Val()
		keys = append(keys, key)
		if runID := runIDFromKey(key); runID != "" {
			runs[runID] = struct{}{}
		}
	}
	if err := iter.Err(); err != nil {
		return 0, fmt.Errorf("redis scan run:*: %w", err)
	}

	// in batches, so one DEL cannot block the server with an unbounded
	// argument list.
	for start := 0; start < len(keys); start += scanCount {
		end := min(start+scanCount, len(keys))
		if err := s.rdb.Del(ctx, keys[start:end]...).Err(); err != nil {
			return 0, fmt.Errorf("redis del: %w", err)
		}
	}
	return len(runs), nil
}

// runIDFromKey reads the run id out of any run:{id}:... key, where
// runIDFromTicketKey accepts only the ticket step's.
func runIDFromKey(key string) string {
	rest, ok := strings.CutPrefix(key, "run:")
	if !ok {
		return ""
	}
	runID, _, ok := strings.Cut(rest, ":")
	if !ok {
		return ""
	}
	return runID
}
