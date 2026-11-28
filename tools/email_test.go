package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// mailStub is the mailer seen from the tools side: it records what arrived and
// answers with whatever the test asked for.
type mailStub struct {
	mu     sync.Mutex
	hits   int
	keys   []string
	bodies []string
}

func (m *mailStub) seen() (hits int, keys, bodies []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hits, append([]string(nil), m.keys...), append([]string(nil), m.bodies...)
}

func newMailStub(t *testing.T, status int, body string) (*MailerClient, *mailStub) {
	t.Helper()

	s := &mailStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)

		s.mu.Lock()
		s.hits++
		s.keys = append(s.keys, r.Header.Get("Idempotency-Key"))
		s.bodies = append(s.bodies, string(raw))
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	return NewMailerClient(srv.URL, nil), s
}

func quietEmail(t *testing.T) Tool {
	t.Helper()
	m, _ := newMailStub(t, http.StatusCreated, `{"id":"em_1"}`)
	return SendEmail(slog.New(slog.NewTextHandler(io.Discard, nil)), m)
}

func TestSendEmailReportsItSent(t *testing.T) {
	t.Parallel()

	got, err := quietEmail(t).Run(stepCtx("run_42:tool-5-0"),
		json.RawMessage(`{"to":"customer@example.com","body":"we refunded the duplicate charge."}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(got, `"em_1"`) {
		t.Errorf("result = %q, want the mailer's response passed through", got)
	}
}

// TestSendEmailSendsTheStepKey is the fix. Two calls meaning one email carry
// one key, so the mailer can refuse to send the second.
func TestSendEmailSendsTheStepKey(t *testing.T) {
	t.Parallel()

	m, s := newMailStub(t, http.StatusCreated, `{"id":"em_1"}`)
	tl := SendEmail(slog.New(slog.NewTextHandler(io.Discard, nil)), m)
	args := json.RawMessage(`{"to":"customer@example.com","body":"hello"}`)

	for range 2 {
		if _, err := tl.Run(stepCtx("run_42:tool-5-0"), args); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}

	_, keys, _ := s.seen()
	if want := "email:run_42:tool-5-0"; keys[0] != want {
		t.Errorf("key = %q, want %q", keys[0], want)
	}
	if keys[0] != keys[1] {
		t.Errorf("two calls for one step sent %q then %q", keys[0], keys[1])
	}
}

func TestDifferentStepsSendDifferentEmailKeys(t *testing.T) {
	t.Parallel()

	m, s := newMailStub(t, http.StatusCreated, `{"id":"em_1"}`)
	tl := SendEmail(slog.New(slog.NewTextHandler(io.Discard, nil)), m)
	args := json.RawMessage(`{"to":"customer@example.com","body":"hello"}`)

	for _, step := range []string{"run_42:tool-5-0", "run_42:tool-7-0"} {
		if _, err := tl.Run(stepCtx(step), args); err != nil {
			t.Fatalf("Run %s: %v", step, err)
		}
	}

	_, keys, _ := s.seen()
	if keys[0] == keys[1] {
		t.Errorf("two steps both sent %q: the second mail would be swallowed", keys[0])
	}
}

// TestA200IsAReplayNotAFailure covers the case the whole mechanism is for: an
// earlier attempt sent this and died before the step was recorded, so the
// mailer hands back what it already sent.
func TestA200IsAReplayNotAFailure(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	m, _ := newMailStub(t, http.StatusOK, `{"id":"em_1"}`)
	tl := SendEmail(slog.New(slog.NewTextHandler(&buf, nil)), m)

	got, err := tl.Run(stepCtx("run_42:tool-5-0"),
		json.RawMessage(`{"to":"customer@example.com","body":"hello"}`))
	if err != nil {
		t.Fatalf("a replayed send was reported as an error: %v", err)
	}
	if !strings.Contains(got, `"em_1"`) {
		t.Errorf("result = %q, want the original email", got)
	}
	// the two cases have to be distinguishable in the log, or a duplicate and
	// a deduplicated retry look identical afterwards.
	if logged := buf.String(); !strings.Contains(logged, "replayed") {
		t.Errorf("a replay logged as a fresh send: %s", logged)
	}
}

// TestA409IsNotHandedToTheModel pins the error boundary. A key reused with a
// different payload is our bug, and the model cannot fix it by trying again.
func TestA409IsNotHandedToTheModel(t *testing.T) {
	t.Parallel()

	m, _ := newMailStub(t, http.StatusConflict, `{"name":"invalid_idempotent_request"}`)
	tl := SendEmail(slog.New(slog.NewTextHandler(io.Discard, nil)), m)

	got, err := tl.Run(stepCtx("run_42:tool-5-0"),
		json.RawMessage(`{"to":"customer@example.com","body":"hello"}`))
	if err == nil {
		t.Fatalf("a 409 came back as a result the model would read: %q", got)
	}
	if !strings.Contains(err.Error(), "run_42:tool-5-0") {
		t.Errorf("error %q does not name the step that failed", err)
	}
}

func TestSendEmailRefusesAContextWithNoStepKey(t *testing.T) {
	t.Parallel()

	m, s := newMailStub(t, http.StatusCreated, `{"id":"em_1"}`)
	tl := SendEmail(slog.New(slog.NewTextHandler(io.Discard, nil)), m)

	if _, err := tl.Run(context.Background(),
		json.RawMessage(`{"to":"customer@example.com","body":"hello"}`)); err == nil {
		t.Fatal("a send with no step key went out")
	}
	if hits, _, _ := s.seen(); hits != 0 {
		t.Errorf("mailer saw %d requests, want 0: the refusal came too late", hits)
	}
}

func TestSendEmailKeepsTheAddressOutOfTheLog(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	m, _ := newMailStub(t, http.StatusCreated, `{"id":"em_1"}`)
	tl := SendEmail(slog.New(slog.NewTextHandler(&buf, nil)), m)

	if _, err := tl.Run(stepCtx("run_42:tool-5-0"),
		json.RawMessage(`{"to":"customer@example.com","body":"hello"}`)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	logged := buf.String()
	// without a line per send, a duplicate email is invisible.
	if logged == "" {
		t.Fatal("nothing was logged, so a duplicate send could not be shown")
	}
	// the address is the only PII here, and logs outlive whatever wrote them.
	if strings.Contains(logged, "customer@example.com") {
		t.Errorf("the log contains the full address: %s", logged)
	}
	if !strings.Contains(logged, "example.com") {
		t.Errorf("the log does not record the domain: %s", logged)
	}
}

func TestSendEmailRefusesMissingFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args string
	}{
		{"no recipient", `{"body":"hello"}`},
		{"an empty recipient", `{"to":"","body":"hello"}`},
		{"no body", `{"to":"customer@example.com"}`},
		{"an empty body", `{"to":"customer@example.com","body":""}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := quietEmail(t).Run(stepCtx("run_42:tool-5-0"), json.RawMessage(tt.args))
			// both are the model dropping a required field, so both are
			// refusals it can fix by calling again.
			if err != nil {
				t.Fatalf("Run returned an error rather than a refusal: %v", err)
			}
			if !strings.Contains(got, `"error"`) {
				t.Errorf("result = %q, want a refusal the model can read", got)
			}
		})
	}
}

func TestSendEmailRejectsArgumentsItCannotDecode(t *testing.T) {
	t.Parallel()

	if _, err := quietEmail(t).Run(stepCtx("run_42:tool-5-0"),
		json.RawMessage(`"hello"`)); err == nil {
		t.Error("Run accepted arguments that are not an object")
	}
}

func TestSendEmailNeedsAMailerClient(t *testing.T) {
	t.Parallel()

	defer func() {
		if recover() == nil {
			t.Error("SendEmail accepted a nil MailerClient: every ticket would fail at the last step")
		}
	}()
	SendEmail(nil, nil)
}

func TestDomainOf(t *testing.T) {
	t.Parallel()

	tests := []struct{ in, want string }{
		{"customer@example.com", "example.com"},
		{"a@b.co.uk", "b.co.uk"},
		{"no-at-sign", "unknown"},
		{"trailing@", "unknown"},
		{"", "unknown"},
	}

	for _, tt := range tests {
		if got := domainOf(tt.in); got != tt.want {
			t.Errorf("domainOf(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
