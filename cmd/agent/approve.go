package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/pixperk/durable-refund-agent/justonce"
)

// approvalWindow is how long a run waits for a person before the timer decides
// for them.
//
// It is a product decision wearing a constant's clothes. Too short and a
// refund is rejected because somebody was at lunch; too long and a customer
// hears nothing for a week. The one thing it must not be is unbounded: a run
// with no timer waits until its step results expire, and then it is neither
// approved, rejected, nor recoverable.
var approvalWindow = 24 * time.Hour

// randID labels one request in the log. Short on purpose: it is read by a
// person comparing two lines, not parsed by anything.
func randID() string { return rand.Text()[:8] }

// decision is what a person records, and what the timer records on their
// behalf when they do not.
type decision struct {
	Decision string `json:"decision"` // approved | rejected
	By       string `json:"by,omitempty"`
	Note     string `json:"note,omitempty"`
}

// eventPattern bounds the event name a caller may address. It reaches a redis
// key, and it is the only part of the approve request that is not a run id
// already checked by runIDPattern.
var eventPattern = runIDPattern

// handleApprove records a person's decision and wakes the run.
//
// The decision is recorded with SetOnce, so the first one wins and the rest
// are told they lost. That is what makes this endpoint safe to double click,
// safe to retry, and safe to race against the timeout that is already in
// flight for the same event.
func (s *server) handleApprove(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if !runIDPattern.MatchString(runID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad run_id"})
		return
	}

	var req struct {
		Event    string `json:"event"`
		Decision string `json:"decision"`
		By       string `json:"by"`
		Note     string `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
		return
	}

	switch {
	case !eventPattern.MatchString(req.Event):
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "event is required and must name the approval the run is waiting for",
		})
		return
	case req.Decision != "approved" && req.Decision != "rejected":
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": `decision must be "approved" or "rejected"`,
		})
		return
	}

	reqID := randID()
	log := slog.With("req", reqID, "run", runID, "event", req.Event)

	ctx, cancel := context.WithTimeout(r.Context(), inspectTimeout)
	defer cancel()

	payload, err := json.Marshal(decision{Decision: req.Decision, By: req.By, Note: req.Note})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not encode the decision"})
		return
	}

	created, err := justonce.RecordEvent(ctx, s.store, runID, req.Event, payload)
	if err != nil {
		log.Error("could not record the decision", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !created {
		// somebody, or the timer, got there first. 409 rather than 200,
		// because the caller's decision is not the one that stands and they
		// have to be told.
		log.Warn("decision refused, one was already recorded")
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "this has already been decided",
			"req":   reqID,
			"run":   runID,
		})
		return
	}

	// the run is asleep and nothing else will wake it.
	if s.queue == nil {
		log.Info("decision recorded, but there is no queue to wake the run with")
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "recorded, run not resumed: no queue configured",
			"req":    reqID,
			"run":    runID,
		})
		return
	}

	messageID, err := s.queue.pub.publishContinue(runID, 0)
	if err != nil {
		// the decision is safely recorded, so this is recoverable: anything
		// that publishes a continue for this run will pick it up.
		log.Error("decision recorded but the run could not be woken", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": "decision recorded, but the run could not be resumed",
			"req":   reqID,
			"run":   runID,
		})
		return
	}

	log.Info("decision recorded", "decision", req.Decision, "by", req.By, "msg", messageID)
	writeJSON(w, http.StatusOK, map[string]string{
		"status":   "recorded",
		"decision": req.Decision,
		"req":      reqID,
		"run":      runID,
	})
}

// handleTimeout is the other writer in the race, arriving from QStash after
// the approval window.
//
// It records a rejection with the same SetOnce, so an approval that came first
// stands and this one quietly loses. That is the entire design: two writers,
// one winner, and neither of them has to know about the other.
func (s *server) handleTimeout(w http.ResponseWriter, r *http.Request) {
	body, err := s.verifiedAt(w, r, s.timeoutURL())
	if err != nil {
		slog.Warn("rejected a timeout", "err", err)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad signature"})
		return
	}

	var msg struct {
		RunID string `json:"run_id"`
		Event string `json:"event"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		writeDead(w, "bad body")
		return
	}
	if !runIDPattern.MatchString(msg.RunID) || !eventPattern.MatchString(msg.Event) {
		writeDead(w, "bad run_id or event")
		return
	}

	reqID := randID()
	log := slog.With("req", reqID, "run", msg.RunID, "event", msg.Event,
		"retried", r.Header.Get("Upstash-Retried"))

	ctx, cancel := context.WithTimeout(r.Context(), inspectTimeout)
	defer cancel()

	payload, _ := json.Marshal(decision{
		Decision: "rejected",
		By:       "timeout",
		Note:     "nobody decided within " + approvalWindow.String(),
	})

	created, err := justonce.RecordEvent(ctx, s.store, msg.RunID, msg.Event, payload)
	if err != nil {
		// a 5xx, so QStash delivers again. an un-timed-out run waits for ever.
		log.Error("could not record the timeout", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !created {
		// a person decided first, which is the outcome this whole mechanism
		// exists to allow. 200, because nothing went wrong.
		log.Info("timeout stood down, a decision was already recorded")
		writeJSON(w, http.StatusOK, map[string]string{"status": "already decided", "run": msg.RunID})
		return
	}

	log.Warn("approval timed out, the run was rejected")

	if s.queue == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "rejected, no queue to resume with"})
		return
	}

	messageID, err := s.queue.pub.publishContinue(msg.RunID, 0)
	if err != nil {
		log.Error("timeout recorded but the run could not be woken", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not resume the run"})
		return
	}

	log.Info("run resumed after the timeout", "msg", messageID)
	writeJSON(w, http.StatusOK, map[string]string{"status": "rejected", "run": msg.RunID})
}

// scheduleTimeout publishes the one delayed message that will reject a run
// nobody gets to.
//
// Published once per suspension, not once per round: the pending marker is
// written with SetOnce the first time the run stops on this event, and only
// the writer that created it schedules a timer. Without that, every round that
// arrives at the same suspension would add another.
func (s *server) scheduleTimeout(ctx context.Context, log *slog.Logger, runID, event string) {
	if s.queue == nil {
		log.Warn("no queue, so this run will wait for a person for ever", "event", event)
		return
	}

	first, err := justonce.ClaimTimeout(ctx, s.store, runID, event)
	if err != nil {
		log.Error("could not claim the timeout", "err", err, "event", event)
		return
	}
	if !first {
		return
	}

	messageID, err := s.queue.pub.publishTimeout(runID, event, approvalWindow)
	if err != nil {
		// the run is not lost: a person can still decide, and the inspector
		// still shows it waiting. It has simply lost its deadline, which is
		// worth a loud line rather than a failed request to QStash.
		log.Error("the run has no timeout and will wait until a person decides",
			"err", err, "event", event)
		return
	}
	log.Info("timeout scheduled", "event", event, "in", approvalWindow, "msg", messageID)
}

// timeoutURL is where QStash sends the expiry. Separate from continueURL
// because the signature covers the destination, so the two endpoints cannot
// share one.
func (s *server) timeoutURL() string {
	if s.queue == nil {
		return ""
	}
	return strings.TrimSuffix(s.queue.continueURL, "/runs/continue") + "/runs/timeout"
}
