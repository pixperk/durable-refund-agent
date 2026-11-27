package tools

import (
	"context"
	"encoding/json"
)

// Policy is what the agent reads before deciding anything. It is exported so a
// test can assert against the same text the model was given.
const Policy = "duplicate charges for the same order are always refundable. " +
	"refunds above 200000 paise need human approval."

// GetRefundPolicy returns the policy as plain text. It is the one tool that does
// not answer in JSON: the policy is prose written for a model to read, and
// wrapping prose in JSON buys nothing.
func GetRefundPolicy() Tool {
	return Tool{
		Name:        "get_refund_policy",
		Description: "Read the refund policy. Call this before issuing any refund.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[]}`),
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			return Policy, nil
		},
	}
}
