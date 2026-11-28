package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/llm"
)

// rateLimitWait is the fallback when a provider says it is rate limited but
// does not say for how long. Long enough to clear a per-minute window, since
// that is the budget an agent loop actually exhausts.
const rateLimitWait = 30 * time.Second

// qstashRetries is the delivery budget: one attempt plus this many retries, and
// then the message is dead lettered. It is QStash's default, and it is named
// here because retryAfter below is only correct in relation to it.
const qstashRetries = 3

// retryAfter is what a 409 asks QStash to wait, derived from the run lock
// rather than being a number of its own.
//
// QStash honours Retry-After, which makes a short constant here actively
// dangerous. A crashed invocation holds its lock until the ttl expires, so if
// every retry lands inside that window they all meet a 409 and the run is dead
// lettered without having failed at anything. Half the ttl puts the second
// retry past the point where the lock can still be held, whatever the deadline
// is set to.
func retryAfter(lockTTL time.Duration) string {
	seconds := int(math.Ceil(lockTTL.Seconds() / 2))
	if seconds < 1 {
		seconds = 1
	}
	return strconv.Itoa(seconds)
}

// handleContinue runs one round of a run on QStash's behalf.
//
// The shape of this handler comes from one fact: the status code is a message
// back to the queue. 2xx means the message is done with. Anything else means
// deliver it again, three times by default, and then the dead letter queue.
//
// So a round that ends without finishing the run publishes its own successor
// and then answers 200. Reporting "not finished" as a failure would make
// ordinary progress indistinguishable from a broken endpoint, and a healthy run
// would land in the DLQ after three rounds of working correctly.
func (s *server) handleContinue(w http.ResponseWriter, r *http.Request) {
	body, err := s.verified(w, r)
	if err != nil {
		// 401 with no detail, and nothing from the body is logged. a caller
		// that cannot sign is not owed a reason, and this is the endpoint that
		// moves money: without the signature, anyone who learns the url can
		// drive refunds.
		slog.Warn("rejected a continue", "err", err)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad signature"})
		return
	}

	var msg struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		writeDead(w, "bad body")
		return
	}
	if !runIDPattern.MatchString(msg.RunID) {
		// a signed message with a bad run id is our own publisher gone wrong,
		// so it is a 400: retrying it would fail the same way three times.
		writeDead(w, "bad run_id")
		return
	}

	reqID := rand.Text()[:8]

	// Upstash-Retried is how many times this message has already been retried.
	// It earns a field of its own: a round being retried and a run that needs
	// more rounds are different problems, and they look identical in a log that
	// only counts rounds.
	log := slog.With("req", reqID, "run", msg.RunID,
		"retried", r.Header.Get("Upstash-Retried"))
	log.Info("continue received")

	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	answer, err := s.round(ctx, log, msg.RunID, noTicket)

	switch {
	case errors.Is(err, errRunLocked):
		// at-least-once delivery means duplicates arrive on their own, and two
		// copies of one round is what the lock is there for. 409 is not 2xx, so
		// QStash delivers again, which is the right outcome: the invocation
		// holding the lock may be the one that finishes the run, and if it died
		// the next delivery finds the lock expired.
		w.Header().Set("Retry-After", retryAfter(s.lockTTL))
		log.Warn("refused, the run is already in flight")
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "this run is already being worked on",
			"req":   reqID,
			"run":   msg.RunID,
		})

	case errors.Is(err, justonce.ErrSuspended):
		// the one 2xx in this switch that publishes nothing.
		//
		// Every other arm either finished the run or owes it a successor. This
		// one owes it nothing: the run is sitting in Redis waiting for a
		// person, and a continue published here would arrive to the same
		// suspension and publish another, forever.
		//
		// What does owe something is the timer. A run nobody decides on must
		// not wait for ever, so the first round to suspend on an event
		// publishes one delayed message that will reject it.
		var suspended *justonce.SuspendedError
		if errors.As(err, &suspended) {
			s.scheduleTimeout(ctx, log, msg.RunID, suspended.Event)
		}

		log.Info("run suspended, waiting for a decision", "err", err)
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "waiting for approval",
			"req":    reqID,
			"run":    msg.RunID,
		})

	case errors.Is(err, llm.ErrRateLimited):
		// not a failure, and the distinction is worth money. The request was
		// well formed and the model is healthy; the account is out of tokens
		// for this minute. Answering 5xx would spend one of QStash's four
		// deliveries on a wait, and three waits in a row dead letter a run
		// that never failed at anything.
		//
		// The message published here carries its own fresh budget, so turning
		// a rate limit into a publish does not just avoid burning a delivery,
		// it resets the count.
		wait := rateLimitWait
		var limited *llm.RateLimitError
		if errors.As(err, &limited) && limited.RetryAfter > 0 {
			wait = limited.RetryAfter
		}

		messageID, perr := s.queue.pub.publishContinue(msg.RunID, wait)
		if perr != nil {
			log.Error("rate limited and could not publish the next round", "err", perr)
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error": "could not continue the run",
				"req":   reqID,
				"run":   msg.RunID,
			})
			return
		}
		log.Warn("rate limited, continuing after a delay", "wait", wait, "msg", messageID, "err", err)
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "rate limited, continuing",
			"req":    reqID,
			"run":    msg.RunID,
		})

	case errors.Is(err, context.DeadlineExceeded):
		// the round ended, the run did not. the steps that finished are in the
		// store, so the next round replays them and carries on from there.
		messageID, perr := s.queue.pub.publishContinue(msg.RunID, 0)
		if perr != nil {
			// now a retry is worth having: nothing else is going to publish,
			// so without QStash trying again the run stops here.
			log.Error("round ended but the next one could not be published", "err", perr)
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error": "could not continue the run",
				"req":   reqID,
				"run":   msg.RunID,
			})
			return
		}
		log.Info("round ended, continuing", "msg", messageID)
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "continuing",
			"req":    reqID,
			"run":    msg.RunID,
		})

	case err != nil:
		// a genuine failure. QStash retries this one on its own backoff, and
		// after the retries are exhausted the message is in the DLQ with the
		// run id in its body, which is enough to replay it by hand.
		log.Error("round failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": err.Error(),
			"req":   reqID,
			"run":   msg.RunID,
		})

	default:
		log.Info("run done")
		writeJSON(w, http.StatusOK, map[string]string{
			"status": "done",
			"answer": answer,
			"req":    reqID,
			"run":    msg.RunID,
		})
	}
}

// noTicket is the ticket source for a round that did not create the run.
//
// Reaching the engine with no recorded ticket means the run was never created
// through POST /tickets, which is a bug rather than a new run. Returning an
// empty message instead would hand the model a ticket with no content and
// produce a confident answer about nothing.
func noTicket() (string, error) {
	return "", errors.New("run has no recorded ticket: it was never created through POST /tickets")
}
