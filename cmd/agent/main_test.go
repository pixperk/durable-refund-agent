package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pixperk/durable-refund-agent/agent"
	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/llm"
	"github.com/pixperk/durable-refund-agent/tools"
	"github.com/upstash/qstash-go"
)

// The signing keys and the destination are fixed for the whole suite. The
// destination matters as much as the keys: it is the sub claim, so a signature
// minted for one url does not verify against another.
const (
	testCurrentKey  = "sig_current_test_key"
	testNextKey     = "sig_next_test_key"
	testContinueURL = "https://agent.example/runs/continue"
)

// fakeModel answers chat completions and counts how many it was asked for.
//
// The count is the point of several tests: a replayed round must not call the
// model again, and nothing else proves it did not.
type fakeModel struct {
	url string

	mu   sync.Mutex
	hits int
}

type modelOpts struct {
	// content is the assistant's reply. No tool calls, so the agent finishes
	// in one turn, which keeps these tests about the handler.
	content string
	// status, when not 200, is returned instead of a completion.
	status int
	// delay stalls the reply. Longer than the server's timeout, it is how a
	// round is made to run out of time with no sleep in the test itself.
	delay time.Duration

	// rateLimit, when set, answers 429 and asks for this much of a wait, the
	// way a provider that has run out of tokens for the minute does.
	rateLimit time.Duration
}

func newFakeModel(t *testing.T, o modelOpts) *fakeModel {
	t.Helper()

	m := &fakeModel{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.hits++
		m.mu.Unlock()

		// drained even though nothing here reads it. net/http cannot tell an
		// unread body apart from a client that hung up, so until the body is
		// consumed r.Context() is never cancelled and a stalling handler
		// outlives the request by the whole delay.
		_, _ = io.Copy(io.Discard, r.Body)

		if o.delay > 0 {
			select {
			case <-time.After(o.delay):
			case <-r.Context().Done():
				// the caller gave up. returning now keeps the test as fast as
				// the deadline rather than as slow as the delay.
				return
			}
		}
		if o.rateLimit > 0 {
			// the header, not the message: the handler must not have to read
			// prose to learn how long to wait.
			w.Header().Set("Retry-After", strconv.Itoa(int(o.rateLimit.Seconds())))
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"Rate limit reached for model","code":"rate_limit_exceeded"}}`)
			return
		}
		if o.status != 0 && o.status != http.StatusOK {
			w.WriteHeader(o.status)
			_, _ = io.WriteString(w, `{"error":"the model is unavailable"}`)
			return
		}

		writeJSON(w, http.StatusOK, llm.ChatResponse{
			ID:    "cmpl_test",
			Model: "mock",
			Choices: []llm.Choice{{
				Message:      llm.Message{Role: llm.RoleAssistant, Content: o.content},
				FinishReason: "stop",
			}},
		})
	}))
	t.Cleanup(srv.Close)

	m.url = srv.URL
	return m
}

func (m *fakeModel) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hits
}

// fakePublisher records what would have been published, and how long each
// message was asked to wait.
type fakePublisher struct {
	mu       sync.Mutex
	runs     []string
	waits    []time.Duration
	timeouts []timeoutMessage
	err      error
}

func (f *fakePublisher) publishContinue(runID string, wait time.Duration) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil {
		return "", f.err
	}
	f.runs = append(f.runs, runID)
	f.waits = append(f.waits, wait)
	return "msg_" + runID, nil
}

func (f *fakePublisher) published() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.runs...)
}

// delays returns the wait asked for on each publish, in order.
func (f *fakePublisher) delays() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.waits...)
}

func (f *fakePublisher) publishTimeout(runID, event string, after time.Duration) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil {
		return "", f.err
	}
	f.timeouts = append(f.timeouts, timeoutMessage{RunID: runID, Event: event, After: after})
	return "msg_timeout_" + runID, nil
}

// scheduled returns the timers published, in order. The count is the
// interesting part: one suspension must not queue several rejections.
func (f *fakePublisher) scheduled() []timeoutMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]timeoutMessage(nil), f.timeouts...)
}

type timeoutMessage struct {
	RunID string
	Event string
	After time.Duration
}

type serverOpts struct {
	model modelOpts
	// timeout is the round deadline. It is short on purpose.
	timeout time.Duration
	// publishErr makes every publish fail.
	publishErr error
	// noQueue builds the stage 3 server, with no queue at all.
	noQueue bool
}

func newTestServer(t *testing.T, o serverOpts) (*server, *fakeModel, *fakePublisher) {
	t.Helper()

	if o.model.content == "" {
		o.model.content = "refunded the duplicate charge and emailed the customer."
	}
	if o.timeout == 0 {
		o.timeout = 2 * time.Second
	}

	model := newFakeModel(t, o.model)
	pub := &fakePublisher{err: o.publishErr}

	s := &server{
		// no tools: every test here is about the handler, and the tool loop has
		// its own suite in package agent.
		agent:   agent.New(llm.NewClient(model.url, "mock", ""), tools.New()),
		store:   justonce.NewMemoryStore(),
		timeout: o.timeout,
		lockTTL: o.timeout + 30*time.Second,
	}
	if !o.noQueue {
		s.queue = &queue{
			pub:         pub,
			receiver:    qstash.NewReceiver(testCurrentKey, testNextKey),
			continueURL: testContinueURL,
		}
	}
	return s, model, pub
}

// seedTicket records the ticket step the way POST /tickets does, so a continue
// has something to replay.
func seedTicket(t *testing.T, s *server, runID, message string) {
	t.Helper()

	engine := justonce.New(runID, s.store)
	if _, err := justonce.Step(context.Background(), engine, "ticket",
		func() (string, error) { return message, nil }); err != nil {
		t.Fatalf("seeding the ticket for %s: %v", runID, err)
	}
}

// continueBody is what the publisher sends: the run id and nothing else.
func continueBody(runID string) string {
	return fmt.Sprintf(`{"run_id":%q}`, runID)
}

// signedContinue is a delivery QStash would have made.
func signedContinue(t *testing.T, runID string) *http.Request {
	t.Helper()
	return signedRequest(t, testCurrentKey, testContinueURL, continueBody(runID))
}

func signedRequest(t *testing.T, key, url, body string) *http.Request {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/runs/continue", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Upstash-Signature", signQStash(t, key, url, body))
	return req
}

// signQStash mints the token QStash would send.
//
// Hand-rolled rather than borrowed from the sdk, because a test that signs with
// the same code that verifies proves only that the code agrees with itself. The
// claims are the contract: Upstash as the issuer, the destination url as the
// subject, and a sha256 of the exact body bytes.
func signQStash(t *testing.T, key, url, body string) string {
	t.Helper()

	sum := sha256.Sum256([]byte(body))
	now := time.Now()

	return signJWT(t, key, map[string]any{
		"iss":  "Upstash",
		"sub":  url,
		"iat":  now.Unix(),
		"nbf":  now.Add(-time.Minute).Unix(),
		"exp":  now.Add(time.Minute).Unix(),
		"body": base64.RawURLEncoding.EncodeToString(sum[:]),
	})
}

func signJWT(t *testing.T, key string, claims map[string]any) string {
	t.Helper()

	encode := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("encoding a jwt segment: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}

	signed := encode(map[string]string{"alg": "HS256", "typ": "JWT"}) + "." + encode(claims)

	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(signed))
	return signed + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// decodeBody reads a handler's json response.
func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]string {
	t.Helper()

	var out map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decoding the response: %v", err)
	}
	return out
}

// TestMain silences the handlers. They log on every path, and those lines are
// asserted on in package agent and package tools; here they are noise, and
// swapping the default logger per test would be a data race between parallel
// subtests.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}
