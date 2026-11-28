package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// MailerClient talks to the fake email service.
//
// It is the same shape as ProviderClient and for the same reason: send_email
// moves something in the world, so it needs a downstream that will refuse to
// do it twice.
type MailerClient struct {
	BaseURL string
	HTTP    *http.Client
}

func NewMailerClient(baseURL string, c *http.Client) *MailerClient {
	if c == nil {
		// no Timeout: the caller's context carries the deadline, and a client
		// timeout here would cut a context that was deliberately uncancellable.
		c = &http.Client{}
	}
	return &MailerClient{BaseURL: strings.TrimSuffix(baseURL, "/"), HTTP: c}
}

// SendEmail emails the customer through the mailer.
//
// The idempotency key comes from the step, exactly as issue_refund's does. Two
// calls meaning one email carry the same key, and the mailer returns the email
// it already sent instead of sending another.
func (m *MailerClient) do(req *http.Request) (int, []byte, error) {
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderResponse))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, bytes.TrimSpace(body), nil
}

func SendEmail(log *slog.Logger, m *MailerClient) Tool {
	if log == nil {
		log = slog.Default()
	}
	if m == nil {
		// the same stance as a nil Run: a tool that cannot reach a mailer is a
		// tool that fails on every ticket, and startup is the time to find out.
		panic("tools: SendEmail needs a MailerClient")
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

			step, ok := StepKeyFrom(ctx)
			if !ok {
				// no fallback to a random key: that would make every retry a
				// new email, which is the bug this whole mechanism exists for.
				return "", errors.New("send_email: no step key in context")
			}

			// the model does not choose a subject, so the agent owns it. one
			// less thing it can vary between attempts.
			body, err := json.Marshal(struct {
				To      string `json:"to"`
				Subject string `json:"subject"`
				Body    string `json:"body"`
			}{a.To, "About your refund", a.Body})
			if err != nil {
				return "", fmt.Errorf("send_email: encoding request: %w", err)
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				m.BaseURL+"/emails", bytes.NewReader(body))
			if err != nil {
				return "", fmt.Errorf("send_email: building request: %w", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "email:"+step)

			status, out, err := m.do(req)
			if err != nil {
				return "", fmt.Errorf("send_email %s: %w", step, err)
			}

			switch {
			case status == http.StatusCreated:
				// one line per send, so a duplicate is visible rather than
				// assumed. the address stays out: it is the only PII here, and
				// logs outlive whatever wrote them.
				log.InfoContext(ctx, "email sent",
					"to_domain", domainOf(a.To),
					"chars", len(a.Body),
					"step", step,
				)
				return string(out), nil

			case status == http.StatusOK:
				// the mailer recognised the key. an earlier attempt sent this
				// and never got to record the step.
				log.InfoContext(ctx, "email already sent, replayed",
					"to_domain", domainOf(a.To),
					"step", step,
				)
				return string(out), nil

			default:
				// 400 is our bug and 409 is a key reused with different
				// content. neither is something the model can fix by reading
				// the body, so neither is handed back as a refusal.
				return "", fmt.Errorf("send_email %s: mailer returned %d: %s",
					step, status, out)
			}
		},
	}
}

func domainOf(addr string) string {
	if i := strings.LastIndex(addr, "@"); i >= 0 && i+1 < len(addr) {
		return addr[i+1:]
	}
	return "unknown"
}
