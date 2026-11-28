package justonce

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func TestMemoryStoreListsOnlyOneRunsSteps(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	m := NewMemoryStore()

	if err := m.Set(ctx, "run_a", TicketStep, json.RawMessage(`"charged twice"`)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := m.Set(ctx, "run_a", "llm-1", json.RawMessage(`{"choices":[]}`)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	// a second run whose steps must not leak into the first.
	if err := m.Set(ctx, "run_b", "llm-1", json.RawMessage(`{"choices":[]}`)); err != nil {
		t.Fatalf("Set: %v", err)
	}

	steps, err := m.Steps(ctx, "run_a")
	if err != nil {
		t.Fatalf("Steps: %v", err)
	}
	if len(steps) != 2 {
		t.Errorf("run_a has %d steps, want 2: %v", len(steps), steps)
	}
	if _, ok := steps[TicketStep]; !ok {
		t.Error("the ticket step is missing")
	}
}

func TestMemoryStoreStepsOfAnUnknownRunIsEmptyNotAnError(t *testing.T) {
	t.Parallel()

	steps, err := NewMemoryStore().Steps(context.Background(), "run_nope")
	if err != nil {
		t.Fatalf("Steps of a run that does not exist returned an error: %v", err)
	}
	if len(steps) != 0 {
		t.Errorf("got %v, want nothing", steps)
	}
}

// TestMemoryStoreStepsHandsBackACopy is the bug a shared slice would cause: a
// page handler holding the store's own bytes while another round writes.
func TestMemoryStoreStepsHandsBackACopy(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	m := NewMemoryStore()
	if err := m.Set(ctx, "run_a", TicketStep, json.RawMessage(`"first"`)); err != nil {
		t.Fatalf("Set: %v", err)
	}

	steps, err := m.Steps(ctx, "run_a")
	if err != nil {
		t.Fatalf("Steps: %v", err)
	}

	steps[TicketStep][1] = 'X'

	again, err := m.Steps(ctx, "run_a")
	if err != nil {
		t.Fatalf("Steps: %v", err)
	}
	if string(again[TicketStep]) != `"first"` {
		t.Errorf("the stored step became %s: the caller was handed the store's own bytes", again[TicketStep])
	}
}

// TestMemoryStoreRunsFindsRunsByTheirTicket pins the index. The ticket step is
// the one every run has, so it doubles as the list of runs and there is no
// second write to keep in sync.
func TestMemoryStoreRunsFindsRunsByTheirTicket(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	m := NewMemoryStore()

	for _, runID := range []string{"run_a", "run_b"} {
		if err := m.Set(ctx, runID, TicketStep, json.RawMessage(`"charged twice"`)); err != nil {
			t.Fatalf("Set: %v", err)
		}
	}
	// steps but no ticket: not a run anyone created through the endpoint, so
	// it is not listed.
	if err := m.Set(ctx, "run_orphan", "llm-1", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("Set: %v", err)
	}

	runs, err := m.Runs(ctx)
	if err != nil {
		t.Fatalf("Runs: %v", err)
	}
	slices.Sort(runs)

	if !slices.Equal(runs, []string{"run_a", "run_b"}) {
		t.Errorf("Runs = %v, want the two runs with tickets", runs)
	}
}

func TestMemoryStoreLockedFollowsTheLock(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	m := NewMemoryStore()

	if locked, err := m.Locked(ctx, "run_a"); err != nil || locked {
		t.Fatalf("a fresh run reports locked=%v err=%v", locked, err)
	}

	ok, err := m.TryLock(ctx, "run_a", "token", time.Minute)
	if err != nil || !ok {
		t.Fatalf("TryLock: ok=%v err=%v", ok, err)
	}
	if locked, err := m.Locked(ctx, "run_a"); err != nil || !locked {
		t.Fatalf("a held run reports locked=%v err=%v", locked, err)
	}

	if err := m.Unlock(ctx, "run_a", "token"); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if locked, err := m.Locked(ctx, "run_a"); err != nil || locked {
		t.Errorf("a released run still reports locked=%v err=%v", locked, err)
	}
}

func TestRunIDFromTicketKey(t *testing.T) {
	t.Parallel()

	tests := []struct{ key, want string }{
		{stepKey("run_42", TicketStep), "run_42"},
		{stepKey("run_42", "llm-1"), ""},
		{lockKey("run_42"), ""},
		{"run:run_42:step:", ""},
		{"", ""},
	}

	for _, tt := range tests {
		if got := runIDFromTicketKey(tt.key); got != tt.want {
			t.Errorf("runIDFromTicketKey(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
}
