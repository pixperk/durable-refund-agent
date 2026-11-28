package justonce

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Inspector is what a user interface needs and the engine does not.
//
// Step is written against four methods, and that is the whole contract a store
// has to satisfy to make a run durable. Reading a run back out is a different
// job with different costs: Steps and Runs both scan, which is fine for a
// person looking at a page and wrong for anything on the hot path.
//
// Keeping it separate means a store can be a Store without being an Inspector,
// and the UI degrades rather than the engine growing.
type Inspector interface {
	// Steps returns every recorded step of a run, keyed by step name. A run
	// that does not exist is not an error: it is an empty map.
	Steps(ctx context.Context, runID string) (map[string]json.RawMessage, error)

	// Runs returns the id of every run that has a recorded ticket, which is
	// every run created through the ticket endpoint.
	Runs(ctx context.Context) ([]string, error)

	// Locked reports whether an invocation currently holds the run lock. It
	// says nothing about who holds it, because nothing should act on that.
	Locked(ctx context.Context, runID string) (bool, error)
}

// TicketStep is the step name the ticket is recorded under. Runs looks for it,
// so it is named here rather than being spelled out in two packages.
const TicketStep = "ticket"

var (
	_ Inspector = (*MemoryStore)(nil)
	_ Inspector = (*RedisStore)(nil)
)

func (m *MemoryStore) Steps(_ context.Context, runID string) (map[string]json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make(map[string]json.RawMessage)
	prefix := runID + ":"
	for k, v := range m.steps {
		name, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		// a copy: the caller gets to hold this after the lock is gone, and the
		// stored slice is shared with every other reader.
		out[name] = append(json.RawMessage(nil), v...)
	}
	return out, nil
}

func (m *MemoryStore) Runs(_ context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []string
	for k := range m.steps {
		if runID, ok := strings.CutSuffix(k, ":"+TicketStep); ok {
			out = append(out, runID)
		}
	}
	return out, nil
}

func (m *MemoryStore) Locked(_ context.Context, runID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, held := m.locks[runID]
	return held, nil
}

func (s *RedisStore) Steps(ctx context.Context, runID string) (map[string]json.RawMessage, error) {
	prefix := stepKey(runID, "")

	out := make(map[string]json.RawMessage)
	iter := s.rdb.Scan(ctx, 0, prefix+"*", scanCount).Iterator()
	for iter.Next(ctx) {
		key := iter.Val()
		name, ok := strings.CutPrefix(key, prefix)
		if !ok || name == "" {
			continue
		}

		// read per key rather than MGET on a collected slice: a run is eleven
		// keys, and this keeps the scan streaming instead of buffering.
		raw, err := s.rdb.Get(ctx, key).Bytes()
		if err != nil {
			// the ttl can expire between the scan and the read, and a step
			// that aged out mid-listing is not an error worth failing a page
			// for.
			continue
		}
		out[name] = raw
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("scanning steps of run %s: %w", runID, err)
	}
	return out, nil
}

func (s *RedisStore) Runs(ctx context.Context) ([]string, error) {
	// the ticket step is the one every run has, so it doubles as the index. no
	// second write to keep in sync, at the cost of a scan.
	pattern := stepKey("*", TicketStep)

	var out []string
	iter := s.rdb.Scan(ctx, 0, pattern, scanCount).Iterator()
	for iter.Next(ctx) {
		if runID := runIDFromTicketKey(iter.Val()); runID != "" {
			out = append(out, runID)
		}
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("scanning runs: %w", err)
	}
	return out, nil
}

func (s *RedisStore) Locked(ctx context.Context, runID string) (bool, error) {
	n, err := s.rdb.Exists(ctx, lockKey(runID)).Result()
	if err != nil {
		return false, fmt.Errorf("reading the lock of run %s: %w", runID, err)
	}
	return n == 1, nil
}

// scanCount is the hint Redis gets per SCAN call. The default of 10 turns a
// listing into a conversation; this is still small enough not to block the
// server on one cursor.
const scanCount = 200

// runIDFromTicketKey pulls the run id out of run:{id}:step:ticket. Written
// against the same two helpers that build the key, so a change to the key
// layout cannot leave this reading a shape nothing writes.
func runIDFromTicketKey(key string) string {
	rest, ok := strings.CutPrefix(key, "run:")
	if !ok {
		return ""
	}
	runID, ok := strings.CutSuffix(rest, ":step:"+TicketStep)
	if !ok {
		return ""
	}
	return runID
}
