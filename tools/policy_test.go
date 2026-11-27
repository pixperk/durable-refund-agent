package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestPolicyIsByteIdenticalEveryCall(t *testing.T) {
	t.Parallel()

	tl := GetRefundPolicy()

	first, err := tl.Run(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Content has omitempty on it, so an empty result is dropped off the wire
	// and the model sees a tool message with no answer in it.
	if first == "" {
		t.Fatal("the policy tool returned an empty result")
	}

	// replay re-reads the policy. an answer that changed between calls would
	// make two sends of the same conversation differ.
	for range 3 {
		got, err := tl.Run(context.Background(), json.RawMessage(`{}`))
		if err != nil || got != first {
			t.Fatalf("Run returned (%q, %v), want (%q, nil)", got, err, first)
		}
	}

	// the threshold is quoted in the post and in the trace table, so moving it
	// should break a test rather than quietly make the post wrong.
	if !strings.Contains(first, "200000") {
		t.Errorf("policy does not mention the 200000 paise threshold: %q", first)
	}
}

func TestPolicyIgnoresWhateverArgumentsItIsGiven(t *testing.T) {
	t.Parallel()

	tl := GetRefundPolicy()

	// the schema advertises no parameters, which does not stop a model sending
	// some anyway.
	for _, args := range []string{`{}`, `null`, `{"order_id":"4512"}`, `[]`} {
		got, err := tl.Run(context.Background(), json.RawMessage(args))
		if err != nil {
			t.Errorf("Run(%s) returned %v", args, err)
		}
		if got != Policy {
			t.Errorf("Run(%s) = %q, want the policy", args, got)
		}
	}
}
