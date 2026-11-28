package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/ui"
)

// inspectTimeout bounds one page's worth of reads. A listing scans, so it gets
// a deadline of its own rather than borrowing the round's.
const inspectTimeout = 5 * time.Second

// sidecarTimeout bounds the provider and mailer reads behind the ledger panes.
// They are decoration: a slow provider must not hold the page.
const sidecarTimeout = 2 * time.Second

// stepView is one recorded step as the page needs it.
type stepView struct {
	Name string `json:"name"`
	// Kind is ticket, model or tool, derived from the name.
	Kind string `json:"kind"`
	// Turn groups a model call with the tools it asked for. The ticket is 0.
	Turn int `json:"turn"`
	// Value is the stored result, inlined rather than re-encoded as a string.
	Value json.RawMessage `json:"value"`
}

type runView struct {
	RunID string `json:"run_id"`
	// Status is running when the run lock is held, done when the last model
	// call came back without tool calls, and waiting otherwise.
	//
	// There is no "failed": a round that failed left no step behind, so the
	// store cannot tell a failure from a run that has not been driven yet.
	// Claiming otherwise would be the UI inventing state the engine never had.
	Status string     `json:"status"`
	Steps  []stepView `json:"steps"`
	Answer string     `json:"answer,omitempty"`

	Ledger json.RawMessage `json:"ledger,omitempty"`
	Emails json.RawMessage `json:"emails,omitempty"`
}

type runSummary struct {
	RunID  string `json:"run_id"`
	Status string `json:"status"`
	Steps  int    `json:"steps"`
	Ticket string `json:"ticket,omitempty"`
}

// inspector is the store's listing half, when it has one.
func (s *server) inspector() (justonce.Inspector, bool) {
	in, ok := s.store.(justonce.Inspector)
	return in, ok
}

func (s *server) handleAPIRuns(w http.ResponseWriter, r *http.Request) {
	in, ok := s.inspector()
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "this step store cannot list runs",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), inspectTimeout)
	defer cancel()

	ids, err := in.Runs(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	out := make([]runSummary, 0, len(ids))
	for _, id := range ids {
		steps, err := in.Steps(ctx, id)
		if err != nil {
			continue
		}
		locked, err := in.Locked(ctx, id)
		if err != nil {
			continue
		}

		out = append(out, runSummary{
			RunID:  id,
			Status: statusOf(steps, locked),
			Steps:  len(steps),
			Ticket: ticketText(steps),
		})
	}

	// newest last is wrong for a list someone is watching, and the store has no
	// timestamps to sort by, so the run id is the only stable order available.
	// It is at least the same order every poll, which is what stops the rows
	// jumping around under the cursor.
	sortSummaries(out)

	writeJSON(w, http.StatusOK, map[string]any{"runs": out})
}

func (s *server) handleAPIRun(w http.ResponseWriter, r *http.Request) {
	in, ok := s.inspector()
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "this step store cannot list steps",
		})
		return
	}

	runID := r.PathValue("id")
	if !runIDPattern.MatchString(runID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad run_id"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), inspectTimeout)
	defer cancel()

	steps, err := in.Steps(ctx, runID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if len(steps) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such run"})
		return
	}

	locked, err := in.Locked(ctx, runID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	names := make([]string, 0, len(steps))
	for name := range steps {
		names = append(names, name)
	}

	views := make([]stepView, 0, len(names))
	for _, name := range ui.StepOrder(names) {
		views = append(views, stepView{
			Name:  name,
			Kind:  ui.Kind(name),
			Turn:  turnOf(name),
			Value: steps[name],
		})
	}

	out := runView{
		RunID:  runID,
		Status: statusOf(steps, locked),
		Steps:  views,
		Answer: answerOf(steps),
		Ledger: s.sidecar(ctx, s.providerURL+"/ledger"),
		Emails: s.sidecar(ctx, s.mailerURL+"/emails"),
	}
	writeJSON(w, http.StatusOK, out)
}

// sidecar reads one of the fake services for a side pane. A failure is a nil
// body and nothing else: the page says "not reachable" and the run still shows.
func (s *server) sidecar(ctx context.Context, url string) json.RawMessage {
	ctx, cancel := context.WithTimeout(ctx, sidecarTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || !json.Valid(raw) {
		return nil
	}
	return raw
}

// statusOf reads a run's state out of what the store holds.
//
// The lock is the only live signal there is: it means an invocation is working
// on this run right now. Everything else is inference from the steps.
func statusOf(steps map[string]json.RawMessage, locked bool) string {
	switch {
	case locked:
		return "running"
	case answerOf(steps) != "":
		return "done"
	}
	return "waiting"
}

// answerOf returns the final answer, if the run reached one.
//
// The loop ends when a model reply carries no tool calls, so the last model
// step with content and no tool_calls is the answer. Reading it back out of the
// steps rather than storing it again keeps the store's contents exactly the
// set of things the engine memoized.
func answerOf(steps map[string]json.RawMessage) string {
	var best int
	var answer string

	for name, raw := range steps {
		if !strings.HasPrefix(name, "llm-") {
			continue
		}

		var resp struct {
			Choices []struct {
				Message struct {
					Content   string            `json:"content"`
					ToolCalls []json.RawMessage `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Choices) == 0 {
			continue
		}

		msg := resp.Choices[0].Message
		if len(msg.ToolCalls) > 0 || msg.Content == "" {
			continue
		}
		if turn := turnOf(name); turn >= best {
			best, answer = turn, msg.Content
		}
	}
	return answer
}

func ticketText(steps map[string]json.RawMessage) string {
	raw, ok := steps[justonce.TicketStep]
	if !ok {
		return ""
	}

	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return ""
	}
	return text
}

// turnOf pulls the turn number out of a step name, so a model call and the
// tools it asked for can be grouped without the store knowing about turns.
func turnOf(name string) int {
	var turn int
	switch {
	case name == justonce.TicketStep:
		return 0
	case strings.HasPrefix(name, "llm-"):
		if _, err := fmt.Sscanf(name, "llm-%d", &turn); err == nil {
			return turn
		}
	case strings.HasPrefix(name, "tool-"):
		var index int
		if _, err := fmt.Sscanf(name, "tool-%d-%d", &turn, &index); err == nil {
			return turn
		}
	}
	return 0
}

func sortSummaries(runs []runSummary) {
	slices.SortFunc(runs, func(a, b runSummary) int {
		return strings.Compare(a.RunID, b.RunID)
	})
}
