package justonce

import (
	"context"
	"testing"
	"time"
)

func TestResetDropsEveryRunAndReportsHowMany(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	for _, runID := range []string{"r1", "r2"} {
		engine := New(runID, store)
		if _, err := Step(ctx, engine, "ticket", func() (string, error) { return "charged twice", nil }); err != nil {
			t.Fatalf("seeding %s: %v", runID, err)
		}
	}
	// a lock as well: a reset that clears steps and leaves a lock behind makes
	// the next run with that id refuse itself forever.
	if ok, err := store.TryLock(ctx, "r1", "token", time.Minute); err != nil || !ok {
		t.Fatalf("taking a lock: ok=%v err=%v", ok, err)
	}

	runs, err := store.Reset(ctx)
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if runs != 2 {
		t.Errorf("Reset reported %d runs, want 2", runs)
	}

	ids, err := store.Runs(ctx)
	if err != nil {
		t.Fatalf("Runs: %v", err)
	}
	if len(ids) != 0 {
		t.Errorf("%d runs survived: %v", len(ids), ids)
	}

	// the lock has to be gone too, which only shows up by taking it again.
	ok, err := store.TryLock(ctx, "r1", "another", time.Minute)
	if err != nil {
		t.Fatalf("TryLock after reset: %v", err)
	}
	if !ok {
		t.Error("the run lock survived the reset, so r1 can never run again")
	}
}

func TestResetOnAnEmptyStoreIsNotAnError(t *testing.T) {
	runs, err := NewMemoryStore().Reset(context.Background())
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if runs != 0 {
		t.Errorf("Reset reported %d runs on an empty store, want 0", runs)
	}
}

func TestMemoryStoreIsAResetter(t *testing.T) {
	var _ Resetter = NewMemoryStore()
	var _ Resetter = (*RedisStore)(nil)
}

func TestRunIDFromKeyReadsEveryKeyShapeTheStoreWrites(t *testing.T) {
	tests := []struct {
		key  string
		want string
	}{
		{stepKey("r1", "ticket"), "r1"},
		{stepKey("r1", EventName("approval-tool-4-0")), "r1"},
		{lockKey("r1"), "r1"},
		{"run:", ""},
		{"notarun:r1:step:ticket", ""},
	}

	for _, tt := range tests {
		if got := runIDFromKey(tt.key); got != tt.want {
			t.Errorf("runIDFromKey(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
}
