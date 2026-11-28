package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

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
func IssueRefund(p *ProviderClient) Tool {
	return Tool{
		Name: "issue_refund",
		Description: "Refund one charge. amount_paise is in paise, so 1500 rupees is 150000. " +
			"The charge must exist and the amount must not exceed what is still refundable.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"charge_id":{"type":"string","description":"the charge to refund, for example ch_2"},"amount_paise":{"type":"integer","description":"how much to refund, in paise, so 1500 rupees is 150000"}},"required":["charge_id","amount_paise"]}`),

		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				ChargeID    string `json:"charge_id"`
				AmountPaise int64  `json:"amount_paise"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("issue_refund: bad arguments: %w", err)
			}
			switch {
			case a.ChargeID == "":
				return "", errors.New("issue_refund: charge_id is required")
			case a.AmountPaise <= 0:
				// a zero here is usually the model omitting the field. telling
				// it so is more useful than failing the run.
				return refusal("amount_paise must be positive, got %d", a.AmountPaise)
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

			key, ok := StepKeyFrom(ctx)
			if !ok {
				return "", errors.New("issue_refund: no step key in context")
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
