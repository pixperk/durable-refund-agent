// Package tools holds the functions the agent can run on the model's behalf.
//
// Each tool carries its schema and its implementation in one value, so a tool
// cannot be advertised without being callable. Nothing here knows about the
// chat wire format or the agent loop: the adapter from a Tool to a wire tool
// definition lives in the agent package.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// Tool is one function the model may ask for.
type Tool struct {
	Name string

	Description string                                                          //model's understanding of what the tool does
	Parameters  json.RawMessage                                                 //json schema for the tool's arguments
	Run         func(ctx context.Context, args json.RawMessage) (string, error) //decodes the args and returns the result the model reads

	// NeedsApproval, when set, is asked before Run whether this particular
	// call is one a person has to authorise first.
	//
	// It lives on the tool because only the tool can answer: the threshold is
	// arithmetic over an order's ledger and what the order is worth, and the
	// agent has neither. It is separate from Run because the answer has to be
	// known before the work happens, and a refund that has already moved is
	// not one anybody can be asked about.
	NeedsApproval func(ctx context.Context, args json.RawMessage) (Approval, error)
}

// Approval is a tool's answer to "does a person have to see this first".
type Approval struct {
	Needed bool

	// Scope names what a decision about this call would be about, such as
	// "order:9103". A rejection is remembered against the scope rather than
	// against the request, so refusing a refund refuses the order instead of
	// refusing one sentence and leaving a smaller one open.
	//
	// It is set whether or not approval is needed, because the agent has to
	// check a scope for an earlier refusal before it can trust a no.
	Scope string

	// Why is written down for the person who will decide, so a pending
	// approval says more than that a run is stuck.
	Why string
}

// Registry is the set of tools one agent may use. Defs and Lookup read from the
// same map, so a tool that is advertised but not callable cannot happen.
type Registry struct {
	byName map[string]Tool
	names  []string // sorted, so Defs is stable across calls
}

// New panics on a nameless tool, a duplicate name, or a tool with no Run. All
// three are wiring mistakes at startup, and none has a caller that would check
// an error.
func New(ts ...Tool) *Registry {
	r := &Registry{byName: make(map[string]Tool, len(ts))}

	for _, t := range ts {
		switch {
		case t.Name == "":
			panic("tools: a tool was registered with no name")
		case t.Run == nil:
			panic(fmt.Sprintf("tools: %s has no Run", t.Name))
		}
		if _, dup := r.byName[t.Name]; dup {
			panic(fmt.Sprintf("tools: %s registered twice", t.Name))
		}
		r.byName[t.Name] = t
		r.names = append(r.names, t.Name)
	}

	slices.Sort(r.names)
	return r
}

// Defs returns the tools in a stable order. Map iteration in Go is randomised,
// and an order that changed between calls would make two sends of the same
// conversation differ, which is the one thing replay cannot tolerate.
func (r *Registry) Defs() []Tool {
	out := make([]Tool, 0, len(r.names))
	for _, n := range r.names {
		out = append(out, r.byName[n])
	}
	return out
}

// Lookup reports whether the model named a tool that exists. An unknown name is
// the model's mistake and is recoverable, so the caller should tell the model
// rather than abort the run.
func (r *Registry) Lookup(name string) (Tool, bool) {
	t, ok := r.byName[name]
	return t, ok
}

func refusal(format string, args ...any) (string, error) {
	b, err := json.Marshal(struct {
		Error string `json:"error"`
	}{fmt.Sprintf(format, args...)})
	if err != nil {
		return `{"error":"unprintable"}`, nil
	}
	return string(b), nil
}

// stepKeyCtx is an unexported empty struct, so the only way in or out is
// through the two functions below.
type stepKeyCtx struct{}

// WithStepKey carries the identity of the step being run, "{runID}:{stepName}".
// A tool with a side effect prefixes its own namespace to make an idempotency
// key, so the engine never needs to know which tools exist and a tool never
// needs to know how runs are named.
func WithStepKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, stepKeyCtx{}, key)
}

// approvalCtx carries the fact that a person already said yes to this exact
// step, by the same route and for the same reason as the step key.
type approvalCtx struct{}

// WithApproval marks a call as one a person has already authorised.
//
// It exists because the threshold is enforced in two places that cannot see
// each other. The agent asks before the work and suspends the run; the tool
// asks again before the request and refuses. Without this, the second check
// overrules the first, and an approval a person took the trouble to give is
// silently undone by the rule it was granted against. The run reports done,
// the inspector reports approved, and the money never moves.
//
// by is the person, kept so the tool can say in its own error whose authority
// it is acting on.
func WithApproval(ctx context.Context, by string) context.Context {
	return context.WithValue(ctx, approvalCtx{}, by)
}

// ApprovalFrom reports whether this call carries a decision somebody already
// made. It says nothing about whether the refund is owed: that is the surplus
// rule, and no approval can authorise refunding money the customer never
// overpaid.
func ApprovalFrom(ctx context.Context) (string, bool) {
	by, ok := ctx.Value(approvalCtx{}).(string)
	return by, ok
}

func StepKeyFrom(ctx context.Context) (string, bool) {
	k, ok := ctx.Value(stepKeyCtx{}).(string)
	return k, ok && k != ""
}
