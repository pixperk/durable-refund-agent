package justonce

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

// TestWaitingOnAnEventThatHasNotHappenedSuspends is the whole mechanism: a
// round that reaches a pause ends without finishing and without failing.
func TestWaitingOnAnEventThatHasNotHappenedSuspends(t *testing.T) {
	t.Parallel()

	c := New("run_1", NewMemoryStore())

	_, err := WaitForEvent(context.Background(), c, "approval", "a refund over the limit")
	if !errors.Is(err, ErrSuspended) {
		t.Fatalf("err = %v, want ErrSuspended", err)
	}
}

func TestWaitingOnAnEventThatHappenedReturnsIt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()

	created, err := RecordEvent(ctx, store, "run_1", "approval", json.RawMessage(`{"by":"yash"}`))
	if err != nil || !created {
		t.Fatalf("RecordEvent: created=%v err=%v", created, err)
	}

	got, err := WaitForEvent(ctx, New("run_1", store), "approval", "")
	if err != nil {
		t.Fatalf("WaitForEvent: %v", err)
	}
	if string(got) != `{"by":"yash"}` {
		t.Errorf("payload = %s, want the one that was recorded", got)
	}
}

// TestOnlyOneWriterWinsAnEvent is why this is SetOnce and not Set.
//
// An approval arriving from a person and a rejection arriving from a timer are
// racing on purpose, and last write wins is the one outcome that cannot be
// allowed: it decides whether money moves.
func TestOnlyOneWriterWinsAnEvent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()

	const writers = 20
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
	)

	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()

			payload := json.RawMessage(`{"writer":` + string(rune('0'+i%10)) + `}`)
			created, err := RecordEvent(ctx, store, "run_race", "approval", payload)
			if err != nil {
				t.Errorf("RecordEvent: %v", err)
				return
			}
			if created {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if wins != 1 {
		t.Errorf("%d writers were told they won, want exactly 1", wins)
	}
}

// TestTheLoserSeesTheWinnersValue is what lets a timeout stand down. It has to
// be able to tell that an approval beat it, not merely that its own write
// failed.
func TestTheLoserSeesTheWinnersValue(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()

	if created, err := RecordEvent(ctx, store, "run_1", "approval",
		json.RawMessage(`{"decision":"approved"}`)); err != nil || !created {
		t.Fatalf("first write: created=%v err=%v", created, err)
	}

	created, err := RecordEvent(ctx, store, "run_1", "approval",
		json.RawMessage(`{"decision":"rejected"}`))
	if err != nil {
		t.Fatalf("second write: %v", err)
	}
	if created {
		t.Fatal("the second writer was told it won")
	}

	got, err := WaitForEvent(ctx, New("run_1", store), "approval", "")
	if err != nil {
		t.Fatalf("WaitForEvent: %v", err)
	}
	if string(got) != `{"decision":"approved"}` {
		t.Errorf("payload = %s, want the first decision to stand", got)
	}
}

// TestEventsDoNotCollideWithSteps guards the choice to keep both in one
// namespace. A step called approval and an event called approval must be two
// different things, or a run could replay a decision it never made.
func TestEventsDoNotCollideWithSteps(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()

	if err := store.Set(ctx, "run_1", "approval", json.RawMessage(`"a step"`)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if created, err := RecordEvent(ctx, store, "run_1", "approval",
		json.RawMessage(`"an event"`)); err != nil || !created {
		t.Fatalf("RecordEvent: created=%v err=%v", created, err)
	}

	got, err := WaitForEvent(ctx, New("run_1", store), "approval", "")
	if err != nil {
		t.Fatalf("WaitForEvent: %v", err)
	}
	if string(got) != `"an event"` {
		t.Errorf("the event read back as %s: it collided with the step of the same name", got)
	}
}

// TestWaitingCountsAsAReplay keeps the numbers honest. The round did no work
// to learn the decision, and the counter a person reads should say so.
func TestWaitingCountsAsAReplay(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()

	if _, err := RecordEvent(ctx, store, "run_1", "approval", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	c := New("run_1", store)
	if _, err := WaitForEvent(ctx, c, "approval", ""); err != nil {
		t.Fatalf("WaitForEvent: %v", err)
	}

	replayed, ran := c.Stats()
	if replayed != 1 || ran != 0 {
		t.Errorf("replayed=%d ran=%d, want 1 and 0", replayed, ran)
	}
}

func TestAnEventNeedsAName(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()

	if _, err := WaitForEvent(ctx, New("run_1", store), "", ""); err == nil {
		t.Error("WaitForEvent accepted an empty name")
	}
	if _, err := RecordEvent(ctx, store, "run_1", "", json.RawMessage(`{}`)); err == nil {
		t.Error("RecordEvent accepted an empty name")
	}
}

// TestAStoreThatCannotRecordEventsSaysSo pins the degradation. A store can be
// enough for Step without being enough to pause a run, and that has to surface
// as a clear error rather than a run that silently never resumes.
func TestAStoreThatCannotRecordEventsSaysSo(t *testing.T) {
	t.Parallel()

	_, err := RecordEvent(context.Background(), stepsOnlyStore{NewMemoryStore()}, "run_1", "approval", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("RecordEvent accepted a store that cannot record events")
	}
	if !strings.Contains(err.Error(), "run_1") {
		t.Errorf("the error %q does not name the run that cannot be resumed", err)
	}
}

// stepsOnlyStore is a Store that is not an EventStore.
type stepsOnlyStore struct{ Store }

// TestARefusalBindsTheScopeNotTheRequest is the bug a live run found.
//
// A person rejected a 10000000 paise refund on order 9103. Four seconds later
// the model asked for 200000 paise of the same order as a different step,
// which needed no approval of its own, and it went through. Every rule was
// satisfied: the decision was recorded against the request that was refused,
// and nothing was recorded against the order.
func TestARefusalBindsTheScopeNotTheRequest(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c := New("run_1", NewMemoryStore())

	if refused, err := Refused(ctx, c, "order:9103"); err != nil || refused {
		t.Fatalf("a fresh run reports refused=%v err=%v", refused, err)
	}

	if err := Refuse(ctx, c, "order:9103"); err != nil {
		t.Fatalf("Refuse: %v", err)
	}

	refused, err := Refused(ctx, c, "order:9103")
	if err != nil {
		t.Fatalf("Refused: %v", err)
	}
	if !refused {
		t.Error("a refusal was not remembered: the next request would see an order nobody had objected to")
	}
}

// TestARefusalIsScopedToItsOwnOrder keeps the no from spreading. Refusing one
// order must not quietly block every other order in the same ticket.
func TestARefusalIsScopedToItsOwnOrder(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c := New("run_1", NewMemoryStore())

	if err := Refuse(ctx, c, "order:9103"); err != nil {
		t.Fatalf("Refuse: %v", err)
	}

	refused, err := Refused(ctx, c, "order:9102")
	if err != nil {
		t.Fatalf("Refused: %v", err)
	}
	if refused {
		t.Error("refusing one order refused another")
	}
}

// TestARefusalIsScopedToItsOwnRun guards the other axis. Two tickets about the
// same order are two runs, and a decision in one is not a decision in the next.
func TestARefusalIsScopedToItsOwnRun(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := NewMemoryStore()

	if err := Refuse(ctx, New("run_1", store), "order:9103"); err != nil {
		t.Fatalf("Refuse: %v", err)
	}

	refused, err := Refused(ctx, New("run_2", store), "order:9103")
	if err != nil {
		t.Fatalf("Refused: %v", err)
	}
	if refused {
		t.Error("a refusal in one run blocked another run")
	}
}

// TestRefusingTwiceIsNotAnError matters because a rejection can be seen more
// than once: the step is not recorded when a run suspends, so a replayed round
// reaches the same rejection again. Refusing twice is the same state as
// refusing once.
func TestRefusingTwiceIsNotAnError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	c := New("run_1", NewMemoryStore())

	for range 3 {
		if err := Refuse(ctx, c, "order:9103"); err != nil {
			t.Fatalf("Refuse: %v", err)
		}
	}
}
