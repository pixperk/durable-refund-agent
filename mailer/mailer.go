// Package mailer is a fake transactional email service: it records what was
// sent and enforces the idempotency rules a real one does.
//
// It is modelled on Resend, which documents an Idempotency-Key header, keeps
// keys for 24 hours, and answers 409 when a key is reused with a different
// payload. The point of modelling a real vendor is that send_email then works
// exactly like issue_refund: our side sends a deterministic key, their side
// refuses to do the work twice.
//
// One deliberate divergence: Resend treats the key as optional and we require
// it. A send with no key is a bug in the caller, and it should fail loudly
// here rather than quietly become a duplicate three retries later.
package mailer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

// KeyTTL is how long an idempotency key is remembered.
//
// Resend keeps them for 24 hours, so this does too, and the gap is worth
// knowing: justonce holds step results for seven days. A retry that arrives
// after a day finds the step gone from Redis and the key gone from here, and
// sends a second email. The engine cannot fix that on its own.
const KeyTTL = 24 * time.Hour

// sent is one email that left the building. Append-only, like the ledger.
type sent struct {
	ID        string    `json:"id"`
	To        string    `json:"to"`
	Subject   string    `json:"subject"`
	CreatedAt time.Time `json:"created_at"`
}

// keyed is what an idempotency key remembers: which email it produced, and a
// fingerprint of the request that produced it.
type keyed struct {
	entry       sent
	fingerprint string
	at          time.Time
}

// Options turns the failure modes on, one flag per bug a demo needs.
type Options struct {
	// IgnoreIdempotency skips the key lookup, so every request sends.
	IgnoreIdempotency bool

	// SlowSends delays the response after the email has been recorded, to
	// blow a caller's deadline while the send has already happened.
	SlowSends time.Duration

	// CrashAfterSend records the email and then drops the connection: it went
	// out, and the caller never learns that it did.
	CrashAfterSend bool

	// KeyTTL overrides the default. Zero means KeyTTL.
	KeyTTL time.Duration
}

type Mailer struct {
	opts Options
	now  func() time.Time

	mu    sync.Mutex
	sends []sent
	byKey map[string]keyed
	seq   int
}

func New(opts Options) *Mailer {
	if opts.KeyTTL <= 0 {
		opts.KeyTTL = KeyTTL
	}
	return &Mailer{
		opts:  opts,
		now:   time.Now,
		byKey: make(map[string]keyed),
	}
}

// fingerprint identifies the content of a request, so a key reused with a
// different email is a conflict rather than a silent replay of the wrong one.
func fingerprint(to, subject, body string) string {
	h := sha256.Sum256([]byte(to + "\x00" + subject + "\x00" + body))
	return hex.EncodeToString(h[:8])
}

// record sends one email, or declines to.
//
// created reports whether this call produced it. conflict reports a key reused
// with different content, which is the one case a caller cannot resolve by
// retrying.
func (m *Mailer) record(key, to, subject, body string) (e sent, created, conflict bool) {
	fp := fingerprint(to, subject, body)

	m.mu.Lock()
	defer m.mu.Unlock()

	// the lookup and the append are one critical section, which is the whole
	// of the correctness. split them and two concurrent requests with one key
	// both miss and both send.
	if !m.opts.IgnoreIdempotency {
		if prev, ok := m.byKey[key]; ok {
			if m.now().Sub(prev.at) < m.opts.KeyTTL {
				if prev.fingerprint != fp {
					return sent{}, false, true
				}
				return prev.entry, false, false
			}
			// expired: the key is free again, and the caller has no way to
			// know that the first email ever went out.
			delete(m.byKey, key)
		}
	}

	m.seq++
	e = sent{
		ID:        fmt.Sprintf("em_%d", m.seq),
		To:        to,
		Subject:   subject,
		CreatedAt: m.now(),
	}
	m.sends = append(m.sends, e)
	m.byKey[key] = keyed{entry: e, fingerprint: fp, at: e.CreatedAt}
	return e, true, false
}
