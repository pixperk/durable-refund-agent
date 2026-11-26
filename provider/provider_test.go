package provider

import (
	"slices"
	"testing"
)

// these cover the two things provider.go is responsible for: how much of a charge
// is still refundable, and entry identity. the idempotency tests belong next to
// handleRefund and arrive when http.go does.
//
// amounts are paise throughout: 250000 == ₹2500, the order #4512 case.

func newTestProvider(t *testing.T, entries ...entry) *Provider {
	t.Helper()
	p := New(Options{})
	p.entries = append(p.entries, entries...)
	return p
}

func testCharge(id string, paise int64) entry {
	return entry{ID: id, Kind: kindCharge, OrderID: "4512", AmountPaise: paise}
}

func testRefund(id, chargeID string, paise int64) entry {
	return entry{ID: id, Kind: kindRefund, OrderID: "4512", ChargeID: chargeID, AmountPaise: paise}
}

func TestRefundableIsComputedFromTheLedger(t *testing.T) {
	t.Parallel()

	tests := []struct {
		why      string
		entries  []entry
		chargeID string
		want     int64
	}{
		{
			why:      "an untouched charge is refundable in full",
			entries:  []entry{testCharge("ch_1", 250000)},
			chargeID: "ch_1",
			want:     250000,
		},
		{
			why:      "a partial refund leaves the remainder",
			entries:  []entry{testCharge("ch_1", 250000), testRefund("rf_1", "ch_1", 100000)},
			chargeID: "ch_1",
			want:     150000,
		},
		{
			why:      "a fully refunded charge has nothing left",
			entries:  []entry{testCharge("ch_1", 250000), testRefund("rf_1", "ch_1", 250000)},
			chargeID: "ch_1",
			want:     0,
		},
		{
			why: "a double refund goes negative rather than clamping: stage 0's screenshot " +
				"depends on the ledger refusing to hide it",
			entries: []entry{
				testCharge("ch_1", 250000),
				testRefund("rf_1", "ch_1", 250000),
				testRefund("rf_2", "ch_1", 250000),
			},
			chargeID: "ch_1",
			want:     -250000,
		},
		{
			why: "a refund against a different charge does not reduce this one",
			entries: []entry{
				testCharge("ch_1", 250000),
				testCharge("ch_2", 250000),
				testRefund("rf_1", "ch_2", 250000),
			},
			chargeID: "ch_1",
			want:     250000,
		},
		{
			why:      "an unknown charge is worth zero, not a panic",
			entries:  []entry{testCharge("ch_1", 250000)},
			chargeID: "ch_9",
			want:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Parallel()
			p := newTestProvider(t, tt.entries...)

			p.mu.Lock()
			got := p.refundableLocked(tt.chargeID)
			p.mu.Unlock()

			if got != tt.want {
				t.Errorf("refundable(%q) = %d paise, want %d", tt.chargeID, got, tt.want)
			}
		})
	}
}

func TestIDSequencesDoNotShareACounter(t *testing.T) {
	t.Parallel()

	p := New(Options{})
	p.mu.Lock()
	defer p.mu.Unlock()

	got := []string{
		p.nextIDLocked(kindCharge),
		p.nextIDLocked(kindCharge),
		p.nextIDLocked(kindRefund),
		p.nextIDLocked(kindCharge),
		p.nextIDLocked(kindRefund),
	}

	// the post puts two ledger screenshots side by side: one showing rf_1, the
	// other rf_1 and rf_2. a counter shared with charges would print rf_3 and
	// rf_5 instead, and the comparison stops being obvious at a glance.
	want := []string{"ch_1", "ch_2", "rf_1", "ch_3", "rf_2"}

	if !slices.Equal(got, want) {
		t.Errorf("ids = %v, want %v", got, want)
	}
}

func TestNewIsUsableWithZeroOptions(t *testing.T) {
	t.Parallel()

	p := New(Options{})
	if p.byKey == nil {
		t.Error("byKey is nil: the first idempotent refund would panic on write")
	}
	if p.seq == nil {
		t.Error("seq is nil: the first id would panic on write")
	}
	if p.now == nil {
		t.Error("now is nil: the first entry would panic when stamping CreatedAt")
	}
}

// FAILS TODAY, DELIBERATELY.
//
// nextIDLocked looks its prefix up in an inline map, so any kind that is not
// "charge" or "refund" yields "" and the id silently becomes "_1". a mistyped
// kind must be loud, not quietly wrong. the fix lives in provider.go: a switch
// over kind constants whose default panics.
func TestUnknownKindIsRefusedLoudly(t *testing.T) {
	t.Parallel()

	p := New(Options{})
	p.mu.Lock()
	defer p.mu.Unlock()

	defer func() {
		if recover() == nil {
			t.Error("a mistyped kind produced an id instead of panicking")
		}
	}()

	_ = p.nextIDLocked("charhe")
}
