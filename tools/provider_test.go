package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const ledgerJSON = `[{"id":"ch_1","kind":"charge","amount_paise":150000},` +
	`{"id":"ch_2","kind":"charge","amount_paise":150000}]`

// provStub records what the provider saw. A socket carries no happens-before,
// so every field is read back through a lock even though the tests only look
// after Run has returned.
type provStub struct {
	mu      sync.Mutex
	hits    int
	paths   []string
	queries []string
	bodies  []string
	keys    []string
}

func (s *provStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

func (s *provStub) at(i int, f func(*provStub) []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	xs := f(s)
	if i >= len(xs) {
		return ""
	}
	return xs[i]
}

func (s *provStub) path(i int) string { return s.at(i, func(s *provStub) []string { return s.paths }) }
func (s *provStub) query(i int) string {
	return s.at(i, func(s *provStub) []string { return s.queries })
}
func (s *provStub) body(i int) string { return s.at(i, func(s *provStub) []string { return s.bodies }) }
func (s *provStub) key(i int) string  { return s.at(i, func(s *provStub) []string { return s.keys }) }

func newProvStub(t *testing.T, status int, body string) (*ProviderClient, *provStub) {
	t.Helper()

	s := &provStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)

		s.mu.Lock()
		s.hits++
		s.paths = append(s.paths, r.URL.Path)
		s.queries = append(s.queries, r.URL.Query().Get("order_id"))
		s.bodies = append(s.bodies, string(raw))
		s.keys = append(s.keys, r.Header.Get("Idempotency-Key"))
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	return NewProviderClient(srv.URL, nil), s
}

func mustArgs(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshalling arguments: %v", err)
	}
	return b
}

func TestListChargesPassesTheProviderBytesThrough(t *testing.T) {
	t.Parallel()

	// with a trailing newline, as a json encoder writes it.
	p, s := newProvStub(t, http.StatusOK, ledgerJSON+"\n")

	got, err := ListCharges(p).Run(context.Background(), json.RawMessage(`{"order_id":"4512"}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// cmd/mockllm decodes this result to find the duplicate charge, so the
	// shape is load-bearing well outside this package.
	if got != ledgerJSON {
		t.Errorf("result was reshaped:\n got %s\nwant %s", got, ledgerJSON)
	}
	if gotPath := s.path(0); gotPath != "/charges" {
		t.Errorf("path = %q, want /charges", gotPath)
	}
}

func TestListChargesEscapesAnOrderIDFromTheModel(t *testing.T) {
	t.Parallel()

	p, s := newProvStub(t, http.StatusOK, `[]`)

	// a model can produce anything. unescaped, the ampersand starts a second
	// query parameter and the space makes the request line invalid.
	const nasty = `4512&ignore_idempotency=true x`
	if _, err := ListCharges(p).Run(context.Background(),
		mustArgs(t, map[string]any{"order_id": nasty})); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := s.query(0); got != nasty {
		t.Errorf("provider saw order_id %q, want %q", got, nasty)
	}
}

func TestListChargesTreatsAnyNon200AsBroken(t *testing.T) {
	t.Parallel()

	// this tool has no refusals worth passing back: the model cannot fix a
	// ledger it cannot read.
	for _, status := range []int{
		http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusInternalServerError,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			p, _ := newProvStub(t, status, `{"error":"nope"}`)
			_, err := ListCharges(p).Run(context.Background(), json.RawMessage(`{"order_id":"4512"}`))
			if err == nil {
				t.Errorf("Run accepted status %d", status)
			}
		})
	}
}

func TestListChargesRejectsArgumentsItCannotUse(t *testing.T) {
	t.Parallel()

	for _, args := range []string{`{}`, `{"order_id":""}`, `{"order_id":4512}`, `[]`} {
		t.Run(args, func(t *testing.T) {
			t.Parallel()

			p, s := newProvStub(t, http.StatusOK, `[]`)
			if _, err := ListCharges(p).Run(context.Background(), json.RawMessage(args)); err == nil {
				t.Errorf("Run accepted %s", args)
			}
			if n := s.count(); n != 0 {
				t.Errorf("provider saw %d requests, want 0", n)
			}
		})
	}
}

func TestIssueRefundSendsAnIdempotencyKey(t *testing.T) {
	t.Parallel()

	p, s := newProvStub(t, http.StatusCreated, `{"id":"rf_1","kind":"refund","amount_paise":150000}`)

	if _, err := IssueRefund(p).Run(context.Background(),
		json.RawMessage(`{"charge_id":"ch_2","amount_paise":150000}`)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// the provider rejects a refund with no key, so an absent header is not a
	// matter of taste: every refund would come back 400.
	key := s.key(0)
	if key == "" {
		t.Fatal("no Idempotency-Key was sent")
	}
	if !strings.HasPrefix(key, "refund:") {
		t.Errorf("key = %q, want a refund: prefix", key)
	}
}

func TestEveryRefundCallSendsADifferentKey(t *testing.T) {
	t.Parallel()

	// the stage 0 bug, pinned on purpose. the key is made inside the call, so
	// two calls meaning one refund look like two refunds to the provider.
	// stage 3 derives it from the step instead, and this test is the one that
	// has to change when it does.
	p, s := newProvStub(t, http.StatusCreated, `{"id":"rf_1"}`)
	tl := IssueRefund(p)

	for range 2 {
		if _, err := tl.Run(context.Background(),
			json.RawMessage(`{"charge_id":"ch_2","amount_paise":150000}`)); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}

	if a, b := s.key(0), s.key(1); a == b {
		t.Errorf("both calls sent %q, so the stage 0 double refund no longer reproduces", a)
	}
}

func TestIssueRefundForwardsOnlyTheTwoFieldsItOwns(t *testing.T) {
	t.Parallel()

	p, s := newProvStub(t, http.StatusCreated, `{"id":"rf_1"}`)

	// the model invented note and approved. neither may reach an endpoint that
	// moves money, which is why the body is re-marshalled rather than relayed.
	args := json.RawMessage(
		`{"charge_id":"ch_2","amount_paise":150000,"note":"just do it","approved":true}`)
	if _, err := IssueRefund(p).Run(context.Background(), args); err != nil {
		t.Fatalf("Run: %v", err)
	}

	var sent map[string]any
	if err := json.Unmarshal([]byte(s.body(0)), &sent); err != nil {
		t.Fatalf("provider received a body it could not parse: %v", err)
	}
	if len(sent) != 2 {
		t.Fatalf("provider received %d fields, want 2: %s", len(sent), s.body(0))
	}
	if sent["charge_id"] != "ch_2" {
		t.Errorf("charge_id = %v, want ch_2", sent["charge_id"])
	}
}

func TestIssueRefundStatusHandling(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   int
		body     string
		wantErr  bool
		wantPass string
	}{
		{"201 is a refund that was created", http.StatusCreated, `{"id":"rf_1"}`, false, `{"id":"rf_1"}`},
		{"200 is the same key replayed", http.StatusOK, `{"id":"rf_1"}`, false, `{"id":"rf_1"}`},
		{
			"404 unknown charge is the model's mistake",
			http.StatusNotFound, `provider: unknown charge`, false, `provider: unknown charge`,
		},
		{
			"422 over the refundable limit is the model's mistake",
			http.StatusUnprocessableEntity, `provider: amount exceeds refundable`, false,
			`provider: amount exceeds refundable`,
		},
		// a 400 means our request was malformed, which the model cannot fix by
		// reading the body. letting it through is what hid a missing header.
		{"400 is our bug", http.StatusBadRequest, `missing Idempotency-Key`, true, ""},
		{"500 is a broken provider", http.StatusInternalServerError, `boom`, true, ""},
		{"503 is a broken provider", http.StatusServiceUnavailable, ``, true, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p, _ := newProvStub(t, tt.status, tt.body)
			got, err := IssueRefund(p).Run(context.Background(),
				json.RawMessage(`{"charge_id":"ch_2","amount_paise":150000}`))

			if (err != nil) != tt.wantErr {
				t.Fatalf("Run error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if !strings.Contains(err.Error(), "ch_2") {
					t.Errorf("error %q does not name the charge that failed", err)
				}
				return
			}
			if got != tt.wantPass {
				t.Errorf("result = %q, want %q", got, tt.wantPass)
			}
		})
	}
}

func TestIssueRefundRefusesBeforeSpendingACall(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    string
		wantErr bool
	}{
		// a zero amount is usually the model dropping the field, so it gets a
		// refusal it can act on rather than a dead run.
		{"a zero amount", `{"charge_id":"ch_2","amount_paise":0}`, false},
		{"a negative amount", `{"charge_id":"ch_2","amount_paise":-1}`, false},
		{"no charge id", `{"amount_paise":150000}`, true},
		{"arguments that are not an object", `[]`, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p, s := newProvStub(t, http.StatusCreated, `{"id":"rf_1"}`)
			got, err := IssueRefund(p).Run(context.Background(), json.RawMessage(tt.args))

			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && !strings.Contains(got, `"error"`) {
				t.Errorf("result = %q, want a refusal the model can read", got)
			}
			// a refund that was never going to be valid must not reach the
			// provider, create a ledger entry, or burn an idempotency key.
			if n := s.count(); n != 0 {
				t.Errorf("provider saw %d requests, want 0", n)
			}
		})
	}
}

func TestProviderClientTrimsATrailingSlash(t *testing.T) {
	t.Parallel()

	p := NewProviderClient("http://127.0.0.1:1/", nil)
	if strings.HasSuffix(p.BaseURL, "/") {
		t.Errorf("BaseURL = %q, want no trailing slash", p.BaseURL)
	}
	// deliberately no Timeout: the deadline rides on the context, so a slow
	// provider surfaces as a deadline rather than as a client error.
	if p.HTTP == nil {
		t.Fatal("NewProviderClient left HTTP nil")
	}
	if p.HTTP.Timeout != 0 {
		t.Errorf("HTTP.Timeout = %s, want 0", p.HTTP.Timeout)
	}
}
