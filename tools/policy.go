package tools

import (
	"context"
	"encoding/json"
	"fmt"
)

// ApprovalThreshold is the point above which a refund stops being the agent's
// decision, in paise.
//
// One constant, used twice: the policy the model reads is built from it, and
// issue_refund enforces it. Written out separately in prose and in code, the
// two drift, and the drift is invisible until a refund that should have paused
// does not.
const ApprovalThreshold = 200000

// Policy is what the agent reads before deciding anything. It is exported so a
// test can assert against the same text the model was given.
//
// It says what a duplicate is, because the earlier wording did not. "Duplicate
// charges are always refundable" is a statement about refundability that never
// identifies which charges are duplicates, and against an order charged three
// times a model reads it as licence to refund all three.
var Policy = fmt.Sprintf(
	"an order should carry exactly one charge for its amount. any further charges for the "+
		"same order are duplicates. only the surplus is refundable: what was charged, less what "+
		"the order is worth, less what has already been refunded. a refund needs human approval "+
		"when it would take the total refunded on an order above %d paise.", ApprovalThreshold)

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
