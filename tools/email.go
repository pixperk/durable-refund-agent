package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// SendEmail pretends to email the customer. Nothing leaves the process, but
// every send is logged, so a duplicate is visible rather than merely assumed.
func SendEmail(log *slog.Logger) Tool {
	if log == nil {
		log = slog.Default()
	}

	return Tool{
		Name: "send_email",
		Description: "Email the customer to tell them what happened. " +
			"Call this once the refund is done, or to explain why no refund was issued.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string","description":"the customer email address"},"body":{"type":"string","description":"what to tell them, in plain text"}},"required":["to","body"]}`),

		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				To   string `json:"to"`
				Body string `json:"body"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("send_email: bad arguments: %w", err)
			}
			switch {
			case a.To == "":
				return refusal("to is required")
			case a.Body == "":
				return refusal("body is required")
			}

			// one line per send, so two sends of the same mail show up as two
			// lines. the address stays out: it is the only PII here, and logs
			// outlive whatever wrote them.
			log.InfoContext(ctx, "email sent",
				"to_domain", domainOf(a.To),
				"chars", len(a.Body),
			)

			out, err := json.Marshal(struct {
				Sent bool   `json:"sent"`
				To   string `json:"to"`
			}{true, a.To})
			if err != nil {
				return "", fmt.Errorf("send_email: encoding result: %w", err)
			}
			return string(out), nil
		},
	}
}

func domainOf(addr string) string {
	if i := strings.LastIndex(addr, "@"); i >= 0 && i+1 < len(addr) {
		return addr[i+1:]
	}
	return "unknown"
}
