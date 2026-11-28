package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/mailer"
	"github.com/pixperk/durable-refund-agent/provider"
	"github.com/pixperk/durable-refund-agent/tools"

	_ "modernc.org/sqlite"
)

// newDevServer builds the dev API against a real sqlite file and the real
// fake provider and mailer. Nothing here is mocked: the arithmetic this
// endpoint does only means anything if the ledger it reads is a real one.
func newDevServer(t *testing.T) *server {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "orders.db"))
	if err != nil {
		t.Fatalf("opening the orders database: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec(`CREATE TABLE orders (
		id TEXT PRIMARY KEY, user_email TEXT NOT NULL, item TEXT NOT NULL,
		amount_paise INTEGER NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("creating the orders table: %v", err)
	}

	prov := httptest.NewServer(provider.New(provider.Options{}).Handler())
	t.Cleanup(prov.Close)

	mail := httptest.NewServer(mailer.New(mailer.Options{}).Handler())
	t.Cleanup(mail.Close)

	return &server{
		store:       justonce.NewMemoryStore(),
		db:          db,
		dev:         true,
		providerURL: prov.URL,
		mailerURL:   mail.URL,
	}
}

// call runs one dev request through the same routing the server mounts, so a
// path value like {id} is populated exactly as it is in production.
func call(t *testing.T, s *server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/orders", s.handleOrders)
	mux.HandleFunc("POST /api/orders", s.handleCreateOrder)
	mux.HandleFunc("PATCH /api/orders/{id}", s.handleUpdateOrder)
	mux.HandleFunc("DELETE /api/orders/{id}", s.handleDeleteOrder)
	mux.HandleFunc("POST /api/orders/{id}/charges", s.handleAddCharge)
	mux.HandleFunc("POST /api/reset", s.handleReset)

	var reader *strings.Reader = strings.NewReader(body)
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func createOrder(t *testing.T, s *server, body string) orderView {
	t.Helper()

	rec := call(t, s, http.MethodPost, "/api/orders", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("creating an order: got %d, want 201: %s", rec.Code, rec.Body.String())
	}

	var out orderView
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decoding the created order: %v", err)
	}
	return out
}

func TestCreatingAnOrderChargesItTheRequestedNumberOfTimes(t *testing.T) {
	s := newDevServer(t)

	got := createOrder(t, s, `{"id":"4512","item":"headphones","amount_paise":150000,"charges":2}`)

	if got.Charges != 2 {
		t.Errorf("charges = %d, want 2", got.Charges)
	}
	if got.ChargedPaise != 300000 {
		t.Errorf("charged = %d, want 300000", got.ChargedPaise)
	}
	// the duplicate is the refundable part, and nothing else is.
	if got.SurplusPaise != 150000 {
		t.Errorf("surplus = %d, want 150000", got.SurplusPaise)
	}
}

func TestSurplusNeverGoesNegative(t *testing.T) {
	s := newDevServer(t)

	// charged once for what it is worth: there is no surplus, and a refund of
	// any size must be refused. a negative number here would read as credit.
	got := createOrder(t, s, `{"id":"4512","amount_paise":150000,"charges":1}`)

	if got.SurplusPaise != 0 {
		t.Errorf("surplus = %d, want 0", got.SurplusPaise)
	}
	if got.NeedsApproval {
		t.Error("an order with no surplus was marked as needing approval")
	}
}

func TestNeedsApprovalTurnsOnAboveTheThresholdAndNotAtIt(t *testing.T) {
	// the gate is "above", not "at", and the page has to agree with the tool
	// or the badge is a lie on exactly one order.
	tests := []struct {
		why     string
		worth   int64
		charges int
		want    bool
	}{
		{"a surplus exactly at the threshold is still the agent's", tools.ApprovalThreshold, 2, false},
		{"a surplus one paise over it is not", tools.ApprovalThreshold + 1, 2, true},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			s := newDevServer(t)

			body := `{"id":"o1","amount_paise":` + itoa(tt.worth) + `,"charges":` + itoa(int64(tt.charges)) + `}`
			got := createOrder(t, s, body)

			if got.NeedsApproval != tt.want {
				t.Errorf("surplus %d: needs_approval = %v, want %v",
					got.SurplusPaise, got.NeedsApproval, tt.want)
			}
		})
	}
}

func TestCreatingAnOrderTwiceIsRefused(t *testing.T) {
	s := newDevServer(t)
	createOrder(t, s, `{"id":"4512","amount_paise":150000}`)

	rec := call(t, s, http.MethodPost, "/api/orders", `{"id":"4512","amount_paise":999}`)

	if rec.Code != http.StatusConflict {
		t.Fatalf("got %d, want 409: %s", rec.Code, rec.Body.String())
	}
	// and the second attempt must not have charged anything, or a refused
	// create would still move the surplus.
	rec = call(t, s, http.MethodGet, "/api/orders", "")
	if n := strings.Count(rec.Body.String(), `"kind":"charge"`); n != 2 {
		t.Errorf("ledger has %d charges, want 2: a refused create charged anyway", n)
	}
}

func TestBadOrderInputIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	tests := []struct {
		why  string
		body string
	}{
		{"an id with a space could not be put in a url", `{"id":"has space","amount_paise":1}`},
		{"an empty id addresses every order", `{"id":"","amount_paise":1}`},
		{"a zero amount makes every charge a surplus", `{"id":"o1","amount_paise":0}`},
		{"a negative amount is not an order", `{"id":"o1","amount_paise":-5}`},
		{"charges above the cap is a write loop", `{"id":"o1","amount_paise":1,"charges":99}`},
		{"charges below one creates an order nobody paid for", `{"id":"o1","amount_paise":1,"charges":-1}`},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			s := newDevServer(t)

			rec := call(t, s, http.MethodPost, "/api/orders", tt.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("got %d, want 400: %s", rec.Code, rec.Body.String())
			}

			var count int
			if err := s.db.QueryRow(`SELECT count(*) FROM orders`).Scan(&count); err != nil {
				t.Fatalf("counting orders: %v", err)
			}
			if count != 0 {
				t.Errorf("%d orders written by a request that was refused", count)
			}
		})
	}
}

func TestAddingAChargeWithNoAmountChargesTheOrderAgain(t *testing.T) {
	s := newDevServer(t)
	createOrder(t, s, `{"id":"4512","amount_paise":150000,"charges":1}`)

	rec := call(t, s, http.MethodPost, "/api/orders/4512/charges", `{}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("got %d, want 201: %s", rec.Code, rec.Body.String())
	}

	var got orderView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if got.Charges != 2 || got.ChargedPaise != 300000 {
		t.Errorf("charges = %d charged = %d, want 2 and 300000", got.Charges, got.ChargedPaise)
	}
}

func TestChargingAnOrderThatDoesNotExistIsRefused(t *testing.T) {
	s := newDevServer(t)

	// the refund gate refuses a charge whose order is unknown, so creating one
	// here would be the dev API manufacturing the exact state it must not.
	rec := call(t, s, http.MethodPost, "/api/orders/nope/charges", `{}`)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404: %s", rec.Code, rec.Body.String())
	}
	rec = call(t, s, http.MethodGet, "/api/orders", "")
	if strings.Contains(rec.Body.String(), `"order_id":"nope"`) {
		t.Error("a charge was written against an order that does not exist")
	}
}

func TestEditingTheWorthMovesTheSurplusAndLeavesTheChargesAlone(t *testing.T) {
	s := newDevServer(t)
	createOrder(t, s, `{"id":"4512","amount_paise":150000,"charges":2}`)

	rec := call(t, s, http.MethodPatch, "/api/orders/4512", `{"amount_paise":100000}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", rec.Code, rec.Body.String())
	}

	var got orderView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	// what the provider recorded cannot change: only what the order is worth.
	if got.ChargedPaise != 300000 {
		t.Errorf("charged = %d, want 300000: editing the order touched the ledger", got.ChargedPaise)
	}
	if got.SurplusPaise != 200000 {
		t.Errorf("surplus = %d, want 200000", got.SurplusPaise)
	}
}

func TestDeletingAnOrderTakesItsLedgerEntriesWithIt(t *testing.T) {
	s := newDevServer(t)
	createOrder(t, s, `{"id":"4512","amount_paise":150000,"charges":2}`)
	createOrder(t, s, `{"id":"7788","amount_paise":250000,"charges":2}`)

	rec := call(t, s, http.MethodDelete, "/api/orders/4512", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", rec.Code, rec.Body.String())
	}

	rec = call(t, s, http.MethodGet, "/api/orders", "")
	body := rec.Body.String()
	if strings.Contains(body, `"4512"`) {
		t.Error("the deleted order is still listed")
	}
	// the other order's entries must survive: a delete that clears the whole
	// ledger would pass a test that only looked at the deleted one.
	if !strings.Contains(body, `"order_id":"7788"`) {
		t.Error("deleting one order took another order's ledger entries")
	}
}

func TestDeletingAnOrderThatDoesNotExistIsNotFound(t *testing.T) {
	s := newDevServer(t)

	if rec := call(t, s, http.MethodDelete, "/api/orders/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", rec.Code)
	}
}

func TestResetEmptiesEveryStoreTheDemoTouches(t *testing.T) {
	s := newDevServer(t)
	createOrder(t, s, `{"id":"4512","amount_paise":150000,"charges":2}`)

	// a run in the step store too, so reset is tested against all four and not
	// only the two that are easy to reach.
	engine := justonce.New("r1", s.store)
	if _, err := justonce.Step(context.Background(), engine, "ticket",
		func() (string, error) { return "charged twice", nil }); err != nil {
		t.Fatalf("seeding a run: %v", err)
	}

	rec := call(t, s, http.MethodPost, "/api/reset", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"failed"`) {
		t.Fatalf("reset reported failures: %s", rec.Body.String())
	}

	var orders int
	if err := s.db.QueryRow(`SELECT count(*) FROM orders`).Scan(&orders); err != nil {
		t.Fatalf("counting orders: %v", err)
	}
	if orders != 0 {
		t.Errorf("%d orders survived the reset", orders)
	}

	in, ok := s.store.(justonce.Inspector)
	if !ok {
		t.Fatal("the memory store stopped being an Inspector")
	}
	runs, err := in.Runs(context.Background())
	if err != nil {
		t.Fatalf("listing runs: %v", err)
	}
	if len(runs) != 0 {
		t.Errorf("%d runs survived the reset: %v", len(runs), runs)
	}

	rec = call(t, s, http.MethodGet, "/api/orders", "")
	if strings.Contains(rec.Body.String(), `"kind":"charge"`) {
		t.Error("the ledger survived the reset")
	}
}

func TestDevModeReportsWhetherTheEndpointsExist(t *testing.T) {
	for _, dev := range []bool{true, false} {
		s := &server{dev: dev}

		rec := httptest.NewRecorder()
		s.handleDevMode(rec, httptest.NewRequest(http.MethodGet, "/api/dev", nil))

		var out struct {
			Dev bool `json:"dev"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decoding: %v", err)
		}
		if out.Dev != dev {
			t.Errorf("dev = %v, want %v", out.Dev, dev)
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
