package justonce

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
)

type Store interface {
	Get(ctx context.Context, runID, step string) (json.RawMessage, bool, error)
	Set(ctx context.Context, runID, step string, result json.RawMessage) error
}

type Ctx struct {
	RunID string
	store Store

	mu   sync.Mutex
	seen map[string]bool
}

func New(runID string, s Store) *Ctx {
	return &Ctx{RunID: runID, store: s, seen: make(map[string]bool)}
}

func Step[T any](ctx context.Context, c *Ctx, name string, fn func() (T, error)) (T, error) {
	var zero T
	if name == "" {
		return zero, fmt.Errorf("justonce: a step in run %s has no name", c.RunID)
	}

	if err := c.claim(name); err != nil {
		return zero, err
	}

	raw, ok, err := c.store.Get(ctx, c.RunID, name)
	if err != nil {
		return zero, fmt.Errorf("justonce: run %s step %s: %w", c.RunID, name, err)
	}
	if ok {
		var result T
		if err := json.Unmarshal(raw, &result); err != nil {
			return zero, fmt.Errorf("justonce: run %s step %s: stored result is corrupt: %w", c.RunID, name, err)
		}
		return result, nil
	}

	out, err := fn()
	if err != nil {
		return zero, err
	}

	saved, err := json.Marshal(out)
	if err != nil {
		return zero, fmt.Errorf("justonce: encoding step %s of run %s: %w", name, c.RunID, err)
	}
	if err := c.store.Set(ctx, c.RunID, name, saved); err != nil {
		return zero, fmt.Errorf("justonce: saving step %s of run %s: %w", name, c.RunID, err)
	}
	return out, nil
}

func (c *Ctx) claim(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.seen[name] {
		return fmt.Errorf("justonce: run %s step %s has already been claimed", c.RunID, name)
	}
	c.seen[name] = true
	return nil
}
