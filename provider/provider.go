// Package provider is a fake payment provider: an append-only ledger plus the
// idempotency rules a real one (stripe, razorpay) enforces.
package provider

import (
	"fmt"
	"sync"
	"time"
)

const (
	kindCharge = "charge"
	kindRefund = "refund"
)

// entry is one movement of money, charge or refund
// never edited or removed, only appended to the list of entries
type entry struct {
	ID          string    `json:"id"`   // "ch_1", "rf_1"
	Kind        string    `json:"kind"` // "charge" | "refund"
	OrderID     string    `json:"order_id"`
	ChargeID    string    `json:"charge_id,omitempty"` // refunds only: what it refunds
	AmountPaise int64     `json:"amount_paise"`        // unit in the name, never guessed
	CreatedAt   time.Time `json:"created_at"`

	// IdempotencyKey is the key that created this refund, echoed back.
	//
	// Without it a caller reading the ledger cannot tell its own earlier
	// attempt from somebody else's identical refund: same charge, same amount,
	// same everything. Stripe exposes the key on the object it created for the
	// same reason. Charges carry none, because they are not made through a key.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Options turns the provider's failure modes on. every one of them exists so a
// demo can reproduce a specific bug on command.
type Options struct {
	// IgnoreIdempotency skips the key lookup. on its own it does not produce a
	// double refund: the refundable guard still catches the second one. pair it
	// with AllowOverRefunds for a provider with no protection at all.
	IgnoreIdempotency bool

	AllowOverRefunds bool // allow a refund to exceed the charge, for testing

	// CrashAfterRefund appends the entry and then drops the connection: the refund
	// happened, the caller never learns that it did.
	CrashAfterRefund bool

	// SlowRefunds delays the response, to blow a caller's timeout on demand.
	SlowRefunds time.Duration

	// RacyIdempotency splits the key lookup from the append, so two requests
	// carrying the same key can both miss and both create a refund. It models a
	// provider that checks and writes as two operations instead of one.
	//
	// No real payment provider behaves this way: stripe returns 409 Conflict
	// while a key is still in flight, which means a key has three states rather
	// than two. This is what a service written in a hurry does, and the reason
	// it is worth modelling is that a caller cannot tell the two apart from the
	// outside. Both answer 201 the first time.
	RacyIdempotency bool
}

type Provider struct {
	opts Options
	now  func() time.Time // injectable clock: tests must not depend on the wall clock

	mu      sync.Mutex
	entries []entry          // the ledger of charges and refunds, append-only
	byKey   map[string]entry // idempotency key -> the refund it created
	seq     map[string]int   // per-kind sequence, so charges and refunds number separately
}

func New(opts Options) *Provider {
	return &Provider{
		opts: opts,
		now:  time.Now,

		byKey: make(map[string]entry),
		seq:   make(map[string]int),
	}
}

// nextIDLocked generates a new unique ID for the given kind of entry (charge or refund).
// assumes caller holds the lock, so that the sequence number is incremented safely.
func (p *Provider) nextIDLocked(kind string) string {
	// the counter is bumped inside each case, so an unknown kind panics without
	// having mutated anything first.
	switch kind {
	case kindCharge:
		p.seq[kind]++
		return fmt.Sprintf("ch_%d", p.seq[kind])
	case kindRefund:
		p.seq[kind]++
		return fmt.Sprintf("rf_%d", p.seq[kind])
	default:
		panic(fmt.Sprintf("unknown kind %q", kind))
	}
}

// the only definition of "how much is left". nothing caches it, so nothing
// can disagree with the entries.
func (p *Provider) refundableLocked(chargeID string) int64 {
	var charged, refunded int64
	for _, e := range p.entries {
		switch e.Kind {
		case kindCharge:
			if e.ID == chargeID {
				charged += e.AmountPaise
			}
		case kindRefund:
			if e.ChargeID == chargeID {
				refunded += e.AmountPaise
			}
		}
	}
	return charged - refunded
}
