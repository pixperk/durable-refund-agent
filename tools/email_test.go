package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
)

func quietEmail() Tool { return SendEmail(slog.New(slog.NewTextHandler(io.Discard, nil))) }

func TestSendEmailReportsItSent(t *testing.T) {
	t.Parallel()

	got, err := quietEmail().Run(context.Background(),
		json.RawMessage(`{"to":"customer@example.com","body":"we refunded the duplicate charge."}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	var out struct {
		Sent bool   `json:"sent"`
		To   string `json:"to"`
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("result is not valid JSON: %v", err)
	}
	if !out.Sent || out.To != "customer@example.com" {
		t.Errorf("result = %s, want sent true and the address echoed back", got)
	}
}

func TestSendEmailKeepsTheAddressOutOfTheLog(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	tl := SendEmail(slog.New(slog.NewTextHandler(&buf, nil)))

	if _, err := tl.Run(context.Background(),
		json.RawMessage(`{"to":"customer@example.com","body":"hello"}`)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	logged := buf.String()
	// without a line per send, a duplicate email at stage 4 is invisible.
	if logged == "" {
		t.Fatal("nothing was logged, so a duplicate send could not be shown")
	}
	// the address is the only PII in this system, and logs outlive the code
	// that wrote them.
	if strings.Contains(logged, "customer@example.com") {
		t.Errorf("the log contains the full address: %s", logged)
	}
	if !strings.Contains(logged, "example.com") {
		t.Errorf("the log does not record the domain: %s", logged)
	}
}

func TestSendEmailRefusesMissingFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args string
	}{
		{"no recipient", `{"body":"hello"}`},
		{"an empty recipient", `{"to":"","body":"hello"}`},
		{"no body", `{"to":"customer@example.com"}`},
		{"an empty body", `{"to":"customer@example.com","body":""}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := quietEmail().Run(context.Background(), json.RawMessage(tt.args))
			// both are the model dropping a required field, so both are
			// refusals it can fix by calling again.
			if err != nil {
				t.Fatalf("Run returned an error rather than a refusal: %v", err)
			}
			if !strings.Contains(got, `"error"`) {
				t.Errorf("result = %q, want a refusal the model can read", got)
			}
		})
	}
}

func TestSendEmailRejectsArgumentsItCannotDecode(t *testing.T) {
	t.Parallel()

	if _, err := quietEmail().Run(context.Background(), json.RawMessage(`"hello"`)); err == nil {
		t.Error("Run accepted arguments that are not an object")
	}
}

func TestDomainOf(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in, want string
	}{
		{"customer@example.com", "example.com"},
		{"a@b.co.in", "b.co.in"},
		{"no-at-sign", "unknown"},
		{"trailing@", "unknown"},
		{"", "unknown"},
		{"a@b@c.com", "c.com"},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			if got := domainOf(tt.in); got != tt.want {
				t.Errorf("domainOf(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
