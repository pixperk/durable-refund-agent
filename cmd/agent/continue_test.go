package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestAFinishedRunAnswersDone is the ordinary case: one delivery, one round,
// the run finishes, and the message is done with.
func TestAFinishedRunAnswersDone(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{
		model: modelOpts{content: "refunded $49.99 and emailed the customer."},
	})
	seedTicket(t, s, "run_done", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_done"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["status"] != "done" {
		t.Errorf("status = %q, want done", body["status"])
	}
	if !strings.Contains(body["answer"], "refunded") {
		t.Errorf("answer = %q, want the model's reply", body["answer"])
	}
	// nothing was published: a finished run has no next round, and publishing
	// one would drive the same run forever.
	if got := pub.published(); len(got) != 0 {
		t.Errorf("published %v after finishing the run, want nothing", got)
	}
}

// TestARoundThatRunsOutOfTimePublishesTheNextOne is the whole stage.
//
// A round ending is normal progress, so it answers 2xx and publishes its own
// successor. Both halves matter: a non-2xx would tell QStash that progress is a
// delivery failure, and no publish would leave the run stopped with nobody
// waiting on it.
func TestARoundThatRunsOutOfTimePublishesTheNextOne(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{
		timeout: 100 * time.Millisecond,
		model:   modelOpts{delay: 5 * time.Second},
	})
	seedTicket(t, s, "run_slow", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_slow"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: a round ending is not a delivery failure: %s", rec.Code, rec.Body)
	}
	if got := decodeBody(t, rec)["status"]; got != "continuing" {
		t.Errorf("status = %q, want continuing", got)
	}
	if got := pub.published(); len(got) != 1 || got[0] != "run_slow" {
		t.Errorf("published %v, want one continue for run_slow", got)
	}
}

// TestARateLimitedRoundIsNotAFailure is the distinction that saves the run.
//
// A 429 means the request was fine and the account is out of tokens for the
// window. Reporting it as a failure spends one of QStash's four deliveries on
// a wait, and three of those dead letter a run that never failed at anything.
func TestARateLimitedRoundIsNotAFailure(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{
		model: modelOpts{rateLimit: 12 * time.Second},
	})
	seedTicket(t, s, "run_limited", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_limited"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: a rate limit is not a delivery failure: %s", rec.Code, rec.Body)
	}
	if got := decodeBody(t, rec)["status"]; !strings.Contains(got, "rate limited") {
		t.Errorf("status = %q, want it to say rate limited", got)
	}
	if got := pub.published(); len(got) != 1 || got[0] != "run_limited" {
		t.Errorf("published %v, want one continue for run_limited", got)
	}
}

// TestARateLimitedRoundWaitsAsLongAsItWasAsked covers the half that makes the
// retry useful. Publishing immediately would arrive inside the same window and
// be refused again.
func TestARateLimitedRoundWaitsAsLongAsItWasAsked(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{
		model: modelOpts{rateLimit: 12 * time.Second},
	})
	seedTicket(t, s, "run_limited", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_limited"))

	delays := pub.delays()
	if len(delays) != 1 {
		t.Fatalf("published %d messages, want 1", len(delays))
	}
	if delays[0] != 12*time.Second {
		t.Errorf("asked for a %s delay, want the 12s the provider asked for", delays[0])
	}
}

// TestADeadlineStillPublishesImmediately guards the other arm: only a rate
// limit delays, because waiting after an ordinary round would make every run
// slower for no reason.
func TestADeadlineStillPublishesImmediately(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{
		timeout: 100 * time.Millisecond,
		model:   modelOpts{delay: 5 * time.Second},
	})
	seedTicket(t, s, "run_slow", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_slow"))

	delays := pub.delays()
	if len(delays) != 1 || delays[0] != 0 {
		t.Errorf("delays = %v, want a single immediate publish", delays)
	}
}

// TestAFailedPublishAfterARoundIsRetryable is the one case where a stopped run
// depends on QStash trying again: nothing else is going to publish.
func TestAFailedPublishAfterARoundIsRetryable(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{
		timeout:    100 * time.Millisecond,
		model:      modelOpts{delay: 5 * time.Second},
		publishErr: errors.New("qstash is unreachable"),
	})
	seedTicket(t, s, "run_nopub", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_nopub"))

	if rec.Code < 500 {
		t.Fatalf("status = %d, want a 5xx so the delivery is retried: %s", rec.Code, rec.Body)
	}
}

// TestARoundThatFailsIsReportedAsAFailure separates the two non-answers. A
// model returning 500 is not progress, and it should be retried and then land
// in the dead letter queue rather than being published onwards forever.
func TestARoundThatFailsIsReportedAsAFailure(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{
		model: modelOpts{status: http.StatusInternalServerError},
	})
	seedTicket(t, s, "run_broken", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_broken"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body)
	}
	if got := pub.published(); len(got) != 0 {
		t.Errorf("published %v for a failed round: a broken run would never stop", got)
	}
}

// TestTheRetryBudgetOutlivesTheRunLock is a regression test for a run that was
// dead lettered without ever failing.
//
// QStash honours Retry-After and gives a message one delivery plus three
// retries. A crashed invocation holds its lock for the whole ttl, so if every
// retry lands inside that window, all four attempts meet a 409 and the message
// is dead lettered while the work is still sitting there untouched. That is
// what happened the first time this demo ran: three 409s, then FAILED, seven
// seconds before the lock would have expired.
//
// The invariant: the last retry has to arrive after the lock can no longer be
// held, at every deadline someone might set.
func TestTheRetryBudgetOutlivesTheRunLock(t *testing.T) {
	t.Parallel()

	for _, roundTimeout := range []time.Duration{
		time.Second, 2500 * time.Millisecond, 10 * time.Second, time.Minute, 15 * time.Minute,
	} {
		t.Run(roundTimeout.String(), func(t *testing.T) {
			t.Parallel()

			lockTTL := roundTimeout + lockMargin

			seconds, err := strconv.Atoi(retryAfter(lockTTL))
			if err != nil {
				t.Fatalf("Retry-After is not an integer number of seconds: %v", err)
			}
			if seconds < 1 {
				// a zero or negative Retry-After is ignored, which hands the
				// run back to the exponential backoff with no warning.
				t.Fatalf("Retry-After = %d, want at least 1", seconds)
			}

			budget := time.Duration(qstashRetries*seconds) * time.Second
			if budget < lockTTL {
				t.Errorf("the retry budget is %s and the lock lives %s: a crashed round would be dead lettered",
					budget, lockTTL)
			}
		})
	}
}

// TestADuplicateDeliveryIsRefused covers what at-least-once delivery does on
// its own. The second copy must not drive a second loop over the same run.
func TestADuplicateDeliveryIsRefused(t *testing.T) {
	t.Parallel()

	s, model, _ := newTestServer(t, serverOpts{})
	seedTicket(t, s, "run_locked", "i was charged twice for order A-1001")

	// held by an invocation that has not returned, which is what a duplicate
	// delivery arrives into.
	locked, err := s.store.TryLock(t.Context(), "run_locked", "someone-else", s.lockTTL)
	if err != nil || !locked {
		t.Fatalf("could not hold the lock for the test: locked=%v err=%v", locked, err)
	}

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_locked"))

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body)
	}
	// a 409 is not 2xx, so QStash delivers again. Retry-After picks the cadence
	// instead of waiting out the backoff for a run that is merely busy.
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Error("no Retry-After on the 409: the next delivery waits for the backoff")
	}
	if n := model.count(); n != 0 {
		t.Errorf("the model was called %d times while the run was locked, want 0", n)
	}
}

// TestASecondRoundReplaysInsteadOfRepeating is the engine seen from the
// outside: the second delivery for a finished run calls nothing.
func TestASecondRoundReplaysInsteadOfRepeating(t *testing.T) {
	t.Parallel()

	s, model, _ := newTestServer(t, serverOpts{})
	seedTicket(t, s, "run_twice", "i was charged twice for order A-1001")

	for i := range 2 {
		rec := httptest.NewRecorder()
		s.handleContinue(rec, signedContinue(t, "run_twice"))
		if rec.Code != http.StatusOK {
			t.Fatalf("delivery %d: status = %d, want 200: %s", i+1, rec.Code, rec.Body)
		}
	}

	if n := model.count(); n != 1 {
		t.Errorf("the model was called %d times for two deliveries of one run, want 1", n)
	}
}

// TestAnUnsignedContinueIsRejected is the security property. Without it, anyone
// who learns this url can drive refunds.
func TestAnUnsignedContinueIsRejected(t *testing.T) {
	t.Parallel()

	body := continueBody("run_attack")

	tests := []struct {
		why string
		req func(t *testing.T) *http.Request
	}{
		{
			why: "no signature at all",
			req: func(t *testing.T) *http.Request {
				return httptest.NewRequest(http.MethodPost, "/runs/continue", strings.NewReader(body))
			},
		},
		{
			why: "signed with a key that is neither the current nor the next one",
			req: func(t *testing.T) *http.Request {
				return signedRequest(t, "sig_not_ours", testContinueURL, body)
			},
		},
		{
			why: "signed for a different destination",
			req: func(t *testing.T) *http.Request {
				return signedRequest(t, testCurrentKey, "https://agent.example/runs/approve", body)
			},
		},
		{
			why: "a body changed after it was signed",
			req: func(t *testing.T) *http.Request {
				req := signedRequest(t, testCurrentKey, testContinueURL, body)
				req.Body = http.NoBody
				req.Body = httptest.NewRequest(http.MethodPost, "/",
					strings.NewReader(continueBody("run_someone_elses"))).Body
				return req
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Parallel()

			s, model, pub := newTestServer(t, serverOpts{})
			seedTicket(t, s, "run_attack", "i was charged twice for order A-1001")
			seedTicket(t, s, "run_someone_elses", "i was charged twice for order A-1001")

			rec := httptest.NewRecorder()
			s.handleContinue(rec, tt.req(t))

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body)
			}
			if n := model.count(); n != 0 {
				t.Errorf("the model was called %d times on a rejected request, want 0", n)
			}
			if got := pub.published(); len(got) != 0 {
				t.Errorf("published %v on a rejected request", got)
			}
		})
	}
}

// TestTheNextSigningKeyIsAccepted is what makes a key rotation survivable: for
// a while both keys are in use, and the receiver tries the second one.
func TestTheNextSigningKeyIsAccepted(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedTicket(t, s, "run_rotated", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedRequest(t, testNextKey, testContinueURL, continueBody("run_rotated")))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: a rotation would drop every message in flight: %s", rec.Code, rec.Body)
	}
}

func TestAContinueWithABadRunIDIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct{ why, body string }{
		{"no run id", `{}`},
		{"an empty run id", `{"run_id":""}`},
		{"a run id with a separator in it", `{"run_id":"run:42"}`},
		{"a body that is not json", `not json`},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Parallel()

			s, model, _ := newTestServer(t, serverOpts{})

			rec := httptest.NewRecorder()
			// signed, because an unsigned request never reaches the check.
			s.handleContinue(rec, signedRequest(t, testCurrentKey, testContinueURL, tt.body))

			// 489, not 400. QStash retries anything that is not 2xx, and a
			// malformed run id does not become well formed on the second
			// attempt: four deliveries and three backoffs to reach the dead
			// letter queue it was always going to.
			if rec.Code != 489 {
				t.Fatalf("status = %d, want 489: %s", rec.Code, rec.Body)
			}
			if got := rec.Header().Get("Upstash-NonRetryable-Error"); got != "true" {
				t.Errorf("Upstash-NonRetryable-Error = %q, want true: qstash will retry this", got)
			}
			if n := model.count(); n != 0 {
				t.Errorf("the model was called %d times, want 0", n)
			}
		})
	}
}

// TestAContinueForARunWithNoTicketFails is the case the ticket step exists for.
// A continue is only ever published for a run that POST /tickets created, so a
// run with no ticket is a bug and must not become an empty message to the model.
func TestAContinueForARunWithNoTicketFails(t *testing.T) {
	t.Parallel()

	s, model, pub := newTestServer(t, serverOpts{})
	// deliberately no seedTicket.

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_ghost"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body)
	}
	if got := decodeBody(t, rec)["error"]; !strings.Contains(got, "ticket") {
		t.Errorf("error = %q, does not say the ticket is missing", got)
	}
	if n := model.count(); n != 0 {
		t.Errorf("the model was called %d times with no ticket, want 0", n)
	}
	if got := pub.published(); len(got) != 0 {
		t.Errorf("published %v for a run that does not exist", got)
	}
}

// TestTheRunLockIsReleasedBeforeTheNextRoundIsPublished pins the ordering the
// 409 path depends on. Release after publishing and the next delivery arrives
// to a lock this invocation still holds, which turns ordinary progress into a
// conflict and a wait.
func TestTheRunLockIsReleasedBeforeTheNextRoundIsPublished(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{
		timeout: 100 * time.Millisecond,
		model:   modelOpts{delay: 5 * time.Second},
	})
	seedTicket(t, s, "run_unlocked", "i was charged twice for order A-1001")

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedContinue(t, "run_unlocked"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}

	// the next delivery would do exactly this.
	locked, err := s.store.TryLock(t.Context(), "run_unlocked", "the-next-round", s.lockTTL)
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}
	if !locked {
		t.Error("the run is still locked after the round returned: every continue would 409 until the ttl expired")
	}
}
