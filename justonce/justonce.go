package justonce

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// saveTimeout bounds the one write that must not be skipped. Short on purpose:
// a store this slow is a failure, not a delay worth waiting out.
const saveTimeout = 5 * time.Second

type Store interface {
	Get(ctx context.Context, runID, step string) (json.RawMessage, bool, error)
	Set(ctx context.Context, runID, step string, result json.RawMessage) error

	// TryLock reports whether this invocation may run. It is false, with no
	// error, when someone else holds the run: that is an answer, not a failure.
	//
	// token identifies the holder and must be different for every invocation,
	// which is the one place in this engine where a random value is the correct
	// choice. The ttl bounds how long a holder that never returns can block the
	// run, so it covers one invocation rather than the whole run.
	TryLock(ctx context.Context, runID, token string, ttl time.Duration) (bool, error)

	// Unlock releases the run only if token still holds it. A plain delete
	// would let a holder whose ttl expired remove the lock of whoever took it
	// next, which is worse than never having locked at all.
	Unlock(ctx context.Context, runID, token string) error
}

type Ctx struct {
	RunID string
	store Store

	mu   sync.Mutex
	seen map[string]bool

	// what this invocation did, for the caller to log. the engine's whole
	// claim is that replayed is large on a retry, so it is worth counting.
	replayed int
	ran      int
}

// Stats reports what this invocation did rather than what the run did: a
// replayed step is one this attempt did not have to repeat.
func (c *Ctx) Stats() (replayed, ran int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.replayed, c.ran
}

func (c *Ctx) count(replayed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if replayed {
		c.replayed++
		return
	}
	c.ran++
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
		c.count(true)
		return result, nil
	}

	out, err := fn()
	if err != nil {
		return zero, err
	}
	// counted here, not after the save: the work has happened by now, and
	// whether it got written down is a different question.
	c.count(false)

	saved, err := json.Marshal(out)
	if err != nil {
		return zero, fmt.Errorf("justonce: encoding step %s of run %s: %w", name, c.RunID, err)
	}

	// The side effect already happened. Writing it down is no longer the
	// caller's business, so a client hanging up must not cancel this: that is
	// the window where a refund exists and nothing knows about it.
	// WithoutCancel keeps the values on ctx and drops the cancellation, which
	// also drops any deadline, so the deadline has to be ours.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()

	if err := c.store.Set(saveCtx, c.RunID, name, saved); err != nil {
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
