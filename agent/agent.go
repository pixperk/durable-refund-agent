// Package agent runs the loop that connects a model to tools.
//
// It is the only package that imports both llm and tools, which is what lets
// those two stay ignorant of each other: llm knows the wire format, tools knows
// how to do things, and the adapter between them lives here.
package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/llm"
	"github.com/pixperk/durable-refund-agent/tools"
)

// maxTurns caps a model that will not stop asking. Without it, a model stuck in
// a loop runs until something else stops it, and in production that is the bill
// rather than an error.
const maxTurns = 10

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
				return a.llm.Complete(ctx, llm.ChatRequest{
					Messages:    msgs,
					Tools:       defs,
					Temperature: &temp,
				})
			})
		if err != nil {
			return "", fmt.Errorf("turn %d: %w", turn, err)
		}

		reply, ok := resp.Reply()
		if !ok {
			// no choices is not an http error, so nothing upstream caught it.
			// acting on the zero Message would put an empty role in the history.
			return "", fmt.Errorf("turn %d: the model returned no choices", turn)
		}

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
				func() (string, error) { return a.call(tools.WithStepKey(ctx, engine.RunID+":"+name), c) })
			if err != nil {
				return "", fmt.Errorf("turn %d: %s: %w", turn, c.Function.Name, err)
			}
			msgs = append(msgs, llm.ToolResult(c.ID, c.Function.Name, result))
		}
	}

	return "", fmt.Errorf("gave up after %d turns, last called %s", maxTurns, lastTool(msgs))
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
