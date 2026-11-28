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
//
// It also tells the model to ask for a large refund rather than to stop, and
// that wording is load bearing. Written as a prohibition, a well behaved model
// reads it as "do not call the tool", declines by itself, and emails the
// customer that the refund has been escalated. Nothing has been escalated: no
// approval is pending, no run is suspended, and nobody will ever be asked. The
// polite refusal is a lie the customer acts on by waiting.
//
// Written as an instruction to go ahead, the tool decides instead, the run
// suspends on a real approval, and the escalation the email describes is one
// that exists.
var Policy = fmt.Sprintf(
	"an order should carry exactly one charge for its amount. any further charges for the "+
		"same order are duplicates. only the surplus is refundable: what was charged, less what "+
		"the order is worth, less what has already been refunded. a refund above %d paise is not "+
		"yours to decide, but it is still yours to ask for: issue it as you would any other, and "+
		"it will be held for a person to approve or reject before any money moves. you will be "+
		"told what they decided. never tell a customer a refund has been escalated unless you "+
		"asked for it and were told it is waiting.", ApprovalThreshold)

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
