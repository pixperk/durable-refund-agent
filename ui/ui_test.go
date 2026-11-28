package ui

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// TestStepOrderIsExecutionOrder is the whole reason this page needs no
// timestamps. The names carry the order, and that is the same property that
// lets a replay find its own results.
func TestStepOrderIsExecutionOrder(t *testing.T) {
	t.Parallel()

	// deliberately shuffled, and deliberately including a second tool call in
	// one turn, which is the case a name of only the turn number would lose.
	got := StepOrder([]string{
		"tool-2-0", "llm-1", "tool-1-1", "llm-2", "ticket", "tool-1-0",
	})
	want := []string{"ticket", "llm-1", "tool-1-0", "tool-1-1", "llm-2", "tool-2-0"}

	if !slices.Equal(got, want) {
		t.Errorf("StepOrder gave\n %v\nwant\n %v", got, want)
	}
}

// TestStepOrderSortsTurnsAsNumbers is the bug a string sort would have. Eleven
// turns is within maxTurns, so "llm-10" before "llm-9" is reachable rather
// than hypothetical.
func TestStepOrderSortsTurnsAsNumbers(t *testing.T) {
	t.Parallel()

	got := StepOrder([]string{"llm-10", "llm-9", "llm-1", "tool-10-0", "tool-9-0"})
	want := []string{"llm-1", "llm-9", "tool-9-0", "llm-10", "tool-10-0"}

	if !slices.Equal(got, want) {
		t.Errorf("StepOrder gave\n %v\nwant\n %v", got, want)
	}
}

// TestStepOrderKeepsNamesItDoesNotKnow matters because the alternative is a
// step vanishing from the page. A future step name should look out of place,
// not be invisible.
func TestStepOrderKeepsNamesItDoesNotKnow(t *testing.T) {
	t.Parallel()

	in := []string{"approval", "llm-1", "ticket", "tool-1-0", "llm-bad"}
	got := StepOrder(in)

	if len(got) != len(in) {
		t.Fatalf("StepOrder returned %d names for %d: %v", len(got), len(in), got)
	}
	for _, name := range in {
		if !slices.Contains(got, name) {
			t.Errorf("%q was dropped: %v", name, got)
		}
	}
	// the three it understands still lead, in order.
	if !slices.Equal(got[:3], []string{"ticket", "llm-1", "tool-1-0"}) {
		t.Errorf("recognised steps are out of order: %v", got)
	}
}

func TestStepOrderDoesNotMutateItsInput(t *testing.T) {
	t.Parallel()

	in := []string{"llm-2", "ticket", "llm-1"}
	_ = StepOrder(in)

	if !slices.Equal(in, []string{"llm-2", "ticket", "llm-1"}) {
		t.Errorf("the caller's slice was reordered: %v", in)
	}
}

func TestKind(t *testing.T) {
	t.Parallel()

	tests := []struct{ name, want string }{
		{"ticket", "ticket"},
		{"llm-1", "model"},
		{"llm-12", "model"},
		{"tool-3-1", "tool"},
		{"approval", "step"},
		{"", "step"},
	}

	for _, tt := range tests {
		if got := Kind(tt.name); got != tt.want {
			t.Errorf("Kind(%q) = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestHandlerServesThePageAndItsAssets guards the embed. A missing file is a
// compile error, but a renamed path is a 404 nobody notices until the page is
// unstyled in a screenshot.
func TestHandlerServesThePageAndItsAssets(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/", "/runs/run_42", "/assets/style.css", "/assets/app.js"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()

		Handler().ServeHTTP(rec, req)

		if rec.Code != 200 {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("GET %s served an empty body", path)
		}
	}
}
