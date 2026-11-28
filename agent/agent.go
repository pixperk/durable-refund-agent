// Package agent runs the loop that connects a model to tools.
//
// It is the only package that imports both llm and tools, which is what lets
// those two stay ignorant of each other: llm knows the wire format, tools knows
// how to do things, and the adapter between them lives here.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/llm"
	"github.com/pixperk/durable-refund-agent/tools"
)

// maxTurns caps a model that will not stop asking. Without it, a model stuck in
// a loop runs until something else stops it, and in production that is the bill
// rather than an error.
const maxTurns = 30

type Agent struct {
	llm   *llm.Client
	tools *tools.Registry
}

func New(c *llm.Client, reg *tools.Registry) *Agent {
	return &Agent{llm: c, tools: reg}
}

// Run drives one ticket to a final answer.
//
// The deadline belongs to the caller: Run sets no timeout of its own and
// threads ctx into every model call and every tool call, so a handler that
// gives up takes the whole loop with it.
//
// The run's identity belongs to the caller too. engine carries it, and a second
// Run under the same run id replays whatever the first one finished instead of
// doing it again. Pass a fresh engine per attempt and the same run id per retry.
func (a *Agent) Run(ctx context.Context, engine *justonce.Ctx, ticket string) (string, error) {
	msgs := []llm.Message{llm.System(SystemPrompt), llm.User(ticket)}
	defs := defsFor(a.tools)

	// the provider default is not zero. this buys a reproducible demo, not
	// correctness: a replayed step returns the stored response, so the model's
	// determinism never enters into replay at all.
	temp := 0.0

	for turn := 1; turn <= maxTurns; turn++ {
		// the name is the turn number and nothing else, because it has to come
		// out identical on every attempt. a name carrying a clock reading, a
		// random value or anything the model said never finds its own stored
		// step, and the result is silent re-execution rather than an error.
		resp, err := justonce.Step(ctx, engine, fmt.Sprintf("llm-%d", turn),
			func() (llm.ChatResponse, error) {
				resp, err := a.llm.Complete(ctx, llm.ChatRequest{
					Messages:    msgs,
					Tools:       defs,
					Temperature: &temp,
				})
				if err != nil {
					return llm.ChatResponse{}, err
				}

				// Validated here, inside the step, and not after it. Step
				// writes whatever fn returns, and a written step is permanent:
				// memoize a reply that cannot be acted on and every retry
				// replays it, so the run is stuck for as long as the result
				// lives in the store. Returning an error instead writes
				// nothing, and the next round genuinely asks again.
				if err := usable(resp); err != nil {
					return llm.ChatResponse{}, err
				}
				return resp, nil
			})
		if err != nil {
			return "", fmt.Errorf("turn %d: %w", turn, err)
		}

		// safe after usable: it is the same check, and this is the value it
		// already passed.
		reply, _ := resp.Reply()

		// the assistant message lands before the results that answer it. a tool
		// message with no preceding tool_calls is a malformed conversation, and
		// the provider refuses the next request rather than this one.
		msgs = append(msgs, reply)

		// checked before Content, because a reply can carry both, and one that
		// still wants tools is never the final answer.
		if len(reply.ToolCalls) == 0 {
			return reply.Content, nil
		}

		// every tool call gets exactly one result, including the ones that go
		// wrong. a call left unanswered breaks the next request.
		for i, c := range reply.ToolCalls {
			// turn alone is not enough. one reply can carry several calls, and
			// they would all claim the same name.
			name := fmt.Sprintf("tool-%d-%d", turn, i)
			result, err := justonce.Step(ctx, engine, name,
				func() (string, error) { return a.callGated(ctx, engine, name, c) })
			if err != nil {
				return "", fmt.Errorf("turn %d: %s: %w", turn, c.Function.Name, err)
			}
			msgs = append(msgs, llm.ToolResult(c.ID, c.Function.Name, result))
		}
	}

	return "", fmt.Errorf("gave up after %d turns, last called %s", maxTurns, lastTool(msgs))
}

// callGated runs one tool call, pausing the run first if that particular call
// is one a person has to authorise.
//
// It is called from inside the step, not before it, and that placement is the
// point. Step returns a recorded result without calling this at all, so a
// replayed round pays nothing: no database read, no call to the provider, and
// no second look at a decision that was made days ago. Put the gate above the
// step and every round of every run re-asks a question it already answered.
func (a *Agent) callGated(ctx context.Context, engine *justonce.Ctx, step string, c llm.ToolCall) (string, error) {
	stepCtx := tools.WithStepKey(ctx, engine.RunID+":"+step)

	tl, known := a.tools.Lookup(c.Function.Name)
	if !known || tl.NeedsApproval == nil {
		return a.call(stepCtx, c)
	}

	// Arguments is a JSON document carried as a string, which is how both
	// OpenAI and Groq send it.
	ap, err := tl.NeedsApproval(stepCtx, json.RawMessage(c.Function.Arguments))
	if err != nil {
		return "", err
	}

	// a person already said no to this scope in this run, so anything further
	// on it goes back to a person whatever the amount. Without this, "no" is
	// only no to the request that was refused: a run came back four seconds
	// after a rejection and refunded a smaller slice of the same order, and
	// every rule involved was satisfied.
	if ap.Scope != "" && !ap.Needed {
		refused, err := justonce.Refused(ctx, engine, ap.Scope)
		if err != nil {
			return "", err
		}
		if refused {
			ap.Needed = true
			ap.Why = "a person has already refused a refund on " + ap.Scope +
				", so anything further on it needs a person too"
		}
	}

	if !ap.Needed {
		return a.call(stepCtx, c)
	}
	why := ap.Why

	// the event is named after the step, so it is as deterministic as the step
	// is. Two refunds in one run are two steps and therefore two decisions,
	// and a person approving one has not approved the other.
	decision, err := justonce.WaitForEvent(ctx, engine, "approval-"+step, why)
	if err != nil {
		// ErrSuspended included: nothing is recorded, the round ends, and the
		// run waits exactly here until somebody decides.
		return "", err
	}

	var d struct {
		Decision string `json:"decision"`
		By       string `json:"by"`
		Note     string `json:"note"`
	}
	if err := json.Unmarshal(decision, &d); err != nil {
		return "", fmt.Errorf("the decision recorded for %s is not readable: %w", step, err)
	}
	if d.Decision != "approved" {
		// remembered against the scope before the model is told, because the
		// next thing the model does with a refusal is look for a way to be
		// helpful anyway.
		if ap.Scope != "" {
			if err := justonce.Refuse(ctx, engine, ap.Scope); err != nil {
				return "", err
			}
		}

		// a refusal rather than an error. the model has to be able to read
		// this and tell the customer, which is the whole reason a rejection
		// goes back into the conversation instead of ending the run.
		return refused(d, why)
	}

	// the decision travels with the call. The tool enforces the same
	// threshold the gate above just cleared, and without being told it would
	// refuse a refund a person has already authorised.
	return a.call(tools.WithApproval(stepCtx, d.By), c)
}

// refused is what the model sees when a person said no. It carries who and why
// so the email the model writes can say something truthful.
func refused(d struct {
	Decision string `json:"decision"`
	By       string `json:"by"`
	Note     string `json:"note"`
}, why string) (string, error) {
	out, err := json.Marshal(map[string]string{
		"error":    "this was not approved, so it was not done",
		"decision": d.Decision,
		"by":       d.By,
		"note":     d.Note,
		"because":  why,
	})
	if err != nil {
		return "", fmt.Errorf("encoding the rejection: %w", err)
	}
	return string(out), nil
}

// usable reports whether a response is one the loop can act on.
//
// It is called inside the step rather than after it, and that placement is the
// whole point. Step writes whatever fn returns, and a written step is
// permanent: a reply that cannot be acted on, once memoized, is replayed by
// every retry and every later round, so the run is stuck for as long as the
// result lives in the store. Returning an error instead writes nothing.
//
// A reply carrying neither tool calls nor content is the case that made this
// necessary. The loop reads "no tool calls" as "this is the final answer", so
// an empty one ends the run reporting success with nothing done, and the
// ticket closes with the customer still owed the money.
func usable(resp llm.ChatResponse) error {
	reply, ok := resp.Reply()
	switch {
	case !ok:
		// no choices is not an http error, so nothing upstream caught it.
		// acting on the zero Message would put an empty role in the history.
		return errors.New("the model returned no choices")
	case len(reply.ToolCalls) == 0 && strings.TrimSpace(reply.Content) == "":
		return errors.New("the model returned an empty reply")
	}
	return nil
}

// call runs one tool. A name the registry does not know is the model's mistake
// and is answered rather than fatal: the alternative is a tool call with no
// result, which invalidates the next request for a reason unrelated to the
// mistake itself.
func (a *Agent) call(ctx context.Context, c llm.ToolCall) (string, error) {
	t, ok := a.tools.Lookup(c.Function.Name)
	if !ok {
		return a.unknownTool(c.Function.Name), nil
	}

	args := json.RawMessage(c.Function.Arguments)
	if len(args) == 0 {
		// a model calling a tool that takes no arguments sometimes sends
		// nothing at all, and Unmarshal refuses an empty document.
		args = json.RawMessage(`{}`)
	}

	result, err := t.Run(ctx, args)
	if err != nil {
		return "", err
	}
	if result == "" {
		// Content carries omitempty, so an empty result is dropped off the wire
		// and the model receives a tool message with no answer in it.
		return "", fmt.Errorf("%s returned an empty result", t.Name)
	}
	return result, nil
}

// unknownTool tells the model what it may actually call, so it can pick again
// instead of guessing twice.
func (a *Agent) unknownTool(name string) string {
	defs := a.tools.Defs()
	have := make([]string, 0, len(defs))
	for _, t := range defs {
		have = append(have, t.Name)
	}

	b, err := json.Marshal(struct {
		Error string   `json:"error"`
		Tools []string `json:"available_tools"`
	}{fmt.Sprintf("there is no tool called %q", name), have})
	if err != nil {
		return `{"error":"unknown tool"}`
	}
	return string(b)
}

// defsFor is the adapter. It drops Run, which is the code answer to the model
// never seeing a tool's implementation.
func defsFor(reg *tools.Registry) []llm.ToolDef {
	ts := reg.Defs()
	out := make([]llm.ToolDef, 0, len(ts))
	for _, t := range ts {
		out = append(out, llm.ToolDef{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}
	return out
}

// lastTool names the most recent tool the model asked for, so a max-turns error
// says which loop it was stuck in rather than only that it was stuck.
func lastTool(msgs []llm.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if len(msgs[i].ToolCalls) > 0 {
			return msgs[i].ToolCalls[0].Function.Name
		}
	}
	return "nothing"
}
