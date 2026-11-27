package justonce

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

func TestGetOnAnEmptyStoreReportsMissRatherThanError(t *testing.T) {
	t.Parallel()

	raw, ok, err := NewMemoryStore().Get(context.Background(), "r1", "s")
	if err != nil {
		t.Fatalf("a miss is not an error: %v", err)
	}
	if ok {
		t.Error("an empty store reported a hit")
	}
	if raw != nil {
		t.Errorf("a miss returned %s, want nil", raw)
	}
}

func TestSetThenGetRoundTripsTheBytes(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	ctx := context.Background()
	want := json.RawMessage(`{"id":"rf_1","amount_paise":150000}`)

	if err := store.Set(ctx, "r1", "s", want); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, ok, err := store.Get(ctx, "r1", "s")
	if err != nil || !ok {
		t.Fatalf("Get after Set: ok=%v, err=%v", ok, err)
	}
	if string(got) != string(want) {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestSetCopiesSoTheCallerCannotReachIntoTheStore pins the claim the comment on
// Set makes. A RawMessage is a slice, so storing the caller's own backing array
// would let a later Marshal into the same buffer rewrite a finished step.
func TestSetCopiesSoTheCallerCannotReachIntoTheStore(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	ctx := context.Background()

	mine := json.RawMessage(`"rf_1"`)
	if err := store.Set(ctx, "r1", "s", mine); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// the caller reuses its buffer, as encoding/json is entitled to.
	copy(mine, `"rf_9"`)

	got, ok, err := store.Get(ctx, "r1", "s")
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v, err=%v", ok, err)
	}
	if string(got) != `"rf_1"` {
		t.Errorf("stored value became %s after the caller wrote to its slice, want \"rf_1\"", got)
	}
}

// TestRunsDoNotShareSteps is why the key is runID plus step and not step alone.
// Every run uses the same step names, so a store keyed on the name would hand
// one ticket's refund id to another ticket.
func TestRunsDoNotShareSteps(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	ctx := context.Background()

	if err := store.Set(ctx, "r1", "llm-1", json.RawMessage(`"one"`)); err != nil {
		t.Fatalf("Set r1: %v", err)
	}
	if err := store.Set(ctx, "r2", "llm-1", json.RawMessage(`"two"`)); err != nil {
		t.Fatalf("Set r2: %v", err)
	}

	for run, want := range map[string]string{"r1": `"one"`, "r2": `"two"`} {
		got, ok, err := store.Get(ctx, run, "llm-1")
		if err != nil || !ok {
			t.Fatalf("Get %s: ok=%v, err=%v", run, ok, err)
		}
		if string(got) != want {
			t.Errorf("run %s stored %s, want %s", run, got, want)
		}
	}

	if _, ok, _ := store.Get(ctx, "r3", "llm-1"); ok {
		t.Error("a run that stored nothing found a step")
	}
}

// TestANewStoreHasNothingToReplay is stage 1's limitation written down. The
// map belongs to the process that made it, so a restart or a second instance
// starts empty and a retry under the same run id repeats everything. Stage 2
// is this test becoming impossible to write.
func TestANewStoreHasNothingToReplay(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	before := NewMemoryStore()
	if err := before.Set(ctx, "r1", "s", json.RawMessage(`"rf_1"`)); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// the restart. nothing carries over, because nothing left the process.
	after := NewMemoryStore()
	if _, ok, err := after.Get(ctx, "r1", "s"); err != nil || ok {
		t.Errorf("a fresh store knew about an earlier run (ok=%v, err=%v)", ok, err)
	}
}

// TestMemoryStoreIsSafeUnderConcurrentUse exists for -race: one store is shared
// by every request in the process.
func TestMemoryStoreIsSafeUnderConcurrentUse(t *testing.T) {
	t.Parallel()

	const n = 50
	store := NewMemoryStore()
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run := fmt.Sprintf("r-%d", i)
			if err := store.Set(ctx, run, "s", json.RawMessage(fmt.Sprintf("%d", i))); err != nil {
				t.Errorf("Set %s: %v", run, err)
				return
			}
			if _, _, err := store.Get(ctx, run, "s"); err != nil {
				t.Errorf("Get %s: %v", run, err)
			}
		}()
	}
	wg.Wait()

	for i := range n {
		run := fmt.Sprintf("r-%d", i)
		got, ok, err := store.Get(ctx, run, "s")
		if err != nil || !ok {
			t.Fatalf("Get %s after the race: ok=%v, err=%v", run, ok, err)
		}
		if string(got) != fmt.Sprintf("%d", i) {
			t.Errorf("run %s stored %s, want %d", run, got, i)
		}
	}
}

// TestKeysCollideAcrossTheSeparator pins a gap rather than a guarantee.
//
// key joins two strings with a colon and nothing in the engine stops either
// side containing one, so (runID, step) pairs are not uniquely addressable
// here. What closes the hole is the boundary, not the engine: the handler
// constrains run_id to [A-Za-z0-9_-]{1,64}, so no reachable request can shape
// a colliding key, and step names are generated rather than supplied.
//
// This test therefore stays as it is. Invert it only if key itself is changed
// to length-prefix or escape its parts, and read the handler's check before
// deciding the engine is safe on its own.
func TestKeysCollideAcrossTheSeparator(t *testing.T) {
	t.Parallel()

	if a, b := key("r1:x", "s"), key("r1", "x:s"); a != b {
		t.Errorf("key no longer collides (%q vs %q): invert this test", a, b)
	}
}
