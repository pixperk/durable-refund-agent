package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pixperk/durable-refund-agent/justonce"
)

// blindStore is a Store that is not an Inspector, which is the whole reason
// the listing lives behind its own interface.
type blindStore struct{ justonce.Store }

// seedSteps writes a run the way the engine would, so the handlers read real
// stored shapes rather than something shaped for the test.
func seedSteps(t *testing.T, s *server, runID string, steps map[string]string) {
	t.Helper()

	for name, value := range steps {
		if err := s.store.Set(context.Background(), runID, name, json.RawMessage(value)); err != nil {
			t.Fatalf("seeding %s of %s: %v", name, runID, err)
		}
	}
}

// modelReply is a stored llm step: a reply with content and no tool calls,
// which is what ends the loop.
func modelReply(content string) string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q}}]}`, content)
}

// modelToolCall is a stored llm step that asked for a tool, so it is not the
// final answer however much content it carries.
func modelToolCall(name string) string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":"thinking out loud","tool_calls":[{"id":"c1","type":"function","function":{"name":%q,"arguments":"{}"}}]}}]}`, name)
}

func TestAPIRunListsStepsInExecutionOrder(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedSteps(t, s, "run_42", map[string]string{
		"tool-2-0":          `"{\"ok\":true}"`,
		"llm-1":             modelToolCall("get_order"),
		"llm-2":             modelToolCall("issue_refund"),
		"tool-1-0":          `"{\"ok\":true}"`,
		justonce.TicketStep: `"i was charged twice"`,
		"llm-3":             modelReply("Refunded the duplicate charge."),
	})

	rec := httptest.NewRecorder()
	s.handleAPIRun(rec, apiRequest(t, "run_42"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}

	var out runView
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decoding: %v", err)
	}

	var names []string
	for _, step := range out.Steps {
		names = append(names, step.Name)
	}
	want := []string{"ticket", "llm-1", "tool-1-0", "llm-2", "tool-2-0", "llm-3"}
	for i := range want {
		if i >= len(names) || names[i] != want[i] {
			t.Fatalf("steps came back as %v, want %v", names, want)
		}
	}

	// the kinds and turns are what the compact view groups by.
	if out.Steps[0].Kind != "ticket" || out.Steps[0].Turn != 0 {
		t.Errorf("ticket = %+v, want kind ticket at turn 0", out.Steps[0])
	}
	if out.Steps[2].Kind != "tool" || out.Steps[2].Turn != 1 {
		t.Errorf("tool-1-0 = %+v, want kind tool at turn 1", out.Steps[2])
	}
}

// TestAPIRunReadsTheAnswerFromTheLastModelStep is the inference the page rests
// on. The answer is not stored anywhere of its own: the loop ends when a model
// reply carries no tool calls, so that reply is the answer.
func TestAPIRunReadsTheAnswerFromTheLastModelStep(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedSteps(t, s, "run_42", map[string]string{
		justonce.TicketStep: `"i was charged twice"`,
		// an earlier reply that also has content, and must not win.
		"llm-1": modelToolCall("get_order"),
		"llm-2": modelReply("Refunded the duplicate charge of 1500.00."),
	})

	out := decodeRun(t, s, "run_42")

	if out.Answer != "Refunded the duplicate charge of 1500.00." {
		t.Errorf("answer = %q, want the reply with no tool calls", out.Answer)
	}
	if out.Status != "done" {
		t.Errorf("status = %q, want done", out.Status)
	}
}

func TestAPIRunHasNoAnswerUntilTheLoopEnds(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedSteps(t, s, "run_42", map[string]string{
		justonce.TicketStep: `"i was charged twice"`,
		"llm-1":             modelToolCall("get_order"),
		"tool-1-0":          `"{\"order\":\"4512\"}"`,
	})

	out := decodeRun(t, s, "run_42")

	if out.Answer != "" {
		t.Errorf("answer = %q, want nothing: every reply so far asked for a tool", out.Answer)
	}
	if out.Status != "waiting" {
		t.Errorf("status = %q, want waiting", out.Status)
	}
}

// TestAPIRunIsRunningWhileTheLockIsHeld covers the only live signal the store
// has. Everything else on the page is inference from recorded steps.
func TestAPIRunIsRunningWhileTheLockIsHeld(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedSteps(t, s, "run_42", map[string]string{
		justonce.TicketStep: `"i was charged twice"`,
		// finished, which would otherwise read as done.
		"llm-1": modelReply("Refunded."),
	})

	locked, err := s.store.TryLock(t.Context(), "run_42", "someone", time.Minute)
	if err != nil || !locked {
		t.Fatalf("could not hold the lock: locked=%v err=%v", locked, err)
	}

	if out := decodeRun(t, s, "run_42"); out.Status != "running" {
		t.Errorf("status = %q, want running while an invocation holds the lock", out.Status)
	}
}

func TestAPIRunsListsRunsWithTheirTicket(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedSteps(t, s, "run_b", map[string]string{justonce.TicketStep: `"second ticket"`})
	seedSteps(t, s, "run_a", map[string]string{
		justonce.TicketStep: `"first ticket"`,
		"llm-1":             modelReply("Refunded."),
	})

	rec := httptest.NewRecorder()
	s.handleAPIRuns(rec, httptest.NewRequest(http.MethodGet, "/api/runs", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}

	var out struct{ Runs []runSummary }
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if len(out.Runs) != 2 {
		t.Fatalf("listed %d runs, want 2: %+v", len(out.Runs), out.Runs)
	}

	// a stable order, because the rows are under a cursor and re-rendered
	// every second.
	if out.Runs[0].RunID != "run_a" || out.Runs[1].RunID != "run_b" {
		t.Errorf("order = %s, %s, want run_a then run_b", out.Runs[0].RunID, out.Runs[1].RunID)
	}
	if out.Runs[0].Ticket != "first ticket" {
		t.Errorf("ticket = %q, want the recorded ticket text", out.Runs[0].Ticket)
	}
	if out.Runs[0].Status != "done" || out.Runs[1].Status != "waiting" {
		t.Errorf("statuses = %q, %q, want done and waiting", out.Runs[0].Status, out.Runs[1].Status)
	}
}

func TestAPIRunRefusesABadRunID(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})

	rec := httptest.NewRecorder()
	s.handleAPIRun(rec, apiRequest(t, "run:42"))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: %s", rec.Code, rec.Body)
	}
}

func TestAPIRunIsNotFoundWhenNothingWasRecorded(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})

	rec := httptest.NewRecorder()
	s.handleAPIRun(rec, apiRequest(t, "run_ghost"))

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404: %s", rec.Code, rec.Body)
	}
}

// TestAPISaysSoWhenTheStoreCannotList is why Inspector is separate from Store.
// A store can be enough for the engine without being enough for a page, and
// the page has to say that rather than the engine growing two methods.
func TestAPISaysSoWhenTheStoreCannotList(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	s.store = blindStore{Store: s.store}

	for name, handler := range map[string]http.HandlerFunc{
		"/api/runs":      s.handleAPIRuns,
		"/api/runs/{id}": s.handleAPIRun,
	} {
		rec := httptest.NewRecorder()
		handler(rec, apiRequest(t, "run_42"))

		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s = %d, want 501: %s", name, rec.Code, rec.Body)
		}
	}
}

func TestTurnOf(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want int
	}{
		{justonce.TicketStep, 0},
		{"llm-1", 1},
		{"llm-12", 12},
		{"tool-3-1", 3},
		{"tool-10-2", 10},
		{"approval", 0},
	}

	for _, tt := range tests {
		if got := turnOf(tt.name); got != tt.want {
			t.Errorf("turnOf(%q) = %d, want %d", tt.name, got, tt.want)
		}
	}
}

func apiRequest(t *testing.T, runID string) *http.Request {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/api/runs/"+runID, nil)
	// handleAPIRun reads the id through PathValue, which only the mux sets.
	req.SetPathValue("id", runID)
	return req
}

func decodeRun(t *testing.T, s *server, runID string) runView {
	t.Helper()

	rec := httptest.NewRecorder()
	s.handleAPIRun(rec, apiRequest(t, runID))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}

	var out runView
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	return out
}
