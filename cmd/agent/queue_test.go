package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/upstash/qstash-go"
)

// publishRecorder stands in for QStash itself, so the publish that matters can
// be inspected as what it is: one http request.
type publishRecorder struct {
	url    string
	status int

	gotPath    string
	gotBody    string
	gotAuth    string
	gotTimeout string
	gotMethod  string
}

func newPublishRecorder(t *testing.T, status int) *publishRecorder {
	t.Helper()

	rec := &publishRecorder{status: status}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)

		rec.gotMethod = r.Method
		rec.gotPath = r.URL.Path
		rec.gotBody = string(raw)
		rec.gotAuth = r.Header.Get("Authorization")
		rec.gotTimeout = r.Header.Get("Upstash-Timeout")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.status)
		if rec.status == http.StatusOK {
			_, _ = io.WriteString(w, `{"messageId":"msg_abc123"}`)
			return
		}
		_, _ = io.WriteString(w, `{"error":"invalid token"}`)
	}))
	t.Cleanup(srv.Close)

	rec.url = srv.URL
	return rec
}

// newTestPublisher points a real qstash.Client at the recorder.
//
// QSTASH_URL is set rather than passed, and that is not a shortcut: the sdk
// reads the variable itself and it wins over Options.Url, so a test that only
// passed the url could be talking to the real qstash on a developer's machine.
func newTestPublisher(t *testing.T, rec *publishRecorder, roundTimeout time.Duration) *runPublisher {
	t.Helper()

	t.Setenv("QSTASH_URL", rec.url)
	return &runPublisher{
		q: qstash.NewClientWith(qstash.Options{
			Token:  "test_token",
			Client: &http.Client{Timeout: publishTimeout},
		}),
		continueURL:  testContinueURL,
		roundTimeout: roundTimeout,
	}
}

func TestPublishContinueCarriesTheRunIDAndNothingElse(t *testing.T) {
	rec := newPublishRecorder(t, http.StatusOK)
	p := newTestPublisher(t, rec, 10*time.Second)

	messageID, err := p.publishContinue("run_42", 0)
	if err != nil {
		t.Fatalf("publishContinue: %v", err)
	}
	if messageID != "msg_abc123" {
		t.Errorf("messageID = %q, want the id qstash returned", messageID)
	}

	if rec.gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", rec.gotMethod)
	}
	if !strings.Contains(rec.gotPath, "/runs/continue") {
		t.Errorf("path = %q, does not name the destination", rec.gotPath)
	}
	if rec.gotAuth != "Bearer test_token" {
		t.Errorf("authorization = %q, want a bearer token", rec.gotAuth)
	}

	// the ticket text must not be in here. a message carrying it would be a
	// second copy of a value the store already owns, and stage 6 publishes a
	// continue from a handler that has never seen the ticket.
	var body map[string]any
	if err := json.Unmarshal([]byte(rec.gotBody), &body); err != nil {
		t.Fatalf("body %q is not json: %v", rec.gotBody, err)
	}
	if len(body) != 1 || body["run_id"] != "run_42" {
		t.Errorf("body = %v, want exactly a run_id", body)
	}
}

// TestPublishContinueBoundsTheRoundQStashWaitsFor is the second deadline. Left
// to the plan default, QStash would wait minutes for a round that gives up in
// seconds, and would retry one that is still working.
func TestPublishContinueBoundsTheRoundQStashWaitsFor(t *testing.T) {
	rec := newPublishRecorder(t, http.StatusOK)
	p := newTestPublisher(t, rec, 10*time.Second)

	if _, err := p.publishContinue("run_42", 0); err != nil {
		t.Fatalf("publishContinue: %v", err)
	}

	// the format is <value><unit>, not a go duration string: "10s" is accepted
	// and "10s0ms" is not.
	want := fmt.Sprintf("%ds", int((10*time.Second + publishSlack).Seconds()))
	if rec.gotTimeout != want {
		t.Errorf("Upstash-Timeout = %q, want %q", rec.gotTimeout, want)
	}
}

func TestPublishContinueReportsARejection(t *testing.T) {
	rec := newPublishRecorder(t, http.StatusUnauthorized)
	p := newTestPublisher(t, rec, 10*time.Second)

	messageID, err := p.publishContinue("run_42", 0)
	if err == nil {
		t.Fatalf("a rejected publish returned %q and no error", messageID)
	}
	// the run id is the one thing the log line needs and the sdk's error does
	// not have.
	if !strings.Contains(err.Error(), "run_42") {
		t.Errorf("error %q does not name the run that is now stopped", err)
	}
}

// TestQSTASHURLOverridesTheCodeIsTheTrap exists because it is a footgun worth a
// test: the sdk reads the variable before it looks at what it was passed.
func TestQSTASHURLOverridesTheCodeIsTheTrap(t *testing.T) {
	rec := newPublishRecorder(t, http.StatusOK)
	t.Setenv("QSTASH_URL", rec.url)

	p := &runPublisher{
		// a perfectly good production url, and it is ignored.
		q: qstash.NewClientWith(qstash.Options{
			Token: "test_token",
			Url:   "https://qstash.upstash.io",
		}),
		continueURL:  testContinueURL,
		roundTimeout: time.Second,
	}

	if _, err := p.publishContinue("run_42", 0); err != nil {
		t.Fatalf("publishContinue: %v", err)
	}
	if rec.gotBody == "" {
		t.Error("the environment did not override Options.Url: a stale .env would be harmless, and it is not")
	}
}

func TestOpenQueueIsOffWithoutAToken(t *testing.T) {
	t.Setenv("QSTASH_TOKEN", "")

	q, err := openQueue(10 * time.Second)
	if err != nil {
		t.Fatalf("openQueue: %v", err)
	}
	if q != nil {
		t.Error("a queue was built with no token: stage 3 would be unreachable")
	}
}

// TestOpenQueueRefusesHalfAConfiguration is the startup refusal. A token with
// no signing keys is a service that publishes messages it cannot verify, which
// is worse than one that does neither.
func TestOpenQueueRefusesHalfAConfiguration(t *testing.T) {
	t.Setenv("QSTASH_TOKEN", "test_token")
	t.Setenv("QSTASH_CURRENT_SIGNING_KEY", "")
	t.Setenv("QSTASH_NEXT_SIGNING_KEY", "")
	t.Setenv("PUBLIC_URL", "")

	_, err := openQueue(10 * time.Second)
	if err == nil {
		t.Fatal("openQueue accepted a token with no signing keys and no public url")
	}
	// every missing variable at once: one per restart is a slow loop against
	// anything that is not a laptop.
	for _, want := range []string{"QSTASH_CURRENT_SIGNING_KEY", "QSTASH_NEXT_SIGNING_KEY", "PUBLIC_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

func TestOpenQueueRefusesAPublicURLItCannotPublishTo(t *testing.T) {
	tests := []struct{ why, public string }{
		{"no scheme", "agent.example"},
		{"a scheme qstash cannot dial", "ftp://agent.example"},
		{"no host", "https://"},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Setenv("QSTASH_TOKEN", "test_token")
			t.Setenv("QSTASH_CURRENT_SIGNING_KEY", testCurrentKey)
			t.Setenv("QSTASH_NEXT_SIGNING_KEY", testNextKey)
			t.Setenv("PUBLIC_URL", tt.public)

			if _, err := openQueue(10 * time.Second); err == nil {
				t.Errorf("openQueue accepted PUBLIC_URL=%q", tt.public)
			}
		})
	}
}

// TestOpenQueueBuildsTheDestinationAndTheReceiver checks the pair that has to
// agree. The url published to is the url verified against, and a trailing slash
// in the environment would make them differ by one character.
func TestOpenQueueBuildsTheDestinationAndTheReceiver(t *testing.T) {
	t.Setenv("QSTASH_TOKEN", "test_token")
	t.Setenv("QSTASH_CURRENT_SIGNING_KEY", testCurrentKey)
	t.Setenv("QSTASH_NEXT_SIGNING_KEY", testNextKey)
	t.Setenv("PUBLIC_URL", "https://agent.example/")
	t.Setenv("QSTASH_URL", "")

	q, err := openQueue(10 * time.Second)
	if err != nil {
		t.Fatalf("openQueue: %v", err)
	}
	if q.continueURL != testContinueURL {
		t.Errorf("continueURL = %q, want %q", q.continueURL, testContinueURL)
	}

	body := continueBody("run_42")
	if err := q.receiver.Verify(qstash.VerifyOptions{
		Signature: signQStash(t, testCurrentKey, q.continueURL, body),
		Body:      body,
		Url:       q.continueURL,
	}); err != nil {
		t.Errorf("the receiver rejected a correctly signed message: %v", err)
	}
}

// TestVerifiedChecksTheExactBytes is why the body is read before anything
// decodes it. The signature covers these bytes and not an equivalent document,
// so re-encoding a decoded body would fail on formatting alone.
func TestVerifiedChecksTheExactBytes(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{})
	seedTicket(t, s, "run_spaced", "i was charged twice for order A-1001")

	// the same document, formatted the way nobody formats it.
	body := `{  "run_id"  :  "run_spaced"  }`

	rec := httptest.NewRecorder()
	s.handleContinue(rec, signedRequest(t, testCurrentKey, testContinueURL, body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
}

// TestATicketIsAcceptedAndHandedToTheQueue is the other half of the stage. The
// client gets an answer in milliseconds and the run has not started.
func TestATicketIsAcceptedAndHandedToTheQueue(t *testing.T) {
	t.Parallel()

	s, model, pub := newTestServer(t, serverOpts{})

	rec := httptest.NewRecorder()
	s.handleTicket(rec, postTicket("run_new", "i was charged twice for order A-1001"))

	// 202: accepted, not done. the answer comes back from whichever round
	// finishes the run.
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body)
	}
	if got := decodeBody(t, rec)["status"]; got != "accepted" {
		t.Errorf("status = %q, want accepted", got)
	}
	if n := model.count(); n != 0 {
		t.Errorf("the model was called %d times inside POST /tickets, want 0", n)
	}
	if got := pub.published(); len(got) != 1 || got[0] != "run_new" {
		t.Errorf("published %v, want one continue for run_new", got)
	}

	// the ticket text is in the store, which is the only reason a message
	// carrying a run id is enough.
	if got := storedTicket(t, s, "run_new"); got != "i was charged twice for order A-1001" {
		t.Errorf("stored ticket = %q, want the message that was posted", got)
	}
}

// TestASecondPostOfOneRunKeepsTheFirstTicket is what the memoized ticket buys:
// a run id names one piece of work, and the first description of it stands.
func TestASecondPostOfOneRunKeepsTheFirstTicket(t *testing.T) {
	t.Parallel()

	s, _, pub := newTestServer(t, serverOpts{})

	for _, message := range []string{"charged twice for A-1001", "actually, refund A-2002 as well"} {
		rec := httptest.NewRecorder()
		s.handleTicket(rec, postTicket("run_posted_twice", message))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body)
		}
	}

	if got := storedTicket(t, s, "run_posted_twice"); got != "charged twice for A-1001" {
		t.Errorf("stored ticket = %q, want the first message: a run in flight would change under it", got)
	}
	// both posts published, and that is correct: the second is a duplicate
	// delivery like any other, and the run lock is what makes it harmless.
	if got := pub.published(); len(got) != 2 {
		t.Errorf("published %v, want one continue per post", got)
	}
}

func TestATicketIsRefusedWhenTheQueueWillNotTakeIt(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServer(t, serverOpts{publishErr: fmt.Errorf("qstash is unreachable")})

	rec := httptest.NewRecorder()
	s.handleTicket(rec, postTicket("run_nopub", "i was charged twice for order A-1001"))

	// loud, because nothing has happened in the world yet: the client can post
	// the same run id again and the ticket step replays.
	if rec.Code < 500 {
		t.Fatalf("status = %d, want a 5xx: the run is not going to start: %s", rec.Code, rec.Body)
	}
}

// TestWithNoQueueATicketStillRunsInline keeps stage 3 alive. Every demo before
// this one has to work with no QStash account.
func TestWithNoQueueATicketStillRunsInline(t *testing.T) {
	t.Parallel()

	s, model, _ := newTestServer(t, serverOpts{noQueue: true})

	rec := httptest.NewRecorder()
	s.handleTicket(rec, postTicket("run_inline", "i was charged twice for order A-1001"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if got := decodeBody(t, rec)["answer"]; got == "" {
		t.Error("no answer in the response: the inline path is supposed to finish the run")
	}
	if n := model.count(); n != 1 {
		t.Errorf("the model was called %d times, want 1", n)
	}
}

func postTicket(runID, message string) *http.Request {
	body := fmt.Sprintf(`{"run_id":%q,"message":%q}`, runID, message)
	req := httptest.NewRequest(http.MethodPost, "/tickets", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func storedTicket(t *testing.T, s *server, runID string) string {
	t.Helper()

	raw, ok, err := s.store.Get(t.Context(), runID, "ticket")
	if err != nil {
		t.Fatalf("reading the ticket step: %v", err)
	}
	if !ok {
		t.Fatalf("run %s has no ticket step", runID)
	}

	var message string
	if err := json.Unmarshal(raw, &message); err != nil {
		t.Fatalf("the stored ticket is not a string: %v", err)
	}
	return message
}
