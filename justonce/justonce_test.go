package justonce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// testKey marks a value put on the parent context, so a test can prove the
// save context still carries it rather than having been built from scratch.
type testKey struct{}

// storeCall is a snapshot of what spyStore saw. It is a separate type because
// copying spyStore itself would copy a mutex.
type storeCall struct {
	gets, sets           int
	getCtxErr, setCtxErr error
	setDeadline          time.Time
	setHasDeadline       bool
	setValue             any
}

// spyStore wraps MemoryStore and records the context each call arrived with.
// That is the only way to assert the asymmetry Step is built on: the read is
// the caller's to cancel and the write is not.
type spyStore struct {
	mu    sync.Mutex
	inner *MemoryStore

	getErr, setErr error

	gets, sets           int
	getCtxErr, setCtxErr error
	setDeadline          time.Time
	setHasDeadline       bool
	setValue             any
}

func newSpyStore() *spyStore { return &spyStore{inner: NewMemoryStore()} }

func (s *spyStore) Get(ctx context.Context, runID, step string) (json.RawMessage, bool, error) {
	s.mu.Lock()
	s.gets++
	s.getCtxErr = ctx.Err()
	err := s.getErr
	s.mu.Unlock()

	if err != nil {
		return nil, false, err
	}
	return s.inner.Get(ctx, runID, step)
}

func (s *spyStore) Set(ctx context.Context, runID, step string, result json.RawMessage) error {
	s.mu.Lock()
	s.sets++
	s.setCtxErr = ctx.Err()
	s.setDeadline, s.setHasDeadline = ctx.Deadline()
	s.setValue = ctx.Value(testKey{})
	err := s.setErr
	s.mu.Unlock()

	if err != nil {
		return err
	}
	return s.inner.Set(ctx, runID, step, result)
}

// the lock half of Store, delegated: these tests are about Step, and a spy that
// refused to lock would fail them for a reason unrelated to what they check.
func (s *spyStore) TryLock(ctx context.Context, runID, token string, ttl time.Duration) (bool, error) {
	return s.inner.TryLock(ctx, runID, token, ttl)
}

func (s *spyStore) Unlock(ctx context.Context, runID, token string) error {
	return s.inner.Unlock(ctx, runID, token)
}

func (s *spyStore) seen() storeCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return storeCall{
		gets: s.gets, sets: s.sets,
		getCtxErr: s.getCtxErr, setCtxErr: s.setCtxErr,
		setDeadline: s.setDeadline, setHasDeadline: s.setHasDeadline,
		setValue: s.setValue,
	}
}

// result stands in for a real step's return value: a struct with the field
// kinds the agent actually stores, so the JSON round trip is exercised rather
// than asserted about a bare string.
type result struct {
	ID     string          `json:"id"`
	Amount int64           `json:"amount_paise"`
	Raw    json.RawMessage `json:"raw"`
	Tags   []string        `json:"tags"`
}

// TestReplayReturnsTheSavedValueWithoutRunningFn is the engine's entire claim.
func TestReplayReturnsTheSavedValueWithoutRunningFn(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	ctx := context.Background()

	first := New("r1", store)
	ran := 0
	want, err := Step(ctx, first, "s", func() (string, error) {
		ran++
		return "done", nil
	})
	if err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if ran != 1 {
		t.Fatalf("fn ran %d times on a fresh run, want 1", ran)
	}

	// a second invocation of the same run: a new handle, the same store, which
	// is exactly what a retry is.
	second := New("r1", store)
	got, err := Step(ctx, second, "s", func() (string, error) {
		ran++
		return "ran again", nil
	})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if ran != 1 {
		t.Fatalf("fn ran %d times across both attempts, want 1: the step was not replayed", ran)
	}
	if got != want {
		t.Errorf("replayed %q, want the saved %q", got, want)
	}

	if replayed, ranCount := second.Stats(); replayed != 1 || ranCount != 0 {
		t.Errorf("Stats() = (%d replayed, %d ran), want (1, 0)", replayed, ranCount)
	}
}

// TestAFailedStepIsNotRecorded is the other half: a step that errored must be
// indistinguishable from one that never happened, or a transient provider
// failure would be memoized as a permanent one.
func TestAFailedStepIsNotRecorded(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	ctx := context.Background()
	boom := errors.New("provider said no")

	if _, err := Step(ctx, New("r1", store), "s", func() (string, error) {
		return "", boom
	}); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the error from fn unwrapped to", err)
	}

	if _, ok, err := store.Get(ctx, "r1", "s"); err != nil || ok {
		t.Fatalf("store has the step after a failure (ok=%v, err=%v): a retry would replay a failure", ok, err)
	}

	ran := false
	got, err := Step(ctx, New("r1", store), "s", func() (string, error) {
		ran = true
		return "worked this time", nil
	})
	if err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	if !ran {
		t.Error("fn did not run on the retry: the failure was recorded")
	}
	if got != "worked this time" {
		t.Errorf("got %q, want the value from the retry", got)
	}
}

// TestASavedStepIsNotRecordedTwice pins that a replay does not re-save, since
// a redundant write is a redundant round trip to Upstash on every attempt.
func TestASavedStepIsNotRecordedTwice(t *testing.T) {
	t.Parallel()

	store := newSpyStore()
	ctx := context.Background()

	if _, err := Step(ctx, New("r1", store), "s", func() (int, error) { return 1, nil }); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if _, err := Step(ctx, New("r1", store), "s", func() (int, error) { return 2, nil }); err != nil {
		t.Fatalf("replay: %v", err)
	}

	if got := store.seen().sets; got != 1 {
		t.Errorf("store.Set called %d times across two attempts, want 1", got)
	}
}

func TestADuplicateStepNameIsRefused(t *testing.T) {
	t.Parallel()

	c := New("r1", NewMemoryStore())
	ctx := context.Background()

	if _, err := Step(ctx, c, "s", func() (string, error) { return "a", nil }); err != nil {
		t.Fatalf("first use of the name: %v", err)
	}

	ran := false
	_, err := Step(ctx, c, "s", func() (string, error) {
		ran = true
		return "b", nil
	})
	if err == nil {
		t.Fatal("a second step claimed the same name and was allowed to")
	}
	if ran {
		t.Error("fn ran for the duplicate name: the refusal came too late to help")
	}
	if !strings.Contains(err.Error(), "already been claimed") {
		t.Errorf("error does not say what went wrong: %v", err)
	}
}

// TestADuplicateNameIsRefusedEvenWhenTheFirstAttemptFailed pins the ordering:
// claim happens before the store is touched, so a name is spent for the whole
// invocation whether or not its step succeeded. Reusing it after a failure
// would otherwise look like a legitimate retry inside one run.
func TestADuplicateNameIsRefusedEvenWhenTheFirstAttemptFailed(t *testing.T) {
	t.Parallel()

	c := New("r1", NewMemoryStore())
	ctx := context.Background()

	if _, err := Step(ctx, c, "s", func() (string, error) {
		return "", errors.New("boom")
	}); err == nil {
		t.Fatal("the failing step reported success")
	}

	if _, err := Step(ctx, c, "s", func() (string, error) { return "a", nil }); err == nil {
		t.Error("the name was reusable after its step failed, inside the same invocation")
	}
}

func TestAnEmptyStepNameIsRefused(t *testing.T) {
	t.Parallel()

	ran := false
	_, err := Step(context.Background(), New("r1", NewMemoryStore()), "", func() (string, error) {
		ran = true
		return "x", nil
	})
	if err == nil {
		t.Fatal("an unnamed step was allowed")
	}
	if ran {
		t.Error("fn ran for an unnamed step")
	}
	if !strings.Contains(err.Error(), "r1") {
		t.Errorf("error does not name the run: %v", err)
	}
}

// TestACancelledContextStillSaves is the whole reason WithoutCancel is there.
// The side effect has happened by the time fn returns, so the client going
// away must not stop the write that records it.
func TestACancelledContextStillSaves(t *testing.T) {
	t.Parallel()

	store := newSpyStore()
	ctx, cancel := context.WithCancel(context.Background())

	got, err := Step(ctx, New("r1", store), "s", func() (string, error) {
		// the side effect: irreversible, and the client gives up the instant
		// after it lands.
		cancel()
		return "rf_1", nil
	})
	if err != nil {
		t.Fatalf("Step reported failure after the work succeeded: %v", err)
	}
	if got != "rf_1" {
		t.Errorf("got %q, want rf_1", got)
	}

	seen := store.seen()
	if seen.setCtxErr != nil {
		t.Errorf("the save context was already cancelled (%v): a disconnect can lose the record", seen.setCtxErr)
	}
	if seen.sets != 1 {
		t.Fatalf("store.Set called %d times, want 1", seen.sets)
	}

	// and the value is really there, so the retry has something to replay.
	raw, ok, err := store.inner.Get(context.Background(), "r1", "s")
	if err != nil || !ok {
		t.Fatalf("nothing stored after a cancelled run (ok=%v, err=%v)", ok, err)
	}
	if string(raw) != `"rf_1"` {
		t.Errorf("stored %s, want \"rf_1\"", raw)
	}
}

// TestTheReadIsStillTheCallersToCancel is the other side of that asymmetry.
// Nothing has happened yet at Get, so abandoning it is free and correct.
func TestTheReadIsStillTheCallersToCancel(t *testing.T) {
	t.Parallel()

	store := newSpyStore()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := Step(ctx, New("r1", store), "s", func() (string, error) { return "x", nil }); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := store.seen().getCtxErr; !errors.Is(got, context.Canceled) {
		t.Errorf("Get saw ctx.Err() = %v, want context.Canceled: the read should not be privileged", got)
	}
}

// TestTheSaveGetsItsOwnDeadline guards the half of the fix that is easy to
// forget: WithoutCancel drops the parent's deadline along with its
// cancellation, so without WithTimeout the write could wait forever.
func TestTheSaveGetsItsOwnDeadline(t *testing.T) {
	t.Parallel()

	store := newSpyStore()
	// deliberately a parent with no deadline at all.
	before := time.Now()

	if _, err := Step(context.Background(), New("r1", store), "s",
		func() (string, error) { return "x", nil }); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	seen := store.seen()
	if !seen.setHasDeadline {
		t.Fatal("the save context has no deadline: an unreachable store hangs the engine")
	}
	if max := before.Add(saveTimeout); seen.setDeadline.After(max.Add(time.Second)) {
		t.Errorf("save deadline is %v, further out than saveTimeout (%v) allows", seen.setDeadline, saveTimeout)
	}
	if seen.setDeadline.Before(before) {
		t.Errorf("save deadline %v is already past", seen.setDeadline)
	}
}

// TestTheSaveKeepsTheParentsValues proves WithoutCancel was used rather than a
// fresh Background context. Request ids and loggers ride on ctx, and a save
// that loses them is a save nobody can trace.
func TestTheSaveKeepsTheParentsValues(t *testing.T) {
	t.Parallel()

	store := newSpyStore()
	ctx := context.WithValue(context.Background(), testKey{}, "req-64BH5APA")

	if _, err := Step(ctx, New("r1", store), "s",
		func() (string, error) { return "x", nil }); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := store.seen().setValue; got != "req-64BH5APA" {
		t.Errorf("save context carries %v, want the parent's value", got)
	}
}

func TestStoreFailuresAreReported(t *testing.T) {
	t.Parallel()

	boom := errors.New("upstash is having a day")

	t.Run("a failing read stops the step before the work happens", func(t *testing.T) {
		t.Parallel()

		store := newSpyStore()
		store.getErr = boom

		ran := false
		_, err := Step(context.Background(), New("r1", store), "s", func() (string, error) {
			ran = true
			return "x", nil
		})
		if !errors.Is(err, boom) {
			t.Fatalf("got %v, want the store error wrapped", err)
		}
		if ran {
			t.Error("fn ran after the store read failed: the step may already be done")
		}
	})

	t.Run("a failing write is reported after the work happened", func(t *testing.T) {
		t.Parallel()

		store := newSpyStore()
		store.setErr = boom

		ran := false
		got, err := Step(context.Background(), New("r1", store), "s", func() (string, error) {
			ran = true
			return "rf_1", nil
		})
		if !errors.Is(err, boom) {
			t.Fatalf("got %v, want the store error wrapped", err)
		}
		if !ran {
			t.Fatal("fn did not run")
		}
		// this is the gap the engine cannot close: the work happened, nothing
		// recorded it, and Step has no way to report the value it is dropping.
		if got != "" {
			t.Errorf("got %q, want the zero value on the error path", got)
		}
	})
}

func TestACorruptStoredValueIsReported(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	ctx := context.Background()
	if err := store.Set(ctx, "r1", "s", json.RawMessage(`{"not":"a string"}`)); err != nil {
		t.Fatalf("seeding the store: %v", err)
	}

	ran := false
	_, err := Step(ctx, New("r1", store), "s", func() (string, error) {
		ran = true
		return "x", nil
	})
	if err == nil {
		t.Fatal("a stored value of the wrong shape was accepted")
	}
	if !strings.Contains(err.Error(), "corrupt") {
		t.Errorf("error does not say the stored value is the problem: %v", err)
	}
	if ran {
		t.Error("fn ran after a corrupt read: the step may have already happened once")
	}
}

// TestAStepSurvivesTheJSONRoundTrip is the quiet failure mode of this design.
// Every replayed value has been through Marshal and Unmarshal, so a type that
// does not survive that comes back zeroed with no error anywhere.
func TestAStepSurvivesTheJSONRoundTrip(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	ctx := context.Background()
	want := result{
		ID:     "rf_1",
		Amount: 150000,
		Raw:    json.RawMessage(`{"status":"succeeded"}`),
		Tags:   []string{"duplicate", "auto"},
	}

	if _, err := Step(ctx, New("r1", store), "s", func() (result, error) { return want, nil }); err != nil {
		t.Fatalf("first attempt: %v", err)
	}

	got, err := Step(ctx, New("r1", store), "s", func() (result, error) {
		t.Error("fn ran on the replay")
		return result{}, nil
	})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("replayed %+v, want %+v", got, want)
	}
}

func TestStatsCountEachStepOnce(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	ctx := context.Background()

	first := New("r1", store)
	for i := range 3 {
		if _, err := Step(ctx, first, fmt.Sprintf("s-%d", i),
			func() (int, error) { return i, nil }); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	if replayed, ran := first.Stats(); replayed != 0 || ran != 3 {
		t.Errorf("fresh run Stats() = (%d, %d), want (0 replayed, 3 ran)", replayed, ran)
	}

	// the retry: the first two replay, the third is new work.
	second := New("r1", store)
	for i := range 2 {
		if _, err := Step(ctx, second, fmt.Sprintf("s-%d", i),
			func() (int, error) { return -1, nil }); err != nil {
			t.Fatalf("replaying step %d: %v", i, err)
		}
	}
	if _, err := Step(ctx, second, "s-3", func() (int, error) { return 3, nil }); err != nil {
		t.Fatalf("new step: %v", err)
	}
	if replayed, ran := second.Stats(); replayed != 2 || ran != 1 {
		t.Errorf("retry Stats() = (%d, %d), want (2 replayed, 1 ran)", replayed, ran)
	}
}

// TestConcurrentStepsOnDistinctNames exists for -race. Ctx holds a map and two
// counters, and the agent will eventually run tool calls in parallel.
func TestConcurrentStepsOnDistinctNames(t *testing.T) {
	t.Parallel()

	const n = 50
	c := New("r1", NewMemoryStore())
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = Step(ctx, c, fmt.Sprintf("s-%d", i),
				func() (int, error) { return i, nil })
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("step %d: %v", i, err)
		}
	}
	if replayed, ran := c.Stats(); replayed != 0 || ran != n {
		t.Errorf("Stats() = (%d, %d), want (0, %d)", replayed, ran, n)
	}
}

// TestOnlyOneOfTwoRacingClaimsWins is the invariant the mutex is for: a name
// cannot be claimed twice however the goroutines interleave.
func TestOnlyOneOfTwoRacingClaimsWins(t *testing.T) {
	t.Parallel()

	const n = 20
	c := New("r1", NewMemoryStore())
	ctx := context.Background()

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		wins  int
		calls int
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := Step(ctx, c, "contested", func() (int, error) {
				mu.Lock()
				calls++
				mu.Unlock()
				return 1, nil
			})
			if err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if wins != 1 {
		t.Errorf("%d of %d claims on one name succeeded, want exactly 1", wins, n)
	}
	if calls != 1 {
		t.Errorf("fn ran %d times for one contested name, want 1", calls)
	}
}
