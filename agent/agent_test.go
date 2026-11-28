package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/llm"
	"github.com/pixperk/durable-refund-agent/tools"
)

// fakeModel replies from a script, one entry per turn, repeating the last entry
// once the script runs out so a runaway loop can be tested.
type fakeModel struct {
	mu       sync.Mutex
	script   []string
	bodies   []string
	requests int
}

func (f *fakeModel) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// sent decodes the request the model received on a given turn, counting from 1.
func (f *fakeModel) sent(t *testing.T, turn int) llm.ChatRequest {
	t.Helper()

	f.mu.Lock()
	raw := ""
	if turn >= 1 && turn <= len(f.bodies) {
		raw = f.bodies[turn-1]
	}
	f.mu.Unlock()

	if raw == "" {
		t.Fatalf("no request was recorded for turn %d", turn)
	}
	var req llm.ChatRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatalf("turn %d request is not valid JSON: %v", turn, err)
	}
	return req
}

func (f *fakeModel) rawBody(t *testing.T, turn int) string {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()
	if turn < 1 || turn > len(f.bodies) {
		t.Fatalf("no request was recorded for turn %d", turn)
	}
	return f.bodies[turn-1]
}

func newAgent(t *testing.T, script []string, ts ...tools.Tool) (*Agent, *fakeModel) {
	t.Helper()

	f := &fakeModel{script: script}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)

		f.mu.Lock()
		f.bodies = append(f.bodies, string(raw))
		f.requests++
		i := f.requests - 1
		if i >= len(f.script) {
			i = len(f.script) - 1
		}
		out := f.script[i]
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, out)
	}))
	t.Cleanup(srv.Close)

	return New(llm.NewClient(srv.URL, "test-model", ""), tools.New(ts...)), f
}

// spyTool records the arguments it was handed and returns whatever it is told.
// Run happens on the goroutine that called Agent.Run, so args needs no lock.
type spyTool struct {
	name   string
	result string
	err    error
	args   []string
}

func (s *spyTool) tool() tools.Tool {
	return tools.Tool{
		Name:        s.name,
		Description: "a stub for " + s.name,
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[]}`),
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			s.args = append(s.args, string(args))
			return s.result, s.err
		},
	}
}

func call(id, name, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args}}
}

func reply(t *testing.T, m llm.Message, finish string) string {
	t.Helper()
	b, err := json.Marshal(llm.ChatResponse{
		ID:      "chatcmpl-test",
		Choices: []llm.Choice{{Index: 0, Message: m, FinishReason: finish}},
	})
	if err != nil {
		t.Fatalf("building a reply: %v", err)
	}
	return string(b)
}

func asksFor(t *testing.T, calls ...llm.ToolCall) string {
	t.Helper()
	return reply(t, llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}, "tool_calls")
}

func answers(t *testing.T, text string) string {
	t.Helper()
	return reply(t, llm.Message{Role: llm.RoleAssistant, Content: text}, "stop")
}

func roles(msgs []llm.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Role)
	}
	return out
}

func TestRunCallsAToolThenAnswers(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512","amount_paise":150000}`}
	a, model := newAgent(t, []string{
		asksFor(t, call("call_1", "get_order", `{"order_id":"4512"}`)),
		answers(t, "refunded the duplicate charge."),
	}, spy.tool())

	got, err := a.Run(context.Background(), fresh(t), "i was charged twice for order #4512")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got != "refunded the duplicate charge." {
		t.Errorf("answer = %q", got)
	}
	if n := model.count(); n != 2 {
		t.Errorf("made %d model calls, want 2", n)
	}
	if len(spy.args) != 1 || spy.args[0] != `{"order_id":"4512"}` {
		t.Errorf("tool saw args %v, want the model's arguments once", spy.args)
	}
}

func TestTheAssistantMessageLandsBeforeTheToolResult(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512"}`}
	a, model := newAgent(t, []string{
		asksFor(t, call("call_1", "get_order", `{"order_id":"4512"}`)),
		answers(t, "done."),
	}, spy.tool())

	if _, err := a.Run(context.Background(), fresh(t), "ticket"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// a tool message with no preceding assistant tool_calls is a malformed
	// conversation, and the provider rejects the request that carries it.
	msgs := model.sent(t, 2).Messages
	want := []string{llm.RoleSystem, llm.RoleUser, llm.RoleAssistant, llm.RoleTool}
	if got := roles(msgs); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("turn 2 roles = %v, want %v", got, want)
	}
	if len(msgs[2].ToolCalls) != 1 {
		t.Error("the assistant message did not carry its tool calls")
	}
	if msgs[3].ToolCallID != "call_1" {
		t.Errorf("tool result tool_call_id = %q, want call_1", msgs[3].ToolCallID)
	}
}

func TestEveryToolCallGetsExactlyOneResult(t *testing.T) {
	t.Parallel()

	one := &spyTool{name: "get_order", result: `{"id":"4512"}`}
	two := &spyTool{name: "list_charges", result: `[]`}

	// the chosen model does not make parallel calls, but the field is a slice
	// and a different model will fill it.
	a, model := newAgent(t, []string{
		asksFor(t,
			call("call_a", "get_order", `{"order_id":"4512"}`),
			call("call_b", "list_charges", `{"order_id":"4512"}`),
		),
		answers(t, "done."),
	}, one.tool(), two.tool())

	if _, err := a.Run(context.Background(), fresh(t), "ticket"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	seen := map[string]int{}
	for _, m := range model.sent(t, 2).Messages {
		if m.Role == llm.RoleTool {
			seen[m.ToolCallID]++
		}
	}
	// an unanswered call breaks the next request for a reason that has nothing
	// to do with the call itself.
	if seen["call_a"] != 1 || seen["call_b"] != 1 || len(seen) != 2 {
		t.Errorf("tool results by call id = %v, want one each for call_a and call_b", seen)
	}
}

func TestAnUnknownToolIsAnsweredRatherThanFatal(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512"}`}
	a, model := newAgent(t, []string{
		asksFor(t, call("call_1", "refund_everything", `{}`)),
		answers(t, "i could not do that."),
	}, spy.tool())

	got, err := a.Run(context.Background(), fresh(t), "ticket")
	if err != nil {
		t.Fatalf("Run aborted on an unknown tool name: %v", err)
	}
	if got != "i could not do that." {
		t.Errorf("answer = %q", got)
	}

	var result string
	for _, m := range model.sent(t, 2).Messages {
		if m.Role == llm.RoleTool {
			result = m.Content
		}
	}
	if result == "" {
		t.Fatal("the unknown call was left without a result")
	}
	// naming the real tools is what lets the model pick again instead of
	// guessing a second time.
	if !strings.Contains(result, "get_order") {
		t.Errorf("result %q does not name the tools that do exist", result)
	}
	if !strings.Contains(result, "refund_everything") {
		t.Errorf("result %q does not say which name was wrong", result)
	}
}

func TestAReplyWithContentAndToolCallsIsNotFinal(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512"}`}

	// some models narrate while they call. treating content as the end here
	// means never issuing the refund.
	withBoth := reply(t, llm.Message{
		Role:      llm.RoleAssistant,
		Content:   "let me look that order up.",
		ToolCalls: []llm.ToolCall{call("call_1", "get_order", `{"order_id":"4512"}`)},
	}, "tool_calls")

	a, model := newAgent(t, []string{withBoth, answers(t, "done.")}, spy.tool())

	got, err := a.Run(context.Background(), fresh(t), "ticket")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got == "let me look that order up." {
		t.Fatal("the loop stopped on a reply that still wanted tools")
	}
	if got != "done." {
		t.Errorf("answer = %q, want done.", got)
	}
	if len(spy.args) != 1 {
		t.Errorf("the tool ran %d times, want 1", len(spy.args))
	}
	if n := model.count(); n != 2 {
		t.Errorf("made %d model calls, want 2", n)
	}
}

func TestRunGivesUpAtMaxTurns(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "list_charges", result: `[]`}

	// a model that never stops asking. in production this is the bill.
	a, model := newAgent(t, []string{
		asksFor(t, call("call_1", "list_charges", `{"order_id":"4512"}`)),
	}, spy.tool())

	_, err := a.Run(context.Background(), fresh(t), "ticket")
	if err == nil {
		t.Fatal("Run never gave up")
	}
	// written against the constant, not a literal: the cap is a tuning knob and
	// a test that pins it to a number fails every time someone turns it.
	if !strings.Contains(err.Error(), fmt.Sprintf("%d turns", maxTurns)) {
		t.Errorf("error %q does not say how many turns it allowed", err)
	}
	// naming the last tool is what tells you which loop it was stuck in.
	if !strings.Contains(err.Error(), "list_charges") {
		t.Errorf("error %q does not name the last tool called", err)
	}
	if n := model.count(); n != maxTurns {
		t.Errorf("made %d model calls, want exactly %d", n, maxTurns)
	}
}

func TestAResponseWithNoChoicesIsAnError(t *testing.T) {
	t.Parallel()

	// not an http error, so nothing in the llm client catches it.
	a, _ := newAgent(t, []string{`{"id":"x","choices":[]}`}, (&spyTool{name: "get_order"}).tool())

	_, err := a.Run(context.Background(), fresh(t), "ticket")
	if err == nil {
		t.Fatal("Run accepted a response with no choices")
	}
	if !strings.Contains(err.Error(), "no choices") {
		t.Errorf("error %q does not say what was wrong", err)
	}
	if !strings.Contains(err.Error(), "turn 1") {
		t.Errorf("error %q does not name the turn", err)
	}
}

func TestAToolErrorAbortsTheRun(t *testing.T) {
	t.Parallel()

	boom := errors.New("provider returned 503")
	spy := &spyTool{name: "issue_refund", err: boom}

	a, model := newAgent(t, []string{
		asksFor(t, call("call_1", "issue_refund", `{"charge_id":"ch_2","amount_paise":150000}`)),
		answers(t, "should never be reached"),
	}, spy.tool())

	_, err := a.Run(context.Background(), fresh(t), "ticket")
	if err == nil {
		t.Fatal("Run continued after a tool returned an error")
	}
	// the abort path is what stage 2's timeout demo depends on, so a tool
	// error must not become a result the model reads.
	if !errors.Is(err, boom) {
		t.Errorf("error %v does not wrap the tool's error", err)
	}
	if !strings.Contains(err.Error(), "issue_refund") || !strings.Contains(err.Error(), "turn 1") {
		t.Errorf("error %q should name the turn and the tool", err)
	}
	if n := model.count(); n != 1 {
		t.Errorf("made %d model calls, want 1", n)
	}
}

func TestAnEmptyToolResultIsAnError(t *testing.T) {
	t.Parallel()

	// Content carries omitempty, so an empty result is dropped off the wire and
	// the model receives a tool message with no answer in it.
	spy := &spyTool{name: "get_order", result: ""}

	a, _ := newAgent(t, []string{
		asksFor(t, call("call_1", "get_order", `{"order_id":"4512"}`)),
	}, spy.tool())

	_, err := a.Run(context.Background(), fresh(t), "ticket")
	if err == nil {
		t.Fatal("Run accepted an empty tool result")
	}
	if !strings.Contains(err.Error(), "empty result") {
		t.Errorf("error %q does not say what was wrong", err)
	}
}

func TestEmptyArgumentsBecomeAnEmptyObject(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_refund_policy", result: "the policy"}

	// a model calling a tool that takes no arguments often sends nothing at
	// all, and Unmarshal refuses an empty document.
	a, _ := newAgent(t, []string{
		asksFor(t, call("call_1", "get_refund_policy", ``)),
		answers(t, "done."),
	}, spy.tool())

	if _, err := a.Run(context.Background(), fresh(t), "ticket"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(spy.args) != 1 || spy.args[0] != `{}` {
		t.Errorf("tool saw args %v, want one call with {}", spy.args)
	}
}

func TestTheRequestCarriesThePromptTheToolsAndZeroTemperature(t *testing.T) {
	t.Parallel()

	one := &spyTool{name: "send_email", result: `{"sent":true}`}
	two := &spyTool{name: "get_order", result: `{"id":"4512"}`}

	a, model := newAgent(t, []string{answers(t, "done.")}, one.tool(), two.tool())

	if _, err := a.Run(context.Background(), fresh(t), "i was charged twice"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	req := model.sent(t, 1)

	if len(req.Messages) != 2 {
		t.Fatalf("sent %d messages, want the prompt and the ticket", len(req.Messages))
	}
	if req.Messages[0].Role != llm.RoleSystem || req.Messages[0].Content != SystemPrompt {
		t.Error("the system prompt is not message zero")
	}
	if req.Messages[1].Content != "i was charged twice" {
		t.Errorf("the ticket did not arrive: %q", req.Messages[1].Content)
	}

	// sorted, because a tools array whose order changed between calls would
	// make two sends of the same conversation differ.
	if len(req.Tools) != 2 {
		t.Fatalf("advertised %d tools, want 2", len(req.Tools))
	}
	if req.Tools[0].Function.Name != "get_order" || req.Tools[1].Function.Name != "send_email" {
		t.Errorf("tools are not in sorted order: %s, %s",
			req.Tools[0].Function.Name, req.Tools[1].Function.Name)
	}

	if req.Temperature == nil || *req.Temperature != 0 {
		t.Errorf("temperature = %v, want an explicit 0", req.Temperature)
	}
}

func TestTheModelIsNeverSentAToolsImplementation(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512"}`}
	a, model := newAgent(t, []string{answers(t, "done.")}, spy.tool())

	if _, err := a.Run(context.Background(), fresh(t), "ticket"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// the wire shape is exactly type plus function, and function is exactly
	// name, description and parameters. Run has nowhere to hide.
	var body struct {
		Tools []map[string]json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal([]byte(model.rawBody(t, 1)), &body); err != nil {
		t.Fatalf("decoding the sent body: %v", err)
	}
	if len(body.Tools) != 1 {
		t.Fatalf("sent %d tools, want 1", len(body.Tools))
	}
	for k := range body.Tools[0] {
		if k != "type" && k != "function" {
			t.Errorf("unexpected key %q in the tool definition", k)
		}
	}

	var fn map[string]json.RawMessage
	if err := json.Unmarshal(body.Tools[0]["function"], &fn); err != nil {
		t.Fatalf("decoding the function: %v", err)
	}
	for k := range fn {
		if k != "name" && k != "description" && k != "parameters" {
			t.Errorf("unexpected key %q in the function definition", k)
		}
	}
}

func TestRunDoesNotCallTheModelOnADeadContext(t *testing.T) {
	t.Parallel()

	a, model := newAgent(t, []string{answers(t, "done.")}, (&spyTool{name: "get_order"}).tool())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := a.Run(ctx, fresh(t), "ticket"); err == nil {
		t.Fatal("Run succeeded on a cancelled context")
	}
	if n := model.count(); n != 0 {
		t.Errorf("made %d model calls on a dead context, want 0", n)
	}
}

func TestLastTool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		msgs []llm.Message
		want string
	}{
		{"nothing was ever called", []llm.Message{llm.System("x"), llm.User("y")}, "nothing"},
		{
			"the most recent call wins",
			[]llm.Message{
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call("a", "get_order", `{}`)}},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call("b", "list_charges", `{}`)}},
				llm.ToolResult("b", "list_charges", `[]`),
			},
			"list_charges",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := lastTool(tt.msgs); got != tt.want {
				t.Errorf("lastTool = %q, want %q", got, tt.want)
			}
		})
	}
}

// fresh is one invocation of a brand new run: nothing is stored, so every step
// executes. Tests that care about replay build two handles over one store
// instead, which is what a retry actually looks like.
func fresh(t *testing.T) *justonce.Ctx {
	t.Helper()
	return justonce.New("run-"+t.Name(), justonce.NewMemoryStore())
}

// --- replay ---------------------------------------------------------------
//
// These are the tests the engine was added for. They all turn on one thing: a
// retry is a new Ctx over the same store, carrying the same run id.

// TestASecondAttemptReplaysTheWholeRun is the purest form of the claim. A run
// that finished, retried, calls nothing at all and answers identically.
func TestASecondAttemptReplaysTheWholeRun(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512","amount_paise":150000}`}
	a, model := newAgent(t, []string{
		asksFor(t, call("c1", "get_order", `{"order_id":"4512"}`)),
		answers(t, "refunded the duplicate charge"),
	}, spy.tool())

	store := justonce.NewMemoryStore()
	ctx := context.Background()

	want, err := a.Run(ctx, justonce.New("r1", store), "i was charged twice for order 4512")
	if err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if model.count() != 2 || len(spy.args) != 1 {
		t.Fatalf("first attempt made %d model calls and %d tool calls, want 2 and 1", model.count(), len(spy.args))
	}

	second := justonce.New("r1", store)
	got, err := a.Run(ctx, second, "i was charged twice for order 4512")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}

	if model.count() != 2 {
		t.Errorf("the model was called %d times across both attempts, want 2: the retry did work again", model.count())
	}
	if len(spy.args) != 1 {
		t.Errorf("the tool ran %d times across both attempts, want 1: this is the double refund", len(spy.args))
	}
	if got != want {
		t.Errorf("replayed answer %q, want %q", got, want)
	}
	if replayed, ran := second.Stats(); replayed != 3 || ran != 0 {
		t.Errorf("Stats() = (%d replayed, %d ran), want (3, 0)", replayed, ran)
	}
}

// TestARetryResumesWhereItStopped is the demo. The first attempt dies with the
// tool already done, and the second picks up from there rather than repeating
// the side effect.
func TestARetryResumesWhereItStopped(t *testing.T) {
	t.Parallel()

	refunds := 0
	flaky := tools.Tool{
		Name:        "issue_refund",
		Description: "refund a charge",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[]}`),
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			refunds++
			return `{"id":"rf_1","status":"succeeded"}`, nil
		},
	}
	sender := &spyTool{name: "send_email", err: errors.New("smtp refused the connection")}

	a, model := newAgent(t, []string{
		asksFor(t, call("c1", "issue_refund", `{"charge_id":"ch_2"}`)),
		asksFor(t, call("c2", "send_email", `{"to":"customer@example.com"}`)),
		answers(t, "refunded and emailed"),
	}, flaky, sender.tool())

	store := justonce.NewMemoryStore()
	ctx := context.Background()

	// attempt one: the refund lands, the email fails, the run dies.
	if _, err := a.Run(ctx, justonce.New("r1", store), "ticket"); err == nil {
		t.Fatal("the first attempt reported success")
	}
	if refunds != 1 {
		t.Fatalf("the refund ran %d times on the first attempt, want 1", refunds)
	}

	// attempt two: the email works. the refund must not happen again.
	sender.err = nil
	sender.result = `{"sent":true}`

	second := justonce.New("r1", store)
	if _, err := a.Run(ctx, second, "ticket"); err != nil {
		t.Fatalf("second attempt: %v", err)
	}

	if refunds != 1 {
		t.Errorf("the refund ran %d times across both attempts, want 1: stage 0's bug is back", refunds)
	}
	// llm-1, tool-1-0 and llm-2 were already stored; the email and the final
	// model call are the new work.
	if replayed, ran := second.Stats(); replayed != 3 || ran != 2 {
		t.Errorf("Stats() = (%d replayed, %d ran), want (3, 2)", replayed, ran)
	}
	// two on the first attempt, one on the second: the third is the only model
	// call the first attempt never reached.
	if model.count() != 3 {
		t.Errorf("the model was called %d times in total, want 3", model.count())
	}
}

// TestAReplayedRunRebuildsTheSameConversation is the determinism contract seen
// from the model's side. The step names only line up because the replayed
// history is identical, so a divergence here is the thing that breaks replay.
func TestAReplayedRunRebuildsTheSameConversation(t *testing.T) {
	t.Parallel()

	script := []string{
		asksFor(t, call("c1", "issue_refund", `{"charge_id":"ch_2"}`)),
		asksFor(t, call("c2", "send_email", `{"to":"customer@example.com"}`)),
		answers(t, "refunded and emailed"),
	}
	refund := func() tools.Tool {
		return tools.Tool{
			Name:        "issue_refund",
			Description: "refund a charge",
			Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[]}`),
			Run: func(context.Context, json.RawMessage) (string, error) {
				return `{"id":"rf_1","status":"succeeded"}`, nil
			},
		}
	}
	ctx := context.Background()

	// the interrupted run: the email fails, the run dies, and the retry
	// rebuilds everything before it from the store.
	interrupted := &spyTool{name: "send_email", err: errors.New("smtp refused")}
	a, aModel := newAgent(t, script, refund(), interrupted.tool())

	store := justonce.NewMemoryStore()
	if _, err := a.Run(ctx, justonce.New("r1", store), "ticket"); err == nil {
		t.Fatal("the first attempt reported success")
	}
	interrupted.err = nil
	interrupted.result = `{"sent":true}`
	if _, err := a.Run(ctx, justonce.New("r1", store), "ticket"); err != nil {
		t.Fatalf("retry: %v", err)
	}

	// the same work with nothing going wrong, as a separate agent so the
	// scripts do not share a position.
	clean := &spyTool{name: "send_email", result: `{"sent":true}`}
	b, bModel := newAgent(t, script, refund(), clean.tool())
	if _, err := b.Run(ctx, justonce.New("r1", justonce.NewMemoryStore()), "ticket"); err != nil {
		t.Fatalf("clean run: %v", err)
	}

	// the final model call of each: one assembled from replayed steps, one
	// assembled as it happened. byte-identical, or replay is a different
	// conversation wearing the same step names.
	got, want := aModel.rawBody(t, 3), bModel.rawBody(t, 3)
	if got != want {
		t.Errorf("a run rebuilt from stored steps sent a different conversation\n got: %s\nwant: %s", got, want)
	}
}

// TestRunsWithDifferentIDsDoNotShareSteps guards the obvious catastrophe: two
// tickets sharing a process must not replay each other's refunds.
func TestRunsWithDifferentIDsDoNotShareSteps(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512"}`}
	// two turns per run, and the fake repeats its last entry once the script
	// runs out, so a two-entry script would answer the second run immediately.
	a, _ := newAgent(t, []string{
		asksFor(t, call("c1", "get_order", `{"order_id":"4512"}`)),
		answers(t, "done"),
		asksFor(t, call("c1", "get_order", `{"order_id":"4512"}`)),
		answers(t, "done"),
	}, spy.tool())

	store := justonce.NewMemoryStore()
	ctx := context.Background()

	for _, run := range []string{"r1", "r2"} {
		if _, err := a.Run(ctx, justonce.New(run, store), "ticket"); err != nil {
			t.Fatalf("run %s: %v", run, err)
		}
	}

	if len(spy.args) != 2 {
		t.Errorf("the tool ran %d times for two separate runs, want 2", len(spy.args))
	}
}

// TestAFailedToolIsNotMemoized keeps a transient provider failure from becoming
// a permanent one. The engine stores results, not attempts.
func TestAFailedToolIsNotMemoized(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", err: errors.New("provider timed out")}
	a, _ := newAgent(t, []string{
		asksFor(t, call("c1", "get_order", `{"order_id":"4512"}`)),
		answers(t, "done"),
	}, spy.tool())

	store := justonce.NewMemoryStore()
	ctx := context.Background()

	if _, err := a.Run(ctx, justonce.New("r1", store), "ticket"); err == nil {
		t.Fatal("the first attempt reported success")
	}

	spy.err = nil
	spy.result = `{"id":"4512"}`
	if _, err := a.Run(ctx, justonce.New("r1", store), "ticket"); err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	if len(spy.args) != 2 {
		t.Errorf("the tool ran %d times, want 2: a failure was replayed as a result", len(spy.args))
	}
}

// TestAnUnknownToolIsMemoized is the other side of that. The refusal is a
// result, not a failure, and the replayed conversation has to contain it or the
// model sees a different history and may choose differently.
func TestAnUnknownToolIsMemoized(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512"}`}
	a, model := newAgent(t, []string{
		asksFor(t, call("c1", "refund_everything", `{}`)),
		answers(t, "i cannot do that"),
	}, spy.tool())

	store := justonce.NewMemoryStore()
	ctx := context.Background()

	if _, err := a.Run(ctx, justonce.New("r1", store), "ticket"); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	before := model.count()

	second := justonce.New("r1", store)
	if _, err := a.Run(ctx, second, "ticket"); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if model.count() != before {
		t.Errorf("the model was called again on the replay (%d then %d)", before, model.count())
	}
	if replayed, ran := second.Stats(); ran != 0 {
		t.Errorf("Stats() = (%d, %d), want nothing re-run", replayed, ran)
	}
}

// TestTheStepKeyReachesTheTool covers the seam between the engine and the
// tools, which nothing else does.
//
// The agent is the only thing holding both the run id and the step name, so if
// it stops passing them, issue_refund loses its idempotency key and the
// provider starts seeing every retry as a brand new refund. That failure is
// invisible from either side on its own: the engine replays correctly and the
// tool sends a well-formed request.
func TestTheStepKeyReachesTheTool(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		keys []string
	)
	capture := tools.Tool{
		Name:        "get_order",
		Description: "records the step key it was handed",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[]}`),
		Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
			k, ok := tools.StepKeyFrom(ctx)
			if !ok {
				k = "<missing>"
			}
			mu.Lock()
			keys = append(keys, k)
			mu.Unlock()
			return `{"id":"4512"}`, nil
		},
	}

	// two calls in one reply, so the index half of the name is exercised too.
	a, _ := newAgent(t, []string{
		asksFor(t, call("c1", "get_order", `{}`), call("c2", "get_order", `{}`)),
		answers(t, "done"),
	}, capture)

	if _, err := a.Run(context.Background(),
		justonce.New("r1", justonce.NewMemoryStore()), "ticket"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	got := strings.Join(keys, ",")
	mu.Unlock()

	if want := "r1:tool-1-0,r1:tool-1-1"; got != want {
		t.Errorf("tool saw %q, want %q", got, want)
	}
}

// TestAnEmptyReplyIsNotAnAnswer is the bug a real run hit: the model returned
// {"role":"assistant"} with no tool calls and no content, the loop read "no
// tool calls" as "this is the final answer", and the run reported success
// having refunded nothing.
func TestAnEmptyReplyIsNotAnAnswer(t *testing.T) {
	t.Parallel()

	tests := []struct{ why, reply string }{
		{"a message with only a role", `{"id":"x","choices":[{"message":{"role":"assistant"},"finish_reason":"stop"}]}`},
		{"empty content", `{"id":"x","choices":[{"message":{"role":"assistant","content":""}}]}`},
		{"content that is only whitespace", `{"id":"x","choices":[{"message":{"role":"assistant","content":"  \n "}}]}`},
		{"no choices at all", `{"id":"x","choices":[]}`},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Parallel()

			a, _ := newAgent(t, []string{tt.reply}, (&spyTool{name: "get_order"}).tool())

			answer, err := a.Run(context.Background(), fresh(t), "ticket")
			if err == nil {
				t.Fatalf("Run reported success with answer %q", answer)
			}
		})
	}
}

// TestAnEmptyReplyIsNotRecorded is the half that decides whether the run can
// ever recover.
//
// Step writes whatever its function returns, and a written step is permanent.
// If the empty reply is memoized, every retry replays it and the run is stuck
// for as long as the result lives in the store. Validating inside the step
// leaves nothing behind, so the next attempt genuinely asks again.
func TestAnEmptyReplyIsNotRecorded(t *testing.T) {
	t.Parallel()

	store := justonce.NewMemoryStore()
	a, _ := newAgent(t, []string{
		`{"id":"x","choices":[{"message":{"role":"assistant"},"finish_reason":"stop"}]}`,
	}, (&spyTool{name: "get_order"}).tool())

	if _, err := a.Run(context.Background(), justonce.New("run_empty", store), "ticket"); err == nil {
		t.Fatal("Run reported success on an empty reply")
	}

	steps, err := store.Steps(context.Background(), "run_empty")
	if err != nil {
		t.Fatalf("Steps: %v", err)
	}
	if _, recorded := steps["llm-1"]; recorded {
		t.Error("the empty reply was written to the store: every retry would replay it and the run could never recover")
	}
}

// TestAReplyWithContentAndNoToolCallsIsTheAnswer guards against the check
// being too eager. The ordinary end of a run looks exactly like the bug except
// that there is something in it.
func TestAReplyWithContentAndNoToolCallsIsTheAnswer(t *testing.T) {
	t.Parallel()

	a, _ := newAgent(t, []string{
		`{"id":"x","choices":[{"message":{"role":"assistant","content":"refunded the duplicate."}}]}`,
	}, (&spyTool{name: "get_order"}).tool())

	answer, err := a.Run(context.Background(), fresh(t), "ticket")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if answer != "refunded the duplicate." {
		t.Errorf("answer = %q, want the model's reply", answer)
	}
}

// TestAToolCallWithNoContentIsStillUsable is the other false positive worth
// guarding: a reply that asks for a tool carries no content at all, and
// refusing it would stop every run at turn one.
func TestAToolCallWithNoContentIsStillUsable(t *testing.T) {
	t.Parallel()

	spy := &spyTool{name: "get_order", result: `{"id":"4512"}`}
	a, _ := newAgent(t, []string{
		asksFor(t, call("call_1", "get_order", `{"order_id":"4512"}`)),
		`{"id":"x","choices":[{"message":{"role":"assistant","content":"done."}}]}`,
	}, spy.tool())

	if _, err := a.Run(context.Background(), fresh(t), "ticket"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(spy.args) != 1 {
		t.Errorf("the tool was called %d times, want 1", len(spy.args))
	}
}
