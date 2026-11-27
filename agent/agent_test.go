package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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

	got, err := a.Run(context.Background(), "i was charged twice for order #4512")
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

	if _, err := a.Run(context.Background(), "ticket"); err != nil {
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

	if _, err := a.Run(context.Background(), "ticket"); err != nil {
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

	got, err := a.Run(context.Background(), "ticket")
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

	got, err := a.Run(context.Background(), "ticket")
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

	_, err := a.Run(context.Background(), "ticket")
	if err == nil {
		t.Fatal("Run never gave up")
	}
	if !strings.Contains(err.Error(), "10 turns") {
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

	_, err := a.Run(context.Background(), "ticket")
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

	_, err := a.Run(context.Background(), "ticket")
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

	_, err := a.Run(context.Background(), "ticket")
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

	if _, err := a.Run(context.Background(), "ticket"); err != nil {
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

	if _, err := a.Run(context.Background(), "i was charged twice"); err != nil {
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

	if _, err := a.Run(context.Background(), "ticket"); err != nil {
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

	if _, err := a.Run(ctx, "ticket"); err == nil {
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
