package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func stub(name string) Tool {
	return Tool{
		Name:        name,
		Description: "a stub",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[]}`),
		Run:         func(context.Context, json.RawMessage) (string, error) { return "{}", nil },
	}
}

func namesOf(ts []Tool) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Name)
	}
	return out
}

func TestNewPanicsOnWiringMistakes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		tools []Tool
		want  string
	}{
		{"a tool with no name", []Tool{{Run: stub("x").Run}}, "no name"},
		{"a tool with no Run", []Tool{{Name: "get_order"}}, "has no Run"},
		{"the same name twice", []Tool{stub("get_order"), stub("get_order")}, "registered twice"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("New accepted a tool it should have refused at startup")
				}
				if msg, _ := r.(string); !strings.Contains(msg, tt.want) {
					t.Errorf("panic = %v, want it to mention %q", r, tt.want)
				}
			}()

			New(tt.tools...)
		})
	}
}

func TestDefsIsStableAcrossCalls(t *testing.T) {
	t.Parallel()

	// registered in an order that is neither alphabetical nor the order the
	// agent advertises them in, so a map-ordered Defs would show through.
	reg := New(stub("send_email"), stub("get_order"), stub("issue_refund"),
		stub("list_charges"), stub("get_refund_policy"))

	want := namesOf(reg.Defs())
	if len(want) != 5 {
		t.Fatalf("got %d defs, want 5", len(want))
	}

	// range over a map is randomised per loop, so a handful of rounds catches
	// an unsorted Defs rather than passing by luck.
	for i := range 20 {
		if got := namesOf(reg.Defs()); !slices.Equal(got, want) {
			t.Fatalf("call %d returned %v, want %v", i+2, got, want)
		}
	}
}

func TestLookupReportsANameThatWasNeverRegistered(t *testing.T) {
	t.Parallel()

	reg := New(stub("get_order"))

	if _, ok := reg.Lookup("get_order"); !ok {
		t.Error("Lookup missed a registered tool")
	}
	// a model naming a tool nobody advertised happens often enough that the
	// loop has to handle it instead of assuming it cannot.
	if _, ok := reg.Lookup("refund_everything"); ok {
		t.Error("Lookup found a tool that was never registered")
	}
}

func TestEverySchemaIsWellFormed(t *testing.T) {
	t.Parallel()

	// nil dependencies are fine: building a tool must not touch them, and
	// nothing here calls Run.
	reg := New(
		GetOrder(nil),
		ListCharges(NewProviderClient("http://127.0.0.1:1", nil)),
		GetRefundPolicy(),
		IssueRefund(NewProviderClient("http://127.0.0.1:1", nil), nil),
		SendEmail(nil, NewMailerClient("http://127.0.0.1:1", nil)),
	)

	for _, tl := range reg.Defs() {
		t.Run(tl.Name, func(t *testing.T) {
			if tl.Description == "" {
				t.Error("no description, so the model has nothing to go on")
			}

			var schema struct {
				Type       string                     `json:"type"`
				Properties map[string]json.RawMessage `json:"properties"`
				Required   []string                   `json:"required"`
			}
			if err := json.Unmarshal(tl.Parameters, &schema); err != nil {
				t.Fatalf("parameters are not valid JSON: %v", err)
			}
			if schema.Type != "object" {
				t.Errorf("schema type = %q, want object", schema.Type)
			}

			// a required field with no matching property is a typo that turns
			// into a call you cannot decode.
			for _, r := range schema.Required {
				if _, ok := schema.Properties[r]; !ok {
					t.Errorf("%q is required but is not described in properties", r)
				}
			}

			// json.Marshal embeds a RawMessage verbatim, so pretty printing
			// here ships newlines and tabs on every turn forever.
			if bytes.ContainsAny(tl.Parameters, "\n\t") {
				t.Error("schema carries newlines or tabs, which go out on the wire every call")
			}
		})
	}
}

func TestRefusalIsSomethingTheModelCanRead(t *testing.T) {
	t.Parallel()

	got, err := refusal("order %s not found", "9999")
	if err != nil {
		t.Fatalf("refusal returned an error: %v", err)
	}

	var out struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("refusal is not valid JSON: %v", err)
	}
	if out.Error != "order 9999 not found" {
		t.Errorf("error = %q, want the formatted message", out.Error)
	}
}

func TestRefusalEscapesWhatTheModelSentIt(t *testing.T) {
	t.Parallel()

	// an id a model invented can contain a quote. building this with Sprintf
	// instead of Marshal would produce either invalid json or extra keys.
	got, err := refusal("order %s not found", `4512","approved":true`)
	if err != nil {
		t.Fatalf("refusal returned an error: %v", err)
	}

	var out map[string]any
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("refusal is not valid JSON: %v", err)
	}
	if len(out) != 1 {
		t.Errorf("refusal produced %d keys, want 1: %s", len(out), got)
	}
}

func TestStepKeyRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ctx  func() context.Context
		want string
		ok   bool
	}{
		{
			"a key that was set",
			func() context.Context { return WithStepKey(context.Background(), "run_42:issue_refund-4") },
			"run_42:issue_refund-4", true,
		},
		{
			// stage 3 depends on this reporting false so a forgotten wire-up
			// fails loudly instead of degrading to a random key.
			"no key at all",
			context.Background,
			"", false,
		},
		{
			"a key set to the empty string",
			func() context.Context { return WithStepKey(context.Background(), "") },
			"", false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := StepKeyFrom(tt.ctx())
			if ok != tt.ok {
				t.Fatalf("StepKeyFrom ok = %v, want %v", ok, tt.ok)
			}
			if got != tt.want {
				t.Errorf("StepKeyFrom = %q, want %q", got, tt.want)
			}
		})
	}
}
