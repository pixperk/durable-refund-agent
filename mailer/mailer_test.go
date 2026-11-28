package mailer

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestServer(t *testing.T, opts Options) (*httptest.Server, *Mailer) {
	t.Helper()
	m := New(opts)
	srv := httptest.NewServer(m.Handler())
	t.Cleanup(srv.Close)
	return srv, m
}

// post sends one email. An empty key omits the header entirely, which is how
// the missing-key case is exercised.
func post(t *testing.T, srv *httptest.Server, key, to, subject, body string) (int, string) {
	t.Helper()

	payload := fmt.Sprintf(`{"to":%q,"subject":%q,"body":%q}`, to, subject, body)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/emails", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("sending: %v", err)
	}
	defer resp.Body.Close()

	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(out))
}

func countSends(t *testing.T, m *Mailer) int {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sends)
}

// TestSameKeyReplaysTheFirstEmail is the property send_email leans on.
func TestSameKeyReplaysTheFirstEmail(t *testing.T) {
	t.Parallel()

	srv, m := newTestServer(t, Options{})
	key := "email:run_42:tool-5-0"

	status, first := post(t, srv, key, "a@example.com", "About your refund", "hello")
	if status != http.StatusCreated {
		t.Fatalf("first send = %d, want 201: %s", status, first)
	}

	status, second := post(t, srv, key, "a@example.com", "About your refund", "hello")
	if status != http.StatusOK {
		t.Fatalf("second send = %d, want 200: %s", status, second)
	}
	if first != second {
		t.Errorf("the replay returned a different email:\n %s\n %s", first, second)
	}
	if n := countSends(t, m); n != 1 {
		t.Errorf("%d emails sent for one key, want 1", n)
	}
}

// TestADifferentPayloadUnderOneKeyIsAConflict is the error a retry cannot fix,
// and the reason the key alone is not enough to identify a request.
func TestADifferentPayloadUnderOneKeyIsAConflict(t *testing.T) {
	t.Parallel()

	srv, m := newTestServer(t, Options{})
	key := "email:run_42:tool-5-0"

	if status, body := post(t, srv, key, "a@example.com", "s", "hello"); status != http.StatusCreated {
		t.Fatalf("first send = %d: %s", status, body)
	}

	status, body := post(t, srv, key, "a@example.com", "s", "something else entirely")
	if status != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", status, body)
	}
	if !strings.Contains(body, "invalid_idempotent_request") {
		t.Errorf("body = %s, want the name resend uses", body)
	}
	if n := countSends(t, m); n != 1 {
		t.Errorf("%d emails sent, want 1: the conflicting send went out anyway", n)
	}
}

func TestDifferentKeysBothSend(t *testing.T) {
	t.Parallel()

	srv, m := newTestServer(t, Options{})

	for _, key := range []string{"email:run_42:tool-5-0", "email:run_42:tool-7-0"} {
		if status, body := post(t, srv, key, "a@example.com", "s", "hello"); status != http.StatusCreated {
			t.Fatalf("%s = %d: %s", key, status, body)
		}
	}
	if n := countSends(t, m); n != 2 {
		t.Errorf("%d emails for two keys, want 2", n)
	}
}

// TestAMissingKeyIsRefused is a deliberate divergence from resend, which treats
// the key as optional. Here a send with no key is a caller bug and should fail
// at once rather than become a duplicate three retries later.
func TestAMissingKeyIsRefused(t *testing.T) {
	t.Parallel()

	srv, m := newTestServer(t, Options{})

	status, body := post(t, srv, "", "a@example.com", "s", "hello")
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", status, body)
	}
	if n := countSends(t, m); n != 0 {
		t.Errorf("%d emails sent with no key, want 0", n)
	}
}

func TestAnOverlongKeyIsRefused(t *testing.T) {
	t.Parallel()

	srv, _ := newTestServer(t, Options{})

	status, body := post(t, srv, strings.Repeat("k", 257), "a@example.com", "s", "hello")
	if status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: %s", status, body)
	}
	if !strings.Contains(body, "invalid_idempotency_key") {
		t.Errorf("body = %s, want the name resend uses", body)
	}
}

// TestAnExpiredKeySendsAgain is the limit worth knowing about. Resend keeps
// keys for 24 hours and justonce keeps step results for seven days, so a retry
// in that gap sends a second email and nothing can prevent it.
func TestAnExpiredKeySendsAgain(t *testing.T) {
	t.Parallel()

	m := New(Options{KeyTTL: time.Hour})
	srv := httptest.NewServer(m.Handler())
	t.Cleanup(srv.Close)

	// a clock the test controls, so this needs no sleeping.
	now := time.Now()
	m.now = func() time.Time { return now }

	key := "email:run_42:tool-5-0"
	if status, body := post(t, srv, key, "a@example.com", "s", "hello"); status != http.StatusCreated {
		t.Fatalf("first send = %d: %s", status, body)
	}

	now = now.Add(2 * time.Hour)
	if status, body := post(t, srv, key, "a@example.com", "s", "hello"); status != http.StatusCreated {
		t.Fatalf("send after expiry = %d, want 201: %s", status, body)
	}
	if n := countSends(t, m); n != 2 {
		t.Errorf("%d emails, want 2: the key outlived its ttl", n)
	}
}

// TestIgnoreIdempotencySendsEveryTime stages the failure, so a demo can show
// what a mailer with no deduplication costs.
func TestIgnoreIdempotencySendsEveryTime(t *testing.T) {
	t.Parallel()

	srv, m := newTestServer(t, Options{IgnoreIdempotency: true})
	key := "email:run_42:tool-5-0"

	for range 2 {
		if status, body := post(t, srv, key, "a@example.com", "s", "hello"); status != http.StatusCreated {
			t.Fatalf("status = %d: %s", status, body)
		}
	}
	if n := countSends(t, m); n != 2 {
		t.Errorf("%d emails, want 2: the flag did not take effect", n)
	}
}

// TestConcurrentSendsWithOneKeySendOnce is the property the mutex is for. The
// lookup and the append are one critical section; split them and two requests
// with one key both miss.
func TestConcurrentSendsWithOneKeySendOnce(t *testing.T) {
	t.Parallel()

	srv, m := newTestServer(t, Options{})
	key := "email:run_42:tool-5-0"

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			post(t, srv, key, "a@example.com", "s", "hello")
		}()
	}
	wg.Wait()

	if n := countSends(t, m); n != 1 {
		t.Errorf("%d emails for one key under concurrency, want 1", n)
	}
}

func TestListReturnsWhatWasSent(t *testing.T) {
	t.Parallel()

	srv, _ := newTestServer(t, Options{})
	post(t, srv, "email:run_42:tool-5-0", "a@example.com", "About your refund", "hello")

	resp, err := srv.Client().Get(srv.URL + "/emails")
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	defer resp.Body.Close()

	var out []sent
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("%d emails listed, want 1", len(out))
	}
	if out[0].To != "a@example.com" || out[0].ID == "" {
		t.Errorf("listed %+v, want the email that was sent", out[0])
	}
}

func TestResetEmptiesTheMailboxAndTheIdempotencyIndex(t *testing.T) {
	srv, m := newTestServer(t, Options{})

	if code, _ := post(t, srv, "email:r1:tool-5-0", "a@example.com", "About your refund", "done"); code != http.StatusCreated {
		t.Fatalf("setup: send returned %d, want 201", code)
	}

	resp, err := srv.Client().Post(srv.URL+"/reset", "application/json", nil)
	if err != nil {
		t.Fatalf("resetting: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset returned %d, want 200", resp.StatusCode)
	}

	if n := countSends(t, m); n != 0 {
		t.Fatalf("%d emails survived the reset", n)
	}

	// the key index too: a key left behind would make the next send carrying
	// it answer "already sent" for a mailbox that is empty.
	code, _ := post(t, srv, "email:r1:tool-5-0", "a@example.com", "About your refund", "done")
	if code != http.StatusCreated {
		t.Errorf("reusing a key across a reset returned %d, want 201: the index survived", code)
	}
	if n := countSends(t, m); n != 1 {
		t.Errorf("%d emails after the resend, want 1", n)
	}
}
