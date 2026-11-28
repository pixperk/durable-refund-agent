// Command mockllm is a deterministic stand-in for a chat-completions API.
//
// It speaks enough of the OpenAI shape for the refund agent to drive it, and
// decides what to say next purely from the tool results already present in the
// request. It keeps no state between calls, which is what makes it safe under
// replay: the agent re-sends the same conversation after a crash and must get
// the same answer back.
//
// Use --delay to make the model slow enough to blow a caller's timeout.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"
)

type message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function functionCall `json:"function"`
}

type functionCall struct {
	Name string `json:"name"`
	// Arguments is a JSON *string*, not an object. Real providers send it this
	// way and the agent has to parse it, so the mock does too.
	Arguments string `json:"arguments"`
}

type chatRequest struct {
	Model    string    `json:"model"`
	Messages []message `json:"messages"`
	// Tools is read only to refuse a script that drifts from the registry. The
	// mock does not choose from this list, which is exactly why it has to
	// check itself against it.
	Tools []toolDef `json:"tools,omitempty"`
}

type toolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

type chatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
}

type choice struct {
	Index        int     `json:"index"`
	Message      message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// ledgerEntry is the provider's entry as the tool result carries it.
type ledgerEntry struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	AmountPaise int64  `json:"amount_paise"`
}

type server struct {
	orderID string
	delay   time.Duration
}

func main() {
	if err := run(); err != nil {
		slog.Error("mockllm stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8082", "listen address")
	orderID := flag.String("order", "4512", "order id the scripted agent works on")
	delay := flag.Duration("delay", 0, "pause before every reply, to simulate a slow model")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	s := &server{orderID: *orderID, delay: *delay}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handleCompletions)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// must outlast --delay, for the same reason the provider's must outlast
		// --slow-refunds.
		WriteTimeout:   *delay + 15*time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *addr, err)
	}
	slog.Info("mockllm listening", "addr", ln.Addr().String(), "order", s.orderID, "delay", s.delay)

	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func (s *server) handleCompletions(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}

	msg, finish := s.next(req.Messages)

	// a real provider can only ask for a tool it was given, because it picks
	// from this list. the mock picks from a hardcoded script instead, so it has
	// to check itself: without this, renaming a tool in the registry makes the
	// mock keep calling the old name and the agent answer "unknown tool" for
	// the rest of the run, which looks like a model problem and is not one.
	if name := toolName(msg); name != "" && !advertises(req.Tools, name) {
		slog.Error("script drifted from the advertised tools", "tool", name, "advertised", len(req.Tools))
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("the script asked for tool %q, which this request did not advertise", name))
		return
	}

	// after the check: a misconfigured script should fail at once rather than
	// make the caller wait for an answer it is not going to get.
	if s.delay > 0 {
		time.Sleep(s.delay)
	}

	slog.Info("reply", "finish_reason", finish, "tool", toolName(msg))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(chatResponse{
		// a fixed id: anything derived from a clock would make two replays of
		// the same conversation differ.
		ID:      "chatcmpl-mock",
		Object:  "chat.completion",
		Created: 0,
		Model:   req.Model,
		Choices: []choice{{Index: 0, Message: msg, FinishReason: finish}},
	})
}

// next is a pure function of the conversation so far. it reads which tools have
// already returned and emits the next step of a fixed script.
func (s *server) next(msgs []message) (message, string) {
	done := results(msgs)

	switch {
	case !has(done, "get_order"):
		return call("get_order", map[string]any{"order_id": s.orderID}), "tool_calls"

	case !has(done, "list_charges"):
		return call("list_charges", map[string]any{"order_id": s.orderID}), "tool_calls"

	case !has(done, "get_refund_policy"):
		return call("get_refund_policy", map[string]any{}), "tool_calls"

	case !has(done, "issue_refund"):
		dup, ok := duplicateCharge(done["list_charges"])
		if !ok {
			// no second charge means nothing to refund. saying so is better than
			// refunding something at random.
			return say("I could not find a duplicate charge for this order."), "stop"
		}
		return call("issue_refund", map[string]any{
			// order_id as well as the charge: issue_refund works out how much
			// of an order is surplus, and that needs what the order is worth,
			// which only the orders database knows.
			"order_id":     s.orderID,
			"charge_id":    dup.ID,
			"amount_paise": dup.AmountPaise,
		}), "tool_calls"

	case !has(done, "send_email"):
		dup, _ := duplicateCharge(done["list_charges"])
		return call("send_email", map[string]any{
			"to":   "customer@example.com",
			"body": fmt.Sprintf("We refunded the duplicate charge of %s.", rupees(dup.AmountPaise)),
		}), "tool_calls"

	default:
		dup, _ := duplicateCharge(done["list_charges"])
		return say(fmt.Sprintf("Refunded the duplicate charge of %s on order %s.",
			rupees(dup.AmountPaise), s.orderID)), "stop"
	}
}

// results maps a tool name to the content it returned. tool messages carry a
// tool_call_id rather than a name, so the assistant's own tool_calls are what
// resolve the name. relying on the optional "name" field alone would break
// against any caller that omits it.
func results(msgs []message) map[string]string {
	nameByID := map[string]string{}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			nameByID[tc.ID] = tc.Function.Name
		}
	}

	out := map[string]string{}
	for _, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		name := nameByID[m.ToolCallID]
		if name == "" {
			name = m.Name
		}
		if name != "" {
			out[name] = m.Content
		}
	}
	return out
}

func has(done map[string]string, tool string) bool {
	_, ok := done[tool]
	return ok
}

// duplicateCharge picks the second charge on the order: the one that should
// never have happened. reading it from the tool result rather than hardcoding
// ch_2 means --amount on seed flows through without touching this file.
func duplicateCharge(listCharges string) (ledgerEntry, bool) {
	var entries []ledgerEntry
	if err := json.Unmarshal([]byte(listCharges), &entries); err != nil {
		return ledgerEntry{}, false
	}

	var charges []ledgerEntry
	for _, e := range entries {
		if e.Kind == "charge" {
			charges = append(charges, e)
		}
	}
	if len(charges) < 2 {
		return ledgerEntry{}, false
	}
	return charges[1], true
}

func call(name string, args map[string]any) message {
	b, _ := json.Marshal(args)
	return message{
		Role: "assistant",
		ToolCalls: []toolCall{{
			// derived from the tool name, so a replay produces the same id.
			ID:       "call_" + name,
			Type:     "function",
			Function: functionCall{Name: name, Arguments: string(b)},
		}},
	}
}

func say(text string) message {
	return message{Role: "assistant", Content: text}
}

func toolName(m message) string {
	if len(m.ToolCalls) == 0 {
		return ""
	}
	return m.ToolCalls[0].Function.Name
}

func rupees(paise int64) string {
	return fmt.Sprintf("₹%d.%02d", paise/100, paise%100)
}

// advertises reports whether the caller offered this tool in its request.
func advertises(defs []toolDef, name string) bool {
	for _, d := range defs {
		if d.Function.Name == name {
			return true
		}
	}
	return false
}

// writeError answers in the shape an OpenAI-compatible provider uses, so the
// agent's error handling meets the same thing here as it would against groq.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": msg,
			"type":    "invalid_request_error",
			"code":    "tool_not_found",
		},
	})
}
