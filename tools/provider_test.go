package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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

// newRefundStub is the stub for the refund tests.
//
// Every refund now begins with a surplus lookup, and that lookup is plumbing
// these tests do not assert on. It is answered and deliberately not recorded,
// so an index into the recorded calls still means "the nth refund" and the
// assertions below keep saying what they always said.
func newRefundStub(t *testing.T, status int, body string) (*ProviderClient, *provStub) {
	t.Helper()

	s := &provStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, ledgerJSON)
			return
		}

		raw, _ := io.ReadAll(r.Body)

		s.mu.Lock()
		s.hits++
		s.paths = append(s.paths, r.URL.Path)
		s.queries = append(s.queries, r.URL.Query().Get("order_id"))
		s.bodies = append(s.bodies, string(raw))
		s.keys = append(s.keys, r.Header.Get("Idempotency-Key"))
		s.mu.Unlock()

		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	return NewProviderClient(srv.URL, nil), s
}

// ordersWorth adds an order to the shared fixture, so a test can set up an
// order whose value makes a particular number of charges surplus.
func ordersWorth(t *testing.T, db *sql.DB, id string, paise int64) *sql.DB {
	t.Helper()

	if _, err := db.Exec(
		`INSERT INTO orders (id, user_email, item, amount_paise, status, created_at)
		 VALUES (?, 'customer@example.com', 'laptop stand', ?, 'paid', '2026-11-28T00:00:00Z')`,
		id, paise); err != nil {
		t.Fatalf("inserting order %s: %v", id, err)
	}
	return db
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

// stepCtx is what the agent's closure does before calling a tool: the step's
// identity rides on the context, because a tool has no idea which step it is.
func stepCtx(key string) context.Context { return WithStepKey(context.Background(), key) }

func TestIssueRefundSendsAnIdempotencyKey(t *testing.T) {
	t.Parallel()

	p, s := newRefundStub(t, http.StatusCreated, `{"id":"rf_1","kind":"refund","amount_paise":150000}`)

	if _, err := IssueRefund(p, newOrdersDB(t)).Run(stepCtx("run_42:tool-4-0"),
		json.RawMessage(`{"order_id":"4512","charge_id":"ch_2","amount_paise":150000}`)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// the provider rejects a refund with no key, so an absent header is not a
	// matter of taste: every refund would come back 400. the exact value is
	// pinned because it is the step, not the refund, and that is the whole fix.
	if got, want := s.key(0), "refund:run_42:tool-4-0"; got != want {
		t.Errorf("key = %q, want %q", got, want)
	}
}

// TestEveryRefundCallForOneStepSendsTheSameKey is the stage 0 bug, fixed.
//
// Until stage 3 the key was built inside the call with crypto/rand, so two
// calls meaning one refund looked like two refunds and the provider's
// deduplication could never fire. The key now comes from the step, which is
// the one thing identical on a retry and different everywhere else.
func TestEveryRefundCallForOneStepSendsTheSameKey(t *testing.T) {
	t.Parallel()

	p, s := newRefundStub(t, http.StatusCreated, `{"id":"rf_1"}`)
	tl := IssueRefund(p, newOrdersDB(t))

	// two separate Run calls for one step: what a retried run does after the
	// first attempt moved the money and failed to record it.
	for range 2 {
		if _, err := tl.Run(stepCtx("run_42:tool-4-0"),
			json.RawMessage(`{"order_id":"4512","charge_id":"ch_2","amount_paise":150000}`)); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}

	if a, b := s.key(0), s.key(1); a != b {
		t.Errorf("one step sent %q then %q: the provider sees two refunds", a, b)
	}
}

// TestDifferentStepsSendDifferentKeys is the other half of the contract, and
// the reason the key is not derived from the charge or the amount. Two
// legitimate partial refunds of one charge are two steps and must stay two
// refunds; keying on the work would silently swallow the second.
func TestDifferentStepsSendDifferentKeys(t *testing.T) {
	t.Parallel()

	p, s := newRefundStub(t, http.StatusCreated, `{"id":"rf_1"}`)
	tl := IssueRefund(p, newOrdersDB(t))

	// same charge, same amount, two steps of one run.
	for _, step := range []string{"run_42:tool-4-0", "run_42:tool-4-1"} {
		if _, err := tl.Run(stepCtx(step),
			json.RawMessage(`{"order_id":"4512","charge_id":"ch_2","amount_paise":75000}`)); err != nil {
			t.Fatalf("Run %s: %v", step, err)
		}
	}

	if a, b := s.key(0), s.key(1); a == b {
		t.Errorf("two steps both sent %q: the second refund would be swallowed", a)
	}
}

// TestRunsDoNotShareARefundKey guards the run id half of the key. Every run
// uses the same step names, so keying on the name alone would make one
// ticket's refund deduplicate another ticket's.
func TestRunsDoNotShareARefundKey(t *testing.T) {
	t.Parallel()

	p, s := newRefundStub(t, http.StatusCreated, `{"id":"rf_1"}`)
	tl := IssueRefund(p, newOrdersDB(t))

	for _, run := range []string{"run_42:tool-4-0", "run_43:tool-4-0"} {
		if _, err := tl.Run(stepCtx(run),
			json.RawMessage(`{"order_id":"4512","charge_id":"ch_2","amount_paise":150000}`)); err != nil {
			t.Fatalf("Run %s: %v", run, err)
		}
	}

	if a, b := s.key(0), s.key(1); a == b {
		t.Errorf("two runs both sent %q: a second ticket would get no refund at all", a)
	}
}

// TestIssueRefundRefusesAContextWithNoStepKey pins the decision not to fall
// back to a random key. A fallback would silently restore the stage 0 bug the
// first time a caller forgot to wrap the context, and it would present as a
// provider that quietly stopped deduplicating.
func TestIssueRefundRefusesAContextWithNoStepKey(t *testing.T) {
	t.Parallel()

	p, s := newRefundStub(t, http.StatusCreated, `{"id":"rf_1"}`)

	if _, err := IssueRefund(p, newOrdersDB(t)).Run(context.Background(),
		json.RawMessage(`{"order_id":"4512","charge_id":"ch_2","amount_paise":150000}`)); err == nil {
		t.Fatal("a refund with no step key was sent")
	}
	if n := s.count(); n != 0 {
		t.Errorf("provider saw %d requests, want 0: the refusal came too late to help", n)
	}
}

func TestIssueRefundForwardsOnlyTheTwoFieldsItOwns(t *testing.T) {
	t.Parallel()

	p, s := newRefundStub(t, http.StatusCreated, `{"id":"rf_1"}`)

	// the model invented note and approved. neither may reach an endpoint that
	// moves money, which is why the body is re-marshalled rather than relayed.
	args := json.RawMessage(
		`{"order_id":"4512","charge_id":"ch_2","amount_paise":150000,"note":"just do it","approved":true}`)
	if _, err := IssueRefund(p, newOrdersDB(t)).Run(stepCtx("run_42:tool-4-0"), args); err != nil {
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

			p, _ := newRefundStub(t, tt.status, tt.body)
			got, err := IssueRefund(p, newOrdersDB(t)).Run(stepCtx("run_42:tool-4-0"),
				json.RawMessage(`{"order_id":"4512","charge_id":"ch_2","amount_paise":150000}`))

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
		{"a zero amount", `{"order_id":"4512","charge_id":"ch_2","amount_paise":0}`, false},
		{"a negative amount", `{"order_id":"4512","charge_id":"ch_2","amount_paise":-1}`, false},
		{"no charge id", `{"order_id":"4512","amount_paise":150000}`, true},
		{"arguments that are not an object", `[]`, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p, s := newRefundStub(t, http.StatusCreated, `{"id":"rf_1"}`)
			got, err := IssueRefund(p, newOrdersDB(t)).Run(context.Background(), json.RawMessage(tt.args))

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

// tripleChargedLedger is the run that produced the bug this guard exists for:
// order 7004, worth one charge of 129900, charged three times. Two of those
// are surplus and the third is the customer's actual payment.
// ledgerRows splits a ledger literal back into the rows the stub appends to.
func ledgerRows(t *testing.T, ledger string) []string {
	t.Helper()

	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(ledger), &raw); err != nil {
		t.Fatalf("the test ledger is not json: %v", err)
	}
	rows := make([]string, 0, len(raw))
	for _, r := range raw {
		rows = append(rows, string(r))
	}
	return rows
}

// newSurplusStub serves a ledger that grows, the way the real one does: a
// refund that gets past the guard is appended, so the next call sees it. That
// is what makes the third attempt in the test below meet the same state the
// third attempt met in production.
func newSurplusStub(t *testing.T, entries []string) (*ProviderClient, *provStub) {
	t.Helper()

	s := &provStub{}
	var mu sync.Mutex
	ledger := append([]string(nil), entries...)
	next := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodGet {
			mu.Lock()
			body := "[" + strings.Join(ledger, ",") + "]"
			mu.Unlock()
			_, _ = io.WriteString(w, body)
			return
		}

		raw, _ := io.ReadAll(r.Body)

		var req struct {
			ChargeID    string `json:"charge_id"`
			AmountPaise int64  `json:"amount_paise"`
		}
		_ = json.Unmarshal(raw, &req)

		mu.Lock()
		next++
		id := fmt.Sprintf("rf_%d", next)
		// the key is recorded on the entry, as the real provider records it:
		// without it the caller cannot recognise its own earlier attempt.
		ledger = append(ledger, fmt.Sprintf(
			`{"id":%q,"kind":"refund","charge_id":%q,"amount_paise":%d,"idempotency_key":%q}`,
			id, req.ChargeID, req.AmountPaise, r.Header.Get("Idempotency-Key")))
		mu.Unlock()

		s.mu.Lock()
		s.hits++
		s.bodies = append(s.bodies, string(raw))
		s.mu.Unlock()

		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"kind":"refund"}`, id))
	}))
	t.Cleanup(srv.Close)

	return NewProviderClient(srv.URL, nil), s
}

// TestOnlyTheSurplusOnAnOrderIsRefundable is the bug, reproduced and stopped.
//
// A real run refunded every charge on an over-charged order: the customer kept
// the item and got all of the money back. Each refund was its own step with its
// own idempotency key, so the engine executed each exactly once and nothing
// below could tell that one of them was the payment itself.
//
// The amounts are chosen so the whole surplus stays under ApprovalThreshold,
// which keeps this about the surplus rule alone. The gate has its own tests.
func TestOnlyTheSurplusOnAnOrderIsRefundable(t *testing.T) {
	t.Parallel()

	// a desk mat worth 59900, charged four times: three duplicates, 179700 of
	// surplus, and the fourth charge is what the customer actually owes.
	p, s := newSurplusStub(t, []string{
		`{"id":"ch_8","kind":"charge","order_id":"8004","amount_paise":59900}`,
		`{"id":"ch_9","kind":"charge","order_id":"8004","amount_paise":59900}`,
		`{"id":"ch_10","kind":"charge","order_id":"8004","amount_paise":59900}`,
		`{"id":"ch_11","kind":"charge","order_id":"8004","amount_paise":59900}`,
	})
	tl := IssueRefund(p, ordersWorth(t, newOrdersDB(t), "8004", 59900))

	// exactly what the model asks for: one refund per charge, each a separate
	// step, with no rule of its own about how many are duplicates.
	var refused int
	for i, charge := range []string{"ch_8", "ch_9", "ch_10", "ch_11"} {
		args := fmt.Sprintf(`{"order_id":"8004","charge_id":%q,"amount_paise":59900}`, charge)

		got, err := tl.Run(stepCtx(fmt.Sprintf("run_1:tool-%d-0", i)), json.RawMessage(args))
		if err != nil {
			t.Fatalf("refunding %s: %v", charge, err)
		}
		if strings.Contains(got, `"error"`) {
			refused++
		}
	}

	if refused != 1 {
		t.Errorf("%d of the four refunds were refused, want exactly 1", refused)
	}
	// the number that matters: the customer paid for one desk mat and keeps
	// the money for one desk mat.
	if n := s.count(); n != 3 {
		t.Errorf("%d refunds reached the provider, want 3: the order is worth one of the four charges", n)
	}
}

// TestTheApprovalGateCountsTheOrdersTotal is the bypass that a live run walked
// through without trying.
//
// The policy says a refund above ApprovalThreshold needs a human. Measured per
// request that is not a threshold: an order charged three times at 129900 is
// refunded in three requests, every one of them under the limit, and 389700
// moves with nothing pausing. The model was not evading anything — splitting
// the work by charge is the obvious way to do it.
func TestTheApprovalGateCountsTheOrdersTotal(t *testing.T) {
	t.Parallel()

	p, s := newSurplusStub(t, []string{
		`{"id":"ch_4","kind":"charge","order_id":"8003","amount_paise":129900}`,
		`{"id":"ch_5","kind":"charge","order_id":"8003","amount_paise":129900}`,
		`{"id":"ch_6","kind":"charge","order_id":"8003","amount_paise":129900}`,
	})
	tl := IssueRefund(p, ordersWorth(t, newOrdersDB(t), "8003", 129900))

	var refusals []string
	for i, charge := range []string{"ch_5", "ch_6"} {
		args := fmt.Sprintf(`{"order_id":"8003","charge_id":%q,"amount_paise":129900}`, charge)

		got, err := tl.Run(stepCtx(fmt.Sprintf("run_1:tool-%d-0", i)), json.RawMessage(args))
		if err != nil {
			t.Fatalf("refunding %s: %v", charge, err)
		}
		if strings.Contains(got, `"error"`) {
			refusals = append(refusals, got)
		}
	}

	// the first is 129900, under the line. the second would take the order to
	// 259800, over it, and is held however it is split.
	if len(refusals) != 1 {
		t.Fatalf("%d of the two refunds were held for approval, want 1", len(refusals))
	}
	if !strings.Contains(refusals[0], "259800") {
		t.Errorf("the refusal %q does not say what the total would be", refusals[0])
	}
	if !strings.Contains(refusals[0], "approval") {
		t.Errorf("the refusal %q does not say a human is needed", refusals[0])
	}
	if n := s.count(); n != 1 {
		t.Errorf("%d refunds reached the provider, want 1", n)
	}
}

// TestSplittingARefundDoesNotEvadeTheGate is the same rule against the obvious
// workaround: many small refunds rather than one large one.
func TestSplittingARefundDoesNotEvadeTheGate(t *testing.T) {
	t.Parallel()

	p, s := newSurplusStub(t, []string{
		`{"id":"ch_1","kind":"charge","order_id":"8003","amount_paise":500000}`,
		`{"id":"ch_2","kind":"charge","order_id":"8003","amount_paise":500000}`,
	})
	tl := IssueRefund(p, ordersWorth(t, newOrdersDB(t), "8003", 500000))

	// five refunds of 100000 against a surplus of 500000: every one of them
	// comfortably under a 200000 limit.
	var reached int
	for i := range 5 {
		args := `{"order_id":"8003","charge_id":"ch_2","amount_paise":100000}`

		got, err := tl.Run(stepCtx(fmt.Sprintf("run_1:tool-%d-0", i)), json.RawMessage(args))
		if err != nil {
			t.Fatalf("refund %d: %v", i, err)
		}
		if !strings.Contains(got, `"error"`) {
			reached++
		}
	}

	// two get through and take the total to 200000; the third would cross it.
	if n := s.count(); n != 2 {
		t.Errorf("%d refunds reached the provider, want 2: splitting walked through the gate", n)
	}
	if reached != 2 {
		t.Errorf("%d refunds were allowed, want 2", reached)
	}
}

// TestTheGateAndThePolicyShareOneNumber is a guard against the drift that
// makes this kind of rule useless: prose saying one limit while the code
// enforces another, invisible until a refund that should have paused does not.
func TestTheGateAndThePolicyShareOneNumber(t *testing.T) {
	t.Parallel()

	if !strings.Contains(Policy, fmt.Sprint(ApprovalThreshold)) {
		t.Errorf("the policy the model reads does not mention %d:\n%s", ApprovalThreshold, Policy)
	}
}

// TestARefundBeyondTheSurplusIsRefused is the same rule stated against a
// ledger that already carries the refunds, which is what the provider actually
// returns by the time the third call is made.
func TestARefundBeyondTheSurplusIsRefused(t *testing.T) {
	t.Parallel()

	// two of the three charges have already been refunded, so nothing is left.
	ledger := `[{"id":"ch_5","kind":"charge","order_id":"7004","amount_paise":129900},` +
		`{"id":"ch_6","kind":"charge","order_id":"7004","amount_paise":129900},` +
		`{"id":"ch_7","kind":"charge","order_id":"7004","amount_paise":129900},` +
		`{"id":"rf_2","kind":"refund","order_id":"7004","charge_id":"ch_5","amount_paise":129900},` +
		`{"id":"rf_3","kind":"refund","order_id":"7004","charge_id":"ch_6","amount_paise":129900}]`

	p, s := newSurplusStub(t, ledgerRows(t, ledger))
	tl := IssueRefund(p, ordersWorth(t, newOrdersDB(t), "7004", 129900))

	got, err := tl.Run(stepCtx("run_1:tool-3-0"),
		json.RawMessage(`{"order_id":"7004","charge_id":"ch_7","amount_paise":129900}`))
	if err != nil {
		t.Fatalf("Run returned an error rather than a refusal: %v", err)
	}
	if !strings.Contains(got, `"error"`) {
		t.Fatalf("the third refund was allowed: %s", got)
	}
	// the refusal carries the arithmetic, so the model can see why rather than
	// trying the same thing with a different charge.
	for _, want := range []string{"389700", "129900", "259800"} {
		if !strings.Contains(got, want) {
			t.Errorf("refusal %q does not mention %s", got, want)
		}
	}
	if n := s.count(); n != 0 {
		t.Errorf("provider saw %d refunds, want 0: the refusal came too late", n)
	}
}

// TestAPartialRefundWithinTheSurplusIsAllowed guards against the guard being
// too strict. Two legitimate partial refunds of one duplicate are still two
// refunds, and the rule is about the total, not the count.
func TestAPartialRefundWithinTheSurplusIsAllowed(t *testing.T) {
	t.Parallel()

	ledger := `[{"id":"ch_1","kind":"charge","order_id":"4512","amount_paise":150000},` +
		`{"id":"ch_2","kind":"charge","order_id":"4512","amount_paise":150000},` +
		`{"id":"rf_1","kind":"refund","order_id":"4512","charge_id":"ch_2","amount_paise":50000}]`

	p, s := newSurplusStub(t, ledgerRows(t, ledger))
	tl := IssueRefund(p, newOrdersDB(t))

	got, err := tl.Run(stepCtx("run_1:tool-4-1"),
		json.RawMessage(`{"order_id":"4512","charge_id":"ch_2","amount_paise":100000}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(got, `"error"`) {
		t.Fatalf("the rest of a surplus was refused: %s", got)
	}
	if n := s.count(); n != 1 {
		t.Errorf("provider saw %d refunds, want 1", n)
	}
}

// TestARepeatOfOurOwnRefundIsLetThrough is the interaction that would
// otherwise turn this guard into a money bug of its own.
//
// A refund can land and the step never be recorded, and the retry carries the
// same idempotency key. If the guard counted that refund and refused the
// retry, the money would have moved and the run would believe it had not. It
// is let through because the provider holds the key and answers with the
// original, and because a charge can never be refunded past what it was
// charged, so a repeat that is not a replay is stopped there instead.
func TestARepeatOfOurOwnRefundIsLetThrough(t *testing.T) {
	t.Parallel()

	// the whole surplus is already refunded, and it was refunded against the
	// very charge and amount being asked for again.
	ledger := `[{"id":"ch_1","kind":"charge","order_id":"4512","amount_paise":150000},` +
		`{"id":"ch_2","kind":"charge","order_id":"4512","amount_paise":150000},` +
		`{"id":"rf_1","kind":"refund","order_id":"4512","charge_id":"ch_2","amount_paise":150000,"idempotency_key":"refund:run_1:tool-4-0"}]`

	p, s := newSurplusStub(t, ledgerRows(t, ledger))
	tl := IssueRefund(p, newOrdersDB(t))

	got, err := tl.Run(stepCtx("run_1:tool-4-0"),
		json.RawMessage(`{"order_id":"4512","charge_id":"ch_2","amount_paise":150000}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(got, `"error"`) {
		t.Fatalf("a retry of our own refund was refused: the money moved and the run thinks it did not: %s", got)
	}
	if n := s.count(); n != 1 {
		t.Errorf("provider saw %d refunds, want 1: the retry never reached the idempotency key", n)
	}
}

func TestARefundIsRefusedWhenTheOrderOrChargeDoesNotMatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		why, args, mentions string
	}{
		{
			why:      "an order that does not exist",
			args:     `{"order_id":"9999","charge_id":"ch_2","amount_paise":150000}`,
			mentions: "9999",
		},
		{
			why:      "a charge that is not on the order",
			args:     `{"order_id":"4512","charge_id":"ch_99","amount_paise":150000}`,
			mentions: "ch_99",
		},
		{
			why:      "no order id at all, so the surplus cannot be worked out",
			args:     `{"charge_id":"ch_2","amount_paise":150000}`,
			mentions: "order_id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Parallel()

			p, s := newSurplusStub(t, ledgerRows(t, ledgerJSON))
			got, err := IssueRefund(p, newOrdersDB(t)).Run(stepCtx("run_1:tool-4-0"), json.RawMessage(tt.args))

			if err != nil {
				t.Fatalf("Run returned an error rather than a refusal: %v", err)
			}
			if !strings.Contains(got, `"error"`) {
				t.Fatalf("result = %q, want a refusal", got)
			}
			if !strings.Contains(got, tt.mentions) {
				t.Errorf("refusal %q does not mention %q", got, tt.mentions)
			}
			if n := s.count(); n != 0 {
				t.Errorf("provider saw %d refunds, want 0", n)
			}
		})
	}
}

// TestAnApprovedRefundIsNotRefusedAgain is the bug a live run found, pinned.
//
// The threshold is enforced twice: the agent asks before the work and suspends
// the run, and this tool asks again before the request. A person approved a
// 5000000 paise refund, the run resumed, and the tool refused it anyway
// because it had never heard of the decision. The run reported done, the
// inspector reported approved, and the money stayed where it was.
func TestAnApprovedRefundIsNotRefusedAgain(t *testing.T) {
	t.Parallel()

	// an order worth 5000000 charged twice: 5000000 of surplus, far above the
	// threshold, so the agent would have suspended on it.
	p, s := newSurplusStub(t, []string{
		`{"id":"ch_3","kind":"charge","order_id":"9102","amount_paise":5000000}`,
		`{"id":"ch_4","kind":"charge","order_id":"9102","amount_paise":5000000}`,
	})
	tl := IssueRefund(p, ordersWorth(t, newOrdersDB(t), "9102", 5000000))
	args := json.RawMessage(`{"order_id":"9102","charge_id":"ch_4","amount_paise":5000000}`)

	// without the decision, it is held.
	held, err := tl.Run(stepCtx("run_1:tool-9-0"), args)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(held, `"error"`) {
		t.Fatalf("a refund over the threshold was issued with nobody's approval: %s", held)
	}
	if n := s.count(); n != 0 {
		t.Fatalf("%d refunds reached the provider before anyone approved", n)
	}

	// with it, it goes through.
	ctx := WithApproval(stepCtx("run_1:tool-9-0"), "yash")
	got, err := tl.Run(ctx, args)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(got, `"error"`) {
		t.Fatalf("a refund a person approved was refused anyway: %s", got)
	}
	if n := s.count(); n != 1 {
		t.Errorf("%d refunds reached the provider, want 1", n)
	}
}

// TestAnApprovalCannotAuthoriseMoneyThatIsNotOwed is the boundary of what a
// person may decide. The threshold limits the agent's authority and a human
// has more of it; the surplus is arithmetic and nobody has authority over it.
func TestAnApprovalCannotAuthoriseMoneyThatIsNotOwed(t *testing.T) {
	t.Parallel()

	// charged once for what it is worth: nothing is surplus.
	p, s := newSurplusStub(t, []string{
		`{"id":"ch_1","kind":"charge","order_id":"9104","amount_paise":5000000}`,
	})
	tl := IssueRefund(p, ordersWorth(t, newOrdersDB(t), "9104", 5000000))

	ctx := WithApproval(stepCtx("run_1:tool-9-0"), "yash")
	got, err := tl.Run(ctx, json.RawMessage(`{"order_id":"9104","charge_id":"ch_1","amount_paise":5000000}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(got, `"error"`) {
		t.Fatalf("an approval was allowed to refund money the customer never overpaid: %s", got)
	}
	if n := s.count(); n != 0 {
		t.Errorf("%d refunds reached the provider, want 0", n)
	}
}
