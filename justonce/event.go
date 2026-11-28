package justonce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/redis/go-redis/v9"
)

// ErrSuspended says a run stopped without finishing and without failing.
//
// It is the fifth thing a round can end in, and the only one that owes nobody
// anything: no retry, no next message, no error for a person to read. The run
// is sitting in the store waiting for something outside it to happen, and the
// caller's whole job is to stop and publish nothing.
var ErrSuspended = errors.New("justonce: run suspended")

// SuspendedError names the event a run stopped for.
//
// The sentinel alone would be enough to stop the round, and not enough to do
// anything about it: the handler has to publish a timeout for this event, and
// a person has to be shown which decision is theirs to make. A suspension that
// cannot say what it is waiting for is a run nobody can resume.
type SuspendedError struct {
	Event string
	Why   string
}

func (e *SuspendedError) Error() string {
	if e.Why != "" {
		return fmt.Sprintf("justonce: run suspended waiting for %s: %s", e.Event, e.Why)
	}
	return "justonce: run suspended waiting for " + e.Event
}

func (e *SuspendedError) Is(target error) bool { return target == ErrSuspended }

// pendingPrefix marks what a run is waiting for. It is a separate prefix from
// events because the two mean opposite things: an event is a decision that has
// been made, and a pending marker is one that has not.
const pendingPrefix = "pending:"

// PendingName is the step name a pending marker is stored under.
func PendingName(event string) string { return pendingPrefix + event }

// markPending records what a run is waiting for, so a person can find it.
//
// Without it a suspended run is invisible: the event it waits on does not
// exist yet, which is the whole reason it is waiting, so nothing in the store
// says the run is stuck or what would unstick it.
func markPending(ctx context.Context, c *Ctx, event, why string) (bool, error) {
	events, ok := c.store.(EventStore)
	if !ok {
		// the run still suspends. it just cannot be found by anyone, which is
		// a worse thing to be silent about than it is to fail.
		return false, fmt.Errorf("justonce: this store cannot mark run %s as waiting for %s", c.RunID, event)
	}

	marker, err := json.Marshal(struct {
		Event string `json:"event"`
		Why   string `json:"why,omitempty"`
	}{event, why})
	if err != nil {
		return false, fmt.Errorf("justonce: encoding the pending marker for run %s: %w", c.RunID, err)
	}

	created, err := events.SetOnce(ctx, c.RunID, PendingName(event), marker)
	if err != nil {
		return false, fmt.Errorf("justonce: marking run %s as waiting for %s: %w", c.RunID, event, err)
	}
	return created, nil
}

// Pending returns what a run is waiting on, keyed by event name. An entry here
// with a matching entry in Events means the decision has been made and the run
// has not been driven since.
func Pending(ctx context.Context, s Store, runID string) (map[string]json.RawMessage, error) {
	return byPrefix(ctx, s, runID, pendingPrefix)
}

// refusedPrefix marks something a person has said no to.
//
// Separate from the decision itself, and that is the point. A decision is
// recorded against the step that asked — approval-tool-10-0 — so it binds one
// request and nothing else. Ask again as a different step and no decision
// applies, which is how a run came back four seconds after a rejection and
// refunded a smaller amount of the same order.
//
// This binds the thing the decision was about instead, so no means no to the
// order rather than no to that one sentence.
const refusedPrefix = "refused:"

// Refuse records that a person said no to something, for as long as this run
// lasts. Written with SetOnce so the first no stands and a later one is not an
// error: refusing twice is the same state as refusing once.
func Refuse(ctx context.Context, c *Ctx, scope string) error {
	events, ok := c.store.(EventStore)
	if !ok {
		return fmt.Errorf("justonce: this store cannot record a refusal for run %s", c.RunID)
	}
	if scope == "" {
		return fmt.Errorf("justonce: run %s refused something with no name", c.RunID)
	}

	if _, err := events.SetOnce(ctx, c.RunID, refusedPrefix+scope, json.RawMessage(`{"refused":true}`)); err != nil {
		return fmt.Errorf("justonce: refusing %s in run %s: %w", scope, c.RunID, err)
	}
	return nil
}

// Refused reports whether a person has already said no to this scope in this
// run. It is the question a later request has to ask before assuming a limit
// is the only thing standing in its way.
func Refused(ctx context.Context, c *Ctx, scope string) (bool, error) {
	if scope == "" {
		return false, nil
	}

	_, found, err := c.store.Get(ctx, c.RunID, refusedPrefix+scope)
	if err != nil {
		return false, fmt.Errorf("justonce: reading the refusals of run %s: %w", c.RunID, err)
	}
	return found, nil
}

// timeoutPrefix marks that a timer has been scheduled for an event.
const timeoutPrefix = "timeout:"

// ClaimTimeout reserves the right to schedule exactly one timer for an event,
// and reports whether this caller got it.
//
// A suspension can be arrived at more than once: anything that publishes a
// continue for a waiting run reaches the same pause again. Scheduling a timer
// each time would queue a pile of rejections for one decision. They would all
// lose to the first, so nothing breaks, but the dead letter queue fills with
// messages nobody will ever read and the Events tab stops being legible.
func ClaimTimeout(ctx context.Context, s Store, runID, event string) (bool, error) {
	events, ok := s.(EventStore)
	if !ok {
		return false, fmt.Errorf("justonce: this store cannot schedule a timeout for run %s", runID)
	}
	if event == "" {
		return false, fmt.Errorf("justonce: run %s claimed a timeout with no event", runID)
	}

	created, err := events.SetOnce(ctx, runID, timeoutPrefix+event, json.RawMessage(`{"scheduled":true}`))
	if err != nil {
		return false, fmt.Errorf("justonce: claiming the timeout for %s of run %s: %w", event, runID, err)
	}
	return created, nil
}

// EventStore is a store that can record something exactly once.
//
// Separate from Store for the same reason Inspector is: Step needs four
// methods and nothing more, and a store that cannot pause a run is still a
// store that can make one durable. Both of the stores here implement it.
type EventStore interface {
	// SetOnce writes a value only if the name is still free, and reports
	// whether this call was the one that wrote it.
	//
	// Set would do for a step, because a step's result is written by whoever
	// computed it and nobody is competing. An event has two writers racing on
	// purpose: an approval arriving from a person and a rejection arriving
	// from a timer, each of which has to lose cleanly if the other got there
	// first. Last write wins is the one outcome that cannot be allowed here,
	// because it decides whether money moves.
	SetOnce(ctx context.Context, runID, step string, value json.RawMessage) (bool, error)
}

var (
	_ EventStore = (*MemoryStore)(nil)
	_ EventStore = (*RedisStore)(nil)
)

// eventPrefix keeps events out of the step namespace without needing a second
// one. The agent only ever names steps ticket, llm-N and tool-N-M, so nothing
// it generates can collide, and events get the store's ttl and its replay for
// free.
const eventPrefix = "event:"

// EventName is the step name an event is stored under.
func EventName(name string) string { return eventPrefix + name }

// WaitForEvent returns the decision recorded for an event, or suspends the
// run until somebody makes one.
//
// It is deliberately not a Step. A step runs work and records what came back;
// this runs nothing and records only that it is waiting. It is a read that can
// end the round, which is why suspension comes back as an error rather than a
// bool: every caller has to stop, and an ignored bool is a run that carries on
// spending money.
//
// why is for the person who will have to decide. It is written next to the
// marker, because "run_42 is waiting" is not something anyone can act on.
func WaitForEvent(ctx context.Context, c *Ctx, event, why string) (json.RawMessage, error) {
	if event == "" {
		return nil, fmt.Errorf("justonce: run %s waited on an event with no name", c.RunID)
	}

	raw, ok, err := c.store.Get(ctx, c.RunID, EventName(event))
	if err != nil {
		return nil, fmt.Errorf("justonce: run %s event %s: %w", c.RunID, event, err)
	}
	if ok {
		// counted as a replay: the round did no work to get this, and the
		// number a person reads should say so.
		c.count(true)
		return raw, nil
	}

	if _, err := markPending(ctx, c, event, why); err != nil {
		// a run that suspends without saying so is one nobody can find, so
		// this fails rather than quietly stopping.
		return nil, err
	}
	return nil, &SuspendedError{Event: event, Why: why}
}

// RecordEvent stores an event if it has not happened already, and reports
// whether this caller was the one that stored it.
//
// It takes a Store rather than a Ctx because the callers are endpoints, not
// runs: a person approving a refund and a timer rejecting it both arrive from
// outside any invocation. The bool is the whole point. Two of them are racing,
// and the loser has to be able to tell that it lost.
func RecordEvent(ctx context.Context, s Store, runID, name string, payload json.RawMessage) (bool, error) {
	events, ok := s.(EventStore)
	if !ok {
		return false, fmt.Errorf("justonce: this store cannot record events, so run %s cannot be resumed by one", runID)
	}
	if name == "" {
		return false, fmt.Errorf("justonce: run %s recorded an event with no name", runID)
	}

	created, err := events.SetOnce(ctx, runID, EventName(name), payload)
	if err != nil {
		return false, fmt.Errorf("justonce: recording event %s of run %s: %w", name, runID, err)
	}
	return created, nil
}

func (m *MemoryStore) SetOnce(_ context.Context, runID, step string, value json.RawMessage) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	k := key(runID, step)
	if _, taken := m.steps[k]; taken {
		return false, nil
	}

	// copied for the same reason Set copies: a RawMessage is a slice and the
	// caller still holds the original.
	m.steps[k] = append(json.RawMessage(nil), value...)
	return true, nil
}

// setOnce is SET NX PX read back as a yes or no. One command would do, but the
// script keeps the shape identical to releaseLock: anything deciding whether
// money moves runs as one statement at the server.
var setOnce = redis.NewScript(`
	if redis.call("set", KEYS[1], ARGV[1], "NX", "PX", ARGV[2]) then
		return 1
	end
	return 0
`)

func (s *RedisStore) SetOnce(ctx context.Context, runID, step string, value json.RawMessage) (bool, error) {
	created, err := setOnce.Run(ctx, s.rdb,
		[]string{stepKey(runID, step)},
		[]byte(value), s.ttl.Milliseconds(),
	).Int()
	if err != nil {
		return false, fmt.Errorf("redis setonce %s: %w", stepKey(runID, step), err)
	}
	return created == 1, nil
}

// Events returns a run's recorded events, keyed by name without the prefix.
// The inspector uses it to show why a run is waiting and what woke it.
func Events(ctx context.Context, s Store, runID string) (map[string]json.RawMessage, error) {
	return byPrefix(ctx, s, runID, eventPrefix)
}

// byPrefix pulls one namespace out of a run's steps. Events and pending
// markers share the step keyspace, so reading either is a filter rather than
// another scan.
func byPrefix(ctx context.Context, s Store, runID, prefix string) (map[string]json.RawMessage, error) {
	in, ok := s.(Inspector)
	if !ok {
		return nil, fmt.Errorf("justonce: this store cannot list the steps of run %s", runID)
	}

	steps, err := in.Steps(ctx, runID)
	if err != nil {
		return nil, err
	}

	out := make(map[string]json.RawMessage)
	for name, raw := range steps {
		if short, found := strings.CutPrefix(name, prefix); found {
			out[short] = raw
		}
	}
	return out, nil
}
