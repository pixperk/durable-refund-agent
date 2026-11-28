package provider

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"time"
)

var (
	ErrUnknownCharge     = errors.New("provider: unknown charge")
	ErrExceedsRefundable = errors.New("provider: amount exceeds refundable")
)

// Handler returns the provider's routes. cmd/provider serves this, and tests
// hand it straight to httptest.NewServer.
func (p *Provider) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /refunds", p.handleRefund)
	mux.HandleFunc("GET /charges", p.handleCharges)
	mux.HandleFunc("GET /ledger", p.handleLedger)
	mux.HandleFunc("POST /charges", p.handleCreateCharge) // dev only, for cmd/seed
	// dev only, for the inspector's order controls. A real provider has
	// neither: a ledger you can delete from is not a ledger.
	mux.HandleFunc("POST /reset", p.handleReset)
	mux.HandleFunc("DELETE /orders/{id}", p.handleDeleteOrder)
	return mux
}

func (p *Provider) recordRefund(key, chargeID string, paise int64) (entry, bool, error) {
	if p.opts.RacyIdempotency {
		// the gap: read the key, let go of the lock, and only then write. a
		// second request carrying the same key reaches the same conclusion in
		// the window between the two, and both of them create.
		p.mu.Lock()
		prev, seen := p.byKey[key]
		p.mu.Unlock()
		if seen {
			return prev, false, nil
		}
		// widen the window so the demo is not a coin flip. a real service
		// loses this race on a database round trip rather than a sleep.
		time.Sleep(100 * time.Millisecond)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// the atomic lookup is skipped under RacyIdempotency: doing it here, inside
	// the lock that also covers the append, is the whole of the correctness.
	if !p.opts.IgnoreIdempotency && !p.opts.RacyIdempotency {
		if prev, ok := p.byKey[key]; ok {
			return prev, false, nil
		}
	}

	charge, ok := p.findChargeLocked(chargeID)
	if !ok {
		return entry{}, false, ErrUnknownCharge
	}

	if !p.opts.AllowOverRefunds && paise > p.refundableLocked(chargeID) {
		return entry{}, false, ErrExceedsRefundable
	}

	e := entry{
		ID:          p.nextIDLocked(kindRefund),
		Kind:        kindRefund,
		OrderID:     charge.OrderID, // carried over so GET /charges can filter on it
		ChargeID:    chargeID,
		AmountPaise: paise,
		CreatedAt:   p.now(),
		// recorded on the entry, not only in byKey, so a caller reading the
		// ledger can recognise a refund as its own.
		IdempotencyKey: key,
	}
	p.entries = append(p.entries, e)
	p.byKey[key] = e
	return e, true, nil //refund created, not a duplicate
}

func (p *Provider) recordCharge(orderID string, paise int64) entry {
	p.mu.Lock()
	defer p.mu.Unlock()

	e := entry{
		ID:          p.nextIDLocked(kindCharge),
		Kind:        kindCharge,
		OrderID:     orderID,
		AmountPaise: paise,
		CreatedAt:   p.now(),
	}
	p.entries = append(p.entries, e)
	return e
}

func (p *Provider) findChargeLocked(chargeID string) (entry, bool) {
	for _, e := range p.entries {
		if e.Kind == kindCharge && e.ID == chargeID {
			return e, true
		}
	}
	return entry{}, false
}

func (p *Provider) handleRefund(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		// required even when IgnoreIdempotency is set, so the request is
		// byte-identical between the broken demo and the fixed one.
		http.Error(w, "missing Idempotency-Key", http.StatusBadRequest)
		return
	}

	var req struct {
		ChargeID    string `json:"charge_id"`
		AmountPaise int64  `json:"amount_paise"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	if req.ChargeID == "" || req.AmountPaise <= 0 {
		http.Error(w, "charge_id and a positive amount_paise are required", http.StatusBadRequest)
		return
	}

	e, created, err := p.recordRefund(key, req.ChargeID, req.AmountPaise)
	switch {
	case errors.Is(err, ErrUnknownCharge):
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	case errors.Is(err, ErrExceedsRefundable):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// the entry is committed and the lock is released. everything below is the
	// response going wrong, which is the only failure a caller can observe.
	// both are gated on `created`: a retry must be allowed to succeed, or the
	// demo never terminates.
	if created && p.opts.CrashAfterRefund {
		panic(http.ErrAbortHandler) // drops the connection: no 500, no stack trace
	}
	if created && p.opts.SlowRefunds > 0 {
		time.Sleep(p.opts.SlowRefunds)
	}

	status := http.StatusOK // replayed: nothing was created
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, e)
}

func (p *Provider) handleCharges(w http.ResponseWriter, r *http.Request) {
	orderID := r.URL.Query().Get("order_id")
	if orderID == "" {
		http.Error(w, "missing order_id", http.StatusBadRequest)
		return
	}

	p.mu.Lock()
	var out []entry
	for _, e := range p.entries {
		if e.OrderID == orderID {
			out = append(out, e)
		}
	}
	p.mu.Unlock()

	writeJSON(w, http.StatusOK, nonNil(out))
}

func (p *Provider) handleLedger(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	out := slices.Clone(p.entries) // copy under the lock...
	p.mu.Unlock()

	writeJSON(w, http.StatusOK, nonNil(out)) // ...encode outside it
}

func (p *Provider) handleCreateCharge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrderID     string `json:"order_id"`
		AmountPaise int64  `json:"amount_paise"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	if req.OrderID == "" || req.AmountPaise <= 0 {
		http.Error(w, "order_id and a positive amount_paise are required", http.StatusBadRequest)
		return
	}

	writeJSON(w, http.StatusCreated, p.recordCharge(req.OrderID, req.AmountPaise))
}

// a nil slice marshals to `null`. the agent feeds these straight to the model
// as a tool result, and `[]` is a far better thing for it to read.
func nonNil(e []entry) []entry {
	if e == nil {
		return []entry{}
	}
	return e
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json") // must precede WriteHeader
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// the status line has already gone out, so there is nothing left to
		// tell the client.
		log.Printf("provider: encoding response: %v", err)
	}
}

// handleReset drops the whole ledger. Dev only, for the inspector's reset
// button: a demo that starts from nothing is worth more than one that starts
// from whatever the last demo left behind.
func (p *Provider) handleReset(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	entries := len(p.entries)
	p.entries = nil
	clear(p.byKey)
	clear(p.seq)
	p.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]int{"dropped": entries})
}

// handleDeleteOrder removes one order's charges and refunds.
//
// An append-only ledger has no delete, and that is the point of it. This is
// not the ledger behaving: it is the demo's undo button, and it exists so a
// mistyped order can be taken back without resetting everything.
func (p *Provider) handleDeleteOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("id")
	if orderID == "" {
		http.Error(w, "order id is required", http.StatusBadRequest)
		return
	}

	p.mu.Lock()
	kept := p.entries[:0]
	var dropped int
	for _, e := range p.entries {
		if e.OrderID == orderID {
			dropped++
			if e.IdempotencyKey != "" {
				delete(p.byKey, e.IdempotencyKey)
			}
			continue
		}
		kept = append(kept, e)
	}
	p.entries = kept
	p.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]int{"dropped": dropped})
}
