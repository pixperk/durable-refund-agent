package tools

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ledgerEntry is one row of the provider's ledger, as much of it as the
// surplus arithmetic needs.
type ledgerEntry struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	OrderID     string `json:"order_id"`
	ChargeID    string `json:"charge_id"`
	AmountPaise int64  `json:"amount_paise"`

	// IdempotencyKey is what makes our own earlier attempt recognisable. Shape
	// cannot do it: a replay and a deliberate second refund of the same charge
	// for the same amount are identical in every other field.
	IdempotencyKey string `json:"idempotency_key"`
}

// refuseBeyondSurplus decides whether a refund is one the merchant owes.
//
// The rule is arithmetic that nobody had written down before: an order charged
// three times for an item worth one of those charges has two charges of
// surplus, and the third refund is the business paying for its own bug twice.
//
// It returns ok=false along with a refusal for the model to read. A refusal
// rather than an error on purpose: the model asked for something it is not
// allowed to have, and it can choose a smaller amount or a different charge.
// RefundScope names what a refund decision is about: the order, not the
// request. Exported so a test can assert against the same string the agent
// remembers a refusal under.
func RefundScope(orderID string) string { return "order:" + orderID }

// orderState is everything the two rules need, read once.
//
// The surplus check and the approval gate ask different questions of the same
// three numbers, and both of them cost a database read and an http call. Two
// callers, one computation.
type orderState struct {
	owed     int64
	charged  int64
	refunded int64
	entries  []ledgerEntry
}

func (p *ProviderClient) orderState(ctx context.Context, orders *sql.DB, orderID string) (orderState, error) {
	var s orderState

	err := orders.QueryRowContext(ctx, `SELECT amount_paise FROM orders WHERE id = ?`, orderID).Scan(&s.owed)
	if err != nil {
		// ErrNoRows reaches the caller unwrapped on purpose: an order that
		// does not exist is the model's mistake, and the caller answers it
		// with a refusal rather than failing the run.
		return s, err
	}

	s.entries, err = p.ledgerFor(ctx, orderID)
	if err != nil {
		return s, err
	}

	for _, e := range s.entries {
		switch e.Kind {
		case "charge":
			s.charged += e.AmountPaise
		case "refund":
			s.refunded += e.AmountPaise
		}
	}
	return s, nil
}

func (s orderState) surplus() int64 { return s.charged - s.owed - s.refunded }

// approvalNeeded reports whether this refund would take the order past what an
// agent may decide on its own, and says so in words a person can act on.
//
// Asked before the work rather than after, which is the whole difference
// between a gate and an apology: refuseBeyondSurplus can only refuse a refund,
// and by then the only honest thing left to tell the customer is that a human
// will be in touch. This runs first, so the run can stop and wait instead.
func (p *ProviderClient) approvalNeeded(ctx context.Context, orders *sql.DB, orderID string, want int64) (bool, string, error) {
	state, err := p.orderState(ctx, orders, orderID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// not ours to refuse here. issue_refund answers an unknown order with
		// a refusal the model can read, and stopping the run to ask a human
		// about an order that does not exist helps nobody.
		return false, "", nil
	case err != nil:
		return false, "", fmt.Errorf("issue_refund: reading order %s: %w", orderID, err)
	}

	total := state.refunded + want
	if total <= ApprovalThreshold {
		return false, "", nil
	}

	return true, fmt.Sprintf(
		"refunding %d paise would take the total refunded on order %s to %d, above the %d paise an agent may approve",
		want, orderID, total, ApprovalThreshold), nil
}

func (s orderState) hasCharge(chargeID string) bool {
	for _, e := range s.entries {
		if e.Kind == "charge" && e.ID == chargeID {
			return true
		}
	}
	return false
}

func (p *ProviderClient) refuseBeyondSurplus(ctx context.Context, orders *sql.DB, orderID, chargeID, idempotencyKey string, want int64) (string, bool, error) {
	state, err := p.orderState(ctx, orders, orderID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		out, rerr := refusal("no order %s exists, so nothing about it can be refunded", orderID)
		return out, false, rerr
	case err != nil:
		return "", false, fmt.Errorf("issue_refund: reading order %s: %w", orderID, err)
	}

	owed, charged, refunded, entries := state.owed, state.charged, state.refunded, state.entries

	if !state.hasCharge(chargeID) {
		out, rerr := refusal("charge %s is not on order %s", chargeID, orderID)
		return out, false, rerr
	}

	// Checked before either gate, and the order matters.
	//
	// A refund already carrying this step's key is our own earlier attempt
	// whose step was never recorded. Refusing it would leave the money moved
	// and the run believing it was not, so it goes through and the provider
	// answers with the original rather than creating a second.
	//
	// Matched on the key and not on the shape. Shape cannot tell a replay from
	// a deliberate repeat — same charge, same amount, same everything — so a
	// shape match hands anyone willing to split a refund into equal pieces a
	// way past both gates below.
	for _, e := range entries {
		if e.Kind == "refund" && e.IdempotencyKey == idempotencyKey {
			return "", true, nil
		}
	}

	// The surplus rule first: it says whether the money is owed at all.
	// Refusing for approval a refund that is not owed would tell the model a
	// human could authorise it, and no human can authorise a refund of money
	// the customer never overpaid.
	if surplus := charged - owed - refunded; want > surplus {
		out, rerr := refusal(
			"order %s was charged %d paise and is worth %d, and %d has already been refunded, "+
				"so only %d paise of surplus is refundable and %d was asked for",
			orderID, charged, owed, refunded, max(surplus, 0), want)
		return out, false, rerr
	}

	// The approval gate, measured on what the order's refunds would total and
	// not on this one request.
	//
	// Per request it is not a threshold at all: three refunds of 129900 each
	// each satisfy a 200000 limit and together move 389700, and nothing has to
	// be evading anything for that to happen. A model splitting the work by
	// charge, which is the obvious way to do it, walks through a per-request
	// limit without trying.
	//
	// Nothing here can ask a human yet, so this refuses. Stage 6 turns the
	// refusal into a pause.
	// Checked after the surplus rule and before the threshold, because those
	// two are not the same kind of rule. The surplus is arithmetic and nobody
	// may authorise breaking it. The threshold is a limit on the agent's
	// authority, and a person has more of it than the agent does.
	//
	// Without this the limit is enforced twice: once by the agent, which
	// suspends the run and waits for a decision, and once here, which has
	// never heard of the decision and refuses anyway. An approval somebody
	// gave is then overruled by the rule it was granted against, and every
	// surface involved reports success while the money stays where it is.
	if _, approved := ApprovalFrom(ctx); approved {
		return "", true, nil
	}

	if total := refunded + want; total > ApprovalThreshold {
		out, rerr := refusal(
			"refunding %d paise would take the total refunded on order %s to %d, "+
				"above the %d paise that can be refunded without human approval, "+
				"so this refund needs a human and cannot be issued here",
			want, orderID, total, ApprovalThreshold)
		return out, false, rerr
	}

	return "", true, nil
}

// ledgerFor reads every entry the provider holds for an order.
func (p *ProviderClient) ledgerFor(ctx context.Context, orderID string) ([]ledgerEntry, error) {
	u := p.BaseURL + "/charges?order_id=" + url.QueryEscape(orderID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("issue_refund: building charges request: %w", err)
	}

	status, body, err := p.do(req)
	if err != nil {
		return nil, fmt.Errorf("issue_refund: reading charges for %s: %w", orderID, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("issue_refund: charges for %s returned %d: %s", orderID, status, body)
	}

	var entries []ledgerEntry
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, fmt.Errorf("issue_refund: decoding charges for %s: %w", orderID, err)
	}
	return entries, nil
}

// a provider response bigger than this is not a ledger.
const maxProviderResponse = 1 << 20

// ProviderClient reaches the fake payment provider. Both provider-backed tools
// share one, so they share its base url and its http client.
type ProviderClient struct {
	BaseURL string
	HTTP    *http.Client
}

func NewProviderClient(baseURL string, hc *http.Client) *ProviderClient {
	if hc == nil {
		// no Timeout, for the same reason as the llm client: the deadline rides
		// on the context, and a timeout baked in here would hide a slow
		// provider behind an error that looks like something else.
		hc = &http.Client{}
	}
	return &ProviderClient{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: hc}
}

// do returns the status alongside the body. Both tools need the status, because
// a provider that refused and a provider that is broken are different things.
func (p *ProviderClient) do(req *http.Request) (int, []byte, error) {
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderResponse))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, bytes.TrimSpace(body), nil
}

// ListCharges returns every ledger entry the provider holds for an order. The
// result is the provider's own JSON, passed through unchanged.
func ListCharges(p *ProviderClient) Tool {
	return Tool{
		Name: "list_charges",
		Description: "List every charge and refund the payment provider holds for an order. " +
			"Amounts are in paise. Use this to find out whether an order was charged twice.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"order_id":{"type":"string","description":"the order id, for example 4512"}},"required":["order_id"]}`),

		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				OrderID string `json:"order_id"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("list_charges: bad arguments: %w", err)
			}
			if a.OrderID == "" {
				return "", errors.New("list_charges: order_id is required")
			}

			u := p.BaseURL + "/charges?order_id=" + url.QueryEscape(a.OrderID)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return "", fmt.Errorf("list_charges: building request: %w", err)
			}

			status, body, err := p.do(req)
			if err != nil {
				return "", fmt.Errorf("list_charges %s: %w", a.OrderID, err)
			}
			if status != http.StatusOK {
				return "", fmt.Errorf("list_charges %s: provider returned %d: %s", a.OrderID, status, body)
			}

			// passed through byte for byte: cmd/mockllm decodes this result to
			// find the duplicate charge, so reshaping it breaks the mock.
			return string(body), nil
		},
	}
}

// IssueRefund refunds one charge. The result is the provider's refund entry,
// passed through unchanged.
//
// It takes the orders database as well as the provider, because the question
// "is this refund legitimate" cannot be answered from either one alone. The
// provider knows what was charged. The orders table knows what the customer
// owes. Only the difference between the two says which charges are surplus,
// and before this tool joined them, nothing in the system could tell a
// duplicate charge from the one the customer actually has to pay.
func IssueRefund(p *ProviderClient, orders *sql.DB) Tool {
	return Tool{
		Name: "issue_refund",
		Description: "Refund one charge. amount_paise is in paise, so 1500 rupees is 150000. " +
			"Only the surplus on an order can be refunded: what was charged, less what the order is worth, " +
			"less what has already been refunded.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"order_id":{"type":"string","description":"the order the charge belongs to, for example 4512"},"charge_id":{"type":"string","description":"the charge to refund, for example ch_2"},"amount_paise":{"type":"integer","description":"how much to refund, in paise, so 1500 rupees is 150000"}},"required":["order_id","charge_id","amount_paise"]}`),

		// asked before Run, so a refund over the limit pauses the run rather
		// than being refused after the model has committed to it.
		NeedsApproval: func(ctx context.Context, args json.RawMessage) (Approval, error) {
			var a struct {
				OrderID     string `json:"order_id"`
				AmountPaise int64  `json:"amount_paise"`
			}
			if err := json.Unmarshal(args, &a); err != nil || a.OrderID == "" || a.AmountPaise <= 0 {
				// malformed arguments are Run's to refuse, with a message the
				// model can act on. Stopping the run to ask a human about a
				// call that was never valid would be the wrong answer twice.
				return Approval{}, nil
			}

			needed, why, err := p.approvalNeeded(ctx, orders, a.OrderID, a.AmountPaise)
			if err != nil {
				return Approval{}, err
			}
			// the scope is set either way: a refund under the limit still
			// belongs to an order somebody may already have refused.
			return Approval{Needed: needed, Scope: RefundScope(a.OrderID), Why: why}, nil
		},

		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				OrderID     string `json:"order_id"`
				ChargeID    string `json:"charge_id"`
				AmountPaise int64  `json:"amount_paise"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("issue_refund: bad arguments: %w", err)
			}
			switch {
			case a.ChargeID == "":
				return "", errors.New("issue_refund: charge_id is required")
			case a.OrderID == "":
				return refusal("order_id is required: it is what says how much of this order is surplus")
			case a.AmountPaise <= 0:
				// a zero here is usually the model omitting the field. telling
				// it so is more useful than failing the run.
				return refusal("amount_paise must be positive, got %d", a.AmountPaise)
			}

			// before the lookup: a missing step key is a wiring mistake, and a
			// mistake that costs a database read and an http call to notice is
			// a mistake that gets noticed late.
			key, ok := StepKeyFrom(ctx)
			if !ok {
				return "", errors.New("issue_refund: no step key in context")
			}

			if out, allowed, err := p.refuseBeyondSurplus(ctx, orders, a.OrderID, a.ChargeID, "refund:"+key, a.AmountPaise); err != nil {
				return "", err
			} else if !allowed {
				return out, nil
			}

			body, err := json.Marshal(struct {
				ChargeID    string `json:"charge_id"`
				AmountPaise int64  `json:"amount_paise"`
			}{a.ChargeID, a.AmountPaise})
			if err != nil {
				return "", fmt.Errorf("issue_refund: encoding request: %w", err)
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				p.BaseURL+"/refunds", bytes.NewReader(body))
			if err != nil {
				return "", fmt.Errorf("issue_refund: building request: %w", err)
			}

			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "refund:"+key)

			status, out, err := p.do(req)
			if err != nil {
				return "", fmt.Errorf("issue_refund %s: %w", a.ChargeID, err)
			}

			switch {
			case status == http.StatusCreated, status == http.StatusOK:
				return string(out), nil
			case status == http.StatusNotFound, status == http.StatusUnprocessableEntity:
				// unknown charge, or more than is refundable. the provider said
				// why, and the model can pick another charge or a smaller amount.
				return string(out), nil
			default:
				// 400 is a malformed request and 5xx is a broken provider.
				// neither is something the model can fix by reading the body.
				return "", fmt.Errorf("issue_refund %s: provider returned %d: %s", a.ChargeID, status, out)
			}
		},
	}
}
