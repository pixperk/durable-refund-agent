package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// seen is a snapshot of what the stub server received, copied out under the
// lock so the test goroutine never reads fields the handler goroutine owns.
type seen struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

type stub struct {
	mu sync.Mutex
	in seen
}

func (s *stub) seen() seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.in
}

// newStub returns a client pointed at a server that always replies with body.
// A socket carries no happens-before, so everything the handler records has to
// be guarded even though the test only reads it after Complete has returned.
func newStub(t *testing.T, status int, body string) (*Client, *stub) {
	t.Helper()

	s := &stub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)

		s.mu.Lock()
		s.in = seen{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: raw}
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	return NewClient(srv.URL+"/v1", "mock-model", ""), s
}

const replyWithToolCall = `{
  "id": "chatcmpl-1",
  "model": "openai/gpt-oss-20b",
  "choices": [{
    "index": 0,
    "finish_reason": "tool_calls",
    "message": {
      "role": "assistant",
      "tool_calls": [{
        "id": "call_abc",
        "type": "function",
        "function": {"name": "get_order", "arguments": "{\"order_id\":\"4512\"}"}
      }]
    }
  }]
}`

func TestCompleteSendsOnePostAndParsesTheReply(t *testing.T) {
	t.Parallel()

	c, s := newStub(t, http.StatusOK, replyWithToolCall)

	resp, err := c.Complete(context.Background(), ChatRequest{
		Messages: []Message{System("you are a refund agent."), User("i was charged twice")},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	in := s.seen()
	if in.Method != http.MethodPost {
		t.Errorf("method = %s, want POST", in.Method)
	}
	if in.Path != "/v1/chat/completions" {
		t.Errorf("path = %s, want /v1/chat/completions", in.Path)
	}
	if ct := in.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var sent ChatRequest
	if err := json.Unmarshal(in.Body, &sent); err != nil {
		t.Fatalf("server received unparseable body: %v", err)
	}
	if len(sent.Messages) != 2 || sent.Messages[1].Content != "i was charged twice" {
		t.Errorf("messages did not survive the round trip: %+v", sent.Messages)
	}

	if resp.ID != "chatcmpl-1" {
		t.Errorf("ID = %q, want chatcmpl-1", resp.ID)
	}

	msg, ok := resp.Reply()
	if !ok {
		t.Fatal("Reply reported no message")
	}
	if len(msg.ToolCalls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(msg.ToolCalls))
	}

	// the point of Arguments being a string: it arrives as a JSON document the
	// caller still has to decode. if this ever becomes a map, every tool breaks.
	args := msg.ToolCalls[0].Function.Arguments
	if args != `{"order_id":"4512"}` {
		t.Errorf("arguments = %q, want the raw JSON string", args)
	}
	var parsed struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal([]byte(args), &parsed); err != nil {
		t.Fatalf("arguments are not valid JSON: %v", err)
	}
	if parsed.OrderID != "4512" {
		t.Errorf("order_id = %q, want 4512", parsed.OrderID)
	}
}

func TestModelFallsBackToTheClientsModel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		request string
		want    string
	}{
		{"an empty model takes the client's", "", "mock-model"},
		{"an explicit model wins", "openai/gpt-oss-120b", "openai/gpt-oss-120b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, s := newStub(t, http.StatusOK, `{"choices":[]}`)

			if _, err := c.Complete(context.Background(), ChatRequest{Model: tt.request}); err != nil {
				t.Fatalf("Complete: %v", err)
			}

			var sent ChatRequest
			if err := json.Unmarshal(s.seen().Body, &sent); err != nil {
				t.Fatalf("decoding sent body: %v", err)
			}
			if sent.Model != tt.want {
				t.Errorf("model = %q, want %q", sent.Model, tt.want)
			}
		})
	}
}

func TestAuthorizationIsSentOnlyWhenThereIsAKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		key  string
		want string
	}{
		// against the mock there is no key, and sending "Bearer " would be a
		// malformed header rather than an absent one.
		{"no key means no header", "", ""},
		{"a key becomes a bearer token", "gsk_test", "Bearer gsk_test"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, s := newStub(t, http.StatusOK, `{"choices":[]}`)
			c.APIKey = tt.key

			if _, err := c.Complete(context.Background(), ChatRequest{}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got := s.seen().Header.Get("Authorization"); got != tt.want {
				t.Errorf("Authorization = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTrailingSlashOnTheBaseURLDoesNotDoubleUp(t *testing.T) {
	t.Parallel()

	// a base url pasted from the docs often ends in a slash. "//chat/completions"
	// is a different path to most routers, including Go's own ServeMux.
	c, s := newStub(t, http.StatusOK, `{"choices":[]}`)
	root := strings.TrimSuffix(c.BaseURL, "/v1")

	slashed := NewClient(root+"/v1/", "m", "")
	if _, err := slashed.Complete(context.Background(), ChatRequest{}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got := s.seen().Path; got != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", got)
	}
}

func TestToolDefinitionsReachTheServerIntact(t *testing.T) {
	t.Parallel()

	schema := json.RawMessage(`{"type":"object","properties":{"order_id":{"type":"string"}},"required":["order_id"]}`)

	c, s := newStub(t, http.StatusOK, `{"choices":[]}`)

	_, err := c.Complete(context.Background(), ChatRequest{
		Tools: []ToolDef{{
			Type: "function",
			Function: FunctionDef{
				Name:        "get_order",
				Description: "look up one order by id",
				Parameters:  schema,
			},
		}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var sent ChatRequest
	if err := json.Unmarshal(s.seen().Body, &sent); err != nil {
		t.Fatalf("decoding sent body: %v", err)
	}
	if len(sent.Tools) != 1 {
		t.Fatalf("got %d tools, want 1", len(sent.Tools))
	}
	fn := sent.Tools[0].Function
	if fn.Name != "get_order" || fn.Description != "look up one order by id" {
		t.Errorf("function = %+v, want name and description preserved", fn)
	}
	// RawMessage must arrive as the same schema, not re-encoded or escaped into
	// a string. a schema the model cannot read is a tool it will call wrongly.
	if !json.Valid(fn.Parameters) {
		t.Fatalf("parameters are not valid JSON: %s", fn.Parameters)
	}
	var want, got any
	if err := json.Unmarshal(schema, &want); err != nil {
		t.Fatalf("decoding the original schema: %v", err)
	}
	if err := json.Unmarshal(fn.Parameters, &got); err != nil {
		t.Fatalf("decoding the received schema: %v", err)
	}
	if a, b := mustMarshal(t, want), mustMarshal(t, got); a != b {
		t.Errorf("parameters = %s, want %s", b, a)
	}
}

func TestOmitemptyKeepsTheWireShapeLegal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		msg     Message
		present []string
		absent  []string
	}{
		{
			// an assistant message that only calls tools has no content, and
			// sending "content": "" makes some providers reject the turn.
			name:    "an assistant tool call carries no content",
			msg:     Message{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Type: "function"}}},
			present: []string{`"tool_calls"`, `"role":"assistant"`},
			absent:  []string{`"content"`, `"tool_call_id"`},
		},
		{
			name:    "a tool result carries the call id",
			msg:     ToolResult("call_1", "get_order", `{"id":"4512"}`),
			present: []string{`"tool_call_id":"call_1"`, `"name":"get_order"`, `"content"`},
			absent:  []string{`"tool_calls"`},
		},
		{
			name:    "a user message carries nothing extra",
			msg:     User("hello"),
			present: []string{`"role":"user"`, `"content":"hello"`},
			absent:  []string{`"tool_calls"`, `"tool_call_id"`, `"name"`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			b, err := json.Marshal(tt.msg)
			if err != nil {
				t.Fatalf("marshalling: %v", err)
			}
			for _, want := range tt.present {
				if !strings.Contains(string(b), want) {
					t.Errorf("%s missing from %s", want, b)
				}
			}
			for _, unwanted := range tt.absent {
				if strings.Contains(string(b), unwanted) {
					t.Errorf("%s should not appear in %s", unwanted, b)
				}
			}
		})
	}
}

func TestTemperatureIsSentOnlyWhenSet(t *testing.T) {
	t.Parallel()

	zero := 0.0

	tests := []struct {
		name string
		temp *float64
		want bool
	}{
		// the whole reason the field is a pointer: 0 is a meaningful value and
		// must survive, while nil must leave the provider's default alone.
		{"nil leaves the field out", nil, false},
		{"zero is sent explicitly", &zero, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, s := newStub(t, http.StatusOK, `{"choices":[]}`)
			if _, err := c.Complete(context.Background(), ChatRequest{Temperature: tt.temp}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			body := string(s.seen().Body)
			if got := strings.Contains(body, `"temperature"`); got != tt.want {
				t.Errorf("temperature present = %v, want %v; body = %s", got, tt.want, body)
			}
		})
	}
}

func TestErrorResponsesCarryTheBodyThrough(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    string
		wantIn  []string
		wantOut string
	}{
		{
			// the error groq actually returns when the model emits arguments
			// that do not match the schema. failed_generation is the only part
			// that tells you what to fix.
			name:   "a groq tool-use failure keeps failed_generation",
			status: http.StatusBadRequest,
			body: `{"error":{"message":"Failed to call a function. Please adjust your prompt.",` +
				`"type":"invalid_request_error","code":"tool_use_failed",` +
				`"failed_generation":"{\"name\":\"issue_refund\",\"arguments\":\"{amount: 1500}\"}"}}`,
			wantIn: []string{"400", "failed_generation", "issue_refund"},
		},
		{
			name:   "rate limiting is reported as itself",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"Rate limit reached","code":"rate_limit_exceeded"}}`,
			wantIn: []string{"429", "rate_limit_exceeded"},
		},
		{
			name:   "an empty error body still names the status",
			status: http.StatusBadGateway,
			body:   ``,
			wantIn: []string{"502"},
		},
		{
			// a 200 whose body is not json: the mock crashed mid-write, or
			// something between you and the model returned an html error page.
			name:    "a 200 with a broken body is a decode error, not a status error",
			status:  http.StatusOK,
			body:    `<html>504 Gateway Time-out</html>`,
			wantIn:  []string{"decoding chat response"},
			wantOut: "200",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, _ := newStub(t, tt.status, tt.body)

			_, err := c.Complete(context.Background(), ChatRequest{})
			if err == nil {
				t.Fatalf("Complete returned no error for status %d", tt.status)
			}
			for _, want := range tt.wantIn {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
			if tt.wantOut != "" && strings.Contains(err.Error(), tt.wantOut) {
				t.Errorf("error %q should not mention %q", err, tt.wantOut)
			}
		})
	}
}

func TestADeadlineOnTheContextStopsTheCall(t *testing.T) {
	t.Parallel()

	// the slow-model case from stage 2: the server is alive and will answer
	// eventually, and the caller gives up first. the error has to be
	// identifiable as a deadline, because that is what the engine retries on.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// draining the body is what lets the server notice the client hanging
		// up: net/http only starts watching the connection once the request
		// body is consumed, so a handler that ignores it never sees its own
		// context cancel, and srv.Close then blocks on the stuck handler.
		_, _ = io.Copy(io.Discard, r.Body)

		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			// a ceiling, so a regression fails this one test instead of hanging
			// the package until the 10-minute panic.
		}
	}))
	t.Cleanup(srv.Close)

	c := NewClient(srv.URL+"/v1", "m", "")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := c.Complete(ctx, ChatRequest{})
	if err == nil {
		t.Fatal("Complete returned no error against a server that never replies")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %s: the client is not honouring the context deadline", elapsed)
	}
}

func TestAnAlreadyCancelledContextNeverReachesTheServer(t *testing.T) {
	t.Parallel()

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := NewClient(srv.URL, "m", "").Complete(ctx, ChatRequest{}); err == nil {
		t.Fatal("Complete succeeded on a cancelled context")
	}
	// a dead context must not spend a model call. the engine cancels on
	// shutdown, and a request that still goes out is a refund you did not mean.
	if n := hits.Load(); n != 0 {
		t.Errorf("server saw %d requests, want 0", n)
	}
}

func TestParseResponseIsUsableWithoutTheClient(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		raw       string
		wantErr   bool
		wantReply bool
		wantText  string
	}{
		{
			// the stage 5 shape: these bytes arrive in a qstash callback, having
			// never passed through Complete.
			name:      "a final answer",
			raw:       `{"id":"x","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"refunded."}}]}`,
			wantReply: true,
			wantText:  "refunded.",
		},
		{
			// not an http error, so nothing upstream catches it. the caller has
			// to check the bool or it will act on a zero Message.
			name:      "no choices at all",
			raw:       `{"id":"x","choices":[]}`,
			wantReply: false,
		},
		{"a missing choices key", `{"id":"x"}`, false, false, ""},
		{"not json", `nope`, true, false, ""},
		{"an empty body", ``, true, false, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resp, err := ParseResponse([]byte(tt.raw))
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseResponse error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}

			msg, ok := resp.Reply()
			if ok != tt.wantReply {
				t.Fatalf("Reply ok = %v, want %v", ok, tt.wantReply)
			}
			if ok && msg.Content != tt.wantText {
				t.Errorf("content = %q, want %q", msg.Content, tt.wantText)
			}
		})
	}
}

func TestTheSameRequestTwiceProducesTheSameBytes(t *testing.T) {
	t.Parallel()

	// replay depends on this: the engine re-sends a conversation after a crash
	// and must send a byte-identical request, or the mock's reply changes.
	var mu sync.Mutex
	var bodies []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)

		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()

		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	t.Cleanup(srv.Close)

	c := NewClient(srv.URL, "mock-model", "")
	req := ChatRequest{
		Messages: []Message{
			System("you are a refund agent."),
			User("i was charged twice for order #4512"),
			{Role: RoleAssistant, ToolCalls: []ToolCall{{
				ID: "call_get_order", Type: "function",
				Function: FunctionCall{Name: "get_order", Arguments: `{"order_id":"4512"}`},
			}}},
			ToolResult("call_get_order", "get_order", `{"id":"4512","status":"paid"}`),
		},
		Tools: []ToolDef{{Type: "function", Function: FunctionDef{
			Name: "get_order", Parameters: json.RawMessage(`{"type":"object"}`),
		}}},
	}

	for range 3 {
		if _, err := c.Complete(context.Background(), req); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("server saw %d requests, want 3", len(bodies))
	}
	for i, b := range bodies[1:] {
		if b != bodies[0] {
			t.Fatalf("request %d differs:\n%s\n%s", i+2, bodies[0], b)
		}
	}
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	return string(b)
}
