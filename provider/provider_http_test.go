package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	testOrder  = "4512"
	testAmount = int64(150000) // ₹1500, the seed default
)

// newSeededProvider holds the order #4512 case: one order, charged twice.
func newSeededProvider(t *testing.T, opts Options) *Provider {
	t.Helper()
	p := New(opts)
	p.recordCharge(testOrder, testAmount) // ch_1
	p.recordCharge(testOrder, testAmount) // ch_2
	return p
}

func newTestServer(t *testing.T, p *Provider) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(p.Handler())
	t.Cleanup(srv.Close)
	return srv
}

// postRefund sends one refund request. an empty key omits the header entirely,
// which is how the missing-key case is exercised.
func postRefund(t *testing.T, srv *httptest.Server, key, chargeID string, paise int64) (*http.Response, entry) {
	t.Helper()

	body := fmt.Sprintf(`{"charge_id":%q,"amount_paise":%d}`, chargeID, paise)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/refunds", strings.NewReader(body))
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("posting refund: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })

	var e entry
	if resp.StatusCode < 300 {
		if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
			t.Fatalf("decoding refund: %v", err)
		}
	}
	return resp, e
}

func countRefunds(t *testing.T, p *Provider) int {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()

	n := 0
	for _, e := range p.entries {
		if e.Kind == kindRefund {
			n++
		}
	}
	return n
}

func TestSameKeyReplaysTheFirstRefund(t *testing.T) {
	t.Parallel()
	p := newSeededProvider(t, Options{})

	first, created, err := p.recordRefund("refund:run_42:ch_2", "ch_2", testAmount)
	if err != nil {
		t.Fatalf("first refund: %v", err)
	}
	if !created {
		t.Fatal("first refund reported itself as a replay")
	}

	second, created, err := p.recordRefund("refund:run_42:ch_2", "ch_2", testAmount)
	if err != nil {
		t.Fatalf("second refund: %v", err)
	}
	if created {
		t.Error("the second call created a refund: the key was not consulted")
	}
	if second.ID != first.ID {
		t.Errorf("replay returned %q, want the original %q", second.ID, first.ID)
	}
	if n := countRefunds(t, p); n != 1 {
		t.Errorf("ledger holds %d refunds, want 1", n)
	}
}

// the test the mutex exists for. if the critical section covered only the
// append and not the lookup, several callers would miss the key together and
// every one of them would create a refund.
func TestConcurrentRefundsOnOneKeyCreateOneRefund(t *testing.T) {
	t.Parallel()
	p := newSeededProvider(t, Options{})

	const callers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ids     []string
		creates int
	)
	start := make(chan struct{})

	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // released together, so they genuinely contend

			e, created, err := p.recordRefund("refund:run_42:ch_2", "ch_2", testAmount)

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("recordRefund: %v", err)
				return
			}
			ids = append(ids, e.ID)
			if created {
				creates++
			}
		}()
	}
	close(start)
	wg.Wait()

	if creates != 1 {
		t.Errorf("%d of %d callers created a refund, want exactly 1", creates, callers)
	}
	if n := countRefunds(t, p); n != 1 {
		t.Errorf("ledger holds %d refunds, want 1", n)
	}
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("callers were handed different refunds: %v", ids)
		}
	}
}

func TestRefusedRefundAppendsNothing(t *testing.T) {
	t.Parallel()
	p := newSeededProvider(t, Options{})

	if _, _, err := p.recordRefund("k1", "ch_2", testAmount); err != nil {
		t.Fatalf("first refund: %v", err)
	}

	// a different key, so idempotency cannot be what stops this one.
	_, _, err := p.recordRefund("k2", "ch_2", 1)
	if !errors.Is(err, ErrExceedsRefundable) {
		t.Errorf("err = %v, want ErrExceedsRefundable", err)
	}
	if n := countRefunds(t, p); n != 1 {
		t.Errorf("ledger holds %d refunds, want 1: a refused refund must append nothing", n)
	}
}

// IgnoreIdempotency switches off the key lookup, but the ledger's own
// refundable guard still refuses the second refund. so the flag ALONE cannot
// reproduce stage 0's double refund. if this ever starts failing, the guard
// changed and the stage 0 demo changed with it.
func TestIgnoreIdempotencyAloneDoesNotDoubleRefund(t *testing.T) {
	t.Parallel()
	p := newSeededProvider(t, Options{IgnoreIdempotency: true})

	if _, _, err := p.recordRefund("same-key", "ch_2", testAmount); err != nil {
		t.Fatalf("first refund: %v", err)
	}

	_, created, err := p.recordRefund("same-key", "ch_2", testAmount)
	if created {
		t.Error("a second refund was created: the refundable guard no longer blocks it")
	}
	if !errors.Is(err, ErrExceedsRefundable) {
		t.Errorf("err = %v, want ErrExceedsRefundable", err)
	}
	if n := countRefunds(t, p); n != 1 {
		t.Errorf("ledger holds %d refunds, want 1", n)
	}
}

func TestRefundEndpointDistinguishesCreatedFromReplayed(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, newSeededProvider(t, Options{}))

	resp, first := postRefund(t, srv, "refund:run_42:ch_2", "ch_2", testAmount)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first refund = %d, want 201", resp.StatusCode)
	}

	resp, second := postRefund(t, srv, "refund:run_42:ch_2", "ch_2", testAmount)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("replayed refund = %d, want 200: nothing was created", resp.StatusCode)
	}
	if second.ID != first.ID {
		t.Errorf("replay returned %q, want %q", second.ID, first.ID)
	}
}

func TestRefundEndpointRefusals(t *testing.T) {
	t.Parallel()

	tests := []struct {
		why      string
		key      string
		chargeID string
		paise    int64
		want     int
	}{
		{"a missing idempotency key is refused outright", "", "ch_2", testAmount, http.StatusBadRequest},
		{"a zero amount is refused", "k", "ch_2", 0, http.StatusBadRequest},
		{"an unknown charge is a 404, not an amount error", "k", "ch_99", testAmount, http.StatusNotFound},
		{"more than the charge is unprocessable", "k", "ch_2", testAmount + 1, http.StatusUnprocessableEntity},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Parallel()
			srv := newTestServer(t, newSeededProvider(t, Options{}))

			resp, _ := postRefund(t, srv, tt.key, tt.chargeID, tt.paise)
			if resp.StatusCode != tt.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.want)
			}
		})
	}
}

func TestEmptyLedgerEncodesAsArrayNotNull(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, New(Options{}))

	resp, err := srv.Client().Get(srv.URL + "/ledger")
	if err != nil {
		t.Fatalf("getting ledger: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading ledger: %v", err)
	}
	if got := strings.TrimSpace(string(body)); got != "[]" {
		t.Errorf("empty ledger = %s, want []: null reaches the model as a tool result", got)
	}
}

func getLedger(t *testing.T, srv *httptest.Server) []entry {
	t.Helper()

	resp, err := srv.Client().Get(srv.URL + "/ledger")
	if err != nil {
		t.Fatalf("getting ledger: %v", err)
	}
	defer resp.Body.Close()

	var out []entry
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding ledger: %v", err)
	}
	return out
}

// stage 0's screenshot, pinned down as an assertion. a provider with neither
// protection, sent the same refund request twice, accepts both. the hook of the
// whole post is this ledger, so it must not silently stop reproducing.
func TestNoProtectionsReproduceTheDoubleRefund(t *testing.T) {
	t.Parallel()
	p := newSeededProvider(t, Options{IgnoreIdempotency: true, AllowOverRefunds: true})
	srv := newTestServer(t, p)

	// the same key both times. this is a retry of one logical operation, not a
	// second request, which is exactly why it should have been caught.
	const key = "refund:run_42:ch_2"

	firstResp, first := postRefund(t, srv, key, "ch_2", testAmount)
	secondResp, second := postRefund(t, srv, key, "ch_2", testAmount)

	if firstResp.StatusCode != http.StatusCreated || secondResp.StatusCode != http.StatusCreated {
		t.Fatalf("statuses = %d and %d, want 201 twice: the retry has to get through",
			firstResp.StatusCode, secondResp.StatusCode)
	}
	if first.ID == second.ID {
		t.Fatalf("both responses are %q, want two distinct refunds", first.ID)
	}

	ledger := getLedger(t, srv)

	var refunds []entry
	for _, e := range ledger {
		if e.Kind == kindRefund {
			refunds = append(refunds, e)
		}
	}
	if len(refunds) != 2 {
		t.Fatalf("ledger holds %d refunds, want 2", len(refunds))
	}

	// under -v this prints the ledger the post screenshots, so the figure in the
	// article is generated rather than retyped.
	if testing.Verbose() {
		pretty, err := json.MarshalIndent(ledger, "", "  ")
		if err != nil {
			t.Fatalf("formatting ledger: %v", err)
		}
		t.Logf("stage 0 ledger:\n%s", pretty)
	}

	// the money that left and did not come back, visible rather than clamped.
	p.mu.Lock()
	refundable := p.refundableLocked("ch_2")
	p.mu.Unlock()
	if refundable != -testAmount {
		t.Errorf("refundable(ch_2) = %d paise, want %d: the overpayment must show",
			refundable, -testAmount)
	}
}

// TestRacyIdempotencyLosesTheRace is the failure RacyIdempotency exists to
// stage, asserted rather than left to a demo.
//
// Two requests with one key, sent together. The lookup happens outside the
// lock that appends, so both miss and both create. This is what a caller
// cannot detect from the outside: the first response is a 201 either way.
func TestRacyIdempotencyLosesTheRace(t *testing.T) {
	t.Parallel()
	p := newSeededProvider(t, Options{RacyIdempotency: true, AllowOverRefunds: true})
	srv := newTestServer(t, p)

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			postRefund(t, srv, "refund:r6:tool-4-0", "ch_2", testAmount)
		}()
	}
	wg.Wait()

	if n := countRefunds(t, p); n != 2 {
		t.Errorf("%d refunds, want 2: the race did not fire, so the demo is a coin flip", n)
	}
}

// TestTheAtomicLookupWinsTheSameRace is the control. Identical requests against
// a provider that checks and appends under one lock produce one refund, which
// is what every real provider does and what makes the key worth sending.
func TestTheAtomicLookupWinsTheSameRace(t *testing.T) {
	t.Parallel()
	p := newSeededProvider(t, Options{AllowOverRefunds: true})
	srv := newTestServer(t, p)

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			postRefund(t, srv, "refund:r6:tool-4-0", "ch_2", testAmount)
		}()
	}
	wg.Wait()

	if n := countRefunds(t, p); n != 1 {
		t.Errorf("%d refunds, want 1: the key lookup is not covering the append", n)
	}
}

func TestResetEmptiesTheLedgerAndTheIdempotencyIndex(t *testing.T) {
	p := newSeededProvider(t, Options{})
	srv := newTestServer(t, p)

	postRefund(t, srv, "refund:r1:tool-4-0", "ch_1", testAmount)
	if n := countRefunds(t, p); n != 1 {
		t.Fatalf("setup: %d refunds, want 1", n)
	}

	mustReset(t, srv)

	if entries := getLedger(t, srv); len(entries) != 0 {
		t.Fatalf("%d entries survived the reset", len(entries))
	}

	// the index too. a key left behind would make the next refund carrying it
	// replay a refund whose charge no longer exists, which reads as the
	// idempotency rule working when it is actually a stale row.
	p.recordCharge(testOrder, testAmount)
	resp, _ := postRefund(t, srv, "refund:r1:tool-4-0", "ch_1", testAmount)
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("reusing a key across a reset returned %d, want 201: the index survived",
			resp.StatusCode)
	}
}

func TestDeletingAnOrderLeavesTheOtherOrdersAlone(t *testing.T) {
	p := newSeededProvider(t, Options{}) // ch_1 and ch_2 on testOrder
	srv := newTestServer(t, p)
	p.recordCharge("7788", 250000) // ch_3, a different order

	req, err := http.NewRequest(http.MethodDelete, srv.URL+"/orders/"+testOrder, nil)
	if err != nil {
		t.Fatalf("building the delete: %v", err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("deleting: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete returned %d, want 200", resp.StatusCode)
	}

	entries := getLedger(t, srv)
	if len(entries) != 1 {
		t.Fatalf("%d entries left, want 1", len(entries))
	}
	if entries[0].OrderID != "7788" {
		t.Errorf("the surviving entry is for order %s, want 7788", entries[0].OrderID)
	}
}

func mustReset(t *testing.T, srv *httptest.Server) {
	t.Helper()

	resp, err := srv.Client().Post(srv.URL+"/reset", "application/json", nil)
	if err != nil {
		t.Fatalf("resetting: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset returned %d, want 200", resp.StatusCode)
	}
}
