package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pixperk/durable-refund-agent/justonce"
)

func postApprove(t *testing.T, runID, body string) *http.Request {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/runs/"+runID+"/approve", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", runID)
	return req
}

// seedPending puts a run in the state a suspension leaves it in: a marker
// saying what it waits for, and no decision.
func seedPending(t *testing.T, s *server, runID, event, why string) {
	t.Helper()

	marker, err := json.Marshal(map[string]string{"event": event, "why": why})
	if err != nil {
		t.Fatalf("encoding the marker: %v", err)
	}
	if err := s.store.Set(t.Context(), runID, justonce.PendingName(event), marker); err != nil {
		t.Fatalf("seeding the pending marker: %v", err)
	}
}

func TestApprovingRecordsTheDecisionAndWakesTheRun(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{})
	seedTicket(t, s, "run_hold", "i was charged twice")
	seedPending(t, s, "run_hold", "approval-tool-4-0", "over the limit")

	rec := httptest.NewRecorder()
	s.handleApprove(rec, postApprove(t, "run_hold",
		`{"event":"approval-tool-4-0","decision":"approved","by":"yash"}`))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}

	// the decision is in the store, which is what a resumed round will read.
	raw, ok, err := s.store.Get(t.Context(), "run_hold", justonce.EventName("approval-tool-4-0"))
	if err != nil || !ok {
		t.Fatalf("the decision was not recorded: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(string(raw), `"approved"`) || !strings.Contains(string(raw), "yash") {
		t.Errorf("recorded %s, want the decision and who made it", raw)
	}

	// and the run is woken. a decision nobody acts on is the same as no
	// decision: the run is still asleep.
	if got := pub.published(); len(got) != 1 || got[0] != "run_hold" {
		t.Errorf("published %v, want one continue for run_hold", got)
	}
}

// TestTheFirstDecisionWins is the race, through the endpoint. A person and the
// timer are both writing, and only one of them may be believed.
func TestTheFirstDecisionWins(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedPending(t, s, "run_hold", "approval-tool-4-0", "over the limit")

	first := httptest.NewRecorder()
	s.handleApprove(first, postApprove(t, "run_hold",
		`{"event":"approval-tool-4-0","decision":"approved","by":"yash"}`))
	if first.Code != http.StatusOK {
		t.Fatalf("the first decision = %d, want 200: %s", first.Code, first.Body)
	}

	second := httptest.NewRecorder()
	s.handleApprove(second, postApprove(t, "run_hold",
		`{"event":"approval-tool-4-0","decision":"rejected","by":"somebody else"}`))

	if second.Code != http.StatusConflict {
		t.Fatalf("the second decision = %d, want 409: %s", second.Code, second.Body)
	}

	raw, _, err := s.store.Get(t.Context(), "run_hold", justonce.EventName("approval-tool-4-0"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !strings.Contains(string(raw), `"approved"`) {
		t.Errorf("the stored decision is %s: the second writer overwrote the first", raw)
	}
}

func TestApproveRefusesWhatItCannotAct0n(t *testing.T) {
	t.Parallel()

	tests := []struct{ why, run, body string }{
		{"a bad run id", "run:42", `{"event":"approval-tool-4-0","decision":"approved"}`},
		{"no event", "run_hold", `{"decision":"approved"}`},
		{"an event with a separator in it", "run_hold", `{"event":"a:b","decision":"approved"}`},
		{"a decision that is neither", "run_hold", `{"event":"approval-tool-4-0","decision":"maybe"}`},
		{"a body that is not json", "run_hold", `nope`},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Parallel()

			s, _, pub := newTestServer(t, serverOpts{})

			rec := httptest.NewRecorder()
			s.handleApprove(rec, postApprove(t, tt.run, tt.body))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
			}
			if got := pub.published(); len(got) != 0 {
				t.Errorf("published %v for a request that was refused", got)
			}
		})
	}
}

// TestTheTimeoutStandsDownWhenAPersonDecidedFirst is the other half. The timer
// arrives a day later and must not overturn an approval.
func TestTheTimeoutStandsDownWhenAPersonDecidedFirst(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedPending(t, s, "run_hold", "approval-tool-4-0", "over the limit")

	approve := httptest.NewRecorder()
	s.handleApprove(approve, postApprove(t, "run_hold",
		`{"event":"approval-tool-4-0","decision":"approved","by":"yash"}`))
	if approve.Code != http.StatusOK {
		t.Fatalf("approve = %d: %s", approve.Code, approve.Body)
	}

	body := `{"run_id":"run_hold","event":"approval-tool-4-0"}`
	rec := httptest.NewRecorder()
	s.handleTimeout(rec, signedRequest(t, testCurrentKey, s.timeoutURL(), body))

	// 200: nothing went wrong. the timer losing is the mechanism working.
	if rec.Code != http.StatusOK {
		t.Fatalf("timeout = %d, want 200: %s", rec.Code, rec.Body)
	}

	raw, _, err := s.store.Get(t.Context(), "run_hold", justonce.EventName("approval-tool-4-0"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !strings.Contains(string(raw), `"approved"`) {
		t.Errorf("the decision is now %s: a timer overturned a person", raw)
	}
}

func TestTheTimeoutRejectsARunNobodyDecided(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{})
	seedPending(t, s, "run_hold", "approval-tool-4-0", "over the limit")

	body := `{"run_id":"run_hold","event":"approval-tool-4-0"}`
	rec := httptest.NewRecorder()
	s.handleTimeout(rec, signedRequest(t, testCurrentKey, s.timeoutURL(), body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}

	raw, ok, err := s.store.Get(t.Context(), "run_hold", justonce.EventName("approval-tool-4-0"))
	if err != nil || !ok {
		t.Fatalf("no rejection was recorded: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(string(raw), `"rejected"`) {
		t.Errorf("recorded %s, want a rejection", raw)
	}
	// the run has to be woken, or it waits for ever having been decided.
	if got := pub.published(); len(got) != 1 {
		t.Errorf("published %v, want one continue to carry the rejection back", got)
	}
}

// TestAnUnsignedTimeoutIsRejected matters more than the continue endpoint's
// equivalent: this one can reject a refund, so anyone who could forge it could
// deny every customer their money.
func TestAnUnsignedTimeoutIsRejected(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedPending(t, s, "run_hold", "approval-tool-4-0", "over the limit")

	body := `{"run_id":"run_hold","event":"approval-tool-4-0"}`

	for _, tt := range []struct {
		why string
		req *http.Request
	}{
		{"no signature", httptest.NewRequest(http.MethodPost, "/runs/timeout", strings.NewReader(body))},
		{"signed for the continue endpoint instead", signedRequest(t, testCurrentKey, testContinueURL, body)},
	} {
		rec := httptest.NewRecorder()
		s.handleTimeout(rec, tt.req)

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401: %s", tt.why, rec.Code, rec.Body)
		}
	}

	if _, ok, _ := s.store.Get(t.Context(), "run_hold", justonce.EventName("approval-tool-4-0")); ok {
		t.Error("a rejection was recorded by an unsigned request")
	}
}

// TestOneSuspensionSchedulesOneTimeout guards against a pile of rejections for
// a single decision. Anything that publishes a continue for a waiting run
// reaches the same pause again.
func TestOneSuspensionSchedulesOneTimeout(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{})

	for range 3 {
		s.scheduleTimeout(t.Context(), slog.Default(), "run_hold", "approval-tool-4-0")
	}

	got := pub.scheduled()
	if len(got) != 1 {
		t.Fatalf("scheduled %d timeouts for one suspension, want 1: %+v", len(got), got)
	}
	if got[0].Event != "approval-tool-4-0" || got[0].RunID != "run_hold" {
		t.Errorf("scheduled %+v, want the run and event that suspended", got[0])
	}
	if got[0].After != approvalWindow {
		t.Errorf("scheduled in %s, want the approval window of %s", got[0].After, approvalWindow)
	}
}

func TestTheInspectorShowsWhatNeedsAHuman(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedSteps(t, s, "run_hold", map[string]string{
		justonce.TicketStep: `"i was charged twice"`,
		"llm-1":             modelToolCall("issue_refund"),
	})
	seedPending(t, s, "run_hold", "approval-tool-1-0", "refunding 1500000 would take the order over the limit")

	out := decodeRun(t, s, "run_hold")

	if out.Status != "blocked" {
		t.Errorf("status = %q, want blocked: nothing will move this run until a person decides", out.Status)
	}
	if len(out.Waiting) != 1 {
		t.Fatalf("waiting = %+v, want one entry", out.Waiting)
	}
	if out.Waiting[0].Event != "approval-tool-1-0" {
		t.Errorf("event = %q, want the one the run stopped on", out.Waiting[0].Event)
	}
	// the reason is the whole point: a button with no sentence next to it is
	// one nobody can press responsibly.
	if !strings.Contains(out.Waiting[0].Why, "1500000") {
		t.Errorf("why = %q, want the numbers the decision rests on", out.Waiting[0].Why)
	}
}

// TestADecidedApprovalLeavesTheWaitingList is what stops a button hanging
// around after it has been pressed.
func TestADecidedApprovalLeavesTheWaitingList(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedSteps(t, s, "run_hold", map[string]string{justonce.TicketStep: `"i was charged twice"`})
	seedPending(t, s, "run_hold", "approval-tool-1-0", "over the limit")

	rec := httptest.NewRecorder()
	s.handleApprove(rec, postApprove(t, "run_hold",
		fmt.Sprintf(`{"event":%q,"decision":"approved","by":"yash"}`, "approval-tool-1-0")))
	if rec.Code != http.StatusOK {
		t.Fatalf("approve = %d: %s", rec.Code, rec.Body)
	}

	out := decodeRun(t, s, "run_hold")
	if len(out.Waiting) != 0 {
		t.Errorf("waiting = %+v, want nothing: it has been decided", out.Waiting)
	}
	if len(out.Decided) != 1 || out.Decided[0].Decision != "approved" {
		t.Errorf("decided = %+v, want the approval", out.Decided)
	}
	if out.Status == "blocked" {
		t.Error("the run still reads as blocked after the decision was made")
	}
}
