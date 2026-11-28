package main

// The dev API: everything the inspector needs to set a demo up without a
// terminal. Mounted only under --dev, because these endpoints write to the
// orders database and the provider's ledger, and nothing that can be reached
// from outside should be able to do either.
//
// They are deliberately the agent's endpoints rather than the provider's. The
// surplus on an order is what was charged less what the order is worth, and
// the agent is the only process holding both halves.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/tools"
)

// devTimeout bounds one dev call. These touch sqlite and two local services,
// so they are quick or they are broken.
const devTimeout = 5 * time.Second

// maxCharges caps how many charges one request may create. The form asks for a
// small number, and an unbounded one is a loop that writes to the ledger.
const maxCharges = 10

// orderIDPattern bounds a value that becomes part of a url and a ledger entry.
var orderIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// ledgerEntry is the provider's entry as the inspector needs it.
type ledgerEntry struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	OrderID        string `json:"order_id"`
	ChargeID       string `json:"charge_id,omitempty"`
	AmountPaise    int64  `json:"amount_paise"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// orderView is one order with the money already worked out, so the page does
// no arithmetic. Surplus is the number the refund gate actually enforces, and
// having it on screen is most of the point of this view.
type orderView struct {
	ID          string `json:"id"`
	Item        string `json:"item"`
	Email       string `json:"email"`
	AmountPaise int64  `json:"amount_paise"`

	Charges       int   `json:"charges"`
	ChargedPaise  int64 `json:"charged_paise"`
	RefundedPaise int64 `json:"refunded_paise"`
	SurplusPaise  int64 `json:"surplus_paise"`

	// NeedsApproval is whether refunding the whole surplus would cross the
	// threshold, which is what decides if a run stops for a person.
	NeedsApproval bool `json:"needs_approval"`
}

func (s *server) handleOrders(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), devTimeout)
	defer cancel()

	orders, entries, err := s.ordersWithLedger(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"orders":             orders,
		"ledger":             entries,
		"approval_threshold": tools.ApprovalThreshold,
	})
}

func (s *server) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID          string `json:"id"`
		Item        string `json:"item"`
		Email       string `json:"email"`
		AmountPaise int64  `json:"amount_paise"`
		Charges     int    `json:"charges"`
	}
	if err := decodeInto(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
		return
	}

	req.ID = strings.TrimSpace(req.ID)
	req.Item = strings.TrimSpace(req.Item)
	req.Email = strings.TrimSpace(req.Email)
	if req.Item == "" {
		req.Item = "an item"
	}
	if req.Email == "" {
		req.Email = "customer@example.com"
	}
	if req.Charges == 0 {
		// the interesting default: an order charged twice is the whole demo.
		req.Charges = 2
	}

	switch {
	case !orderIDPattern.MatchString(req.ID):
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "id must be 1 to 32 characters of letters, digits, dash or underscore",
		})
		return
	case req.AmountPaise <= 0:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "amount must be more than zero"})
		return
	case req.Charges < 1 || req.Charges > maxCharges:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("charges must be between 1 and %d", maxCharges),
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), devTimeout)
	defer cancel()

	// the row first: a charge against an order the database has never heard of
	// is exactly the state the refund gate refuses, and creating it here would
	// be this endpoint manufacturing a bug.
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO orders (id, user_email, item, amount_paise, status, created_at)
		 VALUES (?, ?, ?, ?, 'paid', ?)`,
		req.ID, req.Email, req.Item, req.AmountPaise, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		if isUniqueViolation(err) {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "order " + req.ID + " already exists",
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	for i := 0; i < req.Charges; i++ {
		if err := s.createCharge(ctx, req.ID, req.AmountPaise); err != nil {
			// the row is already in, so say so rather than pretending the
			// order does not exist. a half-charged order is visible and
			// deletable in the page.
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error": fmt.Sprintf("order %s was created but charge %d failed: %v", req.ID, i+1, err),
			})
			return
		}
	}

	s.writeOrder(w, r.Context(), req.ID, http.StatusCreated)
}

func (s *server) handleUpdateOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("id")
	if !orderIDPattern.MatchString(orderID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad order id"})
		return
	}

	var req struct {
		Item        string `json:"item"`
		AmountPaise int64  `json:"amount_paise"`
	}
	if err := decodeInto(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
		return
	}
	if req.AmountPaise <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "amount must be more than zero"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), devTimeout)
	defer cancel()

	// only the order's own worth changes. the charges already in the ledger
	// stay exactly as they are, which is the point: this is the lever that
	// moves the surplus without touching what the provider recorded.
	res, err := s.db.ExecContext(ctx,
		`UPDATE orders SET item = coalesce(nullif(?, ''), item), amount_paise = ? WHERE id = ?`,
		strings.TrimSpace(req.Item), req.AmountPaise, orderID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such order"})
		return
	}

	s.writeOrder(w, r.Context(), orderID, http.StatusOK)
}

func (s *server) handleDeleteOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("id")
	if !orderIDPattern.MatchString(orderID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad order id"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), devTimeout)
	defer cancel()

	res, err := s.db.ExecContext(ctx, `DELETE FROM orders WHERE id = ?`, orderID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such order"})
		return
	}

	// the ledger second. if this fails the order is gone and its entries are
	// orphaned, which shows up in the page as a ledger row for an order that
	// is not listed, rather than as silence.
	if err := s.providerDo(ctx, http.MethodDelete, "/orders/"+orderID, nil); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": fmt.Sprintf("order %s was deleted but its ledger entries were not: %v", orderID, err),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"deleted": orderID})
}

func (s *server) handleAddCharge(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("id")
	if !orderIDPattern.MatchString(orderID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad order id"})
		return
	}

	var req struct {
		AmountPaise int64 `json:"amount_paise"`
	}
	if err := decodeInto(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), devTimeout)
	defer cancel()

	var owed int64
	err := s.db.QueryRowContext(ctx, `SELECT amount_paise FROM orders WHERE id = ?`, orderID).Scan(&owed)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such order"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// an empty amount means "charge it again for what it is worth", which is
	// the duplicate this whole project is about.
	amount := req.AmountPaise
	if amount <= 0 {
		amount = owed
	}

	if err := s.createCharge(ctx, orderID, amount); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	s.writeOrder(w, r.Context(), orderID, http.StatusCreated)
}

// handleReset empties the orders database, the ledger, the mailbox and the
// step store, in that order. Each failure is reported and the rest still runs:
// a reset that stops halfway leaves a worse mess than one that finishes.
func (s *server) handleReset(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), devTimeout)
	defer cancel()

	out := map[string]any{}
	var failures []string

	if res, err := s.db.ExecContext(ctx, `DELETE FROM orders`); err != nil {
		failures = append(failures, "orders: "+err.Error())
	} else {
		n, _ := res.RowsAffected()
		out["orders"] = n
	}

	if err := s.providerDo(ctx, http.MethodPost, "/reset", nil); err != nil {
		failures = append(failures, "ledger: "+err.Error())
	} else {
		out["ledger"] = "cleared"
	}

	if err := s.post(ctx, s.mailerURL+"/reset", nil); err != nil {
		failures = append(failures, "mailbox: "+err.Error())
	} else {
		out["mailbox"] = "cleared"
	}

	if resetter, ok := s.store.(justonce.Resetter); ok {
		if runs, err := resetter.Reset(ctx); err != nil {
			failures = append(failures, "runs: "+err.Error())
		} else {
			out["runs"] = runs
		}
	} else {
		failures = append(failures, "runs: this step store cannot be reset")
	}

	if len(failures) > 0 {
		out["failed"] = failures
	}
	writeJSON(w, http.StatusOK, out)
}

// ordersWithLedger reads both halves and joins them in memory. The orders
// database and the provider are separate services on purpose, so there is no
// query that can do this.
func (s *server) ordersWithLedger(ctx context.Context) ([]orderView, []ledgerEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, item, user_email, amount_paise FROM orders ORDER BY id`)
	if err != nil {
		return nil, nil, fmt.Errorf("reading orders: %w", err)
	}
	defer rows.Close()

	orders := []orderView{}
	for rows.Next() {
		var o orderView
		if err := rows.Scan(&o.ID, &o.Item, &o.Email, &o.AmountPaise); err != nil {
			return nil, nil, fmt.Errorf("reading orders: %w", err)
		}
		orders = append(orders, o)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading orders: %w", err)
	}

	entries := s.ledger(ctx)

	byID := make(map[string]*orderView, len(orders))
	for i := range orders {
		byID[orders[i].ID] = &orders[i]
	}
	for _, e := range entries {
		o, ok := byID[e.OrderID]
		if !ok {
			continue
		}
		switch e.Kind {
		case "charge":
			o.Charges++
			o.ChargedPaise += e.AmountPaise
		case "refund":
			o.RefundedPaise += e.AmountPaise
		}
	}
	for i := range orders {
		o := &orders[i]
		// the same arithmetic the refund gate does, so the page cannot
		// disagree with the tool about what is refundable.
		o.SurplusPaise = max(o.ChargedPaise-o.AmountPaise-o.RefundedPaise, 0)
		o.NeedsApproval = o.RefundedPaise+o.SurplusPaise > tools.ApprovalThreshold
	}

	return orders, entries, nil
}

// ledger reads the provider's entries. A failure is an empty ledger: the
// orders still list, and the page shows what it could reach.
func (s *server) ledger(ctx context.Context) []ledgerEntry {
	raw := s.sidecar(ctx, s.providerURL+"/ledger")
	if raw == nil {
		return []ledgerEntry{}
	}

	var entries []ledgerEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return []ledgerEntry{}
	}
	return entries
}

func (s *server) createCharge(ctx context.Context, orderID string, paise int64) error {
	body, err := json.Marshal(map[string]any{"order_id": orderID, "amount_paise": paise})
	if err != nil {
		return fmt.Errorf("encoding charge: %w", err)
	}
	if err := s.providerDo(ctx, http.MethodPost, "/charges", body); err != nil {
		return fmt.Errorf("charging order %s: %w", orderID, err)
	}
	return nil
}

func (s *server) providerDo(ctx context.Context, method, path string, body []byte) error {
	return s.do(ctx, method, s.providerURL+path, body)
}

func (s *server) post(ctx context.Context, url string, body []byte) error {
	return s.do(ctx, http.MethodPost, url, body)
}

func (s *server) do(ctx context.Context, method, url string, body []byte) error {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s %s: %s", method, url, resp.Status)
	}
	return nil
}

// writeOrder answers a mutation with the order as it now stands, so the page
// never has to guess what its own write produced.
func (s *server) writeOrder(w http.ResponseWriter, parent context.Context, orderID string, status int) {
	ctx, cancel := context.WithTimeout(parent, devTimeout)
	defer cancel()

	orders, _, err := s.ordersWithLedger(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	for _, o := range orders {
		if o.ID == orderID {
			writeJSON(w, status, o)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such order"})
}

func decodeInto(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v)
}

// isUniqueViolation recognises a duplicate primary key without importing the
// driver's error type, which modernc.org/sqlite does not export in a form
// errors.As can use.
func isUniqueViolation(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}

// handleDevMode tells the page whether the order endpoints exist. Always
// mounted, so the page can ask once and hide a whole section rather than
// offering buttons that answer 404.
func (s *server) handleDevMode(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"dev": s.dev})
}
